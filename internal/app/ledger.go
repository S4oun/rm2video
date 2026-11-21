package app

// LedgerEntry records one billed provider response, or one cache hit, of a
// generation step. A step belongs to a shot, or to a whole chapter or
// project for steps that run before shots exist (LLM calls, character
// sheets); exactly one of ShotID, ChapterID and ProjectID is set.
type LedgerEntry struct {
	ShotID    string  `json:"shot_id,omitempty"`
	ChapterID string  `json:"chapter_id,omitempty"`
	ProjectID string  `json:"project_id,omitempty"`
	Step      string  `json:"step"`
	Provider  string  `json:"provider,omitempty"`
	CostUSD   float64 `json:"cost_usd"`
	Cached    bool    `json:"cached"`
	// Attempt numbers the billed responses of one generation from 1. A
	// provider that retries internally, like an LLM asked again after an
	// invalid answer, gets one entry per attempt. 0 on cache hits.
	Attempt int `json:"attempt,omitempty"`
	// Rejected marks a response that was paid for but not used: it failed
	// validation, was refused, or the call failed after it.
	Rejected bool `json:"rejected,omitempty"`
	// Estimated marks a cost the provider did not report, e.g. a paid
	// response that could not be read, or an invalid reported cost; CostUSD
	// is then an upper bound (docs/adr/0008-llm-adapters.md).
	Estimated bool `json:"estimated,omitempty"`
	// Key is the asset the step produced, tried to produce, or read from
	// the cache. It ties money to an asset, so a shot that reuses a cached
	// asset keeps the price paid for it (docs/adr/0013-run-journal.md).
	Key string `json:"key,omitempty"`
}

// Ledger is the per-run cost record. Unit economics are only knowable if
// every provider call lands here (docs/adr/0004-render-tiers.md).
type Ledger struct {
	Entries []LedgerEntry `json:"entries"`
}

// Add appends an entry.
func (l *Ledger) Add(e LedgerEntry) { l.Entries = append(l.Entries, e) }

// Total is the money spent in this run.
func (l Ledger) Total() float64 {
	var t float64
	for _, e := range l.Entries {
		t += e.CostUSD
	}
	return t
}

// addPaid adds what was paid for each asset in this ledger to paid. Every
// billed attempt counts, rejected ones too: they are what it took to get
// the asset (docs/adr/0013-run-journal.md).
func (l Ledger) addPaid(paid map[string]float64) {
	for _, e := range l.Entries {
		if !e.Cached && e.Key != "" {
			paid[e.Key] += e.CostUSD
		}
	}
}

// FirstTry counts the generations of the given steps that were made in
// this run (calls) and those whose first billed response was used (first).
// For LLM steps that is the share of answers that passed the contract
// schema on the first try (docs/roadmap.md, phase 0).
func (l Ledger) FirstTry(steps ...string) (first, calls int) {
	for _, e := range l.Entries {
		if e.Cached || e.Attempt != 1 || !contains(steps, e.Step) {
			continue
		}
		calls++
		if !e.Rejected {
			first++
		}
	}
	return first, calls
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// CacheHits counts steps served from the asset store.
func (l Ledger) CacheHits() int {
	n := 0
	for _, e := range l.Entries {
		if e.Cached {
			n++
		}
	}
	return n
}
