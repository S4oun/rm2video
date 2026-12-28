package fsstore

import (
	"context"
	"errors"
	"os"
	"reflect"
	"testing"

	"rm2video/internal/domain"
	"rm2video/internal/ports"
)

func TestProjectAndScenesRoundTrip(t *testing.T) {
	ctx := context.Background()
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	proj := domain.Project{
		ID: "demo", Rights: domain.RightsOwn, Aspect: domain.AspectHorizontal,
		Chapters: []domain.Chapter{{ID: "demo-ch001", Index: 1, Text: "Раз."}},
		Bible:    domain.StoryBible{Version: 1, Characters: []domain.Character{{ID: "c", Name: "Аки"}}, Locations: []domain.Location{}},
	}
	scenes := []domain.Scene{{ID: "sc", Shots: []domain.Shot{{
		ID: "sh", SceneID: "sc", Status: domain.ShotRejected, Take: 2, Characters: []string{},
		Dialogue: []domain.Line{{Text: "Раз.", AudioKey: "speech/a", StartSec: 0.25, DurationSec: 1.1}},
		Assets:   []domain.AssetRef{{Kind: domain.AssetKeyframe, Key: "keyframe/k"}}, CostUSD: 0.04,
	}}}}
	if err := s.SaveProject(ctx, proj); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveScenes(ctx, "demo", 1, scenes); err != nil {
		t.Fatal(err)
	}
	if got, err := s.LoadProject(ctx, "demo"); err != nil || !reflect.DeepEqual(got, proj) {
		t.Errorf("project: %v\n%+v\n%+v", err, got, proj)
	}
	if got, err := s.LoadScenes(ctx, "demo", 1); err != nil || !reflect.DeepEqual(got, scenes) {
		t.Errorf("scenes: %v\n%+v\n%+v", err, got, scenes)
	}
}

// The start of a chapter and its result are separate files: a start without a
// result must not look like a finished chapter.
func TestMangaRoundTrip(t *testing.T) {
	ctx := context.Background()
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bible := domain.CharacterBible{Characters: []domain.MangaCharacter{{ID: "c", Name: "Аки"}}}
	start := domain.MangaStart{ChapterIndex: 1, ChapterSHA256: "ab", Bible: bible}
	if _, err := s.LoadMangaStart(ctx, "demo", 1); !errors.Is(err, ports.ErrNotFound) {
		t.Errorf("want ErrNotFound, got %v", err)
	}
	if err := s.SaveMangaStart(ctx, "demo", start); err != nil {
		t.Fatal(err)
	}
	if got, err := s.LoadMangaStart(ctx, "demo", 1); err != nil || !reflect.DeepEqual(got, start) {
		t.Errorf("start: %v, %+v", err, got)
	}
	if _, err := s.LoadManga(ctx, "demo", 1); !errors.Is(err, ports.ErrNotFound) {
		t.Errorf("want ErrNotFound, got %v", err)
	}
	made := domain.MangaAdaptation{ChapterIndex: 1, Bible: bible, PanelAssets: map[string]string{"p": "panel/k"}}
	if err := s.SaveManga(ctx, "demo", made); err != nil {
		t.Fatal(err)
	}
	if got, err := s.LoadManga(ctx, "demo", 1); err != nil || !reflect.DeepEqual(got, made) {
		t.Errorf("manga: %v, %+v", err, got)
	}
}

// Only a missing file is ErrNotFound: a damaged one must not look like a
// chapter that was never saved.
func TestLoadErrors(t *testing.T) {
	ctx := context.Background()
	s, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SaveScenes(ctx, "demo", 1, nil); err != nil {
		t.Fatal(err)
	}
	path, err := s.ScenesPath("demo", 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`[{"id":`), 0o600); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name     string
		project  string
		chapter  int
		notFound bool
	}{
		{"damaged", "demo", 1, false},
		{"other chapter", "demo", 2, true},
		{"other project", "nope", 1, true},
		{"id outside the root", "../demo", 1, false},
		{"empty id", "", 1, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := s.LoadScenes(ctx, tc.project, tc.chapter)
			if err == nil || errors.Is(err, ports.ErrNotFound) != tc.notFound {
				t.Errorf("LoadScenes: ErrNotFound=%v wanted, got %v", tc.notFound, err)
			}
		})
	}
	for id, notFound := range map[string]bool{"nope": true, "..": false, `a\b`: false} {
		if _, err := s.LoadProject(ctx, id); err == nil || errors.Is(err, ports.ErrNotFound) != notFound {
			t.Errorf("LoadProject(%q): ErrNotFound=%v wanted, got %v", id, notFound, err)
		}
	}
	if err := s.SaveProject(ctx, domain.Project{ID: "../evil"}); err == nil {
		t.Error("a project id outside the root was saved")
	}
}
