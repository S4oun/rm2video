// Package contracts embeds the JSON Schemas in this directory, so Go code
// validates against the very files the Python workers and the contract
// tests use. It is a leaf package: it imports nothing internal.
package contracts

import _ "embed"

//go:embed story_bible.schema.json
var storyBible []byte

//go:embed scenes.schema.json
var scenes []byte

//go:embed character_bible.schema.json
var characterBible []byte

//go:embed manga_chapter.schema.json
var mangaChapter []byte

// StoryBibleSchema returns story_bible.schema.json.
func StoryBibleSchema() []byte { return append([]byte(nil), storyBible...) }

// ScenesSchema returns scenes.schema.json.
func ScenesSchema() []byte { return append([]byte(nil), scenes...) }

// CharacterBibleSchema returns character_bible.schema.json.
func CharacterBibleSchema() []byte { return append([]byte(nil), characterBible...) }

// MangaChapterSchema returns manga_chapter.schema.json.
func MangaChapterSchema() []byte { return append([]byte(nil), mangaChapter...) }
