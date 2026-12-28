package app

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"

	"rm2video/internal/domain"
	"rm2video/internal/ports"
)

// ErrMangaSettings means the saved chapter cannot be reproduced from the
// cache: it was drawn or typeset with other settings than the pipeline has
// now. Changing one panel would then mix two looks in one chapter.
var ErrMangaSettings = errors.New("the saved manga was made with other settings, or its files are gone; " +
	"repeat the image, style and composer settings of the run that made it, or run the whole chapter again")

// MangaRegenRequest asks for a new picture of one saved panel.
type MangaRegenRequest struct {
	Chapter int    // index
	Panel   string // id, or number in the chapter from 1
	// Take is the take to draw, nil for the first one never drawn. The image
	// seed follows from it, so a take that was drawn before comes back from
	// the cache: 0 is the picture of the first run, and the current take
	// changes nothing but lets the caller export the chapter again.
	Take *int
}

// MangaTextRequest asks for another text in one saved panel. Exactly one of
// Balloon and SFX is set.
type MangaTextRequest struct {
	Chapter int
	Panel   string // as in MangaRegenRequest
	Balloon int    // Balloon.Order
	SFX     int    // number in the panel, from 1
	Text    string
}

// RegenMangaPanel draws one panel of a saved chapter again and typesets its
// page. It returns that panel too.
//
// Everything else must come from the cache: before the first paid call the
// saved chapter is replayed with providers that refuse to generate, and if a
// key does not match, the run stops with ErrMangaSettings. The storyboarder
// is not needed, references are those of the saved bible.
//
// The rules of RunManga hold: the budget, the ledger and a record in
// Pipeline.Runs, under the rights declared for the last run of the chapter.
// If the run stops, nothing is saved, and a rerun asks for the same take.
func (p *Pipeline) RegenMangaPanel(ctx context.Context, projectID string, req MangaRegenRequest) (MangaResult, domain.MangaPanel, error) {
	if p.Images == nil {
		return MangaResult{}, domain.MangaPanel{}, fmt.Errorf("redraw a panel: %w", ErrNoMangaSteps)
	}
	saved, err := p.LoadManga(ctx, projectID, req.Chapter)
	if err != nil {
		return MangaResult{}, domain.MangaPanel{}, err
	}
	panel, err := saved.Chapter.FindPanel(req.Panel)
	if err != nil {
		return MangaResult{}, domain.MangaPanel{}, err
	}
	take := max(saved.LastTakes[panel.PanelID], saved.PanelTakes[panel.PanelID]) + 1
	if req.Take != nil {
		take = *req.Take
	}
	if take < 0 || take > math.MaxInt32 {
		return MangaResult{}, panel, fmt.Errorf("%w: take %d of panel %s: want a number from 0 to %d",
			domain.ErrInvalid, take, panel.PanelID, math.MaxInt32)
	}
	res, err := p.changeManga(ctx, projectID, saved, func(run *runState, p *Pipeline, m *domain.MangaAdaptation) error {
		images, err := p.replayPanels(ctx, run, *m)
		if err != nil {
			return err
		}
		if err := p.replayPages(ctx, run, *m, images); err != nil {
			return err
		}
		data, key, err := p.drawPanel(ctx, run, m.Bible, panel, take)
		if err != nil {
			return fmt.Errorf("draw panel %s: %w", panel.PanelID, err)
		}
		images[panel.PanelID], m.PanelAssets[panel.PanelID] = data, key
		m.PanelTakes[panel.PanelID] = take
		if take == 0 {
			delete(m.PanelTakes, panel.PanelID)
		}
		if take > m.LastTakes[panel.PanelID] {
			m.LastTakes[panel.PanelID] = take
		}
		return p.recompose(ctx, run, m, panel.PageNumber, images)
	})
	return res, panel, err
}

// EditMangaText changes the text of one balloon or sound effect of a saved
// chapter and typesets its page. It returns the panel as edited. The new
// chapter must pass the same checks as a storyboard, linter included.
//
// Lettering is no part of a picture, so nothing is drawn and Images is not
// needed. The text the panel already has is no edit: it only lets the caller
// export the chapter again. Otherwise it works like RegenMangaPanel.
func (p *Pipeline) EditMangaText(ctx context.Context, projectID string, req MangaTextRequest) (MangaResult, domain.MangaPanel, error) {
	if (req.Balloon == 0) == (req.SFX == 0) {
		return MangaResult{}, domain.MangaPanel{}, fmt.Errorf("%w: give either a balloon or a sound effect to edit", domain.ErrInvalid)
	}
	saved, err := p.LoadManga(ctx, projectID, req.Chapter)
	if err != nil {
		return MangaResult{}, domain.MangaPanel{}, err
	}
	panel, err := saved.Chapter.FindPanel(req.Panel)
	if err != nil {
		return MangaResult{}, domain.MangaPanel{}, err
	}
	var edited domain.MangaChapter
	if req.SFX != 0 {
		edited, err = saved.Chapter.WithSFXText(panel.PanelID, req.SFX, req.Text)
	} else {
		edited, err = saved.Chapter.WithBalloonText(panel.PanelID, req.Balloon, req.Text)
	}
	if err != nil {
		return MangaResult{}, panel, err
	}
	newPanel, err := edited.FindPanel(panel.PanelID)
	if err != nil {
		return MangaResult{}, panel, err
	}
	changed := !slices.Equal(newPanel.Balloons, panel.Balloons) || !slices.Equal(newPanel.SFX, panel.SFX)
	if violations := domain.LintMangaChapter(edited, saved.Bible); len(violations) > 0 {
		return MangaResult{}, panel, lintError("with the new text, nothing was changed", violations)
	}
	res, err := p.changeManga(ctx, projectID, saved, func(run *runState, p *Pipeline, m *domain.MangaAdaptation) error {
		images := map[string][]byte{}
		for id, key := range m.PanelAssets {
			data, err := p.Store.Get(ctx, key)
			if err != nil {
				return fmt.Errorf("load the picture of panel %s: %w", id, err)
			}
			images[id] = data
		}
		if err := p.replayPages(ctx, run, *m, images); err != nil {
			return err
		}
		m.Chapter, m.TextEdited = edited, m.TextEdited || changed
		return p.recompose(ctx, run, m, panel.PageNumber, images)
	})
	if err != nil {
		return res, panel, err
	}
	return res, newPanel, nil
}

// LoadManga returns a saved chapter after checking it. It calls no provider.
// A chapter that was never drawn is ports.ErrNotFound.
func (p *Pipeline) LoadManga(ctx context.Context, projectID string, chapter int) (domain.MangaAdaptation, error) {
	if p.Manga == nil {
		return domain.MangaAdaptation{}, ErrNoMangaSteps
	}
	m, err := p.Manga.LoadManga(ctx, projectID, chapter)
	if errors.Is(err, ports.ErrNotFound) {
		return domain.MangaAdaptation{}, fmt.Errorf("project %s has no saved manga of chapter %d, draw the chapter first: %w", projectID, chapter, err)
	}
	if err != nil {
		return domain.MangaAdaptation{}, fmt.Errorf("load manga chapter %d: %w", chapter, err)
	}
	if err := m.Validate(); err != nil {
		return domain.MangaAdaptation{}, fmt.Errorf("saved manga chapter %d: %w", chapter, err)
	}
	return m, nil
}

// changeManga runs change on a copy of a saved chapter as one recorded run,
// and saves the copy if it succeeds. change gets the pipeline in the style of
// the chapter.
func (p *Pipeline) changeManga(
	ctx context.Context, projectID string, saved domain.MangaAdaptation,
	change func(run *runState, p *Pipeline, m *domain.MangaAdaptation) error,
) (MangaResult, error) {
	b, err := newBudget(p.MaxUSD)
	if err != nil {
		return MangaResult{}, err
	}
	if p.Composer == nil {
		return MangaResult{}, fmt.Errorf("typeset a page: %w", ErrNoMangaSteps)
	}
	rights, err := p.declaredRights(ctx, projectID, saved.ChapterIndex)
	if err != nil {
		return MangaResult{}, err
	}
	run, err := p.startRun(ctx, b, domain.Project{ID: projectID, Rights: rights}, saved.ChapterIndex)
	if err != nil {
		return MangaResult{}, err
	}
	run.refs = map[string][]byte{}

	made := saved
	made.PanelAssets, made.Pages = maps.Clone(saved.PanelAssets), slices.Clone(saved.Pages)
	made.PanelTakes = map[string]int{}
	maps.Copy(made.PanelTakes, saved.PanelTakes)
	made.LastTakes = map[string]int{}
	maps.Copy(made.LastTakes, saved.LastTakes)
	err = change(run, p.withMangaStyle(saved.Chapter.Pages[0].Style), &made)
	if err == nil {
		if saveErr := p.Manga.SaveManga(ctx, projectID, made); saveErr != nil {
			err = fmt.Errorf("save manga: %w", saveErr)
		}
	}
	res := MangaResult{Ledger: run.ledger, RunID: run.record.ID}
	if err == nil {
		res.MangaAdaptation = made
	}
	return res, p.finishRun(ctx, run, err)
}

// declaredRights are those of the last run of the chapter: a saved chapter
// always has one, and nobody declares them again to change a panel. Without
// a record nothing is sent anywhere (docs/adr/0007-project-rights.md).
func (p *Pipeline) declaredRights(ctx context.Context, projectID string, chapter int) (domain.RightsBasis, error) {
	if p.Runs == nil {
		return "", ErrNoRunJournal
	}
	past, err := p.Runs.Runs(ctx, projectID)
	if err != nil {
		return "", fmt.Errorf("read run journal: %w", err)
	}
	for _, rec := range slices.Backward(past) {
		if rec.Chapter == chapter && rec.Rights.Valid() {
			return rec.Rights, nil
		}
	}
	return "", fmt.Errorf("project %s has no recorded run of chapter %d: %w", projectID, chapter, domain.ErrRightsRequired)
}

// replayPanels takes every panel of a saved chapter from the cache.
func (p *Pipeline) replayPanels(ctx context.Context, run *runState, m domain.MangaAdaptation) (map[string][]byte, error) {
	replay := *p
	replay.Images = cachedImages{p.Images}
	images := map[string][]byte{}
	for _, panel := range m.Chapter.Panels() {
		data, key, err := replay.drawPanel(ctx, run, m.Bible, panel, m.PanelTakes[panel.PanelID])
		if err == nil && key != m.PanelAssets[panel.PanelID] {
			err = ErrMangaSettings
		}
		if err != nil {
			return nil, fmt.Errorf("panel %s: %w", panel.PanelID, err)
		}
		images[panel.PanelID] = data
	}
	return images, nil
}

// replayPages takes every page of a saved chapter from the cache.
func (p *Pipeline) replayPages(ctx context.Context, run *runState, m domain.MangaAdaptation, images map[string][]byte) error {
	replay := *p
	replay.Composer = cachedPages{p.Composer}
	for i, page := range m.Chapter.Pages {
		assets, err := replay.composePage(ctx, run, m.Chapter.ChapterID, page, images)
		if err == nil && assets != m.Pages[i] {
			err = ErrMangaSettings
		}
		if err != nil {
			return fmt.Errorf("page %d: %w", page.PageNumber, err)
		}
	}
	return nil
}

// recompose typesets one page of m again.
func (p *Pipeline) recompose(ctx context.Context, run *runState, m *domain.MangaAdaptation, page int, images map[string][]byte) error {
	assets, err := p.composePage(ctx, run, m.Chapter.ChapterID, m.Chapter.Pages[page-1], images) // numbered by Validate
	if err != nil {
		return fmt.Errorf("compose page %d: %w", page, err)
	}
	m.Pages[page-1] = assets
	return nil
}

// cachedImages is an ImageGenerator whose pictures must be in the cache. A
// miss stops at the estimate, before anything is reserved or sent.
type cachedImages struct{ ports.ImageGenerator }

func (cachedImages) EstimateKeyframe(context.Context, ports.KeyframeRequest) (float64, error) {
	return 0, ErrMangaSettings
}

func (cachedImages) Keyframe(context.Context, ports.KeyframeRequest) (ports.Generated, error) {
	return ports.Generated{}, ErrMangaSettings
}

// cachedPages is cachedImages for the typesetter.
type cachedPages struct{ ports.PageComposer }

func (cachedPages) EstimateCompose(context.Context, ports.ComposeRequest) (float64, error) {
	return 0, ErrMangaSettings
}

func (cachedPages) Compose(context.Context, ports.ComposeRequest) (ports.ComposedPage, error) {
	return ports.ComposedPage{}, ErrMangaSettings
}
