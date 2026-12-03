package app

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"rm2video/internal/adapters/fsstore"
	"rm2video/internal/domain"
)

// assembleShot gives T2/T3 their clip and refuses a video shot without one
// rather than quietly cutting its keyframe (docs/adr/0017-assembler-motion-clips-music.md).
func TestAssembleShotClip(t *testing.T) {
	ctx := context.Background()
	store, err := fsstore.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	keyframe, clip := []byte("png"), []byte("mp4")
	if err := store.Put(ctx, "keyframe/k", keyframe, "image/png"); err != nil {
		t.Fatal(err)
	}
	if err := store.Put(ctx, "animate/c", clip, "video/mp4"); err != nil {
		t.Fatal(err)
	}
	kf := domain.AssetRef{Kind: domain.AssetKeyframe, Key: "keyframe/k"}
	tests := []struct {
		name     string
		tier     domain.RenderTier
		assets   []domain.AssetRef
		wantClip []byte
		wantErr  string
	}{
		{name: "T1 is a still", tier: domain.TierStillMotion, assets: []domain.AssetRef{kf}},
		{name: "T2 carries its clip", tier: domain.TierI2V,
			assets: []domain.AssetRef{kf, {Kind: domain.AssetClip, Key: "animate/c"}}, wantClip: clip},
		{name: "T3 carries its clip", tier: domain.TierHero,
			assets: []domain.AssetRef{kf, {Kind: domain.AssetClip, Key: "animate/c"}}, wantClip: clip},
		{name: "T2 without a clip asset", tier: domain.TierI2V, assets: []domain.AssetRef{kf}, wantErr: "no clip asset"},
		{name: "T2 clip missing from the store", tier: domain.TierI2V,
			assets: []domain.AssetRef{kf, {Kind: domain.AssetClip, Key: "animate/gone"}}, wantErr: "load clip"},
	}
	p := &Pipeline{Store: store}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := p.assembleShot(ctx, domain.Shot{ID: "s", Tier: tc.tier, DurationSec: 2, Assets: tc.assets})
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got.Image, keyframe) || !bytes.Equal(got.Clip, tc.wantClip) {
				t.Errorf("image %q clip %q, want %q and %q", got.Image, got.Clip, keyframe, tc.wantClip)
			}
		})
	}
}
