package daemonanalytics

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/cachebuild"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/analytics"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store"
)

// Handle tracks the background cache maintenance started
// after the HTTP listener is accepting requests. Its fatal channel is only
// used for required DuckDB initialization failures; automatic mode keeps its
// initial SQL engine when maintenance fails.
type Handle struct {
	started chan struct{}
	done    chan struct{}
	fatal   chan error

	mu         sync.Mutex
	err        error
	swapped    bool
	liveEngine *analytics.LiveExploreEngine
	// provisional is the cache engine installed before the full freshness
	// check; the initializer's goroutine sets it and shutdown reads it after
	// the goroutine has exited.
	provisional query.Engine
}

func newHandle() *Handle {
	return &Handle{
		started: make(chan struct{}),
		done:    make(chan struct{}),
		fatal:   make(chan error, 1),
	}
}

func Completed() *Handle {
	h := newHandle()
	close(h.started)
	close(h.done)
	return h
}

func (h *Handle) WaitStarted(ctx context.Context) bool {
	if h == nil {
		return true
	}
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case <-h.started:
		return true
	case <-ctx.Done():
		return false
	}
}

// WaitContext reports whether the initializer completed before ctx ended.
// The final done check makes a simultaneous completion and timeout deterministic
// in favor of completion, so the daemon never closes an engine while the
// initializer is still able to install it.
func (h *Handle) WaitContext(ctx context.Context) bool {
	if h == nil {
		return true
	}
	select {
	case <-h.done:
		return true
	default:
	}
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case <-h.done:
		return true
	case <-ctx.Done():
		select {
		case <-h.done:
			return true
		default:
			return false
		}
	}
}

// Done closes after the initializer stops using the archive.
func (h *Handle) Done() <-chan struct{} {
	if h == nil {
		return nil
	}
	return h.done
}

func (h *Handle) Fatal() <-chan error {
	if h == nil {
		return nil
	}
	return h.fatal
}

func (h *Handle) setError(err error) {
	if h == nil || err == nil {
		return
	}
	h.mu.Lock()
	h.err = err
	h.mu.Unlock()
	select {
	case h.fatal <- err:
	default:
	}
}

func (h *Handle) setSwapped() {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.swapped = true
	h.mu.Unlock()
}

func (h *Handle) Err() error {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.err
}

func (h *Handle) Swapped() bool {
	if h == nil {
		return false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.swapped
}

func newSQLiteEngine(s *store.Store) *query.SQLiteEngine {
	eng := query.NewSQLiteEngine(s.DB())
	eng.SetFTSSearchReady(s.FTSSearchReady)
	return eng
}

func newLiveExploreEngine(s *store.Store, archivePath string) *analytics.LiveExploreEngine {
	eng := analytics.NewLiveExploreEngine(s.DB(), archivePath)
	eng.SetFTSSearchReady(s.FTSSearchReady)
	return eng
}

// Prepare creates the state that can be installed before
// the scheduler and HTTP server start. SQL and PostgreSQL need no cache
// maintenance and retain the old synchronous selection. Auto and DuckDB defer
// cache inspection/build/open until the listener is already serving.
func (startup Startup) Prepare(
	ctx context.Context,
	c *config.Config,
	s *store.Store,
	intent Intent,
) (query.Engine, string, Outcome, bool, error) {
	if c == nil || s == nil {
		return nil, "", OutcomeNone, false,
			errors.New("daemon analytics engine unavailable")
	}
	logger := startup.Logger

	engineMode := c.Analytics.Engine
	if engineMode == "" {
		engineMode = config.AnalyticsEngineAuto
	}
	if s.IsPostgreSQL() || engineMode == config.AnalyticsEngineSQL {
		engine, mode, outcome, err := startup.Open(ctx, c, s, intent)
		return engine, mode, outcome, false, err
	}

	switch engineMode {
	case config.AnalyticsEngineAuto:
		logger.Info("using live SQL analytics engine while cache initializes",
			"engine", engineMode)
		return newSQLiteEngine(s), api.AnalyticsModeSQLFallback,
			OutcomeNone, true, nil
	case config.AnalyticsEngineDuckDB:
		logger.Info("DuckDB analytics unavailable while required cache initializes",
			"engine", engineMode)
		// Keep SQLite-backed detail, search, attachment, and text routes live.
		// The API mode gates DuckDB-dependent analytics until the initializer
		// atomically replaces this engine.
		return newSQLiteEngine(s), api.AnalyticsModeInitializing,
			OutcomeNone, true, nil
	default:
		// Config validation normally rejects this before runServe. Keep the old
		// final-selection behavior as a defensive fallback for embedded callers.
		engine, mode, outcome, err := startup.Open(ctx, c, s, intent)
		return engine, mode, outcome, false, err
	}
}

func CacheActivator(c *config.Config, s *store.Store, server *api.Server, ready, upgradeReady <-chan struct{}, initializer **Handle) func(context.Context) error {
	var mu sync.Mutex
	return func(ctx context.Context) error {
		if s.IsPostgreSQL() || (c.Analytics.Engine != "" && c.Analytics.Engine != config.AnalyticsEngineAuto) {
			return nil
		}
		select {
		case <-ready:
		case <-ctx.Done():
			return ctx.Err()
		}
		select {
		case <-upgradeReady:
		default:
			return nil
		}
		h := *initializer
		if h == nil || !h.WaitContext(ctx) {
			return errors.New("analytics initialization did not finish")
		}
		mu.Lock()
		defer mu.Unlock()
		if server.AnalyticsMode() == api.AnalyticsModeDuckDB {
			return nil
		}
		engine, err := cachebuild.OpenDaemonDuckDBEngine(ctx, c, s)
		if err != nil {
			return fmt.Errorf("activate analytics cache: %w", err)
		}
		server.SetAnalyticsEngine(engine, api.AnalyticsModeDuckDB)
		h.setSwapped()
		return nil
	}
}

func PrepareUpgradeSQLReader(c *config.Config, s *store.Store, engine query.Engine, mode string, pending bool) (query.Engine, string, error) {
	if !pending || s.IsPostgreSQL() || c.Analytics.Engine != config.AnalyticsEngineSQL {
		return engine, mode, nil
	}
	if err := engine.Close(); err != nil {
		return nil, "", fmt.Errorf("close initial analytics engine: %w", err)
	}
	return newLiveExploreEngine(s, c.DatabaseDSN()), api.AnalyticsModeSQL, nil
}

// Start performs final cache selection after the
// HTTP listener starts. Its tracker keeps an idle-shutdown daemon alive until
// the worker exits.
func (startup Startup) Start(
	ctx context.Context,
	c *config.Config,
	s *store.Store,
	intent Intent,
	apiServer *api.Server,
	record func(Outcome) error,
	tracker scheduler.WorkTracker,
	liveNow bool,
) *Handle {
	h := newHandle()

	if liveNow {
		h.liveEngine = newLiveExploreEngine(s, c.DatabaseDSN())
		apiServer.SetAnalyticsEngine(h.liveEngine, apiServer.AnalyticsMode())
	}
	apiServer.SetAnalyticsInitializationActive(true)
	go func() {
		logger := startup.Logger
		defer close(h.done)
		defer apiServer.SetAnalyticsInitializationActive(false)
		close(h.started)
		if tracker != nil {
			release, ok := tracker.BeginWorkContext(ctx)
			if !ok {
				logger.Info("analytics cache initialization aborted", "reason", "daemon shutting down")
				return
			}
			defer release()
		}

		logger.Info("daemon startup step", "step", "init_analytics_engine")
		engine, mode, outcome, err := startup.openWithRebuild(ctx, c, s, intent, func() {
			if h.liveEngine == nil {
				h.liveEngine = newLiveExploreEngine(s, c.DatabaseDSN())
			}
			apiServer.SetAnalyticsEngine(h.liveEngine, api.AnalyticsModeSQLFallback)
		}, func(provisional query.Engine) {
			h.provisional = provisional
			apiServer.SetProvisionalAnalyticsEngine(provisional, api.AnalyticsModeDuckDB)
		})
		if ctx.Err() != nil {
			// Shutdown closes the provisional engine with the API's engines.
			if engine != nil && engine != h.provisional {
				_ = engine.Close()
			}
			return
		}

		if err != nil {
			if engine != nil {
				_ = engine.Close()
			}
			if intent != IntentNone && record != nil {
				if outcomeErr := record(outcome); outcomeErr != nil {
					h.setError(outcomeErr)
					return
				}
			}
			logger.Error("daemon startup analytics initialization failed", "error", err)
			h.setError(err)
			return
		}

		if mode == api.AnalyticsModeDuckDB {
			if engine == nil {
				err := errors.New("DuckDB analytics initialization returned no engine")
				if intent != IntentNone && record != nil {
					_ = record(OutcomeFatal)
				}
				h.setError(err)
				return
			}
			apiServer.SetAnalyticsEngine(engine, mode)
			h.setSwapped()
		} else if engine != nil {
			// Auto mode returns a newly-created SQL fallback when maintenance
			// fails or is disabled. Keep the original live engine installed so
			// requests do not observe a needless engine replacement.
			_ = engine.Close()
		}

		if intent != IntentNone && record != nil {
			if outcomeErr := record(outcome); outcomeErr != nil {
				h.setError(outcomeErr)
				return
			}
		}
		logger.Info("daemon startup step complete", "step", "init_analytics_engine")
	}()
	return h
}

// CloseEngines closes the current API engine only after HTTP
// shutdown and then closes the original fallback when a DuckDB swap occurred.
// SetAnalyticsEngine intentionally leaves the previous engine open, so both
// daemon-owned engines must be closed here.
func CloseEngines(
	apiServer *api.Server,
	initialEngine query.Engine,
	initializer *Handle,
) error {
	if initializer != nil {
		select {
		case <-initializer.done:
		default:
			return errors.New("analytics initialization is still running")
		}
	}
	var errs []error
	var current query.Engine
	if apiServer != nil {
		current = apiServer.QueryEngine()
		if err := apiServer.CloseAnalyticsEngine(); err != nil {
			errs = append(errs, fmt.Errorf("close analytics engine: %w", err))
		}
	}
	if initializer != nil && initializer.Swapped() && initialEngine != nil {
		if err := initialEngine.Close(); err != nil {
			errs = append(errs, fmt.Errorf("close initial analytics engine: %w", err))
		}
	}
	// A provisional engine the live engine replaced is no longer current.
	if initializer != nil && initializer.provisional != nil && initializer.provisional != current {
		if err := initializer.provisional.Close(); err != nil {
			errs = append(errs, fmt.Errorf("close provisional analytics engine: %w", err))
		}
	}
	if initializer != nil && initializer.Swapped() && initializer.liveEngine != nil {
		if err := initializer.liveEngine.Close(); err != nil {
			errs = append(errs, fmt.Errorf("close live analytics engine: %w", err))
		}
	}
	return errors.Join(errs...)
}
