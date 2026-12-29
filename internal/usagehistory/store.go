// Package usagehistory persists per-minute token usage rollups in SQLite for
// the usage dashboard and computes cost estimates from public model prices.
package usagehistory

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	log "github.com/sirupsen/logrus"
	_ "modernc.org/sqlite"
	// Embed zone data so dashboard time zones resolve in minimal containers.
	_ "time/tzdata"
)

const (
	// minuteRetention bounds how long per-minute rows are kept before they are
	// folded into hourly rows.
	minuteRetention = 7 * 24 * time.Hour
	flushInterval   = 2 * time.Second
	compactInterval = time.Hour
	// heartbeatInterval bounds how stale the saved recording time gets while idle.
	heartbeatInterval = time.Minute
	// stallAfter is how long one write may take before it counts as failing.
	stallAfter = 15 * time.Second
	// queryTimeout keeps a stalled disk from hanging the dashboard.
	queryTimeout = 10 * time.Second
	// maxPending caps buffered rollup keys so a stalled database cannot grow memory without bound.
	maxPending = 50000
)

const rollupSchema = ` (
	bucket INTEGER NOT NULL,
	provider TEXT NOT NULL,
	model TEXT NOT NULL,
	auth_index TEXT NOT NULL,
	tier TEXT NOT NULL,
	project TEXT NOT NULL DEFAULT '',
	requests INTEGER NOT NULL DEFAULT 0 CHECK (requests >= 0),
	failed INTEGER NOT NULL DEFAULT 0 CHECK (failed >= 0),
	uncached_input INTEGER NOT NULL DEFAULT 0 CHECK (uncached_input >= 0),
	cache_read INTEGER NOT NULL DEFAULT 0 CHECK (cache_read >= 0),
	cache_write INTEGER NOT NULL DEFAULT 0 CHECK (cache_write >= 0),
	output INTEGER NOT NULL DEFAULT 0 CHECK (output >= 0),
	reasoning INTEGER NOT NULL DEFAULT 0 CHECK (reasoning >= 0),
	unclassified INTEGER NOT NULL DEFAULT 0 CHECK (unclassified >= 0),
	cache_write_5m INTEGER NOT NULL DEFAULT 0 CHECK (cache_write_5m >= 0),
	cache_write_1h INTEGER NOT NULL DEFAULT 0 CHECK (cache_write_1h >= 0),
	PRIMARY KEY (bucket, provider, model, auth_index, tier, project)
) WITHOUT ROWID;`

const schema = `CREATE TABLE IF NOT EXISTS usage_minute` + rollupSchema + `;
CREATE TABLE IF NOT EXISTS usage_hour` + rollupSchema + `;
CREATE TABLE IF NOT EXISTS usage_import_state (
	id INTEGER PRIMARY KEY CHECK (id = 1),
	before INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS usage_import_events (
	id TEXT PRIMARY KEY
) WITHOUT ROWID;
` + coverageSchema

const counterColumns = "requests, failed, uncached_input, cache_read, cache_write, output, reasoning, unclassified, cache_write_5m, cache_write_1h"

const upsertMinute = `INSERT INTO usage_minute (bucket, provider, model, auth_index, tier, project, ` + counterColumns + `)
	VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)` + upsertSuffix

var counterSums = "SUM(" + strings.ReplaceAll(counterColumns, ", ", "), SUM(") + ")"

const upsertSuffix = ` ON CONFLICT (bucket, provider, model, auth_index, tier, project) DO UPDATE SET
	requests = requests + excluded.requests,
	failed = failed + excluded.failed,
	uncached_input = uncached_input + excluded.uncached_input,
	cache_read = cache_read + excluded.cache_read,
	cache_write = cache_write + excluded.cache_write,
	output = output + excluded.output,
	reasoning = reasoning + excluded.reasoning,
	unclassified = unclassified + excluded.unclassified,
	cache_write_5m = cache_write_5m + excluded.cache_write_5m,
	cache_write_1h = cache_write_1h + excluded.cache_write_1h`

// rollupKey identifies one per-minute aggregation row.
type rollupKey struct {
	Bucket    int64
	Provider  string
	Model     string
	AuthIndex string
	Tier      string
	Project   string
}

// Counters holds additive token and request counts. CacheWrite5m and
// CacheWrite1h are the parts of CacheWrite whose lifetime was reported. The
// rest has an unknown lifetime, as in every row written before the split existed.
type Counters struct {
	Requests      int64 `json:"requests"`
	Failed        int64 `json:"failed_requests"`
	UncachedInput int64 `json:"uncached_input_tokens"`
	CacheRead     int64 `json:"cache_read_tokens"`
	CacheWrite    int64 `json:"cache_write_tokens"`
	Output        int64 `json:"output_tokens"`
	Reasoning     int64 `json:"reasoning_tokens"`
	Unclassified  int64 `json:"unclassified_tokens"`
	CacheWrite5m  int64 `json:"cache_write_5m_tokens"`
	CacheWrite1h  int64 `json:"cache_write_1h_tokens"`
}

// values lists the counters in counterColumns order.
func (c Counters) values() []any {
	return []any{c.Requests, c.Failed, c.UncachedInput, c.CacheRead, c.CacheWrite, c.Output, c.Reasoning, c.Unclassified, c.CacheWrite5m, c.CacheWrite1h}
}

// splitCacheWrite returns the reported lifetimes of total cache writes. A
// report that does not fit the total is ignored rather than guessed at.
func splitCacheWrite(total int64, reported5m, reported1h *int64) (fiveMinutes, oneHour int64) {
	if reported5m != nil {
		fiveMinutes = *reported5m
	}
	if reported1h != nil {
		oneHour = *reported1h
	}
	if fiveMinutes < 0 || oneHour < 0 || fiveMinutes > total || oneHour > total-fiveMinutes {
		return 0, 0
	}
	return fiveMinutes, oneHour
}

func (c *Counters) add(o Counters) {
	c.Requests += o.Requests
	c.Failed += o.Failed
	c.UncachedInput += o.UncachedInput
	c.CacheRead += o.CacheRead
	c.CacheWrite += o.CacheWrite
	c.Output += o.Output
	c.Reasoning += o.Reasoning
	c.Unclassified += o.Unclassified
	c.CacheWrite5m += o.CacheWrite5m
	c.CacheWrite1h += o.CacheWrite1h
}

// batch is a numbered set of rollups that never changes. Its number is stored in
// the same transaction as its rows, so neither a retry nor another process that
// replays the fallback file counts it twice.
type batch struct {
	Seq int64
	// Through is the time up to which this and earlier batches hold all usage.
	Through time.Time
	Rows    map[rollupKey]Counters
	// Lost describes usage dropped because the buffer was full.
	Lost lostUsage
}

type lostUsage struct {
	Requests int64
	From, To time.Time
}

// Store owns the SQLite database and the in-memory write buffer. A single
// background goroutine is the only writer.
type Store struct {
	db *sql.DB
	// reader has its own connections so a stalled write cannot block queries.
	reader      *sql.DB
	path        string
	fallbackDir string
	now         func() time.Time
	session     string
	startedAt   time.Time

	writeMu sync.Mutex
	ready   chan struct{}

	mu      sync.Mutex
	pending map[rollupKey]Counters
	// sealed batches wait to be written, oldest first.
	sealed     []*batch
	sealedRows int
	seq        int64
	lost       lostUsage
	// lostTotal counts usage dropped since the store opened.
	lostTotal    int64
	savedThrough time.Time
	writingSince time.Time
	failure      error
	failureLogAt time.Time
	spillSeq     int64
	spillThrough time.Time
	// spillMu keeps writers of the fallback file apart.
	spillMu sync.Mutex

	stop      chan struct{}
	done      chan struct{}
	closeOnce sync.Once
	// finalErr records a final flush that could not be written before Close.
	finalErr error
}

// Open creates or opens the history database at path and starts the writer.
func Open(path string) (*Store, error) {
	return openWithClock(path, time.Now)
}

func openWithClock(path string, now func() time.Time) (*Store, error) {
	s, errStore := newStore(path, "", now)
	if errStore != nil {
		return nil, errStore
	}
	if errConnect := s.connect(); errConnect != nil {
		s.closeDatabases()
		return nil, errConnect
	}
	s.start()
	return s, nil
}

// openForService starts recording before the database is reachable. Usage is
// buffered while the writer keeps trying, so a bad disk at startup neither
// delays the proxy nor turns history off.
func openForService(path, fallbackDir string) (*Store, error) {
	s, errStore := newStore(path, fallbackDir, time.Now)
	if errStore != nil {
		return nil, errStore
	}
	s.start()
	return s, nil
}

func newStore(path, fallbackDir string, now func() time.Time) (*Store, error) {
	db, errOpen := openDatabase(path, immediateLock)
	if errOpen != nil {
		return nil, errOpen
	}
	// One connection serializes the writers inside the process.
	db.SetMaxOpenConns(1)
	reader, errReader := openDatabase(path, "&_pragma=query_only(1)")
	if errReader != nil {
		_ = db.Close()
		return nil, errReader
	}
	reader.SetMaxOpenConns(4)
	startedAt := now()
	return &Store{
		db:           db,
		reader:       reader,
		path:         path,
		fallbackDir:  fallbackDir,
		now:          now,
		session:      uuid.NewString(),
		startedAt:    startedAt,
		savedThrough: startedAt,
		pending:      make(map[rollupKey]Counters),
		ready:        make(chan struct{}),
		stop:         make(chan struct{}),
		done:         make(chan struct{}),
	}, nil
}

// immediateLock takes the write lock when a transaction starts, so it waits for
// another process, such as an import, instead of failing at its first write.
const immediateLock = "&_txlock=immediate"

// openDatabase syncs every commit. With a weaker setting, a commit can succeed
// and still be lost when the disk fails before the next checkpoint.
func openDatabase(path, options string) (*sql.DB, error) {
	db, errOpen := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)"+options)
	if errOpen != nil {
		return nil, fmt.Errorf("open usage history: %w", errOpen)
	}
	return db, nil
}

// prepareDatabase creates or migrates the schema.
func prepareDatabase(db *sql.DB, path string, now time.Time) error {
	if errMkdir := os.MkdirAll(filepath.Dir(path), 0o700); errMkdir != nil {
		return fmt.Errorf("create usage history directory: %w", errMkdir)
	}
	if errSchema := prepareSchema(db); errSchema != nil {
		return fmt.Errorf("create usage history schema: %w", errSchema)
	}
	if errCutoff := initializeImportCutoff(db, now); errCutoff != nil {
		return fmt.Errorf("initialize usage import cutoff: %w", errCutoff)
	}
	return nil
}

// connect prepares the database once. Callers must be the only writer.
func (s *Store) connect() error {
	if s.connected() {
		return nil
	}
	if errPrepare := prepareDatabase(s.db, s.path, s.now()); errPrepare != nil {
		return errPrepare
	}
	// A hung fallback disk must not keep the database from being used.
	if errReplay := within(queryTimeout, func() error { s.replayFallback(); return nil }); errReplay != nil {
		log.WithError(errReplay).Error("usage history: cannot read the fallback directory")
	}
	if errSession := beginSession(s.db, s.session, s.startedAt); errSession != nil {
		return fmt.Errorf("start usage recording session: %w", errSession)
	}
	close(s.ready)
	return nil
}

func (s *Store) connected() bool {
	select {
	case <-s.ready:
		return true
	default:
		return false
	}
}

func (s *Store) start() {
	go s.run()
	if s.fallbackDir != "" {
		go s.guardFallback()
	}
}

// Path returns the database file path.
func (s *Store) Path() string { return s.path }

// Close flushes buffered rows and closes the database. It gives up on a
// stalled disk after closeTimeout and keeps the buffer in the fallback file.
func (s *Store) Close() error { return s.close(true) }

// close ends the session. A session that is not clean leaves the time until the
// next one marked as missing, because the proxy may still be serving requests.
func (s *Store) close(clean bool) error {
	if s == nil {
		return nil
	}
	var errClose error
	s.closeOnce.Do(func() {
		close(s.stop)
		select {
		case <-s.done:
			if s.finalErr == nil && clean {
				s.finalErr = within(closeTimeout, func() error { return endSession(s.db, s.session, s.now()) })
			}
			errClose = s.finalErr
		case <-time.After(closeTimeout):
			errClose = errNotResponding
		}
		if buffered := s.bufferedRequests(); buffered > 0 || (errClose != nil && s.fallbackDir != "") {
			if errSpill := within(closeTimeout, func() error { return s.spill(clean) }); errSpill != nil {
				errClose = errors.Join(errClose, fmt.Errorf("usage history: %d requests lost: %w", buffered, errSpill))
			} else if s.Health().FallbackThrough != nil {
				log.WithError(errClose).WithField("requests", buffered).Warn("usage history: unsaved usage kept in the fallback file")
				errClose = nil
			}
		}
		s.closeDatabases()
	})
	return errClose
}

func (s *Store) closeDatabases() {
	if errClose := within(closeTimeout, func() error { return errors.Join(s.reader.Close(), s.db.Close()) }); errClose != nil {
		log.WithError(errClose).Warn("usage history: close database")
	}
}

var errNotResponding = errors.New("usage history: storage is not responding")

// within stops waiting for action when it is stuck in a disk call.
func within(timeout time.Duration, action func() error) error {
	result := make(chan error, 1)
	go func() { result <- action() }()
	select {
	case err := <-result:
		return err
	case <-time.After(timeout):
		return errNotResponding
	}
}

// add buffers counters for the minute containing at.
func (s *Store) add(at time.Time, provider, model, authIndex, tier, project string, c Counters) {
	key := rollupKey{
		Bucket:    at.UTC().Truncate(time.Minute).Unix(),
		Provider:  provider,
		Model:     model,
		AuthIndex: authIndex,
		Tier:      tier,
		Project:   project,
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	existing, ok := s.pending[key]
	if !ok && len(s.pending)+s.sealedRows >= maxPending {
		now := s.now()
		if s.lost.Requests == 0 {
			s.lost.From = now
		}
		s.lost.To = now
		s.lost.Requests += c.Requests
		s.lostTotal += c.Requests
		return
	}
	existing.add(c)
	s.pending[key] = existing
}

func (s *Store) run() {
	defer close(s.done)
	flush := time.NewTicker(flushInterval)
	defer flush.Stop()
	compact := time.NewTicker(compactInterval)
	defer compact.Stop()
	_ = s.flush()
	s.compact()
	for {
		select {
		case <-s.stop:
			s.finalFlush()
			return
		case <-flush.C:
			// flush reports its own failures; the batch stays buffered.
			_ = s.flush()
		case <-compact.C:
			s.compact()
		}
	}
}

// finalFlush retries the last write a few times so a transient lock or I/O
// error at shutdown does not silently discard buffered usage.
func (s *Store) finalFlush() {
	var errFlush error
	for attempt := 1; attempt <= 3; attempt++ {
		if errFlush = s.flush(); errFlush == nil {
			return
		}
		time.Sleep(time.Duration(attempt) * 200 * time.Millisecond)
	}
	s.finalErr = fmt.Errorf("usage history: final write failed: %w", errFlush)
}

// flush writes buffered rollups. On failure the sealed batches stay in memory
// and the next flush retries exactly the same ones.
func (s *Store) flush() error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	s.setWriting(s.now())
	defer s.setWriting(time.Time{})
	errWrite := s.connect()
	// The second round saves usage that arrived behind a retried batch.
	for round := 0; errWrite == nil && round < 2; round++ {
		batches := s.seal(false)
		if len(batches) == 0 {
			break
		}
		if errWrite = s.write(batches); errWrite == nil {
			s.saved(batches[len(batches)-1])
		}
	}
	s.recordOutcome(errWrite)
	if errWrite != nil {
		// Drop the connection so the next attempt reopens the file.
		s.db.SetMaxIdleConns(0)
		s.db.SetMaxIdleConns(1)
	}
	return errWrite
}

func (s *Store) setWriting(since time.Time) {
	s.mu.Lock()
	s.writingSince = since
	s.mu.Unlock()
}

// seal returns the batches to write. New usage joins them when none is waiting,
// or when force asks for all of it.
func (s *Store) seal(force bool) []*batch {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	hasUsage := len(s.pending) > 0 || s.lost.Requests > 0
	due := hasUsage || now.Sub(s.savedThrough) >= heartbeatInterval
	if (len(s.sealed) == 0 && due) || (force && hasUsage) {
		s.seq++
		s.sealed = append(s.sealed, &batch{Seq: s.seq, Through: now, Rows: s.pending, Lost: s.lost})
		s.sealedRows += len(s.pending)
		s.pending = make(map[rollupKey]Counters, len(s.pending))
		s.lost = lostUsage{}
	}
	return slices.Clone(s.sealed)
}

// saved forgets every batch up to last.
func (s *Store) saved(last *batch) {
	s.mu.Lock()
	s.sealed = slices.DeleteFunc(s.sealed, func(b *batch) bool {
		if b.Seq > last.Seq {
			return false
		}
		s.sealedRows -= len(b.Rows)
		return true
	})
	s.savedThrough = last.Through
	obsolete := s.spillSeq > 0 && last.Seq >= s.spillSeq
	s.mu.Unlock()
	// A fallback write that is still running, or hangs, must not hold up saving.
	// It removes its own file when it is done, or the next save does.
	if !obsolete || !s.spillMu.TryLock() {
		return
	}
	if errRemove := within(closeTimeout, func() error {
		defer s.spillMu.Unlock()
		return s.removeObsoleteSpill()
	}); errRemove != nil {
		// A file that stays is harmless: its batches are in the database.
		log.WithError(errRemove).Warn("usage history: remove fallback file")
	}
}

// recordOutcome keeps the health state and logs a failure once a minute.
func (s *Store) recordOutcome(errWrite error) {
	s.mu.Lock()
	previous, now := s.failure, s.now()
	s.failure = errWrite
	report := errWrite != nil && (previous == nil || now.Sub(s.failureLogAt) >= time.Minute)
	if report {
		s.failureLogAt = now
	}
	savedThrough := s.savedThrough
	s.mu.Unlock()
	if report {
		log.WithError(errWrite).WithFields(log.Fields{
			"saved_through": savedThrough.Format(time.RFC3339), "buffered_requests": s.bufferedRequests(),
		}).Error("usage history: not being saved; will retry")
	} else if errWrite == nil && previous != nil {
		log.Info("usage history: saving again")
	}
}

func (s *Store) bufferedRequests() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bufferedRequestsLocked()
}

func (s *Store) bufferedRequestsLocked() int64 {
	var requests int64
	for _, c := range s.pending {
		requests += c.Requests
	}
	for _, b := range s.sealed {
		for _, c := range b.Rows {
			requests += c.Requests
		}
	}
	return requests
}

func (s *Store) write(batches []*batch) error {
	tx, errBegin := s.db.Begin()
	if errBegin != nil {
		return errBegin
	}
	defer func() { _ = tx.Rollback() }()
	for _, b := range batches {
		if errApply := applyBatch(tx, s.session, b); errApply != nil {
			return errApply
		}
	}
	return tx.Commit()
}

// applyBatch adds a batch unless its session already holds it. A commit can
// report an error after the data reached the disk, so retries must check.
func applyBatch(tx *sql.Tx, session string, b *batch) error {
	var applied int64
	if errSeq := tx.QueryRow(`SELECT seq FROM usage_sessions WHERE id = ?`, session).Scan(&applied); errSeq != nil {
		return fmt.Errorf("read recording session: %w", errSeq)
	}
	if applied >= b.Seq {
		return nil
	}
	stmt, errPrepare := tx.Prepare(upsertMinute)
	if errPrepare != nil {
		return errPrepare
	}
	defer func() { _ = stmt.Close() }()
	for key, c := range b.Rows {
		args := append([]any{key.Bucket, key.Provider, key.Model, key.AuthIndex, key.Tier, key.Project}, c.values()...)
		if _, errExec := stmt.Exec(args...); errExec != nil {
			return errExec
		}
	}
	if b.Lost.Requests > 0 {
		if errGap := recordGap(tx, gapDropped, b.Lost.From, b.Lost.To.Add(time.Second), b.Lost.Requests); errGap != nil {
			return errGap
		}
	}
	_, errUpdate := tx.Exec(`UPDATE usage_sessions SET seq = ?, seen = MAX(seen, ?) WHERE id = ?`, b.Seq, b.Through.Unix(), session)
	return errUpdate
}

// compact folds minute rows older than minuteRetention into hourly rows.
func (s *Store) compact() {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if !s.connected() {
		return
	}
	s.setWriting(s.now())
	defer s.setWriting(time.Time{})
	cutoff := s.now().UTC().Add(-minuteRetention).Truncate(time.Hour).Unix()
	tx, errBegin := s.db.Begin()
	if errBegin != nil {
		log.WithError(errBegin).Error("usage history: compaction begin failed")
		return
	}
	_, errInsert := tx.Exec(`INSERT INTO usage_hour (bucket, provider, model, auth_index, tier, project, `+counterColumns+`)
		SELECT (bucket / 3600) * 3600, provider, model, auth_index, tier, project,
			`+counterSums+`
		FROM usage_minute WHERE bucket < ?
		GROUP BY (bucket / 3600) * 3600, provider, model, auth_index, tier, project`+upsertSuffix, cutoff)
	if errInsert != nil {
		_ = tx.Rollback()
		log.WithError(errInsert).Error("usage history: compaction failed")
		return
	}
	if _, errDelete := tx.Exec(`DELETE FROM usage_minute WHERE bucket < ?`, cutoff); errDelete != nil {
		_ = tx.Rollback()
		log.WithError(errDelete).Error("usage history: compaction cleanup failed")
		return
	}
	if errCommit := tx.Commit(); errCommit != nil {
		log.WithError(errCommit).Error("usage history: compaction commit failed")
	}
}

// Row is one aggregated query row.
type Row struct {
	Bucket    time.Time
	Provider  string
	Model     string
	Tier      string
	Project   string
	AuthIndex string
	Summary   bool
	Counters
}

// snapshot is one consistent read of the database and the write buffer.
type snapshot struct {
	rows     []Row
	sessions []recordingSession
	gaps     []recordedGap
}

// readSnapshot returns chart rows at their stored resolution and, when requested,
// range-wide attribution rows. It gives up when the disk does not answer.
func (s *Store) readSnapshot(ctx context.Context, from, to time.Time, breakdown bool) (snapshot, error) {
	if health := s.Health(); !s.connected() && health.Status != HealthOK {
		return snapshot{}, fmt.Errorf("open usage history: %s", health.Error)
	}
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()
	select {
	case <-s.ready:
	case <-ctx.Done():
		return snapshot{}, fmt.Errorf("open usage history: %w", ctx.Err())
	}
	type outcome struct {
		snapshot
		err error
	}
	// A disk call cannot be interrupted, so leave it behind instead of waiting.
	result := make(chan outcome, 1)
	go func() {
		snap, errLoad := s.loadSnapshot(ctx, from, to, breakdown)
		result <- outcome{snap, errLoad}
	}()
	select {
	case out := <-result:
		return out.snapshot, out.err
	case <-ctx.Done():
		return snapshot{}, fmt.Errorf("query usage history: %w", ctx.Err())
	}
}

func (s *Store) loadSnapshot(ctx context.Context, from, to time.Time, breakdown bool) (snap snapshot, err error) {
	// Copy the buffer before reading. The sequence read below tells which of
	// these batches were saved in between, so none is missed or counted twice.
	buffered := s.bufferedBatches()
	tx, errBegin := s.reader.BeginTx(ctx, nil)
	if errBegin != nil {
		return snap, fmt.Errorf("query usage history: %w", errBegin)
	}
	defer func() { _ = tx.Rollback() }()
	var applied int64
	if errSeq := tx.QueryRowContext(ctx, `SELECT seq FROM usage_sessions WHERE id = ?`, s.session).Scan(&applied); errSeq != nil && !errors.Is(errSeq, sql.ErrNoRows) {
		return snap, fmt.Errorf("query usage session: %w", errSeq)
	}
	if snap.sessions, snap.gaps, err = readCoverage(ctx, tx); err != nil {
		return snap, err
	}

	columns := "bucket, provider, model, tier, project, auth_index, " + counterColumns
	query := `WITH rollups AS NOT MATERIALIZED (
		SELECT ` + columns + ` FROM usage_minute WHERE bucket >= ? AND bucket < ?
		UNION ALL
		SELECT ` + columns + ` FROM usage_hour WHERE bucket >= ? AND bucket < ?
	) SELECT bucket, provider, model, tier, '', '', 0, ` + counterSums + `
		FROM rollups GROUP BY bucket, provider, model, tier`
	if breakdown {
		query += ` UNION ALL SELECT 0, provider, model, tier, project, auth_index, 1, ` + counterSums + `
			FROM rollups GROUP BY provider, model, tier, project, auth_index`
	}
	// Compacted usage belongs to the bucket containing its hour start. A row
	// whose hour starts before from was already excluded by chart bucketing.
	args := []any{from.Unix(), to.Unix(), from.Unix(), to.Unix()}
	rows, errQuery := tx.QueryContext(ctx, query, args...)
	if errQuery != nil {
		return snap, fmt.Errorf("query usage history: %w", errQuery)
	}
	defer func() {
		if errClose := rows.Close(); errClose != nil {
			log.WithError(errClose).Debug("usage history: close rows")
		}
	}()
	for rows.Next() {
		var r Row
		var bucket int64
		if errScan := rows.Scan(&bucket, &r.Provider, &r.Model, &r.Tier, &r.Project, &r.AuthIndex, &r.Summary,
			&r.Requests, &r.Failed, &r.UncachedInput, &r.CacheRead, &r.CacheWrite, &r.Output, &r.Reasoning, &r.Unclassified,
			&r.CacheWrite5m, &r.CacheWrite1h); errScan != nil {
			return snap, fmt.Errorf("scan usage history: %w", errScan)
		}
		r.Bucket = time.Unix(bucket, 0).UTC()
		snap.rows = append(snap.rows, r)
	}
	if errRows := rows.Err(); errRows != nil {
		return snap, errRows
	}
	for _, b := range buffered {
		if b.Seq <= applied {
			continue
		}
		for key, c := range b.Rows {
			if key.Bucket < from.Unix() || key.Bucket >= to.Unix() {
				continue
			}
			row := Row{Bucket: time.Unix(key.Bucket, 0).UTC(), Provider: key.Provider, Model: key.Model, Tier: key.Tier, Counters: c}
			snap.rows = append(snap.rows, row)
			if breakdown {
				row.Project, row.AuthIndex, row.Summary = key.Project, key.AuthIndex, true
				snap.rows = append(snap.rows, row)
			}
		}
	}
	return snap, nil
}

// bufferedBatches returns the unsaved batches, with pending usage numbered as
// it will be when it is sealed.
func (s *Store) bufferedBatches() []*batch {
	s.mu.Lock()
	defer s.mu.Unlock()
	batches := slices.Clone(s.sealed)
	if len(s.pending) > 0 || s.lost.Requests > 0 {
		batches = append(batches, &batch{Seq: s.seq + 1, Through: s.now(), Rows: maps.Clone(s.pending), Lost: s.lost})
	}
	return batches
}
