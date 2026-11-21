package domain

import (
	"errors"
	"testing"
)

func bible() StoryBible {
	return StoryBible{
		Version:    1,
		Characters: []Character{{ID: "c1", Name: "Аки"}, {ID: "c2", Name: "Рен"}},
		Locations:  []Location{{ID: "l1", Name: "Школа"}},
	}
}

func TestProjectRequiresDeclaredRights(t *testing.T) {
	base := Project{
		ID: "p1", Source: SourceRanobe, Mode: ModeRecap, Aspect: AspectVertical,
		Chapters: []Chapter{{ID: "p1-ch001", Index: 1, Text: "..."}},
	}
	tests := []struct {
		name         string
		rights       RightsBasis
		wantInvalid  bool
		wantRequired bool
	}{
		{"own", RightsOwn, false, false},
		{"licensed", RightsLicensed, false, false},
		{"public domain", RightsPublicDomain, false, false},
		{"not declared", "", true, true},
		{"unknown basis", "fair_use", true, false},
		{"wrong case", "Own", true, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := base
			p.Rights = tc.rights
			err := p.Validate()
			if got := errors.Is(err, ErrInvalid); got != tc.wantInvalid {
				t.Fatalf("ErrInvalid: want %v, got error %v", tc.wantInvalid, err)
			}
			if got := errors.Is(err, ErrRightsRequired); got != tc.wantRequired {
				t.Fatalf("ErrRightsRequired: want %v, got error %v", tc.wantRequired, err)
			}
		})
	}
}

func TestProjectRequiresFrameFormat(t *testing.T) {
	for _, tc := range []struct {
		aspect AspectRatio
		valid  bool
	}{
		{AspectVertical, true}, {AspectHorizontal, true}, {AspectSquare, true},
		{"", false}, {"9x16", false}, {"4:3", false},
	} {
		p := Project{
			ID: "p1", Source: SourceRanobe, Mode: ModeRecap, Rights: RightsOwn, Aspect: tc.aspect,
			Chapters: []Chapter{{ID: "p1-ch001", Index: 1, Text: "..."}},
		}
		if err := p.Validate(); (err == nil) != tc.valid || (err != nil && !errors.Is(err, ErrInvalid)) {
			t.Errorf("aspect %q: valid=%v, got error %v", tc.aspect, tc.valid, err)
		}
	}
}

func TestStoryBibleRejectsDuplicateIDs(t *testing.T) {
	b := bible()
	b.Locations = append(b.Locations, Location{ID: "c1", Name: "dup"})
	if err := b.Validate(); !errors.Is(err, ErrInvalid) {
		t.Fatalf("want ErrInvalid, got %v", err)
	}
}

func TestShotValidate(t *testing.T) {
	base := Shot{ID: "s1", SceneID: "sc1", DurationSec: 4, Tier: TierStillMotion, Status: ShotPlanned}
	tests := []struct {
		name    string
		mutate  func(*Shot)
		wantErr bool
	}{
		{"ok", func(*Shot) {}, false},
		{"unknown tier", func(s *Shot) { s.Tier = "T9" }, true},
		{"zero duration", func(s *Shot) { s.DurationSec = 0 }, true},
		{"too long", func(s *Shot) { s.DurationSec = 30 }, true},
		{"unknown character", func(s *Shot) { s.Characters = []string{"ghost"} }, true},
		{"unknown speaker", func(s *Shot) { s.Dialogue = []Line{{CharacterID: "ghost", Text: "..."}} }, true},
		{"narrator line", func(s *Shot) { s.Dialogue = []Line{{Text: "Тем временем..."}} }, false},
		{"unknown location", func(s *Shot) { s.LocationID = "nowhere" }, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := base
			tc.mutate(&s)
			err := s.Validate(bible())
			if (err != nil) != tc.wantErr {
				t.Fatalf("wantErr=%v, got %v", tc.wantErr, err)
			}
		})
	}
}

func TestShotTransitions(t *testing.T) {
	s := Shot{ID: "s1", Status: ShotPlanned}
	for _, to := range []ShotStatus{ShotKeyframed, ShotAnimated, ShotVoiced, ShotApproved, ShotRejected, ShotPlanned} {
		if err := s.Transition(to); err != nil {
			t.Fatalf("legal transition failed: %v", err)
		}
	}
	if err := s.Transition(ShotApproved); err == nil {
		t.Fatal("planned -> approved must be rejected")
	}
}

func TestTierCapabilities(t *testing.T) {
	if TierMotionComic.NeedsKeyframe() {
		t.Error("T0 reuses panels, no keyframe")
	}
	if !TierI2V.NeedsVideoModel() || TierStillMotion.NeedsVideoModel() {
		t.Error("only T2/T3 need a video model")
	}
}

func TestRejectedShotStartsNewTake(t *testing.T) {
	s := Shot{ID: "s1", Status: ShotVoiced, Assets: []AssetRef{
		{Kind: AssetPanel, Key: "panel/1"}, {Kind: AssetKeyframe, Key: "keyframe/1"}, {Kind: AssetSpeech, Key: "speech/1"},
	}}
	if err := s.Transition(ShotRejected); err != nil {
		t.Fatal(err)
	}
	if err := s.Transition(ShotPlanned); err != nil {
		t.Fatal(err)
	}
	if s.Take != 1 {
		t.Fatalf("want take 1, got %d", s.Take)
	}
	if len(s.Assets) != 1 || s.Assets[0].Kind != AssetPanel {
		t.Fatalf("retake must keep only source assets, got %+v", s.Assets)
	}
}
