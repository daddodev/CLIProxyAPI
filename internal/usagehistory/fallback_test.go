package usagehistory

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/google/uuid"
)

// A rolling update starts a second process while the first still serves.
func TestReplayByAnotherProcessLosesNothing(t *testing.T) {
	path, dir := filepath.Join(t.TempDir(), "usage.db"), t.TempDir()
	clock := &testClock{testHour}
	old := openManualStore(t, path, dir, clock)
	mustFlush(t, old)
	execSQL(t, old, breakWrites)
	addRequests(old, testHour, 2)
	if old.flush() == nil {
		t.Fatal("write must fail")
	}
	addRequests(old, testHour, 3)
	if errSpill := old.spill(false); errSpill != nil {
		t.Fatal(errSpill)
	}
	execSQL(t, old, repairWrites)
	replacement := openManualStore(t, path, dir, clock)
	mustFlush(t, replacement)
	if got := hourHistory(t, replacement, 1).Totals.Requests; got != 5 {
		t.Fatalf("requests after the replay = %d, want 5", got)
	}
	addRequests(old, testHour, 4)
	mustFlush(t, old)
	if got := hourHistory(t, replacement, 1).Totals.Requests; got != 9 {
		t.Fatalf("requests = %d, want 9", got)
	}
}

func TestReplaySkipsAPeriodRecoveredFromTranscripts(t *testing.T) {
	root := t.TempDir()
	path, dir := filepath.Join(root, "usage.db"), filepath.Join(root, "node1")
	clock := &testClock{testHour}
	first := openManualStore(t, path, dir, clock)
	mustFlush(t, first)
	execSQL(t, first, breakWrites)
	clock.at = testHour.Add(10 * time.Minute)
	addRequests(first, clock.at, 1)
	if errSpill := first.spill(false); errSpill != nil {
		t.Fatal(errSpill)
	}
	execSQL(t, first, repairWrites)
	first.closeDatabases()

	clock.at = testHour.Add(2 * time.Hour)
	elsewhere := openManualStore(t, path, filepath.Join(root, "node2"), clock)
	mustFlush(t, elsewhere)
	source := writeTranscript(t, root, "claude/a.jsonl", claudeSplitLine("x", testHour.Add(10*time.Minute+5*time.Second), 0, 1))
	if result, errImport := Import(context.Background(), path, ImportOptions{
		Sources: []ImportSource{{"claude", source}}, From: testHour.Add(time.Second), To: testHour.Add(2 * time.Hour),
	}); errImport != nil || result.Imported != 1 {
		t.Fatalf("import = %+v, err = %v", result, errImport)
	}

	for range 2 {
		back := openManualStore(t, path, dir, clock)
		mustFlush(t, back)
		if got := hourHistory(t, back, 1).Totals.Requests; got != 1 {
			t.Fatalf("one request is stored %d times", got)
		}
		if skipped, _ := filepath.Glob(filepath.Join(dir, "*.skipped")); len(skipped) != 1 {
			t.Fatalf("the skipped file must be kept, found %v", skipped)
		}
	}
}

func TestConcurrentFallbackWritesKeepTheNewestUsage(t *testing.T) {
	store := openManualStore(t, filepath.Join(t.TempDir(), "usage.db"), t.TempDir(), &testClock{testHour})
	fill := func(from, to int) {
		for i := from; i < to; i++ {
			store.add(testHour, "claude", fmt.Sprintf("m%d", i), "a1", TierStandard, "", Counters{Requests: 1})
		}
	}
	for round := range 30 {
		store.session, store.sealed, store.sealedRows = uuid.NewString(), nil, 0
		fill(0, 300)
		tick := make(chan error, 1)
		go func() { tick <- store.spill(false) }()
		time.Sleep(time.Duration(round) * 50 * time.Microsecond)
		fill(300, 330)
		if errSpill := store.spill(true); errSpill != nil {
			t.Fatal(errSpill)
		}
		if errTick := <-tick; errTick != nil {
			t.Fatal(errTick)
		}
		data, errRead := os.ReadFile(store.spillPath())
		if errRead != nil {
			t.Fatal(errRead)
		}
		var file spillFile
		if errJSON := json.Unmarshal(data, &file); errJSON != nil {
			t.Fatalf("round %d: corrupt fallback file: %v", round, errJSON)
		}
		rows := 0
		for _, b := range file.Batches {
			rows += len(b.Rows)
		}
		if rows != 330 {
			t.Fatalf("round %d: the file holds %d of 330 rows", round, rows)
		}
	}
}

func TestIdleTimeInAFailingSessionIsNotAGap(t *testing.T) {
	path, dir := filepath.Join(t.TempDir(), "usage.db"), t.TempDir()
	clock := &testClock{testHour}
	first := openManualStore(t, path, dir, clock)
	mustFlush(t, first)
	execSQL(t, first, breakWrites)
	addRequests(first, testHour, 1)
	clock.at = testHour.Add(3 * time.Hour)
	first.finalFlush()
	close(first.done)
	if errClose := first.Close(); errClose != nil {
		t.Fatal(errClose)
	}
	second := openManualStore(t, path, dir, clock)
	execSQL(t, second, repairWrites)
	mustFlush(t, second)
	for i, bucket := range hourHistory(t, second, 3).Buckets {
		if bucket.Coverage != nil {
			t.Fatalf("hour %d is covered by the fallback file, got %+v", i, bucket.Coverage)
		}
	}
}

func TestStalledCompactionIsReported(t *testing.T) {
	store := openManualStore(t, filepath.Join(t.TempDir(), "usage.db"), "", &testClock{testHour})
	mustFlush(t, store)
	stuck, errBegin := store.db.Begin()
	if errBegin != nil {
		t.Fatal(errBegin)
	}
	done := make(chan struct{})
	go func() { store.compact(); close(done) }()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		store.mu.Lock()
		writing := !store.writingSince.IsZero()
		if writing {
			// Pretend it started long ago instead of waiting.
			store.writingSince = testHour.Add(-time.Hour)
		}
		store.mu.Unlock()
		if writing {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("compaction does not report that it is writing")
		}
	}
	if status := store.Health().Status; status != HealthNotSaving {
		t.Fatalf("status = %q", status)
	}
	if errRollback := stuck.Rollback(); errRollback != nil {
		t.Fatal(errRollback)
	}
	<-done
}

func TestWritesWaitForAnImport(t *testing.T) {
	path := filepath.Join(t.TempDir(), "usage.db")
	store := openManualStore(t, path, "", &testClock{testHour})
	mustFlush(t, store)
	other, errOpen := openDatabase(path, immediateLock)
	if errOpen != nil {
		t.Fatal(errOpen)
	}
	defer func() { _ = other.Close() }()
	importing, errBegin := other.Begin()
	if errBegin != nil {
		t.Fatal(errBegin)
	}
	addRequests(store, testHour, 1)
	flushed := make(chan error, 1)
	go func() { flushed <- store.flush() }()
	select {
	case errFlush := <-flushed:
		t.Fatalf("flush did not wait for the lock: %v", errFlush)
	case <-time.After(200 * time.Millisecond):
	}
	if errCommit := importing.Commit(); errCommit != nil {
		t.Fatal(errCommit)
	}
	if errFlush := <-flushed; errFlush != nil {
		t.Fatal(errFlush)
	}
}

func TestReplaySkipsAPeriodWithAnInterruptedRecovery(t *testing.T) {
	path, dir := filepath.Join(t.TempDir(), "usage.db"), t.TempDir()
	clock := &testClock{testHour}
	first := openManualStore(t, path, dir, clock)
	mustFlush(t, first)
	execSQL(t, first, breakWrites)
	clock.at = testHour.Add(time.Hour)
	addRequests(first, testHour.Add(10*time.Minute), 3)
	if errSpill := first.spill(false); errSpill != nil {
		t.Fatal(errSpill)
	}
	execSQL(t, first, repairWrites)
	// The import committed a batch and stopped before it recorded the gap.
	first.closeDatabases()
	importing := openManualStore(t, path, "", clock)
	mustFlush(t, importing)
	importing.add(testHour.Add(10*time.Minute), "claude", "claude-opus-4-5", importedAuthIndex, TierStandard, "", Counters{Requests: 2})
	mustFlush(t, importing)
	importing.closeDatabases()

	back := openManualStore(t, path, dir, clock)
	mustFlush(t, back)
	if got := hourHistory(t, back, 1).Totals.Requests; got != 2 {
		t.Fatalf("requests = %d, want only the 2 imported ones", got)
	}
}

func TestReplayKeepsANewerFileOfALiveProcess(t *testing.T) {
	path, dir := filepath.Join(t.TempDir(), "usage.db"), t.TempDir()
	clock := &testClock{testHour}
	old := openManualStore(t, path, dir, clock)
	mustFlush(t, old)
	addRequests(old, testHour, 2)
	if errSpill := old.spill(false); errSpill != nil {
		t.Fatal(errSpill)
	}
	// Another writer holds the lock, so the replay waits inside its transaction.
	blocker, errOpen := openDatabase(path, immediateLock)
	if errOpen != nil {
		t.Fatal(errOpen)
	}
	defer func() { _ = blocker.Close() }()
	holding, errBegin := blocker.Begin()
	if errBegin != nil {
		t.Fatal(errBegin)
	}
	replacement := openManualStore(t, path, dir, clock)
	replayed := make(chan error, 1)
	go func() { replayed <- replacement.replayFile(old.spillPath()) }()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		if _, errStat := os.Stat(old.spillPath()); os.IsNotExist(errStat) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the replay did not claim the file")
		}
	}
	addRequests(old, testHour, 3)
	if errSpill := old.spill(true); errSpill != nil {
		t.Fatal(errSpill)
	}
	if errRollback := holding.Rollback(); errRollback != nil {
		t.Fatal(errRollback)
	}
	if errReplay := <-replayed; errReplay != nil {
		t.Fatal(errReplay)
	}
	old.closeDatabases()
	next := openManualStore(t, path, dir, clock)
	mustFlush(t, next)
	if got := hourHistory(t, next, 1).Totals.Requests; got != 5 {
		t.Fatalf("requests = %d, want 5", got)
	}
}

func TestSavingNeverDeletesANewerFallbackFile(t *testing.T) {
	store := openManualStore(t, filepath.Join(t.TempDir(), "usage.db"), t.TempDir(), &testClock{testHour})
	mustFlush(t, store)
	for round := range 300 {
		addRequests(store, testHour, 1)
		saved := store.seal(true)
		if errSpill := store.spill(false); errSpill != nil {
			t.Fatal(errSpill)
		}
		addRequests(store, testHour, 1)
		done := make(chan struct{})
		go func() { store.saved(saved[len(saved)-1]); close(done) }()
		if errSpill := store.spill(false); errSpill != nil {
			t.Fatal(errSpill)
		}
		<-done
		_, errStat := os.Stat(store.spillPath())
		if promised := store.Health().FallbackThrough != nil; promised != (errStat == nil) || !promised {
			t.Fatalf("round %d: health promises a copy = %v, file = %v", round, promised, errStat)
		}
		store.saved(store.seal(true)[0])
	}
}

func TestHungFallbackWriteDoesNotSlowSaving(t *testing.T) {
	store := openManualStore(t, filepath.Join(t.TempDir(), "usage.db"), t.TempDir(), &testClock{testHour})
	mustFlush(t, store)
	addRequests(store, testHour, 1)
	if errSpill := store.spill(false); errSpill != nil {
		t.Fatal(errSpill)
	}
	store.spillMu.Lock() // As a write to a hung disk would.
	begin := time.Now()
	mustFlush(t, store)
	if waited := time.Since(begin); waited > closeTimeout/2 {
		t.Fatalf("saving waited %s for the fallback disk", waited)
	}
	store.spillMu.Unlock()
	addRequests(store, testHour, 1)
	mustFlush(t, store)
	if _, errStat := os.Stat(store.spillPath()); !os.IsNotExist(errStat) {
		t.Fatalf("the next save must remove the obsolete file: %v", errStat)
	}
}

func TestReadOnlyFallbackDirectoryIsStillReplayedOnce(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	path, dir := filepath.Join(t.TempDir(), "usage.db"), t.TempDir()
	clock := &testClock{testHour}
	first := openManualStore(t, path, dir, clock)
	mustFlush(t, first)
	addRequests(first, testHour, 3)
	if errSpill := first.spill(false); errSpill != nil {
		t.Fatal(errSpill)
	}
	first.closeDatabases()
	if errChmod := os.Chmod(dir, 0o500); errChmod != nil {
		t.Fatal(errChmod)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	for range 2 {
		next := openManualStore(t, path, dir, clock)
		mustFlush(t, next)
		if got := hourHistory(t, next, 1).Totals.Requests; got != 3 {
			t.Fatalf("requests = %d, want 3", got)
		}
	}
}
