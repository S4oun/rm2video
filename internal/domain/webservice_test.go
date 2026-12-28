package domain

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestValidateServiceID(t *testing.T) {
	for _, id := range []string{"a", "0", "demo", "ch001", "job-000001", "a_b-c", strings.Repeat("a", 64), "console"} {
		if err := ValidateServiceID(id); err != nil {
			t.Errorf("%q: %v", id, err)
		}
	}
	for _, id := range []string{
		"", ".", "..", "../a", `..\a`, "a/b", `a\b`, "/etc", `c:\a`, "c:", "a.b", "a.", "-a", "_a", "Demo", "книга", "a b", "a\n", "a\x00",
		"%2e%2e", strings.Repeat("a", 65), "con", "nul", "com1", "lpt9",
	} {
		if err := ValidateServiceID(id); !errors.Is(err, ErrInvalid) {
			t.Errorf("%q: %v", id, err)
		}
	}
}

func TestWebProjectValidate(t *testing.T) {
	ok := WebProject{ID: "demo", Title: "Книга", Rights: RightsOwn}
	for name, tc := range map[string]struct {
		change func(p *WebProject)
		want   error
	}{
		"valid":          {func(*WebProject) {}, nil},
		"bad id":         {func(p *WebProject) { p.ID = "../x" }, ErrInvalid},
		"no title":       {func(p *WebProject) { p.Title = " " }, ErrInvalid},
		"control":        {func(p *WebProject) { p.Title = "a\nb" }, ErrInvalid},
		"not UTF-8":      {func(p *WebProject) { p.Title = "\xff" }, ErrInvalid},
		"long title":     {func(p *WebProject) { p.Title = strings.Repeat("я", maxTitleRunes+1) }, ErrInvalid},
		"no rights":      {func(p *WebProject) { p.Rights = "" }, ErrRightsRequired},
		"unknown rights": {func(p *WebProject) { p.Rights = "mine" }, ErrInvalid},
	} {
		p := ok
		tc.change(&p)
		if err := p.Validate(); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestSourceFormatOf(t *testing.T) {
	for name, want := range map[string]SourceFormat{
		"a.txt": SourceTxt, "a.b.DOCX": SourceDocx, "x/y.epub": SourceEpub, "a.pdf": "", "txt": "", "": "", "a.txt.exe": "",
	} {
		got, err := SourceFormatOf(name)
		if got != want || (err == nil) != (want != "") {
			t.Errorf("%q: %q, %v", name, got, err)
		}
	}
}

func TestJobTransitions(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	steps := map[JobStatus]func(j *Job) error{
		JobRunning:   func(j *Job) error { return j.Start(now) },
		JobSucceeded: func(j *Job) error { return j.Succeed(now) },
		JobFailed:    func(j *Job) error { return j.Stop(JobFailed, JobError{Code: "x"}, now) },
		JobCanceled:  func(j *Job) error { return j.Stop(JobCanceled, JobError{Code: "x"}, now) },
	}
	allowed := map[JobStatus]map[JobStatus]bool{
		JobQueued:  {JobRunning: true, JobFailed: true, JobCanceled: true},
		JobRunning: {JobSucceeded: true, JobFailed: true, JobCanceled: true},
	}
	for _, from := range []JobStatus{JobQueued, JobRunning, JobSucceeded, JobFailed, JobCanceled} {
		for to, step := range steps {
			j := NewJob(JobRegen, "demo", WebChapter{ID: "ch001", Index: 1}, 1, now)
			j.Status = from
			before := j
			err := step(&j)
			if (err == nil) != allowed[from][to] {
				t.Errorf("%s → %s: %v", from, to, err)
			}
			if err != nil && !reflect.DeepEqual(j, before) {
				t.Errorf("%s → %s: a refused step changed the job", from, to)
			}
			if err == nil && (j.Status != to || to.Final() == j.FinishedAt.IsZero()) {
				t.Errorf("%s → %s: %+v", from, to, j)
			}
		}
	}
	j := NewJob(JobRegen, "demo", WebChapter{ID: "ch001"}, 1, now)
	if err := j.Export(); err == nil {
		t.Error("a queued job exports")
	}
	if err := j.Stop(JobSucceeded, JobError{}, now); err == nil {
		t.Error("stopped as succeeded")
	}
	if err := errors.Join(j.Start(now), j.Export()); err != nil || j.Stage != StageExporting {
		t.Errorf("%s, %v", j.Stage, err)
	}
}

// Seen from its chapter, a document shows the same pictures of the same
// people, whatever index the chapter has in the project.
func TestIllustrationsForChapter(t *testing.T) {
	at := func(chapters ...int) (out Illustration) {
		for _, c := range chapters {
			out.Anchors = append(out.Anchors, IllustrationAnchor{Chapter: c, Near: "Аки"})
		}
		return out
	}
	got := IllustrationsForChapter([]Illustration{at(0), at(2), at(3), at(4), at(3, 4)}, 3, 1)
	if want := []Illustration{at(0), at(0), at(1), at(1)}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v", got)
	}
}

func TestNewChapterPanels(t *testing.T) {
	long := strings.Repeat("ж", 500)
	panel := func(id string, page int) MangaPanel { return MangaPanel{PanelID: id, PageNumber: page} }
	second := panel("b", 1)
	second.Action, second.ContinuityAnchor = long, "hidden"
	second.Characters = []PanelCharacter{{ID: "char-1", Slot: PanelLeft}}
	second.Balloons = []Balloon{
		{Type: BalloonShout, SpeakerID: "char-1", Text: "later", Order: 5}, {Type: BalloonNarration, Text: "first", Order: 2},
	}
	second.SFX = []SFX{{Text: "bam"}, {Text: "tick"}}
	got := NewChapterPanels("ch007", MangaChapter{ChapterID: "other", Pages: []MangaPage{
		{PageNumber: 1, ReadingDir: ReadRTL, Style: StyleBWManga, Panels: []MangaPanel{panel("a", 1), second}},
		{PageNumber: 2, ReadingDir: ReadRTL, Style: StyleBWManga, Panels: []MangaPanel{panel("c", 2)}},
	}})
	if got.ChapterID != "ch007" || got.ReadingDir != ReadRTL || got.MangaStyle != StyleBWManga || got.Pages[1].Panels[0].Number != 3 {
		t.Errorf("chapter %+v", got)
	}
	b := got.Pages[0].Panels[1]
	// An index is the order of the balloon, not its place in the list.
	if b.Balloons[0] != (BalloonInfo{Index: 2, Kind: BalloonNarration, Text: "first"}) || b.Balloons[1].Index != 5 ||
		b.SFX[1] != (SFXInfo{Index: 2, Text: "tick"}) || len(b.Characters) != 1 || b.Characters[0] != "char-1" {
		t.Errorf("panel %+v", b)
	}
	if b.Action != strings.Repeat("ж", 200)+"…" {
		t.Errorf("action %q", b.Action)
	}
	raw, err := json.Marshal(got)
	if err != nil || strings.Contains(string(raw), "null") || strings.Contains(string(raw), "hidden") {
		t.Errorf("%s, %v", raw, err)
	}
}
