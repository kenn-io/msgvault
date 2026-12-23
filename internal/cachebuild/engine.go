package cachebuild

import (
	"context"
	"errors"
	"fmt"
	"os"

	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/store"
)

func OpenDaemonDuckDBEngine(ctx context.Context, c *config.Config, s *store.Store) (*query.DuckDBEngine, error) {
	return openDuckDBEngineWithOptions(ctx, c, s, daemonDuckDBOptions)
}

// OpenRequestDuckDBEngine opens a temporary engine for one SQL request.
func OpenRequestDuckDBEngine(ctx context.Context, c *config.Config, s *store.Store) (*query.DuckDBEngine, error) {
	return openDuckDBEngineWithOptions(ctx, c, s, RequestDuckDBOptions)
}

func openDuckDBEngineWithOptions(
	ctx context.Context, c *config.Config, s *store.Store,
	engineOptions func(*config.Config) (query.DuckDBOptions, error),
) (*query.DuckDBEngine, error) {
	if c == nil || s == nil {
		return nil, errors.New("daemon DuckDB engine unavailable")
	}
	options, err := engineOptions(c)
	if err != nil {
		return nil, err
	}
	options.PolicyStore = s
	options.ConversationPolicyRevision = s.ConversationPolicyRevision
	return query.NewDuckDBEngine(ctx, c.AnalyticsDir(), c.DatabaseDSN(), s.DB(), options)
}

func daemonDuckDBOptions(c *config.Config) (query.DuckDBOptions, error) {
	spillParent, err := query.PrepareDaemonSpillDir(c.HomeDir)
	if err != nil {
		return query.DuckDBOptions{}, err
	}
	// Each engine owns its spill directory, so closing a temporary SQL
	// engine cannot remove the long-lived analytics engine's spill files.
	tempDirectory, err := os.MkdirTemp(spillParent, "engine-")
	if err != nil {
		return query.DuckDBOptions{}, fmt.Errorf("create engine spill directory: %w", err)
	}
	// Keep DuckDB's bundled SQLite library away from the live database;
	// detail queries use the daemon's shared go-sqlite3 connection.
	return query.DuckDBOptions{
		DisableSQLiteScanner:        true,
		LiveSQLWhenCacheUnavailable: c.Analytics.Engine != config.AnalyticsEngineDuckDB,
		TempDirectory:               tempDirectory,
		OwnTempDirectory:            true,
		MemoryLimit:                 c.Analytics.QueryMemoryLimit,
		Threads:                     c.Analytics.QueryThreads,
		MaxTempDirectorySize:        c.Analytics.QueryTempLimit,
	}, nil
}

// RequestDuckDBOptions keeps a fixed memory default for per-request SQL
// engines. Requests have no concurrency cap, so a RAM-based share for each one
// could exhaust the host.
func RequestDuckDBOptions(c *config.Config) (query.DuckDBOptions, error) {
	options, err := daemonDuckDBOptions(c)
	if options.MemoryLimit == "" {
		options.MemoryLimit = "512MB"
	}
	return options, err
}
