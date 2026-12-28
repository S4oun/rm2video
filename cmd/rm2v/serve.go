package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"rm2video/internal/adapters/fake"
	"rm2video/internal/adapters/fsstore"
	"rm2video/internal/adapters/sysclock"
	"rm2video/internal/app"
	"rm2video/internal/domain"
	"rm2video/internal/ingest"
	"rm2video/internal/ports"
)

const serveUsage = `       rm2v serve [flags]
             offer the manga steps to a web client over HTTP
`

// Limits of one connection. Generation runs in jobs, so no answer waits for
// it: the long ones only carry an upload or an archive over a slow network.
// The write timeout counts from the end of the headers, so it includes the
// upload.
const (
	readHeaderTimeout = 10 * time.Second
	readTimeout       = 5 * time.Minute
	writeTimeout      = 10 * time.Minute
	idleTimeout       = 2 * time.Minute
	maxHeaderBytes    = 64 << 10
)

// maxUploadMiB bounds -max-upload: an upload is held in memory.
const maxUploadMiB = 1024

type serveFlags struct {
	addr            string
	origins         originList
	uploadMiB       int
	workers         int
	shutdownTimeout time.Duration
	manga           mangaFlags
}

// originList is -cors-origin: repeated, or separated by commas.
type originList []string

func (l *originList) String() string { return strings.Join(*l, ",") }

func (l *originList) Set(value string) error {
	for _, o := range strings.Split(value, ",") {
		o = strings.TrimSpace(o)
		u, err := url.Parse(o)
		// What a browser sends: a scheme and a host, no "*" and no path.
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || o != u.Scheme+"://"+u.Host ||
			o != strings.ToLower(o) || strings.Contains(o, "*") {
			return errors.New("want an origin like http://localhost:3000, in lower case and without a path")
		}
		*l = append(*l, o)
	}
	return nil
}

func (f *serveFlags) register(fs *flag.FlagSet) {
	fs.StringVar(&f.addr, "addr", "127.0.0.1:8080", "address to listen on; there is no authentication, so keep it on this computer")
	fs.StringVar(&f.manga.out, "out", "out", "directory of the assets and projects, the same as of the other commands")
	fs.Var(&f.origins, "cors-origin", "origin of a web page that may use the API, e.g. http://localhost:3000; repeat it or separate with commas (default: none)")
	fs.IntVar(&f.uploadMiB, "max-upload", 64, "largest upload in MiB")
	fs.IntVar(&f.workers, "workers", 1, "jobs that run at the same time, each of another project; keep 1 for one GPU")
	fs.DurationVar(&f.shutdownTimeout, "shutdown-timeout", 15*time.Second, "how long to wait on exit for open requests, and then for canceled jobs")
	fs.StringVar(&f.manga.style, "style", "", "words added to the style prompt of a request that has no style, and of chapters drawn by rm2v manga")
	f.manga.registerProviders(fs)
}

func (f *serveFlags) check() error {
	if f.uploadMiB < 1 || f.uploadMiB > maxUploadMiB {
		return fmt.Errorf("-max-upload %d: want 1 to %d", f.uploadMiB, maxUploadMiB)
	}
	if f.workers < 1 {
		return fmt.Errorf("-workers %d: want 1 or more", f.workers)
	}
	if f.shutdownTimeout <= 0 {
		return fmt.Errorf("-shutdown-timeout %s: want more than 0", f.shutdownTimeout)
	}
	return f.manga.checkDual()
}

// serve runs the web service until SIGINT or SIGTERM
// (docs/adr/0021-http-api-serve.md). stdout gets one line of JSON with the
// address once it takes requests.
func serve(ctx context.Context, args []string, stdout io.Writer) error {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	fs := flag.NewFlagSet("rm2v serve", flag.ExitOnError)
	var f serveFlags
	f.register(fs)
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("parse flags: %w", err)
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	if err := f.check(); err != nil {
		return err
	}
	replace, err := storePaths(f.manga.out)
	if err != nil {
		return err
	}
	log, err := newLoggerWith(*f.manga.logLevel, os.Stderr, replace)
	if err != nil {
		return err
	}
	svc, err := f.service(ctx, fs, log)
	if err != nil {
		return err
	}
	// The port comes first: if another process serves this directory, its jobs
	// must not be taken for leftovers.
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", f.addr)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	loopback := isLoopback(ln.Addr())
	if !loopback {
		fmt.Fprintf(os.Stderr, "rm2v: %s can be reached from other computers and there is no authentication: anybody there can read the projects and spend money\n", ln.Addr())
	}
	if f.manga.storyboarder == "anthropic" {
		fmt.Fprintf(os.Stderr, "rm2v: a generate request without max_usd is limited to $%.2f, which may pay for the character bible and stop before the pages; 5 is usually enough\n", app.DefaultMaxUSD)
	}
	if err := svc.Start(ctx); err != nil {
		return errors.Join(fmt.Errorf("start the jobs: %w", err), ln.Close())
	}
	srv := &http.Server{
		Handler: newAPI(svc, apiConfig{
			maxUpload: int64(f.uploadMiB) << 20, origins: f.origins, loopback: loopback, style: f.manga.style, log: log,
		}),
		ReadHeaderTimeout: readHeaderTimeout, ReadTimeout: readTimeout, WriteTimeout: writeTimeout, IdleTimeout: idleTimeout,
		MaxHeaderBytes: maxHeaderBytes,
		ErrorLog:       slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()
	if err := json.NewEncoder(stdout).Encode(map[string]string{"listening": "http://" + ln.Addr().String()}); err != nil {
		err = fmt.Errorf("write the address: %w", err)
		return errors.Join(err, stopServing(ctx, srv, svc, f.shutdownTimeout))
	}

	select {
	case err = <-served: // it never returns nil
		err = fmt.Errorf("serve: %w", err)
	case <-ctx.Done():
		fmt.Fprintln(os.Stderr, "rm2v: stopping")
		err = nil
	}
	return errors.Join(err, stopServing(ctx, srv, svc, f.shutdownTimeout))
}

// stopServing first lets open requests end, then stops the jobs. ctx is
// canceled already.
func stopServing(ctx context.Context, srv *http.Server, svc *app.MangaService, timeout time.Duration) error {
	ctx = context.WithoutCancel(ctx)
	var errs []error
	step := func(name string, stop func(context.Context) error) {
		ctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		if err := stop(ctx); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
		}
	}
	step("close connections", func(ctx context.Context) error {
		if err := srv.Shutdown(ctx); err != nil {
			return errors.Join(err, srv.Close())
		}
		return nil
	})
	step("stop jobs", svc.Shutdown)
	return errors.Join(errs...)
}

func isLoopback(addr net.Addr) bool {
	tcp, ok := addr.(*net.TCPAddr)
	return ok && tcp.IP.IsLoopback()
}

// service wires the chosen providers. They are built once, so a wrong flag is
// an error at the start and not of the first job.
func (f *serveFlags) service(ctx context.Context, fs *flag.FlagSet, log *slog.Logger) (*app.MangaService, error) {
	board, err := f.manga.buildStoryboarder(ctx, fs, log)
	if err != nil {
		return nil, err
	}
	// The fake costs nothing, so a request may always choose it. A paid one is
	// there only if the command line named it.
	boards, names := map[string]ports.MangaStoryboarder{f.manga.storyboarder: board}, []string{f.manga.storyboarder}
	if f.manga.storyboarder != fakeBoard {
		boards[fakeBoard], names = fake.Storyboarder{}, append(names, fakeBoard)
	}
	images, err := f.manga.images.build(log)
	if err != nil {
		return nil, err
	}
	composers := map[domain.MangaStyle]ports.PageComposer{}
	for _, kind := range []domain.MangaStyle{domain.StyleBWManga, domain.StyleColorWebtoon} {
		if composers[kind], err = f.manga.pages.build(ctx, fs, kind, log); err != nil {
			return nil, err
		}
	}
	cropper, err := f.manga.buildRefCropper(ctx, log)
	if err != nil {
		return nil, err
	}
	store, err := fsstore.New(f.manga.out)
	if err != nil {
		return nil, fmt.Errorf("open store: %w", err)
	}
	return newService(store, f.manga.out, log, func(s domain.MangaSettings, storyboarder string, maxUSD float64) (*app.Pipeline, error) {
		board, ok := boards[storyboarder]
		if !ok {
			return nil, unknownStoryboarder(storyboarder)
		}
		p := mangaPipeline(store, images, composers[s.MangaStyle], log, s.Style, maxUSD)
		p.Storyboarder, p.RefCropper = board, cropper
		return p, nil
	}, names, f.manga.style, f.workers), nil
}

func newService(
	store *fsstore.Store, out string, log *slog.Logger,
	pipeline func(domain.MangaSettings, string, float64) (*app.Pipeline, error), storyboarders []string, style string, workers int,
) *app.MangaService {
	return &app.MangaService{
		Projects: store, JobStore: store, Manga: store, Runs: store, Clock: sysclock.Clock{}, Logger: log,
		Parse:         parseChapter,
		NewPipeline:   pipeline,
		Storyboarders: storyboarders,
		OpenCanon: func(ctx context.Context, projectID string, ch domain.Chapter, storyboarder string) (app.Canon, error) {
			return openProjectCanon(ctx, store, out, projectID, ch, storyboarder)
		},
		CanonLog: func(_ context.Context, projectID string) (domain.CanonLog, error) {
			path, err := store.BiblePath(projectID)
			if err != nil {
				return domain.CanonLog{}, fmt.Errorf("character bible: %w", err)
			}
			return readCanonLog(path, out, bibleFiles{read: store.ReadFile, write: store.WriteFile})
		},
		Export: func(ctx context.Context, proj domain.Project, res app.MangaResult) error {
			_, err := writeManga(ctx, store, proj, res)
			return err
		},
		DefaultStyle: style,
		Workers:      workers,
	}
}

// parseChapter is app.ParseChapter over package ingest.
func parseChapter(format domain.SourceFormat, data []byte, chapter int) (domain.Chapter, []domain.Illustration, error) {
	doc, err := ingest.ParseFile("source", "source."+string(format), data)
	if err != nil {
		return domain.Chapter{}, nil, fmt.Errorf("read source: %w", err)
	}
	if err := chapterDamage(doc, chapter); err != nil {
		return domain.Chapter{}, nil, err
	}
	ch, err := domain.Project{Chapters: doc.Chapters}.Chapter(chapter)
	if err != nil {
		return domain.Chapter{}, nil, fmt.Errorf("read source: %w", err)
	}
	return ch, doc.Illustrations, nil
}

// projectCanon is app.Canon over the files of -bible.
type projectCanon struct{ bible *sharedBible }

func (c projectCanon) Request(req *app.MangaRequest) { c.bible.request(req) }

func (c projectCanon) Save(ctx context.Context, made domain.CharacterBible) error {
	return c.bible.save(ctx, made)
}

func (c projectCanon) Explain(ctx context.Context, runErr error) error {
	return c.bible.explain(ctx, runErr)
}

// openProjectCanon opens the bible of a project as rm2v manga would open it
// with -bible. In a project of the CLI, which has none, it begins with the
// characters of the closest earlier chapter. Not with those of ch itself, as in
// Pipeline.RunManga: a repeated chapter must ask the same question to find its
// answer in the cache.
func openProjectCanon(
	ctx context.Context, store *fsstore.Store, out, projectID string, ch domain.Chapter, storyboarder string,
) (app.Canon, error) {
	path, err := store.BiblePath(projectID)
	if err != nil {
		return nil, fmt.Errorf("character bible: %w", err)
	}
	files := bibleFiles{read: store.ReadFile, write: store.WriteFile}
	if _, err := store.ReadFile(path); errors.Is(err, os.ErrNotExist) {
		for i := ch.Index - 1; i >= 0; i-- {
			m, err := store.LoadManga(ctx, projectID, i)
			if errors.Is(err, ports.ErrNotFound) {
				continue
			}
			if err == nil {
				err = files.writeJSON(path, m.Bible)
			}
			if err != nil {
				return nil, fmt.Errorf("begin the character bible: %w", err)
			}
			break
		}
	}
	bible, err := openBibleFiles(path, out, files)
	if err != nil {
		return nil, err
	}
	if err := bible.begin(ch, projectID, storyboarder); err != nil {
		return nil, err
	}
	return projectCanon{bible}, nil
}
