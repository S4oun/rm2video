package app

// LedgerEntry records one generation step of one shot or, for steps that
// belong to no shot such as a character sheet, of one character.
type LedgerEntry struct {
	ShotID      string  `json:"shot_id"`
	CharacterID string  `json:"character_id,omitempty"`
	Step        string  `json:"step"`
	Provider    string  `json:"provider,omitempty"`
	CostUSD     float64 `json:"cost_usd"`
	Cached      bool    `json:"cached"`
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
