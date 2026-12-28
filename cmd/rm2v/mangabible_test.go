package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"rm2video/internal/app"
	"rm2video/internal/domain"
	"rm2video/internal/ingest"
)

func writeBible(t *testing.T, path string, b domain.CharacterBible) {
	t.Helper()
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	write(t, path, raw)
}

// A rerun of an early chapter is free and does not turn the story back.
func TestMangaBibleRerun(t *testing.T) {
	const (
		one = "Когда Аки вышла, её ждал Рен.\nОна ждала, и Рен молчал.\nУтро было тихим, и Аки молчала."
		two = "Вечером Рен встретил Юна.\nРядом с ним Юна казалась выше, и Рен молчал.\nСнег шёл до ночи."
	)
	tests := []struct {
		name          string
		first, second func(dir string) []string // -in and -chapter
	}{
		{"chapters of one file",
			func(dir string) []string { return []string{"-in", filepath.Join(dir, "book.txt"), "-chapter", "1"} },
			func(dir string) []string { return []string{"-in", filepath.Join(dir, "book.txt"), "-chapter", "2"} }},
		{"a file per chapter",
			func(dir string) []string { return []string{"-in", filepath.Join(dir, "one.txt")} },
			func(dir string) []string { return []string{"-in", filepath.Join(dir, "two.txt")} }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			write(t, filepath.Join(dir, "one.txt"), []byte(one))
			write(t, filepath.Join(dir, "two.txt"), []byte(two))
			write(t, filepath.Join(dir, "book.txt"), []byte("Глава 1\n"+one+"\nГлава 2\n"+two))
			bible := filepath.Join(dir, "bible.json")
			run := func(args []string) mangaSummary {
				t.Helper()
				return runManga(t, append(args, "-out", filepath.Join(dir, "out"), "-bible", bible)...)
			}
			run(tc.first(dir))
			if s := run(tc.second(dir)); s.SpentUSD == 0 {
				t.Fatal("chapter 2 cost nothing")
			}
			after := parseBible(t, bible)
			if len(after.Characters) != 3 {
				t.Fatalf("bible %+v", after)
			}
			for _, args := range [][]string{tc.first(dir), tc.second(dir), tc.first(dir)} {
				if s := run(args); s.SpentUSD != 0 || s.CacheHits != s.Steps {
					t.Errorf("rerun of %v: $%v, %d hits of %d", args, s.SpentUSD, s.CacheHits, s.Steps)
				}
			}
			if was, now := fingerprint(t, after), fingerprint(t, parseBible(t, bible)); was != now {
				t.Error("reruns changed the bible")
			}

			// What the author changes is not ignored for the sake of the cache.
			after.Characters[0].FixedTraits.Hair = "white hair"
			writeBible(t, bible, after)
			if s := run(tc.first(dir)); s.SpentUSD == 0 || !strings.Contains(read(t, s.Sheet), "white hair") {
				t.Errorf("the change was ignored: %+v", s)
			}
			if s := run(tc.first(dir)); s.SpentUSD != 0 {
				t.Errorf("rerun after the change: $%v", s.SpentUSD)
			}
		})
	}
}

func fingerprint(t *testing.T, b domain.CharacterBible) string {
	t.Helper()
	f, err := b.Fingerprint()
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func TestSharedBibleSave(t *testing.T) {
	who := func(id, name, arc string) domain.MangaCharacter {
		return domain.MangaCharacter{ID: id, Name: name, ArcState: arc}
	}
	bibleOf := func(c ...domain.MangaCharacter) domain.CharacterBible {
		return domain.CharacterBible{Characters: c}
	}
	begin := func(t *testing.T, path, out string, index int) *sharedBible {
		t.Helper()
		b, err := openBible(path, out)
		if err != nil {
			t.Fatal(err)
		}
		if err := b.begin(domain.Chapter{Index: index, Text: "x"}, "demo", "llm"); err != nil {
			t.Fatal(err)
		}
		return b
	}
	setup := func(t *testing.T) (path, out string) {
		dir := t.TempDir()
		path, out = filepath.Join(dir, "bible.json"), filepath.Join(dir, "out")
		if err := begin(t, path, out, 1).save(context.Background(), bibleOf(who("1", "Аки", "1"))); err != nil {
			t.Fatal(err)
		}
		return path, out
	}

	t.Run("arc state of a later chapter", func(t *testing.T) {
		path, out := setup(t)
		if err := begin(t, path, out, 2).save(context.Background(), bibleOf(who("1", "Аки", "2"))); err != nil {
			t.Fatal(err)
		}
		if err := begin(t, path, out, 1).save(context.Background(), bibleOf(who("1", "Аки", "1"))); err != nil {
			t.Fatal(err)
		}
		if got := parseBible(t, path).Characters[0].ArcState; got != "2" {
			t.Errorf("arc state of chapter %s", got)
		}
	})
	t.Run("changed by the author during the run", func(t *testing.T) {
		path, out := setup(t)
		run := begin(t, path, out, 2)
		edited := bibleOf(who("1", "Аки", "1"), who("9", "Мия", ""))
		edited.Characters[0].FixedTraits.Hair = "white"
		writeBible(t, path, edited)
		if err := run.save(context.Background(), bibleOf(who("1", "Аки", "2"), who("2", "Рен", ""))); err != nil {
			t.Fatal(err)
		}
		got := parseBible(t, path)
		if len(got.Characters) != 3 || got.Characters[0].FixedTraits.Hair != "white" || got.Characters[0].ArcState != "2" ||
			got.Characters[1].Name != "Мия" || got.Characters[2].Name != "Рен" {
			t.Errorf("bible %+v", got)
		}
	})
	t.Run("another chapter finished during the run", func(t *testing.T) {
		path, out := setup(t)
		second, third := begin(t, path, out, 2), begin(t, path, out, 3)
		if err := third.save(context.Background(), bibleOf(who("1", "Аки", "3"), who("3", "Юна", ""))); err != nil {
			t.Fatal(err)
		}
		if err := second.save(context.Background(), bibleOf(who("1", "Аки", "2"), who("2", "Рен", ""))); err != nil {
			t.Fatal(err)
		}
		if got := parseBible(t, path); len(got.Characters) != 3 || got.Characters[0].ArcState != "3" {
			t.Errorf("bible %+v", got)
		}
	})
	for name, data := range map[string]string{
		"broken during the run":              `{"characters":[`,
		"the id was taken by another person": `{"characters":[{"id":"1","name":"Аки","fixed_traits":{}},{"id":"2","name":"Юна","fixed_traits":{}}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			path, out := setup(t)
			run := begin(t, path, out, 2)
			write(t, path, []byte(data))
			err := run.save(context.Background(), bibleOf(who("1", "Аки", "2"), who("2", "Рен", "")))
			if !errors.Is(err, domain.ErrInvalid) || !strings.Contains(err.Error(), "is left alone") || !strings.Contains(err.Error(), path) {
				t.Errorf("got %v", err)
			}
			if read(t, path) != data {
				t.Error("the file was overwritten")
			}
		})
	}
	t.Run("damaged log", func(t *testing.T) {
		path, out := setup(t)
		b, err := openBible(path, out)
		if err != nil {
			t.Fatal(err)
		}
		write(t, b.logPath, []byte("{"))
		if _, err := openBible(path, out); err == nil || !strings.Contains(err.Error(), b.logPath) {
			t.Errorf("got %v", err)
		}
	})
}

// The change is saved before the export; if a reader holds chapter.cbz open,
// the export is repeated for free.
func TestMangaRegenAfterAFailedExport(t *testing.T) {
	dir := t.TempDir()
	in, out := write(t, filepath.Join(dir, "demo.txt"), []byte(demoText)), filepath.Join(dir, "out")
	s := runManga(t, "-in", in, "-out", out)
	first := read(t, s.CBZ)
	regen := func(args ...string) (mangaSummary, error) {
		var stdout bytes.Buffer
		err := dispatch(context.Background(), append([]string{"manga", "regen", "-project", "demo", "-panel", "2", "-out", out}, args...), &stdout)
		var sum mangaSummary
		if err == nil {
			err = json.Unmarshal(stdout.Bytes(), &sum)
		}
		return sum, err
	}
	if err := os.Remove(s.CBZ); err != nil {
		t.Fatal(err)
	}
	blocker := filepath.Join(s.CBZ, "x") // a directory cannot be replaced by a file
	if err := os.Mkdir(s.CBZ, 0o750); err != nil {
		t.Fatal(err)
	}
	write(t, blocker, nil)
	if _, err := regen(); err == nil || !strings.Contains(err.Error(), "-seed 1") {
		t.Fatalf("got %v", err)
	}
	if err := os.RemoveAll(s.CBZ); err != nil {
		t.Fatal(err)
	}
	again, err := regen("-seed", "1")
	if err != nil || again.SpentUSD != 0 || again.CacheHits != again.Steps || read(t, s.CBZ) == first {
		t.Errorf("%+v, %v", again, err)
	}
	back, err := regen("-seed", "0")
	if err != nil || back.SpentUSD != 0 || read(t, s.CBZ) != first {
		t.Errorf("take 0: %+v, %v", back, err)
	}
}

func TestMangaDiscardEdits(t *testing.T) {
	dir := t.TempDir()
	in, out := write(t, filepath.Join(dir, "demo.txt"), []byte(demoText)), filepath.Join(dir, "out")
	s := runManga(t, "-in", in, "-out", out)
	edit := func(text string, flags ...string) error {
		return dispatch(context.Background(), append([]string{"manga", "edit-balloon", "-project", "demo", "-out", out,
			"-panel", "3", "-balloon", "1", "-text", text}, flags...), &bytes.Buffer{})
	}
	if err := edit("Секрет!"); err != nil {
		t.Fatal(err)
	}
	args := []string{"manga", "-in", in, "-out", out, "-rights", "own"}
	err := dispatch(context.Background(), args, &bytes.Buffer{})
	if !errors.Is(err, app.ErrMangaEdited) || !strings.Contains(err.Error(), "-discard-edits") || !strings.Contains(read(t, s.Sheet), "Секрет!") {
		t.Errorf("got %v", err)
	}

	// Neither a change nor a refusal of the linter puts lettering in the log.
	stderr := captureStderr(t, func() {
		if err := edit("Секрет?", "-log-level", "debug"); err != nil {
			t.Error(err)
		}
		if err := edit(strings.Repeat("Секрет ", 20), "-log-level", "debug"); !errors.Is(err, app.ErrMangaLint) {
			t.Errorf("got %v", err)
		}
		if err := dispatch(context.Background(), []string{"manga", "regen", "-project", "demo", "-out", out, "-panel", "3", "-log-level", "debug"},
			&bytes.Buffer{}); err != nil {
			t.Error(err)
		}
	})
	if !strings.Contains(stderr, "step=page") || strings.Contains(stderr, "Секрет") || strings.Contains(stderr, "опоздала") {
		t.Errorf("stderr:\n%s", stderr)
	}

	runManga(t, "-in", in, "-out", out, "-discard-edits")
	if strings.Contains(read(t, s.Sheet), "Секрет") {
		t.Error("the edit is still there")
	}
}

func TestCheckDamage(t *testing.T) {
	doc := ingest.Document{Damaged: map[int]error{40: ingest.ErrNotEpub}}
	stderr := captureStderr(t, func() {
		if err := checkDamage(doc, 2); err != nil {
			t.Error(err)
		}
	})
	if !strings.Contains(stderr, "1 other chapters are damaged") {
		t.Errorf("stderr %q", stderr)
	}
	if err := checkDamage(doc, 40); !errors.Is(err, ingest.ErrNotEpub) || !strings.Contains(err.Error(), "chapter 40") {
		t.Errorf("got %v", err)
	}
}
