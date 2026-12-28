package comfyui

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"rm2video/internal/domain"
	"rm2video/internal/ports"
)

// workflowDir is a directory with copies of the named built-in workflows.
func workflowDir(t *testing.T, names ...string) string {
	t.Helper()
	dir := t.TempDir()
	for _, name := range names {
		raw, err := builtin.ReadFile("workflows/" + name + ".json")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name+".json"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func withDual(cfg *Config) { cfg.DualPanel = true }

// inputs returns the inputs of a node by its id in the graph.
func inputs(t *testing.T, graph map[string]any, id string) map[string]any {
	t.Helper()
	n, _ := graph[id].(map[string]any)
	in, ok := n["inputs"].(map[string]any)
	if !ok {
		t.Fatalf("no node %s in the graph", id)
	}
	return in
}

func TestKeyframeDualRouting(t *testing.T) {
	aki := domain.Character{ID: "char-1", Name: "Ann", Appearance: "red scarf"}
	ren := domain.Character{ID: "char-2", Name: "Joann", Appearance: "gray coat"}
	yuna := domain.Character{ID: "char-3", Name: "Yuna", Appearance: "blue hat"}
	refA, refB, refC := coloredPNG(t, 3, 5, 0x10), coloredPNG(t, 2, 4, 0x20), coloredPNG(t, 2, 2, 0x30)
	ref := func(c domain.Character, data []byte) ports.RefImage {
		return ports.RefImage{CharacterID: c.ID, Data: data}
	}
	both := []ports.RefImage{ref(aki, refA), ref(ren, refB)}
	pair := []domain.Character{aki, ren}

	tests := []struct {
		name       string
		action     string
		characters []domain.Character
		refs       []ports.RefImage
		off        bool   // Config.DualPanel is not set
		ownDual    bool   // the workflow directory has one
		left       []byte // reference on the left; nil means the old path
		right      []byte
		uploads    int // on the old path
	}{
		{name: "slots in the order of the characters", action: "they talk; Ann on the left, calm; Joann on the right", characters: pair, refs: both, left: refA, right: refB},
		{name: "slots against the order", action: "they talk; Ann on the right, calm; Joann on the left", characters: pair, refs: both, left: refB, right: refA},
		{name: "center gives way to the right", action: "they talk; Ann on the right; Joann in the center", characters: pair, refs: both, left: refB, right: refA},
		{name: "center gives way to the left", action: "they talk; Ann in the center; Joann on the left", characters: pair, refs: both, left: refB, right: refA},
		{name: "same slot: order of the characters", action: "they talk; Ann on the right; Joann on the right", characters: pair, refs: both, left: refA, right: refB},
		{name: "no slots, as in a video shot", action: "they talk at the gate", characters: pair, refs: both, left: refA, right: refB},
		{name: "a name inside another name", action: "they talk; Joann on the left", characters: pair, refs: both, left: refB, right: refA},
		{name: "first reference of each", action: "they talk", characters: pair, refs: []ports.RefImage{ref(aki, refA), ref(aki, refC), ref(ren, refB)}, left: refA, right: refB},

		{name: "no characters", action: "empty street"},
		{name: "one character", action: "she waits", characters: pair[:1], refs: both[:1], uploads: 1},
		{name: "one of two has no reference", action: "they talk", characters: pair, refs: both[:1], uploads: 1},
		{name: "same character twice", action: "she waits", characters: []domain.Character{aki, aki}, refs: []ports.RefImage{both[0], both[0]}, uploads: 1},
		{name: "three characters", action: "they talk", characters: []domain.Character{aki, ren, yuna}, refs: append(both[:2:2], ref(yuna, refC)), uploads: 1},
		{name: "own workflows with panel_dual", action: "they talk", characters: pair, refs: both, ownDual: true, left: refA, right: refB},
		{name: "off", action: "they talk; Ann on the left; Joann on the right", characters: pair, refs: both, off: true, uploads: 1},
		{name: "off with own panel_dual", action: "they talk", characters: pair, refs: both, off: true, ownDual: true, uploads: 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := happy()
			s["/upload/image"] = []reply{{body: `{"name":"first.png"}`}, {body: `{"name":"second.png","subfolder":"sub"}`}}
			fc, srv := newComfy(t, s)
			c := newClient(t, srv.URL, func(cfg *Config) {
				cfg.DualPanel = !tc.off
				if tc.ownDual {
					cfg.WorkflowDir = workflowDir(t, wfSheet, wfKeyframe, wfKeyframeRef, wfDual)
				}
			})
			out, err := c.Keyframe(context.Background(), ports.KeyframeRequest{
				Shot:  domain.Shot{ID: "p1", Camera: "medium", Action: tc.action},
				Style: "manga", Aspect: domain.AspectSquare, Characters: tc.characters, References: tc.refs,
			})
			if err != nil {
				t.Fatal(err)
			}
			if out.Provider != c.Name() || out.CostUSD != 0 {
				t.Errorf("provider %q, cost %v", out.Provider, out.CostUSD)
			}
			graph := fc.graphs[0]
			dual := node(t, graph, "AttentionCouplePPM") != nil
			if tc.left == nil {
				if dual || len(fc.upload) != tc.uploads {
					t.Fatalf("want the old path with %d uploads, got dual=%v, %d uploads", tc.uploads, dual, len(fc.upload))
				}
				return
			}
			if !dual || len(fc.upload) != 2 {
				t.Fatalf("want panel_dual with 2 uploads, got dual=%v, %d uploads", dual, len(fc.upload))
			}
			if !bytes.Equal(fc.upload[0], tc.left) || !bytes.Equal(fc.upload[1], tc.right) {
				t.Error("the references are on the wrong sides")
			}
			// Nodes 10 and 17 load the left and the right face, see the workflow.
			if l, r := inputs(t, graph, "10")["image"], inputs(t, graph, "17")["image"]; l != "first.png" || r != "sub/second.png" {
				t.Errorf("left %v, right %v", l, r)
			}
		})
	}
}

// Looks, emotion and pose go to the half of their character only.
func TestDualPrompts(t *testing.T) {
	fc, srv := newComfy(t, happy())
	c := newClient(t, srv.URL, withDual)
	_, err := c.Keyframe(context.Background(), ports.KeyframeRequest{
		Shot: domain.Shot{ID: "p1", Camera: "medium", Mood: "tense",
			Action: "Аки hands Рен a letter; Аки on the right, worried, leaning forward; Рен on the left, bandaged arm; night street"},
		Style: "manga", Aspect: domain.AspectHorizontal,
		Characters: []domain.Character{{ID: "char-1", Name: "Аки", Appearance: "red scarf"}, {ID: "char-2", Name: "Рен", Appearance: "gray coat"}},
		References: []ports.RefImage{{CharacterID: "char-1", Data: []byte("a")}, {CharacterID: "char-2", Data: []byte("b")}},
	})
	if err != nil {
		t.Fatal(err)
	}
	g := fc.graphs[0]
	for id, want := range map[string]string{
		"6":  "manga, medium shot, Аки hands Рен a letter; night street, tense mood",
		"15": "gray coat, bandaged arm",
		"16": "red scarf, worried, leaning forward",
		"7":  negativePrompt,
	} {
		if got := inputs(t, g, id)["text"]; got != want {
			t.Errorf("node %s: %q, want %q", id, got, want)
		}
	}
	if in := inputs(t, g, "5"); in["width"] != 1344.0 || in["height"] != 768.0 {
		t.Errorf("size %v×%v", in["width"], in["height"])
	}
	if ck := node(t, g, "CheckpointLoaderSimple")["ckpt_name"]; ck != "animagine-xl-4.0.safetensors" {
		t.Errorf("checkpoint %v", ck)
	}
	if _, ok := node(t, g, "KSampler")["seed"].(float64); !ok {
		t.Error("the seed must be a number")
	}
}

func TestDualErrors(t *testing.T) {
	tests := []struct {
		name    string
		route   string
		replies []reply
		want    error
		text    string
		prompts int
	}{
		{"second upload fails", "/upload/image", []reply{{file: "upload_ok.json"}, {status: http.StatusForbidden}}, nil, "comfyui: upload reference: HTTP 403", 0},
		{"node is not installed", "/prompt", []reply{{status: 400, body: `{"error":{"message":"node AttentionCouplePPM does not exist"},"node_errors":{}}`}}, ErrWorkflow, "AttentionCouplePPM", 1},
		{"out of memory", "/history", []reply{{file: "history_oom.json"}}, ErrGeneration, "workflow panel_dual", 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := happy()
			s[tc.route] = tc.replies
			fc, srv := newComfy(t, s)
			_, err := newClient(t, srv.URL, withDual).Keyframe(context.Background(), ports.KeyframeRequest{
				Shot: shot(0), Aspect: domain.AspectVertical, Characters: []domain.Character{{ID: "a"}, {ID: "b"}},
				References: []ports.RefImage{{CharacterID: "a", Data: []byte("a")}, {CharacterID: "b", Data: []byte("b")}},
			})
			if err == nil || (tc.want != nil && !errors.Is(err, tc.want)) || !strings.Contains(err.Error(), tc.text) || !strings.Contains(err.Error(), "shot sh1") {
				t.Errorf("want %v with %q, got %v", tc.want, tc.text, err)
			}
			if n := fc.count("/prompt"); n != tc.prompts {
				t.Errorf("%d prompts queued, want %d", n, tc.prompts)
			}
		})
	}
}

// Which part of the action goes to which half.
func TestSplitDual(t *testing.T) {
	ann := domain.Character{ID: "char-1", Name: "Ann", Appearance: "red scarf"}
	ren := domain.Character{ID: "char-2", Name: "Ren", Appearance: "gray coat"}
	odd := domain.Character{ID: "char-3", Name: "Ren; the Gray", Appearance: "gray coat"}
	namesake := domain.Character{ID: "char-4", Name: "Ann", Appearance: "blue hat"}
	tests := []struct {
		name              string
		action            string
		cast              []domain.Character
		base, left, right string
	}{
		{"semicolons were made commas by the pipeline",
			"They talk; Ann on the left, calm, bandaged left arm, black cloak; Ren on the right, angry; night street", []domain.Character{ann, ren},
			"They talk; night street", "red scarf, calm, bandaged left arm, black cloak", "gray coat, angry"},
		{"a semicolon in a name", "They talk; Ann on the right, calm; Ren, the Gray on the left, angry", []domain.Character{ann, odd},
			"They talk", "gray coat, angry", "red scarf, calm"},
		{"the action itself is never a place", "Ann on the left, waving; Ann on the right, calm; Ren on the left", []domain.Character{ann, ren},
			"Ann on the left, waving", "gray coat", "red scarf, calm"},
		{"the place names a character", "They talk; Ann on the left, calm; Ren on the right; Ann on the left, by the door", []domain.Character{ann, ren},
			"They talk; Ann on the left, by the door", "red scarf, calm", "gray coat"},
		{"namesakes go in the order of the cast", "They talk; Ann on the right, calm; Ann on the left, angry", []domain.Character{ann, namesake},
			"They talk", "blue hat, angry", "red scarf, calm"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := ports.KeyframeRequest{Shot: domain.Shot{Action: tc.action}, Characters: tc.cast}
			for _, c := range tc.cast {
				req.References = append(req.References, ports.RefImage{CharacterID: c.ID, Data: []byte(c.ID)})
			}
			frame, ok := splitDual(req)
			if !ok {
				t.Fatal("not split")
			}
			if base, left, right := frame.prompts(req); base != tc.base || left != tc.left || right != tc.right {
				t.Errorf("got\n%q\n%q\n%q\nwant\n%q\n%q\n%q", base, left, right, tc.base, tc.left, tc.right)
			}
		})
	}
}

// The workflow is in the name exactly when it is used: otherwise the pictures
// drawn before it existed stay valid.
func TestDualWorkflowIsInTheName(t *testing.T) {
	all := []string{wfSheet, wfKeyframe, wfKeyframeRef, wfDual}
	in := func(dir string) string {
		return newClient(t, "http://h", withDual, func(c *Config) { c.WorkflowDir = dir }).Name()
	}
	off := newClient(t, "http://h").Name()
	// The name from before panel_dual existed: video keyframes are cached
	// under it. It changes only together with the other workflows or prompts.
	if want := "comfyui/animagine-xl-4.0.safetensors/d0a39fade3b1"; off != want {
		t.Errorf("DualPanel off: name %s, want %s", off, want)
	}
	builtIn, with := newClient(t, "http://h", withDual).Name(), in(workflowDir(t, all...))
	if with != builtIn {
		t.Errorf("the same workflows, names %s and %s", with, builtIn)
	}
	if with == off {
		t.Error("DualPanel is not in the name")
	}

	incomplete := workflowDir(t, all[:3]...)
	if _, err := New(Config{URL: "http://h", Checkpoint: "c", WorkflowDir: incomplete}); err != nil {
		t.Errorf("DualPanel is off, panel_dual.json is not needed: %v", err)
	}
	if _, err := New(Config{URL: "http://h", Checkpoint: "c", WorkflowDir: incomplete, DualPanel: true}); !errors.Is(err, os.ErrNotExist) ||
		!strings.Contains(err.Error(), "need panel_dual.json, which "+incomplete+" does not have") {
		t.Errorf("DualPanel without its workflow must fail at startup, got %v", err)
	}

	broken := workflowDir(t, all...)
	if err := os.WriteFile(filepath.Join(broken, "panel_dual.json"), []byte(`{"1":{"class_type":"SaveImage","inputs":{"a":"$prompt_base"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := New(Config{URL: "http://h", Checkpoint: "c", WorkflowDir: broken}); err != nil {
		t.Errorf("DualPanel is off, the workflow is not read: %v", err)
	}
	_, err := New(Config{URL: "http://h", Checkpoint: "c", WorkflowDir: broken, DualPanel: true})
	if err == nil || !strings.Contains(err.Error(), "panel_dual does not use $prompt_left") {
		t.Errorf("a broken workflow must fail at startup, got %v", err)
	}
}

// The built-in workflow is a copy of the one the workers' tests check.
func TestDualWorkflowIsTheWorkersCopy(t *testing.T) {
	want, err := os.ReadFile("../../../workers/ml/workflows/panel_dual.json")
	if err != nil {
		t.Fatal(err)
	}
	got, err := builtin.ReadFile("workflows/panel_dual.json")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Error("panel_dual.json differs from workers/ml/workflows: copy it again")
	}
}
