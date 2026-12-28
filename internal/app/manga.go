package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"slices"
	"strings"

	"rm2video/internal/domain"
	"rm2video/internal/ports"
)

// Steps of a manga chapter, as they appear in the ledger. Character sheets
// are StepCharacterSheet, as in a video run.
const (
	StepCharacterBible = "charbible"
	StepLayout         = "layout"
	StepPanel          = "panel"
	StepPage           = "page"
	StepRefCrop        = "refcrop"
)

// Prefixes of assets that are not the result of a step.
const (
	illustrationPrefix = "illustration/"
	balloonsPrefix     = "balloons/"
	// A record under the hash of a portrait has the hash of the picture the
	// portrait was cut from.
	portraitSourcePrefix = "refcrop-source/"
)

// MaxLayoutRevisions is how many times the storyboarder is asked to fix a
// layout that breaks the rules of domain.LintMangaChapter.
const MaxLayoutRevisions = 2

var (
	// ErrMangaLint means the layout still breaks the rules after every
	// revision. Nothing was drawn.
	ErrMangaLint = errors.New("the storyboard breaks the manga rules")
	// ErrNoMangaSteps means a port RunManga needs is not set.
	ErrNoMangaSteps = errors.New("Pipeline.Storyboarder, Images, Composer and Manga are required")
	// ErrMangaEdited means the saved chapter was changed by hand, and a new
	// run would replace it. Nothing was asked or drawn.
	ErrMangaEdited = errors.New("the saved chapter has panels redrawn or lettering changed by hand, a new run would lose that")
)

// MangaRequest is one chapter to turn into manga pages.
type MangaRequest struct {
	Chapter    int // index
	ReadingDir domain.ReadingDir
	Style      domain.MangaStyle
	// Illustrations are the pictures of the source document. Those that
	// clearly show one character become that character's references.
	Illustrations []domain.Illustration
	// Canon, if set, is the character bible the chapter extends, empty for a
	// new story. Earlier chapters of the project and its Story Bible are then
	// not looked at. A character with references there keeps exactly those:
	// neither Illustrations nor a new sheet replace them.
	Canon *domain.CharacterBible
	// CanonStart, if set, is what Canon was when this chapter was first drawn.
	// The storyboarder is asked about it instead, so that a rerun finds the
	// answers in the cache. References are still those of Canon. If the answer
	// contradicts what Canon got since, the run stops with domain.ErrMixedCast
	// before anything is drawn.
	CanonStart *domain.CharacterBible
	// DiscardEdits lets the run replace a chapter changed with
	// RegenMangaPanel or EditMangaText.
	DiscardEdits bool
}

// MangaResult is what one manga run produced.
type MangaResult struct {
	domain.MangaAdaptation
	Ledger Ledger
	RunID  string // empty if the run was refused before it was recorded
	// CropFailures is how many illustrations are used whole because
	// Pipeline.RefCropper failed on them.
	CropFailures int
}

// RunManga turns a chapter into manga pages: a character bible, a layout of
// pages and panels, the linter, then panels and composed pages. Every
// generation goes through the cache, the budget and the ledger exactly as in
// RunChapter, and the run is recorded in Pipeline.Runs the same way.
//
// Nothing is drawn until the layout passes domain.LintMangaChapter. A layout
// that does not is sent back at most MaxLayoutRevisions times with the list
// of violations; after that the run fails with ErrMangaLint.
//
// Unlike RunChapter it does not continue saved work: with the same inputs
// every step is a cache hit, so a rerun is free. The character bible extends
// that of the closest earlier chapter saved as manga or, if there is none,
// the Story Bible the project's video had when the chapter was first drawn;
// MangaRequest.Canon replaces both. A saved chapter that was changed by hand
// is refused with ErrMangaEdited unless MangaRequest.DiscardEdits is set.
// See docs/adr/0020-story-to-manga.md.
func (p *Pipeline) RunManga(ctx context.Context, proj domain.Project, req MangaRequest) (MangaResult, error) {
	b, err := newBudget(p.MaxUSD)
	if err != nil {
		return MangaResult{}, err
	}
	// As in RunChapter: a project without declared rights sends nothing out.
	if err := proj.ValidateSource(); err != nil {
		return MangaResult{}, err
	}
	if !req.ReadingDir.Valid() {
		return MangaResult{}, fmt.Errorf("%w: unknown reading direction %q (want %s or %s)",
			domain.ErrInvalid, req.ReadingDir, domain.ReadLTR, domain.ReadRTL)
	}
	if !req.Style.Valid() {
		return MangaResult{}, fmt.Errorf("%w: unknown manga style %q (want %s or %s)",
			domain.ErrInvalid, req.Style, domain.StyleBWManga, domain.StyleColorWebtoon)
	}
	ch, err := proj.Chapter(req.Chapter)
	if err != nil {
		return MangaResult{}, err
	}
	if err := ch.Validate(); err != nil {
		return MangaResult{}, err
	}
	if p.Storyboarder == nil || p.Images == nil || p.Composer == nil || p.Manga == nil {
		return MangaResult{}, ErrNoMangaSteps
	}
	lastTakes, err := p.checkNotEdited(ctx, proj.ID, req.Chapter, req.DiscardEdits)
	if err != nil {
		return MangaResult{}, err
	}
	var (
		prev  domain.CharacterBible
		start *domain.MangaStart
	)
	if req.Canon != nil {
		prev, err = *req.Canon, p.checkCanon(ctx, *req.Canon)
		if err == nil && req.CanonStart != nil {
			prev, err = *req.CanonStart, req.CanonStart.Validate()
		}
	} else {
		prev, start, err = p.earlierCharacters(ctx, proj, ch)
	}
	if err != nil {
		return MangaResult{}, err
	}

	run, err := p.startRun(ctx, b, proj, req.Chapter)
	if err != nil {
		return MangaResult{}, err
	}
	run.refs = map[string][]byte{}
	made, err := p.withMangaStyle(req.Style).adaptManga(ctx, run, proj.ID, ch, prev, start, lastTakes, req)
	res := MangaResult{MangaAdaptation: made, Ledger: run.ledger, RunID: run.record.ID, CropFailures: run.cropFailures}
	return res, p.finishRun(ctx, run, err)
}

// withMangaStyle is p with the manga style in front of the user's own words:
// sheets and panels are drawn in Pipeline.Style.
func (p *Pipeline) withMangaStyle(style domain.MangaStyle) *Pipeline {
	styled := *p
	styled.Style = strings.TrimSuffix(style.Prompt()+", "+strings.TrimSpace(p.Style), ", ")
	return &styled
}

// checkNotEdited refuses to replace a saved chapter with changes made by hand,
// unless they are to be discarded. One that cannot be read may have them too.
// It returns the LastTakes of the chapter, which the new one inherits: its
// retakes are still in the cache.
func (p *Pipeline) checkNotEdited(ctx context.Context, projectID string, chapter int, discard bool) (map[string]int, error) {
	m, err := p.Manga.LoadManga(ctx, projectID, chapter)
	if errors.Is(err, ports.ErrNotFound) || err != nil && discard {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("look for changes made by hand in manga chapter %d: %w", chapter, err)
	}
	if !discard && (len(m.PanelTakes) > 0 || m.TextEdited) {
		return nil, fmt.Errorf("manga chapter %d: %w", chapter, ErrMangaEdited)
	}
	return m.LastTakes, nil
}

// checkCanon refuses a canon that would fail the run after its first paid
// calls: an invalid one, or one whose pictures are in another store. A
// generated sheet may be missing, it is drawn again.
func (p *Pipeline) checkCanon(ctx context.Context, canon domain.CharacterBible) error {
	if err := canon.Validate(); err != nil {
		return fmt.Errorf("character bible: %w", err)
	}
	for _, c := range canon.Characters {
		for _, ref := range c.ReferenceImages {
			if isGeneratedSheet(ref) {
				continue
			}
			ok, err := p.Store.Exists(ctx, ref.Key)
			if err != nil {
				return fmt.Errorf("reference image %s of character %s: %w", ref.Key, c.ID, err)
			}
			if !ok {
				return fmt.Errorf("%w: reference image %s of character %s is not in the asset store; was the bible made with another output directory?",
					domain.ErrInvalid, ref.Key, c.ID)
			}
		}
	}
	return nil
}

// earlierCharacters is the character bible this chapter extends. It comes
// from an earlier chapter, never from this one: a rerun must ask the same
// question to find its answer in the cache.
//
// The Story Bible in project.json is the exception: a video run changes it.
// What was read from there is returned as start too, for the caller to save
// before anything is paid for, and a rerun of the same text takes the saved
// one. start is nil if there is nothing to save.
func (p *Pipeline) earlierCharacters(
	ctx context.Context, proj domain.Project, ch domain.Chapter,
) (prev domain.CharacterBible, start *domain.MangaStart, err error) {
	for i := ch.Index - 1; i >= 0; i-- {
		m, err := p.Manga.LoadManga(ctx, proj.ID, i)
		if errors.Is(err, ports.ErrNotFound) {
			continue
		}
		if err != nil {
			return domain.CharacterBible{}, nil, fmt.Errorf("load manga chapter %d: %w", i, err)
		}
		if err := m.Bible.Validate(); err != nil {
			return domain.CharacterBible{}, nil, fmt.Errorf("saved manga chapter %d: %w", i, err)
		}
		return m.Bible, nil, nil
	}
	if len(proj.Bible.Characters) > 0 { // the caller's own, already validated
		return domain.NewCharacterBible(proj.Bible), nil, nil
	}

	raw, err := json.Marshal(ch)
	if err != nil {
		return domain.CharacterBible{}, nil, fmt.Errorf("hash chapter %d: %w", ch.Index, err)
	}
	chapterSum := sum(raw)
	saved, err := p.Manga.LoadMangaStart(ctx, proj.ID, ch.Index)
	if err != nil && !errors.Is(err, ports.ErrNotFound) {
		return domain.CharacterBible{}, nil, fmt.Errorf("load start of manga chapter %d: %w", ch.Index, err)
	}
	if err == nil && saved.ChapterSHA256 == chapterSum {
		if err := saved.Bible.Validate(); err != nil {
			return domain.CharacterBible{}, nil, fmt.Errorf("saved start of manga chapter %d: %w", ch.Index, err)
		}
		return saved.Bible, nil, nil
	}

	var story domain.StoryBible
	if p.Repo != nil {
		project, err := p.Repo.LoadProject(ctx, proj.ID)
		if err != nil && !errors.Is(err, ports.ErrNotFound) {
			return domain.CharacterBible{}, nil, fmt.Errorf("load project: %w", err)
		}
		story = project.Bible
	}
	if err := story.Validate(); err != nil {
		return domain.CharacterBible{}, nil, fmt.Errorf("saved story bible: %w", err)
	}
	prev = domain.NewCharacterBible(story)
	return prev, &domain.MangaStart{ChapterIndex: ch.Index, ChapterSHA256: chapterSum, Bible: prev}, nil
}

func (p *Pipeline) adaptManga(
	ctx context.Context, run *runState, projectID string, ch domain.Chapter,
	prev domain.CharacterBible, start *domain.MangaStart, lastTakes map[string]int, req MangaRequest,
) (domain.MangaAdaptation, error) {
	if start != nil {
		if err := p.Manga.SaveMangaStart(ctx, projectID, *start); err != nil {
			return domain.MangaAdaptation{}, fmt.Errorf("save the starting character bible: %w", err)
		}
	}
	bible, err := p.extractCharacters(ctx, run, ports.CharacterBibleRequest{Chapter: ch, Prev: prev.WithoutReferences()})
	if err != nil {
		return domain.MangaAdaptation{}, fmt.Errorf("extract character bible: %w", err)
	}
	bible = bible.KeepFixed(prev)
	if req.Canon != nil {
		// References are looked up in the canon by id: with another person
		// under it every panel would get a wrong face.
		if err := domain.CheckCast(prev, *req.Canon, bible); err != nil {
			return domain.MangaAdaptation{}, ports.HideFromLog(fmt.Errorf("nothing was drawn: %w", err), domain.ErrMixedCast.Error())
		}
	}

	layout, err := p.writeLayout(ctx, run, ports.LayoutRequest{
		Chapter: ch, Bible: bible.WithoutReferences(), ReadingDir: req.ReadingDir, Style: req.Style,
	})
	if err != nil {
		return domain.MangaAdaptation{}, fmt.Errorf("write manga layout: %w", err)
	}

	canonical, portraits, err := p.chooseReferences(ctx, run, &bible, req, ch)
	if err != nil {
		return domain.MangaAdaptation{}, err
	}
	out := domain.MangaAdaptation{
		ChapterIndex: ch.Index, Chapter: layout, PanelAssets: map[string]string{}, LastTakes: lastTakes,
		Illustrations: slices.Clone(req.Illustrations),
	}
	for i := range out.Illustrations {
		out.Illustrations[i].Data = nil // it is in the store if it is used
		out.Illustrations[i].Portrait = portraits[out.Illustrations[i].ID]
	}
	images, err := p.drawPanels(ctx, run, projectID, &bible, canonical, layout, out.PanelAssets)
	if err != nil {
		return domain.MangaAdaptation{}, err
	}
	out.Bible = bible
	for _, page := range layout.Pages {
		assets, err := p.composePage(ctx, run, ch.ID, page, images)
		if err != nil {
			return domain.MangaAdaptation{}, fmt.Errorf("compose page %d: %w", page.PageNumber, err)
		}
		out.Pages = append(out.Pages, assets)
	}
	if err := p.Manga.SaveManga(ctx, projectID, out); err != nil {
		return domain.MangaAdaptation{}, fmt.Errorf("save manga: %w", err)
	}
	return out, nil
}

// extractCharacters is pass A.
func (p *Pipeline) extractCharacters(ctx context.Context, run *runState, req ports.CharacterBibleRequest) (domain.CharacterBible, error) {
	name := p.Storyboarder.Name()
	keyMaterial := struct {
		Storyboarder string
		Request      ports.CharacterBibleRequest
	}{name, req}
	data, _, err := p.cached(ctx, run, forChapter(req.Chapter.ID), StepCharacterBible, keyMaterial, generation{
		provider: name,
		estimate: func() (float64, error) { return p.Storyboarder.EstimateCharacterBible(ctx, req) },
		call: func(ctx context.Context) (outcome, error) {
			bible, call, err := p.Storyboarder.ExtractCharacterBible(ctx, req)
			return llmOutcome(bible, call, err)
		},
		check: func(data []byte) error {
			var b domain.CharacterBible
			if err := decodeStrict(data, &b); err != nil {
				return err
			}
			return invalidAnswer(b.ValidateExtends(req.Prev))
		},
	})
	if err != nil {
		return domain.CharacterBible{}, err
	}
	var bible domain.CharacterBible
	if err := decodeStrict(data, &bible); err != nil {
		return domain.CharacterBible{}, fmt.Errorf("%s: %w", StepCharacterBible, err)
	}
	return bible, nil
}

// writeLayout is pass B and its revisions. It returns a layout that passed
// the linter, or an error.
func (p *Pipeline) writeLayout(ctx context.Context, run *runState, req ports.LayoutRequest) (domain.MangaChapter, error) {
	for attempt := 0; ; attempt++ {
		layout, err := p.askLayout(ctx, run, req, attempt == MaxLayoutRevisions)
		if err != nil {
			return domain.MangaChapter{}, err
		}
		violations := domain.LintMangaChapter(layout, req.Bible)
		if len(violations) == 0 {
			return layout, nil
		}
		if attempt == MaxLayoutRevisions {
			return domain.MangaChapter{}, lintError(afterRevisions, violations)
		}
		req.Revision = &ports.LayoutRevision{Attempt: attempt + 1, Previous: layout, Violations: violations}
	}
}

// askLayout makes one call of pass B. An answer that breaks the rules is
// kept: it was paid for, and a rerun needs it to ask for the same revision.
// Only the last answer has to be clean to be kept, so that a rerun of a
// failed chapter asks the model again instead of failing on the same blob.
func (p *Pipeline) askLayout(ctx context.Context, run *runState, req ports.LayoutRequest, last bool) (domain.MangaChapter, error) {
	name := p.Storyboarder.Name()
	keyMaterial := struct {
		Storyboarder string
		Request      ports.LayoutRequest
	}{name, req}
	decode := func(data []byte) (domain.MangaChapter, error) {
		var layout domain.MangaChapter
		if err := decodeStrict(data, &layout); err != nil {
			return domain.MangaChapter{}, err
		}
		layout = layout.Prepare(req.Chapter.ID, req.ReadingDir, req.Style)
		return layout, invalidAnswer(layout.Validate())
	}
	data, _, err := p.cached(ctx, run, forChapter(req.Chapter.ID), StepLayout, keyMaterial, generation{
		provider: name,
		estimate: func() (float64, error) { return p.Storyboarder.EstimateLayout(ctx, req) },
		call: func(ctx context.Context) (outcome, error) {
			layout, call, err := p.Storyboarder.WriteLayout(ctx, req)
			return llmOutcome(layout, call, err)
		},
		check: func(data []byte) error {
			layout, err := decode(data)
			if err != nil || !last {
				return err
			}
			if violations := domain.LintMangaChapter(layout, req.Bible); len(violations) > 0 {
				return lintError(afterRevisions, violations)
			}
			return nil
		},
	})
	if err != nil {
		return domain.MangaChapter{}, err
	}
	layout, err := decode(data)
	if err != nil {
		return domain.MangaChapter{}, fmt.Errorf("%s: %w", StepLayout, err)
	}
	return layout, nil
}

var afterRevisions = fmt.Sprintf("after %d revisions, nothing was drawn", MaxLayoutRevisions)

// lintError lists the first violations. Ids in them come from the model, so
// the log gets only the count.
func lintError(when string, violations []domain.LintViolation) error {
	const shown = 10
	var b strings.Builder
	for i, v := range violations {
		if i == shown {
			fmt.Fprintf(&b, "\n- and %d more", len(violations)-shown)
			break
		}
		b.WriteString("\n- " + v.String())
	}
	return ports.HideFromLog(
		fmt.Errorf("%w %s:%s", ErrMangaLint, when, b.String()),
		fmt.Sprintf("%s: %d violations", ErrMangaLint, len(violations)))
}

// chooseReferences gives characters the illustrations of the source as
// references, or the portraits Pipeline.RefCropper cuts out of them. They
// replace those of an earlier run, so a changed document changes the
// references too. Storing a whole picture is not a generation: nothing is made
// or paid for. portraits holds the asset keys of the portraits by illustration
// id.
//
// With a canon there is no earlier run to replace: a character that has
// references there, generated sheets included, keeps exactly those, whatever
// this document shows. The one exception is a whole picture of this document
// that a portrait can replace, see betterRefs. canonical is the set of such
// ids; they need no sheet.
// A character whose only references are gone from the store is not in it, and
// gets a new sheet.
func (p *Pipeline) chooseReferences(
	ctx context.Context, run *runState, bible *domain.CharacterBible, req MangaRequest, ch domain.Chapter,
) (canonical map[string]bool, portraits map[string]string, err error) {
	of := bible.IllustrationsOf(req.Illustrations, ch.Index)
	canonical, portraits = map[string]bool{}, map[string]string{}
	for i := range bible.Characters {
		c := &bible.Characters[i]
		if req.Canon != nil {
			if known, _ := req.Canon.Character(c.ID); len(known.ReferenceImages) > 0 {
				if c.ReferenceImages, err = p.storedRefs(ctx, known.ReferenceImages); err != nil {
					return nil, nil, fmt.Errorf("references of character %s: %w", c.ID, err)
				}
				if c.ReferenceImages, err = p.betterRefs(ctx, run, ch.ID, c.ReferenceImages, req.Illustrations); err != nil {
					return nil, nil, fmt.Errorf("references of character %s: %w", c.ID, err)
				}
				if err = p.linkPortraits(ctx, c.ReferenceImages, req.Illustrations, portraits); err != nil {
					return nil, nil, fmt.Errorf("references of character %s: %w", c.ID, err)
				}
				canonical[c.ID] = len(c.ReferenceImages) > 0
				continue
			}
		}
		c.ReferenceImages = slices.DeleteFunc(c.ReferenceImages, func(r domain.AssetRef) bool {
			return strings.HasPrefix(r.Key, illustrationPrefix) || strings.HasPrefix(r.Key, StepRefCrop+"/")
		})
		for _, ill := range of[c.ID] {
			key, err := p.cropPortrait(ctx, run, ch.ID, ill)
			if err != nil {
				return nil, nil, fmt.Errorf("crop illustration %s: %w", ill.ID, err)
			}
			if key != "" {
				portraits[ill.ID] = key
			} else {
				key = illustrationPrefix + sum(ill.Data)
				if err := p.Store.Put(ctx, key, ill.Data, ill.ContentType); err != nil {
					return nil, nil, fmt.Errorf("store illustration %s: %w", ill.ID, err)
				}
			}
			c.ReferenceImages = append(c.ReferenceImages, domain.AssetRef{Kind: domain.AssetRefImage, Key: key})
		}
	}
	return canonical, portraits, nil
}

// betterRefs looks for portraits in references of a canon that are whole
// pictures: an earlier run may have kept them only because the cropper failed
// or was not there. It touches nothing but illustrations of this document, and
// only if all references of the character came from illustrations. A character
// with a sheet, or with a picture somebody chose, keeps what it has. Portraits
// may stand among the references: of two pictures the cropper may have failed
// on one.
func (p *Pipeline) betterRefs(
	ctx context.Context, run *runState, chapterID string,
	refs []domain.AssetRef, ills []domain.Illustration,
) ([]domain.AssetRef, error) {
	if p.RefCropper == nil {
		return refs, nil
	}
	whole := map[string]domain.Illustration{}
	for _, ill := range ills {
		whole[illustrationPrefix+sum(ill.Data)] = ill
	}
	for _, ref := range refs {
		if _, ok := whole[ref.Key]; !ok && !strings.HasPrefix(ref.Key, StepRefCrop+"/") {
			return refs, nil
		}
	}
	out := slices.Clone(refs)
	for i, ref := range refs {
		ill, ok := whole[ref.Key]
		if !ok {
			continue
		}
		key, err := p.cropPortrait(ctx, run, chapterID, ill)
		if err != nil {
			return nil, fmt.Errorf("crop illustration %s: %w", ill.ID, err)
		}
		if key != "" {
			out[i].Key = key
		}
	}
	return out, nil
}

// linkPortraits adds to portraits those of refs that were cut out of
// illustrations of this document, in this run or an earlier one. It goes by
// the records of cropPortrait, so it needs no cropper, and the one that cut
// them may have had another name. It changes no reference.
func (p *Pipeline) linkPortraits(
	ctx context.Context, refs []domain.AssetRef, ills []domain.Illustration, portraits map[string]string,
) error {
	for _, ref := range refs {
		hash, ok := strings.CutPrefix(ref.Key, StepRefCrop+"/")
		if !ok {
			continue
		}
		record := portraitSourcePrefix + hash
		ok, err := p.Store.Exists(ctx, record)
		if err != nil {
			return fmt.Errorf("look up %s: %w", record, err)
		}
		if !ok {
			continue
		}
		source, err := p.Store.Get(ctx, record)
		if err != nil {
			return fmt.Errorf("read %s: %w", record, err)
		}
		for _, ill := range ills {
			if sum(ill.Data) == string(source) {
				portraits[ill.ID] = ref.Key
			}
		}
	}
	return nil
}

// noPortrait is cached for a picture that does not have exactly one head, so
// a rerun does not look for it again.
type noPortrait struct {
	Faces int `json:"faces"`
}

// cropPortrait returns the asset key of the portrait cut out of an
// illustration. The key is empty if the whole picture is to be used: there is
// no cropper, it found no head or several, or it failed. A better reference is
// not worth a chapter whose storyboard is paid for, so a failure of the tool
// is only counted and logged. It is not cached either: the next run tries
// again, and a portrait then replaces the picture and redraws the panels of
// the character. See "Временный сбой" in docs/adr/0020-story-to-manga.md.
// A stopped run and a failing store are errors.
//
// The hash in the key of a portrait does not tell the picture, so that is
// recorded next to it, for linkPortraits.
func (p *Pipeline) cropPortrait(ctx context.Context, run *runState, chapterID string, ill domain.Illustration) (string, error) {
	if p.RefCropper == nil {
		return "", nil
	}
	req := ports.CropRequest{Image: ill.Data}
	keyMaterial := struct {
		Cropper string
		Image   string
	}{p.RefCropper.Name(), sum(ill.Data)}
	var toolErr error
	data, key, err := p.cached(ctx, run, forChapter(chapterID), StepRefCrop, keyMaterial, generation{
		provider: p.RefCropper.Name(),
		estimate: func() (float64, error) { return p.RefCropper.EstimateCrop(ctx, req) },
		call: func(ctx context.Context) (outcome, error) {
			out, err := p.RefCropper.Crop(ctx, req)
			if err == nil && out.Faces == 1 {
				if _, pngErr := png.DecodeConfig(bytes.NewReader(out.Data)); pngErr != nil {
					err = fmt.Errorf("the portrait is not a PNG: %w", pngErr)
				}
			}
			if err == nil && out.Faces != 1 {
				out.ContentType = "application/json"
				out.Data, err = json.Marshal(noPortrait{Faces: out.Faces})
			}
			toolErr = err
			return single(out.Generated, err)
		},
	})
	if err != nil {
		if toolErr != nil && ctx.Err() == nil {
			run.cropFailures++
			return "", nil
		}
		return "", err
	}
	if json.Valid(data) { // noPortrait: a PNG is not JSON
		return "", nil
	}
	// After a cache hit too: a run may have been stopped before this line.
	record := portraitSourcePrefix + strings.TrimPrefix(key, StepRefCrop+"/")
	if err := p.Store.Put(ctx, record, []byte(sum(ill.Data)), "text/plain"); err != nil {
		return "", fmt.Errorf("store %s: %w", record, err)
	}
	return key, nil
}

// storedRefs returns those of refs whose pictures are in the store.
func (p *Pipeline) storedRefs(ctx context.Context, refs []domain.AssetRef) ([]domain.AssetRef, error) {
	var out []domain.AssetRef
	for _, ref := range refs {
		ok, err := p.Store.Exists(ctx, ref.Key)
		if err != nil {
			return nil, fmt.Errorf("look up %s: %w", ref.Key, err)
		}
		if ok {
			out = append(out, ref)
		}
	}
	return out, nil
}

// drawPanels draws the character sheets and then every panel. It returns the
// pictures by panel id and writes their asset keys into keys. bible gets the
// sheets as references, except for the characters in canonical.
func (p *Pipeline) drawPanels(
	ctx context.Context, run *runState, projectID string,
	bible *domain.CharacterBible, canonical map[string]bool, layout domain.MangaChapter, keys map[string]string,
) (map[string][]byte, error) {
	panels := layout.Panels()
	shots := make([]domain.Shot, len(panels))
	for i, panel := range panels {
		shots[i] = panelShot(panel, *bible)
	}
	drawn := bible.StoryBible()
	if err := p.characterSheets(ctx, run, projectID, &drawn, []domain.Scene{{Shots: shots}}, canonical); err != nil {
		return nil, err
	}
	for i := range bible.Characters { // StoryBible keeps the order
		bible.Characters[i].ReferenceImages = drawn.Characters[i].RefImages
	}
	images := make(map[string][]byte, len(panels))
	for _, panel := range panels {
		data, key, err := p.drawPanel(ctx, run, *bible, panel, 0)
		if err != nil {
			return nil, fmt.Errorf("draw panel %s: %w", panel.PanelID, err)
		}
		images[panel.PanelID], keys[panel.PanelID] = data, key
	}
	return images, nil
}

// drawPanel draws one take of a panel with the references bible lists.
func (p *Pipeline) drawPanel(
	ctx context.Context, run *runState, bible domain.CharacterBible, panel domain.MangaPanel, take int,
) (data []byte, key string, err error) {
	shot := panelShot(panel, bible)
	shot.Take = take
	aspect, _ := panel.AspectSlot.Aspect() // checked by Validate
	return p.drawStill(ctx, run, costTarget{shotID: panel.PanelID}, StepPanel, bible.StoryBible(), shot, aspect)
}

// panelShot compiles a panel into the shot an ImageGenerator draws. The
// fixed traits of the characters are not here: drawStill passes them word for
// word as the appearance of each. Lettering is left out, the picture must be
// clean, so an edited line does not redraw the panel.
//
// The form of the action is a contract with the image adapters, see
// domain.PanelActionSeparator.
func panelShot(panel domain.MangaPanel, bible domain.CharacterBible) domain.Shot {
	parts := []string{domain.PanelActionText(panel.Action)}
	var ids []string
	for _, c := range panel.Characters {
		ids = append(ids, c.ID)
		known, _ := bible.Character(c.ID) // checked by the linter
		who := domain.PanelActionText(known.Name) + " " + c.Slot.Place()
		for _, detail := range []string{c.Emotion, c.Pose, known.ArcState} {
			if detail = strings.TrimSpace(domain.PanelActionText(detail)); detail != "" {
				who += ", " + detail
			}
		}
		parts = append(parts, who)
	}
	if anchor := strings.TrimSpace(domain.PanelActionText(panel.ContinuityAnchor)); anchor != "" {
		parts = append(parts, anchor)
	}
	return domain.Shot{
		ID: panel.PanelID, Tier: domain.TierStillMotion, Camera: panel.ShotType.Camera(),
		Characters: ids, Action: strings.Join(parts, domain.PanelActionSeparator),
	}
}

// composePage lays one page out. A page is two files but one generation: the
// balloons layout is stored by the call itself, before the page, so a page
// in the cache always has its layout next to it.
func (p *Pipeline) composePage(
	ctx context.Context, run *runState, chapterID string, page domain.MangaPage, images map[string][]byte,
) (domain.MangaPageAssets, error) {
	req := ports.ComposeRequest{Page: page}
	keyMaterial := struct {
		Composer string
		Page     domain.MangaPage
		Panels   []string
	}{Composer: p.Composer.Name(), Page: page}
	for _, panel := range page.Panels {
		data := images[panel.PanelID]
		req.Panels = append(req.Panels, ports.PanelImage{PanelID: panel.PanelID, Data: data})
		keyMaterial.Panels = append(keyMaterial.Panels, sum(data))
	}
	raw, err := json.Marshal(keyMaterial)
	if err != nil {
		return domain.MangaPageAssets{}, fmt.Errorf("%s: key material: %w", StepPage, err)
	}
	balloonsKey := balloonsPrefix + sum(raw)
	_, key, err := p.cached(ctx, run, forChapter(chapterID), StepPage, keyMaterial, generation{
		provider: p.Composer.Name(),
		estimate: func() (float64, error) { return p.Composer.EstimateCompose(ctx, req) },
		call: func(ctx context.Context) (outcome, error) {
			out, err := p.Composer.Compose(ctx, req)
			if err == nil && !json.Valid(out.BalloonsLayout) {
				err = errors.New("the balloons layout is not valid JSON")
			}
			if err == nil {
				err = p.Store.Put(ctx, balloonsKey, out.BalloonsLayout, "application/json")
			}
			return single(out.Generated, err)
		},
		check: func(data []byte) error {
			if _, err := png.DecodeConfig(bytes.NewReader(data)); err != nil {
				return fmt.Errorf("the page is not a PNG: %w", err)
			}
			return nil
		},
	})
	if err != nil {
		return domain.MangaPageAssets{}, err
	}
	return domain.MangaPageAssets{PageNumber: page.PageNumber, Image: key, Balloons: balloonsKey}, nil
}
