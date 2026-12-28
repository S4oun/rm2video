package app

import (
	"slices"
	"testing"

	"rm2video/internal/domain"
)

// The exact text is a contract: internal/adapters/comfyui reads the sides and
// the details of each character out of it (domain.PanelActionSeparator).
func TestPanelShotAction(t *testing.T) {
	bible := domain.CharacterBible{Characters: []domain.MangaCharacter{
		{ID: "char-1", Name: "Ann", ArcState: "bandaged left arm; black cloak"},
		{ID: "char-2", Name: "Ren"},
		{ID: "char-3", Name: "Yuna; the Gray"},
	}}
	tests := []struct {
		name  string
		panel domain.MangaPanel
		want  string
	}{
		{"action only", domain.MangaPanel{Action: "Rain falls"}, "Rain falls"},
		{"every slot and detail", domain.MangaPanel{
			Action: "They talk",
			Characters: []domain.PanelCharacter{
				{ID: "char-1", Slot: domain.PanelLeft, Emotion: "calm", Pose: " arms crossed "},
				{ID: "char-2", Slot: domain.PanelRight, Emotion: "angry"},
				{ID: "char-3", Slot: domain.PanelCenter},
			},
			ContinuityAnchor: "night street",
		}, "They talk; Ann on the left, calm, arms crossed, bandaged left arm, black cloak; Ren on the right, angry; Yuna, the Gray in the center; night street"},
		{"semicolons everywhere", domain.MangaPanel{
			Action:           "They talk; rain falls",
			Characters:       []domain.PanelCharacter{{ID: "char-2", Slot: domain.PanelLeft, Emotion: "sad; tired;", Pose: ";"}},
			ContinuityAnchor: "night;street",
		}, "They talk, rain falls; Ren on the left, sad, tired; night, street"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			shot := panelShot(tc.panel, bible)
			if shot.Action != tc.want {
				t.Errorf("got\n%s\nwant\n%s", shot.Action, tc.want)
			}
			var ids []string
			for _, c := range tc.panel.Characters {
				ids = append(ids, c.ID)
			}
			if !slices.Equal(shot.Characters, ids) {
				t.Errorf("characters %q, want the order of the panel %q", shot.Characters, ids)
			}
		})
	}
}
