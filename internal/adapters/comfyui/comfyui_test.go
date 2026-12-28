package comfyui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"rm2video/internal/domain"
	"rm2video/internal/ports"
)

// reply is one scripted answer: a status and a body, either a recorded
// file in testdata or an inline body.
type reply struct {
	status int
	file   string
	body   string // used when file is empty
}

// comfy is a scripted ComfyUI. Each route answers with its replies in
// order and repeats the last one; it records what the adapter sent.
type comfy struct {
	t       *testing.T
	mu      sync.Mutex
	script  map[string][]reply
	calls   map[string]int
	graphs  []map[string]any
	upload  [][]byte
	deleted []string                 // prompt ids removed from the queue
	image   []byte                   // served by /view; nil means a PNG of the requested size / 64
	images  map[string][]byte        // when set, /view serves these bytes by filename
	served  []byte                   // what /view last served
	views   []string                 // filenames requested from /view, in order
	delay   map[string]time.Duration // per route, before answering
	// onHistory runs on every /history poll, after /prompt has answered,
	// so a test can cancel at a known point instead of racing a deadline.
	onHistory func()
}

func newComfy(t *testing.T, script map[string][]reply) (*comfy, *httptest.Server) {
	t.Helper()
	c := &comfy{t: t, script: script, calls: map[string]int{}}
	srv := httptest.NewServer(http.HandlerFunc(c.serve))
	t.Cleanup(srv.Close)
	return c, srv
}

func (c *comfy) serve(w http.ResponseWriter, r *http.Request) {
	route := r.URL.Path
	if strings.HasPrefix(route, "/history/") {
		route = "/history"
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	n := c.calls[route]
	c.calls[route]++
	if route == "/history" && c.onHistory != nil {
		c.onHistory()
	}

	switch route {
	case "/prompt":
		var body struct {
			Prompt map[string]any `json:"prompt"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			c.t.Errorf("prompt body: %v", err)
		}
		c.graphs = append(c.graphs, body.Prompt)
	case "/queue":
		var body struct {
			Delete []string `json:"delete"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			c.t.Errorf("queue body: %v", err)
		}
		c.deleted = append(c.deleted, body.Delete...)
	case "/upload/image":
		f, _, err := r.FormFile("image")
		if err != nil {
			c.t.Errorf("upload: %v", err)
			break
		}
		data, _ := io.ReadAll(f)
		c.upload = append(c.upload, data)
		if r.FormValue("overwrite") != "true" {
			c.t.Error("upload must overwrite: names are content-addressed")
		}
	case "/view":
		name := r.URL.Query().Get("filename")
		c.views = append(c.views, name)
		switch {
		case c.images != nil:
			if _, ok := c.images[name]; !ok || r.URL.Query().Get("type") != "output" {
				c.t.Errorf("view of unexpected image %s", r.URL.RawQuery)
			}
		case name != "rm2v_keyframe_00001_.png" || r.URL.Query().Get("type") != "output":
			c.t.Errorf("view of unexpected image %s", r.URL.RawQuery)
		}
	}

	// The body is finished first: the server only notices a client that
	// gave up once the request body has been read to EOF. The wait then
	// ends with that disconnect, so cleanup does not sit out the delay.
	if d := c.delay[route]; d > 0 {
		_, _ = io.Copy(io.Discard, r.Body)
		c.mu.Unlock()
		timer := time.NewTimer(d)
		canceled := false
		select {
		case <-timer.C:
		case <-r.Context().Done():
			timer.Stop()
			canceled = true
		}
		c.mu.Lock()
		if canceled {
			return
		}
	}

	replies := c.script[route]
	if len(replies) == 0 {
		c.t.Errorf("unexpected call %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
		return
	}
	rep := replies[min(n, len(replies)-1)]
	if rep.status == 0 {
		rep.status = http.StatusOK
	}
	if route == "/view" && rep.status == http.StatusOK {
		if c.images != nil {
			data, ok := c.images[r.URL.Query().Get("filename")]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			c.served = data
		} else {
			c.served = c.image
			if c.served == nil {
				c.served = c.latentPNG()
			}
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(c.served)
		return
	}
	var body []byte
	if rep.file != "" {
		var err error
		if body, err = os.ReadFile(filepath.Join("testdata", rep.file)); err != nil {
			c.t.Errorf("recorded response: %v", err) // not Fatal: this is the server goroutine
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
	} else if rep.body != "" {
		body = []byte(rep.body)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(rep.status)
	_, _ = w.Write(body)
}

// latentPNG draws a small PNG in the proportions the last workflow asked
// for, as ComfyUI would at full size.
func (c *comfy) latentPNG() []byte {
	w, h := 64.0, 64.0
	if n := len(c.graphs); n > 0 {
		for _, v := range c.graphs[n-1] {
			node, _ := v.(map[string]any)
			if node["class_type"] == "EmptyLatentImage" {
				in, _ := node["inputs"].(map[string]any)
				w, _ = in["width"].(float64)
				h, _ = in["height"].(float64)
			}
		}
	}
	return pngBytes(c.t, int(w)/64, int(h)/64)
}

func (c *comfy) count(route string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls[route]
}

// happy is the script of a generation that is queued, runs for one poll
// and succeeds.
func happy() map[string][]reply {
	return map[string][]reply{
		"/prompt":       {{file: "prompt_queued.json"}},
		"/history":      {{file: "history_pending.json"}, {file: "history_success.json"}},
		"/view":         {{}},
		"/upload/image": {{file: "upload_ok.json"}},
		"/queue":        {{}},
	}
}

func newClient(t *testing.T, url string, mod ...func(*Config)) *Client {
	t.Helper()
	cfg := Config{
		URL: url, Checkpoint: "animagine-xl-4.0.safetensors",
		Backoff: time.Millisecond, PollInterval: time.Millisecond, Timeout: 5 * time.Second,
	}
	for _, m := range mod {
		m(&cfg)
	}
	c, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func pngBytes(t *testing.T, w, h int) []byte {
	t.Helper()
	return coloredPNG(t, w, h, 0x80)
}

func coloredPNG(t *testing.T, w, h int, px byte) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for i := range img.Pix {
		img.Pix[i] = px
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func shot(take int) domain.Shot {
	return domain.Shot{ID: "sh1", Camera: "close-up", Action: "girl waits at the gate", Mood: "calm", Tier: domain.TierStillMotion, Take: take}
}

// node returns the inputs of the first node of the given class.
func node(t *testing.T, graph map[string]any, class string) map[string]any {
	t.Helper()
	for _, v := range graph {
		n, _ := v.(map[string]any)
		if n["class_type"] == class {
			in, _ := n["inputs"].(map[string]any)
			return in
		}
	}
	return nil
}

func TestCharacterSheet(t *testing.T) {
	fc, srv := newComfy(t, happy())
	c := newClient(t, srv.URL)
	out, err := c.CharacterSheet(context.Background(), ports.CharacterSheetRequest{
		Appearance: "short silver hair, red scarf", Style: "modern seinen anime",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out.Data, fc.served) || out.ContentType != "image/png" {
		t.Errorf("got %d bytes of %s, want the served png", len(out.Data), out.ContentType)
	}
	if out.CostUSD != 0 || out.Provider != c.Name() || !strings.HasPrefix(out.Provider, "comfyui/animagine-xl-4.0.safetensors/") {
		t.Errorf("provider %q cost %v", out.Provider, out.CostUSD)
	}
	if fc.count("/history") != 2 {
		t.Errorf("want one pending poll and one done, got %d polls", fc.count("/history"))
	}
	g := fc.graphs[0]
	if ck := node(t, g, "CheckpointLoaderSimple"); ck["ckpt_name"] != "animagine-xl-4.0.safetensors" {
		t.Errorf("checkpoint = %v", ck["ckpt_name"])
	}
	if lat := node(t, g, "EmptyLatentImage"); lat["width"] != float64(1536) || lat["height"] != float64(1024) {
		t.Errorf("sheet size %v×%v", lat["width"], lat["height"])
	}
	var prompts []string
	for _, v := range g {
		if n := v.(map[string]any); n["class_type"] == "CLIPTextEncode" {
			prompts = append(prompts, n["inputs"].(map[string]any)["text"].(string))
		}
	}
	joined := strings.Join(prompts, "|")
	for _, want := range []string{"character reference sheet", "red scarf", "modern seinen anime", "watermark"} {
		if !strings.Contains(joined, want) {
			t.Errorf("prompts %q miss %q", joined, want)
		}
	}
	if _, ok := node(t, g, "KSampler")["seed"].(float64); !ok {
		t.Errorf("seed must be a number, got %#v", node(t, g, "KSampler")["seed"])
	}
	if node(t, g, "LoadImage") != nil {
		t.Error("a sheet has no reference to load")
	}
}

func TestKeyframeReferences(t *testing.T) {
	a, b := pngBytes(t, 3, 5), pngBytes(t, 2, 4)
	tests := []struct {
		name      string
		refs      []ports.RefImage
		wantWidth int // of the uploaded picture; 0 means no upload
	}{
		{name: "no references", refs: nil},
		{name: "one reference is uploaded as is", refs: []ports.RefImage{{CharacterID: "char-1", Data: a}}, wantWidth: 3},
		{name: "two are joined side by side", refs: []ports.RefImage{{CharacterID: "char-1", Data: a}, {CharacterID: "char-2", Data: b}}, wantWidth: 5},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fc, srv := newComfy(t, happy())
			c := newClient(t, srv.URL)
			_, err := c.Keyframe(context.Background(), ports.KeyframeRequest{
				Shot: shot(0), Style: "anime", Aspect: domain.AspectVertical, References: tc.refs,
				Characters: []domain.Character{{ID: "char-1", Name: "Аки", Appearance: "red scarf"}},
			})
			if err != nil {
				t.Fatal(err)
			}
			load := node(t, fc.graphs[0], "LoadImage")
			if tc.wantWidth == 0 {
				if len(fc.upload) != 0 || load != nil {
					t.Fatalf("no references: want the plain workflow, got %d uploads, LoadImage %v", len(fc.upload), load)
				}
				return
			}
			if len(fc.upload) != 1 || load["image"] != "rm2v-ref-0123456789abcdef.png" {
				t.Fatalf("want one upload used by LoadImage, got %d uploads, LoadImage %v", len(fc.upload), load)
			}
			if node(t, fc.graphs[0], "IPAdapter") == nil {
				t.Error("references must go through IP-Adapter")
			}
			img, err := png.Decode(bytes.NewReader(fc.upload[0]))
			if err != nil {
				t.Fatal(err)
			}
			if w := img.Bounds().Dx(); w != tc.wantWidth {
				t.Errorf("uploaded reference is %d px wide, want %d", w, tc.wantWidth)
			}
			if len(tc.refs) == 2 && img.At(4, 4) != (color.RGBA{255, 255, 255, 255}) {
				t.Errorf("padding below the shorter reference must be white, got %v", img.At(4, 4))
			}
			if len(tc.refs) == 1 && !bytes.Equal(fc.upload[0], a) {
				t.Error("a single reference must be uploaded unchanged")
			}
		})
	}
}

func TestErrors(t *testing.T) {
	unavailable := reply{status: http.StatusServiceUnavailable}
	tests := []struct {
		name        string
		script      func(s map[string][]reply)
		timeout     time.Duration
		want        error // nil means success
		wantInError string
		wantPrompts int // /prompt calls made
	}{
		{
			name: "missing checkpoint is final",
			script: func(s map[string][]reply) {
				s["/prompt"] = []reply{{status: 400, file: "prompt_missing_checkpoint.json"}}
			},
			want:        ErrWorkflow,
			wantInError: "node 4 (CheckpointLoaderSimple): Value not in list: ckpt_name: 'missing.safetensors'",
			wantPrompts: 1,
		},
		{
			name:        "out of memory while running",
			script:      func(s map[string][]reply) { s["/history"] = []reply{{file: "history_oom.json"}} },
			want:        ErrGeneration,
			wantInError: "node 3 (KSampler): torch.OutOfMemoryError",
			wantPrompts: 1,
		},
		{
			name: "busy server recovers within the attempts",
			script: func(s map[string][]reply) {
				s["/prompt"] = []reply{unavailable, unavailable, {file: "prompt_queued.json"}}
			},
			wantPrompts: 3,
		},
		{
			name:        "busy server gives up after the attempts",
			script:      func(s map[string][]reply) { s["/prompt"] = []reply{unavailable} },
			wantInError: "gave up after 3 attempts: queue prompt: HTTP 503",
			wantPrompts: 3,
		},
		{
			name:        "rate limit is retried",
			script:      func(s map[string][]reply) { s["/prompt"] = []reply{{status: 429}, {file: "prompt_queued.json"}} },
			wantPrompts: 2,
		},
		{
			name:        "never finishes",
			script:      func(s map[string][]reply) { s["/history"] = []reply{{file: "history_pending.json"}} },
			timeout:     300 * time.Millisecond, // ample for /prompt to answer first
			want:        ErrTimeout,
			wantPrompts: 1,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := happy()
			tc.script(s)
			fc, srv := newComfy(t, s)
			c := newClient(t, srv.URL, func(cfg *Config) {
				if tc.timeout > 0 {
					cfg.Timeout = tc.timeout
				}
			})
			_, err := c.Keyframe(context.Background(), ports.KeyframeRequest{Shot: shot(0), Style: "anime", Aspect: domain.AspectVertical})
			switch {
			case tc.want == nil && tc.wantInError == "" && err != nil:
				t.Fatalf("want success, got %v", err)
			case tc.want != nil && !errors.Is(err, tc.want):
				t.Fatalf("want %v, got %v", tc.want, err)
			case tc.wantInError != "" && (err == nil || !strings.Contains(err.Error(), tc.wantInError)):
				t.Fatalf("error %v does not contain %q", err, tc.wantInError)
			}
			if err != nil && !strings.Contains(err.Error(), "shot sh1") {
				t.Errorf("error must name the shot: %v", err)
			}
			if errors.Is(tc.want, ErrTimeout) && len(fc.deleted) != 1 {
				t.Errorf("a timed-out prompt must leave the queue, deleted %v", fc.deleted)
			}
			if got := fc.count("/prompt"); got != tc.wantPrompts {
				t.Errorf("/prompt called %d times, want %d", got, tc.wantPrompts)
			}
		})
	}
}

func TestServerDownIsRetriedThenReported(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close() // nothing listens there now
	c := newClient(t, url)
	_, err := c.CharacterSheet(context.Background(), ports.CharacterSheetRequest{Appearance: "a"})
	if err == nil || !strings.Contains(err.Error(), "gave up after 3 attempts") {
		t.Fatalf("want a give-up after 3 attempts, got %v", err)
	}
}

func TestCancelledContextStopsWaiting(t *testing.T) {
	s := happy()
	s["/history"] = []reply{{file: "history_pending.json"}}
	fc, srv := newComfy(t, s)
	c := newClient(t, srv.URL)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fc.onHistory = cancel // the prompt is queued by now
	_, err := c.CharacterSheet(ctx, ports.CharacterSheetRequest{Appearance: "a"})
	if !errors.Is(err, context.Canceled) || errors.Is(err, ErrTimeout) {
		t.Fatalf("the caller's cancel is not the adapter's timeout: got %v", err)
	}
	if len(fc.deleted) != 1 || fc.deleted[0] != "5d2c7f0e-9a41-4c8e-b3a2-1f0e6d9c4b17" {
		t.Errorf("an abandoned prompt must leave the queue, deleted %v", fc.deleted)
	}
}

// A picture cut at the size limit would be cached as if complete.
func TestOversizedImageIsAnErrorNotATruncatedPicture(t *testing.T) {
	fc, srv := newComfy(t, happy())
	fc.image = bytes.Repeat([]byte{0x89}, 4096)
	c := newClient(t, srv.URL, func(cfg *Config) { cfg.MaxBytes = 2048 }) // recorded JSON fits
	out, err := c.CharacterSheet(context.Background(), ports.CharacterSheetRequest{Appearance: "a"})
	if err == nil || !strings.Contains(err.Error(), "larger than 2048 bytes") {
		t.Fatalf("want a size error, got %v (%d bytes)", err, len(out.Data))
	}
	if fc.count("/view") != 1 {
		t.Errorf("an oversized answer is final, /view called %d times", fc.count("/view"))
	}
}

// One slow HTTP request is not the workflow running out of time.
func TestRequestTimeoutIsNotWorkflowTimeout(t *testing.T) {
	fc, srv := newComfy(t, happy())
	fc.delay = map[string]time.Duration{"/view": 200 * time.Millisecond}
	c := newClient(t, srv.URL, func(cfg *Config) {
		cfg.HTTP = &http.Client{Timeout: 20 * time.Millisecond}
		cfg.Attempts = 1
	})
	_, err := c.CharacterSheet(context.Background(), ports.CharacterSheetRequest{Appearance: "a"})
	if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrTimeout) || !strings.Contains(err.Error(), "download image") {
		t.Fatalf("want the download's own timeout, not ErrTimeout, got %v", err)
	}
}

// historyOutputs is a finished /history body whose prompt id matches
// testdata/prompt_queued.json. Every listed node carries one image of
// type "output"; the filename is what /view will be asked for.
func historyOutputs(t *testing.T, files map[string]string) string {
	t.Helper()
	outputs := make(map[string]any, len(files))
	for id, name := range files {
		outputs[id] = map[string]any{
			"images": []any{map[string]string{
				"filename": name, "subfolder": "", "type": "output",
			}},
		}
	}
	body, err := json.Marshal(map[string]any{
		"5d2c7f0e-9a41-4c8e-b3a2-1f0e6d9c4b17": map[string]any{
			"outputs": outputs,
			"status": map[string]any{
				"status_str": "success", "completed": true, "messages": []any{},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

// The built-in sheet workflow's SaveImage node is "9". A history that also
// returns an output image from node "10" must not win just because "10"
// sorts before "9" as a string. The picture is the SaveImage node's bytes.
func TestSaveImageNodeIsTheResult(t *testing.T) {
	// 24×16 is 1536×1024, the sheet size, scaled down; the ratio must pass.
	const (
		saveName  = "rm2v_sheet_00001_.png"   // node 9, class_type SaveImage
		otherName = "other_output_00001_.png" // node 10, some other output
	)
	save := coloredPNG(t, 24, 16, 0x11)
	other := coloredPNG(t, 24, 16, 0xee)
	if bytes.Equal(save, other) {
		t.Fatal("the two output images must differ")
	}

	t.Run("node 9 SaveImage beats node 10", func(t *testing.T) {
		s := happy()
		s["/history"] = []reply{{body: historyOutputs(t, map[string]string{
			"9": saveName, "10": otherName,
		})}}
		fc, srv := newComfy(t, s)
		fc.images = map[string][]byte{saveName: save, otherName: other}
		out, err := newClient(t, srv.URL).CharacterSheet(context.Background(), ports.CharacterSheetRequest{Appearance: "a"})
		if err != nil {
			t.Fatal(err)
		}
		n9, _ := fc.graphs[0]["9"].(map[string]any)
		if n9["class_type"] != "SaveImage" {
			t.Fatalf("built-in sheet workflow node 9 is %v, want SaveImage", n9["class_type"])
		}
		if n10, ok := fc.graphs[0]["10"]; ok {
			t.Fatalf("node 10 is an extra history output, not a node the adapter submitted: %v", n10)
		}
		if len(fc.views) != 1 || fc.views[0] != saveName || !bytes.Equal(out.Data, save) {
			t.Fatalf("got view %v and %d bytes; want SaveImage node 9 file %s (%d bytes), not node 10 file %s (%d bytes)",
				fc.views, len(out.Data), saveName, len(save), otherName, len(other))
		}
	})

	t.Run("no SaveImage output is an error", func(t *testing.T) {
		s := happy()
		s["/history"] = []reply{{body: historyOutputs(t, map[string]string{
			"10": otherName,
		})}}
		fc, srv := newComfy(t, s)
		fc.images = map[string][]byte{otherName: other}
		_, err := newClient(t, srv.URL).CharacterSheet(context.Background(), ports.CharacterSheetRequest{Appearance: "a"})
		if !errors.Is(err, ErrGeneration) || err == nil || !strings.Contains(err.Error(), "SaveImage") {
			t.Fatalf("want an error that no SaveImage output exists, got %v", err)
		}
		if len(fc.views) != 0 {
			t.Fatalf("must not download another node's image, viewed %v", fc.views)
		}
	})
}

func TestOnlySavedImagesAreResults(t *testing.T) {
	tests := []struct {
		history string
		wantErr error
	}{
		{"history_preview_and_save.json", nil},
		{"history_preview_only.json", ErrGeneration},
	}
	for _, tc := range tests {
		t.Run(tc.history, func(t *testing.T) {
			s := happy()
			s["/history"] = []reply{{file: tc.history}}
			_, srv := newComfy(t, s) // /view rejects any file but the SaveImage one
			_, err := newClient(t, srv.URL).CharacterSheet(context.Background(), ports.CharacterSheetRequest{Appearance: "a"})
			if !errors.Is(err, tc.wantErr) || (tc.wantErr == nil && err != nil) {
				t.Fatalf("want %v, got %v", tc.wantErr, err)
			}
		})
	}
}

// The same request draws the same picture; a new take draws a new one.
func TestSeedFollowsTheRequest(t *testing.T) {
	seedFor := func(take int) any {
		fc, srv := newComfy(t, happy())
		c := newClient(t, srv.URL)
		if _, err := c.Keyframe(context.Background(), ports.KeyframeRequest{Shot: shot(take), Style: "anime", Aspect: domain.AspectVertical}); err != nil {
			t.Fatal(err)
		}
		return node(t, fc.graphs[0], "KSampler")["seed"]
	}
	if a, b := seedFor(0), seedFor(0); a != b {
		t.Errorf("same request, seeds %v and %v", a, b)
	}
	if a, b := seedFor(0), seedFor(1); a == b {
		t.Errorf("a retake must change the seed, both are %v", a)
	}
}

func TestKeyframeSizeFollowsAspect(t *testing.T) {
	tests := []struct {
		aspect domain.AspectRatio
		w, h   float64
	}{
		{domain.AspectVertical, 768, 1344},
		{domain.AspectHorizontal, 1344, 768},
		{domain.AspectSquare, 1024, 1024},
	}
	for _, tc := range tests {
		fc, srv := newComfy(t, happy())
		c := newClient(t, srv.URL)
		if _, err := c.Keyframe(context.Background(), ports.KeyframeRequest{Shot: shot(0), Aspect: tc.aspect}); err != nil {
			t.Fatal(err)
		}
		lat := node(t, fc.graphs[0], "EmptyLatentImage")
		if lat["width"] != tc.w || lat["height"] != tc.h {
			t.Errorf("%s: drew %v×%v, want %v×%v", tc.aspect, lat["width"], lat["height"], tc.w, tc.h)
		}
	}

	fc, srv := newComfy(t, happy())
	_, err := newClient(t, srv.URL).Keyframe(context.Background(), ports.KeyframeRequest{Shot: shot(0)})
	if err == nil || !strings.Contains(err.Error(), "unsupported frame format") || fc.count("/prompt") != 0 {
		t.Errorf("a request without a frame format must fail before queueing: %v", err)
	}
}

func TestEstimatesAreZero(t *testing.T) {
	c := newClient(t, "http://127.0.0.1:8188")
	ctx := context.Background()
	k, err1 := c.EstimateKeyframe(ctx, ports.KeyframeRequest{})
	s, err2 := c.EstimateCharacterSheet(ctx, ports.CharacterSheetRequest{})
	if k != 0 || s != 0 || err1 != nil || err2 != nil {
		t.Errorf("local generation is free: got %v %v %v %v", k, s, err1, err2)
	}
}

func TestNewValidates(t *testing.T) {
	writeDir := func(t *testing.T, keyframeRef string) string {
		dir := t.TempDir()
		for _, name := range []string{"charsheet", "keyframe"} {
			raw, err := builtin.ReadFile("workflows/" + name + ".json")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, name+".json"), raw, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(dir, "keyframe_ref.json"), []byte(keyframeRef), 0o600); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	tests := []struct {
		name    string
		cfg     func(t *testing.T) Config
		wantErr string
	}{
		{"no checkpoint", func(*testing.T) Config { return Config{URL: "http://127.0.0.1:8188"} }, "checkpoint is required"},
		{"no scheme", func(*testing.T) Config { return Config{URL: "127.0.0.1:8188", Checkpoint: "c"} }, "invalid server URL"},
		{"missing workflow dir", func(t *testing.T) Config {
			return Config{URL: "http://h", Checkpoint: "c", WorkflowDir: filepath.Join(t.TempDir(), "nope")}
		}, "workflow charsheet"},
		{"reference ignored", func(t *testing.T) Config {
			return Config{URL: "http://h", Checkpoint: "c", WorkflowDir: writeDir(t, `{"1":{"class_type":"X","inputs":{"text":"$prompt"}}}`)}
		}, "does not use $ref_image"},
		{"typo in placeholder", func(t *testing.T) Config {
			return Config{URL: "http://h", Checkpoint: "c", WorkflowDir: writeDir(t, `{"1":{"inputs":{"text":"$promt","image":"$ref_image"}}}`)}
		}, "unknown placeholder $promt"},
		{"no SaveImage node", func(t *testing.T) Config {
			// SaveImageWebsocket is a different class; only the exact name counts.
			return Config{URL: "http://h", Checkpoint: "c", WorkflowDir: writeDir(t, `{"1":{"class_type":"SaveImageWebsocket","inputs":{"text":"$prompt","image":"$ref_image"}}}`)}
		}, "exactly one SaveImage node, found 0"},
		{"two SaveImage nodes", func(t *testing.T) Config {
			return Config{URL: "http://h", Checkpoint: "c", WorkflowDir: writeDir(t, `{"1":{"class_type":"SaveImage","inputs":{"text":"$prompt","image":"$ref_image"}},"2":{"class_type":"SaveImage","inputs":{}}}`)}
		}, "exactly one SaveImage node, found 2"},
		{"own workflows load", func(t *testing.T) Config {
			return Config{URL: "http://h", Checkpoint: "c", WorkflowDir: writeDir(t, `{"1":{"class_type":"SaveImage","inputs":{"text":"$prompt","image":"$ref_image"}}}`)}
		}, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := New(tc.cfg(t))
			if tc.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("want error with %q, got %v", tc.wantErr, err)
			}
		})
	}
}

// The provider name is in every cache key, so it must change with anything
// that changes the picture.
func TestNameChangesWithModelAndSize(t *testing.T) {
	base := newClient(t, "http://h").Name()
	other := map[string]string{
		"checkpoint": newClient(t, "http://h", func(c *Config) { c.Checkpoint = "other.safetensors" }).Name(),
		"size":       newClient(t, "http://h", func(c *Config) { c.SheetWidth = 1024 }).Name(),
	}
	for what, name := range other {
		if name == base {
			t.Errorf("changing the %s kept the name %s", what, name)
		}
	}
	if again := newClient(t, "http://other-host:8188").Name(); again != base {
		t.Errorf("the server address does not change the picture, yet the name changed: %s vs %s", again, base)
	}
}

// elsewhere is another host that must never be reached.
func elsewhere(t *testing.T) (*httptest.Server, *int) {
	t.Helper()
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits++
		_, _ = w.Write([]byte("INTERNAL-SECRET not a picture"))
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

// redirecting answers one route with a redirect to another host, the rest
// like ComfyUI.
func redirecting(t *testing.T, fc *comfy, route string, code int, to string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == route {
			http.Redirect(w, r, to+route, code)
			return
		}
		fc.serve(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// A redirect is never followed: it could carry a reference to another
// host, or bring back another host's body to be cached as the picture.
func TestRedirectsAreNotFollowed(t *testing.T) {
	tests := []struct {
		name, route string
		code        int
		refs        []ports.RefImage
	}{
		{"download", "/view", http.StatusFound, nil},
		{"reference upload", "/upload/image", http.StatusTemporaryRedirect, []ports.RefImage{{CharacterID: "char-1", Data: pngBytes(t, 3, 5)}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			other, hits := elsewhere(t)
			fc, _ := newComfy(t, happy())
			srv := redirecting(t, fc, tc.route, tc.code, other.URL)
			// The caller's own client follows redirects; the adapter must
			// not, and must not change the caller's client either.
			own := &http.Client{}
			c := newClient(t, srv.URL, func(cfg *Config) { cfg.HTTP = own })
			out, err := c.Keyframe(context.Background(), ports.KeyframeRequest{
				Shot: shot(0), Aspect: domain.AspectVertical, References: tc.refs,
			})
			if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("HTTP %d", tc.code)) {
				t.Fatalf("want the redirect as an error, got %v (%q)", err, out.Data)
			}
			if *hits != 0 {
				t.Errorf("the other host was reached %d times", *hits)
			}
			if own.CheckRedirect != nil {
				t.Error("the caller's HTTP client was modified")
			}
		})
	}
}

// Only a picture in the requested proportions may be cached under a key
// that promises them.
func TestDownloadMustBeAPictureOfTheFrame(t *testing.T) {
	tests := []struct {
		name  string
		image func(t *testing.T) []byte
		want  string
	}{
		{"not a picture", func(*testing.T) []byte { return []byte("<html>proxy error</html>") }, "not a PNG or JPEG picture"},
		{"square for a 9:16 frame", func(t *testing.T) []byte { return pngBytes(t, 16, 16) }, "not in the requested 768×1344 proportions"},
		{"upscaled 9:16 is fine", func(t *testing.T) []byte { return pngBytes(t, 24, 42) }, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fc, srv := newComfy(t, happy())
			fc.image = tc.image(t)
			_, err := newClient(t, srv.URL).Keyframe(context.Background(), ports.KeyframeRequest{Shot: shot(0), Aspect: domain.AspectVertical})
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if !errors.Is(err, ErrGeneration) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want ErrGeneration with %q, got %v", tc.want, err)
			}
		})
	}
}

// Server-supplied error text is cut before it reaches errors and the run
// journal.
func TestServerErrorTextIsBounded(t *testing.T) {
	long := strings.Repeat("x", 5000)
	nodeErr := fmt.Sprintf(`{"error":{"message":"bad"},"node_errors":{"4":{"class_type":"C","errors":[{"message":"m","details":"%s"}]}}}`, long)
	if got := describeNodeErrors([]byte(nodeErr)).Error(); len(got) > 400 {
		t.Errorf("node errors: %d bytes", len(got))
	}
	exec := [][]json.RawMessage{{json.RawMessage(`"execution_error"`), json.RawMessage(fmt.Sprintf(`{"exception_message":"%s"}`, long))}}
	if got := describeExecutionError(exec).Error(); len(got) > 400 {
		t.Errorf("execution error: %d bytes", len(got))
	}
}

// Uploading a reference is one HTTP call of the picture, so Config.Timeout
// bounds it the same way the queued workflow is bounded. The HTTP client
// timeout is deliberately longer than the server delay: only Config.Timeout
// can fail the call before the slow server answers.
func TestUploadReferenceIsBoundedByTimeout(t *testing.T) {
	const (
		timeout = 150 * time.Millisecond
		delay   = time.Second
	)
	fc, srv := newComfy(t, happy())
	fc.delay = map[string]time.Duration{"/upload/image": delay}
	c := newClient(t, srv.URL, func(cfg *Config) {
		cfg.Timeout = timeout
		cfg.Attempts = 1
		cfg.HTTP = &http.Client{Timeout: 30 * time.Second}
	})
	start := time.Now()
	_, err := c.Keyframe(context.Background(), ports.KeyframeRequest{
		Shot:       shot(0),
		Style:      "anime",
		Aspect:     domain.AspectVertical,
		References: []ports.RefImage{{CharacterID: "char-1", Data: pngBytes(t, 2, 2)}},
	})
	elapsed := time.Since(start)
	t.Logf("upload returned after %s: %v", elapsed, err)
	if err == nil || !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "upload reference") {
		t.Fatalf("slow upload must fail with the timeout, got %v after %s", err, elapsed)
	}
	if elapsed+25*time.Millisecond < timeout {
		t.Fatalf("upload returned in %s, before the %s timeout", elapsed, timeout)
	}
	if elapsed >= delay {
		t.Fatalf("upload waited %s for a server that answers in %s; Config.Timeout is %s", elapsed, delay, timeout)
	}
	if fc.count("/prompt") != 0 {
		t.Errorf("a timed-out upload must not queue a prompt, /prompt called %d times", fc.count("/prompt"))
	}
}

// A wait that fails for a reason other than the caller's context still
// leaves the prompt queued. The adapter has to drop it.
func TestWaitErrorAbandonsQueuedPrompt(t *testing.T) {
	s := happy()
	s["/history"] = []reply{{status: http.StatusBadRequest, body: "bad history"}}
	fc, srv := newComfy(t, s)
	c := newClient(t, srv.URL)
	_, err := c.CharacterSheet(context.Background(), ports.CharacterSheetRequest{Appearance: "a"})
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want a non-context wait error, got %v", err)
	}
	t.Logf("wait error %v; queue delete %v", err, fc.deleted)
	if len(fc.deleted) != 1 || fc.deleted[0] != "5d2c7f0e-9a41-4c8e-b3a2-1f0e6d9c4b17" {
		t.Errorf("a failed wait must abandon the queued prompt, deleted %v", fc.deleted)
	}
}
