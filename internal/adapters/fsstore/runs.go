package fsstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"

	"rm2video/internal/ports"
)

// ErrUnknownRun means UpdateRun got a run id that StartRun did not create.
var ErrUnknownRun = errors.New("unknown run")

// runFile matches the journal file of one run; the group is its number.
var runFile = regexp.MustCompile(`^run-([0-9]{6,})\.json$`)

// maxStartAttempts bounds the retries when concurrent runs race for the
// same next number.
const maxStartAttempts = 100

// StartRun writes rec as the next run-NNNNNN.json of the project. The file
// is linked into place only if that name is free, so a record is never
// replaced, even by a run that starts at the same moment.
func (s *Store) StartRun(_ context.Context, rec ports.RunRecord) (string, error) {
	dir, err := s.runsDir(rec.ProjectID)
	if err != nil {
		return "", err
	}
	return createNumbered(dir, runFile, "run-%06d", func(id string) any {
		rec.ID = id
		return rec
	})
}

// createNumbered saves a new record in dir under the next free number and
// returns its id, made with format. record gives what to save under that id.
func createNumbered(dir string, pattern *regexp.Regexp, format string, record func(id string) any) (string, error) {
	last, err := lastNumber(dir, pattern)
	if err != nil {
		return "", err
	}
	for n := last + 1; n <= last+maxStartAttempts; n++ {
		id := fmt.Sprintf(format, n)
		b, err := json.MarshalIndent(record(id), "", "  ")
		if err != nil {
			return "", fmt.Errorf("encode %s: %w", id, err)
		}
		err = createExclusive(filepath.Join(dir, id+".json"), b)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		return id, nil
	}
	return "", fmt.Errorf("new record in %s: no free number after %d attempts", dir, maxStartAttempts)
}

// UpdateRun atomically replaces the record of an existing run.
func (s *Store) UpdateRun(_ context.Context, rec ports.RunRecord) error {
	dir, err := s.runsDir(rec.ProjectID)
	if err != nil {
		return err
	}
	if !runFile.MatchString(rec.ID + ".json") {
		return fmt.Errorf("%w: invalid run id %q", ErrUnknownRun, rec.ID)
	}
	path := filepath.Join(dir, rec.ID+".json")
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("%w: %s/%s", ErrUnknownRun, rec.ProjectID, rec.ID)
		}
		return err
	}
	return s.writeJSON(path, rec)
}

// Runs reads every run record of the project in the order they started.
// A project that has never run has no records and no error.
func (s *Store) Runs(_ context.Context, projectID string) ([]ports.RunRecord, error) {
	dir, err := s.runsDir(projectID)
	if err != nil {
		return nil, err
	}
	names, err := numberedFiles(dir, runFile)
	if err != nil {
		return nil, err
	}
	out := make([]ports.RunRecord, 0, len(names))
	for _, name := range names {
		b, err := s.read(filepath.Join(dir, name))
		if err != nil {
			return nil, err
		}
		var rec ports.RunRecord
		if err := json.Unmarshal(b, &rec); err != nil {
			return nil, fmt.Errorf("decode %s: %w", filepath.Join(dir, name), err)
		}
		out = append(out, rec)
	}
	return out, nil
}

// runsDir is the journal directory of a project.
func (s *Store) runsDir(projectID string) (string, error) {
	dir, err := s.ProjectDir(projectID)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "runs"), nil
}

// numberedFiles lists the files in dir that match pattern by the number in
// its first group. A missing dir has none.
func numberedFiles(dir string, pattern *regexp.Regexp) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	type numbered struct {
		name string
		n    int
	}
	var files []numbered
	for _, e := range entries {
		m := pattern.FindStringSubmatch(e.Name())
		if m == nil {
			continue
		}
		n, err := strconv.Atoi(m[1])
		if err != nil {
			return nil, fmt.Errorf("file %s: %w", e.Name(), err)
		}
		files = append(files, numbered{e.Name(), n})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].n < files[j].n })
	names := make([]string, len(files))
	for i, f := range files {
		names[i] = f.name
	}
	return names, nil
}

// numbers are the numbers of numberedFiles.
func numbers(dir string, pattern *regexp.Regexp) ([]int, error) {
	names, err := numberedFiles(dir, pattern)
	if err != nil {
		return nil, err
	}
	out := make([]int, len(names))
	for i, name := range names {
		if out[i], err = strconv.Atoi(pattern.FindStringSubmatch(name)[1]); err != nil {
			return nil, fmt.Errorf("file %s: %w", name, err)
		}
	}
	return out, nil
}

// lastNumber is the highest number in dir, 0 if there is none.
func lastNumber(dir string, pattern *regexp.Regexp) (int, error) {
	all, err := numbers(dir, pattern)
	if err != nil || len(all) == 0 {
		return 0, err
	}
	return all[len(all)-1], nil
}

// createExclusive writes a complete file at path, or fails with an error
// matching fs.ErrExist if path is taken. A hard link, unlike a rename,
// never replaces its target, and readers never see a partial file.
func createExclusive(path string, data []byte) error {
	tmp, err := writeTemp(filepath.Dir(path), data)
	if err != nil {
		return err
	}
	// The temp name is only a second link to the record, or garbage if
	// linking failed. Either way it goes.
	defer func() { _ = os.Remove(tmp) }()
	return os.Link(tmp, path)
}
