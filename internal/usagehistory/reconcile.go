package usagehistory

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// Reconciliation verdicts.
const (
	// ReconcileOK means the history covers the transcripts.
	ReconcileOK = "ok"
	// ReconcileShort means the history has less usage than the transcripts.
	ReconcileShort = "short"
	// ReconcileExtra means the history has much more usage. That is expected
	// from other clients and from requests Claude Code does not log, such as
	// the model call behind each web search or fetch.
	ReconcileExtra = "extra"
)

// UsageTotals is one side of a comparison.
type UsageTotals struct {
	Requests     int64   `json:"requests"`
	Tokens       int64   `json:"tokens"`
	CacheWrite1h int64   `json:"cache_write_1h_tokens"`
	CostUSD      float64 `json:"cost_usd"`
}

func (u *UsageTotals) add(o UsageTotals) {
	u.Requests += o.Requests
	u.Tokens += o.Tokens
	u.CacheWrite1h += o.CacheWrite1h
	u.CostUSD += o.CostUSD
}

// ReconcileRow compares one model in one hour.
type ReconcileRow struct {
	Hour        time.Time   `json:"hour"`
	Model       string      `json:"model"`
	History     UsageTotals `json:"history"`
	Transcripts UsageTotals `json:"transcripts"`
	Verdict     string      `json:"verdict"`
	// Coverage repeats what the history itself knows about the hour.
	Coverage string `json:"coverage,omitempty"`

	// early counts transcript tokens answered so soon after the hour began that
	// the history may hold them in the hour before.
	early int64
}

// maxStraddle is how long a request may run across the start of an hour.
const maxStraddle = 10 * time.Minute

// ReconcileResult lists the comparison and its totals.
type ReconcileResult struct {
	Rows        []ReconcileRow `json:"rows"`
	History     UsageTotals    `json:"history"`
	Transcripts UsageTotals    `json:"transcripts"`
	Short       int            `json:"short"`
	Malformed   int64          `json:"malformed"`
}

type reconcileKey struct {
	hour  int64
	model string
}

// ReadHistory queries a private copy of a database file, so neither the
// migration nor the recorder state reaches the original.
func ReadHistory(ctx context.Context, path string, q HistoryQuery, rates RateTable) (result *HistoryResult, err error) {
	dir, errTemp := os.MkdirTemp("", "usage-history-")
	if errTemp != nil {
		return nil, errTemp
	}
	defer func() { err = errors.Join(err, os.RemoveAll(dir)) }()
	private := filepath.Join(dir, "usage.db")
	if _, errStat := os.Stat(path); errStat != nil {
		return nil, errStat
	}
	source, errOpen := openReadOnly(path)
	if errOpen != nil {
		return nil, errOpen
	}
	// SQLite takes the copy itself, so a running proxy cannot make it inconsistent.
	_, errCopy := source.ExecContext(ctx, `VACUUM INTO ?`, private)
	if errCopy = errors.Join(errCopy, source.Close()); errCopy != nil {
		return nil, fmt.Errorf("copy usage history: %w", errCopy)
	}
	store, errStore := newStore(private, "", time.Now)
	if errStore != nil {
		return nil, errStore
	}
	defer store.closeDatabases()
	if errPrepare := prepareDatabase(store.db, private, time.Now()); errPrepare != nil {
		return nil, errPrepare
	}
	close(store.ready)
	return store.History(ctx, q, rates)
}

// Reconcile compares hourly history with local transcripts. An hour is short
// when the history lacks more than tolerance of the transcript tokens. History
// files a request under its start and transcripts under its answer, so answers
// from the first minutes of an hour may sit in the previous hour instead.
func Reconcile(ctx context.Context, history *HistoryResult, requested []ImportSource, rates RateTable, tolerance float64) (*ReconcileResult, error) {
	sources, errSources := resolveSources(requested)
	if errSources != nil {
		return nil, errSources
	}
	rows := make(map[reconcileKey]*ReconcileRow)
	row := func(hour time.Time, model string) *ReconcileRow {
		model = normalizeModelName(model)
		model = dateSuffix.ReplaceAllString(model, "")
		key := reconcileKey{hour.Unix(), model}
		if rows[key] == nil {
			rows[key] = &ReconcileRow{Hour: hour, Model: model}
		}
		return rows[key]
	}
	coverage := make(map[int64]Coverage)
	for _, bucket := range history.Buckets {
		if bucket.Coverage != nil {
			coverage[bucket.Start.Unix()] = *bucket.Coverage
		}
		for _, entry := range bucket.Series {
			row(bucket.Start, entry.Model).History.add(UsageTotals{entry.Requests, entry.TotalTokens, entry.CacheWrite1h, entry.CostUSD})
		}
	}

	result := &ReconcileResult{Rows: []ReconcileRow{}}
	seen := make(map[string]struct{})
	var errScan error
	_, result.Malformed, errScan = scanTranscripts(ctx, sources, history.From, func(record *importRecord) error {
		if record.at.Before(history.From) || !record.at.Before(history.To) {
			return nil
		}
		if _, exists := seen[record.id]; exists {
			return nil
		}
		seen[record.id] = struct{}{}
		c := record.counters
		cost, _ := rates.Cost(record.model, record.tier, c)
		hour := bucketStart(record.at, GranularityHour, history.From.Location())
		totals := UsageTotals{1, c.UncachedInput + c.CacheRead + c.CacheWrite + c.Output, c.CacheWrite1h, cost.Total()}
		r := row(hour, record.model)
		r.Transcripts.add(totals)
		if record.at.Sub(hour) < maxStraddle {
			r.early += totals.Tokens
		}
		return nil
	})
	if errScan != nil {
		return nil, errScan
	}

	surplus := func(key reconcileKey) float64 {
		if r := rows[key]; r != nil {
			return max(0, float64(r.History.Tokens-r.Transcripts.Tokens))
		}
		return 0
	}
	for key, r := range rows {
		known := coverage[key.hour]
		r.Coverage = known.Status
		allowed := tolerance * float64(r.Transcripts.Tokens)
		missing := float64(r.Transcripts.Tokens - r.History.Tokens)
		var straddling float64
		// A crash of a few seconds does not explain a missing hour.
		if known.Status != CoverageMissing || known.Seconds < 60 {
			straddling = min(surplus(reconcileKey{key.hour - 3600, key.model}), float64(r.early))
		}
		switch {
		case missing > allowed+straddling:
			r.Verdict = ReconcileShort
			result.Short++
		case -missing > allowed:
			r.Verdict = ReconcileExtra
		default:
			r.Verdict = ReconcileOK
		}
		result.History.add(r.History)
		result.Transcripts.add(r.Transcripts)
		result.Rows = append(result.Rows, *r)
	}
	sort.Slice(result.Rows, func(i, j int) bool {
		a, b := result.Rows[i], result.Rows[j]
		if !a.Hour.Equal(b.Hour) {
			return a.Hour.Before(b.Hour)
		}
		return a.Model < b.Model
	})
	return result, nil
}
