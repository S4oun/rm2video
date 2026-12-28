package anthropic

import (
	"context"

	"rm2video/internal/domain"
	"rm2video/internal/ports"
)

// Storyboarder implements ports.MangaStoryboarder with a Claude model.
type Storyboarder struct {
	api *Client
	*MangaPrompts
}

var _ ports.MangaStoryboarder = (*Storyboarder)(nil)

// NewStoryboarder builds a storyboarder with the prompts and checks of
// MangaPrompts.
func NewStoryboarder(api *Client) (*Storyboarder, error) {
	prompts, err := NewMangaPrompts()
	if err != nil {
		return nil, err
	}
	return &Storyboarder{api: api, MangaPrompts: prompts}, nil
}

// Name identifies provider, model, effort and the prompts of both passes.
func (s *Storyboarder) Name() string { return s.api.name() + "/" + s.prompt }

// EstimateCharacterBible is the worst case of ExtractCharacterBible: every
// attempt made, every response at max_tokens.
func (s *Storyboarder) EstimateCharacterBible(_ context.Context, req ports.CharacterBibleRequest) (float64, error) {
	t, err := s.characterTask(req, nil)
	if err != nil {
		return 0, err
	}
	return s.api.estimate(t), nil
}

// ExtractCharacterBible returns req.Prev extended with the chapter. The
// result passed the contract schema and domain.CharacterBible.ValidateExtends.
func (s *Storyboarder) ExtractCharacterBible(ctx context.Context, req ports.CharacterBibleRequest) (domain.CharacterBible, ports.LLMCall, error) {
	var out domain.CharacterBible
	t, err := s.characterTask(req, &out)
	if err != nil {
		return domain.CharacterBible{}, ports.LLMCall{}, err
	}
	call, err := s.api.run(ctx, t)
	call.Provider = s.Name()
	if err != nil {
		return domain.CharacterBible{}, call, err
	}
	return out, call, nil
}

// EstimateLayout is the worst case of WriteLayout: every attempt made, every
// response at max_tokens. A revision is estimated with the earlier answer
// and the violations it sends.
func (s *Storyboarder) EstimateLayout(_ context.Context, req ports.LayoutRequest) (float64, error) {
	t, err := s.layoutTask(req, nil)
	if err != nil {
		return 0, err
	}
	return s.api.estimate(t), nil
}

// WriteLayout returns the pages of the chapter. They passed the contract
// schema and domain.MangaChapter.Validate. The rules of the linter are in the
// prompt but not checked here: the pipeline does that and asks again with a
// Revision.
func (s *Storyboarder) WriteLayout(ctx context.Context, req ports.LayoutRequest) (domain.MangaChapter, ports.LLMCall, error) {
	var out domain.MangaChapter
	t, err := s.layoutTask(req, &out)
	if err != nil {
		return domain.MangaChapter{}, ports.LLMCall{}, err
	}
	call, err := s.api.run(ctx, t)
	call.Provider = s.Name()
	if err != nil {
		return domain.MangaChapter{}, call, err
	}
	return out, call, nil
}
