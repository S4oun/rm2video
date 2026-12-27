package domain

import (
	"errors"
	"testing"
)

func TestReplay(t *testing.T) {
	tests := []struct {
		status ShotStatus
		ok     bool
	}{
		{ShotPlanned, true},
		{ShotVoiced, true},
		{ShotKeyframed, true},
		{ShotAnimated, true},
		{ShotApproved, false},
		{ShotRejected, false},
	}
	for _, tc := range tests {
		t.Run(string(tc.status), func(t *testing.T) {
			s := Shot{
				ID: "sh", Tier: TierI2V, Status: tc.status, Take: 2, DurationSec: 3,
				Dialogue: []Line{{Text: "Раз.", AudioKey: "speech/a", StartSec: 0.25, DurationSec: 1}},
				Assets:   []AssetRef{{Kind: AssetPanel, Key: "p"}, {Kind: AssetSpeech, Key: "speech/a"}, {Kind: AssetKeyframe, Key: "k"}},
			}
			err := s.Replay()
			if !tc.ok {
				if !errors.Is(err, ErrInvalid) || s.Status != tc.status || len(s.Assets) != 3 {
					t.Fatalf("want a refusal that changes nothing, got %v, %+v", err, s)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if s.Status != ShotPlanned || s.Take != 2 || s.DurationSec != 3 {
				t.Errorf("want the same take planned again, got %+v", s)
			}
			if len(s.Assets) != 1 || s.Assets[0].Kind != AssetPanel || s.Dialogue[0] != (Line{Text: "Раз."}) {
				t.Errorf("want only the source panel and the plain line left, got %+v", s)
			}
		})
	}
}

func TestValidateSaved(t *testing.T) {
	tests := []struct {
		name   string
		status ShotStatus
		take   int
		ok     bool
	}{
		{"rejected later take", ShotRejected, 3, true},
		{"no status", "", 0, false},
		{"unknown status", "done", 0, false},
		{"negative take", ShotKeyframed, -1, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			scenes := []Scene{{ID: "sc", Shots: []Shot{{
				ID: "sh", SceneID: "sc", Tier: TierStillMotion, DurationSec: 3, Status: tc.status, Take: tc.take,
			}}}}
			if err := ValidateSaved(scenes, StoryBible{}); (err == nil) != tc.ok || (err != nil && !errors.Is(err, ErrInvalid)) {
				t.Errorf("ok=%v, got %v", tc.ok, err)
			}
		})
	}
	if err := ValidateSaved(nil, StoryBible{}); !errors.Is(err, ErrInvalid) {
		t.Errorf("no scenes: want ErrInvalid, got %v", err)
	}
}
