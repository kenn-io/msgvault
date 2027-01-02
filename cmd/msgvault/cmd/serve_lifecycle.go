package cmd

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/gofrs/flock"
	"github.com/spf13/cobra"
	"go.kenn.io/kit/daemon"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/cliarchive"
	"go.kenn.io/msgvault/internal/cliprogress"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonanalytics"
	"go.kenn.io/msgvault/internal/promo"
	"go.kenn.io/msgvault/internal/scheduler/daemonjobs"
	"go.kenn.io/msgvault/internal/syncalert"
)

const statusValue = "status"

const (
	backgroundServeReadyTimeout = 5 * time.Second
	serveOperationDrainTimeout  = 30 * time.Minute
	serveStopGraceTimeout       = daemonjobs.APIShutdownTimeout + daemonjobs.SchedulerStopTimeout + serveOperationDrainTimeout + 5*time.Second
	serveBackgroundChildEnv     = "MSGVAULT_BACKGROUND_DAEMON"
	// servePersistentChildEnv is an internal detached-child flag.
	servePersistentChildEnv = "MSGVAULT_PERSISTENT_DAEMON"
)

// serveStopQuietWindow is how long `daemon stop` waits silently before
// explaining what the daemon is still doing; serveStopProgressInterval paces
// the "still waiting" updates after that. Variables only so tests can shorten
// them.
var (
	serveStopQuietWindow      = 2 * time.Second
	serveStopProgressInterval = 30 * time.Second
)

var (
	startServeBackgroundProcessForRun     = startServeBackgroundProcess
	waitForBackgroundServeReadyForRun     = waitForBackgroundServeReady
	stopDaemonRuntimeForUpgrade           = stopDaemonRuntimeForUpgradeImpl
	requestDaemonShutdownForRun           = requestDaemonShutdown
	findDaemonProcessForRun               = os.FindProcess
	newServeBackgroundCommandForRun       = exec.Command
	configureServeBackgroundCommandForRun = configureServeBackgroundCommand
)

var errDaemonIdentityUnconfirmed = errors.New("daemon identity is unconfirmed")

func newLifecycleCommand(name string, hidden bool) *cobra.Command {
	cmd := &cobra.Command{
		Use:    name,
		Hidden: hidden,
		Args:   cobra.NoArgs,
	}
	if name == "start" || name == "restart" {
		markStrictConfig(cmd)
	}
	switch name {
	case "start":
		cmd.Short = "Start msgvault daemon in the background"
		cmd.RunE = func(cmd *cobra.Command, _ []string) error {
			state := invocationFromCommand(cmd)
			if state == nil || state.cfg == nil {
				return errors.New("configuration is unavailable")
			}
			if err := runServeStart(cmd, state.cfg); err != nil {
				return err
			}
			promo.Show(state.cfg.Data.DataDir, state.cfg.DisablePromo, cmd.OutOrStdout(), cmd.ErrOrStderr())
			return nil
		}
	case statusValue:
		cmd.Short = "Show msgvault daemon status"
		cmd.Long = `Report the daemon for this machine's archive: URL, pid, version, API
schema, and uptime, plus vector and operation health when it answers.
If there is none, prints "No msgvault daemon is running." and, if the
background daemon has a log, the path to it. Exits 0 either way. With
--check it exits 1 unless the daemon answers its health endpoint. It never
checks [remote].url. Text output only.`
		cmd.Example = "  msgvault daemon status\n  msgvault daemon status --check"
		check := cmd.Flags().Bool("check", false, "exit 1 unless the daemon answers its health endpoint")
		cmd.RunE = func(cmd *cobra.Command, _ []string) error {
			state := invocationFromCommand(cmd)
			if state == nil || state.cfg == nil {
				return errors.New("configuration is unavailable")
			}
			healthy, err := runServeStatusWithAPIKey(cmd, state.cfg.Data.DataDir, bestEffortLifecycleAPIKey(state.cfg))
			if err != nil {
				return err
			}
			if *check && !healthy {
				return errors.New("msgvault daemon did not answer its health check")
			}
			return nil
		}
	case "stop":
		cmd.Short = "Stop msgvault daemon"
		cmd.RunE = func(cmd *cobra.Command, _ []string) error {
			state := invocationFromCommand(cmd)
			if state == nil || state.cfg == nil {
				return errors.New("configuration is unavailable")
			}
			return runServeStopWithAPIKey(cmd, state.cfg.Data.DataDir, bestEffortLifecycleAPIKey(state.cfg))
		}
	case "restart":
		cmd.Short = "Restart msgvault daemon in the background"
		cmd.RunE = func(cmd *cobra.Command, _ []string) error {
			state := invocationFromCommand(cmd)
			if state == nil || state.cfg == nil {
				return errors.New("configuration is unavailable")
			}
			if err := runServeRestart(cmd, state.cfg); err != nil {
				return err
			}
			promo.Show(state.cfg.Data.DataDir, state.cfg.DisablePromo, cmd.OutOrStdout(), cmd.ErrOrStderr())
			return nil
		}
	default:
		panic("unknown daemon lifecycle command: " + name)
	}
	return cmd
}

// bestEffortLifecycleAPIKey lets status omit authenticated health details and
// stop use runtime shutdown credentials when the configured key is unavailable.
func bestEffortLifecycleAPIKey(cfg *config.Config) string {
	if err := cfg.ResolveServerKey(); err != nil {
		return ""
	}
	return cfg.Server.AuthenticationKey()
}

func addServeLifecycleCommands(parent *cobra.Command) {
	for _, name := range []string{"start", statusValue, "stop", "restart"} {
		parent.AddCommand(newLifecycleCommand(name, true))
	}
}

func newDaemonCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "daemon",
		Short: "Manage the background daemon",
		Long: `The daemon owns the archive. Commands that need it start it on demand and
reuse it. 'msgvault serve' runs it in the foreground instead.`,
		Example: `  msgvault daemon status
  msgvault daemon restart`,
	}
	for _, name := range []string{"start", statusValue, "stop", "restart"} {
		cmd.AddCommand(newLifecycleCommand(name, false))
	}
	return cmd
}

var daemonCmd = newDaemonCommand()

func runServeStatus(cmd *cobra.Command, dataDir string) error {
	_, err := runServeStatusWithAPIKey(cmd, dataDir, "")
	return err
}

// runServeStatusWithAPIKey prints the daemon's status and reports whether it
// answered its health endpoint.
func runServeStatusWithAPIKey(cmd *cobra.Command, dataDir string, apiKey string) (healthy bool, err error) {
	out := cmd.OutOrStdout()
	if rt := findAnyDaemonRuntimeContext(cmd.Context(), dataDir); rt != nil {
		lines := serveStatusLines(rt)
		health := fetchDaemonHealthWithAPIKey(cmd.Context(), provedDaemonHTTPClient(onlyDaemonRecord(rt.Record)), urlFromDaemonRuntime(rt), apiKey, rt.Record.Metadata[runtimeShutdownToken])
		if health != nil {
			lines = append(lines, vectorStatusLines(health.Vector)...)
			lines = append(lines, operationStatusLines(health.Operation)...)
			lines = append(lines, failingSourceStatusLines(health)...)
		}
		if daemonRuntimeCompatibilityError(rt) != nil {
			lines = append(lines, fmt.Sprintf("Another version of the daemon is running; run %s with the newer of the two versions (this CLI is %s).", daemonRestartCommandFor(cmd.Context(), "msgvault"), Version))
		}
		for _, line := range lines {
			_, _ = fmt.Fprintln(out, line)
		}
		return health != nil, nil
	}
	recs, err := listLiveDaemonRuntimeRecords(dataDir)
	if err != nil {
		return false, err
	}
	if len(recs) > 0 {
		rec := recs[0]
		if phase := rec.Metadata[runtimeStartupPhase]; phase != "" {
			_, _ = fmt.Fprintf(out, "msgvault daemon starting (pid %d): %s\n", rec.PID, phase)
			if !rec.StartedAt.IsZero() {
				_, _ = fmt.Fprintf(out, "  elapsed: %s\n", time.Since(rec.StartedAt).Round(time.Second))
			}
			_, _ = fmt.Fprintln(out, "Run `msgvault daemon status` again shortly.")
			return false, nil
		}
		_, _ = fmt.Fprintf(out,
			"msgvault process running (pid %d) but not responding to daemon ping.\n",
			rec.PID,
		)
		return false, nil
	}
	_, _ = fmt.Fprintln(out, "No msgvault daemon is running.")
	logPath := serveLogPath(dataDir)
	if _, err := os.Stat(logPath); err == nil {
		_, _ = fmt.Fprintf(out, "Logs: %s\n", logPath)
	}
	return false, nil
}

func serveStatusLines(rt *DaemonRuntime) []string {
	lines := []string{
		"msgvault running at " + urlFromDaemonRuntime(rt),
	}
	if lifetime := daemonLifetimeLine(rt); lifetime != "" {
		lines = append(lines, lifetime)
	}
	lines = append(lines, fmt.Sprintf("  pid:     %d", rt.Record.PID))
	if rt.Record.Version != "" {
		lines = append(lines, "  version: "+rt.Record.Version)
	}
	if rt.APISchemaVersion != "" {
		lines = append(lines, "  api:     "+rt.APISchemaVersion)
	}
	if !rt.Record.StartedAt.IsZero() {
		lines = append(lines, fmt.Sprintf("  uptime:  %s",
			time.Since(rt.Record.StartedAt).Round(time.Second)))
	}
	return lines
}

// fetchDaemonHealth fetches /health from a running daemon. Best-effort: any
// transport/decode failure returns nil and callers simply omit the health
// details.
func fetchDaemonHealth(ctx context.Context, baseURL string) *api.HealthResponse {
	return fetchDaemonHealthWithAPIKey(ctx, localDaemonHTTPClient, baseURL, "", "")
}

// fetchDaemonHealthWithAPIKey prefers the authenticated health endpoint so
// local lifecycle commands can show detailed operation status when they have
// the daemon's configured API key. It falls back to public /health for older
// daemons, keyless callers, or auth mismatch.
func fetchDaemonHealthWithAPIKey(ctx context.Context, httpClient *http.Client, baseURL, apiKey, runtimeToken string) *api.HealthResponse {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	if health := fetchDaemonHealthEndpoint(ctx, httpClient, baseURL, apiKey, runtimeToken, false); health != nil {
		return health
	}
	return fetchDaemonHealthEndpoint(ctx, localDaemonHTTPClient, baseURL, "", "", true)
}

func fetchDaemonHealthEndpoint(ctx context.Context, httpClient *http.Client, baseURL, apiKey, runtimeToken string, public bool) *api.HealthResponse {
	client, err := localDaemonAPIClient(httpClient, baseURL, apiKey, runtimeToken)
	if err != nil {
		return nil
	}
	var body []byte
	if public {
		resp, err := client.HealthWithResponse(ctx)
		if err != nil || resp.StatusCode != http.StatusOK {
			return nil
		}
		body = resp.Body
	} else {
		resp, err := client.GetHealthWithResponse(ctx)
		if err != nil || resp.StatusCode != http.StatusOK {
			return nil
		}
		body = resp.Body
	}
	var health api.HealthResponse
	if err := json.Unmarshal(body, &health); err != nil {
		return nil
	}
	return &health
}

func vectorStatusLines(vh *api.VectorHealth) []string {
	if vh == nil {
		return nil
	}
	line := "  vector:  " + vh.Status
	if vh.Error != "" {
		line += " (" + vh.Error + ")"
	}
	return []string{line}
}

func operationStatusLines(op *api.OperationHealth) []string {
	if op == nil || (!op.Busy && op.Label == "") {
		return nil
	}
	if op.Label == "" {
		return []string{"  busy:    archive operation in progress"}
	}
	if op.StartedAt == nil {
		return []string{"  busy:    " + op.Label}
	}
	return []string{fmt.Sprintf("  busy:    %s (running for %s)",
		op.Label, time.Since(*op.StartedAt).Round(time.Second))}
}

// failingSourceStatusLines names each failing source and any unschedulable
// source that needs operator attention. A caller without the API key sees only
// the summary line.
func failingSourceStatusLines(health *api.HealthResponse) []string {
	var lines []string
	if health.Status == api.HealthStatusDegraded {
		if len(health.FailingSources) == 0 {
			lines = append(lines, "  sync:    sources are failing; details need the daemon API key")
		} else {
			for _, src := range health.FailingSources {
				line := fmt.Sprintf("  failing: %s %s, %d failed syncs in a row since %s",
					src.SourceType, src.Identifier, src.ConsecutiveFailures, src.FailingSince.Local().Format(time.DateTime))
				if src.LastSuccessAt != nil {
					line += ", last success " + src.LastSuccessAt.Local().Format(time.DateTime)
				}
				lines = append(lines, line)
				if src.LastError != "" {
					lines = append(lines, "           "+src.LastError)
				}
			}
		}
	}
	if len(health.AttentionSources) > 0 {
		for _, src := range health.AttentionSources {
			line := fmt.Sprintf("  attention: %s %s (source %d, %s)",
				src.SourceType, src.Identifier, src.SourceID, attentionReasonLabel(src.Reason))
			if src.ConsecutiveFailures > 0 {
				line += fmt.Sprintf(", %d prior failed syncs", src.ConsecutiveFailures)
			}
			lines = append(lines, line)
			if src.Hint != "" {
				lines = append(lines, "             "+src.Hint)
			}
		}
	} else if health.Status == api.HealthStatusNeedsAttention {
		lines = append(lines, "  sync:    sources need attention; details need the daemon API key")
	}
	return lines
}

func attentionReasonLabel(reason string) string {
	switch reason {
	case syncalert.AttentionReasonReanchorRequired:
		return "re-anchor required"
	case syncalert.AttentionReasonExcludedByConfig:
		return "excluded by config"
	case syncalert.AttentionReasonNotInAllowlist:
		return "not in allowlist"
	default:
		return reason
	}
}

func daemonRunningLine(state string, rt *DaemonRuntime, pid int) string {
	line := fmt.Sprintf("msgvault %s at %s (pid %d)\n", state, urlFromDaemonRuntime(rt), pid)
	if lifetime := daemonLifetimeLine(rt); lifetime != "" {
		line += lifetime + "\n"
	}
	return line
}

func daemonLifetimeLine(rt *DaemonRuntime) string {
	timeout, err := time.ParseDuration(rt.Record.Metadata[runtimeIdleTimeout])
	if err != nil {
		return ""
	}
	if rt.Record.Metadata[runtimePersistent] == runtimeBackgroundValue || rt.Record.Metadata[runtimeBackground] != runtimeBackgroundValue {
		return "  Stays running until msgvault daemon stop"
	}
	if timeout > 0 {
		return "  Exits after " + cliprogress.CompactDuration(timeout) + " idle (started automatically)"
	}
	return "  Stays running (started automatically)"
}

func reportReusableDaemon(cmd *cobra.Command, rt *DaemonRuntime) {
	reportedVersion := reportRetainedDaemonVersion(cmd.Context(), cmd.ErrOrStderr(), rt)
	_, _ = fmt.Fprint(cmd.OutOrStdout(), daemonRunningLine("already running", rt, rt.Record.PID))
	if !reportedVersion && rt.Record.Metadata[runtimePersistent] != runtimeBackgroundValue && rt.Record.Metadata[runtimeBackground] == runtimeBackgroundValue {
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Run `%s` to keep it running until stopped.\n", daemonRestartCommand(cmd.Context()))
	}
}

type backgroundDaemonStartPreparation struct {
	Reusable   *DaemonRuntime
	Persistent bool
}

type backgroundServeStartOptions struct {
	Persistent       bool
	ExecutablePath   string
	CacheBuildIntent daemonanalytics.Intent
	Invocation       *invocationOptions
}

func prepareBackgroundDaemonStart(
	ctx context.Context,
	c *config.Config,
	restartPolicy string,
	incompatibleGuidance string,
	logger *slog.Logger,
) (backgroundDaemonStartPreparation, error) {
	var prep backgroundDaemonStartPreparation
	if _, err := resolveServeBind(c.Server.BindAddr); err != nil {
		return backgroundDaemonStartPreparation{}, err
	}
	if err := c.ResolveServerKey(); err != nil {
		return backgroundDaemonStartPreparation{}, err
	}
	if rt := findDaemonRuntime(ctx, c.Data.DataDir); rt != nil {
		if !shouldUpgradeDaemonRuntimeWithPolicy(rt, Version, restartPolicy) {
			return backgroundDaemonStartPreparation{Reusable: rt}, nil
		}
		if err := stopDaemonRuntimeForUpgrade(*c, rt, logger); err != nil {
			return backgroundDaemonStartPreparation{}, fmt.Errorf("stop older daemon before restart: %w", err)
		}
		prep.Persistent = rt.Record.Metadata[runtimePersistent] == runtimeBackgroundValue
	}
	rt, foundIncompatible, compatErr := findIncompatibleDaemonRuntime(ctx, c.Data.DataDir)
	if compatErr != nil && !foundIncompatible {
		return backgroundDaemonStartPreparation{}, fmt.Errorf("inspect daemon runtimes: %w", compatErr)
	}
	if foundIncompatible {
		if !shouldUpgradeIncompatibleDaemonRuntimeWithPolicy(rt, Version, restartPolicy) {
			return backgroundDaemonStartPreparation{}, incompatibleDaemonError(compatErr, incompatibleGuidance)
		}
		if err := stopDaemonRuntimeForUpgrade(*c, rt, logger); err != nil {
			return backgroundDaemonStartPreparation{}, fmt.Errorf("stop older daemon before restart: %w", err)
		}
		prep.Persistent = prep.Persistent || rt.Record.Metadata[runtimePersistent] == runtimeBackgroundValue
	}
	ownershipHeld, err := cliarchive.DaemonOwnerLockHeld(c.Data.DataDir)
	if err != nil {
		return backgroundDaemonStartPreparation{}, fmt.Errorf("inspect daemon ownership: %w", err)
	}
	if ownershipHeld {
		legacy, foundLegacy, legacyCompatErr := findLegacyDaemonRuntimeForLifecycle(ctx, c.Data.DataDir)
		if legacyCompatErr != nil && !foundLegacy {
			return backgroundDaemonStartPreparation{}, fmt.Errorf("inspect legacy daemon runtime: %w", legacyCompatErr)
		}
		if foundLegacy {
			if legacyCompatErr == nil {
				if !shouldUpgradeDaemonRuntimeWithPolicy(legacy, Version, restartPolicy) {
					return backgroundDaemonStartPreparation{Reusable: legacy}, nil
				}
			} else if !shouldUpgradeIncompatibleDaemonRuntimeWithPolicy(
				legacy, Version, restartPolicy,
			) {
				return backgroundDaemonStartPreparation{}, incompatibleDaemonError(
					legacyCompatErr, incompatibleGuidance,
				)
			}
			if err := stopDaemonRuntimeForUpgrade(*c, legacy, logger); err != nil {
				return backgroundDaemonStartPreparation{}, fmt.Errorf("stop older daemon before restart: %w", err)
			}
		}
	}
	ownershipHeld, err = cliarchive.DaemonOwnerLockHeld(c.Data.DataDir)
	if err != nil {
		return backgroundDaemonStartPreparation{}, fmt.Errorf("recheck daemon ownership: %w", err)
	}
	if ownershipHeld {
		return backgroundDaemonStartPreparation{}, cliarchive.DaemonOwnerLockHeldError{
			Path: cliarchive.DaemonOwnerLockPath(c.Data.DataDir),
		}
	}
	return prep, nil
}

var errIncompatibleDaemon = errors.New("incompatible daemon is already running")

func incompatibleDaemonError(err error, guidance string) error {
	return fmt.Errorf("%w: %w; %s", errIncompatibleDaemon, err, guidance)
}

func runServeStart(cmd *cobra.Command, c *config.Config) error {
	return runServeStartWithOptions(cmd, c, backgroundServeStartOptions{Persistent: true})
}

func runServeStartWithOptions(cmd *cobra.Command, c *config.Config, opts backgroundServeStartOptions) error {
	if c == nil {
		return errors.New("nil config")
	}
	if inv := invocationFromCommand(cmd); inv != nil {
		opts.Invocation = &inv.options
	}
	if err := os.MkdirAll(c.Data.DataDir, 0o700); err != nil {
		return fmt.Errorf("create data directory: %w", err)
	}

	launchLock, ok := acquireBackgroundLaunchLock(c.Data.DataDir)
	if !ok {
		reportBackgroundLaunchInProgress(cmd, c.Data.DataDir)
		return nil
	}
	defer func() { _ = launchLock.Unlock() }()

	prep, err := prepareBackgroundDaemonStart(cmd.Context(), c, c.Server.DaemonAutoRestart, "run `msgvault daemon stop` before starting this version", loggerFromContext(cmd.Context()))
	if err != nil {
		return err
	}
	if rt := prep.Reusable; rt != nil {
		reportReusableDaemon(cmd, rt)
		return nil
	}

	opts.Persistent = opts.Persistent || prep.Persistent
	proc, err := startServeBackgroundProcessForRun(c, opts)
	if err != nil {
		return fmt.Errorf("start background daemon: %w", err)
	}
	defer func() { _ = proc.releaseProcessTree() }()
	rt, ready, err := waitForBackgroundServeReadyForRun(
		cmd.Context(), c.Data.DataDir, proc.Wait, backgroundServeReadyTimeout,
	)
	if err != nil {
		return backgroundServeStartupError(err, proc)
	}
	if ready {
		_, _ = fmt.Fprint(cmd.OutOrStdout(), daemonRunningLine("running", rt, proc.PID))
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Logs: %s\n", proc.LogPath)
		return nil
	}
	_, _ = fmt.Fprintf(cmd.OutOrStdout(),
		"msgvault starting in background (pid %d)\n", proc.PID)
	_, _ = fmt.Fprint(cmd.OutOrStdout(), webUIStartupHint(c))
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Logs: %s\n", proc.LogPath)
	return nil
}

// webUIStartupHint tells the user where the web application will be reachable
// when a background daemon has not finished starting within the ready wait.
// With a fixed api_port the URL is known up front; with an auto-selected port
// it is only discoverable from the runtime record once the daemon binds.
func webUIStartupHint(c *config.Config) string {
	if c.Server.APIPort == 0 {
		return "Web UI: run `msgvault daemon status` for the URL once ready\n"
	}
	host := c.Server.BindAddr
	switch host {
	case "", "0.0.0.0", "::":
		host = defaultDaemonBindAddr
	}
	return "Web UI: http://" + net.JoinHostPort(host, strconv.Itoa(c.Server.APIPort)) + "\n"
}

func runServeStopWithAPIKey(cmd *cobra.Command, dataDir string, apiKey string) error {
	return stopLiveDaemonsWithAPIKey(cmd, dataDir, apiKey, false)
}

func runServeRestart(cmd *cobra.Command, c *config.Config) error {
	if c == nil {
		return errors.New("nil config")
	}
	if err := prepareServeConfig(c); err != nil {
		return err
	}
	if err := stopLiveDaemonsWithAPIKey(cmd, c.Data.DataDir, c.Server.AuthenticationKey(), true); err != nil {
		return err
	}
	return runServeStart(cmd, c)
}

func stopLiveDaemons(cmd *cobra.Command, dataDir string, quietNoDaemon bool) error {
	return stopLiveDaemonsWithAPIKey(cmd, dataDir, "", quietNoDaemon)
}

func stopLiveDaemonsWithAPIKey(cmd *cobra.Command, dataDir string, apiKey string, quietNoDaemon bool) error {
	logger := loggerFromContext(cmd.Context())
	records, err := listLiveDaemonRuntimeRecords(dataDir)
	if err != nil {
		return err
	}
	if len(records) == 0 {
		if !quietNoDaemon {
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), "No msgvault daemon is running.")
		}
		return nil
	}
	stopped := 0
	skipped := 0
	for _, rec := range records {
		if err := stopDaemonRuntimeRecord(cmd.OutOrStdout(), dataDir, rec, apiKey, serveStopGraceTimeout, logger); err != nil {
			if !errors.Is(err, errDaemonIdentityUnconfirmed) {
				return fmt.Errorf("stop pid %d: %w", rec.PID, err)
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(),
				"Skipping pid %d: cannot confirm it is the recorded msgvault daemon.\n",
				rec.PID)
			skipped++
			continue
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Stopped msgvault (pid %d).\n", rec.PID)
		stopped++
	}
	if stopped == 0 && skipped > 0 {
		_, _ = fmt.Fprintln(cmd.OutOrStdout(),
			"No msgvault daemon was stopped; runtime records may be stale.")
	}
	return nil
}

func stopDaemonRuntimeForUpgradeImpl(c config.Config, rt *DaemonRuntime, logger *slog.Logger) error {
	if rt == nil {
		return nil
	}
	if err := prepareServeConfig(&c); err != nil {
		return fmt.Errorf("validate replacement daemon: %w", err)
	}
	if err := stopDaemonRuntimeRecord(os.Stderr, c.Data.DataDir, rt.Record,
		c.Server.AuthenticationKey(), serveStopGraceTimeout, logger); err != nil {
		return fmt.Errorf("stop pid %d: %w", rt.Record.PID, err)
	}
	return nil
}

func stopDaemonRuntimeRecord(
	out io.Writer,
	dataDir string,
	rec daemon.RuntimeRecord,
	apiKey string,
	grace time.Duration,
	logger *slog.Logger,
) error {
	switch runtimeRecordIdentity(rec) {
	case createTimeMatch:
		return stopDaemonProcess(out, dataDir, rec, apiKey, grace, logger)
	case createTimeMismatch:
		proof, err := probeDaemonRuntimeIdentity(context.Background(), rec)
		if err != nil {
			return fmt.Errorf("%w: prove pid %d endpoint: %w", errDaemonIdentityUnconfirmed, rec.PID, err)
		}
		if proof != daemonIdentityVerified {
			return fmt.Errorf("%w: endpoint for pid %d did not prove the runtime secret",
				errDaemonIdentityUnconfirmed, rec.PID)
		}
		return stopDaemonByAuthenticatedEndpoint(out, dataDir, rec, apiKey, grace)
	case createTimeSkew, createTimeUnknown:
		proof, err := probeDaemonRuntimeIdentity(context.Background(), rec)
		if err != nil {
			return fmt.Errorf("%w: prove pid %d endpoint: %w", errDaemonIdentityUnconfirmed, rec.PID, err)
		}
		switch proof {
		case daemonIdentityVerified:
			return stopDaemonByAuthenticatedEndpoint(out, dataDir, rec, apiKey, grace)
		case daemonIdentityUnsupported:
			ownershipHeld, ownershipErr := cliarchive.DaemonOwnerLockHeld(dataDir)
			if ownershipErr != nil {
				return fmt.Errorf("%w: inspect daemon ownership: %w",
					errDaemonIdentityUnconfirmed, ownershipErr)
			}
			if !ownershipHeld {
				return fmt.Errorf("%w: daemon ownership lock is not held", errDaemonIdentityUnconfirmed)
			}
			info, probeErr := probeDaemonRuntimeRecord(context.Background(), rec)
			if probeErr != nil || info.PID != rec.PID {
				return fmt.Errorf("%w: legacy endpoint for pid %d did not answer a matching ping",
					errDaemonIdentityUnconfirmed, rec.PID)
			}
			return stopDaemonByLegacyEndpoint(out, dataDir, rec, grace)
		default:
			return fmt.Errorf("%w: endpoint for pid %d did not prove the runtime secret",
				errDaemonIdentityUnconfirmed, rec.PID)
		}
	default:
		return fmt.Errorf("%w: unknown identity state for pid %d", errDaemonIdentityUnconfirmed, rec.PID)
	}
}

func stopTargetConfirmed(rec daemon.RuntimeRecord) bool {
	return processIdentityConfirmed(rec)
}

func processIdentityConfirmed(rec daemon.RuntimeRecord) bool {
	if rec.Metadata == nil {
		return false
	}
	return processCreateTimeMatches(rec.PID, rec.Metadata[runtimeCreateTime])
}

func stopDaemonProcess(out io.Writer, dataDir string, rec daemon.RuntimeRecord, apiKey string, grace time.Duration, logger *slog.Logger) error {
	logger = repairLogger(logger)
	if !processIdentityConfirmed(rec) {
		return fmt.Errorf("cannot confirm pid %d is the recorded msgvault daemon", rec.PID)
	}
	process, err := findDaemonProcessForRun(rec.PID)
	// Windows refuses to open a daemon started from an administrator window.
	if errors.Is(err, os.ErrPermission) {
		if stopErr := stopDaemonByAuthenticatedEndpoint(out, dataDir, rec, apiKey, grace); stopErr != nil {
			return fmt.Errorf("find process: %w; stop by shutdown endpoint: %w", err, stopErr)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("find process: %w", err)
	}
	// Capture what the daemon is working on BEFORE requesting shutdown: the
	// API listener closes as soon as shutdown starts, so this is the last
	// chance to learn what a long operation drain is waiting on.
	op := fetchDaemonOperation(rec, apiKey)
	shutdownRequested, shutdownErr := requestDaemonShutdownForRun(rec)
	if shutdownErr != nil {
		logger.Warn("daemon shutdown request failed; falling back to process signal",
			"pid", rec.PID, "error", shutdownErr)
	}
	if !shutdownRequested {
		if !processIdentityConfirmed(rec) {
			return fmt.Errorf("cannot confirm pid %d is still the recorded msgvault daemon", rec.PID)
		}
		if err := signalDaemonProcess(process); err != nil {
			return fmt.Errorf("signal process: %w", err)
		}
	}
	if waitForDaemonExitWithProgress(out, rec, op, grace, daemonExitTick, recordedDaemonStillPresent) {
		return nil
	}
	_, _ = fmt.Fprintf(out, "msgvault (pid %d) did not exit within %s; force-killing it.\n",
		rec.PID, grace.Round(time.Second))
	if !processIdentityConfirmed(rec) {
		return fmt.Errorf("cannot confirm pid %d is still the recorded msgvault daemon", rec.PID)
	}
	if err := killDaemonProcess(process); err != nil {
		return fmt.Errorf("kill process: %w", err)
	}
	if waitForRecordedDaemonExit(rec, grace, daemonExitTick, recordedDaemonStillPresent) {
		return nil
	}
	return errors.New("process still alive")
}

// stopDaemonByAuthenticatedEndpoint is the only stop path permitted when OS
// process identity is indeterminate or the process cannot be opened. The caller
// has already verified endpoint possession of the private runtime secret or
// confirmed the process identity. This function deliberately never opens or
// signals rec.PID; completion is established by release of the
// daemon's ownership lock instead.
func stopDaemonByAuthenticatedEndpoint(
	out io.Writer,
	dataDir string,
	rec daemon.RuntimeRecord,
	apiKey string,
	grace time.Duration,
) error {
	op := fetchDaemonOperation(rec, apiKey)
	return stopDaemonByShutdownEndpoint(out, dataDir, rec, op, grace)
}

// stopDaemonByLegacyEndpoint supports daemons that predate identity proofs.
// It uses only the private shutdown capability from the runtime record and
// waits for ownership release; it never transmits the configured API key and
// never signals the recorded PID.
func stopDaemonByLegacyEndpoint(
	out io.Writer,
	dataDir string,
	rec daemon.RuntimeRecord,
	grace time.Duration,
) error {
	return stopDaemonByShutdownEndpoint(out, dataDir, rec, nil, grace)
}

func stopDaemonByShutdownEndpoint(
	out io.Writer,
	dataDir string,
	rec daemon.RuntimeRecord,
	op *api.OperationHealth,
	grace time.Duration,
) error {
	ownershipHeld, ownershipErr := cliarchive.DaemonOwnerLockHeld(dataDir)
	if ownershipErr != nil {
		return fmt.Errorf("inspect daemon ownership before shutdown: %w", ownershipErr)
	}
	if !ownershipHeld {
		removeRuntimeRecord(rec)
		return nil
	}
	shutdownRequested, err := requestDaemonShutdownForRun(rec)
	if err != nil {
		ownershipHeld, ownershipErr := cliarchive.DaemonOwnerLockHeld(dataDir)
		if ownershipErr != nil {
			return fmt.Errorf("inspect daemon ownership after shutdown request: %w", ownershipErr)
		}
		if !ownershipHeld {
			removeRuntimeRecord(rec)
			return nil
		}
		return fmt.Errorf("request daemon shutdown: %w", err)
	}
	if !shutdownRequested {
		ownershipHeld, ownershipErr := cliarchive.DaemonOwnerLockHeld(dataDir)
		if ownershipErr != nil {
			return fmt.Errorf("inspect daemon ownership after unavailable shutdown: %w", ownershipErr)
		}
		if !ownershipHeld {
			removeRuntimeRecord(rec)
			return nil
		}
		return errors.New("daemon shutdown endpoint is unavailable")
	}
	if waitForDaemonExitWithProgress(out, rec, op, grace, daemonExitTick,
		func(daemon.RuntimeRecord) bool {
			ownershipHeld, ownershipErr := cliarchive.DaemonOwnerLockHeld(dataDir)
			return ownershipErr != nil || ownershipHeld
		}) {
		return nil
	}
	return fmt.Errorf("daemon ownership lock still held after %s", grace.Round(time.Second))
}

// fetchDaemonOperation asks a running daemon what archive operation it is
// working on. Best-effort: nil when the daemon is idle or unreachable.
func fetchDaemonOperation(rec daemon.RuntimeRecord, apiKey string) *api.OperationHealth {
	url := urlFromDaemonRuntime(daemonRuntimeFromRecord(rec))
	if url == "" {
		return nil
	}
	health := fetchDaemonHealthWithAPIKey(context.Background(), provedDaemonHTTPClient(onlyDaemonRecord(rec)), url, apiKey, rec.Metadata[runtimeShutdownToken])
	if health == nil {
		return nil
	}
	return health.Operation
}

// waitForDaemonExitWithProgress waits like waitForRecordedDaemonExit but
// explains long waits: fast exits stay quiet, while a daemon that is still
// draining work after serveStopQuietWindow gets described (what it is
// finishing and how long the wait is bounded to) with periodic progress
// updates until it exits or the grace deadline passes.
func waitForDaemonExitWithProgress(
	out io.Writer,
	rec daemon.RuntimeRecord,
	op *api.OperationHealth,
	grace time.Duration,
	tick time.Duration,
	stillPresent func(daemon.RuntimeRecord) bool,
) bool {
	start := time.Now()
	quiet := min(serveStopQuietWindow, grace)
	if waitForRecordedDaemonExit(rec, quiet, tick, stillPresent) {
		return true
	}
	deadline := start.Add(grace)
	if !time.Now().Before(deadline) {
		return false
	}
	_, _ = fmt.Fprint(out, describeDaemonStopWait(rec.PID, op, grace))
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return false
		}
		chunk := min(serveStopProgressInterval, remaining)
		if waitForRecordedDaemonExit(rec, chunk, tick, stillPresent) {
			return true
		}
		if time.Until(deadline) <= 0 {
			return false
		}
		_, _ = fmt.Fprintf(out, "Still waiting for msgvault (pid %d) to exit (%s elapsed)...\n",
			rec.PID, time.Since(start).Round(time.Second))
	}
}

func describeDaemonStopWait(pid int, op *api.OperationHealth, grace time.Duration) string {
	var b strings.Builder
	if op != nil && op.Label != "" {
		if op.StartedAt != nil {
			fmt.Fprintf(&b, "msgvault (pid %d) is finishing %s (running for %s) before exiting.\n",
				pid, op.Label, time.Since(*op.StartedAt).Round(time.Second))
		} else {
			fmt.Fprintf(&b, "msgvault (pid %d) is finishing %s before exiting.\n",
				pid, op.Label)
		}
	} else if op != nil && op.Busy {
		fmt.Fprintf(&b, "msgvault (pid %d) is finishing an archive operation before exiting.\n",
			pid)
	}
	fmt.Fprintf(&b, "Waiting up to %s for msgvault (pid %d) to exit; "+
		"press Ctrl+C to stop waiting (shutdown continues in the daemon).\n",
		grace.Round(time.Second), pid)
	return b.String()
}

func waitForRecordedDaemonExit(
	rec daemon.RuntimeRecord,
	grace time.Duration,
	tick time.Duration,
	stillPresent func(daemon.RuntimeRecord) bool,
) bool {
	deadline := time.Now().Add(grace)
	for {
		if !stillPresent(rec) {
			removeRuntimeRecord(rec)
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(tick)
	}
}

func requestDaemonShutdown(rec daemon.RuntimeRecord) (bool, error) {
	if rec.Metadata == nil || rec.Metadata[runtimeShutdownToken] == "" {
		return false, nil
	}
	rt := daemonRuntimeFromRecord(rec)
	url := urlFromDaemonRuntime(rt)
	if url == "" {
		return false, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	// Whoever has this token can also pass the identity check.
	httpClient := provedDaemonHTTPClient(onlyDaemonRecord(rec))
	if predatesDaemonIdentityProof(rec) {
		httpClient = localDaemonHTTPClient
	}
	client, err := localDaemonAPIClient(httpClient, url, "", "")
	if err != nil {
		return false, fmt.Errorf("create shutdown client: %w", err)
	}
	resp, err := client.DaemonShutdownWithResponse(ctx, func(_ context.Context, req *http.Request) error {
		req.Header.Set(api.DaemonShutdownTokenHeader, rec.Metadata[runtimeShutdownToken])
		return nil
	})
	if resp == nil {
		return false, fmt.Errorf("send shutdown request: %w", err)
	}

	switch resp.StatusCode {
	case http.StatusAccepted, http.StatusOK, http.StatusNoContent:
		return true, nil
	case http.StatusNotFound, http.StatusUnauthorized, http.StatusForbidden, http.StatusMethodNotAllowed:
		return false, nil
	default:
		return false, fmt.Errorf("shutdown endpoint returned %s", resp.HTTPResponse.Status)
	}
}

func recordedDaemonStillPresent(rec daemon.RuntimeRecord) bool {
	if !daemon.ProcessAlive(rec.PID) {
		return false
	}
	if rec.Metadata == nil || rec.Metadata[runtimeCreateTime] == "" {
		return true
	}
	// A signal was authorized by an exact match before this wait began. A
	// later skewed or unreadable timestamp is not evidence that the daemon has
	// exited; only a dead PID or an affirmative mismatch is.
	return compareProcessCreateTime(rec.PID, rec.Metadata[runtimeCreateTime]) != createTimeMismatch
}

func removeRuntimeRecord(rec daemon.RuntimeRecord) {
	if rec.SourcePath != "" {
		_ = os.Remove(rec.SourcePath)
	}
}

func backgroundLaunchLockPath(dataDir string) string {
	return filepath.Join(dataDir, "serve.background.lock")
}

func acquireBackgroundLaunchLock(dataDir string) (*flock.Flock, bool) {
	lock := flock.New(backgroundLaunchLockPath(dataDir))
	locked, err := lock.TryLock()
	if err != nil || !locked {
		return nil, false
	}
	return lock, true
}

func reportBackgroundLaunchInProgress(cmd *cobra.Command, dataDir string) {
	if rt := waitForBackgroundRuntime(cmd.Context(), dataDir, backgroundServeReadyTimeout); rt != nil {
		reportReusableDaemon(cmd, rt)
		return
	}
	_, _ = fmt.Fprintln(cmd.OutOrStdout(), "msgvault daemon start is already in progress.")
}

type backgroundServeProcess struct {
	PID         int
	Process     *os.Process
	ProcessTree backgroundServeProcessTree
	LogPath     string
	// LogOffset is the log's size just before the child started, so a reader
	// can skip lines from earlier attempts.
	LogOffset int64
	Wait      <-chan error
}

type backgroundServeProcessTree interface {
	Attach(process *os.Process) error
	Terminate() error
	Close() error
}

type backgroundServeCommandConfig struct {
	ProcessTree backgroundServeProcessTree
}

func (p *backgroundServeProcess) releaseProcessTree() error {
	if p == nil || p.ProcessTree == nil {
		return nil
	}
	tree := p.ProcessTree
	p.ProcessTree = nil
	return tree.Close()
}

const backgroundServeStartupCancelGrace = 5 * time.Second

var stopBackgroundServeStartupForRun = func(proc *backgroundServeProcess) error {
	return stopBackgroundServeStartup(proc, backgroundServeStartupCancelGrace)
}

func serveLogPath(dataDir string) string {
	return filepath.Join(dataDir, "serve.log")
}

func startServeBackgroundProcess(c *config.Config, opts backgroundServeStartOptions) (*backgroundServeProcess, error) {
	exe := opts.ExecutablePath
	if exe == "" {
		var err error
		exe, err = os.Executable()
		if err != nil {
			return nil, fmt.Errorf("find executable: %w", err)
		}
	}
	logPath := serveLogPath(c.Data.DataDir)
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open serve log: %w", err)
	}
	defer func() { _ = logFile.Close() }()
	if _, err := fmt.Fprintf(logFile,
		"\n--- msgvault serve background start %s ---\n",
		time.Now().Format(time.RFC3339),
	); err != nil {
		return nil, fmt.Errorf("write serve log header: %w", err)
	}
	logInfo, err := logFile.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat serve log: %w", err)
	}

	devNull, err := os.Open(os.DevNull)
	if err != nil {
		return nil, fmt.Errorf("open null device: %w", err)
	}
	defer func() { _ = devNull.Close() }()

	var childOptions invocationOptions
	if opts.Invocation != nil {
		childOptions = *opts.Invocation
	}
	child := newServeBackgroundCommandForRun(exe, serveBackgroundChildArgs(childOptions)...)
	child.Env = withStartupCacheBuildIntent(
		append(os.Environ(), "MSGVAULT_HOME="+c.HomeDir, serveBackgroundChildEnv+"=1", servePersistentChildEnv+"="+strconv.FormatBool(opts.Persistent)),
		opts.CacheBuildIntent,
	)
	child.Stdin = devNull
	child.Stdout = logFile
	child.Stderr = logFile
	proc, err := launchBackgroundServe(child)
	if err != nil {
		return nil, err
	}
	proc.LogPath = logPath
	proc.LogOffset = logInfo.Size()
	return proc, nil
}

func launchBackgroundServe(child *exec.Cmd) (*backgroundServeProcess, error) {
	commandConfig, err := configureServeBackgroundCommandForRun(child)
	if err != nil {
		return nil, fmt.Errorf("configure background process tree: %w", err)
	}
	processTree := commandConfig.ProcessTree
	closeProcessTree := true
	defer func() {
		if closeProcessTree && processTree != nil {
			_ = processTree.Close()
		}
	}()
	if err := child.Start(); err != nil {
		return nil, fmt.Errorf("start server: %w", err)
	}
	if processTree != nil {
		if err := processTree.Attach(child.Process); err != nil {
			_ = child.Process.Kill()
			_, _ = child.Process.Wait()
			return nil, fmt.Errorf("attach server process tree: %w", err)
		}
	}
	closeProcessTree = false

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- child.Wait()
	}()
	return &backgroundServeProcess{
		PID:         child.Process.Pid,
		Process:     child.Process,
		ProcessTree: processTree,
		Wait:        waitCh,
	}, nil
}

func stopBackgroundServeStartup(proc *backgroundServeProcess, grace time.Duration) error {
	if proc == nil {
		return nil
	}
	defer func() { _ = proc.releaseProcessTree() }()
	process := proc.Process
	if process == nil {
		var err error
		process, err = os.FindProcess(proc.PID)
		if err != nil {
			return fmt.Errorf("find background daemon process: %w", err)
		}
	}
	var signalErr error
	if proc.ProcessTree != nil {
		signalErr = proc.ProcessTree.Terminate()
	} else {
		signalErr = signalDaemonProcess(process)
	}
	if signalErr != nil {
		if errors.Is(signalErr, os.ErrProcessDone) {
			return nil
		}
		return fmt.Errorf("signal canceled background daemon startup: %w", signalErr)
	}
	if grace <= 0 {
		grace = backgroundServeStartupCancelGrace
	}
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case <-proc.Wait:
		return nil
	case <-timer.C:
	}
	if err := killDaemonProcess(process); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return fmt.Errorf("kill canceled background daemon startup: %w", err)
	}
	timer.Reset(grace)
	select {
	case <-proc.Wait:
		return nil
	case <-timer.C:
		return fmt.Errorf("background daemon pid %d did not exit after cancellation", proc.PID)
	}
}

func serveBackgroundChildArgs(options ...invocationOptions) []string {
	var o invocationOptions
	if len(options) > 0 {
		o = options[0]
	}
	return append(invocationGlobalArgs(o), "serve")
}

func invocationGlobalArgs(o invocationOptions) []string {
	args := make([]string, 0, 16)
	if o.cfgFile != "" {
		args = append(args, "--config", o.cfgFile)
	}
	if o.homeDir != "" {
		args = append(args, "--home", o.homeDir)
	}
	if o.verbose {
		args = append(args, "--verbose")
	}
	if o.logFile != "" {
		args = append(args, "--log-file", o.logFile)
	}
	if o.logLevel != "" {
		args = append(args, "--log-level", o.logLevel)
	}
	if o.noLogFile {
		args = append(args, "--no-log-file")
	}
	if o.logSQL {
		args = append(args, "--log-sql")
	}
	if o.logSQLSlow != 0 {
		args = append(args, "--log-sql-slow-ms", strconv.FormatInt(o.logSQLSlow, 10))
	}
	return args
}

func waitForBackgroundServeReady(
	ctx context.Context,
	dataDir string,
	waitCh <-chan error,
	timeout time.Duration,
) (*DaemonRuntime, bool, error) {
	if timeout <= 0 {
		timeout = backgroundServeReadyTimeout
	}
	return waitForDaemonRuntime(ctx, dataDir, timeout, daemonRuntimeReady, waitCh)
}

func waitForBackgroundRuntime(ctx context.Context, dataDir string, timeout time.Duration) *DaemonRuntime {
	rt, ready, _ := waitForDaemonRuntime(ctx, dataDir, timeout, daemonRuntimeReady, nil)
	if !ready {
		return nil
	}
	return rt
}

func waitForDaemonRuntime(
	ctx context.Context,
	dataDir string,
	timeout time.Duration,
	accept func(*DaemonRuntime) bool,
	waitCh <-chan error,
) (*DaemonRuntime, bool, error) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	ticker := time.NewTicker(daemonProbeTick)
	defer ticker.Stop()
	for {
		rt, err := findCompatibleDaemonRuntimeContext(ctx, dataDir)
		if err != nil {
			return nil, false, err
		}
		if accept(rt) {
			return rt, true, nil
		}
		select {
		case err := <-waitCh:
			if err == nil {
				err = errors.New("server process exited")
			}
			return nil, false, err
		case <-ctx.Done():
			return nil, false, ctx.Err()
		case <-ticker.C:
		case <-timer.C:
			return nil, false, nil
		}
	}
}

func daemonRuntimeReady(rt *DaemonRuntime) bool {
	return rt != nil
}
