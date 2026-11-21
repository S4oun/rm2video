package ingest

import "testing"

func TestSplitChapters(t *testing.T) {
	text := "Предисловие автора.\n\nГлава 1. Начало\nАки проснулась.\n\nГлава 2\nРен ушёл.\n"
	got := SplitChapters("p", text)
	if len(got) != 3 {
		t.Fatalf("want prologue + 2 chapters, got %d: %+v", len(got), got)
	}
	if got[0].Index != 0 || got[1].Title != "Глава 1. Начало" || got[2].Text != "Рен ушёл." {
		t.Fatalf("unexpected split: %+v", got)
	}
	if got[1].ID != "p-ch001" {
		t.Fatalf("unexpected id %q", got[1].ID)
	}
}

func TestSplitChaptersWithoutHeadings(t *testing.T) {
	got := SplitChapters("p", "Просто текст.")
	if len(got) != 1 || got[0].Index != 1 {
		t.Fatalf("want single chapter, got %+v", got)
	}
}
