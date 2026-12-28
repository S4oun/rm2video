package comfyui

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	_ "image/jpeg" // decode JPEG references
	"image/png"
	"strings"

	"rm2video/internal/ports"
)

// Fixed prompt text is part of the provider name and thus of cache keys.
// Bump promptVersion when changing how keyframePrompt assembles a prompt.
const (
	promptVersion  = "1"
	negativePrompt = "lowres, worst quality, bad anatomy, bad hands, extra fingers, text, watermark, signature, blurry"
	sheetLead      = "character reference sheet, one character, full body, front view, side view, back view, neutral pose, plain white background"
)

func sheetPrompt(req ports.CharacterSheetRequest) string {
	return joinPrompt(sheetLead, req.Appearance, req.Style)
}

// keyframePrompt describes the shot. Character names mean nothing to an
// image model, so only their appearance goes in.
func keyframePrompt(req ports.KeyframeRequest) string {
	parts := []string{req.Style}
	if req.Shot.Camera != "" {
		parts = append(parts, req.Shot.Camera+" shot")
	}
	parts = append(parts, req.Shot.Action)
	if req.Shot.Mood != "" {
		parts = append(parts, req.Shot.Mood+" mood")
	}
	for _, c := range req.Characters {
		parts = append(parts, c.Appearance)
	}
	return joinPrompt(parts...)
}

func joinPrompt(parts ...string) string {
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, ", ")
}

// placeholders a template may use, and whether each workflow requires one.
var required = map[string][]string{
	wfSheet:       {"$prompt"},
	wfKeyframe:    {"$prompt"},
	wfKeyframeRef: {"$prompt", "$ref_image"},
	wfDual:        {"$prompt_base", "$prompt_left", "$prompt_right", "$ref_image_left", "$ref_image_right"},
}

// checkTemplate fills a template with sample values to catch a broken
// workflow at startup instead of after the first generation is queued.
func checkTemplate(name string, raw []byte) error {
	vars := map[string]any{
		"$negative": "n", "$checkpoint": "c", "$seed": 1, "$width": 8, "$height": 8,
	}
	for _, p := range required[name] {
		vars[p] = "x"
	}
	used := map[string]bool{}
	graph, err := fillUsed(raw, vars, used)
	if err != nil {
		return fmt.Errorf("comfyui: workflow %s: %w", name, err)
	}
	for _, p := range required[name] {
		if !used[p] {
			return fmt.Errorf("comfyui: workflow %s does not use %s", name, p)
		}
	}
	// The result is this one node's image. Another saver (SaveImageWebsocket,
	// WAS Image Save, …) does not count: class_type must be exactly SaveImage.
	if n := len(saveImageNodes(graph)); n != 1 {
		return fmt.Errorf("comfyui: workflow %s must contain exactly one SaveImage node, found %d", name, n)
	}
	return nil
}

// fill parses an API-format workflow and replaces every string value that
// is a known $placeholder with its value. An unknown placeholder is an
// error rather than a literal, so a typo cannot silently drop the prompt.
func fill(raw []byte, vars map[string]any) (map[string]any, error) {
	return fillUsed(raw, vars, map[string]bool{})
}

func fillUsed(raw []byte, vars map[string]any, used map[string]bool) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber() // keep numbers such as cfg 6.0 as written
	var graph map[string]any
	if err := dec.Decode(&graph); err != nil {
		return nil, fmt.Errorf("parse: %w", err)
	}
	if len(graph) == 0 {
		return nil, errors.New("workflow is empty")
	}
	if err := substitute(graph, vars, used); err != nil {
		return nil, err
	}
	return graph, nil
}

func substitute(v any, vars map[string]any, used map[string]bool) error {
	replace := func(x any) (any, error) {
		s, ok := x.(string)
		if !ok || !strings.HasPrefix(s, "$") {
			return x, substitute(x, vars, used)
		}
		val, ok := vars[s]
		if !ok {
			return nil, fmt.Errorf("unknown placeholder %s", s)
		}
		used[s] = true
		return val, nil
	}
	switch t := v.(type) {
	case map[string]any:
		for k, x := range t {
			r, err := replace(x)
			if err != nil {
				return err
			}
			t[k] = r
		}
	case []any:
		for i, x := range t {
			r, err := replace(x)
			if err != nil {
				return err
			}
			t[i] = r
		}
	}
	return nil
}

// composeRefs turns the references of a shot into the one picture the
// workflow takes. A single reference is passed as is; several are decoded
// and placed side by side on white, which IP-Adapter reads as one subject
// sheet. Only PNG and JPEG can be combined.
func composeRefs(refs []ports.RefImage) ([]byte, error) {
	if len(refs) == 1 {
		return refs[0].Data, nil
	}
	imgs := make([]image.Image, 0, len(refs))
	width, height := 0, 0
	for _, r := range refs {
		img, _, err := image.Decode(bytes.NewReader(r.Data))
		if err != nil {
			return nil, fmt.Errorf("decode reference of %s: %w", r.CharacterID, err)
		}
		b := img.Bounds()
		width += b.Dx()
		height = max(height, b.Dy())
		imgs = append(imgs, img)
	}
	canvas := image.NewRGBA(image.Rect(0, 0, width, height))
	draw.Draw(canvas, canvas.Bounds(), &image.Uniform{C: color.White}, image.Point{}, draw.Src)
	x := 0
	for _, img := range imgs {
		b := img.Bounds()
		draw.Draw(canvas, image.Rect(x, 0, x+b.Dx(), b.Dy()), img, b.Min, draw.Over)
		x += b.Dx()
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, canvas); err != nil {
		return nil, fmt.Errorf("encode combined reference: %w", err)
	}
	return buf.Bytes(), nil
}
