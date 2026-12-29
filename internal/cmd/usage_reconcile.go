package cmd

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/usagehistory"
)

const (
	managementKeyEnv = "CLIPROXY_MANAGEMENT_KEY"
	// exitUsageShort reports that the history lacks usage the transcripts have.
	exitUsageShort = 3
)

// DoUsageReconcile compares the usage history with local transcripts.
func DoUsageReconcile(ctx context.Context, args []string) int {
	return runUsageReconcile(ctx, args, os.Stdout, os.Stderr)
}

func runUsageReconcile(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("usage-reconcile", flag.ContinueOnError)
	flags.SetOutput(stderr)
	homes := addTranscriptFlags(flags)
	baseURL := flags.String("url", "", "Running proxy to check, such as https://proxy.example.com; the management key comes from "+managementKeyEnv)
	database := flags.String("database", "", "History database file to check instead of a running proxy")
	now := time.Now()
	fromRaw := flags.String("from", now.Add(-24*time.Hour).Format(time.RFC3339), "First hour to compare")
	toRaw := flags.String("to", now.Format(time.RFC3339), "End of the last hour to compare")
	tolerance := flags.Float64("tolerance", 0.05, "Share of an hour's transcript tokens that may be missing")
	pricing := flags.String("pricing", "", "LiteLLM price file (default: a daily copy in the user cache directory)")
	asJSON := flags.Bool("json", false, "Print JSON instead of a table")
	if errParse := flags.Parse(args); errParse != nil {
		if errors.Is(errParse, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	fail := func(err error) int {
		_, _ = fmt.Fprintf(stderr, "Usage reconciliation failed: %v\n", err)
		return 1
	}
	if flags.NArg() != 0 {
		return fail(errors.New("unexpected positional arguments"))
	}
	if errHomes := homes.validate(); errHomes != nil {
		return fail(errHomes)
	}
	if (*baseURL == "") == (*database == "") {
		return fail(errors.New("use exactly one of --url and --database"))
	}
	from, errFrom := time.Parse(time.RFC3339, *fromRaw)
	to, errTo := time.Parse(time.RFC3339, *toRaw)
	if errTime := errors.Join(errFrom, errTo); errTime != nil {
		return fail(errTime)
	}
	homeDirectory, errHome := os.UserHomeDir()
	if errHome != nil {
		return fail(errHome)
	}
	sources, errSources := homes.sources(homeDirectory)
	if errSources != nil {
		return fail(errSources)
	}
	pricePath := *pricing
	if pricePath == "" {
		cacheDir, errCache := os.UserCacheDir()
		if errCache != nil {
			return fail(errCache)
		}
		pricePath = filepath.Join(cacheDir, "cliproxyapi", "usage-pricing.json")
	}
	rates, errRates := usagehistory.LoadRateTable(pricePath)
	if errRates != nil {
		return fail(errRates)
	}
	var history *usagehistory.HistoryResult
	var errHistory error
	if *database != "" {
		history, errHistory = usagehistory.ReadHistory(ctx, expandUsageHome(*database, homeDirectory), usagehistory.HistoryQuery{
			Granularity: usagehistory.GranularityHour, From: from, To: to, Location: time.Local,
		}, rates)
	} else {
		history, errHistory = fetchUsageHistory(ctx, *baseURL, os.Getenv(managementKeyEnv), from, to)
	}
	if errHistory != nil {
		return fail(errHistory)
	}
	result, errReconcile := usagehistory.Reconcile(ctx, history, sources, rates, *tolerance)
	if errReconcile != nil {
		return fail(errReconcile)
	}
	if errPrint := printReconciliation(stdout, result, *asJSON); errPrint != nil {
		return fail(errPrint)
	}
	if result.Short > 0 {
		return exitUsageShort
	}
	return 0
}

func fetchUsageHistory(ctx context.Context, baseURL, key string, from, to time.Time) (*usagehistory.HistoryResult, error) {
	if key == "" {
		return nil, fmt.Errorf("set %s to the management key", managementKeyEnv)
	}
	query := url.Values{"granularity": {usagehistory.GranularityHour}, "from": {from.Format(time.RFC3339)}, "to": {to.Format(time.RFC3339)}}
	req, errReq := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(baseURL, "/")+"/v8/management/observability/usage/history?"+query.Encode(), nil)
	if errReq != nil {
		return nil, errReq
	}
	req.Header.Set("Authorization", "Bearer "+key)
	resp, errDo := http.DefaultClient.Do(req)
	if errDo != nil {
		return nil, errDo
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("usage history returned status %d", resp.StatusCode)
	}
	var history usagehistory.HistoryResult
	if errDecode := json.NewDecoder(resp.Body).Decode(&history); errDecode != nil {
		return nil, fmt.Errorf("read usage history: %w", errDecode)
	}
	return &history, nil
}

func printReconciliation(out io.Writer, result *usagehistory.ReconcileResult, asJSON bool) error {
	if asJSON {
		return json.NewEncoder(out).Encode(result)
	}
	table := tabwriter.NewWriter(out, 0, 0, 2, ' ', tabwriter.AlignRight)
	_, _ = fmt.Fprintln(table, "hour\tmodel\thistory req\tMtok\tUSD\ttranscripts req\tMtok\tUSD\tverdict\t")
	line := func(hour, model string, history, transcripts usagehistory.UsageTotals, verdict string) {
		_, _ = fmt.Fprintf(table, "%s\t%s\t%d\t%.1f\t%.2f\t%d\t%.1f\t%.2f\t%s\t\n", hour, model,
			history.Requests, float64(history.Tokens)/1e6, history.CostUSD,
			transcripts.Requests, float64(transcripts.Tokens)/1e6, transcripts.CostUSD, verdict)
	}
	for _, row := range result.Rows {
		verdict := row.Verdict
		if row.Coverage != "" {
			verdict += " (" + row.Coverage + ")"
		}
		line(row.Hour.Local().Format("2006-01-02 15:04"), row.Model, row.History, row.Transcripts, verdict)
	}
	line("total", "", result.History, result.Transcripts, fmt.Sprintf("%d short", result.Short))
	return table.Flush()
}
