package usagehistory

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// A session is one run of the recorder. Everything received between started and
// seen is saved. A session that did not end clean may have lost later usage.
const coverageSchema = `CREATE TABLE IF NOT EXISTS usage_sessions (
	id TEXT PRIMARY KEY,
	started INTEGER NOT NULL,
	seen INTEGER NOT NULL,
	seq INTEGER NOT NULL DEFAULT 0,
	clean INTEGER NOT NULL DEFAULT 0
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS usage_gaps (
	kind TEXT NOT NULL,
	start INTEGER NOT NULL,
	end INTEGER NOT NULL,
	requests INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (kind, start, end)
) WITHOUT ROWID;
`

const (
	// gapDropped is usage discarded because the write buffer was full.
	gapDropped = "dropped"
	// gapRecovered is a lost period that was filled in from transcripts.
	gapRecovered = "recovered"
)

// Coverage states, from most to least severe.
const (
	// CoverageMissing means requests may have been served but not recorded.
	CoverageMissing = "missing"
	// CoverageUnsaved means usage is only in memory or the fallback file.
	CoverageUnsaved = "unsaved"
	// CoverageRecovered means a lost period was filled in from transcripts,
	// which do not include other clients.
	CoverageRecovered = "recovered"
	// CoverageOffline means the recorder was shut down in an orderly way.
	CoverageOffline = "offline"
	// CoverageUntracked means the period predates gap tracking.
	CoverageUntracked = "untracked"
)

var coverageStates = []string{CoverageMissing, CoverageUnsaved, CoverageRecovered, CoverageOffline, CoverageUntracked}

// Health states of the recorder.
const (
	HealthOK        = "ok"
	HealthNotSaving = "not_saving"
)

// Health reports whether usage is reaching the database.
type Health struct {
	Status       string    `json:"status"`
	SavedThrough time.Time `json:"saved_through"`
	Error        string    `json:"error,omitempty"`
	// BufferedRequests are held in memory and included in the results.
	BufferedRequests int64 `json:"buffered_requests"`
	// LostRequests were dropped since startup because the buffer was full.
	LostRequests int64 `json:"lost_requests"`
	// FallbackThrough is how far the fallback file covers unsaved usage.
	FallbackThrough *time.Time `json:"fallback_through,omitempty"`
}

// Health returns the recorder state without touching the disk.
func (s *Store) Health() Health {
	s.mu.Lock()
	defer s.mu.Unlock()
	h := Health{
		Status: HealthOK, SavedThrough: s.savedThrough.UTC(),
		BufferedRequests: s.bufferedRequestsLocked(), LostRequests: s.lostTotal,
	}
	if s.failure != nil {
		h.Status, h.Error = HealthNotSaving, s.failure.Error()
	} else if !s.writingSince.IsZero() && s.now().Sub(s.writingSince) > stallAfter {
		h.Status, h.Error = HealthNotSaving, "storage is not responding"
	}
	if !s.spillThrough.IsZero() {
		through := s.spillThrough.UTC()
		h.FallbackThrough = &through
	}
	return h
}

// Coverage describes how much of a time bucket a state affects.
type Coverage struct {
	Status  string `json:"status"`
	Seconds int64  `json:"seconds"`
}

// Gap is a period whose recorded usage is not the full story.
type Gap struct {
	Status string    `json:"status"`
	From   time.Time `json:"from"`
	To     time.Time `json:"to"`
	// Requests is the number dropped, when it is known.
	Requests int64 `json:"requests,omitempty"`
}

type recordingSession struct {
	started, seen time.Time
	clean         bool
}

type recordedGap struct {
	kind     string
	from, to time.Time
	requests int64
}

// execer is a database or a transaction.
type execer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

func beginSession(db execer, id string, started time.Time) error {
	_, errInsert := db.Exec(`INSERT OR IGNORE INTO usage_sessions (id, started, seen) VALUES (?, ?, ?)`, id, started.Unix(), started.Unix())
	return errInsert
}

func endSession(db *sql.DB, id string, now time.Time) error {
	_, errUpdate := db.Exec(`UPDATE usage_sessions SET clean = 1, seen = MAX(seen, ?) WHERE id = ?`, now.Unix(), id)
	return errUpdate
}

func recordGap(tx execer, kind string, from, to time.Time, requests int64) error {
	_, errInsert := tx.Exec(`INSERT INTO usage_gaps (kind, start, end, requests) VALUES (?, ?, ?, ?)
		ON CONFLICT (kind, start, end) DO UPDATE SET requests = requests + excluded.requests`, kind, from.Unix(), to.Unix(), requests)
	return errInsert
}

func readCoverage(ctx context.Context, tx *sql.Tx) (sessions []recordingSession, gaps []recordedGap, err error) {
	rows, errQuery := tx.QueryContext(ctx, `SELECT 0, '', started, seen, clean, 0 FROM usage_sessions
		UNION ALL SELECT 1, kind, start, end, 0, requests FROM usage_gaps ORDER BY 1, 3, 4`)
	if errQuery != nil {
		return nil, nil, fmt.Errorf("query usage coverage: %w", errQuery)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var isGap, clean bool
		var kind string
		var from, to, requests int64
		if errScan := rows.Scan(&isGap, &kind, &from, &to, &clean, &requests); errScan != nil {
			return nil, nil, fmt.Errorf("scan usage coverage: %w", errScan)
		}
		if isGap {
			gaps = append(gaps, recordedGap{kind, time.Unix(from, 0).UTC(), time.Unix(to, 0).UTC(), requests})
		} else {
			sessions = append(sessions, recordingSession{time.Unix(from, 0).UTC(), time.Unix(to, 0).UTC(), clean})
		}
	}
	return sessions, gaps, rows.Err()
}

// coverageGaps derives every period without complete, saved usage.
func coverageGaps(snap snapshot, health Health, now time.Time) []Gap {
	var gaps []Gap
	var covered time.Time
	clean := false
	for i, session := range snap.sessions {
		if i == 0 {
			gaps = append(gaps, Gap{Status: CoverageUntracked, To: session.started})
		} else if session.started.After(covered) {
			status := CoverageMissing
			if clean {
				status = CoverageOffline
			}
			gaps = append(gaps, Gap{Status: status, From: covered, To: session.started})
		}
		if !session.seen.Before(covered) {
			covered, clean = session.seen, session.clean
		}
	}
	if health.Status != HealthOK {
		gaps = append(gaps, Gap{Status: CoverageUnsaved, From: health.SavedThrough, To: now.UTC()})
	}
	for _, recorded := range snap.gaps {
		if recorded.kind == gapDropped {
			gaps = append(gaps, Gap{CoverageMissing, recorded.from, recorded.to, recorded.requests})
		}
	}
	for _, recorded := range snap.gaps {
		if recorded.kind == gapRecovered {
			gaps = append(cutGaps(gaps, recorded.from, recorded.to), Gap{CoverageRecovered, recorded.from, recorded.to, recorded.requests})
		}
	}
	return gaps
}

// cutGaps removes [from, to) from every gap. A shortened gap no longer knows
// how many requests it holds.
func cutGaps(gaps []Gap, from, to time.Time) []Gap {
	out := make([]Gap, 0, len(gaps)+1)
	for _, gap := range gaps {
		if !gap.From.Before(to) || !gap.To.After(from) {
			out = append(out, gap)
			continue
		}
		if gap.From.Before(from) {
			out = append(out, Gap{Status: gap.Status, From: gap.From, To: from})
		}
		if gap.To.After(to) {
			out = append(out, Gap{Status: gap.Status, From: to, To: gap.To})
		}
	}
	return out
}

// bucketCoverage returns the most severe state within [from, to), or nil when
// all usage in it was recorded and saved.
func bucketCoverage(gaps []Gap, from, to time.Time) *Coverage {
	for _, status := range coverageStates {
		var affected time.Duration
		for _, gap := range gaps {
			if gap.Status != status {
				continue
			}
			start, end := gap.From, gap.To
			if start.Before(from) {
				start = from
			}
			if end.After(to) {
				end = to
			}
			if end.After(start) {
				affected += end.Sub(start)
			}
		}
		if affected > 0 {
			return &Coverage{Status: status, Seconds: max(1, int64(affected/time.Second))}
		}
	}
	return nil
}
