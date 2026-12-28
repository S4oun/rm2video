package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"rm2video/internal/domain"
	"rm2video/internal/ports"
)

// ErrShotNotFound means a review named a shot the saved chapter does not have.
var ErrShotNotFound = errors.New("shot not found in the saved chapter")

// LoadChapter returns a saved project and the saved scenes of one chapter,
// checked against each other. It calls no provider. A chapter that was never
// saved is ports.ErrNotFound.
func (p *Pipeline) LoadChapter(ctx context.Context, projectID string, index int) (domain.Project, []domain.Scene, error) {
	proj, err := p.Repo.LoadProject(ctx, projectID)
	if err != nil {
		return domain.Project{}, nil, fmt.Errorf("load project: %w", err)
	}
	scenes, err := p.Repo.LoadScenes(ctx, projectID, index)
	if err != nil {
		return domain.Project{}, nil, fmt.Errorf("load scenes: %w", err)
	}
	if err := domain.ValidateSaved(scenes, proj.Bible); err != nil {
		return domain.Project{}, nil, fmt.Errorf("saved scenes of chapter %d: %w", index, err)
	}
	return proj, scenes, nil
}

// RejectShots marks saved shots as rejected by a reviewer. Either all of them
// are marked or, on any error, none. Nothing is generated or spent, so no run
// is recorded; RegenerateRejected makes the new takes.
func (p *Pipeline) RejectShots(ctx context.Context, projectID string, index int, shotIDs ...string) error {
	_, scenes, err := p.LoadChapter(ctx, projectID, index)
	if err != nil {
		return err
	}
	byID := map[string]*domain.Shot{}
	for i := range scenes {
		for j := range scenes[i].Shots {
			byID[scenes[i].Shots[j].ID] = &scenes[i].Shots[j]
		}
	}
	for _, id := range shotIDs {
		s, ok := byID[id]
		if !ok {
			return fmt.Errorf("%w: %s, project %s chapter %d", ErrShotNotFound, id, projectID, index)
		}
		if err := s.Transition(domain.ShotRejected); err != nil {
			return err
		}
	}
	if err := p.Repo.SaveScenes(ctx, projectID, index, scenes); err != nil {
		return fmt.Errorf("save scenes: %w", err)
	}
	p.logger().LogAttrs(ctx, slog.LevelInfo, "shots rejected",
		slog.String("project", projectID), slog.Int("chapter", index), slog.Any("shots", shotIDs))
	return nil
}

// RegenerateRejected makes a new take of every rejected shot of a saved
// chapter and cuts the chapter again. It returns the ids of those shots.
// Take is part of every cache key, so speech, keyframe and clip are generated
// anew; the other shots keep the assets they have, whatever the pipeline's
// style and providers are now. No LLM step runs.
//
// The rules of RunChapter hold: the project is validated, rights included,
// before anything is sent, the run is recorded in Pipeline.Runs, and MaxUSD
// caps it. If the run stops, nothing is saved: the shots stay rejected, and a
// rerun gets the same take numbers and pays only for the rest.
//
// With nothing rejected it does nothing: no run, no video, no ids.
func (p *Pipeline) RegenerateRejected(ctx context.Context, projectID string, index int) (Result, []string, error) {
	b, err := newBudget(p.MaxUSD)
	if err != nil {
		return Result{}, nil, err
	}
	if err := p.checkTarget(); err != nil {
		return Result{}, nil, err
	}
	proj, scenes, err := p.LoadChapter(ctx, projectID, index)
	if err != nil {
		return Result{}, nil, err
	}
	if err := proj.Validate(); err != nil {
		return Result{}, nil, fmt.Errorf("saved project: %w", err)
	}
	ch, err := proj.Chapter(index)
	if err != nil {
		return Result{}, nil, fmt.Errorf("saved project: %w", err)
	}

	var retaken []string
	for i := range scenes {
		for j := range scenes[i].Shots {
			s := &scenes[i].Shots[j]
			if s.Status != domain.ShotRejected {
				continue
			}
			if err := s.Transition(domain.ShotPlanned); err != nil {
				return Result{}, nil, err
			}
			retaken = append(retaken, s.ID)
		}
	}
	if len(retaken) == 0 {
		return Result{Project: proj, Scenes: scenes}, nil, nil
	}
	p.logger().LogAttrs(ctx, slog.LevelInfo, "retaking rejected shots",
		slog.String("project", projectID), slog.Int("chapter", index), slog.Any("shots", retaken))

	run, err := p.startRun(ctx, b, proj, index)
	if err != nil {
		return Result{}, nil, err
	}
	res, err := p.renderChapter(ctx, run, proj, ch.ID, index, scenes)
	res.RunID = run.record.ID
	return res, retaken, p.finishRun(ctx, run, err)
}

// continueChapter picks up what earlier runs saved. It returns the chapter's
// scenes ready to render, or nil if the chapter has to be planned. It runs
// before the run is recorded: what it refuses costs nothing.
//
// Unless the caller brings a Story Bible, the saved one is used: scenes refer
// to its ids, and the next chapter has to extend it, not number its
// characters from one again. Only "never saved" means a fresh start; state
// that cannot be read is an error, or the run would overwrite review marks.
//
// So deleting a chapter's scenes alone plans it on top of the saved bible, and
// StoryBible.ValidateExtends keeps every character in it. Only without the
// saved project as well does the bible start empty, and the other saved
// chapters cannot be continued without that project.
func (p *Pipeline) continueChapter(ctx context.Context, proj *domain.Project, index int) ([]domain.Scene, error) {
	saved, projErr := p.Repo.LoadProject(ctx, proj.ID)
	if projErr != nil && !errors.Is(projErr, ports.ErrNotFound) {
		return nil, fmt.Errorf("load project: %w", projErr)
	}
	if projErr == nil {
		if proj.Bible.Version == 0 && len(proj.Bible.Characters) == 0 {
			proj.Bible = saved.Bible
		}
		keepChapterTexts(proj, saved, index)
	}

	scenes, err := p.Repo.LoadScenes(ctx, proj.ID, index)
	if errors.Is(err, ports.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load scenes: %w", err)
	}
	if projErr != nil {
		return nil, fmt.Errorf("chapter %d has saved scenes but no project: %w", index, projErr)
	}
	if err := proj.CheckContinues(saved, index); err != nil {
		return nil, err
	}
	if err := domain.ValidateSaved(scenes, proj.Bible); err != nil {
		return nil, fmt.Errorf("saved scenes of chapter %d: %w", index, err)
	}
	for i := range scenes {
		for j := range scenes[i].Shots {
			if s := &scenes[i].Shots[j]; !s.Reviewed() {
				if err := s.Replay(); err != nil {
					return nil, err
				}
			}
		}
	}
	p.logger().LogAttrs(ctx, slog.LevelInfo, "continuing saved scenes",
		slog.String("project", proj.ID), slog.Int("chapter", index), slog.Int("scenes", len(scenes)))
	return scenes, nil
}

// keepChapterTexts keeps every saved chapter but the one being run, also those
// the caller's project does not have. Dropping such a chapter, or saving the
// caller's text for it, would leave its scenes without the text they were
// written from, and CheckContinues could not tell that it changed.
func keepChapterTexts(proj *domain.Project, saved domain.Project, index int) {
	chapters := slices.Clone(proj.Chapters)
	for _, was := range saved.Chapters {
		if was.Index == index {
			continue
		}
		i := slices.IndexFunc(chapters, func(c domain.Chapter) bool { return c.Index == was.Index })
		if i < 0 {
			chapters = append(chapters, was)
		} else {
			chapters[i] = was
		}
	}
	slices.SortStableFunc(chapters, func(a, b domain.Chapter) int { return cmp.Compare(a.Index, b.Index) })
	proj.Chapters = chapters
}

// toDraw returns the scenes with only their voiced shots, the ones about to
// be drawn. A character sheet is made for these alone: a retake must not pay
// for the sheet of a character it does not show.
func toDraw(scenes []domain.Scene) []domain.Scene {
	out := make([]domain.Scene, len(scenes))
	for i, sc := range scenes {
		out[i] = domain.Scene{ID: sc.ID}
		for _, s := range sc.Shots {
			if s.Status == domain.ShotVoiced {
				out[i].Shots = append(out[i].Shots, s)
			}
		}
	}
	return out
}
