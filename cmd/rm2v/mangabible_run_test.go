package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"rm2video/internal/adapters/fake"
	"rm2video/internal/adapters/fsstore"
	"rm2video/internal/app"
	"rm2video/internal/domain"
	"rm2video/internal/ports"
)

// hairdresser is a fake storyboarder that gives everybody it adds this hair.
type hairdresser struct {
	fake.Storyboarder
	hair string
}

func (h hairdresser) ExtractCharacterBible(ctx context.Context, req ports.CharacterBibleRequest) (domain.CharacterBible, ports.LLMCall, error) {
	b, call, err := h.Storyboarder.ExtractCharacterBible(ctx, req)
	for i := len(req.Prev.Characters); i < len(b.Characters); i++ {
		b.Characters[i].FixedTraits.Hair = h.hair
	}
	return b, call, err
}

// bibleRun is one chapter drawn with -bible, from the start to the save.
type bibleRun struct {
	t     *testing.T
	p     *app.Pipeline
	proj  domain.Project
	bible *sharedBible
	index int
}

func newBibleRun(t *testing.T, dir, hair string, index int, texts ...string) *bibleRun {
	t.Helper()
	out := filepath.Join(dir, "out")
	store, err := fsstore.New(out)
	if err != nil {
		t.Fatal(err)
	}
	r := &bibleRun{t: t, index: index, proj: domain.Project{ID: "demo", Title: "demo", Source: domain.SourceRanobe, Rights: domain.RightsOwn}}
	for i, text := range texts {
		r.proj.Chapters = append(r.proj.Chapters, domain.Chapter{ID: fmt.Sprintf("demo-ch%03d", i+1), Index: i + 1, Text: text})
	}
	r.p = &app.Pipeline{
		Storyboarder: hairdresser{hair: hair}, Images: fake.Images{}, Composer: fake.Composer{}, Manga: store,
		Store: store, Repo: store, Runs: store, Clock: &fake.Clock{}, MaxUSD: 10,
	}
	if r.bible, err = openBible(filepath.Join(dir, "bible.json"), out); err != nil {
		t.Fatal(err)
	}
	ch, err := r.proj.Chapter(index)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.bible.begin(ch, r.proj.ID, r.p.Storyboarder.Name()); err != nil {
		t.Fatal(err)
	}
	return r
}

func (r *bibleRun) draw() (app.MangaResult, error) {
	req := app.MangaRequest{Chapter: r.index, ReadingDir: domain.ReadLTR, Style: domain.StyleBWManga}
	r.bible.request(&req)
	return r.p.RunManga(context.Background(), r.proj, req)
}

func (r *bibleRun) finish() app.MangaResult {
	r.t.Helper()
	res, err := r.draw()
	if err != nil {
		r.t.Fatal(err)
	}
	if err := r.bible.save(context.Background(), res.Bible); err != nil {
		r.t.Fatal(err)
	}
	return res
}

// Two chapters drawn at once from an empty bible give one person two looks.
// The canon keeps those of the first to finish; a rerun of either is free.
func TestParallelChaptersShareOneSheet(t *testing.T) {
	const text = "Когда Аки вышла, было тихо.\nОна ждала, и Аки молчала."
	dir := t.TempDir()
	run := func(index int, hair string) *bibleRun {
		return newBibleRun(t, dir, hair, index, text, text+"\nНочь.")
	}
	first, second := run(1, "black hair"), run(2, "pink hair")
	first.finish()
	second.finish()
	canon := parseBible(t, filepath.Join(dir, "bible.json"))
	if len(canon.Characters) != 1 || len(canon.Characters[0].ReferenceImages) != 1 || canon.Characters[0].FixedTraits.Hair != "black hair" {
		t.Fatalf("canon %+v", canon)
	}
	for range 2 {
		for index, hair := range map[int]string{1: "black hair", 2: "pink hair"} {
			if res := run(index, hair).finish(); res.Ledger.Total() != 0 || res.Ledger.CacheHits() != len(res.Ledger.Entries) {
				t.Errorf("rerun of chapter %d spent $%v", index, res.Ledger.Total())
			}
		}
	}
	if got := parseBible(t, filepath.Join(dir, "bible.json")); fingerprint(t, got) != fingerprint(t, canon) {
		t.Errorf("reruns changed the canon: %+v", got)
	}
}

// A sheet that is gone from the store is replaced in the canon by the new one.
func TestLostSheetIsReplacedInTheBible(t *testing.T) {
	const text = "Когда Аки вышла, было тихо.\nОна ждала, и Аки молчала."
	dir := t.TempDir()
	path := filepath.Join(dir, "bible.json")
	writeBible(t, path, domain.CharacterBible{Characters: []domain.MangaCharacter{{
		ID: "char-1", Name: "Аки", FixedTraits: domain.FixedTraits{Hair: "black hair"},
		ReferenceImages: []domain.AssetRef{{Kind: domain.AssetRefImage, Key: "charsheet/lost"}},
	}}})
	newBibleRun(t, dir, "", 1, text).finish()
	refs := parseBible(t, path).Characters[0].ReferenceImages
	if len(refs) != 1 || refs[0].Key == "charsheet/lost" {
		t.Errorf("references %+v", refs)
	}
	if res := newBibleRun(t, dir, "", 1, text).finish(); res.Ledger.Total() != 0 {
		t.Errorf("rerun spent $%v", res.Ledger.Total())
	}
}

// A corrected chapter may add somebody under an id a later chapter took. It
// stops before anything is drawn, and the repeated command gets through.
func TestCorrectedChapterMixesUpTheCast(t *testing.T) {
	const (
		one = "Когда Аки вышла, было тихо.\nОна ждала, и Аки молчала."
		two = "Вечером Аки встретила Юна.\nРядом с ней Юна казалась выше, и Юна молчала."
		fix = "Когда Аки вышла, её ждал Рен.\nОна ждала, и Рен молчал."
	)
	dir := t.TempDir()
	newBibleRun(t, dir, "black hair", 1, one, two).finish()
	newBibleRun(t, dir, "black hair", 2, one, two).finish()
	r := newBibleRun(t, dir, "black hair", 1, fix, two)
	res, err := r.draw()
	if !errors.Is(err, domain.ErrMixedCast) || res.Ledger.Total() != 0 {
		t.Fatalf("spent $%v, %v", res.Ledger.Total(), err)
	}
	if strings.Contains(ports.LogError(err).Error(), "Рен") {
		t.Errorf("the log would have a name: %v", ports.LogError(err))
	}
	if err := r.bible.explain(context.Background(), err); !errors.Is(err, domain.ErrMixedCast) || !strings.Contains(err.Error(), "repeat the command") {
		t.Fatalf("got %v", err)
	}
	newBibleRun(t, dir, "black hair", 1, fix, two).finish()
	if got := parseBible(t, filepath.Join(dir, "bible.json")); len(got.Characters) != 3 {
		t.Errorf("canon %+v", got)
	}
	if res := newBibleRun(t, dir, "black hair", 1, fix, two).finish(); res.Ledger.Total() != 0 {
		t.Errorf("rerun spent $%v", res.Ledger.Total())
	}
}

// The chapter is saved and paid for before the export, so the bible must be
// too: a rerun may be refused, and the next chapter needs it.
func TestMangaBibleIsSavedWhenTheExportFails(t *testing.T) {
	dir := t.TempDir()
	in, out := write(t, filepath.Join(dir, "demo.txt"), []byte(demoText)), filepath.Join(dir, "out")
	bible := filepath.Join(dir, "bible.json")
	cbz := filepath.Join(out, "projects", "demo", "manga", "chapter-001", "chapter.cbz")
	if err := os.MkdirAll(cbz, 0o750); err != nil { // a directory cannot be replaced by a file
		t.Fatal(err)
	}
	write(t, filepath.Join(cbz, "x"), nil)
	args := []string{"-in", in, "-out", out, "-bible", bible}
	err := dispatch(context.Background(), append([]string{"manga", "-rights", "own"}, args...), &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "export cbz") {
		t.Fatalf("got %v", err)
	}
	if b := parseBible(t, bible); len(b.Characters) == 0 {
		t.Error("the bible is empty")
	}
	if err := os.RemoveAll(cbz); err != nil {
		t.Fatal(err)
	}
	if s := runManga(t, args...); s.SpentUSD != 0 {
		t.Errorf("rerun spent $%v", s.SpentUSD)
	}
}

// Chapters that finish at the same moment must not erase each other.
func TestSharedBibleSavesAtTheSameTime(t *testing.T) {
	dir := t.TempDir()
	path, out := filepath.Join(dir, "bible.json"), filepath.Join(dir, "out")
	const chapters = 8
	runs := make([]*sharedBible, chapters)
	for i := range runs {
		b, err := openBible(path, out)
		if err != nil {
			t.Fatal(err)
		}
		if err := b.begin(domain.Chapter{Index: i + 1, Text: "x"}, "demo", "llm"); err != nil {
			t.Fatal(err)
		}
		runs[i] = b
	}
	errs := make([]error, chapters)
	var wg sync.WaitGroup
	for i, b := range runs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			name := fmt.Sprintf("Имя%d", i)
			errs[i] = b.save(context.Background(), domain.CharacterBible{Characters: []domain.MangaCharacter{{ID: name, Name: name}}})
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Error(err)
		}
	}
	if got := parseBible(t, path); len(got.Characters) != chapters {
		t.Errorf("%d characters of %d are left", len(got.Characters), chapters)
	}
	if _, err := os.Stat(path + ".lock"); !os.IsNotExist(err) {
		t.Errorf("the lock is still there: %v", err)
	}
}

func TestSharedBibleStaleLock(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "bible.json")
	b, err := openBible(path, filepath.Join(dir, "out"))
	if err != nil {
		t.Fatal(err)
	}
	b.lockWait = 0
	lock := write(t, path+".lock", nil)
	if err := b.save(context.Background(), domain.CharacterBible{}); err == nil || !strings.Contains(err.Error(), lock) || !strings.Contains(err.Error(), "delete") {
		t.Errorf("got %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("the bible was written: %v", err)
	}
	if _, err := os.Stat(lock); err != nil {
		t.Errorf("the lock of another run was removed: %v", err)
	}
	b.lockWait = defaultLockWait
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := b.save(ctx, domain.CharacterBible{}); !strings.Contains(fmt.Sprint(err), context.Canceled.Error()) {
		t.Errorf("canceled: %v", err)
	}
}
