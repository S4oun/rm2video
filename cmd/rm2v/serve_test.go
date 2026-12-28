package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"rm2video/internal/app"
	"rm2video/internal/domain"
)

func TestOriginList(t *testing.T) {
	var l originList
	for _, v := range []string{"http://localhost:3000", "https://a.example, http://[::1]:5173"} {
		if err := l.Set(v); err != nil {
			t.Errorf("%q: %v", v, err)
		}
	}
	if want := []string{"http://localhost:3000", "https://a.example", "http://[::1]:5173"}; !slices.Equal(l, want) {
		t.Errorf("got %v", l)
	}
	for _, v := range []string{"", "*", "http://*", "http://*.a.example", "localhost:3000", "http://a/", "http://a/x", "http://A", "null", "ftp://a", "http://u@a", "http://a?x"} {
		if err := l.Set(v); err == nil {
			t.Errorf("%q is accepted", v)
		}
	}
}

func TestServeRefusesBadFlags(t *testing.T) {
	out := t.TempDir()
	t.Setenv("ANTHROPIC_API_KEY", "")
	for _, args := range [][]string{
		{"x"}, {"-workers", "0"}, {"-max-upload", "0"}, {"-max-upload", "9999"}, {"-shutdown-timeout", "0s"}, {"-addr", "nowhere"},
		{"-image", "x"}, {"-composer", "x"}, {"-storyboarder", "x"}, {"-storyboarder", "anthropic"}, {"-comfyui-dual"}, {"-claude-bin", "claude"}, {"-claude-timeout", "5m"}, {"-storyboarder", "claude-cli", "-claude-timeout", "0s"}, {"-storyboarder", "claude-cli", "-claude-timeout", "-1s"}, {"-storyboarder", "claude-cli", "-claude-bin", "rm2v-none"}, {"-refcrop-bin", "rm2v-none"}, {"-layout", "webtoon"}, {"-log-level", "x"},
	} {
		if err := dispatch(context.Background(), append([]string{"serve", "-out", out, "-addr", "127.0.0.1:0"}, args...), io.Discard); err == nil {
			t.Errorf("%v is accepted", args)
		}
	}
}

// startServe runs the command and returns its address and a function that
// stops it as a signal would, and gives its error.
func startServe(t *testing.T, args ...string) (url string, stop func() error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	pr, pw := io.Pipe()
	done := make(chan error, 1)
	go func() {
		err := dispatch(ctx, append([]string{"serve", "-addr", "127.0.0.1:0"}, args...), pw)
		_ = pw.CloseWithError(err)
		done <- err
	}()
	line, err := bufio.NewReader(pr).ReadBytes('\n')
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	var started struct{ Listening string }
	if err := json.Unmarshal(line, &started); err != nil {
		cancel()
		t.Fatal(err)
	}
	stopped := false
	stop = func() error {
		if stopped {
			return nil
		}
		stopped = true
		cancel()
		return <-done
	}
	t.Cleanup(func() { _ = stop() })
	return started.Listening, stop
}

func TestServe(t *testing.T) {
	out := filepath.Join(t.TempDir(), "out")
	url, stop := startServe(t, "-out", out)
	send := func(method, path, contentType, body string, v any) {
		t.Helper()
		req, err := http.NewRequestWithContext(context.Background(), method, url+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", contentType)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(res.Body)
		if closeErr := res.Body.Close(); err != nil || closeErr != nil {
			t.Fatal(err, closeErr)
		}
		if res.StatusCode >= 300 {
			t.Fatalf("%s %s: %d %s", method, path, res.StatusCode, raw)
		}
		if err := json.Unmarshal(raw, v); err != nil {
			t.Fatal(err)
		}
	}
	const chapters = "/api/v1/projects/demo/chapters"
	var (
		project domain.WebProject
		ch      domain.WebChapter
		job     domain.Job
	)
	send(http.MethodPost, "/api/v1/projects", "application/json", `{"id":"demo","title":"Книга","rights":"own"}`, &project)
	send(http.MethodPost, chapters+"?filename=a.txt", "text/plain", demoText, &ch)
	send(http.MethodPost, chapters+"/ch001/generate", "application/json", `{}`, &job)
	for deadline := time.Now().Add(time.Minute); !job.Status.Final() && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		send(http.MethodGet, "/api/v1/jobs/"+job.ID, "", "", &job)
	}
	if job.Status != domain.JobSucceeded {
		t.Fatalf("job %+v, %+v", job, job.Error)
	}
	http.DefaultClient.CloseIdleConnections()
	if err := stop(); err != nil {
		t.Errorf("stopped with %v", err)
	}
	if conn, err := net.DialTimeout("tcp", strings.TrimPrefix(url, "http://"), time.Second); err == nil {
		_ = conn.Close()
		t.Error("the port is still open")
	}
	// The files are those of the CLI: it can go on with them.
	args := []string{"manga", "regen", "-out", out, "-project", "demo", "-panel", "1"}
	if err := dispatch(context.Background(), args, io.Discard); err != nil {
		t.Error(err)
	}
}

// The fake is always offered; a paid storyboarder only if a flag named it, and
// never because of a key in the environment.
func TestServeStoryboarders(t *testing.T) {
	self := playedTools(t, "ok")
	t.Setenv("ANTHROPIC_API_KEY", "test-key")
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"default", nil, `{"storyboarder":"fake","storyboarders":["fake"]}`},
		{"fake", []string{"-storyboarder", "fake"}, `{"storyboarder":"fake","storyboarders":["fake"]}`},
		{"claude-cli", []string{"-storyboarder", "claude-cli", "-claude-bin", self, "-claude-timeout", "45m"}, `{"storyboarder":"claude-cli","storyboarders":["claude-cli","fake"]}`},
		{"anthropic", []string{"-storyboarder", "anthropic"}, `{"storyboarder":"anthropic","storyboarders":["anthropic","fake"]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			url, stop := startServe(t, append([]string{"-out", filepath.Join(t.TempDir(), "out"), "-refcrop-bin", "off"}, tc.args...)...)
			req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, url+"/api/v1/config", nil)
			if err != nil {
				t.Fatal(err)
			}
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := io.ReadAll(res.Body)
			if closeErr := res.Body.Close(); err != nil || closeErr != nil || res.StatusCode != http.StatusOK || strings.TrimSpace(string(raw)) != tc.want {
				t.Errorf("%d %s, %v, %v", res.StatusCode, raw, err, closeErr)
			}
			http.DefaultClient.CloseIdleConnections()
			if err := stop(); err != nil {
				t.Error(err)
			}
		})
	}
}

// A job that runs when the server stops is canceled and says so after the
// next start.
func TestStopServingCancelsJobs(t *testing.T) {
	out := t.TempDir()
	a := newTestAPI(t, out)
	project := a.project("demo")
	one, two := a.upload(project, demoText), a.upload(project, demoText)
	a.images.hold.Store(true)
	running := decode[domain.Job](t, a.post(one+"/generate", ""), http.StatusAccepted)
	waiting := decode[domain.Job](t, a.post(two+"/generate", ""), http.StatusAccepted)
	wantError(t, "second job of the chapter", a.post(one+"/generate", ""), http.StatusConflict, app.CodeJobActive)
	for deadline := time.Now().Add(time.Minute); a.images.panels.Load() == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the job did not start")
		}
	}
	srv := &http.Server{Handler: a.h, ReadHeaderTimeout: time.Second}
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()
	if err := stopServing(context.Background(), srv, a.svc, time.Minute); err != nil {
		t.Fatal(err)
	}
	<-served
	wantError(t, "after the stop", a.post(one+"/generate", ""), http.StatusServiceUnavailable, app.CodeStopping)

	next := newTestAPI(t, out)
	for _, id := range []string{running.ID, waiting.ID} {
		job := decode[domain.Job](t, next.get("/api/v1/jobs/"+id), http.StatusOK)
		if job.Status != domain.JobCanceled || job.Error == nil || job.FinishedAt.IsZero() || (job.RunID != "") != (id == running.ID) {
			t.Errorf("job %+v", job)
		}
	}
	next.succeed(next.post(one+"/generate", ""))
}
