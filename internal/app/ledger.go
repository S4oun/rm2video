package app

// LedgerEntry records one generation step of one shot.
type LedgerEntry struct {
	ShotID   string  `json:"shot_id"`
	Step     string  `json:"step"`
	Provider string  `json:"provider,omitempty"`
	CostUSD  float64 `json:"cost_usd"`
	Cached   bool    `json:"cached"`
	// Key is the asset the step produced or read from the cache. It ties
	// money to an asset, so a shot that reuses a cached asset keeps the
	// price paid for it (docs/adr/0013-run-journal.md).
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

// addPaid adds what each asset generated in this ledger cost to paid.
func (l Ledger) addPaid(paid map[string]float64) {
	for _, e := range l.Entries {
		if !e.Cached && e.Key != "" {
			paid[e.Key] += e.CostUSD
		}
	}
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
