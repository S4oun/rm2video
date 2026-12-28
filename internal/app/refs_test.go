package app

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"rm2video/internal/adapters/fake"
	"rm2video/internal/domain"
)

// renderShot and characterSheets both write run.refs. runChapter is what
// normally allocates the map; a caller that skips it must not panic on a
// nil map.
func TestNilRefsDoNotPanicOutsideRunChapter(t *testing.T) {
	const refKey = "user/aki.png"
	ref := []byte("aki-bytes")

	t.Run("renderShot", func(t *testing.T) {
		store := memStore{refKey: ref}
		p := &Pipeline{Images: fake.Images{}, Store: store, Runs: &memJournal{}, Style: "anime"}
		run := newRun(t, 10)
		run.aspect = domain.AspectVertical
		shot := &domain.Shot{
			ID: "sh1", DurationSec: 4, Tier: domain.TierStillMotion, Status: domain.ShotVoiced,
			Camera: "close-up", Action: "waits at the gate", Characters: []string{"char-1"},
		}
		bible := domain.StoryBible{Characters: []domain.Character{{
			ID: "char-1", Name: "Аки",
			RefImages: []domain.AssetRef{{Kind: domain.AssetRefImage, Key: refKey}},
		}}}

		if err := p.renderShot(context.Background(), run, bible, shot); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(run.refs[refKey], ref) {
			t.Fatalf("refs[%s] = %q, want the stored reference", refKey, run.refs[refKey])
		}
	})

	t.Run("characterSheets", func(t *testing.T) {
		p := &Pipeline{Images: fake.Images{}, Store: memStore{}, Runs: &memJournal{}, Style: "anime"}
		run := newRun(t, 10)
		bible := &domain.StoryBible{Characters: []domain.Character{{
			ID: "char-1", Name: "Аки", Appearance: "red scarf",
		}}}
		scenes := []domain.Scene{{Shots: []domain.Shot{{
			ID: "sh1", Tier: domain.TierStillMotion, Characters: []string{"char-1"},
		}}}}

		if err := p.characterSheets(context.Background(), run, "demo", bible, scenes, nil); err != nil {
			t.Fatal(err)
		}
		if len(run.refs) != 1 {
			t.Fatalf("refs = %#v, want the generated sheet", run.refs)
		}
		for key, data := range run.refs {
			if !strings.HasPrefix(key, StepCharacterSheet+"/") || !bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")) {
				t.Fatalf("stored sheet %s is not a PNG (%d bytes)", key, len(data))
			}
		}
	})
}
