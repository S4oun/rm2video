// Package ingest turns raw source files into domain chapters.
package ingest

import (
	"fmt"
	"regexp"
	"strings"

	"rm2video/internal/domain"
)

var chapterHeading = regexp.MustCompile(`(?mi)^[ \t]*(глава|chapter|часть)[ \t]+\d+.*$`)

// SplitChapters splits plain ranobe text on "Глава N" / "Chapter N" headings.
// Text before the first heading is kept as a prologue. Text without any
// heading becomes a single chapter.
func SplitChapters(projectID, text string) []domain.Chapter {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	locs := chapterHeading.FindAllStringIndex(text, -1)
	if len(locs) == 0 {
		return []domain.Chapter{newChapter(projectID, 1, "", text)}
	}

	var out []domain.Chapter
	if pre := strings.TrimSpace(text[:locs[0][0]]); pre != "" {
		out = append(out, newChapter(projectID, 0, "Пролог", pre))
	}
	for i, loc := range locs {
		end := len(text)
		if i+1 < len(locs) {
			end = locs[i+1][0]
		}
		title := strings.TrimSpace(text[loc[0]:loc[1]])
		out = append(out, newChapter(projectID, i+1, title, text[loc[1]:end]))
	}
	return out
}

func newChapter(projectID string, index int, title, body string) domain.Chapter {
	return domain.Chapter{
		ID:    fmt.Sprintf("%s-ch%03d", projectID, index),
		Index: index,
		Title: title,
		Text:  strings.TrimSpace(body),
	}
}
