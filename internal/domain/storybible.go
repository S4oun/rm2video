package domain

import (
	"encoding/json"
	"fmt"
)

// AssetKind classifies a stored binary.
type AssetKind string

const (
	AssetPanel    AssetKind = "panel"
	AssetRefImage AssetKind = "ref_image"
	AssetKeyframe AssetKind = "keyframe"
	AssetClip     AssetKind = "clip"
	AssetSpeech   AssetKind = "speech"
)

// AssetRef points at a content-addressed blob in the asset store.
type AssetRef struct {
	Kind AssetKind `json:"kind"`
	Key  string    `json:"key"`
}

// Character is a canonical description used by every generation step. Its
// voice is not here: voices are cast in Project.Voices, so a recast does not
// change any image or clip cache key.
type Character struct {
	ID          string     `json:"id"`
	Name        string     `json:"name"`
	Aliases     []string   `json:"aliases,omitempty"`
	Appearance  string     `json:"appearance"`
	Personality string     `json:"personality,omitempty"`
	RefImages   []AssetRef `json:"ref_images,omitempty"`
}

// Location is a recurring place.
type Location struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
}

// StoryBible is the single source of truth about the world of the work.
// The user can edit it; generation steps only read it.
type StoryBible struct {
	Version    int               `json:"version"`
	Characters []Character       `json:"characters"`
	Locations  []Location        `json:"locations"`
	Glossary   map[string]string `json:"glossary,omitempty"`
}

// Validate checks that ids are present and unique.
func (b StoryBible) Validate() error {
	seen := make(map[string]struct{}, len(b.Characters)+len(b.Locations))
	for _, c := range b.Characters {
		if c.ID == "" || c.Name == "" {
			return invalidf("character must have id and name: %+v", c)
		}
		if _, dup := seen[c.ID]; dup {
			return invalidf("duplicate id %q in story bible", c.ID)
		}
		seen[c.ID] = struct{}{}
	}
	for _, l := range b.Locations {
		if l.ID == "" {
			return invalidf("location must have id: %+v", l)
		}
		if _, dup := seen[l.ID]; dup {
			return invalidf("duplicate id %q in story bible", l.ID)
		}
		seen[l.ID] = struct{}{}
	}
	return nil
}

// Character looks a character up by id.
func (b StoryBible) Character(id string) (Character, bool) {
	for _, c := range b.Characters {
		if c.ID == id {
			return c, true
		}
	}
	return Character{}, false
}

// HasLocation reports whether a location id exists.
func (b StoryBible) HasLocation(id string) bool {
	for _, l := range b.Locations {
		if l.ID == id {
			return true
		}
	}
	return false
}

// MarshalJSON writes empty lists as [] instead of null, as the contract
// in contracts/story_bible.schema.json requires.
func (b StoryBible) MarshalJSON() ([]byte, error) {
	type plain StoryBible
	if b.Characters == nil {
		b.Characters = []Character{}
	}
	if b.Locations == nil {
		b.Locations = []Location{}
	}
	out, err := json.Marshal(plain(b))
	if err != nil {
		return nil, fmt.Errorf("marshal story bible: %w", err)
	}
	return out, nil
}
