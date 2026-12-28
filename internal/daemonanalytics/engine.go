// Package daemonanalytics selects and initializes analytics engines for the daemon.
package daemonanalytics

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/cachebuild"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/store"
)

type Intent string

const (
	IntentNone    Intent = ""
	IntentDefault Intent = "default"
	IntentFull    Intent = "full"
)

type Outcome string

const (
	OutcomeNone       Outcome = ""
	OutcomeFulfilled  Outcome = "fulfilled"
	OutcomeFailed     Outcome = "failed"
	OutcomeFatal      Outcome = "fatal"
	OutcomeUnconsumed Outcome = "unconsumed"
)

// Startup supplies the daemon's cache builders and refresh scheduling policy.
type Startup struct {
	Logger        *slog.Logger
	Build         func(context.Context, bool) error
	BuildExplicit func(context.Context, Intent) error
	Now           func() time.Time
	RefreshAfter  func(time.Duration, string)
}

func RefreshError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// Open picks the daemon's analytics engine once at
// startup and also returns the api.AnalyticsMode constant describing that
// choice, which /health reports so clients (the TUI launch notice) can tell
// cache-backed aggregates from live-SQL fallback.
func (startup Startup) Open(
	ctx context.Context,
	c *config.Config,
	s *store.Store,
	intent Intent,
) (query.Engine, string, Outcome, error) {
	return startup.openWithRebuild(ctx, c, s, intent, nil, nil)
}

func (startup Startup) openWithRebuild(
	ctx context.Context,
	c *config.Config,
	s *store.Store,
	intent Intent,
	onFullRebuild func(),
	onProvisional func(query.Engine),
) (query.Engine, string, Outcome, error) {
	if c == nil || s == nil {
		return nil, "", OutcomeNone,
			errors.New("daemon analytics engine unavailable")
	}
	logger := startup.Logger
	if s.IsPostgreSQL() {
		outcome := OutcomeNone
		if intent != IntentNone {
			outcome = OutcomeUnconsumed
		}
		return query.NewEngine(s.DB(), true), api.AnalyticsModePostgres, outcome, nil
	}

	engineMode := c.Analytics.Engine
	if engineMode == "" {
		engineMode = config.AnalyticsEngineAuto
	}
	if engineMode == config.AnalyticsEngineSQL {
		logger.Info("using live SQL analytics engine",
			"engine", engineMode)
		outcome := OutcomeNone
		if intent != IntentNone {
			outcome = OutcomeUnconsumed
		}
		return newSQLiteEngine(s), api.AnalyticsModeSQL, outcome, nil
	}

	dbPath := c.DatabaseDSN()
	analyticsDir := c.AnalyticsDir()
	// A clean light check installs the published cache before the archive-wide
	// hashes run, so the first cache-backed list does not wait for them.
	light := intent == IntentNone && engineMode == config.AnalyticsEngineAuto &&
		c.Analytics.AutoBuildCache && onProvisional != nil
	staleness := inspectStartupCacheForRun(ctx, dbPath, analyticsDir, !light)
	var provisional query.Engine
	if light {
		if !staleness.NeedsBuild && staleness.HasUsablePublication {
			if duckEngine, err := openDaemonDuckDBEngineForRun(ctx, c, s); err == nil {
				provisional = duckEngine
				onProvisional(duckEngine)
			}
		}
		// The shared publication lock excludes only publication, so this check
		// never waits for a builder.
		staleness = inspectStartupCacheForRun(ctx, dbPath, analyticsDir, true)
	}
	if err := ctx.Err(); err != nil {
		return nil, "", OutcomeNone, err
	}
	outcome := OutcomeNone
	automaticBuild := intent == IntentNone &&
		staleness.NeedsBuild && c.Analytics.AutoBuildCache
	if automaticBuild {
		// A restart must not force the full rebuild the post-sync path is
		// throttling: serve the recent publication and refresh once the
		// interval has elapsed.
		if remaining, throttle := cachebuild.ScheduledCacheBuildDelay(
			staleness, c.Analytics.MinRebuildInterval, startup.Now(),
		); throttle {
			logger.Info("serving existing analytics cache; rebuild deferred by min_rebuild_interval",
				"published_at", staleness.PublishedAt,
				"remaining", remaining.String(),
				"reason", staleness.Reason)
			if startup.RefreshAfter != nil {
				startup.RefreshAfter(remaining, "startup")
			}
			automaticBuild = false
		}
	}
	shouldBuild := intent != IntentNone || automaticBuild
	var automaticBuildErr error
	if shouldBuild {
		// Incremental builds keep the brief cache wait. Full builds let auto
		// mode serve live entries until the replacement cache opens.
		fullBuild := staleness.FullRebuild
		reason := staleness.Reason
		if intent == IntentFull {
			fullBuild = true
			reason = "explicit full rebuild requested"
		}
		logger.Info("daemon startup step",
			"step", "build_analytics_cache",
			"reason", reason,
			"full_rebuild", fullBuild)

		// A provisional cache lacks the changes this build will publish, so
		// current results come from the live engine until it finishes.
		if (fullBuild || provisional != nil) && engineMode == config.AnalyticsEngineAuto && onFullRebuild != nil {
			onFullRebuild()
		}

		var buildErr error
		if intent != IntentNone {
			buildErr = startup.BuildExplicit(ctx, intent)
		} else {
			buildErr = startup.Build(ctx, staleness.FullRebuild)
		}
		if err := ctx.Err(); err != nil {
			if intent != IntentNone {
				outcome = OutcomeFailed
				if engineMode == config.AnalyticsEngineDuckDB {
					outcome = OutcomeFatal
				}
			}
			return nil, "", outcome, err
		}
		if buildErr != nil {
			if intent != IntentNone {
				outcome = OutcomeFailed
			}
			logger.Warn("daemon startup step failed",
				"step", "build_analytics_cache",
				"reason", reason,
				"full_rebuild", fullBuild,
				"error", buildErr)
			if intent != IntentNone {
				if engineMode == config.AnalyticsEngineDuckDB {
					outcome = OutcomeFatal
					return nil, "", outcome, fmt.Errorf("build analytics cache: %w", buildErr)
				}
				return newSQLiteEngine(s), api.AnalyticsModeSQLFallback, outcome, nil
			}
			// A usable publication can still be served below, including a
			// partial snapshot awaiting a full repair.
			automaticBuildErr = buildErr
		} else {
			logger.Info("daemon startup step complete",
				"step", "build_analytics_cache",
				"reason", reason,
				"full_rebuild", fullBuild)
		}
		staleness = inspectStartupCacheForRun(ctx, dbPath, analyticsDir, true)
		if err := ctx.Err(); err != nil {
			if intent != IntentNone {
				outcome = OutcomeFailed
				if engineMode == config.AnalyticsEngineDuckDB {
					outcome = OutcomeFatal
				}
			}
			return nil, "", outcome, err
		}
	}

	// A stale but usable publication is still served while automatic refresh
	// is on (the post-sync path throttles rebuilds the same way at runtime),
	// and always for engine="duckdb", which never falls back to live SQL.
	servesStale := staleness.HasUsablePublication &&
		(c.Analytics.AutoBuildCache || engineMode == config.AnalyticsEngineDuckDB)
	if !staleness.NeedsBuild || servesStale {
		if err := ctx.Err(); err != nil {
			return nil, "", outcome, err
		}
		duckEngine := provisional
		var err error
		if duckEngine == nil {
			duckEngine, err = openDaemonDuckDBEngineForRun(ctx, c, s)
		}
		if err != nil {
			if intent != IntentNone {
				outcome = OutcomeFailed
			}
			if engineMode == config.AnalyticsEngineDuckDB {
				if intent != IntentNone {
					outcome = OutcomeFatal
				}
				return nil, "", outcome, err
			}
			logger.Warn("DuckDB engine failed, falling back to live SQL",
				"error", err)
			return newSQLiteEngine(s), api.AnalyticsModeSQLFallback, outcome, nil
		}
		if intent != IntentNone {
			outcome = OutcomeFulfilled
		}
		if !c.Analytics.AutoBuildCache {
			logger.Warn(
				`automatic analytics cache refresh disabled; DuckDB analytics can become stale; engine = "sql" selects live aggregate data`,
				"auto_build_cache", false,
				"engine", engineMode,
			)
		}
		return duckEngine, api.AnalyticsModeDuckDB, outcome, nil
	}

	if err := ctx.Err(); err != nil {
		return nil, "", outcome, err
	}
	if intent != IntentNone {
		outcome = OutcomeFailed
	}
	if engineMode == config.AnalyticsEngineDuckDB {
		if intent != IntentNone {
			outcome = OutcomeFatal
		}
		if automaticBuildErr != nil {
			return nil, "", outcome, fmt.Errorf("build analytics cache: %w", automaticBuildErr)
		}
		reason := staleness.Reason
		if reason == "" {
			reason = "analytics cache is missing or incomplete"
		}
		return nil, "", outcome,
			fmt.Errorf("analytics engine=duckdb requires a usable cache: %s", reason)
	}
	if staleness.Reason != "" {
		logger.Info("analytics cache not usable, using live SQL engine",
			"reason", staleness.Reason,
			"auto_build_cache", c.Analytics.AutoBuildCache)
	} else {
		logger.Info("analytics cache not built - using live SQL engine (run 'msgvault build-cache' for faster aggregates)",
			"auto_build_cache", c.Analytics.AutoBuildCache)
	}
	return newSQLiteEngine(s), api.AnalyticsModeSQLFallback, outcome, nil
}

var openDaemonDuckDBEngineForRun = cachebuild.OpenDaemonDuckDBEngine

var inspectStartupCacheForRun = cachebuild.NeedsBuildForStartup
