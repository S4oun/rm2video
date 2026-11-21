package app

import (
	"fmt"

	"rm2video/internal/domain"
	"rm2video/internal/ports"
)

// VideoRouter picks an image-to-video provider per shot. Providers are tried
// in registration order, so the cheapest acceptable one should go first.
type VideoRouter struct {
	providers []ports.VideoProvider
}

// NewVideoRouter registers providers in priority order.
func NewVideoRouter(providers ...ports.VideoProvider) *VideoRouter {
	return &VideoRouter{providers: providers}
}

// Pick returns the first provider that supports the tier.
func (r *VideoRouter) Pick(tier domain.RenderTier) (ports.VideoProvider, error) {
	for _, p := range r.providers {
		if p.Supports(tier) {
			return p, nil
		}
	}
	return nil, fmt.Errorf("%w %s", ErrNoProvider, tier)
}
