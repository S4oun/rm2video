// Package claudecli implements ports.MangaStoryboarder with the claude program
// (Claude Code) installed on this computer and signed in with a Claude
// subscription. The prompts and the checks of the answers are those of package
// anthropic; only the way to the model differs: one process per answer, no API
// key and no bill per call. See docs/adr/0020-story-to-manga.md.
package claudecli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"rm2video/internal/adapters/anthropic"
	"rm2video/internal/adapters/logkit"
	"rm2video/internal/adapters/prockit"
	"rm2video/internal/domain"
	"rm2video/internal/ports"
)

const (
	// DefaultBin is the program the Claude Code installer puts on PATH.
	DefaultBin = "claude"
	// DefaultTimeout bounds one answer. A long chapter takes minutes.
	DefaultTimeout = 20 * time.Minute

	// effort is set because the default differs between models and settings.
	effort       = "medium"
	maxAttempts  = 3
	probeTimeout = 30 * time.Second
)

var (
	// ErrNoSubscription means claude is not signed in with a subscription. A
	// call would fail or, with an API key, be billed, while the estimate is $0.
	ErrNoSubscription = fmt.Errorf("%w: claude is not signed in with a Claude subscription", ports.ErrNotSignedIn)
	// ErrProvider wraps every failure reported by claude.
	ErrProvider = errors.New("claude CLI error")
	// ErrAccountLeak means claude printed the e-mail of the account. It is
	// not quoted, and neither is the output.
	ErrAccountLeak = fmt.Errorf("%w: claude CLI output leaked account metadata", ports.ErrAnswerWithheld)
)

// Config configures a Storyboarder. Zero values take the defaults.
type Config struct {
	Bin string // a name on PATH or a path; default DefaultBin
	// Model is an alias or a full name for --model. Empty is the default model
	// of the subscription.
	Model string
	// Timeout bounds one answer, not the whole call: that may take several.
	// Default DefaultTimeout; a negative one is an error.
	Timeout time.Duration
	// Logger gets a record per answer; nil means no logging. Prompts, answers
	// and what claude prints are never logged: they carry the author's text.
	Logger *slog.Logger
}

// Storyboarder is a ports.MangaStoryboarder on top of the claude program.
type Storyboarder struct {
	bin     string
	model   string
	prompts *anthropic.MangaPrompts
	run     prockit.Runner
	timeout time.Duration
	log     *slog.Logger
	// emails holds, in lower case, every account e-mail claude auth status has
	// named: the user may switch accounts while another answer is on its way.
	// Never log it or put it in an error.
	emails sync.Map
}

var _ ports.MangaStoryboarder = (*Storyboarder)(nil)

// New finds claude and checks how it is signed in, so a wrong setup is an
// error before a run begins. No model is called.
func New(ctx context.Context, cfg Config) (*Storyboarder, error) {
	if cfg.Timeout < 0 {
		return nil, fmt.Errorf("claude CLI: timeout %s: want more than 0", cfg.Timeout)
	}
	bin := cmp.Or(cfg.Bin, DefaultBin)
	path, err := exec.LookPath(bin)
	if err != nil {
		return nil, fmt.Errorf("claude CLI: %q not found; install Claude Code: %w", bin, err)
	}
	// It runs in another directory, where a relative path means nothing.
	if path, err = filepath.Abs(path); err != nil {
		return nil, fmt.Errorf("claude CLI: %w", err)
	}
	prompts, err := anthropic.NewMangaPrompts()
	if err != nil {
		return nil, err
	}
	s := &Storyboarder{
		bin: path, model: strings.TrimSpace(cfg.Model), prompts: prompts,
		run: prockit.Run, timeout: cmp.Or(cfg.Timeout, DefaultTimeout), log: logkit.OrDiscard(cfg.Logger),
	}
	if err := s.checkLogin(ctx); err != nil {
		return nil, fmt.Errorf("claude CLI: %w", err)
	}
	return s, nil
}

// checkLogin asks claude how it is signed in. The answer has the e-mail of the
// user: it is kept for leaksAccount and goes into no error.
func (s *Storyboarder) checkLogin(parent context.Context) error {
	ctx, cancel := context.WithTimeout(parent, probeTimeout)
	defer cancel()
	res, err := s.run(ctx, prockit.Cmd{Bin: s.bin, Args: []string{"auth", "status"}, Env: environment(os.Environ()), Dir: os.TempDir()})
	if ctx.Err() != nil {
		return fmt.Errorf("claude auth status: %w", ctx.Err())
	}
	if err != nil {
		return withoutPath("claude auth status", err)
	}
	var status struct {
		LoggedIn    bool   `json:"loggedIn"`
		AuthMethod  string `json:"authMethod"`
		APIProvider string `json:"apiProvider"`
		Email       string `json:"email"`
	}
	if err := json.Unmarshal([]byte(res.Stdout), &status); err != nil {
		return fmt.Errorf("claude auth status gave no readable answer, exit code %d; update Claude Code", res.ExitCode)
	}
	if email := strings.ToLower(strings.TrimSpace(status.Email)); email != "" {
		s.emails.Store(email, true)
	}
	subscription := status.AuthMethod == "claude.ai" || status.AuthMethod == "oauth_token" // the latter is from claude setup-token
	switch {
	case !status.LoggedIn:
		return fmt.Errorf("%w: run claude auth login", ErrNoSubscription)
	case !subscription || status.APIProvider != "firstParty":
		return fmt.Errorf("%w: it uses %q of provider %q, which is billed per call; run claude auth login, or use -storyboarder anthropic",
			ErrNoSubscription, status.AuthMethod, status.APIProvider)
	}
	return nil
}

// jsonEscape is a character as JSON may spell it: \u0040 is @.
var jsonEscape = regexp.MustCompile(`\\u[0-9a-fA-F]{4}`)

// leaksAccount tells whether text has the e-mail of the account. claude adds
// the e-mail to the context of the model and has no documented option against
// that, so it could end up in a chapter.
func (s *Storyboarder) leaksAccount(text string) bool {
	text = strings.ToLower(jsonEscape.ReplaceAllStringFunc(text, func(esc string) string {
		code, err := strconv.ParseUint(esc[2:], 16, 16)
		if err != nil {
			return esc
		}
		return string(rune(code))
	}))
	leaked := false
	s.emails.Range(func(email, _ any) bool {
		leaked = strings.Contains(text, email.(string))
		return !leaked
	})
	return leaked
}

// Name identifies the program, the model, the effort and the prompts. Which
// model "default" is only Anthropic knows: when it changes, answers in the
// cache stay.
func (s *Storyboarder) Name() string {
	return "claude-cli/" + cmp.Or(s.model, "default") + "/" + effort + "/" + s.prompts.ID()
}

// EstimateCharacterBible is $0: the subscription covers the call.
func (s *Storyboarder) EstimateCharacterBible(_ context.Context, req ports.CharacterBibleRequest) (float64, error) {
	_, err := s.prompts.CharacterBible(req, nil)
	return 0, err
}

// ExtractCharacterBible returns req.Prev extended with the chapter. The
// result passed the contract schema and domain.CharacterBible.ValidateExtends.
func (s *Storyboarder) ExtractCharacterBible(ctx context.Context, req ports.CharacterBibleRequest) (domain.CharacterBible, ports.LLMCall, error) {
	var out domain.CharacterBible
	p, err := s.prompts.CharacterBible(req, &out)
	if err != nil {
		return domain.CharacterBible{}, ports.LLMCall{}, err
	}
	call, err := s.ask(ctx, p)
	if err != nil {
		return domain.CharacterBible{}, call, err
	}
	return out, call, nil
}

// EstimateLayout is $0: the subscription covers the call.
func (s *Storyboarder) EstimateLayout(_ context.Context, req ports.LayoutRequest) (float64, error) {
	_, err := s.prompts.Layout(req, nil)
	return 0, err
}

// WriteLayout returns the pages of the chapter. As with package anthropic, the
// rules of the linter are left to the pipeline.
func (s *Storyboarder) WriteLayout(ctx context.Context, req ports.LayoutRequest) (domain.MangaChapter, ports.LLMCall, error) {
	var out domain.MangaChapter
	p, err := s.prompts.Layout(req, &out)
	if err != nil {
		return domain.MangaChapter{}, ports.LLMCall{}, err
	}
	call, err := s.ask(ctx, p)
	if err != nil {
		return domain.MangaChapter{}, call, err
	}
	return out, call, nil
}

// ask runs claude until an answer passes the check, at most maxAttempts times.
// Sessions are not saved, so a retry sends the question again together with the
// rejected answer. Every answer is an attempt that cost $0.
func (s *Storyboarder) ask(ctx context.Context, p anthropic.StructuredPrompt) (ports.LLMCall, error) {
	call := ports.LLMCall{Provider: s.Name()}
	fail := func(err error) (ports.LLMCall, error) {
		return call, fmt.Errorf("%s: %s: %w", p.Step, s.Name(), err)
	}
	// Again, not only in New: rm2v serve runs for days, and claude may have
	// been switched to an API key or to another account since.
	if err := s.checkLogin(ctx); err != nil {
		return fail(err)
	}
	schema, err := cliSchema(p.Schema)
	if err != nil {
		return fail(err)
	}
	// An empty directory of its own: claude reads the CLAUDE.md, the settings
	// and the git state of the directory it runs in.
	dir, err := os.MkdirTemp("", "rm2v-claude-")
	if err != nil {
		return fail(withoutPath("temp dir", err))
	}
	defer func() {
		if err := os.RemoveAll(dir); err != nil {
			s.log.LogAttrs(ctx, slog.LevelWarn, "temp dir not removed", slog.String("provider", s.Name()), slog.Any("error", prockit.WithoutPath(err)))
		}
	}()
	systemFile := filepath.Join(dir, "system.txt")
	if err := os.WriteFile(systemFile, []byte(p.System), 0o600); err != nil {
		return fail(withoutPath("write system prompt", err))
	}

	input := p.User
	var problems []string
	for n := 1; n <= maxAttempts; n++ {
		answer, err := s.answer(ctx, dir, s.args(systemFile, schema), input, n)
		if answer.received {
			call.Attempts = append(call.Attempts, ports.LLMAttempt{Rejected: true})
		}
		if err != nil {
			return fail(fmt.Errorf("attempt %d: %w", n, err))
		}
		if problems = p.Check(answer.text); len(problems) == 0 {
			call.Attempts[len(call.Attempts)-1].Rejected = false
			return call, nil
		}
		// Only the count: a problem may quote the answer.
		s.log.LogAttrs(ctx, slog.LevelWarn, "answer failed validation", slog.String("provider", s.Name()),
			slog.Int("attempt", n), slog.Int("problems", len(problems)), slog.Bool("retry", n < maxAttempts))
		input = p.User + "\nYour previous response:\n<response>\n" + answer.text + "\n</response>\n" + anthropic.Feedback(problems)
	}
	return fail(anthropic.RejectedAnswers(maxAttempts, problems))
}

// args is the command line without the author's text: that goes to stdin,
// because Windows limits a command line to 32 KB and other users can see it.
//
// --bare is not used: it ignores the sign-in of the subscription.
func (s *Storyboarder) args(systemFile, schema string) []string {
	args := []string{
		"--print", "--output-format", "json", "--json-schema", schema, "--system-prompt-file", systemFile,
		"--effort", effort, "--settings", `{"fastMode":false}`,
		// No tools, commands, hooks, plugins, MCP servers or saved sessions.
		"--tools", "", "--disable-slash-commands", "--setting-sources", "", "--strict-mcp-config", "--no-session-persistence",
		// Without it claude replaces @path in the prompt with the content of
		// that file, even with no tools: a chapter could read any file.
		"--restricted",
	}
	if s.model != "" {
		args = append(args, "--model", s.model)
	}
	return args
}

// cliSchema prepares a contract schema for --json-schema: claude refuses one
// that names its dialect.
func cliSchema(raw []byte) (string, error) {
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return "", fmt.Errorf("contract schema: %w", err)
	}
	delete(doc, "$schema")
	delete(doc, "$id")
	out, err := json.Marshal(doc)
	if err != nil {
		return "", fmt.Errorf("contract schema: %w", err)
	}
	return string(out), nil
}

// environment is env without what would change the answer or who pays for it:
// API keys, those of other providers too, and the variables of a Claude Code session that
// rm2v itself may be running in.
func environment(env []string) []string {
	var out []string
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		switch name = strings.ToUpper(name); name {
		case "CLAUDE_CONFIG_DIR", "CLAUDE_CODE_OAUTH_TOKEN", "CLAUDE_CODE_GIT_BASH_PATH":
			out = append(out, kv)
			continue
		case "MAX_THINKING_TOKENS",
			// claude has no use for the keys of other providers.
			"OPENAI_API_KEY", "ELEVENLABS_API_KEY", "GEMINI_API_KEY", "GOOGLE_API_KEY", "XAI_API_KEY", "REPLICATE_API_TOKEN":
			continue
		}
		if !strings.HasPrefix(name, "ANTHROPIC_") && !strings.HasPrefix(name, "CLAUDE") {
			out = append(out, kv)
		}
	}
	return out
}

// reply is the JSON document claude prints with --output-format json.
type reply struct {
	Type             string          `json:"type"`
	Subtype          string          `json:"subtype"`
	IsError          bool            `json:"is_error"`
	Result           string          `json:"result"`
	StructuredOutput json.RawMessage `json:"structured_output"`
	StopReason       string          `json:"stop_reason"`
	APIStatus        int             `json:"api_error_status"`
	Usage            struct {
		InputTokens  int `json:"input_tokens"`
		OutputTokens int `json:"output_tokens"`
	} `json:"usage"`
}

type answer struct {
	text     string
	received bool // the model answered, whatever it said
}

// noStructure is the subtype of a reply whose answers never matched the schema.
const noStructure = "error_max_structured_output_retries"

// answer runs claude once.
func (s *Storyboarder) answer(parent context.Context, dir string, args []string, input string, n int) (answer, error) {
	if err := parent.Err(); err != nil {
		return answer{}, fmt.Errorf("not started: %w", err)
	}
	ctx, cancel := context.WithTimeout(parent, s.timeout)
	defer cancel()
	start := time.Now()
	res, err := s.run(ctx, prockit.Cmd{Bin: s.bin, Args: args, Env: environment(os.Environ()), Dir: dir, Stdin: input})
	r, ok := parseReply(res.Stdout)
	s.log.LogAttrs(parent, slog.LevelDebug, "provider answered", slog.String("provider", s.Name()), slog.Int("attempt", n),
		slog.Duration("duration", time.Since(start)), slog.Int("exit_code", res.ExitCode), slog.Bool("readable", ok),
		slog.Int("input_tokens", r.Usage.InputTokens), slog.Int("output_tokens", r.Usage.OutputTokens))
	switch {
	case parent.Err() != nil:
		return answer{}, parent.Err()
	case ctx.Err() != nil:
		return answer{}, fmt.Errorf("%w: no answer in %s: %w", ErrProvider, s.timeout, ctx.Err())
	case err != nil:
		return answer{}, withoutPath("run claude", err)
	// Before anything of the output is used, in an answer or in an error.
	case s.leaksAccount(res.Stdout) || s.leaksAccount(res.Stderr) || s.leaksAccount(r.Result) || s.leaksAccount(string(r.StructuredOutput)):
		return answer{received: ok && !r.IsError}, ErrAccountLeak
	case !ok:
		return answer{}, providerError(res.ExitCode, 0, cmp.Or(prockit.Tail(res.Stderr), prockit.Tail(res.Stdout)))
	case r.StopReason == "refusal":
		return answer{received: true}, ports.ErrContentPolicy
	case r.StopReason == "max_tokens":
		return answer{received: true}, anthropic.ErrTruncated
	case r.Subtype == noStructure:
		return answer{received: true}, nil // rejected by the check, which asks again
	case r.IsError || res.ExitCode != 0:
		return answer{}, providerError(res.ExitCode, r.APIStatus, cmp.Or(prockit.Tail(r.Result), prockit.Tail(res.Stderr), r.Subtype))
	}
	if len(r.StructuredOutput) > 0 && string(r.StructuredOutput) != "null" {
		return answer{text: string(r.StructuredOutput), received: true}, nil
	}
	return answer{text: r.Result, received: true}, nil
}

// withoutPath keeps the path, which may have the name of the user in it, out of
// the log. The reason stays.
func withoutPath(what string, err error) error {
	return ports.HideFromLog(fmt.Errorf("%s: %w", what, err), what+": "+prockit.WithoutPath(err).Error())
}

// providerError tells the user what claude said. That may quote the prompt, so
// the log gets only the codes.
func providerError(exitCode, status int, message string) error {
	codes := fmt.Sprintf("%s: exit code %d", ErrProvider, exitCode)
	if status != 0 {
		codes += fmt.Sprintf(", HTTP %d", status)
	}
	rest := strings.TrimPrefix(codes, ErrProvider.Error())
	return ports.HideFromLog(fmt.Errorf("%w%s: %s", ErrProvider, rest, cmp.Or(message, "no output")), codes)
}

// parseReply finds the reply in the output: a notice may stand before it.
func parseReply(stdout string) (reply, bool) {
	for line := range strings.Lines(stdout) {
		var r reply
		if json.Unmarshal([]byte(line), &r) == nil && r.Type == "result" {
			return r, true
		}
	}
	return reply{}, false
}
