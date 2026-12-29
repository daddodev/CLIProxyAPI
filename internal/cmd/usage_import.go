package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/joho/godotenv"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/usagehistory"
)

// DoUsageImport runs the local historical usage importer without starting the server.
func DoUsageImport(ctx context.Context, args []string, defaultConfig string) int {
	return runUsageImport(ctx, args, defaultConfig, os.Stdout, os.Stderr)
}

func runUsageImport(ctx context.Context, args []string, defaultConfig string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("usage-import", flag.ContinueOnError)
	flags.SetOutput(stderr)
	if defaultConfig == "" {
		defaultConfig = "config.yaml"
	}
	configPath := flags.String("config", defaultConfig, "Server config used to locate the history database")
	database := flags.String("database", "", "History database path (overrides --config)")
	homes := addTranscriptFlags(flags)
	dryRun := flags.Bool("dry-run", false, "Preview the import without changing the database or config")
	beforeRaw := flags.String("before", "", "Earlier exclusive RFC3339 cutoff (cannot extend into live history)")
	fromRaw := flags.String("from", "", "Recover a lost period: RFC3339 start (requires --to)")
	toRaw := flags.String("to", "", "Exclusive RFC3339 end of the lost period")
	if errParse := flags.Parse(args); errParse != nil {
		if errors.Is(errParse, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	fail := func(err error) int {
		_, _ = fmt.Fprintf(stderr, "Usage import failed: %v\n", err)
		return 1
	}
	if flags.NArg() != 0 {
		return fail(errors.New("unexpected positional arguments"))
	}
	if errHomes := homes.validate(); errHomes != nil {
		return fail(errHomes)
	}
	times := make([]time.Time, 3)
	for i, option := range []struct{ name, raw string }{{"before", *beforeRaw}, {"from", *fromRaw}, {"to", *toRaw}} {
		if option.raw == "" {
			continue
		}
		var errTime error
		if times[i], errTime = time.Parse(time.RFC3339, option.raw); errTime != nil {
			return fail(fmt.Errorf("--%s must be an RFC3339 timestamp: %w", option.name, errTime))
		}
	}
	if times[1].IsZero() != times[2].IsZero() {
		return fail(errors.New("--from and --to must be used together"))
	}
	_ = godotenv.Load()
	databasePath := *database
	if databasePath == "" {
		raw, errRead := os.ReadFile(*configPath)
		if errRead != nil {
			return fail(fmt.Errorf("read config: %w", errRead))
		}
		cfg, errParse := config.ParseConfigBytes(raw)
		if errParse != nil {
			return fail(fmt.Errorf("parse config: %w", errParse))
		}
		if cfg.UsageHistory.Disabled {
			return fail(errors.New("usage history is disabled in the server config"))
		}
		var errPath error
		databasePath, errPath = usagehistory.ResolvePath(cfg)
		if errPath != nil {
			return fail(errPath)
		}
	}
	homeDirectory, errHome := os.UserHomeDir()
	if errHome != nil {
		return fail(errHome)
	}
	databasePath = expandUsageHome(databasePath, homeDirectory)
	sources, errSources := homes.sources(homeDirectory)
	if errSources != nil {
		return fail(errSources)
	}
	result, errImport := usagehistory.Import(ctx, databasePath, usagehistory.ImportOptions{
		Sources: sources, Before: times[0], From: times[1], To: times[2], DryRun: *dryRun,
	})
	// On failure, earlier batches may already be committed. The summary makes that visible.
	if errEncode := json.NewEncoder(stdout).Encode(result); errEncode != nil {
		return fail(fmt.Errorf("write import summary: %w", errEncode))
	}
	if errImport != nil {
		return fail(errImport)
	}
	return 0
}

// transcriptHomes selects local transcript directories from command flags.
type transcriptHomes struct {
	provider      string
	codex, claude []string
}

func addTranscriptFlags(flags *flag.FlagSet) *transcriptHomes {
	h := &transcriptHomes{}
	appendHome := func(homes *[]string) func(string) error {
		return func(value string) error {
			if strings.TrimSpace(value) == "" {
				return errors.New("home directory must not be empty")
			}
			*homes = append(*homes, value)
			return nil
		}
	}
	flags.StringVar(&h.provider, "provider", "both", "Read codex, claude, or both")
	flags.Func("codex-home", "Codex home to read; repeat for multiple homes (default CODEX_HOME or ~/.codex)", appendHome(&h.codex))
	flags.Func("claude-home", "Claude home to read; repeat for multiple homes (default CLAUDE_CONFIG_DIR or ~/.claude)", appendHome(&h.claude))
	return h
}

func (h *transcriptHomes) validate() error {
	if h.provider != "codex" && h.provider != "claude" && h.provider != "both" {
		return errors.New("--provider must be codex, claude, or both")
	}
	if (h.provider == "codex" && len(h.claude) > 0) || (h.provider == "claude" && len(h.codex) > 0) {
		return errors.New("home flags must match --provider")
	}
	return nil
}

func (h *transcriptHomes) sources(homeDirectory string) ([]usagehistory.ImportSource, error) {
	var sources []usagehistory.ImportSource
	for _, candidate := range []struct {
		provider string
		homes    []string
		env      string
		fallback string
		dirs     []string
	}{
		{"codex", h.codex, "CODEX_HOME", ".codex", []string{"sessions", "archived_sessions"}},
		{"claude", h.claude, "CLAUDE_CONFIG_DIR", ".claude", []string{"projects"}},
	} {
		if h.provider != "both" && h.provider != candidate.provider {
			continue
		}
		explicit := len(candidate.homes) > 0
		if !explicit {
			home := strings.TrimSpace(os.Getenv(candidate.env))
			if home == "" {
				home = filepath.Join(homeDirectory, candidate.fallback)
			}
			candidate.homes = []string{home}
		}
		for _, home := range candidate.homes {
			found := false
			for _, dir := range candidate.dirs {
				path := filepath.Join(expandUsageHome(home, homeDirectory), dir)
				info, errStat := os.Stat(path)
				if errors.Is(errStat, os.ErrNotExist) {
					continue
				}
				if errStat != nil {
					return nil, errStat
				}
				if !info.IsDir() {
					return nil, fmt.Errorf("transcript path is not a directory: %s", path)
				}
				sources = append(sources, usagehistory.ImportSource{Provider: candidate.provider, Path: path})
				found = true
			}
			if !found && explicit {
				return nil, fmt.Errorf("no %s transcript directories found under %s", candidate.provider, home)
			}
		}
	}
	if len(sources) == 0 {
		return nil, errors.New("no transcript directories found; specify --codex-home or --claude-home")
	}
	return sources, nil
}

func expandUsageHome(path, home string) string {
	if path == "~" {
		return home
	}
	if strings.HasPrefix(path, "~/") || strings.HasPrefix(path, "~\\") {
		return filepath.Join(home, path[2:])
	}
	return path
}
