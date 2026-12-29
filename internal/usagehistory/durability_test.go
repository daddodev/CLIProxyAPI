package usagehistory

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

var testHour = time.Date(2026, 12, 28, 8, 0, 0, 0, time.UTC)

// testClock is a manual clock for one goroutine-safe store under test.
type testClock struct{ at time.Time }

func (c *testClock) now() time.Time { return c.at }

// openManualStore connects a store without its background writer, so a test
// decides when it writes. Its clock never moves on its own.
func openManualStore(t *testing.T, path, fallbackDir string, clock *testClock) *Store {
	t.Helper()
	store, errStore := newStore(path, fallbackDir, clock.now)
	if errStore != nil {
		t.Fatal(errStore)
	}
	t.Cleanup(store.closeDatabases)
	return store
}

func mustFlush(t *testing.T, store *Store) {
	t.Helper()
	if errFlush := store.flush(); errFlush != nil {
		t.Fatalf("flush: %v", errFlush)
	}
}

func execSQL(t *testing.T, store *Store, statement string) {
	t.Helper()
	if _, errExec := store.db.Exec(statement); errExec != nil {
		t.Fatalf("%s: %v", statement, errExec)
	}
}

const (
	breakWrites  = `CREATE TRIGGER fail_writes BEFORE INSERT ON usage_minute BEGIN SELECT RAISE(ABORT, 'disk failure'); END`
	repairWrites = `DROP TRIGGER fail_writes`
)

func addRequests(store *Store, at time.Time, requests int64) {
	store.add(at, "claude", "claude-opus-4-5", "a1", TierStandard, "", Counters{Requests: requests, Output: 10 * requests})
}

func hourHistory(t *testing.T, store *Store, hours int) *HistoryResult {
	t.Helper()
	result, errHistory := store.History(t.Context(), HistoryQuery{
		Granularity: GranularityHour, From: testHour, To: testHour.Add(time.Duration(hours) * time.Hour), Breakdown: true,
	}, testRates())
	if errHistory != nil {
		t.Fatalf("history: %v", errHistory)
	}
	return result
}

func coverageStatus(bucket Bucket) string {
	if bucket.Coverage == nil {
		return ""
	}
	return bucket.Coverage.Status
}

func TestFailedWritesStayVisibleAndAreSavedOnce(t *testing.T) {
	clock := &testClock{testHour}
	store := openManualStore(t, filepath.Join(t.TempDir(), "usage.db"), "", clock)
	mustFlush(t, store)
	addRequests(store, testHour, 1)
	mustFlush(t, store)
	execSQL(t, store, breakWrites)

	clock.at = testHour.Add(10 * time.Minute)
	addRequests(store, clock.at, 2)
	for range 3 {
		if store.flush() == nil {
			t.Fatal("flush must report a failed write")
		}
	}
	// This usage arrives while the first batch is waiting for its retry.
	addRequests(store, clock.at, 4)

	result := hourHistory(t, store, 1)
	if result.Totals.Requests != 7 || result.Breakdown.Accounts[0].Requests != 7 {
		t.Fatalf("unsaved usage must stay in the results: %+v", result.Totals)
	}
	if result.Health.Status != HealthNotSaving || result.Health.BufferedRequests != 6 || result.Health.Error == "" || !result.Health.SavedThrough.Equal(testHour) {
		t.Fatalf("unexpected health: %+v", result.Health)
	}
	if got := result.Buckets[0].Coverage; got == nil || got.Status != CoverageUnsaved || got.Seconds != 600 {
		t.Fatalf("coverage = %+v, want 600 unsaved seconds", got)
	}

	execSQL(t, store, repairWrites)
	mustFlush(t, store)
	mustFlush(t, store)
	result = hourHistory(t, store, 1)
	if result.Totals.Requests != 7 || result.Health.Status != HealthOK || result.Health.BufferedRequests != 0 || result.Buckets[0].Coverage != nil {
		t.Fatalf("after recovery: totals=%+v health=%+v coverage=%+v", result.Totals, result.Health, result.Buckets[0].Coverage)
	}
}

func TestRetryAfterUnreportedCommitDoesNotCountTwice(t *testing.T) {
	store := openManualStore(t, filepath.Join(t.TempDir(), "usage.db"), "", &testClock{testHour})
	mustFlush(t, store)
	addRequests(store, testHour, 3)
	// The commit reaches the disk, but the writer never learns about it.
	if errWrite := store.write(store.seal(false)); errWrite != nil {
		t.Fatal(errWrite)
	}
	if got := hourHistory(t, store, 1).Totals.Requests; got != 3 {
		t.Fatalf("requests before the retry = %d, want 3", got)
	}
	mustFlush(t, store)
	if got := hourHistory(t, store, 1).Totals.Requests; got != 3 {
		t.Fatalf("requests after the retry = %d, want 3", got)
	}
}

func TestStalledWriteIsReportedWithoutBlockingQueries(t *testing.T) {
	clock := &testClock{testHour}
	store := openManualStore(t, filepath.Join(t.TempDir(), "usage.db"), "", clock)
	mustFlush(t, store)
	addRequests(store, testHour, 1)
	mustFlush(t, store)
	// Hold the only writer connection, as a hung disk call would.
	stuck, errBegin := store.db.Begin()
	if errBegin != nil {
		t.Fatal(errBegin)
	}
	store.setWriting(clock.at)
	addRequests(store, testHour, 2)
	clock.at = clock.at.Add(stallAfter + time.Second)

	result := hourHistory(t, store, 1)
	if result.Totals.Requests != 3 || result.Health.Status != HealthNotSaving {
		t.Fatalf("totals=%+v health=%+v", result.Totals, result.Health)
	}
	if errRollback := stuck.Rollback(); errRollback != nil {
		t.Fatal(errRollback)
	}
}

func TestFullBufferIsBoundedAndRecordsTheLoss(t *testing.T) {
	store := openManualStore(t, filepath.Join(t.TempDir(), "usage.db"), "", &testClock{testHour})
	mustFlush(t, store)
	for i := range maxPending + 5 {
		store.add(testHour, "claude", fmt.Sprintf("m%d", i), "a1", TierStandard, "", Counters{Requests: 1})
	}
	if len(store.pending) != maxPending || store.Health().LostRequests != 5 {
		t.Fatalf("pending=%d health=%+v", len(store.pending), store.Health())
	}
	clear(store.pending) // Writing every row would only slow the test down.
	mustFlush(t, store)
	result := hourHistory(t, store, 1)
	if coverageStatus(result.Buckets[0]) != CoverageMissing || len(result.Gaps) != 1 || result.Gaps[0].Requests != 5 {
		t.Fatalf("dropped usage must be marked as missing: %+v", result.Gaps)
	}
}

// TestRestartAfterDiskFailure repeats the incident of 28 December: the disk
// turns read-only, the proxy keeps serving, and the pod is replaced hours later.
func TestRestartAfterDiskFailure(t *testing.T) {
	for _, tc := range []struct {
		name         string
		withFallback bool
		wantRequests int64
		wantStatus   string
	}{
		{"without fallback the lost hours are marked", false, 1, CoverageMissing},
		{"with fallback nothing is lost", true, 6, CoverageOffline},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, fallbackDir := filepath.Join(t.TempDir(), "usage.db"), ""
			if tc.withFallback {
				fallbackDir = filepath.Join(t.TempDir(), "fallback")
			}
			clock := &testClock{testHour}
			first := openManualStore(t, path, fallbackDir, clock)
			mustFlush(t, first)
			addRequests(first, testHour, 1)
			mustFlush(t, first)
			execSQL(t, first, breakWrites)
			clock.at = testHour.Add(90 * time.Minute)
			addRequests(first, clock.at, 5)
			first.finalFlush()
			close(first.done)
			errClose := first.Close()
			if (errClose == nil) != tc.withFallback {
				t.Fatalf("close error = %v", errClose)
			}

			clock.at = testHour.Add(3*time.Hour + 30*time.Minute)
			for restart := range 2 {
				second := openManualStore(t, path, fallbackDir, clock)
				if _, errDrop := second.db.Exec(`DROP TRIGGER IF EXISTS fail_writes`); errDrop != nil {
					t.Fatal(errDrop)
				}
				mustFlush(t, second)
				result := hourHistory(t, second, 4)
				if result.Totals.Requests != tc.wantRequests {
					t.Fatalf("restart %d: requests = %d, want %d", restart, result.Totals.Requests, tc.wantRequests)
				}
				// Nobody used the third hour, but only the coverage can tell.
				if got := coverageStatus(result.Buckets[2]); got != tc.wantStatus {
					t.Fatalf("restart %d: hour 2 coverage = %q, want %q", restart, got, tc.wantStatus)
				}
				second.closeDatabases()
			}
			if tc.withFallback {
				left, errGlob := filepath.Glob(filepath.Join(fallbackDir, "*"))
				if errGlob != nil || len(left) != 0 {
					t.Fatalf("fallback files left behind: %v %v", left, errGlob)
				}
			}
		})
	}
}

func TestKilledProcessReplaysPeriodicFallbackOnce(t *testing.T) {
	path, fallbackDir := filepath.Join(t.TempDir(), "usage.db"), t.TempDir()
	clock := &testClock{testHour}
	first := openManualStore(t, path, fallbackDir, clock)
	mustFlush(t, first)
	execSQL(t, first, breakWrites)
	addRequests(first, testHour, 2)
	if first.flush() == nil {
		t.Fatal("write must fail")
	}
	addRequests(first, testHour, 3)
	clock.at = testHour.Add(time.Hour)
	if errSpill := first.spill(false); errSpill != nil {
		t.Fatal(errSpill)
	}
	kept, errRead := os.ReadFile(first.spillPath())
	if errRead != nil {
		t.Fatal(errRead)
	}
	execSQL(t, first, repairWrites)
	first.closeDatabases() // No Close: the process was killed.

	clock.at = testHour.Add(3 * time.Hour)
	for replay := range 2 {
		// The second round repeats the file, as if deleting it had failed.
		if errWrite := os.WriteFile(first.spillPath(), kept, 0o600); errWrite != nil {
			t.Fatal(errWrite)
		}
		store := openManualStore(t, path, fallbackDir, clock)
		mustFlush(t, store)
		result := hourHistory(t, store, 4)
		if result.Totals.Requests != 5 {
			t.Fatalf("replay %d: requests = %d, want 5", replay, result.Totals.Requests)
		}
		if coverageStatus(result.Buckets[0]) != "" || coverageStatus(result.Buckets[1]) != CoverageMissing {
			t.Fatalf("replay %d: only time after the last fallback write is missing: %+v", replay, result.Gaps)
		}
		store.closeDatabases()
	}
}

func TestServiceStoreRecordsBeforeTheDatabaseIsReachable(t *testing.T) {
	root := t.TempDir()
	blocked := filepath.Join(root, "volume")
	if errWrite := os.WriteFile(blocked, nil, 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	store := openManualStore(t, filepath.Join(blocked, "usage.db"), "", &testClock{testHour})
	addRequests(store, testHour, 2)
	if store.flush() == nil {
		t.Fatal("the database directory cannot exist yet")
	}
	if health := store.Health(); health.Status != HealthNotSaving || health.BufferedRequests != 2 {
		t.Fatalf("unexpected health: %+v", health)
	}
	if _, errHistory := store.History(t.Context(), HistoryQuery{Granularity: GranularityHour, From: testHour, To: testHour.Add(time.Hour)}, nil); errHistory == nil {
		t.Fatal("an unreachable database must not look like an empty history")
	}
	if errRemove := os.Remove(blocked); errRemove != nil {
		t.Fatal(errRemove)
	}
	mustFlush(t, store)
	if got := hourHistory(t, store, 1).Totals.Requests; got != 2 {
		t.Fatalf("requests = %d, want 2", got)
	}
}

func TestCleanRestartIsNotMissingData(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.db")
	clock := &testClock{testHour}
	for range 2 {
		store := openManualStore(t, path, "", clock)
		mustFlush(t, store)
		clock.at = clock.at.Add(20 * time.Minute)
		close(store.done)
		if errClose := store.Close(); errClose != nil {
			t.Fatal(errClose)
		}
		clock.at = clock.at.Add(2 * time.Minute)
	}
	store := openManualStore(t, path, "", clock)
	mustFlush(t, store)
	got := hourHistory(t, store, 1).Buckets[0].Coverage
	if got == nil || got.Status != CoverageOffline || got.Seconds != 240 {
		t.Fatalf("coverage = %+v, want 240 offline seconds", got)
	}
}

func TestIdleHoursStayCovered(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.db")
	clock := &testClock{testHour}
	store := openManualStore(t, path, "", clock)
	mustFlush(t, store)
	for range 180 {
		clock.at = clock.at.Add(time.Minute)
		mustFlush(t, store)
	}
	store.closeDatabases() // Killed while idle.
	clock.at = clock.at.Add(time.Minute)
	second := openManualStore(t, path, "", clock)
	mustFlush(t, second)
	result := hourHistory(t, second, 3)
	for i, bucket := range result.Buckets {
		if bucket.Coverage != nil {
			t.Fatalf("idle hour %d is reported as %+v", i, bucket.Coverage)
		}
	}
}

func TestTurningHistoryOffLeavesAGap(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.db")
	cfg := &config.Config{}
	cfg.UsageHistory.Path = path
	// A fresh price file keeps the test off the network.
	if errWrite := os.WriteFile(filepath.Join(filepath.Dir(path), pricingCacheFileName),
		[]byte(`{"m": {"input_cost_per_token": 1, "output_cost_per_token": 1}}`), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	disabled := &config.Config{}
	disabled.UsageHistory.Disabled = true
	Start(cfg)
	t.Cleanup(Shutdown)
	first := Current()
	<-first.ready
	Configure(disabled)
	if Current() != nil {
		t.Fatal("history must be off")
	}
	db, errOpen := sql.Open("sqlite", path)
	if errOpen != nil {
		t.Fatal(errOpen)
	}
	defer func() { _ = db.Close() }()
	var clean bool
	if errScan := db.QueryRow(`SELECT clean FROM usage_sessions`).Scan(&clean); errScan != nil || clean {
		t.Fatalf("clean = %v, err = %v; the proxy still serves requests", clean, errScan)
	}
}

func TestCacheWriteSplitMigrationKeepsOldRowsUnknown(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	db, errOpen := sql.Open("sqlite", path)
	if errOpen != nil {
		t.Fatal(errOpen)
	}
	oldTable := ` (bucket INTEGER NOT NULL, provider TEXT NOT NULL, model TEXT NOT NULL, auth_index TEXT NOT NULL, tier TEXT NOT NULL,
		project TEXT NOT NULL DEFAULT '', requests INTEGER NOT NULL DEFAULT 0, failed INTEGER NOT NULL DEFAULT 0,
		uncached_input INTEGER NOT NULL DEFAULT 0, cache_read INTEGER NOT NULL DEFAULT 0, cache_write INTEGER NOT NULL DEFAULT 0,
		output INTEGER NOT NULL DEFAULT 0, reasoning INTEGER NOT NULL DEFAULT 0, unclassified INTEGER NOT NULL DEFAULT 0,
		PRIMARY KEY (bucket, provider, model, auth_index, tier, project)) WITHOUT ROWID`
	oldInsert := ` (bucket, provider, model, auth_index, tier, project, requests, cache_write) VALUES (?, 'claude', 'claude-opus-4-5', 'a1', 'standard', 'web', 1, 1000)
		ON CONFLICT (bucket, provider, model, auth_index, tier, project) DO UPDATE SET requests = requests + 1, cache_write = cache_write + 1000`
	for _, table := range []string{"usage_minute", "usage_hour"} {
		if _, errCreate := db.Exec(`CREATE TABLE ` + table + oldTable); errCreate != nil {
			t.Fatal(errCreate)
		}
		if _, errInsert := db.Exec(`INSERT INTO `+table+oldInsert, testHour.Unix()); errInsert != nil {
			t.Fatal(errInsert)
		}
	}

	rates := testRates()
	rate := rates["claude-opus-4-5"]
	rate.Standard.CacheWrite1h = 10e-6
	rates["claude-opus-4-5"] = rate
	var store *Store
	for range 2 { // Migrating twice must change nothing.
		store = openManualStore(t, path, "", &testClock{testHour.Add(time.Hour)})
		mustFlush(t, store)
	}
	store.add(testHour, "claude", "claude-opus-4-5", "a1", TierStandard, "web", Counters{Requests: 1, CacheWrite: 300, CacheWrite5m: 100, CacheWrite1h: 200})
	mustFlush(t, store)
	result, errHistory := store.History(t.Context(), HistoryQuery{Granularity: GranularityHour, From: testHour, To: testHour.Add(time.Hour)}, rates)
	if errHistory != nil {
		t.Fatal(errHistory)
	}
	total := result.Totals
	if total.Requests != 3 || total.CacheWriteTokens != 2300 || total.CacheWrite5m != 100 || total.CacheWrite1h != 200 || total.AssumedCacheWriteTokens != 2000 {
		t.Fatalf("unexpected totals: %+v", total)
	}
	if want := 2100*6.25e-6 + 200*10e-6; !approx(total.CostUSD, want) || !approx(total.CostMaxUSD, want+2000*3.75e-6) {
		t.Fatalf("cost = %v to %v, want %v", total.CostUSD, total.CostMaxUSD, want)
	}
	if coverageStatus(result.Buckets[0]) != CoverageUntracked {
		t.Fatalf("usage before the migration has unknown coverage, got %+v", result.Buckets[0].Coverage)
	}
	// A rolled-back binary does not know the new columns.
	if _, errInsert := db.Exec(`INSERT INTO usage_minute`+oldInsert, testHour.Unix()); errInsert != nil {
		t.Fatalf("an older binary can no longer write: %v", errInsert)
	}
	if errClose := db.Close(); errClose != nil {
		t.Fatal(errClose)
	}
}

func TestOneHourCacheWritePrices(t *testing.T) {
	table, errParse := ParseRateTable([]byte(`{
		"claude-opus-5-6": {"input_cost_per_token": 4e-6, "output_cost_per_token": 2e-5, "cache_read_input_token_cost": 2e-7,
			"cache_creation_input_token_cost": 5e-6, "cache_creation_input_token_cost_above_1hr": 8e-6, "provider_specific_entry": {"fast": 2}},
		"no-1h-price": {"input_cost_per_token": 4e-6, "output_cost_per_token": 2e-5, "cache_creation_input_token_cost": 5e-6}
	}`))
	if errParse != nil {
		t.Fatal(errParse)
	}
	writes := Counters{CacheWrite: 1e6, CacheWrite5m: 1e5, CacheWrite1h: 9e5}
	for _, tc := range []struct {
		model, tier string
		counters    Counters
		want, extra float64
		assumed     int64
	}{
		{"claude-opus-5-6", TierStandard, writes, 0.5 + 7.2, 0, 0},
		{"claude-opus-5-6", TierFast, writes, 1 + 14.4, 0, 0},
		{"claude-opus-5-6", TierStandard, Counters{CacheWrite: 1e6}, 5, 3, 1e6},
		{"no-1h-price", TierStandard, writes, 5, 0, 9e5},
		{"no-1h-price", TierStandard, Counters{CacheWrite: 1e6}, 5, 0, 0},
	} {
		cost, ok := table.Cost(tc.model, tc.tier, tc.counters)
		if !ok || !approx(cost.CacheWrite, tc.want) || !approx(cost.extra, tc.extra) || cost.assumedWrites != tc.assumed {
			t.Errorf("%s %s %+v: got %+v", tc.model, tc.tier, tc.counters, cost)
		}
	}
}

func TestPluginRecordsCacheWriteLifetimes(t *testing.T) {
	store := openManualStore(t, filepath.Join(t.TempDir(), "usage.db"), "", &testClock{testHour})
	mustFlush(t, store)
	currentMu.Lock()
	current = store
	currentMu.Unlock()
	t.Cleanup(func() {
		currentMu.Lock()
		current = nil
		currentMu.Unlock()
	})
	for _, split := range [][2]*int64{
		{coreusage.Int64Ptr(20), coreusage.Int64Ptr(30)},
		{nil, nil},                    // The provider did not report lifetimes.
		{nil, coreusage.Int64Ptr(51)}, // Inconsistent with the total.
	} {
		plugin{}.HandleUsage(t.Context(), coreusage.Record{
			Provider: "claude", Model: "claude-opus-4-5", RequestedAt: testHour,
			Detail: coreusage.Detail{
				CacheCreation5mTokens: split[0], CacheCreation1hTokens: split[1],
				TokenBreakdown: coreusage.NewIndependentTokenBreakdown(100, 1000, 50, 200, 30, 1380),
			},
		})
	}
	total := hourHistory(t, store, 1).Totals
	if total.CacheWriteTokens != 150 || total.CacheWrite5m != 20 || total.CacheWrite1h != 30 {
		t.Fatalf("unexpected lifetimes: %+v", total)
	}
}

func TestReadHistoryLeavesTheDatabaseAlone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.db")
	store := openManualStore(t, path, "", &testClock{testHour})
	mustFlush(t, store)
	addRequests(store, testHour, 2)
	mustFlush(t, store)
	store.closeDatabases()
	before, errRead := os.ReadFile(path)
	if errRead != nil {
		t.Fatal(errRead)
	}
	result, errHistory := ReadHistory(context.Background(), path, HistoryQuery{Granularity: GranularityHour, From: testHour, To: testHour.Add(time.Hour)}, nil)
	if errHistory != nil || result.Totals.Requests != 2 {
		t.Fatalf("result = %+v, err = %v", result, errHistory)
	}
	after, errRead := os.ReadFile(path)
	if errRead != nil || string(before) != string(after) {
		t.Fatalf("the database changed: %v", errRead)
	}
	if files, errGlob := filepath.Glob(path + "*"); errGlob != nil || len(files) != 1 {
		t.Fatalf("reading left files behind: %v", files)
	}
}
