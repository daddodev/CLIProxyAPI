//go:build unix

package usagehistory

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreusage "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

// Opening a named pipe blocks like a hung disk until the other end opens.
func hungFile(t *testing.T, path string) {
	t.Helper()
	if errPipe := syscall.Mkfifo(path, 0o600); errPipe != nil {
		t.Fatal(errPipe)
	}
}

func finishesWithin(t *testing.T, limit time.Duration, what string, action func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { action(); close(done) }()
	select {
	case <-done:
	case <-time.After(limit):
		t.Fatalf("%s is still blocked after %s", what, limit)
	}
}

func TestHungDatabaseDiskDoesNotBlockTheProxy(t *testing.T) {
	dir := t.TempDir()
	prices := filepath.Join(dir, pricingCacheFileName)
	hungFile(t, prices)
	cfg := &config.Config{}
	cfg.UsageHistory.Path = filepath.Join(dir, "usage.db")
	finishesWithin(t, 5*time.Second, "Start", func() { Start(cfg) })
	finishesWithin(t, 5*time.Second, "HandleUsage", func() {
		plugin{}.HandleUsage(t.Context(), coreusage.Record{Provider: "claude", Model: "m"})
	})
	if errWrite := os.WriteFile(prices, []byte(`{"m": {"input_cost_per_token": 1, "output_cost_per_token": 1}}`), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	Shutdown()
}

func TestHungFallbackDiskDoesNotBlockShutdown(t *testing.T) {
	store := openManualStore(t, filepath.Join(t.TempDir(), "usage.db"), t.TempDir(), &testClock{testHour})
	mustFlush(t, store)
	execSQL(t, store, breakWrites)
	addRequests(store, testHour, 1)
	store.finalFlush()
	close(store.done)
	hungFile(t, store.spillPath()+".tmp")
	finishesWithin(t, 3*closeTimeout, "Close", func() {
		if store.Close() == nil {
			t.Error("Close must report usage it could not keep")
		}
	})
	_, _ = os.ReadFile(store.spillPath() + ".tmp") // Let the writer finish.
}
