//go:build !windows && !pgvector

package cachebuild

import (
	"context"
	"errors"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/gofrs/flock"
	"github.com/stretchr/testify/assert"
	"go.kenn.io/go2tla"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/lockcheck"
)

// The daemon recovers a panic and keeps running, so a cache lock that a panic
// leaves held blocks every later build and account removal. These checks read
// the real functions and try every outcome of each call listed in the stubs.
//
// Assumptions:
//   - One caller at a time. The check covers giving locks back, not two callers
//     waiting for each other.
//   - TryLock and TryLockContext take the lock, fail, or (TryLock) find it busy.
//     Unlock always frees the lock, also when it reports an error.
//   - The policy fence is given or refused. Its own code is not read.
//   - A panic starts in one of the stubs that call lockCheckPanics, and the
//     caller recovers it, as the daemon does. A panic in any other call is not
//     covered.
//   - BuildScheduled and the build itself are not covered: go2tla cannot read
//     the DuckDB code they reach.

type lockTaken struct{ name string }

type lockReleased struct{ name string }

type lockCheckPanic struct{ yes bool }

type cacheLockCaller struct{ succeeded bool }

var builderCheckFile = flock.New("builder")

// lockCheckName tells the two file locks apart. go2tla compares a library
// object only with nil, so the stubs give the publication lock as nil.
func lockCheckName(l *flock.Flock) string {
	if l == nil {
		return "publication"
	}
	return "builder"
}

// lockCheckEither gives a result that go2tla explores both ways.
func lockCheckEither() bool { return rand.IntN(2) == 0 }

func lockCheckPanics() {
	if lockCheckEither() {
		_ = &lockCheckPanic{yes: true}
		panic("lock check")
	}
}

var cacheLockStubs = map[string]any{
	"CacheBuilderFileLock": func(string) (*flock.Flock, error) { return builderCheckFile, nil },
	"CacheBuildFileLock":   func(string) (*flock.Flock, error) { return nil, nil },
	"flock.Flock.TryLock": func(l *flock.Flock) (bool, error) {
		if lockCheckEither() {
			return false, errors.New("lock")
		}
		if lockCheckEither() {
			return false, nil
		}
		_ = &lockTaken{name: lockCheckName(l)}
		return true, nil
	},
	"flock.Flock.TryLockContext": func(l *flock.Flock, _ context.Context, _ time.Duration) (bool, error) {
		if lockCheckEither() {
			return false, errors.New("canceled")
		}
		_ = &lockTaken{name: lockCheckName(l)}
		return true, nil
	},
	"flock.Flock.Lock": func(l *flock.Flock) error {
		if lockCheckEither() {
			return errors.New("lock")
		}
		_ = &lockTaken{name: lockCheckName(l)}
		return nil
	},
	"flock.Flock.Unlock": func(l *flock.Flock) error {
		_ = &lockReleased{name: lockCheckName(l)}
		if lockCheckEither() {
			return errors.New("unlock")
		}
		return nil
	},
	"store.Store.AcquireSQLiteConversationPolicyFence": func(
		*store.Store, context.Context, store.ConversationPolicyLockMode,
	) (func(), error) {
		lockCheckPanics()
		if lockCheckEither() {
			return nil, errors.New("canceled")
		}
		_ = &lockTaken{name: "policy"}
		return func() { _ = &lockReleased{name: "policy"} }, nil
	},
	"invalidateSyncStateFile": func(string) error {
		lockCheckPanics()
		if lockCheckEither() {
			return errors.New("invalidate")
		}
		return nil
	},
	"cacheNeedsBuildLockedWithOptions": func(context.Context, string, string, bool, bool, bool) Staleness {
		lockCheckPanics()
		return Staleness{}
	},
	"planCacheMoves": func(*cacheStaging, string, cachePublishPlan) ([]cachePublishMove, error) {
		return []cachePublishMove{{replace: true}}, nil
	},
	"cachePublishPlan.datasets": func(cachePublishPlan) []string { return []string{"messages"} },
	"syncStagedMoveContents":    func(string) error { return nil },
	"syncDestinationParents": func([]cachePublishMove, string, int) error {
		if lockCheckEither() {
			return errors.New("sync")
		}
		return nil
	},
	"commitCacheMarker": func(string, []byte) error {
		lockCheckPanics()
		return nil
	},
}

func lockForMutation(c *cacheLockCaller) {
	defer func() { _ = recover() }()
	release, err := LockCacheAndInvalidateSyncState(context.Background(), nil, "", nil)
	if err != nil {
		return
	}
	c.succeeded = true
	_ = release()
}

// lockForMutationLeaking is the form from before #5163: it gives the builder
// lock back on an error, but not on a panic.
func lockForMutationLeaking(c *cacheLockCaller) {
	defer func() { _ = recover() }()
	builderLock, err := acquireCacheBuildLock(context.Background(), "", nil)
	if err != nil {
		return
	}
	if err := invalidateSyncStateUnderPolicyFence(context.Background(), nil, ""); err != nil {
		_ = builderLock.Unlock()
		return
	}
	c.succeeded = true
	_ = builderLock.Unlock()
}

// lockKeepingPublication gives the builder lock back twice and keeps the
// publication lock, so the totals agree and one lock is still held.
func lockKeepingPublication(*cacheLockCaller) {
	builderLock, err := acquireCacheBuildLock(context.Background(), "", nil)
	if err != nil {
		return
	}
	publicationLock, _ := CacheBuildFileLock("")
	_, _ = publicationLock.TryLockContext(context.Background(), BuilderLockPollInterval)
	_ = builderLock.Unlock()
	_ = builderLock.Unlock()
}

func inspectUnderLock(c *cacheLockCaller) {
	defer func() { _ = recover() }()
	_ = inspectCacheWithBuildLock(context.Background(), "", "", true, nil)
	c.succeeded = true
}

func publishStagedCache(c *cacheLockCaller) {
	defer func() { _ = recover() }()
	staging := &cacheStaging{policyDBPath: "archive"}
	c.succeeded = publishCacheWithBeforeMarker(context.Background(), staging, "", cachePublishPlan{}, nil, nil) == nil
}

func TestGo2tlaCacheLocksReleased(t *testing.T) {
	for name, caller := range map[string]func(*cacheLockCaller){
		"mutation": lockForMutation,
		"inspect":  inspectUnderLock,
		"publish":  publishStagedCache,
	} {
		t.Run(name, func(t *testing.T) {
			check := cacheLockScenario(t, caller)
			check.Verify(t, "CacheLocks.tla")

			// Reached: the caller can panic, and it can succeed.
			check.Rules = map[string]func(*cacheLockCaller) bool{"NeverPanics": neverPanics}
			check.ExpectViolation(t, "", "NeverPanics")
			check.Rules = map[string]func(*cacheLockCaller) bool{"NeverSucceeds": neverSucceeds}
			check.ExpectViolation(t, "", "NeverSucceeds")
		})
	}
}

func TestGo2tlaCacheLocksReleasedControl(t *testing.T) {
	check := cacheLockScenario(t, lockForMutationLeaking)
	found := check.ExpectViolation(t, "CacheLocks.tla", "EveryLockReleased")
	assert.Contains(t, found.State["goHeap"], "lockCheckPanic@", "the leak must come from the panic")

	check = cacheLockScenario(t, lockKeepingPublication)
	check.ExpectViolation(t, "CacheLocks.tla", "EveryLockReleased")
}

func cacheLockScenario(t *testing.T, caller func(*cacheLockCaller)) go2tla.Scenario[*cacheLockCaller] {
	t.Helper()
	lockcheck.Prepare(t)
	return go2tla.Scenario[*cacheLockCaller]{
		Setup:  func() *cacheLockCaller { return &cacheLockCaller{} },
		Actors: map[string]func(*cacheLockCaller){"Caller": caller},
		Stubs:  cacheLockStubs,
	}
}

func neverPanics(*cacheLockCaller) bool {
	for _, p := range go2tla.All[*lockCheckPanic]() {
		if p.yes {
			return false
		}
	}
	return true
}

func neverSucceeds(c *cacheLockCaller) bool { return !c.succeeded }
