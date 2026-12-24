package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/gofrs/flock"
	"github.com/spf13/cobra"

	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/textutil"
	apiclient "go.kenn.io/msgvault/pkg/client"
	"go.kenn.io/msgvault/pkg/client/generated"
)

const (
	localDaemonAuthProbeTimeout        = 2 * time.Second
	localDaemonAuthProbeHeader         = "X-Msgvault-Local-Daemon-Probe"
	localDaemonAuthProbeValue          = "auth"
	localDaemonAutoStartReadyTimeout   = 30 * time.Minute
	localDaemonStartupProgressDelay    = 2 * time.Second
	localDaemonStartupProgressInterval = 10 * time.Second
)

// runStartupMigrationsContext uses the invocation's config and logger for the
// migration. Callers with a cancellable command context pass it through.
func runStartupMigrationsContext(ctx context.Context, s *store.Store, state *invocation) error {
	currentCfg, currentLogger := invocationConfigLogger(state)
	if currentCfg == nil {
		return errors.New("configuration is unavailable")
	}
	addrs := currentCfg.Identity.Addresses
	res, err := s.RunStartupMigrationsContext(ctx, addrs)
	if err != nil {
		currentLogger.Warn("startup migration failed", "error", err)
		return err
	}
	// Success cases log at Info (the operation succeeded; res.Notice is
	// the user-facing surface on stderr). Reserved Warn for the actual
	// error path above.
	switch {
	case res.Deferred:
		currentLogger.Info("legacy [identity] block in config detected (migration deferred until a source exists)",
			"address_count", res.AddressCount,
			"hint", "run 'msgvault add-account ...' to create a source; the migration will retry on the next command")
	case res.Applied:
		currentLogger.Info("legacy identity migrated",
			"addresses", res.AddressCount,
			"sources", res.SourceCount)
	}
	if res.Notice != "" {
		fmt.Fprintln(os.Stderr, res.Notice)
	}
	return nil
}

// runStartupMigrationsForIngest is the pre-source-create hook for ingest
// commands. The only startup migration today is MigrateLegacyIdentityConfig,
// which writes to account_identities — and any pre-source-create write
// races ConfirmDefaultIdentity by populating identity rows before the
// source's own identifier is confirmed, causing ConfirmDefaultIdentity's
// `len(existing) > 0` guard to skip the source's own address (regression
// caught upstream at iter20).
//
// All ingest paths already invoke runPostSourceCreateMigrationsForInvocation after
// ConfirmDefaultIdentity, which handles the legacy migration correctly
// in the deferred (no-source) case and is a no-op once the migration
// sentinel is set. So this pre-source call is intentionally a no-op
// to avoid the race. Kept as a named hook so future startup work that
// genuinely belongs *before* source creation has an obvious place to
// land without re-introducing the legacy-identity race.
func runStartupMigrationsForIngest(s *store.Store) error {
	_ = s
	return nil
}

func runPostSourceCreateMigrationsForInvocation(ctx context.Context, s *store.Store, state *invocation) error {
	if state == nil {
		return errors.New("invocation state is required")
	}
	return runStartupMigrationsContext(ctx, s, state)
}

func invocationConfigLogger(state *invocation) (*config.Config, *slog.Logger) {
	if state != nil {
		return state.cfg, state.logger
	}
	return nil, nil
}

// HTTPStoreKind identifies which HTTP endpoint a CLI command is using.
type HTTPStoreKind string

const (
	HTTPStoreConfiguredRemote HTTPStoreKind = "configured_remote"
	HTTPStoreLocalDaemon      HTTPStoreKind = "local_daemon"
	HTTPStoreAgentDelegated   HTTPStoreKind = "agent_delegated"
)

// Agent delegation flags — populated by init, consumed in openAgentDelegatedStore.
func registerAgentFlags(root *cobra.Command) {
	flags := root.PersistentFlags()
	flags.String("agent-url", "",
		"Daemon URL for agent-delegated mode (requires --agent-token-file)")
	flags.String("agent-token-file", "",
		"Path to a file containing the agent grant secret (requires --agent-url)")
	flags.Bool("agent-allow-insecure", false,
		"Allow plain HTTP for agent-delegated connections (trusted networks only)")
}

// isAgentMode returns true when either --agent-url or --agent-token-file is
// provided, including an explicit empty value. Either flag signals a delegation
// request; openAgentDelegatedStore requires both values before opening a client.
func isAgentMode(state *invocation) bool {
	if state != nil {
		o := state.options
		return o.agentURL != "" || o.agentTokenFile != "" || o.agentURLChanged || o.agentTokenChanged
	}
	return false
}

// openAgentDelegatedStore creates a daemonclient.Client authenticated with an
// agent grant secret read from the file named by --agent-token-file.
func openAgentDelegatedStore(ctx context.Context, state *invocation) (*daemonclient.Client, HTTPStoreInfo, error) {
	state = invocationState(ctx, state)
	if state == nil {
		return nil, HTTPStoreInfo{}, errors.New("invocation state is required")
	}
	o := state.options
	if o.agentURL == "" {
		return nil, HTTPStoreInfo{}, errors.New("--agent-url is required for agent-delegated mode")
	}
	if o.agentTokenFile == "" {
		return nil, HTTPStoreInfo{}, errors.New("--agent-token-file is required for agent-delegated mode")
	}
	if o.useLocal {
		return nil, HTTPStoreInfo{}, errors.New(
			"--local and --agent-url are incompatible: agent-delegated mode targets a specific remote daemon")
	}
	raw, err := os.ReadFile(o.agentTokenFile)
	if err != nil {
		return nil, HTTPStoreInfo{}, fmt.Errorf("read agent token file %q: %w", o.agentTokenFile, err)
	}
	token := strings.TrimSpace(string(raw))
	if token == "" {
		return nil, HTTPStoreInfo{}, fmt.Errorf("agent token file %q is empty", o.agentTokenFile)
	}
	st, err := newDaemonCLIClient(ctx, daemonclient.Config{
		URL:           o.agentURL,
		AgentToken:    token,
		AllowInsecure: o.agentAllowInsecure,
	})
	if err != nil {
		return nil, HTTPStoreInfo{}, err
	}
	st.SetBusyNotifier(reportDaemonBusyWait)
	if err := verifyRemoteAPISchemaVersion(ctx, st); err != nil {
		_ = st.Close()
		if apiErr, ok := errors.AsType[*daemonclient.APIError](err); ok && apiErr.Status == http.StatusUnauthorized {
			return nil, HTTPStoreInfo{}, fmt.Errorf("agent authentication failed: token is invalid, expired, revoked, or agent access is disabled: %w", apiErr)
		}
		return nil, HTTPStoreInfo{}, err
	}
	// Older keyless daemons accept the health probe but ignore agent tokens.
	// Require the daemon to confirm that it authenticated this token as delegated.
	session, err := daemonclient.APIResponse(st,
		func(api *apiclient.Client) (*generated.GetSessionResp, error) {
			return api.GetSessionWithResponse(ctx)
		})
	if err != nil {
		_ = st.Close()
		return nil, HTTPStoreInfo{}, fmt.Errorf("verify agent authentication: %w", err)
	}
	if session.JSON200 == nil || session.JSON200.AuthMode != generated.Delegated {
		_ = st.Close()
		return nil, HTTPStoreInfo{}, errors.New("verify agent authentication: daemon did not authenticate the token as delegated; check agent access and upgrade the daemon if needed")
	}
	return st, HTTPStoreInfo{
		Kind: HTTPStoreAgentDelegated,
		URL:  o.agentURL,
	}, nil
}

// HTTPStoreInfo carries the selected daemon endpoint alongside the client.
// Commands use it for user-facing endpoint labels and local-daemon cwd policy.
type HTTPStoreInfo struct {
	Kind                     HTTPStoreKind
	URL                      string
	StartedLocalDaemon       bool
	DaemonLogPath            string
	StartupCacheBuildOutcome startupCacheBuildOutcome

	// localToken is the private runtime token of the local daemon.
	localToken string
}

// IsRemoteMode returns true when CLI requests should target the configured
// remote daemon instead of this machine's local daemon.
// Resolution order:
//  1. --local flag → local daemon
//  2. [remote].url set in config → configured remote daemon
//  3. Default → local daemon
func IsRemoteMode(state *invocation) bool {
	return isRemoteModeFor(state)
}

func isRemoteModeFor(state *invocation) bool {
	if state == nil {
		return false
	}
	options := state.options
	currentCfg := state.cfg
	if options.useLocal {
		return false
	}
	return currentCfg != nil && currentCfg.Remote.URL != ""
}

// OpenHTTPStore returns the HTTP store that ordinary CLI commands should use.
// A configured [remote].url wins unless --local was passed. Otherwise the local
// daemon is discovered or started so SQLite remains owned by one long-lived
// process.
func OpenHTTPStore(ctx context.Context) (*daemonclient.Client, HTTPStoreInfo, error) {
	return openHTTPStoreWithStartupCacheIntent(ctx, startupCacheBuildIntentNone)
}

// newLocalDaemonClient connects to the local daemon described by rt.
func newLocalDaemonClient(ctx context.Context, cfg *config.Config, rt *DaemonRuntime) (*daemonclient.Client, error) {
	st, err := newDaemonCLIClient(ctx, daemonclient.Config{
		URL:              urlFromDaemonRuntime(rt),
		APIKey:           cfg.Server.AuthenticationKey(),
		LocalDaemonToken: rt.Record.Metadata[runtimeShutdownToken],
		AllowInsecure:    true,
		HTTPClient:       provedDaemonHTTPClient(currentDaemonRecords(cfg.Data.DataDir, rt.Record)),
	})
	if err != nil {
		return nil, err
	}
	st.SetBusyNotifier(reportDaemonBusyWait)
	return st, nil
}

func openHTTPStoreWithStartupCacheIntent(
	ctx context.Context,
	intent startupCacheBuildIntent,
) (*daemonclient.Client, HTTPStoreInfo, error) {
	inv := invocationFromContext(ctx)
	// Agent-delegated mode is checked first: it operates without a local config.
	if isAgentMode(inv) {
		return openAgentDelegatedStore(ctx, inv)
	}
	if inv == nil {
		return nil, HTTPStoreInfo{}, errors.New("invocation state is required")
	}
	currentCfg := inv.cfg
	if currentCfg == nil {
		return nil, HTTPStoreInfo{}, errors.New("nil config")
	}
	if isRemoteModeFor(inv) {
		st, err := openRemoteStore(ctx, inv)
		if err != nil {
			return nil, HTTPStoreInfo{}, err
		}
		return st, HTTPStoreInfo{
			Kind: HTTPStoreConfiguredRemote,
			URL:  currentCfg.Remote.URL,
		}, nil
	}

	rt, startup, err := ensureLocalDaemonRuntimeWithStartupCacheIntent(ctx, currentCfg, intent)
	if err != nil {
		return nil, HTTPStoreInfo{}, err
	}
	if err := currentCfg.ResolveServerKey(); err != nil {
		return nil, HTTPStoreInfo{}, fmt.Errorf("resolve server API key after local daemon startup: %w", err)
	}
	url := urlFromDaemonRuntime(rt)
	st, err := newLocalDaemonClient(ctx, currentCfg, rt)
	if err != nil {
		return nil, HTTPStoreInfo{}, err
	}
	reportRetainedDaemonVersion(ctx, os.Stderr, rt)
	return st, HTTPStoreInfo{
		Kind:                     HTTPStoreLocalDaemon,
		URL:                      url,
		StartedLocalDaemon:       startup.Started,
		DaemonLogPath:            startup.LogPath,
		StartupCacheBuildOutcome: startup.Outcome,
		localToken:               rt.Record.Metadata[runtimeShutdownToken],
	}, nil
}

// reportDaemonBusyWait surfaces gate contention while the client retries:
// without it a command queued behind a long operation looks hung.
func reportDaemonBusyWait(message string) {
	_, _ = fmt.Fprintf(os.Stderr, "Waiting: %s (Ctrl+C to cancel).\n", message)
}

func newDaemonCLIClient(ctx context.Context, clientConfig daemonclient.Config) (*daemonclient.Client, error) {
	clientConfig.Context = ctx
	clientConfig.RequestMode = daemonclient.RequestModeCLI
	return daemonclient.New(clientConfig)
}

func openRemoteStore(ctx context.Context, state *invocation) (*daemonclient.Client, error) {
	state = invocationState(ctx, state)
	if state == nil || state.cfg == nil {
		return nil, errors.New("invocation state is required")
	}
	currentCfg := state.cfg
	clientConfig := daemonclient.Config{
		URL:           currentCfg.Remote.URL,
		AllowInsecure: currentCfg.Remote.AllowInsecure,
	}
	if len(currentCfg.Remote.CredentialProvider) > 0 {
		source, err := remoteCredentialSource(currentCfg)
		if err != nil {
			return nil, err
		}
		clientConfig.Credential = source.Token
	} else {
		if err := currentCfg.ResolveRemoteKey(); err != nil {
			return nil, err
		}
		clientConfig.APIKey = currentCfg.Remote.AuthenticationKey()
	}
	st, err := newDaemonCLIClient(ctx, clientConfig)
	if err != nil {
		return nil, err
	}
	st.SetBusyNotifier(reportDaemonBusyWait)
	if err := verifyRemoteAPISchemaVersion(ctx, st); err != nil {
		_ = st.Close()
		return nil, err
	}
	return st, nil
}

func invocationState(ctx context.Context, state *invocation) *invocation {
	if state != nil {
		return state
	}
	return invocationFromContext(ctx)
}

// remoteAPISchemaCheckEnabled gates the remote schema probe. Production code
// never clears it; the CLI test package disables it in TestMain because its
// stub remote daemons serve single routes without /api/v1/health, and the
// probe's own tests re-enable it.
var remoteAPISchemaCheckEnabled = true

// verifyRemoteAPISchemaVersion refuses a remote daemon whose API schema has a
// different major version or is older than this CLI's. Local daemons are checked
// against their on-disk runtime record instead (daemonRuntimeCompatibilityError);
// a configured remote has no record, so the daemon reports its version on
// authenticated /api/v1/health. Routes changed meaning at 2.0.0 (the old
// analytical /people/{id} became the durable person detail), so decoding a
// mismatched peer's response would silently produce wrong data rather than
// an error.
func verifyRemoteAPISchemaVersion(ctx context.Context, client *daemonclient.Client) error {
	if !remoteAPISchemaCheckEnabled {
		return nil
	}
	response, err := daemonclient.APIResponse(client,
		func(api *apiclient.Client) (*generated.GetHealthResp, error) {
			return api.GetHealthWithResponse(ctx)
		})
	if err != nil {
		return fmt.Errorf("verify remote daemon API schema version: %w", err)
	}
	if response.JSON200 == nil {
		return errors.New("verify remote daemon API schema version: empty health response")
	}
	var version string
	if response.JSON200.APISchemaVersion != nil {
		version = *response.JSON200.APISchemaVersion
	}
	return apiSchemaCompatibilityError(version)
}

type localDaemonStartupInfo struct {
	Started bool
	LogPath string
	Outcome startupCacheBuildOutcome
}

func ensureLocalDaemonRuntimeWithStartupCacheIntent(
	ctx context.Context,
	c *config.Config,
	intent startupCacheBuildIntent,
) (*DaemonRuntime, localDaemonStartupInfo, error) {
	if c == nil {
		return nil, localDaemonStartupInfo{}, errors.New("nil config")
	}
	if err := c.ResolveServerKey(); err != nil {
		return nil, localDaemonStartupInfo{}, err
	}
	// With auto-start disabled a supervisor owns the daemon lifecycle, and
	// replacing a daemon means starting its successor, so reuse any compatible
	// daemon that is running instead of restarting it.
	autoStart := c.Server.DaemonAutoStartEnabled()
	restartPolicy := c.Server.DaemonAutoRestart
	// A daemon must not be replaced by one this config cannot start.
	configErr := c.DaemonConfigError()
	if !autoStart || configErr != nil {
		restartPolicy = config.DaemonAutoRestartNever
	}
	if err := os.MkdirAll(c.Data.DataDir, 0o700); err != nil {
		return nil, localDaemonStartupInfo{}, fmt.Errorf("create data directory: %w", err)
	}
	if rt := findDaemonRuntime(ctx, c.Data.DataDir); rt != nil &&
		!shouldUpgradeDaemonRuntimeWithPolicy(rt, Version, restartPolicy) {
		if err := probeLocalDaemonAuth(ctx, rt, c); err != nil {
			return nil, localDaemonStartupInfo{}, err
		}
		return rt, localDaemonStartupInfo{}, nil
	}

	// No usable daemon was found. If a direct CLI writer owns the archive,
	// fail fast with a clear message instead of spawning a daemon that cannot
	// claim the held write-owner lock.
	if err := daemonAutostartPreflight(ctx, c); err != nil {
		return nil, localDaemonStartupInfo{}, err
	}

	launchLock, ok := acquireBackgroundLaunchLock(c.Data.DataDir)
	if ok {
		// Acquiring the launch lock is not proof no daemon start is underway: a
		// prior `daemon start` releases the lock after its short readiness wait
		// while its background child may still be initializing (a live runtime
		// record not yet answering the ping). Spawning now would race a
		// duplicate daemon onto the port/ownership lock. Release and fall into
		// the wait path, mirroring the waited-acquisition guard below.
		inProgress, err := daemonStartInProgress(ctx, c.Data.DataDir)
		if err != nil {
			_ = launchLock.Unlock()
			return nil, localDaemonStartupInfo{}, err
		}
		if inProgress {
			_ = launchLock.Unlock()
			ok = false
		}
	}
	if !ok {
		_, _ = fmt.Fprintf(os.Stderr,
			"Another msgvault daemon start is in progress; waiting up to %s for readiness.\n",
			compactDuration(localDaemonAutoStartReadyTimeout))
		rt, acquiredLock, err := waitForUsableBackgroundRuntimeOrLaunchLock(
			ctx, c.Data.DataDir, restartPolicy, localDaemonAutoStartReadyTimeout,
		)
		if err != nil {
			return nil, localDaemonStartupInfo{}, err
		}
		if rt != nil {
			if err := probeLocalDaemonAuth(ctx, rt, c); err != nil {
				return nil, localDaemonStartupInfo{}, err
			}
			return rt, localDaemonStartupInfo{}, nil
		}
		if acquiredLock != nil {
			launchLock = acquiredLock
		} else {
			return nil, localDaemonStartupInfo{},
				errors.New("msgvault daemon start is already in progress")
		}
	}
	defer func() { _ = launchLock.Unlock() }()

	incompatibleGuidance := "run `msgvault daemon stop` or retry with --local"
	if !autoStart {
		incompatibleGuidance = "restart or upgrade the supervised service"
	}
	prep, err := prepareBackgroundDaemonStart(ctx, c, restartPolicy, incompatibleGuidance, loggerFromContext(ctx))
	if errors.Is(err, errIncompatibleDaemon) && configErr != nil && autoStart {
		return nil, localDaemonStartupInfo{}, daemonConfigStartError(configErr)
	}
	if err != nil {
		return nil, localDaemonStartupInfo{}, err
	}
	if rt := prep.Reusable; rt != nil {
		if err := probeLocalDaemonAuth(ctx, rt, c); err != nil {
			return nil, localDaemonStartupInfo{}, err
		}
		return rt, localDaemonStartupInfo{}, nil
	}
	if !autoStart {
		return nil, localDaemonStartupInfo{}, localDaemonAutoStartDisabledError(c.Data.DataDir)
	}
	if configErr != nil {
		return nil, localDaemonStartupInfo{}, daemonConfigStartError(configErr)
	}

	startedAt := time.Now()
	options := invocationOptions{}
	if state := invocationFromContext(ctx); state != nil {
		options = state.options
	}
	proc, err := startServeBackgroundProcessForRun(c, backgroundServeStartOptions{
		Persistent:       prep.Persistent,
		CacheBuildIntent: intent,
		Invocation:       &options,
	})
	if err != nil {
		return nil, localDaemonStartupInfo{}, fmt.Errorf("start background daemon: %w", err)
	}
	defer func() { _ = proc.releaseProcessTree() }()
	stopProgress := reportLocalDaemonStartup(ctx, proc)
	defer func() { stopProgress() }()
	startupDeadline := time.Now().Add(localDaemonAutoStartReadyTimeout)
	rt, ready, err := waitForBackgroundServeReadyForRun(
		ctx, c.Data.DataDir, proc.Wait, localDaemonAutoStartReadyTimeout,
	)
	if err != nil {
		startupErr := backgroundServeStartupError(err, proc)
		if intent != startupCacheBuildIntentNone && ctx.Err() != nil {
			stopErr := stopBackgroundServeStartupForRun(proc)
			if stopErr != nil {
				startupErr = errors.Join(startupErr,
					fmt.Errorf("stop canceled daemon startup: %w", stopErr))
			}
		}
		return nil, localDaemonStartupInfo{}, startupErr
	}
	if !ready {
		return nil, localDaemonStartupInfo{}, fmt.Errorf(
			"msgvault daemon did not become ready within %s (pid %d)\nLogs: %s",
			localDaemonAutoStartReadyTimeout, proc.PID, proc.LogPath,
		)
	}
	if intent != startupCacheBuildIntentNone {
		outcomeTimeout := time.Until(startupDeadline)
		if outcomeTimeout <= 0 {
			outcomeTimeout = time.Nanosecond
		}
		rt, _, err = waitForStartupCacheBuildOutcome(
			ctx, c.Data.DataDir, proc, rt, outcomeTimeout,
		)
		if err != nil {
			startupErr := backgroundServeStartupError(err, proc)
			if ctx.Err() != nil {
				stopErr := stopBackgroundServeStartupForRun(proc)
				if stopErr != nil {
					startupErr = errors.Join(startupErr,
						fmt.Errorf("stop canceled daemon startup: %w", stopErr))
				}
			}
			return nil, localDaemonStartupInfo{}, startupErr
		}
	}
	stopProgress()
	stopProgress = func() {}
	if intent != startupCacheBuildIntentNone {
		_, _ = fmt.Fprintf(os.Stderr, "Daemon ready after %s.\n",
			time.Since(startedAt).Round(time.Second))
	}
	return rt, localDaemonStartupInfo{
		Started: true,
		LogPath: proc.LogPath,
		Outcome: startupCacheBuildOutcomeFromRuntime(rt),
	}, nil
}

// daemonConfigStartError refuses to start a daemon from a config it would reject.
func daemonConfigStartError(err error) error {
	return fmt.Errorf("start background daemon: daemon config invalid: %w", err)
}

// errLocalDaemonAutoStartDisabled marks a local resolution that found no
// usable daemon while [server].daemon_auto_start is false.
var errLocalDaemonAutoStartDisabled = errors.New("local daemon auto-start is disabled")

func localDaemonAutoStartDisabledError(dataDir string) error {
	return fmt.Errorf(
		"%w: no usable msgvault daemon is running for %s and [server] daemon_auto_start is false; "+
			"start the supervised daemon or run `msgvault daemon start`, then retry",
		errLocalDaemonAutoStartDisabled, dataDir)
}

// waitForStartupCacheBuildOutcome waits after HTTP readiness for a daemon
// started with an explicit cache intent to publish its outcome. A non-empty
// outcome means the background initializer has finished; unconsumed is
// intentionally returned to the caller so it can issue the one HTTP build.
func waitForStartupCacheBuildOutcome(
	ctx context.Context,
	dataDir string,
	proc *backgroundServeProcess,
	rt *DaemonRuntime,
	timeout time.Duration,
) (*DaemonRuntime, startupCacheBuildOutcome, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if timeout <= 0 {
		timeout = localDaemonAutoStartReadyTimeout
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	ticker := time.NewTicker(daemonProbeTick)
	defer ticker.Stop()

	var waitCh <-chan error
	if proc != nil {
		waitCh = proc.Wait
	}
	for {
		current := refreshDaemonRuntimeRecord(dataDir, rt)
		current, outcome, outcomeErr := observeStartupCacheBuildOutcome(dataDir, current)
		if outcomeErr != nil {
			return nil, startupCacheBuildOutcomeNone, outcomeErr
		}
		if outcome != startupCacheBuildOutcomeNone {
			return current, outcome, nil
		}
		select {
		case err := <-waitCh:
			current = refreshDaemonRuntimeRecord(dataDir, current)
			current, outcome, outcomeErr = observeStartupCacheBuildOutcome(dataDir, current)
			if outcomeErr != nil {
				return nil, startupCacheBuildOutcomeNone, outcomeErr
			}
			if outcome != startupCacheBuildOutcomeNone {
				return current, outcome, nil
			}
			if err == nil {
				err = errors.New("server process exited before startup cache outcome")
			}
			return nil, startupCacheBuildOutcomeNone, err
		case <-ctx.Done():
			return nil, startupCacheBuildOutcomeNone, ctx.Err()
		case <-ticker.C:
		case <-timer.C:
			return nil, startupCacheBuildOutcomeNone, fmt.Errorf(
				"daemon did not publish startup cache outcome within %s", timeout)
		}
	}
}

func observeStartupCacheBuildOutcome(
	dataDir string,
	rt *DaemonRuntime,
) (*DaemonRuntime, startupCacheBuildOutcome, error) {
	if outcome := startupCacheBuildOutcomeFromRuntime(rt); outcome != startupCacheBuildOutcomeNone {
		if outcome == startupCacheBuildOutcomeFatal && rt != nil {
			_, _, _ = consumeDurableStartupCacheBuildOutcome(dataDir, rt.Record)
		}
		return rt, outcome, nil
	}
	if rt == nil {
		return nil, startupCacheBuildOutcomeNone, nil
	}
	outcome, found, err := consumeDurableStartupCacheBuildOutcome(dataDir, rt.Record)
	if err != nil || !found {
		return rt, startupCacheBuildOutcomeNone, err
	}
	observed := *rt
	observed.Record.Metadata = maps.Clone(rt.Record.Metadata)
	if observed.Record.Metadata == nil {
		observed.Record.Metadata = make(map[string]string)
	}
	observed.Record.Metadata[runtimeStartupCacheBuildOutcome] = string(outcome)
	return &observed, outcome, nil
}

// refreshDaemonRuntimeRecord reloads the exact process record after readiness.
// A readiness probe can read the record before startup metadata is published,
// then block on the reserved listener until the API server starts. In that
// race, the endpoint is ready but the probe's record snapshot is stale.
func refreshDaemonRuntimeRecord(dataDir string, rt *DaemonRuntime) *DaemonRuntime {
	if rt == nil {
		return nil
	}
	records, err := daemonRuntimeStore(dataDir).List()
	if err != nil {
		return rt
	}
	for _, rec := range records {
		if rec.PID == rt.Record.PID {
			fresh := *rt
			fresh.Record = rec
			return &fresh
		}
	}
	return rt
}

func backgroundServeStartupError(err error, proc *backgroundServeProcess) error {
	if proc == nil {
		return fmt.Errorf("server exited before becoming ready: %w", err)
	}
	lastLog := daemonStartupDiagnostic(proc.LogPath)
	if lastLog != "" {
		return fmt.Errorf(
			"server exited before becoming ready: %w\nLast log: %s\nLogs: %s",
			err, lastLog, proc.LogPath,
		)
	}
	return fmt.Errorf(
		"server exited before becoming ready: %w\nLogs: %s",
		err, proc.LogPath,
	)
}

func reportLocalDaemonStartup(ctx context.Context, proc *backgroundServeProcess) func() {
	if proc == nil {
		return func() {}
	}
	if proc.LogPath != "" {
		_, _ = fmt.Fprintf(os.Stderr, "Starting local msgvault daemon (pid %d). Logs: %s\n", proc.PID, proc.LogPath)
	} else {
		_, _ = fmt.Fprintf(os.Stderr, "Starting local msgvault daemon (pid %d).\n", proc.PID)
	}

	if ctx == nil {
		ctx = context.Background()
	}
	done := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		timer := time.NewTimer(localDaemonStartupProgressDelay)
		defer timer.Stop()
		started := time.Now()
		state := daemonStartupProgressState{}
		announced := false
		for {
			select {
			case <-ctx.Done():
				return
			case <-done:
				return
			case <-timer.C:
			}

			// Only startups that are actually slow get the readiness
			// preamble; fast starts stay to a single announce line.
			if !announced {
				announced = true
				_, _ = fmt.Fprintf(os.Stderr,
					"Waiting for the daemon to become ready (large archives may run migrations; timeout %s).\n",
					compactDuration(localDaemonAutoStartReadyTimeout))
			}

			elapsed := time.Since(started).Round(time.Second)
			message := state.Next(latestDaemonLogLine(proc.LogPath))
			if message == "still waiting" && proc.LogPath != "" {
				_, _ = fmt.Fprintf(os.Stderr,
					"Daemon startup (%s): still waiting. Logs: %s\n",
					elapsed, proc.LogPath)
			} else {
				_, _ = fmt.Fprintf(os.Stderr,
					"Daemon startup (%s): %s\n", elapsed, message)
			}
			timer.Reset(localDaemonStartupProgressInterval)
		}
	}()
	return func() {
		close(done)
		<-finished
	}
}

// compactDuration renders a duration without zero-valued trailing units,
// so a 30-minute timeout reads "30m" instead of "30m0s".
func compactDuration(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

// daemonStartupStepLabels maps internal startup step names to what a user
// should read while waiting. The label must stay truthful for the fast
// no-op case: init_archive_schema runs idempotent CREATEs and only
// sometimes migrates, so it reads "checking", not "migrating".
var daemonStartupStepLabels = map[string]string{
	"open_archive_database": "opening the archive database",
	"init_archive_schema":   "checking the database schema",
	"build_analytics_cache": "building the analytics cache",
	"init_analytics_engine": "starting the analytics engine",
	"init_vector_backend":   "initializing vector search",
	"skip_vector_backend":   "vector search disabled",
	"start_api_server":      "starting the API server",
}

type daemonStartupProgressState struct {
	lastLine   string
	activeStep string
}

func (s *daemonStartupProgressState) Next(line string) string {
	if line == s.lastLine {
		if s.activeStep != "" {
			return "still " + s.activeStep
		}
		return "still waiting"
	}
	s.lastLine = line
	fields, ok := parseLogfmt(strings.TrimSpace(line))
	if ok && fields["step"] != "" {
		switch fields["msg"] {
		case "daemon startup step":
			s.activeStep = daemonStartupStepLabel(fields["step"])
		case "daemon startup step complete", "daemon startup step failed":
			s.activeStep = ""
		}
	}
	return humanizeDaemonLogLine(line)
}

func daemonStartupStepLabel(step string) string {
	if label, ok := daemonStartupStepLabels[step]; ok {
		return label
	}
	return strings.ReplaceAll(step, "_", " ")
}

// humanizeDaemonLogLineKnownKeys are the logfmt keys the humanizer knows how
// to summarize or safely drop. A line carrying any other key (e.g. a panic
// record's panic/stack attrs) is returned raw instead, so summarizing never
// hides critical diagnostics.
var humanizeDaemonLogLineKnownKeys = map[string]bool{
	"time":   true,
	"level":  true,
	"msg":    true,
	"step":   true,
	"detail": true,
	"error":  true,
	"run_id": true,
	"source": true,
}

// humanizeDaemonLogLine turns a logfmt serve.log line into something
// readable for an interactive user. It keeps the msg value, appends
// the step (underscores replaced by spaces), and appends any error,
// dropping time/level/run_id/detail. When the line carries any key the
// humanizer does not recognize (e.g. panic/stack), it returns the raw line so
// no information is hidden. On any parse trouble it also returns the raw line.
// Either way the result is capped at maxDaemonLogLineLen — a raw "sql slow"
// record can embed a multi-kilobyte statement — with the full line always
// available in serve.log, whose path the startup progress already prints.
func humanizeDaemonLogLine(line string) string {
	return truncateDaemonLogLine(summarizeDaemonLogLine(line))
}

func summarizeDaemonLogLine(line string) string {
	line = strings.TrimSpace(line)
	if line == "" {
		return line
	}
	fields, ok := parseLogfmt(line)
	if !ok {
		return line
	}
	msg, hasMsg := fields["msg"]
	if !hasMsg || msg == "" {
		return line
	}
	var sb strings.Builder
	step := fields["step"]
	switch {
	// The startup-step records repeat their own context in msg
	// ("daemon startup step: init archive schema" under a "Daemon
	// startup (2s):" prefix); collapse them to their user-facing
	// label. These records carry arbitrary progress attrs (database,
	// bind, enabled), which are detail — never a reason to fall back
	// to the raw line, so they skip the unknown-key guard below.
	case msg == "daemon startup step" && step != "":
		label := daemonStartupStepLabel(step)
		sb.WriteString(label)
		if step == "build_analytics_cache" && fields["reason"] != "" {
			sb.WriteString(" (")
			if fields["full_rebuild"] == "true" {
				sb.WriteString("full rebuild: ")
			}
			sb.WriteString(fields["reason"])
			sb.WriteString(")")
		}
	case msg == "daemon startup step complete" && step != "":
		sb.WriteString(daemonStartupStepLabel(step))
		sb.WriteString(" (done)")
	case msg == "daemon startup step failed" && step != "":
		sb.WriteString(daemonStartupStepLabel(step))
		sb.WriteString(" (failed)")
	// SQL logger records carry the full statement in stmt — schema
	// migrations dump multiple kilobytes of SQL into a single line.
	// Summarize to the duration; the statement stays in serve.log.
	case msg == "sql slow":
		sb.WriteString("running a slow SQL statement")
		if ms := fields["duration_ms"]; ms != "" {
			sb.WriteString(" (")
			sb.WriteString(ms)
			sb.WriteString("ms)")
		}
	default:
		for key := range fields {
			if !humanizeDaemonLogLineKnownKeys[key] {
				return line
			}
		}
		sb.WriteString(msg)
		if step != "" {
			sb.WriteString(": ")
			sb.WriteString(daemonStartupStepLabel(step))
		}
	}
	if errVal := fields["error"]; errVal != "" {
		sb.WriteString(" : ")
		sb.WriteString(errVal)
	}
	return sb.String()
}

// maxDaemonLogLineLen bounds startup progress lines echoed to the terminal.
// Long enough to keep a panic record's message and value readable, short
// enough that one log line cannot flood the screen.
const maxDaemonLogLineLen = 240

func truncateDaemonLogLine(line string) string {
	if len(line) <= maxDaemonLogLineLen {
		return line
	}
	return textutil.PrefixBytes(line, maxDaemonLogLineLen) + "…"
}

// parseLogfmt is a tolerant parser for slog's text output: space
// separated key=value pairs where values may be bare or double
// quoted with backslash escapes. It returns ok=false when the input
// isn't logfmt-shaped (e.g. a token with no '='), so callers can
// fall back to the raw line.
func parseLogfmt(line string) (map[string]string, bool) {
	fields := map[string]string{}
	i, n := 0, len(line)
	for i < n {
		for i < n && line[i] == ' ' {
			i++
		}
		if i >= n {
			break
		}
		keyStart := i
		for i < n && line[i] != '=' && line[i] != ' ' {
			i++
		}
		if i >= n || line[i] != '=' {
			return nil, false
		}
		key := line[keyStart:i]
		i++ // consume '='
		var val string
		if i < n && line[i] == '"' {
			i++
			var sb strings.Builder
			for i < n {
				c := line[i]
				if c == '\\' && i+1 < n {
					sb.WriteByte(line[i+1])
					i += 2
					continue
				}
				if c == '"' {
					i++
					break
				}
				sb.WriteByte(c)
				i++
			}
			val = sb.String()
		} else {
			valStart := i
			for i < n && line[i] != ' ' {
				i++
			}
			val = line[valStart:i]
		}
		if key != "" {
			fields[key] = val
		}
	}
	return fields, true
}

func daemonLogTail(path string) string {
	if path == "" {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		return ""
	}
	const maxTailBytes int64 = 32 * 1024
	start := max(st.Size()-maxTailBytes, 0)
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return ""
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func latestDaemonLogLine(path string) string {
	tail := daemonLogTail(path)
	return strings.TrimSpace(tail[strings.LastIndexByte(tail, '\n')+1:])
}

func daemonStartupDiagnostic(path string) string {
	lines := strings.Split(daemonLogTail(path), "\n")
	for i, raw := range slices.Backward(lines) {
		line := strings.TrimSpace(raw)
		if strings.HasPrefix(line, backgroundServeLogHeader) {
			break
		}
		if strings.HasPrefix(line, "Error:") {
			lines[i] = line
			for j := i; j < len(lines); j++ {
				if strings.HasPrefix(strings.TrimSpace(lines[j]), "hint:") {
					return strings.Join(lines[i:j], "\n")
				}
				lines[j] = truncateDaemonLogLine(strings.TrimSuffix(lines[j], "\r"))
			}
			return strings.Join(lines[i:], "\n")
		}
	}
	return humanizeDaemonLogLine(lines[len(lines)-1])
}

func probeLocalDaemonAuth(ctx context.Context, rt *DaemonRuntime, c *config.Config) error {
	if rt == nil {
		return errors.New("nil daemon runtime")
	}
	if c == nil {
		return errors.New("nil config")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	url := urlFromDaemonRuntime(rt)
	if url == "" {
		return errors.New("daemon runtime has no usable endpoint")
	}
	switch runtimeRecordIdentity(rt.Record) {
	case createTimeMatch:
	case createTimeMismatch, createTimeSkew, createTimeUnknown:
		proved, err := proveDaemonRuntimeIdentity(ctx, rt.Record)
		if err != nil {
			return fmt.Errorf("prove local daemon identity at %s: %w", url, err)
		}
		if !proved {
			return fmt.Errorf("cannot authenticate local daemon at %s: endpoint did not prove the private runtime secret", url)
		}
	}
	if err := localDaemonAuthIdentityError(url, rt, c); err != nil {
		return err
	}
	if c.Server.AuthenticationKey() == "" && daemonRuntimeAuthFingerprint(rt) == daemonAPIKeyFingerprint("") {
		return nil
	}
	probeCtx, cancel := context.WithTimeout(ctx, localDaemonAuthProbeTimeout)
	defer cancel()

	client, err := localDaemonAPIClient(provedDaemonHTTPClient(onlyDaemonRecord(rt.Record)), url, c.Server.AuthenticationKey(), rt.Record.Metadata[runtimeShutdownToken])
	if err != nil {
		return fmt.Errorf("create local daemon auth probe: %w", err)
	}
	resp, err := client.GetHealthWithResponse(probeCtx, func(_ context.Context, req *http.Request) error {
		req.Header.Set("Accept", "application/json")
		req.Header.Set(localDaemonAuthProbeHeader, localDaemonAuthProbeValue)
		return nil
	})
	// Readiness only needs the status, including an empty successful probe body.
	if resp == nil {
		return fmt.Errorf("probe local daemon authentication at %s: %w", url, err)
	}

	switch resp.StatusCode {
	case http.StatusOK:
		return nil
	case http.StatusUnauthorized:
		return fmt.Errorf(
			"local msgvault daemon at %s rejected the configured [server] api_key; "+
				"the daemon may have been started before config.toml changed. "+
				"Run `msgvault daemon restart` or `msgvault daemon stop` and retry",
			url,
		)
	default:
		return fmt.Errorf(
			"local msgvault daemon at %s failed the authenticated readiness probe: %s",
			url,
			resp.HTTPResponse.Status,
		)
	}
}

func localDaemonAuthIdentityError(url string, rt *DaemonRuntime, c *config.Config) error {
	if rt == nil || c == nil {
		return nil
	}
	if err := c.ResolveServerKey(); err != nil {
		return err
	}
	want := daemonAPIKeyFingerprint(c.Server.AuthenticationKey())
	got := daemonRuntimeAuthFingerprint(rt)
	if got == "" && c.Server.AuthenticationKey() == "" {
		return nil
	}
	if got != want {
		return localDaemonAPIKeyMismatchError(url)
	}
	return nil
}

func daemonRuntimeAuthFingerprint(rt *DaemonRuntime) string {
	if rt == nil || rt.Record.Metadata == nil {
		return ""
	}
	return rt.Record.Metadata[runtimeAuthFingerprint]
}

func localDaemonAPIKeyMismatchError(url string) error {
	return fmt.Errorf(
		"local msgvault daemon at %s was started with a different [server] api_key configuration. "+
			"Run `msgvault daemon restart` or `msgvault daemon stop` and retry",
		url,
	)
}

func waitForUsableBackgroundRuntimeOrLaunchLock(
	ctx context.Context,
	dataDir string,
	policy string,
	timeout time.Duration,
) (*DaemonRuntime, *flock.Flock, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if timeout <= 0 {
		timeout = localDaemonAutoStartReadyTimeout
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	ticker := time.NewTicker(daemonProbeTick)
	defer ticker.Stop()

	for {
		rt, err := findCompatibleDaemonRuntimeContext(ctx, dataDir)
		if err != nil {
			return nil, nil, err
		}
		if rt != nil && !shouldUpgradeDaemonRuntimeWithPolicy(rt, Version, policy) {
			return rt, nil, nil
		}
		if lock, ok := acquireBackgroundLaunchLock(dataDir); ok {
			inProgress, err := daemonStartInProgress(ctx, dataDir)
			if err != nil {
				_ = lock.Unlock()
				return nil, nil, err
			}
			if !inProgress {
				return nil, lock, nil
			}
			// A previous `daemon start` released the launch lock after its
			// short readiness wait, but its background child is still
			// initializing (a live runtime record not yet answering the
			// daemon ping). Taking over now would spawn a duplicate daemon
			// that fails on the port/ownership lock and surfaces an opaque
			// error. Release and keep polling: the child's record becomes
			// ping-responsive when ready (the loop-top probe returns it),
			// and if the child dies its record stops being live so takeover
			// proceeds on a later iteration.
			_ = lock.Unlock()
		}
		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-ticker.C:
		case <-timer.C:
			return nil, nil, nil
		}
	}
}

// daemonStartInProgress reports whether a live msgvault process holds a
// runtime record that is not yet answering the daemon ping — i.e. a daemon
// child that is still initializing. A released launch lock is not proof the
// previous starter's child died: `daemon start` releases the lock after a
// short readiness wait while its child may still be starting up. A record
// that IS answering the ping does not block takeover here (a compatible one
// is already returned by the loop-top probe; an incompatible or
// upgrade-eligible one is stopped by prepareBackgroundDaemonStart).
func daemonStartInProgress(ctx context.Context, dataDir string) (bool, error) {
	records, err := listLiveDaemonRuntimeRecordsContext(ctx, dataDir)
	if err != nil {
		return false, err
	}
	for _, rec := range records {
		if _, probeErr := probeDaemonRuntimeRecord(ctx, rec); probeErr != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return false, ctxErr
			}
			return true, nil
		}
	}
	return false, nil
}
