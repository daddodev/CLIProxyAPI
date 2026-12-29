package usagehistory

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func claudeSplitLine(id string, at time.Time, fiveMinutes, oneHour int) string {
	return fmt.Sprintf(`{"type":"assistant","timestamp":%q,"requestId":"req-%s","message":{"id":%q,"model":"claude-opus-4-5","usage":{"input_tokens":10,"cache_creation_input_tokens":%d,"cache_creation":{"ephemeral_5m_input_tokens":%d,"ephemeral_1h_input_tokens":%d},"output_tokens":40}}}`,
		at.Format(time.RFC3339Nano), id, id, fiveMinutes+oneHour, fiveMinutes, oneHour)
}

func TestRecoveryFillsALostPeriodOnce(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "usage.db")
	lostFrom, lostTo := testHour.Add(10*time.Minute+20*time.Second), testHour.Add(3*time.Hour)
	store := openManualStore(t, path, "", &testClock{testHour})
	mustFlush(t, store)
	addRequests(store, testHour.Add(10*time.Minute), 1)
	addRequests(store, lostTo, 1)
	mustFlush(t, store)
	writeTranscript(t, root, "claude/a.jsonl",
		claudeSplitLine("saved", testHour.Add(10*time.Minute+12*time.Second), 0, 100),
		claudeSplitLine("lost-1", lostFrom, 0, 100),
		claudeSplitLine("lost-1", lostFrom.Add(time.Second), 0, 100),
		claudeSplitLine("lost-2", testHour.Add(2*time.Hour), 30, 70),
		claudeSplitLine("after", lostTo, 0, 100))
	writeTranscript(t, root, "claude/copy.jsonl", claudeSplitLine("lost-2", testHour.Add(2*time.Hour), 30, 70))
	// Untouched since before the period, so it is not even read.
	old := writeTranscript(t, root, "claude/old.jsonl", "malformed \"usage\"")
	if errTimes := os.Chtimes(old, lostFrom.Add(-time.Minute), lostFrom.Add(-time.Minute)); errTimes != nil {
		t.Fatal(errTimes)
	}
	opts := ImportOptions{Sources: []ImportSource{{"claude", filepath.Join(root, "claude")}}, From: lostFrom, To: lostTo}

	for _, run := range []struct {
		dry                  bool
		imported, inDatabase int64
	}{{true, 2, 2}, {false, 2, 4}, {false, 0, 4}, {true, 0, 4}} {
		opts.DryRun = run.dry
		result, errImport := Import(context.Background(), path, opts)
		if errImport != nil || result.Imported != run.imported || result.Files != 2 || result.Malformed != 0 {
			t.Fatalf("run %+v: result = %+v, err = %v", run, result, errImport)
		}
		if got := hourHistory(t, store, 4).Totals.Requests; got != run.inDatabase {
			t.Fatalf("run %+v: requests = %d", run, got)
		}
	}

	result := hourHistory(t, store, 4)
	if result.Totals.CacheWrite1h != 170 || result.Totals.CacheWrite5m != 30 {
		t.Fatalf("cache lifetimes were not imported: %+v", result.Totals)
	}
	for i, want := range []string{CoverageRecovered, CoverageRecovered, CoverageRecovered, ""} {
		if got := coverageStatus(result.Buckets[i]); got != want {
			t.Fatalf("hour %d coverage = %q, want %q", i, got, want)
		}
	}
}

func TestRecoveryRefusesRecordedPeriods(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "usage.db")
	store := openManualStore(t, path, "", &testClock{testHour})
	mustFlush(t, store)
	addRequests(store, testHour.Add(30*time.Minute), 1)
	mustFlush(t, store)
	source := writeTranscript(t, root, "a.jsonl", claudeSplitLine("one", testHour.Add(20*time.Minute), 0, 1))
	for name, opts := range map[string]ImportOptions{
		"live usage inside": {From: testHour, To: testHour.Add(time.Hour)},
		"reversed":          {From: testHour.Add(time.Hour), To: testHour},
		"open end":          {From: testHour},
		"in the future":     {From: testHour, To: time.Now().Add(time.Hour)},
		"with cutoff":       {From: testHour, To: testHour.Add(time.Minute), Before: testHour},
	} {
		opts.Sources = []ImportSource{{"claude", source}}
		for _, dry := range []bool{true, false} {
			opts.DryRun = dry
			if result, errImport := Import(context.Background(), path, opts); errImport == nil || result.Imported != 0 {
				t.Errorf("%s (dry=%v): result = %+v, err = %v", name, dry, result, errImport)
			}
		}
	}
	if got := hourHistory(t, store, 1).Totals.Requests; got != 1 {
		t.Fatalf("requests = %d, want 1", got)
	}
}

func TestReconcileReportsHoursByModel(t *testing.T) {
	root := t.TempDir()
	store := openManualStore(t, filepath.Join(root, "usage.db"), "", &testClock{testHour})
	mustFlush(t, store)
	var lines []string
	request := func(id string, at time.Time) { lines = append(lines, claudeSplitLine(id, at, 0, 50)) }
	record := func(at time.Time, requests int64) {
		store.add(at, "claude", "claude-opus-4-5", "a1", TierStandard, "", Counters{Requests: requests, Output: 100 * requests})
	}
	for i := range 10 {
		request(fmt.Sprintf("a%d", i), testHour.Add(time.Duration(i)*time.Minute))       // Recorded.
		request(fmt.Sprintf("b%d", i), testHour.Add(time.Duration(60+i)*time.Minute))    // Lost completely.
		request(fmt.Sprintf("c%d", i), testHour.Add(time.Duration(120+i)*time.Minute))   // Other clients add more.
		request(fmt.Sprintf("d%d", i), testHour.Add(time.Duration(180+5*i)*time.Minute)) // One started an hour earlier.
	}
	record(testHour, 10)
	record(testHour.Add(2*time.Hour), 20)
	record(testHour.Add(3*time.Hour), 9)
	mustFlush(t, store)
	writeTranscript(t, root, "claude/a.jsonl", append(lines, lines...)...)

	result, errReconcile := Reconcile(t.Context(), hourHistory(t, store, 4), []ImportSource{{"claude", filepath.Join(root, "claude")}}, testRates(), 0.05)
	if errReconcile != nil {
		t.Fatal(errReconcile)
	}
	var verdicts []string
	for _, row := range result.Rows {
		verdicts = append(verdicts, row.Verdict)
	}
	if got := strings.Join(verdicts, " "); got != "ok short extra ok" || result.Short != 1 {
		t.Fatalf("verdicts = %q, short = %d", got, result.Short)
	}
	if result.Transcripts.Requests != 40 || result.History.Requests != 39 || result.Transcripts.CacheWrite1h != 2000 || result.Transcripts.CostUSD <= 0 {
		t.Fatalf("unexpected totals: %+v", result)
	}
}

func TestInterruptedRecoveryStaysMissing(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "usage.db")
	clock := &testClock{testHour}
	first := openManualStore(t, path, "", clock)
	mustFlush(t, first)
	first.closeDatabases()
	clock.at = testHour.Add(3 * time.Hour)
	store := openManualStore(t, path, "", clock)
	mustFlush(t, store)
	var lines []string
	for i := range importBatchSize {
		lines = append(lines, claudeSplitLine(fmt.Sprintf("a%d", i), testHour.Add(5*time.Minute), 0, 50))
	}
	writeTranscript(t, root, "claude/a.jsonl", lines...)
	writeTranscript(t, root, "claude/b.jsonl", claudeSplitLine("late", testHour.Add(2*time.Hour), 0, 50))
	opts := ImportOptions{Sources: []ImportSource{{"claude", filepath.Join(root, "claude")}}, From: testHour, To: testHour.Add(3 * time.Hour)}
	if _, errTrigger := store.db.Exec(fmt.Sprintf(`CREATE TRIGGER interrupt BEFORE INSERT ON usage_minute WHEN NEW.bucket >= %d
		BEGIN SELECT RAISE(ABORT, 'interrupted'); END`, testHour.Add(2*time.Hour).Unix())); errTrigger != nil {
		t.Fatal(errTrigger)
	}
	// The history is more than a week old on some clocks, so cover both tables.
	if _, errTrigger := store.db.Exec(fmt.Sprintf(`CREATE TRIGGER interrupt_hour BEFORE INSERT ON usage_hour WHEN NEW.bucket >= %d
		BEGIN SELECT RAISE(ABORT, 'interrupted'); END`, testHour.Add(2*time.Hour).Unix())); errTrigger != nil {
		t.Fatal(errTrigger)
	}
	if result, errImport := Import(context.Background(), path, opts); errImport == nil || result.Imported != importBatchSize {
		t.Fatalf("import = %+v, err = %v", result, errImport)
	}
	if got := coverageStatus(hourHistory(t, store, 3).Buckets[1]); got != CoverageMissing {
		t.Fatalf("coverage after an interrupted recovery = %q", got)
	}
	execSQL(t, store, `DROP TRIGGER interrupt`)
	execSQL(t, store, `DROP TRIGGER interrupt_hour`)
	if result, errImport := Import(context.Background(), path, opts); errImport != nil || result.Imported != 1 {
		t.Fatalf("import = %+v, err = %v", result, errImport)
	}
	result := hourHistory(t, store, 3)
	if result.Totals.Requests != importBatchSize+1 || coverageStatus(result.Buckets[1]) != CoverageRecovered {
		t.Fatalf("requests = %d, coverage = %+v", result.Totals.Requests, result.Buckets[1].Coverage)
	}
}

func TestReconcileReportsASmallLostHour(t *testing.T) {
	root := t.TempDir()
	store := openManualStore(t, filepath.Join(root, "usage.db"), "", &testClock{testHour})
	mustFlush(t, store)
	addRequests(store, testHour, 200) // Other clients leave a large surplus.
	mustFlush(t, store)
	source := writeTranscript(t, root, "a.jsonl", claudeSplitLine("one", testHour.Add(80*time.Minute), 0, 50), claudeSplitLine("two", testHour.Add(81*time.Minute), 0, 50))
	result, errReconcile := Reconcile(t.Context(), hourHistory(t, store, 2), []ImportSource{{"claude", source}}, testRates(), 0.05)
	if errReconcile != nil || result.Short != 1 {
		t.Fatalf("result = %+v, err = %v", result, errReconcile)
	}
}

func TestGapsAreClippedToTheRange(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.db")
	clock := &testClock{testHour}
	first := openManualStore(t, path, "", clock)
	mustFlush(t, first)
	first.closeDatabases()
	clock.at = testHour.Add(15*time.Hour + 30*time.Minute)
	second := openManualStore(t, path, "", clock)
	mustFlush(t, second)
	from := testHour.Add(15 * time.Hour)
	result, errHistory := second.History(t.Context(), HistoryQuery{Granularity: GranularityHour, From: from, To: from.Add(time.Hour)}, nil)
	if errHistory != nil {
		t.Fatal(errHistory)
	}
	if len(result.Gaps) != 1 || !result.Gaps[0].From.Equal(from) || !result.Gaps[0].To.Equal(clock.at) {
		t.Fatalf("gaps = %+v, want only the half hour in range", result.Gaps)
	}
}

func TestRunningRecoveryStopsWhenLiveUsageAppears(t *testing.T) {
	store := openManualStore(t, filepath.Join(t.TempDir(), "usage.db"), "", &testClock{testHour})
	mustFlush(t, store)
	from := testHour
	opts := ImportOptions{From: from, To: testHour.Add(time.Hour)}
	result := ImportResult{From: &from}
	batch := func(id string) error {
		return importBatch(t.Context(), store.db, []importRecord{{
			id: id, at: testHour.Add(10 * time.Minute), provider: "claude", model: "m", tier: TierStandard, counters: Counters{Requests: 1},
		}}, opts, true, &result)
	}
	if errBatch := batch("first"); errBatch != nil {
		t.Fatal(errBatch)
	}
	// Another process replays its fallback file between two batches.
	addRequests(store, testHour.Add(10*time.Minute), 5)
	mustFlush(t, store)
	if errBatch := batch("second"); errBatch == nil || result.Imported != 1 {
		t.Fatalf("imported = %d, err = %v", result.Imported, errBatch)
	}
}

func TestReadHistoryFollowsALink(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.db")
	store := openManualStore(t, path, "", &testClock{testHour})
	mustFlush(t, store)
	addRequests(store, testHour, 7) // Still only in the write-ahead log.
	mustFlush(t, store)
	link := filepath.Join(t.TempDir(), "link.db")
	if errLink := os.Symlink(path, link); errLink != nil {
		t.Skip(errLink)
	}
	result, errHistory := ReadHistory(t.Context(), link, HistoryQuery{Granularity: GranularityHour, From: testHour, To: testHour.Add(time.Hour)}, nil)
	if errHistory != nil || result.Totals.Requests != 7 {
		t.Fatalf("result = %+v, err = %v", result, errHistory)
	}
}
