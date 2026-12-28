// Package comfyui implements ports.ImageGenerator on a ComfyUI server,
// usually one running on the user's own GPU. Local generation is not
// billed, so estimates and costs are zero; the run budget still applies to
// every other provider. See docs/adr/0014-character-sheets-local-images.md
// and docs/comfyui.md for setup.
//
// The adapter talks to the ComfyUI HTTP API: upload a reference with
// /upload/image, queue a workflow with /prompt, poll /history/{id} until it
// finishes, then fetch the picture with /view. Workflows are JSON templates
// in ComfyUI's API format with $placeholders; the built-in ones can be
// replaced without touching code.
package comfyui

import (
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"io"
	"log/slog"
	"math"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"rm2video/internal/adapters/logkit"
	"rm2video/internal/domain"
	"rm2video/internal/ports"
)

var (
	// ErrWorkflow means ComfyUI refused to queue the workflow: a missing
	// model file or custom node, or a broken template. Retrying cannot
	// help; the message names the failing node.
	ErrWorkflow = errors.New("comfyui rejected the workflow")
	// ErrGeneration means the workflow was queued but failed while running,
	// for example out of GPU memory.
	ErrGeneration = errors.New("comfyui failed to run the workflow")
	// ErrTimeout means the workflow did not finish within Config.Timeout.
	ErrTimeout = errors.New("comfyui did not finish in time")
)

// Workflow names. Each is a file <name>.json in the workflow directory.
const (
	wfSheet       = "charsheet"
	wfKeyframe    = "keyframe"
	wfKeyframeRef = "keyframe_ref"
	wfDual        = "panel_dual" // only with Config.DualPanel
)

//go:embed workflows/*.json
var builtin embed.FS

// Config configures a Client. Zero values take the defaults below.
type Config struct {
	URL        string // e.g. http://127.0.0.1:8188
	Checkpoint string // file name in ComfyUI's models/checkpoints; required
	// WorkflowDir, if set, holds charsheet.json, keyframe.json and
	// keyframe_ref.json that replace the built-in workflows. panel_dual.json
	// is read, and required there, only if DualPanel is set.
	WorkflowDir string
	// DualPanel draws a picture of exactly two characters with a reference
	// each by panel_dual, which keeps their looks apart. It needs the
	// ComfyUI-ppm custom node, so it is off by default. A WorkflowDir without
	// panel_dual.json is then an error.
	DualPanel bool

	// SheetWidth×SheetHeight, default 1536×1024: several views side by
	// side. Keyframes take their size from the project's frame format.
	SheetWidth, SheetHeight int

	Attempts     int           // tries per HTTP call, default 3
	Backoff      time.Duration // pause before the 2nd try, doubled after; default 500ms
	PollInterval time.Duration // between /history polls, default 1s
	Timeout      time.Duration // per picture, queue wait included; default 10m
	HTTP         *http.Client  // default: 60s per request
	// MaxBytes bounds one response, default 64 MiB. A larger answer is an
	// error, never a truncated picture that would be cached as complete.
	MaxBytes int

	// Logger gets a record per queued and finished workflow and per failed
	// HTTP try; nil means no logging. Prompts are not logged.
	Logger *slog.Logger
}

// Client is a ComfyUI-backed ImageGenerator.
type Client struct {
	base      *url.URL
	cfg       Config
	http      *http.Client
	templates map[string][]byte
	name      string
	log       *slog.Logger
}

var _ ports.ImageGenerator = (*Client)(nil)

// New checks the configuration and the workflows. It makes no network
// calls: a ComfyUI that is down shows up on the first generation.
func New(cfg Config) (*Client, error) {
	if cfg.Checkpoint == "" {
		return nil, errors.New("comfyui: checkpoint is required")
	}
	base, err := url.Parse(cfg.URL)
	if err != nil || base.Scheme == "" || base.Host == "" {
		return nil, fmt.Errorf("comfyui: invalid server URL %q", cfg.URL)
	}
	setDefault(&cfg.SheetWidth, 1536)
	setDefault(&cfg.SheetHeight, 1024)
	setDefault(&cfg.Attempts, 3)
	setDefault(&cfg.Backoff, 500*time.Millisecond)
	setDefault(&cfg.PollInterval, time.Second)
	setDefault(&cfg.Timeout, 10*time.Minute)
	setDefault(&cfg.MaxBytes, 64<<20)
	// A copy, so the caller's client keeps its own redirect policy. No
	// redirects: a 3xx could send a reference to another host or bring
	// back another host's body as the picture.
	httpc := &http.Client{Timeout: 60 * time.Second}
	if cfg.HTTP != nil {
		cp := *cfg.HTTP
		httpc = &cp
	}
	httpc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	c := &Client{base: base, cfg: cfg, http: httpc, templates: map[string][]byte{}, log: logkit.OrDiscard(cfg.Logger)}
	h := sha256.New()
	// sha256 writes never fail.
	_, _ = fmt.Fprintf(h, "%s|%dx%d|%s|%s|%s", cfg.Checkpoint, cfg.SheetWidth, cfg.SheetHeight,
		promptVersion, sheetLead, negativePrompt)
	for _, a := range []domain.AspectRatio{domain.AspectVertical, domain.AspectHorizontal, domain.AspectSquare} {
		w, hh, _ := keyframeSize(a)
		_, _ = fmt.Fprintf(h, "|%s=%dx%d", a, w, hh)
	}
	for _, name := range []string{wfSheet, wfKeyframe, wfKeyframeRef} {
		raw, err := c.loadTemplate(name)
		if err != nil {
			return nil, err
		}
		if err := checkTemplate(name, raw); err != nil {
			return nil, err
		}
		c.templates[name] = raw
		h.Write(raw)
	}
	if cfg.DualPanel {
		dual, err := c.loadTemplate(wfDual)
		switch {
		case err == nil:
			if err := checkTemplate(wfDual, dual); err != nil {
				return nil, err
			}
			c.templates[wfDual] = dual
			_, _ = fmt.Fprintf(h, "|dual%s|", dualPromptVersion)
			h.Write(dual)
		case cfg.WorkflowDir != "" && errors.Is(err, os.ErrNotExist):
			// It was asked for: drawing by keyframe_ref instead would go
			// unnoticed until the looks of the two characters mix.
			return nil, fmt.Errorf("comfyui: panels of two characters need panel_dual.json, which %s does not have; "+
				"copy it from workers/ml/workflows or turn them off: %w", cfg.WorkflowDir, err)
		default:
			return nil, err
		}
	}
	// The name is part of every cache key: another checkpoint, size,
	// workflow or fixed prompt text must not be served a picture made with
	// the old one.
	c.name = "comfyui/" + cfg.Checkpoint + "/" + hex.EncodeToString(h.Sum(nil))[:12]
	return c, nil
}

func setDefault[T int | time.Duration](v *T, def T) {
	if *v <= 0 {
		*v = def
	}
}

func (c *Client) loadTemplate(name string) ([]byte, error) {
	if c.cfg.WorkflowDir == "" {
		raw, err := builtin.ReadFile("workflows/" + name + ".json")
		if err != nil {
			return nil, fmt.Errorf("comfyui: built-in workflow %s: %w", name, err)
		}
		return raw, nil
	}
	raw, err := os.ReadFile(filepath.Join(c.cfg.WorkflowDir, name+".json"))
	if err != nil {
		return nil, fmt.Errorf("comfyui: workflow %s: %w", name, err)
	}
	return raw, nil
}

// Name identifies the checkpoint and workflows, see New.
func (c *Client) Name() string { return c.name }

// EstimateKeyframe is zero: a local GPU sends no bill.
func (c *Client) EstimateKeyframe(context.Context, ports.KeyframeRequest) (float64, error) {
	return 0, nil
}

// EstimateCharacterSheet is zero: a local GPU sends no bill.
func (c *Client) EstimateCharacterSheet(context.Context, ports.CharacterSheetRequest) (float64, error) {
	return 0, nil
}

// CharacterSheet draws one character from several angles.
func (c *Client) CharacterSheet(ctx context.Context, req ports.CharacterSheetRequest) (ports.Generated, error) {
	prompt := sheetPrompt(req)
	vars := c.vars(seedOf([]byte(prompt)), c.cfg.SheetWidth, c.cfg.SheetHeight)
	vars["$prompt"] = prompt
	return c.run(ctx, wfSheet, vars)
}

// Keyframe draws one shot. A request with references uses keyframe_ref;
// several references are joined into one picture first. With
// Config.DualPanel two characters with a reference each go through
// panel_dual instead.
func (c *Client) Keyframe(ctx context.Context, req ports.KeyframeRequest) (ports.Generated, error) {
	out, err := c.keyframe(ctx, req)
	if err != nil {
		return ports.Generated{}, fmt.Errorf("shot %s: %w", req.Shot.ID, err)
	}
	return out, nil
}

func (c *Client) keyframe(ctx context.Context, req ports.KeyframeRequest) (ports.Generated, error) {
	w, h, err := keyframeSize(req.Aspect)
	if err != nil {
		return ports.Generated{}, fmt.Errorf("comfyui: %w", err)
	}
	shot, err := json.Marshal(req.Shot)
	if err != nil {
		return ports.Generated{}, fmt.Errorf("comfyui: encode shot: %w", err)
	}
	// The shot includes its take, so a rejected shot gets a new seed.
	seed := func(prompts ...string) int64 {
		parts := [][]byte{shot}
		for _, p := range prompts {
			parts = append(parts, []byte(p))
		}
		for _, r := range req.References {
			parts = append(parts, r.Data)
		}
		return seedOf(parts...)
	}

	if frame, ok := splitDual(req); ok && c.templates[wfDual] != nil {
		base, promptLeft, promptRight := frame.prompts(req)
		names, err := c.uploadAll(ctx, frame.left.ref, frame.right.ref)
		if err != nil {
			return ports.Generated{}, err
		}
		vars := c.vars(seed(base, promptLeft, promptRight), w, h)
		vars["$prompt_base"], vars["$prompt_left"], vars["$prompt_right"] = base, promptLeft, promptRight
		vars["$ref_image_left"], vars["$ref_image_right"] = names[0], names[1]
		return c.run(ctx, wfDual, vars)
	}

	prompt := keyframePrompt(req)
	vars := c.vars(seed(prompt), w, h)
	vars["$prompt"] = prompt
	if len(req.References) == 0 {
		return c.run(ctx, wfKeyframe, vars)
	}
	ref, err := composeRefs(req.References)
	if err != nil {
		return ports.Generated{}, fmt.Errorf("comfyui: %w", err)
	}
	names, err := c.uploadAll(ctx, ref)
	if err != nil {
		return ports.Generated{}, err
	}
	vars["$ref_image"] = names[0]
	return c.run(ctx, wfKeyframeRef, vars)
}

// uploadAll uploads references in order and returns their names. run bounds
// its own HTTP calls; the uploads happen before that, so together they take
// the same limit on a context of their own.
func (c *Client) uploadAll(ctx context.Context, refs ...[]byte) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, c.cfg.Timeout)
	defer cancel()
	names := make([]string, len(refs))
	for i, ref := range refs {
		name, err := c.upload(ctx, ref)
		if err != nil {
			return nil, fmt.Errorf("comfyui: %w", err)
		}
		names[i] = name
	}
	return names, nil
}

// keyframeSize maps a frame format to an SDXL training resolution of about
// one megapixel; other sizes draw noticeably worse.
func keyframeSize(a domain.AspectRatio) (w, h int, err error) {
	switch a {
	case domain.AspectVertical:
		return 768, 1344, nil
	case domain.AspectHorizontal:
		return 1344, 768, nil
	case domain.AspectSquare:
		return 1024, 1024, nil
	}
	return 0, 0, fmt.Errorf("unsupported frame format %q", a)
}

// vars are the placeholders every workflow may use; the caller adds prompts
// and references.
func (c *Client) vars(seed int64, w, h int) map[string]any {
	return map[string]any{
		"$negative": negativePrompt, "$checkpoint": c.cfg.Checkpoint,
		"$seed": seed, "$width": w, "$height": h,
	}
}

// run queues a workflow, waits for it and downloads its picture.
func (c *Client) run(parent context.Context, workflow string, vars map[string]any) (ports.Generated, error) {
	graph, err := fill(c.templates[workflow], vars)
	if err != nil {
		return ports.Generated{}, fmt.Errorf("comfyui: workflow %s: %w", workflow, err)
	}
	ctx, cancel := context.WithTimeout(parent, c.cfg.Timeout)
	defer cancel()

	data, err := c.generate(ctx, graph)
	if err != nil {
		// Only the run's own deadline is a timeout of the workflow; a single
		// HTTP request timing out also matches DeadlineExceeded.
		if parent.Err() == nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			err = fmt.Errorf("%w after %s: %w", ErrTimeout, c.cfg.Timeout, err)
		}
		return ports.Generated{}, fmt.Errorf("comfyui: workflow %s: %w", workflow, err)
	}
	w, _ := vars["$width"].(int)
	h, _ := vars["$height"].(int)
	ct, err := checkPicture(data, w, h)
	if err != nil {
		return ports.Generated{}, fmt.Errorf("comfyui: workflow %s: %w", workflow, err)
	}
	return ports.Generated{Data: data, ContentType: ct, Provider: c.name, CostUSD: 0}, nil
}

// aspectTolerance is how far the picture's proportions may stray from the
// requested ones; SDXL sizes are multiples of 64, so exact ratios are rare.
const aspectTolerance = 0.03

// checkPicture makes sure the download is a picture in the requested
// proportions before it is cached under a key that promises them. A custom
// workflow may upscale, so the size itself is free, the shape is not.
func checkPicture(data []byte, w, h int) (string, error) {
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return "", fmt.Errorf("%w: the downloaded file is not a PNG or JPEG picture: %w", ErrGeneration, err)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return "", fmt.Errorf("%w: empty picture", ErrGeneration)
	}
	if w > 0 && h > 0 {
		want := float64(w) / float64(h)
		got := float64(cfg.Width) / float64(cfg.Height)
		if math.Abs(got/want-1) > aspectTolerance {
			return "", fmt.Errorf("%w: picture is %d×%d, not in the requested %d×%d proportions; check the workflow's size",
				ErrGeneration, cfg.Width, cfg.Height, w, h)
		}
	}
	return "image/" + format, nil
}

func (c *Client) generate(ctx context.Context, graph map[string]any) ([]byte, error) {
	id, err := c.submit(ctx, graph)
	if err != nil {
		return nil, err
	}
	// The prompt id is how to find this picture in ComfyUI's own log.
	attrs := []slog.Attr{slog.String("provider", c.name), slog.String("prompt_id", id)}
	c.log.LogAttrs(ctx, slog.LevelDebug, "workflow queued", attrs...)
	start := time.Now()
	img, err := c.wait(ctx, id, saveImageNodes(graph))
	attrs = append(attrs, slog.Duration("duration", time.Since(start)))
	if err != nil {
		c.log.LogAttrs(ctx, slog.LevelWarn, "workflow not finished", append(attrs, slog.Any("error", ports.LogError(err)))...)
		// The caller will not collect this prompt, so drop it from the queue
		// whether the context is done or the history itself failed. view
		// runs only after a finished prompt, so a download error has
		// nothing left to abandon.
		c.abandon(ctx, id)
		return nil, err
	}
	c.log.LogAttrs(ctx, slog.LevelDebug, "workflow finished", attrs...)
	return c.view(ctx, img)
}

// abandon removes a prompt the caller will not collect from ComfyUI's
// queue, so the GPU does not draw a picture nobody waits for. It is best
// effort. The delete runs on a short context of its own, so it still goes
// out when ctx is already done. A prompt that is already running finishes:
// /interrupt would stop whatever runs, possibly someone else's job.
func (c *Client) abandon(ctx context.Context, id string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	body, err := json.Marshal(map[string][]string{"delete": {id}})
	if err != nil {
		return
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint("queue", nil), bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		// Nobody else reports it, and the GPU may still draw the picture.
		c.log.LogAttrs(ctx, slog.LevelWarn, "abandoned workflow stays queued", slog.String("provider", c.name),
			slog.String("prompt_id", id), slog.Any("error", ports.LogError(err)))
		return
	}
	_ = resp.Body.Close() // nothing to do if the cleanup itself fails
}

// submit queues the graph and returns its prompt id. A retried submit
// after a lost response may queue the graph twice; locally that costs GPU
// time, not money, and the first finished copy is used.
func (c *Client) submit(ctx context.Context, graph map[string]any) (string, error) {
	body, err := json.Marshal(map[string]any{"prompt": graph, "client_id": "rm2v"})
	if err != nil {
		return "", fmt.Errorf("encode workflow: %w", err)
	}
	resp, err := c.do(ctx, "queue prompt", func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint("prompt", nil), bytes.NewReader(body))
		if err == nil {
			req.Header.Set("Content-Type", "application/json")
		}
		return req, err
	})
	var se *statusError
	if errors.As(err, &se) && se.code == http.StatusBadRequest {
		return "", fmt.Errorf("%w: %w", ErrWorkflow, describeNodeErrors(se.body))
	}
	if err != nil {
		return "", err
	}
	var queued struct {
		PromptID string `json:"prompt_id"`
	}
	if err := json.Unmarshal(resp, &queued); err != nil || queued.PromptID == "" {
		return "", unexpectedResponse("queue prompt", resp)
	}
	return queued.PromptID, nil
}

type imageRef struct {
	Filename  string `json:"filename"`
	Subfolder string `json:"subfolder"`
	Type      string `json:"type"`
}

type historyEntry struct {
	Outputs map[string]struct {
		Images []imageRef `json:"images"`
	} `json:"outputs"`
	Status struct {
		StatusStr string              `json:"status_str"`
		Completed bool                `json:"completed"`
		Messages  [][]json.RawMessage `json:"messages"`
	} `json:"status"`
}

// saveImageNodes are the ids of SaveImage nodes in the workflow that was
// submitted. History is accepted only from these nodes: class_type is what
// marks a SaveImage, not the order of the output ids.
func saveImageNodes(graph map[string]any) map[string]struct{} {
	nodes := make(map[string]struct{})
	for id, raw := range graph {
		node, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if node["class_type"] == "SaveImage" {
			nodes[id] = struct{}{}
		}
	}
	return nodes
}

// wait polls the history until the prompt finished and returns the image
// written by its SaveImage node. New allows exactly one such node, so this
// does not choose among several. Another node's output is not a result.
// No image from that node is an error.
func (c *Client) wait(ctx context.Context, id string, saveNodes map[string]struct{}) (imageRef, error) {
	for {
		resp, err := c.do(ctx, "poll history", func() (*http.Request, error) {
			return http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint("history/"+url.PathEscape(id), nil), nil)
		})
		if err != nil {
			return imageRef{}, err
		}
		var history map[string]historyEntry
		if err := json.Unmarshal(resp, &history); err != nil {
			return imageRef{}, unexpectedResponse("poll history", resp)
		}
		if e, ok := history[id]; ok {
			if e.Status.StatusStr == "error" {
				return imageRef{}, fmt.Errorf("%w: prompt %s: %w", ErrGeneration, id, describeExecutionError(e.Status.Messages))
			}
			if e.Status.Completed {
				for n, out := range e.Outputs {
					if _, ok := saveNodes[n]; !ok {
						continue
					}
					for _, img := range out.Images {
						if img.Type == "output" { // SaveImage; PreviewImage writes "temp"
							return img, nil
						}
					}
				}
				return imageRef{}, fmt.Errorf("%w: prompt %s finished without a saved image (no SaveImage output)", ErrGeneration, id)
			}
		}
		if err := sleep(ctx, c.cfg.PollInterval); err != nil {
			return imageRef{}, fmt.Errorf("wait for prompt %s: %w", id, err)
		}
	}
}

// view downloads a finished picture; run checks that it is one.
func (c *Client) view(ctx context.Context, img imageRef) ([]byte, error) {
	q := url.Values{"filename": {img.Filename}, "subfolder": {img.Subfolder}, "type": {img.Type}}
	data, err := c.do(ctx, "download image", func() (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint("view", q), nil)
	})
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("%w: empty image %s", ErrGeneration, img.Filename)
	}
	return data, nil
}

// upload stores a reference in ComfyUI's input folder under a
// content-addressed name, so repeated uploads overwrite the same file.
func (c *Client) upload(ctx context.Context, data []byte) (string, error) {
	sum := sha256.Sum256(data)
	filename := "rm2v-ref-" + hex.EncodeToString(sum[:8]) + ".png"
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("image", filename)
	if err == nil {
		_, err = fw.Write(data)
	}
	if err == nil {
		err = mw.WriteField("overwrite", "true")
	}
	if err == nil {
		err = mw.Close()
	}
	if err != nil {
		return "", fmt.Errorf("upload reference: encode: %w", err)
	}
	body := buf.Bytes()
	resp, err := c.do(ctx, "upload reference", func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint("upload/image", nil), bytes.NewReader(body))
		if err == nil {
			req.Header.Set("Content-Type", mw.FormDataContentType())
		}
		return req, err
	})
	if err != nil {
		return "", err
	}
	var up struct {
		Name      string `json:"name"`
		Subfolder string `json:"subfolder"`
	}
	if err := json.Unmarshal(resp, &up); err != nil || up.Name == "" {
		return "", unexpectedResponse("upload reference", resp)
	}
	if up.Subfolder != "" {
		return path.Join(up.Subfolder, up.Name), nil
	}
	return up.Name, nil
}

func (c *Client) endpoint(p string, q url.Values) string {
	u := *c.base
	u.Path = strings.TrimSuffix(u.Path, "/") + "/" + p
	u.RawQuery = q.Encode()
	return u.String()
}

// statusError is a non-2xx answer from ComfyUI.
type statusError struct {
	op   string
	code int
	body []byte
}

func (e *statusError) Error() string {
	return fmt.Sprintf("%s: HTTP %d: %s", e.op, e.code, snippet(e.body))
}

// LogText leaves out the body: ComfyUI may quote the prompt in it.
func (e *statusError) LogText() string { return fmt.Sprintf("%s: HTTP %d", e.op, e.code) }

func unexpectedResponse(op string, body []byte) error {
	return ports.HideFromLog(fmt.Errorf("%s: unexpected response %q", op, snippet(body)), op+": unexpected response")
}

// do sends a request, retrying network errors, 429 and 5xx up to
// Config.Attempts times with doubling pauses. Other 4xx answers are final.
// newReq builds a fresh request per attempt because a body can be read once.
func (c *Client) do(ctx context.Context, op string, newReq func() (*http.Request, error)) ([]byte, error) {
	var last error
	for attempt := 1; attempt <= c.cfg.Attempts; attempt++ {
		if attempt > 1 {
			c.log.LogAttrs(ctx, slog.LevelWarn, "provider request failed", slog.String("provider", c.name),
				slog.Int("attempt", attempt-1), slog.Bool("retry", true), slog.Any("error", ports.LogError(last)))
			if err := sleep(ctx, c.cfg.Backoff<<(attempt-2)); err != nil {
				return nil, fmt.Errorf("%s: %w (last error: %w)", op, err, last)
			}
		}
		req, err := newReq()
		if err != nil {
			return nil, fmt.Errorf("%s: build request: %w", op, err)
		}
		resp, err := c.http.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, fmt.Errorf("%s: %w", op, ctx.Err())
			}
			last = fmt.Errorf("%s: %w", op, err)
			continue
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, int64(c.cfg.MaxBytes)+1))
		closeErr := resp.Body.Close()
		if err := errors.Join(readErr, closeErr); err != nil {
			last = fmt.Errorf("%s: read response: %w", op, err)
			continue
		}
		if len(body) > c.cfg.MaxBytes {
			return nil, fmt.Errorf("%s: response is larger than %d bytes", op, c.cfg.MaxBytes)
		}
		switch code := resp.StatusCode; {
		case code >= 200 && code < 300:
			return body, nil
		case code == http.StatusTooManyRequests || code >= 500:
			last = &statusError{op: op, code: code, body: body}
		default:
			return nil, &statusError{op: op, code: code, body: body}
		}
	}
	return nil, fmt.Errorf("gave up after %d attempts: %w", c.cfg.Attempts, last)
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// seedOf derives a stable seed from the inputs, so the same request draws
// the same picture and the cache stays honest.
func seedOf(parts ...[]byte) int64 {
	h := sha256.New()
	for _, p := range parts {
		h.Write(p)
		h.Write([]byte{0})
	}
	return int64(binary.BigEndian.Uint32(h.Sum(nil)[:4]))
}

func snippet(b []byte) string {
	const n = 300
	s := strings.TrimSpace(string(b))
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

// describeNodeErrors turns a /prompt validation answer into one line that
// names the failing node, e.g. a checkpoint file that is not installed. The
// details may quote the node's input, so the log gets only the nodes.
func describeNodeErrors(body []byte) error {
	var v struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
		NodeErrors map[string]struct {
			ClassType string `json:"class_type"`
			Errors    []struct {
				Message string `json:"message"`
				Details string `json:"details"`
			} `json:"errors"`
		} `json:"node_errors"`
	}
	if err := json.Unmarshal(body, &v); err != nil {
		return ports.HideFromLog(errors.New(snippet(body)), "HTTP 400")
	}
	ids := make([]string, 0, len(v.NodeErrors))
	for id := range v.NodeErrors {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	parts := []string{v.Error.Message}
	nodes := []string{"HTTP 400"}
	for _, id := range ids {
		ne := v.NodeErrors[id]
		nodes = append(nodes, fmt.Sprintf("node %s (%s)", id, ne.ClassType))
		for _, e := range ne.Errors {
			parts = append(parts, fmt.Sprintf("node %s (%s): %s: %s", id, ne.ClassType, e.Message, e.Details))
		}
	}
	return ports.HideFromLog(errors.New(snippet([]byte(strings.Join(parts, "; ")))), snippet([]byte(strings.Join(nodes, "; "))))
}

// describeExecutionError finds the execution_error event in a history entry.
// The exception message may quote the node's input, so the log gets only the
// node and the exception type.
func describeExecutionError(messages [][]json.RawMessage) error {
	for _, m := range messages {
		if len(m) != 2 {
			continue
		}
		var event string
		if json.Unmarshal(m[0], &event) != nil || event != "execution_error" {
			continue
		}
		var e struct {
			NodeID    string `json:"node_id"`
			NodeType  string `json:"node_type"`
			Type      string `json:"exception_type"`
			Exception string `json:"exception_message"`
		}
		if json.Unmarshal(m[1], &e) == nil {
			where := fmt.Sprintf("node %s (%s): %s", e.NodeID, e.NodeType, e.Type)
			return ports.HideFromLog(errors.New(snippet([]byte(where+": "+strings.TrimSpace(e.Exception)))), snippet([]byte(where)))
		}
	}
	return errors.New("no error details in history")
}
