package main

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"rm2video/internal/adapters/elevenlabs"
	"rm2video/internal/adapters/fake"
	"rm2video/internal/adapters/qwentts"
)

func TestTTSFlagsBuild(t *testing.T) {
	tests := []struct {
		name    string
		flags   ttsFlags
		key     string
		check   func(t *testing.T, got any)
		wantErr string
	}{
		{"fake by default", ttsFlags{provider: "fake"}, "", func(t *testing.T, got any) {
			if _, ok := got.(fake.Speech); !ok {
				t.Errorf("got %T", got)
			}
		}, ""},
		{"qwen with model and price", ttsFlags{provider: "qwen", url: "http://gpu:8090", model: "m", usdPer1K: 0.02}, "", func(t *testing.T, got any) {
			q, ok := got.(*qwentts.Adapter)
			if !ok || q.URL != "http://gpu:8090" || q.Model != "m" || q.USDPer1KChars != 0.02 {
				t.Errorf("got %+v", got)
			}
		}, ""},
		{"qwen defaults", ttsFlags{provider: "qwen", url: "http://127.0.0.1:8090"}, "", func(t *testing.T, got any) {
			if q := got.(*qwentts.Adapter); q.Model != qwentts.DefaultModel || q.USDPer1KChars != 0 {
				t.Errorf("got %+v", q)
			}
		}, ""},
		{"elevenlabs with key and price", ttsFlags{provider: "elevenlabs", usdPer1K: 0.3}, "k", func(t *testing.T, got any) {
			if e, ok := got.(*elevenlabs.Adapter); !ok || e.Model != elevenlabs.DefaultModel {
				t.Errorf("got %+v", got)
			}
		}, ""},
		{"elevenlabs without key", ttsFlags{provider: "elevenlabs", usdPer1K: 0.3}, "", nil, "API key"},
		{"elevenlabs without price", ttsFlags{provider: "elevenlabs"}, "k", nil, "price per 1000 characters is not set"},
		{"qwen with a negative price", ttsFlags{provider: "qwen", usdPer1K: -1}, "", nil, "-tts-usd-per-1k-chars"},
		{"qwen with NaN price", ttsFlags{provider: "qwen", usdPer1K: math.NaN()}, "", nil, "-tts-usd-per-1k-chars"},
		{"elevenlabs below list price", ttsFlags{provider: "elevenlabs", usdPer1K: 0.01}, "k", nil, "below the list price"},
		{"unknown provider", ttsFlags{provider: "say"}, "", nil, "want fake, qwen or elevenlabs"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ELEVENLABS_API_KEY", tc.key)
			got, err := tc.flags.build()
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("want error containing %q, got %v", tc.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			tc.check(t, got)
		})
	}
}

func TestWriteSubtitles(t *testing.T) {
	dir := t.TempDir()
	const body = "1\n00:00:00,250 --> 00:00:01,250\nРаз.\n"
	path, err := writeSubtitles(chapterBase(dir, "demo", 2), body)
	if err != nil {
		t.Fatal(err)
	}
	if path != filepath.Join(dir, "projects", "demo", "chapter-002.srt") {
		t.Fatalf("path = %s", path)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != body {
		t.Fatalf("wrote %q", got)
	}
}

func TestLoadCast(t *testing.T) {
	dir := t.TempDir()
	write := func(body string) string {
		p := filepath.Join(dir, "voices.json")
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	if cast, err := loadCast(""); err != nil || cast.Narrator != "" {
		t.Fatalf("no file: %+v, %v", cast, err)
	}
	cast, err := loadCast(write(`{"narrator": "Ryan", "characters": {"char-1": "Serena"}}`))
	if err != nil || cast.Voice("") != "Ryan" || cast.Voice("char-1") != "Serena" {
		t.Fatalf("got %+v, %v", cast, err)
	}
	// The old adapter-level format is refused instead of silently ignored.
	if _, err := loadCast(write(`{"named": {"narrator": "Ryan"}, "pool": ["a"]}`)); err == nil {
		t.Error("unknown fields must be refused")
	}
}

func TestLoadMusic(t *testing.T) {
	dir := t.TempDir()
	track := filepath.Join(dir, "track.mp3")
	if err := os.WriteFile(track, []byte("ID3-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	empty := filepath.Join(dir, "empty.mp3")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name    string
		path    string
		want    string
		wantErr string
	}{
		{name: "no flag, no bed", path: ""},
		{name: "track is read as is", path: track, want: "ID3-bytes"},
		{name: "missing file", path: filepath.Join(dir, "nope.mp3"), wantErr: "read -music"},
		{name: "empty file", path: empty, wantErr: "is empty"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := loadMusic(tc.path)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("want error containing %q, got %v", tc.wantErr, err)
				}
				return
			}
			if err != nil || string(got) != tc.want {
				t.Fatalf("got %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}
