package app_test

import (
	"bytes"
	"context"
	"image/png"
	"math"
	"testing"

	"rm2video/internal/adapters/fsstore"
	"rm2video/internal/app"
	"rm2video/internal/domain"
	"rm2video/internal/ports"
)

// recordingAssembler remembers what the pipeline asked to cut and returns
// a stand-in file. The second run must not call it: the mp4 is cached.
type recordingAssembler struct {
	name  string // empty means "rec-assemble"
	calls int
	req   ports.AssembleRequest
}

func (r recordingAssembler) Name() string {
	if r.name == "" {
		return "rec-assemble"
	}
	return r.name
}

func (recordingAssembler) EstimateAssemble(context.Context, ports.AssembleRequest) (float64, error) {
	return 0, nil
}

func (r *recordingAssembler) Assemble(_ context.Context, req ports.AssembleRequest) (ports.Generated, error) {
	r.calls++
	r.req = req
	return ports.Generated{Data: []byte("mp4-bytes"), ContentType: "video/mp4", Provider: r.Name(), CostUSD: 0}, nil
}

func TestAssemblePassesStillsAndVoice(t *testing.T) {
	root := t.TempDir()
	ctx := context.Background()
	rec := &recordingAssembler{}
	p := newPipeline(t, root)
	p.Assembler = rec

	res, err := p.RunChapter(ctx, project(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if rec.calls != 1 {
		t.Fatalf("assembler calls = %d, want 1", rec.calls)
	}
	if res.VideoKey == "" {
		t.Fatal("no video key")
	}
	store, err := fsstore.New(root)
	if err != nil {
		t.Fatal(err)
	}
	got, err := store.Get(ctx, res.VideoKey)
	if err != nil || !bytes.Equal(got, []byte("mp4-bytes")) {
		t.Fatalf("stored video %q, %v", got, err)
	}
	if rec.req.Aspect != domain.AspectVertical {
		t.Errorf("aspect %q, want 9:16", rec.req.Aspect)
	}

	var shots []domain.Shot
	for _, sc := range res.Scenes {
		shots = append(shots, sc.Shots...)
	}
	if len(rec.req.Shots) != len(shots) {
		t.Fatalf("assembled %d shots, chapter has %d", len(rec.req.Shots), len(shots))
	}
	var sum float64
	var lines, clips int
	for i, s := range shots {
		got := rec.req.Shots[i]
		sum += s.DurationSec
		if got.ID != s.ID || math.Abs(got.DurationSec-s.DurationSec) > 1e-9 {
			t.Errorf("shot %d: assembled %+v, want id %s duration %v", i, got.ID, s.ID, s.DurationSec)
		}
		img, err := png.DecodeConfig(bytes.NewReader(got.Image))
		if err != nil || img.Width != 1080 || img.Height != 1920 {
			t.Errorf("shot %s: picture %dx%d, %v; want a 1080x1920 PNG", s.ID, img.Width, img.Height, err)
		}
		keyframe, ok := asset(s, domain.AssetKeyframe)
		if !ok {
			t.Fatalf("shot %s has no keyframe", s.ID)
		}
		stored, err := store.Get(ctx, keyframe)
		if err != nil || !bytes.Equal(stored, got.Image) {
			t.Errorf("shot %s: assembler did not get the rendered keyframe", s.ID)
		}
		clip, hasClip := asset(s, domain.AssetClip)
		switch {
		case s.Tier.NeedsVideoModel():
			clips++
			stored, err := store.Get(ctx, clip)
			if !hasClip || err != nil || len(got.Clip) == 0 || !bytes.Equal(stored, got.Clip) {
				t.Errorf("shot %s (%s): assembler did not get the rendered clip", s.ID, s.Tier)
			}
		case len(got.Clip) != 0:
			t.Errorf("shot %s (%s): a still got a clip", s.ID, s.Tier)
		}
		if len(got.Lines) != len(s.Dialogue) {
			t.Fatalf("shot %s: %d lines, dialogue has %d", s.ID, len(got.Lines), len(s.Dialogue))
		}
		for j, l := range s.Dialogue {
			lines++
			if math.Abs(got.Lines[j].StartSec-l.StartSec) > 1e-9 {
				t.Errorf("shot %s line %d starts at %v, want %v", s.ID, j, got.Lines[j].StartSec, l.StartSec)
			}
			audio, err := store.Get(ctx, l.AudioKey)
			if err != nil || !bytes.Equal(audio, got.Lines[j].Audio) || !bytes.HasPrefix(audio, []byte("RIFF")) {
				t.Errorf("shot %s line %d: assembler did not get the WAV", s.ID, j)
			}
		}
	}
	if lines == 0 {
		t.Fatal("the chapter has no voice line to place")
	}
	if clips == 0 {
		t.Fatal("the chapter has no T2/T3 shot: the clip path is not exercised")
	}
	if rec.req.Music != nil {
		t.Errorf("no Pipeline.Music, but the request has %d bytes of music", len(rec.req.Music))
	}
	if math.Abs(sum-res.Runtime.TotalSec) > 1e-9 {
		t.Errorf("shot timings sum to %v, runtime is %v", sum, res.Runtime.TotalSec)
	}
	var booked bool
	for _, e := range res.Ledger.Entries {
		if e.Step == app.StepAssemble && e.ChapterID == "demo-ch001" && e.Key == res.VideoKey && e.CostUSD == 0 && !e.Cached {
			booked = true
		}
	}
	if !booked {
		t.Errorf("ledger has no free assemble entry for the chapter: %+v", res.Ledger.Entries)
	}

	again := &recordingAssembler{}
	p2 := newPipeline(t, root)
	p2.Assembler = again
	res2, err := p2.RunChapter(ctx, project(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if again.calls != 0 {
		t.Fatalf("rerun encoded again (%d calls)", again.calls)
	}
	if res2.VideoKey != res.VideoKey {
		t.Errorf("rerun video %q, want %q", res2.VideoKey, res.VideoKey)
	}
	cached := false
	for _, e := range res2.Ledger.Entries {
		if e.Step == app.StepAssemble && e.Cached && e.CostUSD == 0 {
			cached = true
		}
	}
	if !cached {
		t.Errorf("rerun did not take the video from the cache: %+v", res2.Ledger.Entries)
	}
}

func asset(s domain.Shot, kind domain.AssetKind) (string, bool) {
	for _, a := range s.Assets {
		if a.Kind == kind {
			return a.Key, true
		}
	}
	return "", false
}

// The assemble cache key covers what changes the file: music added or
// changed, or a different recipe, cuts again; the same inputs do not.
func TestAssembleCacheKeyFollowsMusic(t *testing.T) {
	tests := []struct {
		name      string
		music     []byte
		recipe    string
		wantCalls int
	}{
		{name: "same inputs come from the cache", wantCalls: 0},
		{name: "music added", music: []byte("track-a"), wantCalls: 1},
		{name: "other recipe", recipe: "rec-assemble/v2", wantCalls: 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			ctx := context.Background()
			first := newPipeline(t, root)
			first.Assembler = &recordingAssembler{}
			if _, err := first.RunChapter(ctx, project(), 1); err != nil {
				t.Fatal(err)
			}

			rec := &recordingAssembler{name: tc.recipe}
			p := newPipeline(t, root)
			p.Assembler = rec
			p.Music = tc.music
			if _, err := p.RunChapter(ctx, project(), 1); err != nil {
				t.Fatal(err)
			}
			if rec.calls != tc.wantCalls {
				t.Fatalf("assembler calls = %d, want %d", rec.calls, tc.wantCalls)
			}
			if tc.wantCalls > 0 && !bytes.Equal(rec.req.Music, tc.music) {
				t.Errorf("music %q, want %q", rec.req.Music, tc.music)
			}
		})
	}
}
