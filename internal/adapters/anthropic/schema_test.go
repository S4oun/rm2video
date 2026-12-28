package anthropic

import (
	"errors"
	"os"
	"strings"
	"testing"

	"rm2video/contracts"
)

func mustCompile(t *testing.T, raw []byte) *schema {
	t.Helper()
	s, err := compileSchema(raw)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// The contract examples are produced by a real run and validated by the
// Python tests; the Go validator must accept them too.
func TestContractExamplesPass(t *testing.T) {
	cases := map[string][]byte{
		"../../../contracts/examples/story_bible.json":     contracts.StoryBibleSchema(),
		"../../../contracts/examples/scenes.json":          contracts.ScenesSchema(),
		"../../../contracts/examples/character_bible.json": contracts.CharacterBibleSchema(),
		"../../../contracts/examples/manga_chapter.json":   contracts.MangaChapterSchema(),

		"testdata/bible_ok.json":  contracts.StoryBibleSchema(),
		"testdata/scenes_ok.json": contracts.ScenesSchema(),
	}
	for path, raw := range cases {
		doc, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if problems := mustCompile(t, raw).validate(doc); len(problems) > 0 {
			t.Errorf("%s: %v", path, problems)
		}
	}
}

func TestSchemaRejects(t *testing.T) {
	bible := mustCompile(t, contracts.StoryBibleSchema())
	scenes := mustCompile(t, contracts.ScenesSchema())
	shot := `{"id":"s","scene_id":"sc","order":1,"duration_sec":3,"tier":"T1","camera":"c","characters":[],"action":"a","status":"planned","take":0,"cost_usd":0`
	scene := func(shot string) string { return `[{"id":"sc","chapter_id":"ch","summary":"","shots":[` + shot + `]}]` }
	tests := []struct {
		name   string
		schema *schema
		doc    string
		want   string
	}{
		{"not JSON", bible, `{"version":`, "not valid JSON"},
		{"two documents", bible, `{} {}`, "not a single JSON document"},
		{"wrong root type", bible, `[]`, "/: want object, got an array"},
		{"missing required", bible, `{"version":1,"characters":[]}`, `/: missing required property "locations"`},
		{"unknown property", bible, `{"version":1,"characters":[],"locations":[],"era":"x"}`, `property "era" is not allowed`},
		{"integer expected", bible, `{"version":1.5,"characters":[],"locations":[]}`, "/version: want integer"},
		{"below minimum", bible, `{"version":-1,"characters":[],"locations":[]}`, "/version: -1 is less than the minimum 0"},
		{"empty id", bible, `{"version":1,"characters":[{"id":"","name":"n","appearance":""}],"locations":[]}`, "/characters/0/id: string shorter than 1"},
		{"glossary values are strings", bible, `{"version":1,"characters":[],"locations":[],"glossary":{"a":1}}`, "/glossary/a: want string"},
		{"enum", scenes, scene(strings.Replace(shot, `"T1"`, `"T9"`, 1) + `}`), `/0/shots/0/tier: "T9" is not one of`},
		{"exclusive minimum", scenes, scene(strings.Replace(shot, `"duration_sec":3`, `"duration_sec":0`, 1) + `}`), "/0/shots/0/duration_sec: 0 must be greater than 0"},
		{"maximum", scenes, scene(strings.Replace(shot, `"duration_sec":3`, `"duration_sec":21`, 1) + `}`), "greater than the maximum 20"},
		{"min items", scenes, `[{"id":"sc","chapter_id":"ch","summary":"","shots":[]}]`, "/0/shots: want at least 1 items"},
		{"ref to $defs", scenes, scene(shot + `,"assets":[{"kind":"poster","key":"k"}]}`), `/0/shots/0/assets/0/kind: "poster" is not one of`},
	}
	for _, tc := range tests {
		problems := tc.schema.validate([]byte(tc.doc))
		if !strings.Contains(strings.Join(problems, "\n"), tc.want) {
			t.Errorf("%s: want a problem containing %q, got %v", tc.name, tc.want, problems)
		}
	}
}

// A keyword the validator does not implement must fail loudly: otherwise a
// schema change would silently stop being enforced on LLM output.
func TestUnsupportedKeywordFailsCompilation(t *testing.T) {
	for _, raw := range []string{
		`{"type":"string","pattern":"^a"}`,
		`{"properties":{"x":{"oneOf":[]}}}`,
		`{"$ref":"https://example.com/other.json"}`,
	} {
		if _, err := compileSchema([]byte(raw)); err == nil {
			t.Errorf("%s: want a compile error", raw)
		}
	}
	if _, err := compileSchema([]byte(`{"type":"string","pattern":"^a"}`)); !errors.Is(err, errSchemaKeyword) {
		t.Errorf("want errSchemaKeyword, got %v", err)
	}
}

func TestExtractJSONDropsCodeFence(t *testing.T) {
	for in, want := range map[string]string{
		"```json\n{\"a\":1}\n```": `{"a":1}`,
		"```\n[1]\n```":           `[1]`,
		"  {\"a\":1}  ":           `{"a":1}`,
		"Here you go: {}":         `Here you go: {}`,
	} {
		if got := string(extractJSON(in)); got != want {
			t.Errorf("extractJSON(%q) = %q, want %q", in, got, want)
		}
	}
}
