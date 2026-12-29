package cmd

import (
	"context"
	"errors"

	"go.kenn.io/msgvault/internal/daemonanalytics"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/scheduler/daemonjobs"
	"go.kenn.io/msgvault/internal/store"
)

func analyticsStartup(ctx context.Context) daemonanalytics.Startup {
	startup := daemonanalytics.Startup{
		Logger:        loggerFromContext(ctx),
		Build:         buildCacheSubprocessForRun,
		BuildExplicit: buildStartupCacheSubprocessForRun,
		Now:           scheduledCacheBuildNow,
	}
	if daemonCacheRefresher != nil {
		startup.RefreshAfter = daemonCacheRefresher.RequestAfter
	}
	return startup
}

// daemonAnalyticsCacheWorkTracker keeps cache initialization alive across
// daemon idle checks and excludes backup freezes while it reads the archive.
// Cache concurrency is enforced separately by the cache locks and publication
// checks, not the archive mutation gate.
func daemonAnalyticsCacheWorkTracker(idleTracker, initializerGate scheduler.WorkTracker) scheduler.WorkTracker {
	return daemonjobs.Combine(idleTracker, initializerGate)
}

// closeDaemonStoreAfterInitializers avoids closing the archive database while
// either background initializer can still be using it. A shutdown timeout
// skips deferred cleanup; the process is exiting, and keeping the handle open
// is safer than racing a worker that has not joined.
func closeDaemonStoreAfterInitializers(
	s *store.Store,
	analyticsDone <-chan struct{},
	vectorInitializer *vectorInitHandle,
) error {
	if s == nil {
		return nil
	}
	if analyticsDone != nil {
		select {
		case <-analyticsDone:
		default:
			return errors.New("analytics initialization is still running")
		}
	}
	if vectorInitializer != nil {
		select {
		case <-vectorInitializer.done:
		default:
			return errors.New("vector initialization is still running")
		}
	}
	return s.Close()
}
