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
)

// Prefixes of assets that are not the result of a step.
const (
	illustrationPrefix = "illustration/"
	balloonsPrefix     = "balloons/"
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
)

// MangaRequest is one chapter to turn into manga pages.
type MangaRequest struct {
	Chapter    int // index
	ReadingDir domain.ReadingDir
	Style      domain.MangaStyle
	// Illustrations are the pictures of the source document. Those that
	// clearly show one character become that character's references.
	Illustrations []domain.Illustration
}

// MangaResult is what one manga run produced.
type MangaResult struct {
	domain.MangaAdaptation
	Ledger Ledger
	RunID  string // empty if the run was refused before it was recorded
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
// the Story Bible the project's video had when the chapter was first drawn.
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
	prev, start, err := p.earlierCharacters(ctx, proj, ch)
	if err != nil {
		return MangaResult{}, err
	}

	run, err := p.startRun(ctx, b, proj, req.Chapter)
	if err != nil {
		return MangaResult{}, err
	}
	run.refs = map[string][]byte{}
	// Sheets and panels are drawn in Pipeline.Style: a copy gets the manga
	// style in front of the user's own words.
	styled := *p
	styled.Style = strings.TrimSuffix(req.Style.Prompt()+", "+strings.TrimSpace(p.Style), ", ")
	made, err := styled.adaptManga(ctx, run, proj.ID, ch, prev, start, req)
	res := MangaResult{MangaAdaptation: made, Ledger: run.ledger, RunID: run.record.ID}
	return res, p.finishRun(ctx, run, err)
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
	prev domain.CharacterBible, start *domain.MangaStart, req MangaRequest,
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

	layout, err := p.writeLayout(ctx, run, ports.LayoutRequest{
		Chapter: ch, Bible: bible.WithoutReferences(), ReadingDir: req.ReadingDir, Style: req.Style,
	})
	if err != nil {
		return domain.MangaAdaptation{}, fmt.Errorf("write manga layout: %w", err)
	}

	if err := p.useIllustrations(ctx, &bible, req.Illustrations, ch.Index); err != nil {
		return domain.MangaAdaptation{}, err
	}
	out := domain.MangaAdaptation{ChapterIndex: ch.Index, Chapter: layout, PanelAssets: map[string]string{}}
	images, err := p.drawPanels(ctx, run, projectID, &bible, layout, out.PanelAssets)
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
			return domain.MangaChapter{}, lintError(violations)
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
				return lintError(violations)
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

// lintError lists the first violations. Ids in them come from the model, so
// the log gets only the count.
func lintError(violations []domain.LintViolation) error {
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
		fmt.Errorf("%w after %d revisions, nothing was drawn:%s", ErrMangaLint, MaxLayoutRevisions, b.String()),
		fmt.Sprintf("%s: %d violations", ErrMangaLint, len(violations)))
}

// useIllustrations gives characters the illustrations of the source as
// references. They replace those of an earlier run, so a changed document
// changes the references too. Storing them is not a generation: nothing is
// made or paid for.
func (p *Pipeline) useIllustrations(ctx context.Context, bible *domain.CharacterBible, ills []domain.Illustration, chapter int) error {
	of := bible.IllustrationsOf(ills, chapter)
	for i := range bible.Characters {
		c := &bible.Characters[i]
		c.ReferenceImages = slices.DeleteFunc(c.ReferenceImages, func(r domain.AssetRef) bool {
			return strings.HasPrefix(r.Key, illustrationPrefix)
		})
		for _, ill := range of[c.ID] {
			key := illustrationPrefix + sum(ill.Data)
			if err := p.Store.Put(ctx, key, ill.Data, ill.ContentType); err != nil {
				return fmt.Errorf("store illustration %s: %w", ill.ID, err)
			}
			c.ReferenceImages = append(c.ReferenceImages, domain.AssetRef{Kind: domain.AssetRefImage, Key: key})
		}
	}
	return nil
}

// drawPanels draws the character sheets and then every panel. It returns the
// pictures by panel id and writes their asset keys into keys. bible gets the
// sheets as references.
func (p *Pipeline) drawPanels(
	ctx context.Context, run *runState, projectID string,
	bible *domain.CharacterBible, layout domain.MangaChapter, keys map[string]string,
) (map[string][]byte, error) {
	panels := layout.Panels()
	shots := make([]domain.Shot, len(panels))
	for i, panel := range panels {
		shots[i] = panelShot(panel, *bible)
	}
	drawn := bible.StoryBible()
	if err := p.characterSheets(ctx, run, projectID, &drawn, []domain.Scene{{Shots: shots}}); err != nil {
		return nil, err
	}
	for i := range bible.Characters { // StoryBible keeps the order
		bible.Characters[i].ReferenceImages = drawn.Characters[i].RefImages
	}
	images := make(map[string][]byte, len(panels))
	for i, panel := range panels {
		aspect, _ := panel.AspectSlot.Aspect() // checked by Validate
		data, key, err := p.drawStill(ctx, run, costTarget{shotID: panel.PanelID}, StepPanel, drawn, shots[i], aspect)
		if err != nil {
			return nil, fmt.Errorf("draw panel %s: %w", panel.PanelID, err)
		}
		images[panel.PanelID], keys[panel.PanelID] = data, key
	}
	return images, nil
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
