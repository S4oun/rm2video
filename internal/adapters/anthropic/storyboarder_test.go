package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"rm2video/internal/adapters/logkit/logtest"
	"rm2video/internal/domain"
	"rm2video/internal/ports"
)

const (
	charsOK = `{"characters":[
		{"id":"char-1","name":"Аки","fixed_traits":{"hair":"short black hair","tags":["black_hair"]},"arc_state":"holding a letter"},
		{"id":"char-2","name":"Рен","fixed_traits":{"hair":"silver hair"}}]}`
	// charsBad breaks the contract: no fixed_traits, an unknown field.
	charsBad = `{"characters":[{"id":"char-1","name":"Аки","age":17}]}`

	layoutPanel = `{"panel_id":"p1","page_number":1,"layout_template":"1-splash","aspect_slot":"hero","shot_type":"MS",
		"characters":[{"id":"char-1","slot":"left"}],"action":"Аки opens the gate",
		"balloons":[{"type":"speech","speaker_id":"char-2","text":"Ты опоздала","order":1}],"sfx":[],"continuity_anchor":"morning"}`
	// layoutOK has the wrong chapter, direction and style on purpose: the
	// request decides them.
	layoutOK = `{"chapter_id":"other","pages":[{"page_number":1,"layout_template":"1-splash","reading_dir":"ltr","style":"bw_manga","panels":[` + layoutPanel + `]}]}`
)

func newStoryboarder(t *testing.T, replies ...reply) (*Storyboarder, *replay) {
	t.Helper()
	api, rt, _ := newTestAPI(t, replies...)
	s, err := NewStoryboarder(api)
	if err != nil {
		t.Fatal(err)
	}
	return s, rt
}

func charsRequest(t *testing.T) ports.CharacterBibleRequest {
	return ports.CharacterBibleRequest{Chapter: demoChapter(t), Prev: domain.CharacterBible{Characters: []domain.MangaCharacter{
		{ID: "char-1", Name: "Аки", FixedTraits: domain.FixedTraits{Eyes: "green eyes"}},
	}}}
}

func layoutRequest(t *testing.T) ports.LayoutRequest {
	return ports.LayoutRequest{
		Chapter: demoChapter(t), ReadingDir: domain.ReadRTL, Style: domain.StyleColorWebtoon,
		Bible: domain.CharacterBible{Characters: []domain.MangaCharacter{{ID: "char-1", Name: "Аки"}, {ID: "char-2", Name: "Рен"}}},
	}
}

func billed(call ports.LLMCall) (usd float64) {
	for _, a := range call.Attempts {
		usd += a.CostUSD
	}
	return usd
}

// userMessage is message i of a request, which must be a text of the user.
func userMessage(t *testing.T, r recorded, i int) string {
	t.Helper()
	var text string
	if len(r.req.Messages) <= i || json.Unmarshal(r.req.Messages[i].Content, &text) != nil {
		t.Fatalf("no user message %d in %+v", i, r.req.Messages)
	}
	return text
}

func TestExtractCharacterBible(t *testing.T) {
	withRefs := strings.Replace(charsOK, `"arc_state"`, `"reference_images":[{"kind":"ref_image","key":"invented"}],"arc_state"`, 1)
	rewritten := strings.Replace(charsOK, `"hair":"short black hair"`, `"hair":"short black hair","eyes":"red eyes"`, 1)
	renamed := strings.Replace(charsOK, `"name":"Аки"`, `"name":"Акира"`, 1)
	dropped := `{"characters":[{"id":"char-2","name":"Рен","fixed_traits":{}}]}`
	tests := []struct {
		name     string
		answers  []string
		feedback string // in the first retry; empty means no retry
	}{
		{"first try", []string{charsOK}, ""},
		{"references of the model are dropped", []string{withRefs}, ""},
		{"known traits stay", []string{rewritten}, ""},
		{"not JSON", []string{"Here is the bible.", charsOK}, "not valid JSON"},
		{"breaks the contract", []string{charsBad, charsOK}, `/characters/0: missing required property "fixed_traits"`},
		{"renamed character", []string{renamed, charsOK}, `"char-1" was "Аки"`},
		{"dropped character", []string{dropped, charsOK}, `"char-1" (Аки) is missing`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var replies []reply
			for _, a := range tc.answers {
				replies = append(replies, answer(t, a, "end_turn", 1000, 500))
			}
			s, rt := newStoryboarder(t, replies...)
			req := charsRequest(t)
			est, err := s.EstimateCharacterBible(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			got, call, err := s.ExtractCharacterBible(context.Background(), req)
			if err != nil {
				t.Fatal(err)
			}
			want := domain.CharacterBible{Characters: []domain.MangaCharacter{
				{ID: "char-1", Name: "Аки", ArcState: "holding a letter",
					FixedTraits: domain.FixedTraits{Hair: "short black hair", Eyes: "green eyes", Tags: []string{"black_hair"}}},
				{ID: "char-2", Name: "Рен", FixedTraits: domain.FixedTraits{Hair: "silver hair"}},
			}}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("got  %+v\nwant %+v", got, want)
			}
			n := len(tc.answers)
			if call.Provider != s.Name() || len(call.Attempts) != n || !near(billed(call), float64(n)*usd(1000, 500)) || est < billed(call) {
				t.Errorf("call %+v, estimate $%v", call, est)
			}
			prompt := userMessage(t, rt.requests[0], 0)
			if !strings.Contains(prompt, "Ты опять опоздала") || !strings.Contains(prompt, `"green eyes"`) ||
				!strings.Contains(rt.requests[0].req.System, "character_bible.schema.json") || rt.requests[0].req.MaxTokens != characterBibleMaxTokens {
				t.Error("the request misses the chapter, the previous bible, the schema or max_tokens")
			}
			if tc.feedback != "" && !strings.Contains(userMessage(t, rt.requests[1], 2), tc.feedback) {
				t.Errorf("the feedback misses %q:\n%s", tc.feedback, userMessage(t, rt.requests[1], 2))
			}
		})
	}
}

func TestWriteLayout(t *testing.T) {
	tests := []struct {
		name     string
		answers  []string
		feedback string
	}{
		{"first try", []string{layoutOK}, ""},
		{"code fence", []string{"```json\n" + layoutOK + "\n```"}, ""},
		{"cut-off JSON", []string{layoutOK[:200], layoutOK}, "not valid JSON"},
		{"breaks the contract", []string{strings.Replace(layoutOK, `"MS"`, `"XL"`, 1), layoutOK}, `/pages/0/panels/0/shot_type: "XL" is not one of`},
		{"breaks the domain", []string{strings.Replace(layoutOK, `[{"page_number":1`, `[{"page_number":2`, 1), layoutOK}, "page 1 is numbered 2"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var replies []reply
			for _, a := range tc.answers {
				replies = append(replies, answer(t, a, "end_turn", 2000, 900))
			}
			s, rt := newStoryboarder(t, replies...)
			got, call, err := s.WriteLayout(context.Background(), layoutRequest(t))
			if err != nil {
				t.Fatal(err)
			}
			page := got.Pages[0]
			if got.ChapterID != "demo-ch001" || page.ReadingDir != domain.ReadRTL || page.Style != domain.StyleColorWebtoon || !page.Panels[0].Balloons[0].Offscreen {
				t.Errorf("the answer is not prepared: %+v", got)
			}
			if call.Provider != s.Name() || len(call.Attempts) != len(tc.answers) {
				t.Errorf("call %+v", call)
			}
			first := rt.requests[0]
			for _, want := range []string{"right to left", `"rtl"`, `"color_webtoon"`, "full color", "manga_chapter.schema.json", `"demo-ch001"`,
				"R1:", "R2:", "R3:", "R4:", "R5:", "R6:", "R7:", "R8:", "R9:", "R10:"} {
				if !strings.Contains(first.req.System, want) {
					t.Errorf("the system prompt misses %q", want)
				}
			}
			if prompt := userMessage(t, first, 0); !strings.Contains(prompt, "Ты опять опоздала") || !strings.Contains(prompt, `"char-2"`) || strings.Contains(prompt, "Violations") {
				t.Errorf("prompt:\n%s", prompt)
			}
			if tc.feedback != "" && !strings.Contains(userMessage(t, rt.requests[1], 2), tc.feedback) {
				t.Errorf("the feedback misses %q:\n%s", tc.feedback, userMessage(t, rt.requests[1], 2))
			}
		})
	}
}

func TestWriteLayoutRevision(t *testing.T) {
	s, rt := newStoryboarder(t, answer(t, layoutOK, "end_turn", 2000, 900))
	req := layoutRequest(t)
	fresh, err := s.EstimateLayout(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	var previous domain.MangaChapter
	if err := json.Unmarshal([]byte(layoutOK), &previous); err != nil {
		t.Fatal(err)
	}
	req.Revision = &ports.LayoutRevision{Attempt: 1, Previous: previous, Violations: []domain.LintViolation{
		{Rule: domain.RuleCloseUp, Page: 1, PanelID: "p1", Message: "2 balloons cover the face"},
		{Rule: domain.RuleSplash, Page: 3, Message: "two splash pages in a row"},
	}}
	est, err := s.EstimateLayout(context.Background(), req)
	if err != nil || est <= fresh {
		t.Errorf("a revision sends more, estimate $%v against $%v, %v", est, fresh, err)
	}
	if _, _, err := s.WriteLayout(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	prompt := userMessage(t, rt.requests[0], 0)
	for _, want := range []string{"Аки opens the gate", "- R5 (page 1, panel p1): 2 balloons cover the face\n", "- R2 (page 3): two splash pages in a row\n", "Ты опять опоздала"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("the prompt misses %q", want)
		}
	}
}

func TestWriteLayoutRefusesUnknownSettings(t *testing.T) {
	s, rt := newStoryboarder(t)
	req := layoutRequest(t)
	req.ReadingDir = "up"
	if _, _, err := s.WriteLayout(context.Background(), req); err == nil || len(rt.requests) != 0 {
		t.Errorf("want an error before any request, got %v", err)
	}
	if _, err := s.EstimateLayout(context.Background(), req); err == nil {
		t.Error("want an error from the estimate too")
	}
}

func TestStoryboarderErrors(t *testing.T) {
	bad := func(t *testing.T) reply { return answer(t, `{"pages":[]}`, "end_turn", 1000, 300) }
	tests := []struct {
		name     string
		replies  func(t *testing.T) []reply
		want     error
		attempts int
	}{
		{"API error", func(*testing.T) []reply {
			return []reply{apiError(http.StatusBadRequest, "invalid_request_error", "no")}
		}, ErrProvider, 0},
		{"refusal", func(t *testing.T) []reply { return []reply{answer(t, "", "refusal", 1000, 10)} }, ports.ErrContentPolicy, 1},
		{"truncated", func(t *testing.T) []reply { return []reply{answer(t, "{", "max_tokens", 1000, layoutMaxTokens)} }, ErrTruncated, 1},
		{"lost connection", func(*testing.T) []reply { return []reply{{err: errors.New("reset")}} }, errMaybeBilled, 1},
		{"never valid", func(t *testing.T) []reply { return []reply{bad(t), bad(t), bad(t)} }, ErrSchema, 3},
	}
	for _, tc := range tests {
		for _, pass := range []string{"characters", "layout"} {
			t.Run(tc.name+"/"+pass, func(t *testing.T) {
				s, _ := newStoryboarder(t, tc.replies(t)...)
				var call ports.LLMCall
				var est float64
				var err, estErr error
				if pass == "characters" {
					est, estErr = s.EstimateCharacterBible(context.Background(), charsRequest(t))
					_, call, err = s.ExtractCharacterBible(context.Background(), charsRequest(t))
				} else {
					est, estErr = s.EstimateLayout(context.Background(), layoutRequest(t))
					_, call, err = s.WriteLayout(context.Background(), layoutRequest(t))
				}
				if !errors.Is(err, tc.want) || estErr != nil {
					t.Fatalf("want %v, got %v (estimate: %v)", tc.want, err, estErr)
				}
				if len(call.Attempts) != tc.attempts || call.Provider != s.Name() {
					t.Errorf("call %+v, want %d attempts", call, tc.attempts)
				}
				// The truncated answer is a layout's; the other pass has a lower limit.
				if tc.name != "truncated" && est < billed(call) {
					t.Errorf("estimate $%v is below the bill $%v", est, billed(call))
				}
			})
		}
	}
}

func TestStoryboarderCanceled(t *testing.T) {
	s, rt := newStoryboarder(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, call, err := s.ExtractCharacterBible(ctx, charsRequest(t))
	if !errors.Is(err, context.Canceled) || len(call.Attempts) != 0 {
		t.Errorf("characters: %v, %+v", err, call)
	}
	_, call, err = s.WriteLayout(ctx, layoutRequest(t))
	if !errors.Is(err, context.Canceled) || len(call.Attempts) != 0 || len(rt.requests) != 0 {
		t.Errorf("layout: %v, %+v, %d requests", err, call, len(rt.requests))
	}
}

// Every attempt made at max_tokens, each retry resending the conversation.
func TestStoryboarderEstimateCoversWorstCase(t *testing.T) {
	s, _ := newStoryboarder(t)
	chars, err := s.characterTask(charsRequest(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	layout, err := s.layoutTask(layoutRequest(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tk := range []task{chars, layout} {
		var worst float64
		in := len(tk.system) + len(tk.prompt)
		for range s.api.maxAttempts {
			worst += s.api.price.cost(usage{CacheCreationInputTokens: in, OutputTokens: tk.maxTokens})
			in += tk.maxTokens + maxFeedbackBytes
		}
		if est := s.api.estimate(tk); est < worst {
			t.Errorf("%s: estimate $%v is below the worst case $%v", tk.step, est, worst)
		}
	}
}

func TestStoryboarderName(t *testing.T) {
	s, _ := newStoryboarder(t)
	if !strings.HasPrefix(s.Name(), "anthropic/"+DefaultModel+"/medium/manga-") {
		t.Errorf("name %s", s.Name())
	}
	api, err := New(Config{APIKey: testKey, Model: "claude-sonnet-5-5"})
	if err != nil {
		t.Fatal(err)
	}
	other, err := NewStoryboarder(api)
	if err != nil {
		t.Fatal(err)
	}
	if other.Name() == s.Name() || other.prompt != s.prompt {
		t.Errorf("names %s and %s", s.Name(), other.Name())
	}
}

// The problems of an answer quote it: the user sees them, the log does not.
func TestStoryboarderLogsCarryNoText(t *testing.T) {
	const secret = "МАРКЕР"
	bad := answer(t, strings.Replace(layoutOK, `"MS"`, `"`+secret+`"`, 1), "end_turn", 1000, 300)
	s, _ := newStoryboarder(t, bad, bad, bad)
	var rec logtest.Recorder
	s.api.log = rec.Logger()
	_, _, err := s.WriteLayout(context.Background(), layoutRequest(t))
	if err == nil || !strings.Contains(err.Error(), secret) {
		t.Errorf("the user must see the reason, got %v", err)
	}
	if text := ports.LogError(err).Error(); strings.Contains(text, secret) {
		t.Errorf("logged error %q", text)
	}
	if n := len(rec.Records("answer failed validation")); n != 3 {
		t.Errorf("%d rejected answers logged", n)
	}
	for _, r := range rec.Records("") {
		if s := r.String(); strings.Contains(s, secret) || strings.Contains(s, "опоздала") || strings.Contains(s, testKey) {
			t.Errorf("the log carries the text: %v", r)
		}
	}
}

// Both ways to reach Claude share these rules: SDXL reads only English, the
// reader of a Russian chapter only Russian.
func TestMangaPromptsRules(t *testing.T) {
	m, err := NewMangaPrompts()
	if err != nil {
		t.Fatal(err)
	}
	chars, err := m.CharacterBible(charsRequest(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	layout, err := m.Layout(layoutRequest(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name   string
		prompt StructuredPrompt
		want   []string
	}{
		{"characters", chars, []string{"first person", `"я"`, "Рассказчик", "A pronoun is never a name", "in English whatever the language", "Danbooru tags", "Illustrious"}},
		{"layout", layout, []string{"in English whatever the language", "this very moment of the chapter", "knows no names", "Russian for a Russian chapter", "first-person narrator", "mood"}},
	}
	for _, tc := range tests {
		for _, want := range tc.want {
			if !strings.Contains(tc.prompt.System, want) {
				t.Errorf("%s: the system prompt misses %q", tc.name, want)
			}
		}
		if !strings.Contains(tc.prompt.User, "Ты опять опоздала") || strings.Contains(tc.prompt.System, "Ты опять опоздала") {
			t.Errorf("%s: the chapter belongs in the user prompt only", tc.name)
		}
		if !json.Valid(tc.prompt.Schema) || tc.prompt.Check("{}") == nil {
			t.Errorf("%s: no schema or no check", tc.name)
		}
	}
	bad := layoutRequest(t)
	bad.Style = "oil"
	if _, err := m.Layout(bad, nil); err == nil {
		t.Error("an unknown style is accepted")
	}
}
