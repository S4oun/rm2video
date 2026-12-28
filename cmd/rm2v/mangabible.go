package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"rm2video/internal/app"
	"rm2video/internal/domain"
)

// sharedBible is the file of -bible during one run, with its log.
type sharedBible struct {
	path, logPath string
	loaded        domain.CharacterBible // the canon when the run began
	loadedLog     domain.CanonLog       // read together with loaded
	chapter       domain.CanonChapter   // as CanonLog.Resume returns it
	lockWait      time.Duration         // how long save waits for another run
	files         bibleFiles
}

// bibleFiles reads and atomically writes the files of a bible.
type bibleFiles struct {
	read  func(path string) ([]byte, error)
	write func(path string, data []byte) error
}

// defaultLockWait is far more than it takes to write two small files.
const defaultLockWait = 10 * time.Second

// openBible reads the canon of -bible and what the log in outDir says about
// the chapter. No flag is nil, a file that does not exist yet is an empty
// bible.
func openBible(path, outDir string) (*sharedBible, error) {
	if path == "" {
		return nil, nil
	}
	return openBibleFiles(path, outDir, bibleFiles{read: os.ReadFile, write: writeAtomic})
}

func openBibleFiles(path, outDir string, files bibleFiles) (*sharedBible, error) {
	loaded, err := files.load(path)
	if err != nil {
		return nil, err
	}
	logPath, err := bibleLogPath(path, outDir)
	if err != nil {
		return nil, err
	}
	b := &sharedBible{path: path, logPath: logPath, loaded: loaded, lockWait: defaultLockWait, files: files}
	b.loadedLog, err = b.log() // a damaged one must not wait for the end of a paid run
	return b, err
}

// bibleLogPath is where outDir keeps the log of the bible at path.
func bibleLogPath(path, outDir string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("-bible %s: %w", path, err)
	}
	h := sha256.Sum256([]byte(abs))
	name := strings.TrimSuffix(filepath.Base(abs), filepath.Ext(abs)) + "-" + hex.EncodeToString(h[:6]) + ".json"
	return filepath.Join(outDir, "bibles", name), nil
}

// readCanonLog reads the log of the bible at path without opening the bible.
func readCanonLog(path, outDir string, files bibleFiles) (domain.CanonLog, error) {
	logPath, err := bibleLogPath(path, outDir)
	if err != nil {
		return domain.CanonLog{}, err
	}
	return (&sharedBible{path: path, logPath: logPath, files: files}).log()
}

// begin tells which chapter is drawn and finds what the log knows about it.
func (b *sharedBible) begin(ch domain.Chapter, projectID, storyboarder string) error {
	raw, err := json.Marshal(ch)
	if err != nil {
		return fmt.Errorf("hash chapter %d: %w", ch.Index, err)
	}
	h := sha256.Sum256(raw)
	b.chapter = domain.CanonChapter{
		ProjectID: projectID, ChapterIndex: ch.Index, ChapterSHA256: hex.EncodeToString(h[:]), Storyboarder: storyboarder,
	}
	if b.chapter, err = b.loadedLog.Resume(b.chapter, b.loaded); err != nil {
		return fmt.Errorf("-bible %s: %w", b.path, err)
	}
	return nil
}

// request makes the run extend the canon.
func (b *sharedBible) request(req *app.MangaRequest) {
	canon := b.chapter.CanonFor(b.loaded)
	req.Canon, req.CanonStart = &canon, b.chapter.Start
}

// explain adds to the error of a run what to do if the chapter, drawn again
// from where it started, mixed up its characters with those the canon got
// since. The next run then starts from the canon as it is.
func (b *sharedBible) explain(ctx context.Context, runErr error) error {
	if !errors.Is(runErr, domain.ErrMixedCast) {
		return runErr
	}
	err := b.locked(ctx, func() error {
		log, err := b.log()
		if err != nil {
			return err
		}
		return b.writeLog(log.Forget(b.chapter))
	})
	if err != nil {
		return errors.Join(runErr, err)
	}
	return fmt.Errorf("%w; repeat the command to start from what is in -bible %s now", runErr, b.path)
}

// save extends the canon with the bible of the finished chapter. The file is
// read again first: the author or another chapter may have changed it while
// this one was drawn.
func (b *sharedBible) save(ctx context.Context, made domain.CharacterBible) error {
	err := b.locked(ctx, func() error { return b.extend(made) })
	if errors.Is(err, domain.ErrMixedCast) {
		return b.explain(ctx, err)
	}
	return err
}

func (b *sharedBible) extend(made domain.CharacterBible) error {
	current, err := b.files.load(b.path)
	if err != nil {
		return fmt.Errorf("the chapter is drawn, but the bible was changed during the run and is left alone; "+
			"fix it and repeat the command: %w", err)
	}
	log, err := b.log()
	if err != nil {
		return err
	}
	canon, log, err := log.Extend(b.chapter, b.loaded, current, made)
	if err != nil {
		return fmt.Errorf("the chapter is drawn, but -bible %s is left alone: %w", b.path, err)
	}
	// The log goes last: if it is not written, the canon looks changed by
	// hand, and the next run starts from it as it is.
	if err := b.files.writeJSON(b.path, canon); err != nil {
		return fmt.Errorf("write -bible %s: %w", b.path, err)
	}
	return b.writeLog(log)
}

// locked runs change while no other run of rm2v changes the bible. The lock is
// a file next to it, made with O_EXCL. A killed run may leave it behind; it is
// never removed on a guess, the error says how to go on.
func (b *sharedBible) locked(ctx context.Context, change func() error) (err error) {
	path := b.path + ".lock"
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("lock -bible: %w", err)
	}
	for deadline := time.Now().Add(b.lockWait); ; {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			err = f.Close()
			if err != nil {
				return errors.Join(fmt.Errorf("lock -bible: %w", err), os.Remove(path))
			}
			break
		}
		// Windows denies access to a file that is just being removed.
		if !errors.Is(err, os.ErrExist) && !errors.Is(err, os.ErrPermission) {
			return fmt.Errorf("lock -bible: %w", err)
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("-bible %s is not updated, another run seems to be writing it; "+
				"if there is none, delete %s, then repeat the command: %w", b.path, path, err)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for the lock of -bible %s: %w", b.path, ctx.Err())
		case <-time.After(20 * time.Millisecond):
		}
	}
	defer func() {
		if rmErr := os.Remove(path); rmErr != nil {
			err = errors.Join(err, fmt.Errorf("unlock -bible, delete the file by hand: %w", rmErr))
		}
	}()
	return change()
}

func (b *sharedBible) writeLog(log domain.CanonLog) error {
	if err := b.files.writeJSON(b.logPath, log); err != nil {
		return fmt.Errorf("write the log of -bible %s: %w", b.path, err)
	}
	return nil
}

func (b *sharedBible) log() (domain.CanonLog, error) {
	raw, err := b.files.read(b.logPath)
	if errors.Is(err, os.ErrNotExist) {
		return domain.CanonLog{}, nil
	}
	if err != nil {
		return domain.CanonLog{}, fmt.Errorf("read the log of -bible: %w", err)
	}
	var log domain.CanonLog
	if err := json.Unmarshal(raw, &log); err != nil {
		return domain.CanonLog{}, fmt.Errorf("the log of -bible %s is damaged, delete it to go on without it: %w", b.logPath, err)
	}
	return log, nil
}

func (f bibleFiles) load(path string) (domain.CharacterBible, error) {
	raw, err := f.read(path)
	if errors.Is(err, os.ErrNotExist) {
		return domain.CharacterBible{}, nil
	}
	if err != nil {
		return domain.CharacterBible{}, fmt.Errorf("read -bible: %w", err)
	}
	b, err := domain.ParseCharacterBible(raw)
	if err != nil {
		return domain.CharacterBible{}, fmt.Errorf("-bible %s: %w", path, err)
	}
	return b, nil
}

func (f bibleFiles) writeJSON(path string, v any) error {
	var buf bytes.Buffer
	if err := writeJSON(&buf, v); err != nil {
		return err
	}
	return f.write(path, buf.Bytes())
}
