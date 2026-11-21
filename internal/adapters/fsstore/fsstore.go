// Package fsstore implements AssetStore and ProjectRepository on the local
// filesystem. It is the default for the CLI and for tests; S3 and Postgres
// adapters will implement the same ports later.
package fsstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"rm2video/internal/domain"
)

// Store keeps assets under <root>/assets and projects under <root>/projects.
type Store struct {
	root string
}

// New creates the root directory if needed.
func New(root string) (*Store, error) {
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, err
	}
	return &Store{root: root}, nil
}

func (s *Store) assetPath(key string) (string, error) {
	if key == "" || strings.Contains(key, "..") || filepath.IsAbs(key) {
		return "", fmt.Errorf("invalid asset key %q", key)
	}
	return filepath.Join(s.root, "assets", filepath.FromSlash(key)), nil
}

func (s *Store) Exists(_ context.Context, key string) (bool, error) {
	p, err := s.assetPath(key)
	if err != nil {
		return false, err
	}
	_, err = os.Stat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func (s *Store) Get(_ context.Context, key string) ([]byte, error) {
	p, err := s.assetPath(key)
	if err != nil {
		return nil, err
	}
	return os.ReadFile(p)
}

func (s *Store) Put(_ context.Context, key string, data []byte, _ string) error {
	p, err := s.assetPath(key)
	if err != nil {
		return err
	}
	return writeAtomic(p, data)
}

func (s *Store) SaveProject(_ context.Context, p domain.Project) error {
	return s.writeJSON(filepath.Join(s.root, "projects", p.ID, "project.json"), p)
}

func (s *Store) SaveScenes(_ context.Context, projectID string, chapterIndex int, scenes []domain.Scene) error {
	name := fmt.Sprintf("chapter-%03d.scenes.json", chapterIndex)
	return s.writeJSON(filepath.Join(s.root, "projects", projectID, name), scenes)
}

func (s *Store) writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(path, b)
}

// writeAtomic writes via a temp file and rename, so a crash never leaves a
// half-written asset that a later run would treat as a cache hit.
func writeAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	// After a successful rename the temp name no longer exists, so the
	// cleanup error is expected and safe to ignore.
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(data); err != nil {
		return errors.Join(err, tmp.Close())
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
