// Package ingest turns raw source files into domain chapters.
package ingest

import (
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"rm2video/internal/domain"
)

var chapterHeading = regexp.MustCompile(`(?mi)^[ \t]*(глава|chapter|часть)[ \t]+\d+.*$`)

// SplitChapters splits plain ranobe text on "Глава N" / "Chapter N" headings.
// Text before the first heading is kept as a prologue. Text without any
// heading becomes a single chapter.
func SplitChapters(projectID, text string) []domain.Chapter {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	return splitAt(projectID, text, chapterHeading.FindAllStringIndex(text, -1))
}

// splitAt cuts text at the headings, given as [start, end) byte offsets.
func splitAt(projectID, text string, headings [][]int) []domain.Chapter {
	if len(headings) == 0 {
		return []domain.Chapter{newChapter(projectID, 1, "", text)}
	}

	var out []domain.Chapter
	if pre := strings.TrimSpace(text[:headings[0][0]]); pre != "" {
		out = append(out, newChapter(projectID, 0, "Пролог", pre))
	}
	for i, loc := range headings {
		end := len(text)
		if i+1 < len(headings) {
			end = headings[i+1][0]
		}
		title := strings.TrimSpace(text[loc[0]:loc[1]])
		out = append(out, newChapter(projectID, i+1, title, text[loc[1]:end]))
	}
	return out
}

// chapterAt is the index splitAt gives to the chapter around a byte offset.
func chapterAt(headings [][]int, offset int) int {
	if len(headings) == 0 {
		return 1
	}
	return sort.Search(len(headings), func(i int) bool { return headings[i][0] > offset })
}

func newChapter(projectID string, index int, title, body string) domain.Chapter {
	return domain.Chapter{
		ID:    fmt.Sprintf("%s-ch%03d", projectID, index),
		Index: index,
		Title: title,
		Text:  strings.TrimSpace(body),
	}
}

// ParseFile reads a source file by the extension of its name: .docx, .epub
// or, for any other, plain text.
func ParseFile(projectID, name string, data []byte) (Document, error) {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".docx":
		return ParseDocx(projectID, data)
	case ".epub":
		return ParseEpub(projectID, data)
	}
	return Document{Chapters: SplitChapters(projectID, string(data))}, nil
}
