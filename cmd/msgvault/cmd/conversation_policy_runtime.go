package cmd

import (
	"context"
	"errors"
	"fmt"
	"go.kenn.io/msgvault/internal/api/idletrack"
	"time"

	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
)

// Reload only sanitized policy data, preserving the invocation's CLI overrides.
func currentConversationPolicySettingsSource(state *invocation) func() (conversationpolicy.Settings, error) {
	return func() (conversationpolicy.Settings, error) {
		if state == nil || state.cfg == nil {
			return conversationpolicy.Settings{}, errors.New("conversation policy configuration is unavailable")
		}
		snapshot, err := config.ReadConfigFile(state.cfg.ConfigFilePath())
		if err != nil {
			return conversationpolicy.Settings{}, err
		}
		if !snapshot.Exists {
			return conversationpolicy.Settings{}, errors.New("conversation policy configuration file is missing")
		}
		loaded, err := state.cfg.ReloadConfigFile(snapshot)
		if err != nil {
			return conversationpolicy.Settings{}, err
		}
		return loaded.ConversationPolicySettings(), nil
	}
}

// Direct callers block on configuration/expiry failures; the daemon runs the
// initial pass in runConversationPolicyBackground after HTTP starts and gates
// background derived consumers on policyReady. A cleanup failure can be
// retried because the committed policy already fences reads and publications.
func initializeConversationPolicy(ctx context.Context, st *store.Store, cfg *config.Config, now time.Time) error {
	if cfg == nil {
		return errors.New("conversation policy configuration is unavailable")
	}
	return initializeConversationPolicySettings(ctx, st, cfg.ConversationPolicySettings(), now)
}

func initializeConversationPolicySettings(ctx context.Context, st *store.Store, settings conversationpolicy.Settings, now time.Time) error {
	due, err := st.ConversationPolicyRefreshDue(ctx, settings, now)
	if err != nil {
		return fmt.Errorf("configure conversation policy: %w", err)
	}
	if due {
		if _, err := st.ConfigureConversationPolicy(ctx, settings, now); err != nil {
			return fmt.Errorf("configure conversation policy: %w", err)
		}
		if _, err := st.ExpireConversationPolicy(ctx, now); err != nil {
			return fmt.Errorf("expire conversation policy: %w", err)
		}
		if _, err := st.ReconfigureConversationPolicy(ctx, now); err != nil {
			return fmt.Errorf("reconfigure conversation policy: %w", err)
		}
	}
	if err := cleanupConversationPolicyRuntime(ctx, st); err != nil {
		loggerFromContext(ctx).Warn("conversation policy derived cleanup pending", "error", err)
	}
	return nil
}

func refreshConversationPolicyRuntime(ctx context.Context, st *store.Store, settings conversationpolicy.Settings, now time.Time) error {
	_, configureErr := st.ConfigureConversationPolicy(ctx, settings, now)
	_, expireErr := st.ExpireConversationPolicy(ctx, now)
	var reconfigureErr error
	if expireErr == nil {
		_, reconfigureErr = st.ReconfigureConversationPolicy(ctx, now)
	}
	return errors.Join(configureErr, expireErr, reconfigureErr, cleanupConversationPolicyRuntime(ctx, st))
}

func cleanupConversationPolicyRuntime(ctx context.Context, st *store.Store) (err error) {
	_, pending, err := st.ConversationPolicyCleanupPending(ctx)
	if err != nil || !pending {
		return err
	}
	lanes, closeLanes, err := openConversationPolicyCleanupLanes(ctx, st)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, closeLanes()) }()
	return reconcileConversationPolicyCleanup(ctx, st, lanes)
}

func refreshConversationPolicyFromSource(ctx context.Context, st *store.Store, source func() (conversationpolicy.Settings, error), now time.Time) error {
	settings, err := source()
	if err != nil {
		// Refresh with the last validated persisted settings. A broken reload must
		// neither replace them with defaults nor freeze activity attribution.
		reloadErr := fmt.Errorf("reload conversation policy: %w", err)
		stored, readErr := st.ConversationPolicySettingsContext(ctx)
		if readErr != nil {
			_, expiryErr := st.ExpireConversationPolicy(ctx, now)
			var reconfigureErr error
			if expiryErr == nil {
				_, reconfigureErr = st.ReconfigureConversationPolicy(ctx, now)
			}
			return errors.Join(reloadErr, readErr, expiryErr, reconfigureErr, cleanupConversationPolicyRuntime(ctx, st))
		}
		if !conversationPolicyRefreshDue(ctx, st, stored, now) {
			return errors.Join(reloadErr, cleanupConversationPolicyRuntime(ctx, st))
		}
		return errors.Join(reloadErr, refreshConversationPolicyRuntime(ctx, st, stored, now))
	}
	if !conversationPolicyRefreshDue(ctx, st, settings, now) {
		// An idle tick still retries cleanup that an earlier pass left pending.
		return cleanupConversationPolicyRuntime(ctx, st)
	}
	return refreshConversationPolicyRuntime(ctx, st, settings, now)
}

// conversationPolicyRefreshDue lets an idle tick skip the exclusive policy
// lock. A failed check refreshes anyway, which is always safe.
func conversationPolicyRefreshDue(ctx context.Context, st *store.Store, settings conversationpolicy.Settings, now time.Time) bool {
	due, err := st.ConversationPolicyRefreshDue(ctx, settings, now)
	if err != nil {
		loggerFromContext(ctx).Debug("conversation policy refresh check failed; refreshing", "error", err)
		return true
	}
	return due
}

// A bad reload does not stop a scheduled importer: enforce the persisted,
// validated settings before allowing it to ingest new messages.
func refreshConversationPolicyForSync(ctx context.Context, st *store.Store, source func() (conversationpolicy.Settings, error), now time.Time) error {
	settings, err := source()
	if err != nil {
		loggerFromContext(ctx).Warn("conversation policy reload failed; retaining validated settings", "error", err)
		settings, err = st.ConversationPolicySettingsContext(ctx)
		if err != nil {
			return fmt.Errorf("read retained conversation policy: %w", err)
		}
	}
	return initializeConversationPolicySettings(ctx, st, settings, now)
}

func withMaintenanceWork(ctx context.Context, idle *idletrack.Tracker, fn func()) bool {
	done, ok := idle.BeginMaintenanceWorkContext(ctx)
	if !ok {
		return false
	}
	defer done()
	fn()
	return true
}

func runConversationPolicyRuntime(ctx context.Context, st *store.Store, idle *idletrack.Tracker, source func() (conversationpolicy.Settings, error), ticks <-chan time.Time, nowFunc func() time.Time, afterRefresh func(error)) {
	for {
		select {
		case <-ctx.Done():
			return
		case tickTime, ok := <-ticks:
			if !ok {
				return
			}
			now := tickTime
			if nowFunc != nil {
				now = nowFunc()
			}
			if !withMaintenanceWork(ctx, idle, func() {
				// Refresh first so due hints, revisits and expiries are applied
				// before the check; anything it still finds was missed by a writer.
				afterRefresh(errors.Join(
					refreshConversationPolicyFromSource(ctx, st, source, now),
					reconcileConversationPolicyActivity(ctx, st, now),
				))
			}) {
				return
			}
		}
	}
}

// conversationPolicyReconcileRooms bounds each tick's background rescan, so a
// full pass over N managed rooms takes about N/16 minutes.
const conversationPolicyReconcileRooms = 16

// reconcileConversationPolicyActivity marks rooms whose stored activity or
// tier no longer matches their messages, so the next tick's refresh repairs
// them. A marked room means some write path changed activity without a hint.
func reconcileConversationPolicyActivity(ctx context.Context, st *store.Store, now time.Time) error {
	drifted, err := st.ReconcileConversationPolicyActivity(ctx, now, conversationPolicyReconcileRooms)
	if err != nil {
		return fmt.Errorf("reconcile conversation policy activity: %w", err)
	}
	if len(drifted) > 0 {
		loggerFromContext(ctx).Warn("conversation policy activity was stale; scheduled a full rescan", "conversation_ids", drifted)
	}
	return nil
}

var initializeServeConversationPolicy = initializeConversationPolicy

// runConversationPolicyBackground runs the initial conversation policy refresh
// after archive upgrades finish, closes policyReady once a pass succeeds, and
// continues refreshing on each tick. Consumers that derive analytics or
// embeddings wait on policyReady while HTTP readiness answers immediately.
// Each active refresh acquires maintenance work on idle so autostarted daemons
// do not idle out mid-refresh while allowing idle shutdown between ticks.
// When ticks is nil, a one-minute ticker starts after the initial pass finishes
// and refreshes evaluate against time.Now() so queued ticks cannot mimic a
// clock rollback.
func runConversationPolicyBackground(
	ctx context.Context,
	st *store.Store,
	cfg *config.Config,
	idle *idletrack.Tracker,
	upgradeReady <-chan struct{},
	policyReady chan<- struct{},
	source func() (conversationpolicy.Settings, error),
	ticks <-chan time.Time,
	afterRefresh func(error),
) {
	select {
	case <-ctx.Done():
		return
	case <-upgradeReady:
	}

	var initialized bool
	if !withMaintenanceWork(ctx, idle, func() {
		err := initializeServeConversationPolicy(ctx, st, cfg, time.Now())
		afterRefresh(err)
		if err == nil {
			close(policyReady)
			initialized = true
		}
	}) {
		return
	}

	var nowFunc func() time.Time
	if ticks == nil {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		ticks = ticker.C
		nowFunc = time.Now
	}

	if initialized {
		runConversationPolicyRuntime(ctx, st, idle, source, ticks, nowFunc, afterRefresh)
		return
	}

	for {
		select {
		case <-ctx.Done():
			return
		case tickTime, ok := <-ticks:
			if !ok {
				return
			}
			now := tickTime
			if nowFunc != nil {
				now = nowFunc()
			}
			if !withMaintenanceWork(ctx, idle, func() {
				settings, reloadErr := source()
				if reloadErr == nil {
					err := initializeConversationPolicySettings(ctx, st, settings, now)
					afterRefresh(err)
					if err == nil {
						close(policyReady)
						initialized = true
					}
					return
				}
				// If config.toml is missing or unreadable on retry, apply the
				// validated startup settings so policyReady can still open once
				// archive writes succeed.
				err := initializeServeConversationPolicy(ctx, st, cfg, now)
				if err != nil {
					afterRefresh(errors.Join(fmt.Errorf("reload conversation policy: %w", reloadErr), err))
					return
				}
				loggerFromContext(ctx).Warn("could not reload config.toml; applied conversation policy settings loaded at startup", "error", reloadErr)
				afterRefresh(nil)
				close(policyReady)
				initialized = true
			}) {
				return
			}
			if initialized {
				runConversationPolicyRuntime(ctx, st, idle, source, ticks, nowFunc, afterRefresh)
				return
			}
		}
	}
}
