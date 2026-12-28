package domain

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"
)

// TestContractExamplesDecode keeps contracts/ and the Go types in sync.
// The Python side validates the same files against the JSON Schemas.
func TestContractExamplesDecode(t *testing.T) {
	cases := map[string]any{
		"../../contracts/examples/story_bible.json": &StoryBible{},
		"../../contracts/examples/scenes.json":      &[]Scene{},

		"../../contracts/examples/character_bible.json": &CharacterBible{},
		"../../contracts/examples/manga_chapter.json":   &MangaChapter{},
	}
	for path, target := range cases {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(target); err != nil {
			t.Errorf("%s does not match Go types: %v", path, err)
		}
	}
}
