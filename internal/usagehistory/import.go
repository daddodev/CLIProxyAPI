package usagehistory

import (
	"bufio"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const importedAuthIndex = "imported:local"
const importBatchSize = 500
const maxTranscriptLine = 32 << 20

// ImportSource identifies a transcript file or a directory to scan recursively.
type ImportSource struct {
	Provider string
	Path     string
}

// ImportOptions limits imports to history preceding the first live usage bucket.
// Before can further restrict that exclusive boundary, but cannot extend it.
//
// From and To instead recover a period the recorder lost. The period must hold
// no live usage, because the history cannot tell which requests it already has.
type ImportOptions struct {
	Sources  []ImportSource
	Before   time.Time
	From, To time.Time
	DryRun   bool
}

// ImportResult describes committed records, or the records a dry run would import.
type ImportResult struct {
	From         *time.Time `json:"from,omitempty"`
	Before       time.Time  `json:"before"`
	DryRun       bool       `json:"dry_run"`
	Files        int        `json:"files"`
	Imported     int64      `json:"imported"`
	Duplicates   int64      `json:"duplicates"`
	OutsideRange int64      `json:"outside_range"`
	Malformed    int64      `json:"malformed"`
	Counters     Counters   `json:"counters"`
}

type importRecord struct {
	id       string
	at       time.Time
	provider string
	model    string
	tier     string
	counters Counters
}

func importID(parts ...string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(parts, "\x00"))))
}

func initializeImportCutoff(db *sql.DB, now time.Time) error {
	_, errInsert := db.Exec(`INSERT OR IGNORE INTO usage_import_state (id, before)
		SELECT 1, MIN(bucket) FROM (
			SELECT ? AS bucket
			UNION ALL SELECT MIN(bucket) FROM usage_minute WHERE auth_index != ?
			UNION ALL SELECT MIN(bucket) FROM usage_hour WHERE auth_index != ?
		)`, now.UTC().Truncate(time.Minute).Unix(), importedAuthIndex, importedAuthIndex)
	return errInsert
}

func readImportCutoff(ctx context.Context, db *sql.DB, now time.Time) (time.Time, bool, error) {
	before := now.UTC().Truncate(time.Minute)
	if db == nil {
		return before, false, nil
	}
	var hasState, hasEvents bool
	if errQuery := db.QueryRowContext(ctx, `SELECT
		EXISTS(SELECT 1 FROM sqlite_master WHERE name = 'usage_import_state'),
		EXISTS(SELECT 1 FROM sqlite_master WHERE name = 'usage_import_events')`).Scan(&hasState, &hasEvents); errQuery != nil {
		return time.Time{}, false, errQuery
	}
	if hasState {
		var cutoff int64
		errQuery := db.QueryRowContext(ctx, `SELECT before FROM usage_import_state WHERE id = 1`).Scan(&cutoff)
		if errQuery == nil {
			before = time.Unix(cutoff, 0).UTC()
		} else if !errors.Is(errQuery, sql.ErrNoRows) {
			return time.Time{}, false, errQuery
		}
	}
	// This also protects older databases and live records that arrived with an earlier request time.
	var earliest sql.NullInt64
	if errQuery := db.QueryRowContext(ctx, `SELECT MIN(bucket) FROM (
		SELECT MIN(bucket) AS bucket FROM usage_minute WHERE auth_index != ?
		UNION ALL SELECT MIN(bucket) FROM usage_hour WHERE auth_index != ?
	)`, importedAuthIndex, importedAuthIndex).Scan(&earliest); errQuery != nil {
		return time.Time{}, false, errQuery
	}
	if earliest.Valid && earliest.Int64 < before.Unix() {
		before = time.Unix(earliest.Int64, 0).UTC()
	}
	return before, hasEvents, nil
}

// rowQuerier is a database or a transaction.
type rowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// checkRecoveryPeriod refuses a period with live usage in a bucket that lies
// entirely inside it. Imported usage is fine: its events are deduplicated.
func checkRecoveryPeriod(ctx context.Context, db rowQuerier, from, to time.Time) error {
	var conflict sql.NullInt64
	if errQuery := db.QueryRowContext(ctx, `SELECT MIN(bucket) FROM (
		SELECT bucket, 60 AS length, auth_index FROM usage_minute UNION ALL SELECT bucket, 3600, auth_index FROM usage_hour
	) WHERE auth_index != ? AND bucket >= ? AND bucket + length <= ?`, importedAuthIndex, from.Unix(), to.Unix()).Scan(&conflict); errQuery != nil {
		return fmt.Errorf("check recovery period: %w", errQuery)
	}
	if conflict.Valid {
		return fmt.Errorf("the period already has live usage at %s; recovering it would count requests twice", time.Unix(conflict.Int64, 0).Format(time.RFC3339))
	}
	return nil
}

// scanTranscripts passes every usage record to visit. Copies of a request in
// other files are passed again, so visit has to deduplicate by record ID. Files
// last written before since cannot hold later records and are skipped.
func scanTranscripts(ctx context.Context, sources []ImportSource, since time.Time, visit func(*importRecord) error) (scanned int, malformed int64, err error) {
	files := make(map[string]struct{})
	for _, source := range sources {
		errWalk := filepath.WalkDir(source.Path, func(path string, entry fs.DirEntry, errEntry error) error {
			if errEntry != nil {
				return errEntry
			}
			if errContext := ctx.Err(); errContext != nil {
				return errContext
			}
			if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 || !strings.HasSuffix(entry.Name(), ".jsonl") {
				return nil
			}
			if !since.IsZero() {
				info, errInfo := entry.Info()
				if errInfo != nil {
					return errInfo
				}
				if info.ModTime().Before(since) {
					return nil
				}
			}
			absolute, errAbs := filepath.Abs(path)
			if errAbs != nil {
				return errAbs
			}
			fileKey := source.Provider + "\x00" + absolute
			if _, exists := files[fileKey]; exists {
				return nil
			}
			files[fileKey] = struct{}{}
			parser := transcriptParser{provider: source.Provider}
			return readImportLines(ctx, path, func(line []byte, oversized bool) error {
				if oversized {
					malformed++
					return nil
				}
				record, invalid := parser.parse(line)
				if invalid {
					malformed++
				}
				if record == nil {
					return nil
				}
				return visit(record)
			})
		})
		if errWalk != nil {
			return len(files), malformed, fmt.Errorf("scan %s transcripts: %w", source.Provider, errWalk)
		}
	}
	return len(files), malformed, nil
}

func resolveSources(requested []ImportSource) ([]ImportSource, error) {
	if len(requested) == 0 {
		return nil, errors.New("at least one transcript source is required")
	}
	sources := make([]ImportSource, 0, len(requested))
	for _, source := range requested {
		if source.Provider != "codex" && source.Provider != "claude" {
			return nil, fmt.Errorf("unsupported usage provider %q", source.Provider)
		}
		if strings.TrimSpace(source.Path) == "" {
			return nil, errors.New("transcript source path is empty")
		}
		resolved, errResolve := filepath.EvalSymlinks(source.Path)
		if errResolve != nil {
			return nil, fmt.Errorf("resolve %s transcripts: %w", source.Provider, errResolve)
		}
		sources = append(sources, ImportSource{Provider: source.Provider, Path: resolved})
	}
	return sources, nil
}

// openReadOnly opens an existing database without creating or migrating it.
func openReadOnly(path string) (*sql.DB, error) {
	// SQLite keeps its write-ahead log beside the real file, not beside a link.
	resolved, errResolve := filepath.EvalSymlinks(path)
	if errResolve != nil {
		return nil, errResolve
	}
	absolute, errAbs := filepath.Abs(resolved)
	if errAbs != nil {
		return nil, errAbs
	}
	uriPath := filepath.ToSlash(absolute)
	if !strings.HasPrefix(uriPath, "/") {
		uriPath = "/" + uriPath
	}
	u := url.URL{Scheme: "file", Path: uriPath, RawQuery: "mode=ro"}
	// Without a write-ahead log nobody has the database open. SQLite would
	// create one even to read, which fails or leaves files behind.
	if _, errStat := os.Stat(absolute + "-wal"); errors.Is(errStat, os.ErrNotExist) {
		u.RawQuery += "&immutable=1"
	}
	return sql.Open("sqlite", u.String())
}

// Import reconstructs token history from local transcripts without assigning an upstream account.
// Dry runs open an existing database read-only and never create one. Each write batch commits
// its deduplication keys and rollups together, so interrupted imports can be safely repeated.
func Import(ctx context.Context, databasePath string, opts ImportOptions) (result ImportResult, err error) {
	if errContext := ctx.Err(); errContext != nil {
		return result, errContext
	}
	sources, errSources := resolveSources(opts.Sources)
	if errSources != nil {
		return result, errSources
	}
	recovering := !opts.From.IsZero() || !opts.To.IsZero()
	if recovering && !opts.Before.IsZero() {
		return result, errors.New("a recovery period cannot be combined with a cutoff")
	}

	var db *sql.DB
	if opts.DryRun {
		if _, errStat := os.Stat(databasePath); errStat == nil {
			var errOpen error
			db, errOpen = openReadOnly(databasePath)
			if errOpen != nil {
				return result, fmt.Errorf("open history for preview: %w", errOpen)
			}
		} else if !errors.Is(errStat, os.ErrNotExist) {
			return result, errStat
		}
	} else {
		var errOpen error
		db, errOpen = openDatabase(databasePath, immediateLock)
		if errOpen != nil {
			return result, errOpen
		}
		db.SetMaxOpenConns(1)
	}
	if db != nil {
		defer func() { err = errors.Join(err, db.Close()) }()
	}
	if !opts.DryRun {
		if errPrepare := prepareDatabase(db, databasePath, time.Now()); errPrepare != nil {
			return result, errPrepare
		}
	}

	before, hasEvents, errCutoff := readImportCutoff(ctx, db, time.Now())
	if errCutoff != nil {
		return result, fmt.Errorf("read import boundary: %w", errCutoff)
	}
	if !opts.Before.IsZero() && opts.Before.Before(before) {
		before = opts.Before.UTC()
	}
	if recovering {
		if !opts.From.Before(opts.To) || opts.To.After(time.Now()) {
			return result, errors.New("the recovery period must have a start and an end, in order and in the past")
		}
		if db != nil {
			if errPeriod := checkRecoveryPeriod(ctx, db, opts.From, opts.To); errPeriod != nil {
				return result, errPeriod
			}
		}
		from := opts.From.UTC()
		result.From, before = &from, opts.To.UTC()
	}
	result.Before, result.DryRun = before, opts.DryRun
	seen := make(map[string]struct{})
	batch := make([]importRecord, 0, importBatchSize)
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		if errWrite := importBatch(ctx, db, batch, opts, hasEvents, &result); errWrite != nil {
			return errWrite
		}
		batch = batch[:0]
		return nil
	}
	var errScan error
	result.Files, result.Malformed, errScan = scanTranscripts(ctx, sources, opts.From, func(record *importRecord) error {
		if !record.at.Before(before) || record.at.Before(opts.From) {
			result.OutsideRange++
			return nil
		}
		if _, exists := seen[record.id]; exists {
			result.Duplicates++
			return nil
		}
		seen[record.id] = struct{}{}
		batch = append(batch, *record)
		if len(batch) == importBatchSize {
			return flush()
		}
		return nil
	})
	if errScan != nil {
		return result, errScan
	}
	if errFlush := flush(); errFlush != nil {
		return result, errFlush
	}
	// Only a complete recovery closes the gap. An interrupted one stays missing.
	if recovering && !opts.DryRun && len(seen) > 0 {
		if errGap := recordGap(db, gapRecovered, opts.From, opts.To, 0); errGap != nil {
			return result, fmt.Errorf("mark recovered period: %w", errGap)
		}
	}
	return result, nil
}

func importBatch(ctx context.Context, db *sql.DB, records []importRecord, opts ImportOptions, hasEvents bool, result *ImportResult) error {
	var tx *sql.Tx
	if !opts.DryRun {
		var errBegin error
		tx, errBegin = db.BeginTx(ctx, nil)
		if errBegin != nil {
			return fmt.Errorf("begin usage import: %w", errBegin)
		}
		defer func() { _ = tx.Rollback() }()
		if result.From != nil {
			// A proxy may have replayed its fallback file since the last batch.
			if errPeriod := checkRecoveryPeriod(ctx, tx, opts.From, opts.To); errPeriod != nil {
				return errPeriod
			}
		}
	}
	var imported, duplicates int64
	var counters Counters
	for _, record := range records {
		if errContext := ctx.Err(); errContext != nil {
			return errContext
		}
		if opts.DryRun {
			if hasEvents {
				var exists bool
				if errQuery := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM usage_import_events WHERE id = ?)`, record.id).Scan(&exists); errQuery != nil {
					return errQuery
				}
				if exists {
					duplicates++
					continue
				}
			}
		} else {
			inserted, errInsert := tx.ExecContext(ctx, `INSERT OR IGNORE INTO usage_import_events (id) VALUES (?)`, record.id)
			if errInsert != nil {
				return errInsert
			}
			count, errCount := inserted.RowsAffected()
			if errCount != nil {
				return errCount
			}
			if count == 0 {
				duplicates++
				continue
			}
			table, resolution := "usage_minute", time.Minute
			if record.at.Before(time.Now().UTC().Add(-minuteRetention).Truncate(time.Hour)) {
				table, resolution = "usage_hour", time.Hour
			}
			args := append([]any{record.at.UTC().Truncate(resolution).Unix(), record.provider, record.model, importedAuthIndex, record.tier},
				record.counters.values()...)
			if _, errWrite := tx.ExecContext(ctx, `INSERT INTO `+table+` (bucket, provider, model, auth_index, tier, project, `+counterColumns+`)
				VALUES (?, ?, ?, ?, ?, '', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`+upsertSuffix, args...); errWrite != nil {
				return errWrite
			}
		}
		imported++
		counters.add(record.counters)
	}
	if tx != nil {
		if errCommit := tx.Commit(); errCommit != nil {
			return fmt.Errorf("commit usage import: %w", errCommit)
		}
	}
	result.Imported += imported
	result.Duplicates += duplicates
	result.Counters.add(counters)
	return nil
}

func readImportLines(ctx context.Context, path string, visit func([]byte, bool) error) (err error) {
	file, errOpen := os.Open(path)
	if errOpen != nil {
		return errOpen
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	reader := bufio.NewReaderSize(file, 64<<10)
	var line []byte
	oversized := false
	for {
		if errContext := ctx.Err(); errContext != nil {
			return errContext
		}
		fragment, errRead := reader.ReadSlice('\n')
		if !oversized && len(line)+len(fragment) <= maxTranscriptLine {
			line = append(line, fragment...)
		} else {
			oversized = true
			line = line[:0]
		}
		if errors.Is(errRead, bufio.ErrBufferFull) {
			continue
		}
		if errRead != nil && !errors.Is(errRead, io.EOF) {
			return errRead
		}
		if len(line) > 0 || oversized {
			if errVisit := visit(line, oversized); errVisit != nil {
				return errVisit
			}
		}
		line, oversized = line[:0], false
		if errors.Is(errRead, io.EOF) {
			return nil
		}
	}
}
