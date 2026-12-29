package cmd

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/usagehistory"
)

func TestUsageRecoveryAndReconciliation(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	projects := filepath.Join(root, "claude", "projects")
	if errMkdir := os.MkdirAll(projects, 0o700); errMkdir != nil {
		t.Fatal(errMkdir)
	}
	hour := time.Now().UTC().Truncate(time.Hour).Add(-2 * time.Hour)
	var lines []string
	for i := range 5 {
		lines = append(lines, fmt.Sprintf(`{"type":"assistant","timestamp":%q,"requestId":"r%d","message":{"id":"m%d","model":"claude-test","usage":{"input_tokens":10,"cache_creation_input_tokens":100,"cache_creation":{"ephemeral_1h_input_tokens":100},"output_tokens":20}}}`,
			hour.Add(time.Duration(i)*time.Minute).Format(time.RFC3339), i, i))
	}
	prices := filepath.Join(root, "prices.json")
	for path, content := range map[string]string{
		filepath.Join(projects, "one.jsonl"): strings.Join(lines, "\n"),
		prices:                               `{"claude-test": {"input_cost_per_token": 1e-6, "output_cost_per_token": 1e-6, "cache_creation_input_token_cost": 1e-6, "cache_creation_input_token_cost_above_1hr": 2e-6}}`,
	} {
		if errWrite := os.WriteFile(path, []byte(content), 0o600); errWrite != nil {
			t.Fatal(errWrite)
		}
	}
	database := filepath.Join(root, "usage.db")
	store, errOpen := usagehistory.Open(database)
	if errOpen != nil {
		t.Fatal(errOpen)
	}
	if errClose := store.Close(); errClose != nil {
		t.Fatal(errClose)
	}

	from, to := hour.Format(time.RFC3339), hour.Add(time.Hour).Format(time.RFC3339)
	source := []string{"--provider", "claude", "--claude-home", filepath.Join(root, "claude"), "--from", from, "--to", to}
	reconcile := func(args ...string) (int, usagehistory.ReconcileResult) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		code := runUsageReconcile(context.Background(), append(append([]string{"--pricing", prices, "--json"}, source...), args...), &stdout, &stderr)
		var result usagehistory.ReconcileResult
		if errJSON := json.Unmarshal(stdout.Bytes(), &result); errJSON != nil {
			t.Fatalf("exit %d, output %s%s: %v", code, &stdout, &stderr, errJSON)
		}
		return code, result
	}
	if code, result := reconcile("--database", database); code != exitUsageShort || result.Short != 1 || result.Transcripts.Requests != 5 {
		t.Fatalf("lost hour: exit %d, %+v", code, result)
	}
	for range 2 {
		var stdout, stderr bytes.Buffer
		if code := runUsageImport(context.Background(), append([]string{"--database", database}, source...), "", &stdout, &stderr); code != 0 {
			t.Fatalf("recovery failed: %s", &stderr)
		}
	}
	code, recovered := reconcile("--database", database)
	if code != 0 || recovered.History != recovered.Transcripts || recovered.Rows[0].Coverage != usagehistory.CoverageRecovered {
		t.Fatalf("recovered hour: exit %d, %+v", code, recovered)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v8/management/observability/usage/history" || r.Header.Get("Authorization") != "Bearer test-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		history, errHistory := usagehistory.ReadHistory(r.Context(), database, usagehistory.HistoryQuery{
			Granularity: r.URL.Query().Get("granularity"), From: hour, To: hour.Add(time.Hour),
		}, usagehistory.RateTable{})
		if errHistory != nil {
			t.Error(errHistory)
		}
		_ = json.NewEncoder(w).Encode(history)
	}))
	defer server.Close()
	t.Setenv(managementKeyEnv, "test-key")
	if code, result := reconcile("--url", server.URL); code != 0 || result.History.Requests != 5 || result.History.CacheWrite1h != 500 {
		t.Fatalf("running proxy: exit %d, %+v", code, result)
	}
	t.Setenv(managementKeyEnv, "wrong-key")
	var stdout, stderr bytes.Buffer
	if code := runUsageReconcile(context.Background(), append([]string{"--pricing", prices, "--url", server.URL}, source...), &stdout, &stderr); code != 1 || strings.Contains(stderr.String(), "wrong-key") {
		t.Fatalf("rejected key: exit %d, %s", code, &stderr)
	}
}
