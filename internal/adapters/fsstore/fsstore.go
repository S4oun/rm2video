// Package fsstore implements AssetStore, ProjectRepository, MangaRepository,
// RunJournal, ProjectStore and JobStore on the local filesystem. It is the default for the CLI and
// for tests; S3 and Postgres adapters will implement the same ports later.
package fsstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"rm2video/internal/domain"
	"rm2video/internal/ports"
)

// Store keeps assets under <root>/assets and projects under <root>/projects.
// A project's run journal is <root>/projects/<id>/runs/run-NNNNNN.json.
//
// The web service keeps its own files apart from those of the CLI: see
// webservice.go.
type Store struct {
	root string
	// mu keeps this process from replacing a file while it reads it: Windows
	// refuses that, and a run would fail after it was paid for because a
	// client asked for the status at the wrong moment. Another process is
	// waited for, see unlessBusy.
	mu sync.RWMutex
}

// New creates the root directory if needed.
func New(root string) (*Store, error) {
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, err
	}
	return &Store{root: root}, nil
}

// AssetPath is the file that holds the asset under key. The app reads assets
// through AssetStore; the CLI links the review sheet to these files.
func (s *Store) AssetPath(key string) (string, error) {
	if key == "" || strings.Contains(key, "..") || filepath.IsAbs(key) {
		return "", fmt.Errorf("invalid asset key %q", key)
	}
	return filepath.Join(s.root, "assets", filepath.FromSlash(key)), nil
}

func (s *Store) Exists(_ context.Context, key string) (bool, error) {
	p, err := s.AssetPath(key)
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
	p, err := s.AssetPath(key)
	if err != nil {
		return nil, err
	}
	return s.read(p)
}

func (s *Store) Put(_ context.Context, key string, data []byte, _ string) error {
	p, err := s.AssetPath(key)
	if err != nil {
		return err
	}
	return s.write(p, data)
}

// ProjectDir is the directory of one project. The id becomes a single path
// element, so it cannot point outside the store root.
func (s *Store) ProjectDir(projectID string) (string, error) {
	if projectID == "." || !filepath.IsLocal(projectID) || strings.ContainsAny(projectID, `/\`) {
		return "", fmt.Errorf("invalid project id %q", projectID)
	}
	return filepath.Join(s.root, "projects", projectID), nil
}

// ScenesPath is the file that holds the saved scenes of one chapter.
func (s *Store) ScenesPath(projectID string, chapterIndex int) (string, error) {
	dir, err := s.ProjectDir(projectID)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, fmt.Sprintf("chapter-%03d.scenes.json", chapterIndex)), nil
}

func (s *Store) SaveProject(_ context.Context, p domain.Project) error {
	dir, err := s.ProjectDir(p.ID)
	if err != nil {
		return err
	}
	return s.writeJSON(filepath.Join(dir, "project.json"), p)
}

// LoadProject reads what SaveProject wrote. A project that was never saved
// is ports.ErrNotFound.
func (s *Store) LoadProject(_ context.Context, projectID string) (domain.Project, error) {
	dir, err := s.ProjectDir(projectID)
	if err != nil {
		return domain.Project{}, err
	}
	var p domain.Project
	if err := s.readJSON(filepath.Join(dir, "project.json"), &p); err != nil {
		return domain.Project{}, err
	}
	return p, nil
}

func (s *Store) SaveScenes(_ context.Context, projectID string, chapterIndex int, scenes []domain.Scene) error {
	path, err := s.ScenesPath(projectID, chapterIndex)
	if err != nil {
		return err
	}
	return s.writeJSON(path, scenes)
}

// LoadScenes reads what SaveScenes wrote. A chapter that was never saved is
// ports.ErrNotFound.
func (s *Store) LoadScenes(_ context.Context, projectID string, chapterIndex int) ([]domain.Scene, error) {
	path, err := s.ScenesPath(projectID, chapterIndex)
	if err != nil {
		return nil, err
	}
	var scenes []domain.Scene
	if err := s.readJSON(path, &scenes); err != nil {
		return nil, err
	}
	return scenes, nil
}

// SaveManga writes what a manga run made of a chapter next to the project's
// scenes. It does not touch project.json.
func (s *Store) SaveManga(_ context.Context, projectID string, m domain.MangaAdaptation) error {
	path, err := s.mangaPath(projectID, m.ChapterIndex, "manga")
	if err != nil {
		return err
	}
	return s.writeJSON(path, m)
}

// LoadManga reads what SaveManga wrote. A chapter that was never saved is
// ports.ErrNotFound.
func (s *Store) LoadManga(_ context.Context, projectID string, chapterIndex int) (domain.MangaAdaptation, error) {
	path, err := s.mangaPath(projectID, chapterIndex, "manga")
	if err != nil {
		return domain.MangaAdaptation{}, err
	}
	var m domain.MangaAdaptation
	if err := s.readJSON(path, &m); err != nil {
		return domain.MangaAdaptation{}, err
	}
	return m, nil
}

// SaveMangaStart writes the character bible a chapter starts from.
func (s *Store) SaveMangaStart(_ context.Context, projectID string, start domain.MangaStart) error {
	path, err := s.mangaPath(projectID, start.ChapterIndex, "manga-start")
	if err != nil {
		return err
	}
	return s.writeJSON(path, start)
}

// LoadMangaStart reads what SaveMangaStart wrote. A chapter without a saved
// start is ports.ErrNotFound.
func (s *Store) LoadMangaStart(_ context.Context, projectID string, chapterIndex int) (domain.MangaStart, error) {
	path, err := s.mangaPath(projectID, chapterIndex, "manga-start")
	if err != nil {
		return domain.MangaStart{}, err
	}
	var start domain.MangaStart
	if err := s.readJSON(path, &start); err != nil {
		return domain.MangaStart{}, err
	}
	return start, nil
}

func (s *Store) mangaPath(projectID string, chapterIndex int, kind string) (string, error) {
	dir, err := s.ProjectDir(projectID)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, fmt.Sprintf("chapter-%03d.%s.json", chapterIndex, kind)), nil
}

func (s *Store) readJSON(path string, v any) error {
	b, err := s.read(path)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%w: %s", ports.ErrNotFound, path)
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("decode %s: %w", path, err)
	}
	return nil
}

func (s *Store) writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return s.write(path, b)
}

// read returns a whole file.
func (s *Store) read(path string) ([]byte, error) {
	var data []byte
	err := unlessBusy(func() (err error) {
		s.mu.RLock()
		defer s.mu.RUnlock()
		data, err = os.ReadFile(path)
		return err
	})
	return data, err
}

// unlessBusy repeats a file operation that is denied, for up to a second.
// Windows denies access to a file that another process, e.g. rm2v next to rm2v
// serve, reads or replaces at that moment.
func unlessBusy(do func() error) error {
	const (
		attempts, pause  = 100, 10 * time.Millisecond
		sharingViolation = syscall.Errno(32) // on Windows only, it is EPIPE elsewhere
	)
	for i := 1; ; i++ {
		err := do()
		busy := errors.Is(err, fs.ErrPermission) || errors.Is(err, sharingViolation)
		if !busy || i == attempts || runtime.GOOS != "windows" {
			return err
		}
		time.Sleep(pause)
	}
}

// write writes via a temp file and rename, so a crash never leaves a
// half-written asset that a later run would treat as a cache hit.
func (s *Store) write(path string, data []byte) error {
	tmp, err := writeTemp(filepath.Dir(path), data)
	if err != nil {
		return err
	}
	// After a successful rename the temp name no longer exists, so the
	// cleanup error is expected and safe to ignore.
	defer func() { _ = os.Remove(tmp) }()
	return unlessBusy(func() error {
		s.mu.Lock()
		defer s.mu.Unlock()
		return os.Rename(tmp, path)
	})
}

// writeTemp writes data to a new hidden temp file in dir and returns its
// path. The caller moves it into place and removes it.
func writeTemp(dir string, data []byte) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return "", err
	}
	if _, err := tmp.Write(data); err != nil {
		return "", errors.Join(err, tmp.Close(), os.Remove(tmp.Name()))
	}
	if err := tmp.Close(); err != nil {
		return "", errors.Join(err, os.Remove(tmp.Name()))
	}
	return tmp.Name(), nil
}
