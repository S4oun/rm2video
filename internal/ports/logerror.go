package ports

import "strings"

// LogTexter is an error whose Error quotes what a provider or a model
// answered. The answer may carry the user's text, which must not be logged,
// so LogText describes the failure without it: a status, a count, a code.
// Error stays whole for the user and the run journal.
// See docs/adr/0019-structured-logging.md.
type LogTexter interface {
	error
	LogText() string
}

// HideFromLog returns err with the same text and chain, which LogError
// writes as logText.
func HideFromLog(err error, logText string) error {
	if err == nil {
		return nil
	}
	return &hiddenError{err: err, logText: logText}
}

type hiddenError struct {
	err     error
	logText string
}

func (e *hiddenError) Error() string   { return e.err.Error() }
func (e *hiddenError) Unwrap() error   { return e.err }
func (e *hiddenError) LogText() string { return e.logText }

// LogError returns err as it may be logged: the text of every LogTexter in
// its chain is replaced by its LogText, the context around it is kept. The
// result still matches err with errors.Is and errors.As. Everything that
// logs an error of a provider call passes it through here.
func LogError(err error) error {
	if err == nil {
		return nil
	}
	hidden := logTexters(err, nil)
	if len(hidden) == 0 {
		return err
	}
	text := err.Error()
	done := map[string]bool{}
	for _, h := range hidden {
		full := h.Error()
		if full == "" || done[full] {
			continue
		}
		done[full] = true
		if !strings.Contains(text, full) {
			// A wrapper reworded it, so it cannot be cut out: keep none
			// of the text rather than a part of the answer.
			return loggedError{err: err, text: h.LogText()}
		}
		text = strings.ReplaceAll(text, full, h.LogText())
	}
	return loggedError{err: err, text: text}
}

// loggedError is an error under the text that may be logged.
type loggedError struct {
	err  error
	text string
}

func (e loggedError) Error() string { return e.text }
func (e loggedError) Unwrap() error { return e.err }

// logTexters collects the outermost LogTexters of an error tree. What such
// an error wraps is covered by its own LogText.
func logTexters(err error, found []LogTexter) []LogTexter {
	if h, ok := err.(LogTexter); ok { //nolint:errorlint // walks the tree itself
		return append(found, h)
	}
	switch e := err.(type) { //nolint:errorlint // walks the tree itself
	case interface{ Unwrap() error }:
		if inner := e.Unwrap(); inner != nil {
			found = logTexters(inner, found)
		}
	case interface{ Unwrap() []error }:
		for _, inner := range e.Unwrap() {
			found = logTexters(inner, found)
		}
	}
	return found
}
