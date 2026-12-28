package claudecli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"rm2video/internal/adapters/anthropic"
	"rm2video/internal/adapters/logkit/logtest"
	"rm2video/internal/adapters/prockit"
	"rm2video/internal/domain"
	"rm2video/internal/ports"
)

// The test binary plays claude: RM2V_FAKE_CLAUDE is a directory with the
// answers and gets what each run was given.
const fakeEnv = "RM2V_FAKE_CLAUDE"

func TestMain(m *testing.M) {
	if dir := os.Getenv(fakeEnv); dir != "" {
		os.Exit(playClaude(dir))
	}
	os.Exit(m.Run())
}

// script is what the fake prints and how it ends.
type script struct {
	Stdout, Stderr string
	Exit           int
	Hang           bool
}

// received is one run as the fake saw it.
type received struct {
	Args       []string
	Stdin      string
	System     string // content of --system-prompt-file
	Dir        string
	DirEntries []string
	Env        []string
}

func playClaude(dir string) int {
	fail := func(err error) int {
		fmt.Fprintln(os.Stderr, "fake claude:", err)
		return 99
	}
	name := "auth.json"
	if len(os.Args) < 2 || os.Args[1] != "auth" {
		in, err := io.ReadAll(os.Stdin)
		if err != nil {
			return fail(err)
		}
		got := received{Args: os.Args[1:], Stdin: string(in), Env: os.Environ()}
		if i := slices.Index(got.Args, "--system-prompt-file"); i >= 0 {
			raw, err := os.ReadFile(got.Args[i+1])
			if err != nil {
				return fail(err)
			}
			got.System = string(raw)
		}
		if got.Dir, err = os.Getwd(); err != nil {
			return fail(err)
		}
		entries, err := os.ReadDir(".")
		if err != nil {
			return fail(err)
		}
		for _, e := range entries {
			got.DirEntries = append(got.DirEntries, e.Name())
		}
		n := 1
		for ; ; n++ {
			if _, err := os.Stat(filepath.Join(dir, "got-"+strconv.Itoa(n)+".json")); err != nil {
				break
			}
		}
		raw, err := json.Marshal(got)
		if err != nil {
			return fail(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "got-"+strconv.Itoa(n)+".json"), raw, 0o600); err != nil {
			return fail(err)
		}
		name = "answer-" + strconv.Itoa(n) + ".json"
	}
	raw, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return fail(err)
	}
	var s script
	if err := json.Unmarshal(raw, &s); err != nil {
		return fail(err)
	}
	if s.Hang {
		time.Sleep(time.Minute)
	}
	fmt.Print(s.Stdout)
	fmt.Fprint(os.Stderr, s.Stderr)
	return s.Exit
}

const signedIn = `{"loggedIn":true,"authMethod":"claude.ai","apiProvider":"firstParty","email":"someone@example.com"}`

// fakeClaude prepares the answers and returns their directory.
func fakeClaude(t *testing.T, auth script, answers ...script) string {
	t.Helper()
	dir := t.TempDir()
	put(t, dir, "auth.json", auth)
	for i, a := range answers {
		put(t, dir, "answer-"+strconv.Itoa(i+1)+".json", a)
	}
	t.Setenv(fakeEnv, dir)
	return dir
}

// put writes one file of the fake. A new auth.json is a switched account.
func put(t *testing.T, dir, name string, s script) {
	t.Helper()
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func self(t *testing.T) string {
	t.Helper()
	path, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func newBoard(t *testing.T, cfg Config, answers ...script) (*Storyboarder, string) {
	t.Helper()
	dir := fakeClaude(t, script{Stdout: signedIn}, answers...)
	cfg.Bin = self(t)
	s, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	return s, dir
}

func runs(t *testing.T, dir string) []received {
	t.Helper()
	var out []received
	for n := 1; ; n++ {
		raw, err := os.ReadFile(filepath.Join(dir, "got-"+strconv.Itoa(n)+".json"))
		if errors.Is(err, os.ErrNotExist) {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		var r received
		if err := json.Unmarshal(raw, &r); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
}

// structured is a reply with a structured answer.
func structured(answer string) script {
	return script{Stdout: `{"type":"result","subtype":"success","is_error":false,"stop_reason":"tool_use","total_cost_usd":0.42,` +
		`"result":"ignored","structured_output":` + answer + `,"usage":{"input_tokens":10,"output_tokens":20}}` + "\n"}
}

func plain(t *testing.T, result, more string) script {
	t.Helper()
	raw, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	return script{Stdout: `{"type":"result","subtype":"success","result":` + string(raw) + more + `}`}
}

const (
	line    = "Я открыл дверь и увидел Рена"
	charsOK = `{"characters":[{"id":"char-1","name":"Рен","fixed_traits":{"hair":"silver hair"}}]}`
	// charsBad has an unknown field and no traits.
	charsBad = `{"characters":[{"id":"char-1","name":"МАРКЕР","МАРКЕР":17}]}`
	layoutOK = `{"chapter_id":"x","pages":[{"page_number":1,"layout_template":"1-splash","reading_dir":"ltr","style":"bw_manga","panels":[` +
		`{"panel_id":"p1","page_number":1,"layout_template":"1-splash","aspect_slot":"hero","shot_type":"MS",` +
		`"characters":[{"id":"char-1","slot":"left"}],"action":"a boy opens the door","balloons":[],"sfx":[],"continuity_anchor":"night"}]}]}`
)

func charsRequest() ports.CharacterBibleRequest {
	return ports.CharacterBibleRequest{Chapter: domain.Chapter{ID: "ch1", Index: 1, Text: line}}
}

func layoutRequest() ports.LayoutRequest {
	return ports.LayoutRequest{
		Chapter: domain.Chapter{ID: "ch1", Index: 1, Text: line}, ReadingDir: domain.ReadRTL, Style: domain.StyleBWManga,
		Bible: domain.CharacterBible{Characters: []domain.MangaCharacter{{ID: "char-1", Name: "Рен"}}},
	}
}

func TestExtractCharacterBible(t *testing.T) {
	tests := []struct {
		name     string
		answers  []script
		feedback string // in the second run; empty means there is one run
	}{
		{"structured output", []script{structured(charsOK)}, ""},
		{"text", []script{plain(t, charsOK, "")}, ""},
		{"text in a code fence", []script{plain(t, "```json\n"+charsOK+"\n```", `,"structured_output":null`)}, ""},
		{"a notice before the reply", []script{{Stdout: "[claude-code:notice] {\"type\":\"x\"}\n" + structured(charsOK).Stdout}}, ""},
		{"breaks the contract", []script{structured(charsBad), structured(charsOK)}, `missing required property "fixed_traits"`},
		{"never matched the schema", []script{{Stdout: `{"type":"result","subtype":"error_max_structured_output_retries","is_error":true}`, Exit: 1},
			structured(charsOK)}, "no JSON document"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s, dir := newBoard(t, Config{}, tc.answers...)
			got, call, err := s.ExtractCharacterBible(context.Background(), charsRequest())
			if err != nil {
				t.Fatal(err)
			}
			want := domain.CharacterBible{Characters: []domain.MangaCharacter{{ID: "char-1", Name: "Рен", FixedTraits: domain.FixedTraits{Hair: "silver hair"}}}}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("got %+v", got)
			}
			// $0, whatever total_cost_usd says the API would have charged.
			var attempts []ports.LLMAttempt
			for i := range tc.answers {
				attempts = append(attempts, ports.LLMAttempt{Rejected: i < len(tc.answers)-1})
			}
			if call.Provider != s.Name() || !reflect.DeepEqual(call.Attempts, attempts) {
				t.Errorf("call %+v", call)
			}
			all := runs(t, dir)
			if len(all) != len(tc.answers) {
				t.Fatalf("%d runs", len(all))
			}
			if tc.feedback != "" && (!strings.Contains(all[1].Stdin, tc.feedback) || !strings.HasPrefix(all[1].Stdin, all[0].Stdin)) {
				t.Errorf("the retry misses the question or %q:\n%s", tc.feedback, all[1].Stdin)
			}
		})
	}
}

// What claude is given decides who pays, what it can read and what leaks.
func TestCommandLine(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "sk-secret")
	t.Setenv("ANTHROPIC_BASE_URL", "http://elsewhere")
	t.Setenv("CLAUDE_CODE_USE_BEDROCK", "1")
	t.Setenv("CLAUDECODE", "1")
	t.Setenv("CLAUDE_CONFIG_DIR", "config")
	otherKeys := []string{"OPENAI_API_KEY", "ELEVENLABS_API_KEY", "GEMINI_API_KEY", "GOOGLE_API_KEY", "XAI_API_KEY", "REPLICATE_API_TOKEN"}
	for _, name := range otherKeys {
		t.Setenv(name, "secret")
	}
	s, dir := newBoard(t, Config{Model: "sonnet"}, structured(layoutOK))
	got, _, err := s.WriteLayout(context.Background(), layoutRequest())
	if err != nil {
		t.Fatal(err)
	}
	if got.ChapterID != "ch1" || got.Pages[0].ReadingDir != domain.ReadRTL {
		t.Errorf("the answer is not prepared: %+v", got)
	}
	r := runs(t, dir)[0]
	value := func(flag string) string {
		i := slices.Index(r.Args, flag)
		if i < 0 || i+1 >= len(r.Args) {
			t.Fatalf("no %s in %q", flag, r.Args)
		}
		return r.Args[i+1]
	}
	for flag, want := range map[string]string{
		"--output-format": "json", "--tools": "", "--setting-sources": "", "--model": "sonnet", "--effort": "medium", "--settings": `{"fastMode":false}`,
	} {
		if got := value(flag); got != want {
			t.Errorf("%s %q, want %q", flag, got, want)
		}
	}
	for _, flag := range []string{"--print", "--no-session-persistence", "--disable-slash-commands", "--strict-mcp-config", "--restricted"} {
		if !slices.Contains(r.Args, flag) {
			t.Errorf("no %s", flag)
		}
	}
	if slices.Contains(r.Args, "--bare") {
		t.Error("--bare ignores the subscription")
	}
	var schema map[string]any
	if err := json.Unmarshal([]byte(value("--json-schema")), &schema); err != nil || schema["$schema"] != nil || schema["$id"] != nil || schema["$defs"] == nil {
		t.Errorf("schema %v, %v", schema, err)
	}
	if !strings.Contains(r.Stdin, line) || strings.Contains(strings.Join(r.Args, " ")+r.System, line) {
		t.Error("the chapter belongs in stdin only")
	}
	if !strings.Contains(r.System, "storyboard artist") {
		t.Errorf("system prompt %q", r.System)
	}
	if !slices.Equal(r.DirEntries, []string{"system.txt"}) {
		t.Errorf("claude runs next to %q", r.DirEntries)
	}
	if _, err := os.Stat(r.Dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("%s is left behind: %v", r.Dir, err)
	}
	env := strings.Join(r.Env, "\n")
	for _, name := range append(otherKeys, "ANTHROPIC_API_KEY", "ANTHROPIC_BASE_URL", "CLAUDE_CODE_USE_BEDROCK", "CLAUDECODE") {
		if strings.Contains(env, name+"=") {
			t.Errorf("%s reached claude", name)
		}
	}
	if !strings.Contains(env, "CLAUDE_CONFIG_DIR=config") || !strings.Contains(strings.ToUpper(env), "PATH=") {
		t.Error("claude lost its own configuration or PATH")
	}
}

func TestErrors(t *testing.T) {
	const secret = "МАРКЕР"
	bad := structured(charsBad)
	tests := []struct {
		name     string
		answers  []script
		want     error
		text     string // for the user
		logText  string // what is left of it in the log
		attempts int
	}{
		{"API error", []script{{Stdout: `{"type":"result","subtype":"success","is_error":true,"api_error_status":404,"result":"no such model ` + secret + `"}`, Exit: 1}},
			ErrProvider, "no such model", "claude CLI error: exit code 1, HTTP 404", 0},
		{"no reply", []script{{Stderr: "error: unknown option " + secret, Exit: 1}}, ErrProvider, "unknown option", "claude CLI error: exit code 1", 0},
		{"silent", []script{{}}, ErrProvider, "no output", "exit code 0", 0},
		{"refusal", []script{plain(t, secret, `,"stop_reason":"refusal"`)}, ports.ErrContentPolicy, "", "", 1},
		{"truncated", []script{plain(t, secret, `,"stop_reason":"max_tokens"`)}, anthropic.ErrTruncated, "", "", 1},
		{"never valid", []script{bad, bad, bad}, anthropic.ErrSchema, secret, "after 3 attempts: 2 validation problems", 3},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var rec logtest.Recorder
			s, _ := newBoard(t, Config{Logger: rec.Logger()}, tc.answers...)
			_, call, err := s.ExtractCharacterBible(context.Background(), charsRequest())
			if !errors.Is(err, tc.want) || !strings.Contains(err.Error(), tc.text) {
				t.Fatalf("got %v", err)
			}
			if len(call.Attempts) != tc.attempts || slices.ContainsFunc(call.Attempts, func(a ports.LLMAttempt) bool { return !a.Rejected || a.CostUSD != 0 }) {
				t.Errorf("attempts %+v", call.Attempts)
			}
			logged := ports.LogError(err).Error()
			if !strings.Contains(logged, tc.logText) {
				t.Errorf("logged %q", logged)
			}
			for _, r := range rec.Records("") {
				logged += "\n" + r.String()
			}
			if strings.Contains(logged, secret) || strings.Contains(logged, line) || strings.Contains(logged, "rm2v-claude-") {
				t.Errorf("the log carries text or paths:\n%s", logged)
			}
			if len(rec.Records("provider answered")) != len(tc.answers) {
				t.Errorf("log:\n%s", logged)
			}
		})
	}
}

// claude tells the model the e-mail of the account. Output that repeats it is
// refused at once, and nothing we say about it repeats it again.
func TestAccountEmailIsRefused(t *testing.T) {
	named := func(email string) string { return strings.Replace(charsOK, "silver hair", "hair of "+email, 1) }
	const other = "Second.User@example.com"
	switched := strings.Replace(signedIn, "someone@example.com", other, 1)
	tests := []struct {
		name     string
		auth     string // after New; empty means unchanged
		answer   script
		leaks    bool
		attempts int
	}{
		{"structured output", "", structured(named("someone@example.com")), true, 1},
		{"another case", "", structured(named("SomeOne@Example.COM")), true, 1},
		{"escaped", "", structured(named(`someone\u0040example.com`)), true, 1},
		{"text", "", plain(t, named("SOMEONE@example.com"), ""), true, 1},
		{"text in a code fence, escaped", "", plain(t, "```json\n"+named(`someone\u0040example.com`)+"\n```", ""), true, 1},
		{"an answer that breaks the contract", "", structured(`{"email":"someone@example.com"}`), true, 1},
		{"error of claude", "", script{Stdout: `{"type":"result","is_error":true,"result":"no access for Someone@example.com"}`, Exit: 1}, true, 0},
		{"error output", "", script{Stderr: "no access for someone@example.com", Exit: 1}, true, 0},
		{"account switched after the start", switched, structured(named("second.user@example.com")), true, 1},
		{"the earlier account", switched, structured(named("someone@example.com")), true, 1},
		{"another address", "", structured(named("ren@example.org")), false, 1},
		{"no address", "", structured(charsOK), false, 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var rec logtest.Recorder
			s, dir := newBoard(t, Config{Logger: rec.Logger()}, tc.answer)
			if tc.auth != "" {
				put(t, dir, "auth.json", script{Stdout: tc.auth})
			}
			got, call, err := s.ExtractCharacterBible(context.Background(), charsRequest())
			if errors.Is(err, ErrAccountLeak) != tc.leaks || !tc.leaks && err != nil {
				t.Fatalf("got %v", err)
			}
			if len(call.Attempts) != tc.attempts || len(runs(t, dir)) != 1 {
				t.Errorf("attempts %+v, %d runs", call.Attempts, len(runs(t, dir)))
			}
			if !tc.leaks {
				return
			}
			if len(got.Characters) != 0 {
				t.Errorf("the answer is returned: %d characters", len(got.Characters))
			}
			said := err.Error() + "\n" + ports.LogError(err).Error()
			for _, r := range rec.Records("") {
				said += "\n" + r.String()
			}
			for _, secret := range []string{"someone", "second.user", "example.com", "hair of", "no access"} {
				if strings.Contains(strings.ToLower(said), secret) {
					t.Errorf("%q is in the error or the log:\n%s", secret, said)
				}
			}
		})
	}
}

// rm2v serve outlives a sign-in: a switch to an API key must not be billed.
func TestLoginIsCheckedBeforeEachCall(t *testing.T) {
	s, dir := newBoard(t, Config{}, structured(layoutOK))
	put(t, dir, "auth.json", script{Stdout: `{"loggedIn":true,"authMethod":"api_key","apiProvider":"firstParty"}`})
	_, call, err := s.WriteLayout(context.Background(), layoutRequest())
	if !errors.Is(err, ErrNoSubscription) || len(call.Attempts) != 0 || len(runs(t, dir)) != 0 {
		t.Fatalf("API key: got %v, %+v, %d runs", err, call, len(runs(t, dir)))
	}
	put(t, dir, "auth.json", script{Stdout: signedIn})
	if _, _, err := s.WriteLayout(context.Background(), layoutRequest()); err != nil {
		t.Errorf("signed in again: %v", err)
	}
}

func TestStops(t *testing.T) {
	t.Run("before the start", func(t *testing.T) {
		s, dir := newBoard(t, Config{})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, call, err := s.WriteLayout(ctx, layoutRequest())
		if !errors.Is(err, context.Canceled) || len(call.Attempts) != 0 || len(runs(t, dir)) != 0 {
			t.Errorf("got %v, %+v", err, call)
		}
	})
	t.Run("canceled", func(t *testing.T) {
		s, _ := newBoard(t, Config{}, script{Hang: true})
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		if _, _, err := s.WriteLayout(ctx, layoutRequest()); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrProvider) {
			t.Errorf("got %v", err)
		}
	})
	t.Run("no answer in time", func(t *testing.T) {
		s, _ := newBoard(t, Config{Timeout: 300 * time.Millisecond}, script{Hang: true})
		if _, _, err := s.WriteLayout(context.Background(), layoutRequest()); !errors.Is(err, ErrProvider) || !strings.Contains(err.Error(), "no answer in 300ms") {
			t.Errorf("got %v", err)
		}
	})
}

func TestNew(t *testing.T) {
	tests := []struct {
		name string
		auth script
		want error
		text string
	}{
		{"subscription", script{Stdout: signedIn}, nil, ""},
		{"token of a subscription", script{Stdout: `{"loggedIn":true,"authMethod":"oauth_token","apiProvider":"firstParty"}`}, nil, ""},
		{"signed out", script{Stdout: `{"loggedIn":false,"authMethod":"none","apiProvider":"firstParty"}`, Exit: 1}, ErrNoSubscription, "claude auth login"},
		{"API key", script{Stdout: `{"loggedIn":true,"authMethod":"api_key","apiProvider":"firstParty","email":"someone@example.com"}`}, ErrNoSubscription, `"api_key"`},
		{"another provider", script{Stdout: `{"loggedIn":true,"authMethod":"claude.ai","apiProvider":"bedrock"}`}, ErrNoSubscription, `"bedrock"`},
		{"old version", script{Stdout: "someone@example.com", Exit: 1}, nil, "update Claude Code"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fakeClaude(t, tc.auth)
			s, err := New(context.Background(), Config{Bin: self(t)})
			if tc.text == "" {
				if err != nil || s == nil {
					t.Errorf("got %v", err)
				}
				return
			}
			if err == nil || tc.want != nil && !errors.Is(err, tc.want) || !strings.Contains(err.Error(), tc.text) || strings.Contains(err.Error(), "example.com") {
				t.Errorf("got %v", err)
			}
		})
	}
	if _, err := New(context.Background(), Config{Bin: "rm2v-no-such-claude"}); !errors.Is(err, exec.ErrNotFound) {
		t.Errorf("missing program: %v", err)
	}
}

// Local paths have the name of the user in them. The log keeps the reason only,
// the user sees both.
func TestPathsStayOutOfTheLog(t *testing.T) {
	const user = "someone"
	reason := errors.New("access is denied")
	broken := func(context.Context, prockit.Cmd) (prockit.Result, error) {
		return prockit.Result{ExitCode: -1}, &os.PathError{Op: "fork/exec", Path: "Users/" + user + "/claude", Err: reason}
	}
	check := func(t *testing.T, err error, want string) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), user) {
			t.Fatalf("the user is not told the path: %v", err)
		}
		if logged := ports.LogError(err).Error(); strings.Contains(logged, user) || !strings.Contains(logged, want) {
			t.Errorf("logged %q, want %q in it", logged, want)
		}
	}
	t.Run("sign-in check", func(t *testing.T) {
		s, _ := newBoard(t, Config{})
		s.run = broken
		_, _, err := s.WriteLayout(context.Background(), layoutRequest())
		if !errors.Is(err, reason) {
			t.Errorf("got %v", err)
		}
		check(t, err, "claude auth status: access is denied")
	})
	t.Run("answer", func(t *testing.T) {
		s, _ := newBoard(t, Config{})
		s.run = broken
		_, err := s.answer(context.Background(), t.TempDir(), nil, "", 1)
		check(t, err, "run claude: access is denied")
	})
	t.Run("temp dir", func(t *testing.T) {
		s, _ := newBoard(t, Config{})
		none := filepath.Join(t.TempDir(), user)
		s.run = func(context.Context, prockit.Cmd) (prockit.Result, error) {
			// Only after the check: it runs in the temp dir too.
			t.Setenv("TMP", none)
			t.Setenv("TMPDIR", none)
			return prockit.Result{Stdout: signedIn}, nil
		}
		_, _, err := s.WriteLayout(context.Background(), layoutRequest())
		if !errors.Is(err, os.ErrNotExist) {
			t.Errorf("got %v", err)
		}
		check(t, err, "temp dir: ")
	})
}

func TestTimeout(t *testing.T) {
	for given, want := range map[time.Duration]time.Duration{0: DefaultTimeout, 45 * time.Minute: 45 * time.Minute} {
		if s, _ := newBoard(t, Config{Timeout: given}); s.timeout != want {
			t.Errorf("%s: got %s, want %s", given, s.timeout, want)
		}
	}
	fakeClaude(t, script{Stdout: signedIn})
	if s, err := New(context.Background(), Config{Bin: self(t), Timeout: -time.Second}); err == nil || s != nil || !strings.Contains(err.Error(), "timeout -1s") {
		t.Errorf("negative: %v, %v", s, err)
	}
}

func TestNameAndEstimates(t *testing.T) {
	s, _ := newBoard(t, Config{})
	named, _ := newBoard(t, Config{Model: "opus"})
	if !strings.HasPrefix(s.Name(), "claude-cli/default/medium/manga-") || !strings.HasPrefix(named.Name(), "claude-cli/opus/medium/manga-") {
		t.Errorf("names %s, %s", s.Name(), named.Name())
	}
	chars, err := s.EstimateCharacterBible(context.Background(), charsRequest())
	layout, err2 := s.EstimateLayout(context.Background(), layoutRequest())
	if chars != 0 || layout != 0 || err != nil || err2 != nil {
		t.Errorf("estimates %v, %v, %v, %v", chars, layout, err, err2)
	}
	bad := layoutRequest()
	bad.ReadingDir = "up"
	if _, err := s.EstimateLayout(context.Background(), bad); err == nil {
		t.Error("an unknown direction is accepted")
	}
}
