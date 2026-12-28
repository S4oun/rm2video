package comfyui

import (
	"strings"

	"rm2video/internal/domain"
	"rm2video/internal/ports"
)

// dualPromptVersion is part of the provider name when the panel_dual
// workflow is used. Bump it when changing how splitDual or prompts divide a
// request.
const dualPromptVersion = "2"

// dualSide is one half of a two-character picture.
type dualSide struct {
	character domain.Character
	ref       []byte
	slot      domain.PanelSlot // empty if the action does not say
	details   string           // emotion, pose and state from the action
}

// dualFrame is a shot of two characters taken apart.
type dualFrame struct {
	action      string // without what it says about each character
	left, right dualSide
}

// splitDual splits a shot of exactly two characters into its halves. ok is
// false if there are fewer or more of them, or one has no reference.
//
// Each half takes the first reference of its character: the workflow reads a
// face from it, and several pictures joined side by side would shrink it.
// The sides come from the shot's action; if it does not tell them apart, the
// first character stands on the left.
func splitDual(req ports.KeyframeRequest) (frame dualFrame, ok bool) {
	if len(req.Characters) != 2 || req.Characters[0].ID == req.Characters[1].ID {
		return dualFrame{}, false
	}
	var sides [2]dualSide
	for i, c := range req.Characters {
		sides[i].character = c
		for _, r := range req.References {
			if r.CharacterID == c.ID && len(r.Data) > 0 {
				sides[i].ref = r.Data
				break
			}
		}
		if sides[i].ref == nil {
			return dualFrame{}, false
		}
	}
	frame.action = readAction(req.Shot.Action, &sides)
	frame.left, frame.right = sides[0], sides[1]
	// One known side is enough: the other character gets what is left.
	first, second := sides[0].slot, sides[1].slot
	if first != second && (first == domain.PanelRight || second == domain.PanelLeft) {
		frame.left, frame.right = sides[1], sides[0]
	}
	return frame, true
}

// readAction moves what the action says about each character into its side
// and returns the rest. The format is that of domain.PanelActionSeparator:
// the first part is what happens, whatever it looks like, and each character
// has one part, namesakes in the order of the cast. An action in any other
// form, as in a video shot, is returned whole.
func readAction(action string, sides *[2]dualSide) string {
	parts := strings.Split(action, domain.PanelActionSeparator)
	common := parts[:1:1]
parts:
	for _, part := range parts[1:] {
		for i := range sides {
			if sides[i].slot != "" {
				continue
			}
			if slot, details, ok := slotDetails(part, sides[i].character.Name); ok {
				sides[i].slot, sides[i].details = slot, details
				continue parts
			}
		}
		common = append(common, part)
	}
	return strings.Join(common, domain.PanelActionSeparator)
}

// slotDetails reads a part of an action as the place of the named character
// and what else it says about them. ok is false if it is anything else. Only
// the start of the part counts, so "Joann on the left" says nothing of Ann.
func slotDetails(part, name string) (slot domain.PanelSlot, details string, ok bool) {
	name = domain.PanelActionText(name)
	rest, found := strings.CutPrefix(part, name+" ")
	if name == "" || !found {
		return "", "", false
	}
	where, details, _ := strings.Cut(rest, ", ")
	for _, slot := range []domain.PanelSlot{domain.PanelLeft, domain.PanelCenter, domain.PanelRight} {
		if where == slot.Place() {
			return slot, details, true
		}
	}
	return "", "", false
}

// prompts divides keyframePrompt into what is common to the frame and what
// belongs to one half: the looks, emotion and pose of the character there.
// Keeping those out of the common prompt is what stops them from mixing.
func (f dualFrame) prompts(req ports.KeyframeRequest) (base, left, right string) {
	req.Shot.Action = f.action
	req.Characters = nil
	return keyframePrompt(req),
		joinPrompt(f.left.character.Appearance, f.left.details),
		joinPrompt(f.right.character.Appearance, f.right.details)
}
