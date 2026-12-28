package app

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"time"

	"rm2video/internal/ports"
)

// Values of the "cache" attribute of a step record.
const (
	cacheHit  = "hit"
	cacheMiss = "miss"
)

// logger is Pipeline.Logger, or one that drops everything if it is not set.
func (p *Pipeline) logger() *slog.Logger {
	if p.Logger == nil {
		return slog.New(slog.DiscardHandler)
	}
	return p.Logger
}

// stopwatch starts measuring and returns a function that tells the time
// passed. It reads Pipeline.Clock only if some record can be written, so an
// unlogged run asks for the time exactly as often as before logging existed.
func (p *Pipeline) stopwatch(ctx context.Context) func() time.Duration {
	if p.Clock == nil || !p.logger().Enabled(ctx, slog.LevelError) {
		return func() time.Duration { return 0 }
	}
	start := p.Clock.Now()
	return func() time.Duration { return p.Clock.Now().Sub(start) }
}

// stepLog collects what the record of one Pipeline.cached call reports.
type stepLog struct {
	cache    string // cacheHit, cacheMiss, or empty if the lookup failed
	called   bool   // the provider was called; the fields below are set
	duration time.Duration
	costUSD  float64
	attempts int // billed responses
}

// logStep writes the one record every Pipeline.cached call leaves, whatever
// its outcome. It never logs what was generated or sent, only its key.
func (p *Pipeline) logStep(ctx context.Context, attrs []slog.Attr, provider, key string, s stepLog, err error) {
	attrs = append(slices.Clone(attrs), slog.String("provider", provider))
	if s.cache != "" {
		attrs = append(attrs, slog.String("cache", s.cache))
	}
	if s.called {
		attrs = append(attrs, slog.Duration("duration", s.duration),
			slog.Float64("cost_usd", s.costUSD), slog.Int("attempts", s.attempts))
	}
	if key != "" {
		attrs = append(attrs, slog.String("key", key))
	}
	msg := "step done"
	if err != nil {
		msg = "step failed"
		attrs = append(attrs, slog.Any("error", ports.LogError(err)))
	}
	p.logger().LogAttrs(ctx, levelOf(ctx, err), msg, attrs...)
}

// levelOf separates a run that was told to stop, by its limit or by the
// user, from one that broke. ctx is the run's own context: a deadline that
// passed while it is alive is a provider's timeout, which outcomeOf cannot
// tell from a stop.
func levelOf(ctx context.Context, err error) slog.Level {
	switch outcomeOf(err) {
	case ports.RunSucceeded:
		return slog.LevelInfo
	case ports.RunBudgetExceeded:
		return slog.LevelWarn
	case ports.RunCanceled:
		if errors.Is(err, context.Canceled) || ctx.Err() != nil {
			return slog.LevelWarn
		}
	}
	return slog.LevelError
}

// invalidAnswer marks a failed check of a model's answer: the error may
// quote the answer, e.g. print a whole character.
func invalidAnswer(err error) error {
	return ports.HideFromLog(err, "the model's answer is invalid")
}

// attrs name the run in every record that belongs to it. chapter is the
// chapter's index.
func (run *runState) attrs() []slog.Attr {
	return []slog.Attr{
		slog.String("run", run.record.ID),
		slog.String("project", run.record.ProjectID),
		slog.Int("chapter", run.record.Chapter),
	}
}

// stepAttrs name one step of the run, and its shot if it has one. Chapter
// and project steps are already named by the run's own attributes.
func (run *runState) stepAttrs(t costTarget, step string) []slog.Attr {
	attrs := append(run.attrs(), slog.String("step", step))
	if t.shotID != "" {
		attrs = append(attrs, slog.String("shot", t.shotID))
	}
	return attrs
}

type logAttrsKey struct{}

// withLogAttrs attaches attrs to the context of a provider call.
func withLogAttrs(ctx context.Context, attrs []slog.Attr) context.Context {
	return context.WithValue(ctx, logAttrsKey{}, attrs)
}

// NewLogHandler wraps h so that records written during a provider call name
// the run, step and shot the call was made for. Adapters do not know these:
// ports carry only what changes the output. They just log with the context
// they were given. See docs/adr/0019-structured-logging.md.
func NewLogHandler(h slog.Handler) slog.Handler { return logHandler{h} }

type logHandler struct{ slog.Handler }

func (h logHandler) Handle(ctx context.Context, r slog.Record) error {
	if attrs, ok := ctx.Value(logAttrsKey{}).([]slog.Attr); ok {
		r = r.Clone()
		r.AddAttrs(attrs...)
	}
	return h.Handler.Handle(ctx, r) //nolint:wrapcheck // a transparent wrapper
}

func (h logHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return logHandler{h.Handler.WithAttrs(attrs)}
}

func (h logHandler) WithGroup(name string) slog.Handler {
	return logHandler{h.Handler.WithGroup(name)}
}
