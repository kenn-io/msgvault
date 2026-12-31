package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "github.com/mattn/go-sqlite3" // SQLite driver (database/sql)
	"github.com/spf13/cobra"
	"go.kenn.io/kit/consolewindow"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/cachebuild"
	"go.kenn.io/msgvault/internal/cacheops"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonanalytics"
	"go.kenn.io/msgvault/internal/export"
	"go.kenn.io/msgvault/internal/store"
)

var fullRebuild bool
var buildCacheAutoFlag bool
var buildCacheDerivedOnlyFlag bool
var buildCacheScheduledAutoFlag bool
var buildCacheMessagesFlag bool
var buildCacheLockedFlag bool
var scheduledCacheBuildNow = time.Now

const buildCacheDaemonSubprocessEnv = "MSGVAULT_DAEMON_BUILD_CACHE_PARENT_PID"

type buildCacheMode uint8

const (
	buildCacheModeDefault buildCacheMode = iota
	buildCacheModeFull
	buildCacheModeAuto
	buildCacheModeDerived
	buildCacheModeScheduledAuto
	buildCacheModeMessages
	buildCacheModeLocked
)

var buildCacheCmd = &cobra.Command{
	Use:     "build-cache",
	Aliases: []string{"build-parquet"}, // Backward compatibility
	Short:   "Build analytics cache for fast TUI queries",
	Long: `Build analytics cache from the SQLite database.

This command exports normalized tables to Parquet files for fast aggregate queries.
DuckDB joins the Parquet files at query time, which is much faster than joining
during export (especially for incremental updates).

Large group chats use less temporary disk while keeping every member searchable.
Relationship build and resource details: https://msgvault.io/docs/configuration/#analytics

The cache files are stored in ~/.msgvault/analytics/:
  - messages/year=*/     Core message data, partitioned by year
  - participants/        Email addresses and domains
  - participant_identifiers/  Explicit participant identity evidence
  - message_recipients/  Links messages to participants (from/to/cc/bcc)
  - labels/              Label definitions
  - message_labels/      Links messages to labels
  - attachments/         Attachment metadata

By default, this performs an incremental update (only adding new messages).
  Use --full-rebuild to recreate all cache files from scratch.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		state := invocationFromCommand(cmd)
		if state == nil || state.cfg == nil {
			return errors.New("configuration is unavailable")
		}
		mode, err := requestedBuildCacheMode(
			fullRebuild,
			buildCacheAutoFlag,
			buildCacheDerivedOnlyFlag,
			buildCacheScheduledAutoFlag,
			buildCacheMessagesFlag,
		)
		if err != nil {
			return err
		}
		if buildCacheLockedFlag {
			if !isDaemonBuildCacheChild() || mode != buildCacheModeDefault {
				return errors.New("locked rebuild requires a daemon-held cache lock")
			}
			mode = buildCacheModeLocked
		}
		if isDaemonBuildCacheChild() {
			return runBuildCacheLocalMode(cmd.Context(), mode, state)
		}
		if mode != buildCacheModeDefault && mode != buildCacheModeFull {
			return errors.New("--auto, --scheduled-auto, --derived-only, and --messages are internal daemon-child modes")
		}
		return runBuildCacheHTTP(cmd, fullRebuild)
	},
}

func requestedBuildCacheMode(full, auto, derived, scheduledAuto, messages bool) (buildCacheMode, error) {
	selected := 0
	for _, enabled := range []bool{full, auto, derived, scheduledAuto, messages} {
		if enabled {
			selected++
		}
	}
	if selected > 1 {
		return 0, errors.New("--full-rebuild, --auto, --scheduled-auto, --derived-only, and --messages are mutually exclusive")
	}
	switch {
	case full:
		return buildCacheModeFull, nil
	case auto:
		return buildCacheModeAuto, nil
	case derived:
		return buildCacheModeDerived, nil
	case scheduledAuto:
		return buildCacheModeScheduledAuto, nil
	case messages:
		return buildCacheModeMessages, nil
	default:
		return buildCacheModeDefault, nil
	}
}

func runBuildCacheHTTP(cmd *cobra.Command, fullRebuild bool) error {
	intent := daemonanalytics.IntentDefault
	if fullRebuild {
		intent = daemonanalytics.IntentFull
	}
	st, info, err := openHTTPStoreWithStartupCacheIntent(cmd.Context(), intent)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()
	if info.StartedLocalDaemon {
		switch info.StartupCacheBuildOutcome {
		case daemonanalytics.OutcomeFulfilled:
			_, writeErr := fmt.Fprintln(cmd.OutOrStdout(),
				"Cache build complete. The daemon is running and using the analytics cache.")
			if writeErr != nil {
				return fmt.Errorf("write build-cache completion: %w", writeErr)
			}
			return nil
		case daemonanalytics.OutcomeFailed:
			return fmt.Errorf(
				"analytics cache build failed during daemon startup; "+
					"the daemon is running with live SQL\nLogs: %s",
				info.DaemonLogPath,
			)
		case daemonanalytics.OutcomeFatal:
			return fmt.Errorf(
				"analytics cache build failed during required DuckDB initialization; "+
					"the daemon is shutting down\nLogs: %s",
				info.DaemonLogPath,
			)
		case daemonanalytics.OutcomeNone, daemonanalytics.OutcomeUnconsumed:
		}
	}

	return st.BuildCLICache(cmd.Context(), fullRebuild, func(stream, data string) error {
		switch stream {
		case cliStreamStdout:
			_, err := fmt.Fprint(cmd.OutOrStdout(), data)
			if err != nil {
				return fmt.Errorf("write build-cache stdout: %w", err)
			}
		case cliStreamStderr:
			_, err := fmt.Fprint(cmd.ErrOrStderr(), data)
			if err != nil {
				return fmt.Errorf("write build-cache stderr: %w", err)
			}
		}
		return nil
	})
}

func runBuildCacheLocal(ctx context.Context, fullRebuild, auto bool, state *invocation) error {
	mode, err := requestedBuildCacheMode(fullRebuild, auto, false, false, false)
	if err != nil {
		return err
	}
	return runBuildCacheLocalMode(ctx, mode, state)
}

func runBuildCacheLocalMode(ctx context.Context, mode buildCacheMode, state *invocation) error {
	state = invocationState(ctx, state)
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	cfg := daemonArchiveConfig(state.cfg)
	dbDSN := cfg.DatabaseDSN()
	analyticsDir := cfg.AnalyticsDir()
	builderOverrides := cachebuild.AnalyticsBuilderOverrides(cfg.Analytics)

	// The Parquet cache is a SQLite -> DuckDB ETL; feeding a postgres:// DSN to
	// the SQLite driver inside buildCache fails immediately with a confusing
	// driver error.
	if store.IsPostgresURL(dbDSN) {
		return errors.New("build-cache is SQLite-only; PostgreSQL backends do not use the Parquet analytics cache")
	}
	dbPath, err := cachebuild.ResolveCacheSQLitePath(dbDSN)
	if err != nil {
		return err
	}

	if _, err := os.Stat(dbPath); os.IsNotExist(err) {
		return fmt.Errorf("database not found: %s\nRun 'msgvault init-db' first", dbPath)
	}

	release, err := acquireBuildCacheWriteLock(ctx, cfg, state)
	if err != nil {
		return err
	}
	defer release()

	// No schema init or startup migrations here: this path only runs as a
	// daemon-owned child (isDaemonBuildCacheChild), and the parent daemon
	// already ran InitSchema at startup. Running runStartupMigrations in the
	// child would apply the deliberately deferred legacy identity migration
	// concurrently with an ingest command, populating account_identities
	// before that ingest's ConfirmDefaultIdentity and suppressing the
	// source's own address — the exact race the daemon defers it to avoid.

	var result *cachebuild.Result
	switch mode {
	case buildCacheModeLocked:
		_, err = cachebuild.BuildLocked(ctx, dbPath, analyticsDir, true, false, builderOverrides)
		return err
	case buildCacheModeAuto:
		result, err = cachebuild.BuildAuto(ctx, dbPath, analyticsDir, builderOverrides)
	case buildCacheModeDerived:
		result, err = cachebuild.BuildDerivedOnly(ctx, dbPath, analyticsDir, builderOverrides)
	case buildCacheModeScheduledAuto:
		result, err = cachebuild.BuildScheduled(
			ctx,
			dbPath,
			analyticsDir,
			cfg.Analytics.MinRebuildInterval,
			scheduledCacheBuildNow,
			builderOverrides,
		)
	case buildCacheModeMessages:
		result, err = cachebuild.BuildFullKeepingMailRecords(ctx, dbPath, analyticsDir, "iMessage post-import updates", builderOverrides)
	case buildCacheModeFull:
		result, err = cachebuild.Build(ctx, dbPath, analyticsDir, true, builderOverrides)
	case buildCacheModeDefault:
		result, err = cachebuild.Build(ctx, dbPath, analyticsDir, false, builderOverrides)
	default:
		return fmt.Errorf("unknown build-cache mode %d", mode)
	}
	if err != nil {
		return err
	}
	if mode == buildCacheModeAuto || mode == buildCacheModeMessages {
		return nil // The write that requested this refresh reports its own result.
	}

	switch {
	case result.Skipped && result.IdentityOnly:
		fmt.Println("Identity datasets already current; nothing republished.")
	case result.Skipped:
		fmt.Println("No new messages to export.")
	case result.IdentityOnly:
		fmt.Println("Refreshed identity datasets (no message changes).")
	default:
		fmt.Printf("Exported %d messages to %s\n", result.ExportedCount, result.OutputDir)
	}
	fmt.Println("\nCache build complete! The TUI will now use fast cached queries.")
	return nil
}

func acquireBuildCacheWriteLock(ctx context.Context, cfg *config.Config, state *invocation) (func(), error) {
	if isDaemonBuildCacheChild() {
		return func() {}, nil
	}
	return acquireDirectSQLiteWriteLock(ctx, cfg, state)
}

// The daemon keeps the archive it opened until it restarts, even if the saved
// configuration names another one. These tell its cache child where that is.
const (
	buildCacheDataDirEnv     = "MSGVAULT_DAEMON_CACHE_DATA_DIR"
	buildCacheDatabaseURLEnv = "MSGVAULT_DAEMON_CACHE_DATABASE_URL"
)

// daemonArchiveConfig returns the saved settings with the storage locations of
// the daemon that started this child.
func daemonArchiveConfig(saved *config.Config) *config.Config {
	dataDir, ok := os.LookupEnv(buildCacheDataDirEnv)
	if !ok || !isDaemonBuildCacheChild() {
		return saved
	}
	running := *saved
	running.Data.DataDir, running.Data.DatabaseURL = dataDir, os.Getenv(buildCacheDatabaseURLEnv)
	return &running
}

func isDaemonBuildCacheChild() bool {
	return os.Getenv(buildCacheDaemonSubprocessEnv) == strconv.Itoa(os.Getppid())
}

var cacheStatsCmd = &cobra.Command{
	Use:     "cache-stats",
	Aliases: []string{"parquet-stats"}, // Backward compatibility
	Short:   "Show statistics about the analytics cache",
	Long: `Display statistics about the analytics cache, including row counts and file sizes.

Total messages counts the analytics-cache population: it includes messages
deleted from their source account (the archive retains them) but excludes
dedup-hidden rows and messages without a timestamp. This differs from the
'stats' command, which reports active messages from the SQLite system of
record.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		st, _, err := OpenHTTPStore(cmd.Context())
		if err != nil {
			return err
		}
		defer func() { _ = st.Close() }()

		stats, err := st.GetCLICacheStats(cmd.Context())
		if err != nil {
			return fmt.Errorf("cache stats: %w", err)
		}
		return printCacheStats(cmd.OutOrStdout(), cmd.ErrOrStderr(), stats)
	},
}

func printCacheStats(out io.Writer, errOut io.Writer, stats *cacheops.CacheStats) error {
	if stats == nil {
		stats = &cacheops.CacheStats{Status: cacheops.StatusNoCacheFiles}
	}
	for _, warning := range stats.Warnings {
		if err := writeCacheStatsLine(errOut, "Warning: %s\n", warning); err != nil {
			return err
		}
	}

	switch stats.Status {
	case cacheops.StatusNoCacheFiles:
		if err := writeCacheStatsLine(out, "No cache files found.\n"); err != nil {
			return err
		}
		if err := writeCacheStatsLine(out, "Run 'msgvault build-cache' to create them.\n"); err != nil {
			return err
		}
	case cacheops.StatusNoCacheData:
		if err := writeCacheStatsLine(out, "No cache data found (directory exists but contains no data).\n"); err != nil {
			return err
		}
		if err := writeCacheStatsLine(out, "Run 'msgvault build-cache' to populate it.\n"); err != nil {
			return err
		}
	case cacheops.StatusInterrupted:
		if err := writeCacheStatsLine(out, "Analytics cache publication was interrupted.\n"); err != nil {
			return err
		}
		if err := writeCacheStatsLine(out, "Run 'msgvault build-cache' to repair it.\n"); err != nil {
			return err
		}
	case cacheops.StatusStaleSchema:
		if err := writeCacheStatsLine(out, "Analytics cache schema is stale.\n"); err != nil {
			return err
		}
		if err := writeCacheStatsLine(out, "Run 'msgvault build-cache --full-rebuild' to upgrade it.\n"); err != nil {
			return err
		}
	case cacheops.StatusDrifted:
		if err := writeCacheStatsLine(out, "Analytics cache files do not match the committed publication.\n"); err != nil {
			return err
		}
		if err := writeCacheStatsLine(out, "Run 'msgvault build-cache --full-rebuild' to repair them.\n"); err != nil {
			return err
		}
	case cacheops.StatusReady:
		if err := writeCacheStatsLine(out, "Cache Statistics:\n"); err != nil {
			return err
		}
		if err := writeCacheStatsLine(out, "  Total messages:    %d (includes messages deleted from source)\n", stats.TotalMessages); err != nil {
			return err
		}
		if err := writeCacheStatsLine(out, "  Accounts:          %d\n", stats.Sources); err != nil {
			return err
		}
		if err := writeCacheStatsLine(out, "  Unique senders:    %d\n", stats.UniqueSenders); err != nil {
			return err
		}
		if err := writeCacheStatsLine(out, "  Unique domains:    %d\n", stats.UniqueDomains); err != nil {
			return err
		}
		if stats.MinYear != nil && stats.MaxYear != nil {
			if err := writeCacheStatsLine(out, "  Year range:        %d-%d\n", *stats.MinYear, *stats.MaxYear); err != nil {
				return err
			}
		}
		if err := writeCacheStatsLine(out, "  Total size:        %s\n", export.FormatBytesLong(stats.TotalSizeBytes)); err != nil {
			return err
		}
		if err := writeCacheStatsLine(out, "  Attachment size:   %s\n", export.FormatBytesLong(stats.AttachmentSizeBytes)); err != nil {
			return err
		}
		if stats.LastSyncAt != nil {
			if err := writeCacheStatsLine(out, "  Last sync:         %s\n", stats.LastSyncAt.Format("2006-01-02 15:04:05")); err != nil {
				return err
			}
		}
		if stats.LastMessageID != nil {
			if err := writeCacheStatsLine(out, "  Last message ID:   %d\n", *stats.LastMessageID); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("unknown cache stats status %q", stats.Status)
	}

	return nil
}

func writeCacheStatsLine(w io.Writer, format string, args ...any) error {
	_, err := fmt.Fprintf(w, format, args...)
	if err != nil {
		return fmt.Errorf("write cache stats: %w", err)
	}
	return nil
}

// buildCacheAfterWrite is replaced in tests that do not check the cache.
var buildCacheAfterWrite = cachebuild.BuildAuto

// rebuildCacheAfterWrite refreshes the SQLite-backed analytics cache after a
// write operation. Cache maintenance is part of the operation result: SQLite
// remains authoritative, but callers must surface any refresh failure.
func rebuildCacheAfterWrite(ctx context.Context, dbPath string, state *invocation) error {
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	return cachebuild.RefreshAfterWrite(ctx, dbPath, state.cfg, repairLogger(state.logger), buildCacheAfterWrite)
}

// rebuildCacheAfterManualSync applies the same minimum interval as scheduled
// syncs. A usable committed cache stays available after a small import; an
// absent or incompatible cache still recovers immediately.
func rebuildCacheAfterManualSync(dbPath string, state *invocation) error {
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	cfg := state.cfg
	logger := repairLogger(state.logger)
	if store.IsPostgresURL(dbPath) {
		return nil
	}
	if !cfg.Analytics.AutoBuildCache {
		return nil
	}
	staleness, err := cachebuild.NeedsBuildForQuery(context.Background(), dbPath, cfg.AnalyticsDir())
	if err != nil {
		return fmt.Errorf("inspect analytics cache after manual sync: %w", err)
	}
	if !staleness.NeedsBuild {
		return nil
	}
	if remaining, deferBuild := cachebuild.ScheduledCacheBuildDelay(
		staleness, cfg.Analytics.MinRebuildInterval, time.Now(),
	); deferBuild {
		logger.Info("skipping cache rebuild after manual sync: minimum interval not elapsed",
			"remaining", remaining.String(), "published_at", staleness.PublishedAt)
		return nil
	}
	// Manual syncs rebuild the cache even after the sync was interrupted, so
	// the rebuild does not inherit the sync's cancellation.
	return rebuildCacheAfterWrite(context.Background(), dbPath, state)
}

// buildCacheSubprocess runs `msgvault build-cache` as a child process
// instead of calling buildCache in-process.
//
// The daemon (`serve`) holds a long-lived go-sqlite3 connection to the
// SQLite database for its entire lifetime. buildCache, in turn, uses
// DuckDB's sqlite_scanner extension, which statically links its OWN copy
// of the SQLite library and ATTACHes the same database file. Two
// independent SQLite library instances in one process do not share the
// unix VFS's in-process POSIX advisory-lock and WAL-index bookkeeping, so
// when DuckDB's copy opens/closes the WAL it can drop the daemon's
// advisory locks and leave the on-disk -wal/-shm inconsistent with the
// daemon's in-memory WAL-index. After that, every newly-opened go-sqlite3
// connection in the process fails with "disk I/O error: no such file or
// directory" until the daemon restarts (see issue #379).
//
// Running build-cache in a fresh process keeps DuckDB's SQLite copy out of
// the daemon's address space entirely, so the daemon's own connections are
// never affected.
//
// Global flags that affect config resolution (--config, --home, --local)
// are forwarded so the child loads identical configuration. --no-log-file
// keeps the child from writing to the daemon's log file; its output is
// captured and surfaced on failure instead.
func buildCacheSubprocess(ctx context.Context, fullRebuild, auto bool) error {
	mode := buildCacheModeDefault
	switch {
	case auto:
		mode = buildCacheModeAuto
	case fullRebuild:
		mode = buildCacheModeFull
	}
	return buildCacheSubprocessMode(ctx, mode)
}

func runCacheRefresh(ctx context.Context, mode daemonanalytics.RefreshMode) error {
	if mode == daemonanalytics.RefreshScheduled {
		return buildCacheSubprocessMode(ctx, buildCacheModeScheduledAuto)
	}
	return buildCacheSubprocessMode(ctx, buildCacheModeAuto)
}

func buildCacheSubprocessMode(ctx context.Context, mode buildCacheMode) error {
	// Serialize with each other so parallel per-account syncs in the
	// daemon don't spawn concurrent cache builds racing on shared files.
	if err := cachebuild.BuildMu.LockContext(ctx); err != nil {
		return err
	}
	defer cachebuild.BuildMu.Unlock()

	cmd, err := newBuildCacheSubprocessCommand(ctx, mode)
	if err != nil {
		return err
	}
	return runBuildCacheSubprocessCommand(cmd, os.Stderr)
}

func runBuildCacheSubprocessCommand(cmd *exec.Cmd, stderrWriter io.Writer) error {
	if stderrWriter == nil {
		stderrWriter = io.Discard
	}
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = io.MultiWriter(stderrWriter, &stderr)
	if err := cmd.Run(); err != nil {
		output := strings.TrimSpace(strings.Join([]string{stdout.String(), stderr.String()}, "\n"))
		if output != "" {
			return fmt.Errorf("build-cache subprocess: %w; output: %s", err, output)
		}
		return fmt.Errorf("build-cache subprocess: %w", err)
	}
	return nil
}

var runScheduledBuildCacheSubprocess = func(ctx context.Context) error {
	return buildCacheSubprocessMode(ctx, buildCacheModeScheduledAuto)
}

func buildCacheSubprocessStream(
	ctx context.Context,
	mode buildCacheMode,
	emit func(api.CLICacheBuildEvent) error,
) error {
	// A normal builder may hold BuildMu while waiting for our file lock.
	// The locked caller retains that lock until this child exits.
	if mode != buildCacheModeLocked {
		if err := cachebuild.BuildMu.LockContext(ctx); err != nil {
			return err
		}
		defer cachebuild.BuildMu.Unlock()
	}

	cmd, err := newBuildCacheSubprocessCommand(ctx, mode)
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("open build-cache subprocess stdout: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return fmt.Errorf("open build-cache subprocess stderr: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start build-cache subprocess: %w", err)
	}

	var emitMu sync.Mutex
	emitLocked := func(event api.CLICacheBuildEvent) error {
		if emit == nil {
			return nil
		}
		emitMu.Lock()
		defer emitMu.Unlock()
		return emit(event)
	}

	streamErrCh := make(chan error, 2)
	go func() {
		streamErrCh <- streamBuildCachePipe(stdout, cliStreamStdout, emitLocked)
	}()
	go func() {
		streamErrCh <- streamBuildCachePipe(stderr, cliStreamStderr, emitLocked)
	}()

	firstStreamErr := <-streamErrCh
	secondStreamErr := <-streamErrCh
	waitErr := cmd.Wait()
	if firstStreamErr != nil {
		return firstStreamErr
	}
	if secondStreamErr != nil {
		return secondStreamErr
	}
	if waitErr != nil {
		return fmt.Errorf("build-cache subprocess: %w", waitErr)
	}
	return nil
}

func newBuildCacheSubprocessCommand(ctx context.Context, mode buildCacheMode) (*exec.Cmd, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("locate msgvault executable: %w", err)
	}

	args := globalConfigFlagArgs(optionsFromContext(ctx))
	args = append(args, "--no-log-file", "build-cache")
	switch mode {
	case buildCacheModeDefault:
	case buildCacheModeFull:
		args = append(args, "--full-rebuild")
	case buildCacheModeAuto:
		args = append(args, "--auto")
	case buildCacheModeDerived:
		args = append(args, "--derived-only")
	case buildCacheModeScheduledAuto:
		args = append(args, "--scheduled-auto")
	case buildCacheModeMessages:
		args = append(args, "--messages")
	case buildCacheModeLocked:
		args = append(args, "--locked")
	default:
		return nil, fmt.Errorf("construct build-cache subprocess: unknown mode %d", mode)
	}

	// exe is this binary (os.Executable) and args are our own fixed subcommand
	// plus operator-controlled config flags, not untrusted input.
	cmd := exec.CommandContext(ctx, exe, args...) //nolint:gosec // exe is os.Executable; args are internally constructed
	cmd.Env = daemonRuntimeChildEnv(ctx, buildCacheDaemonChildEnv(os.Environ(), os.Getpid()))
	if state := invocationFromContext(ctx); state != nil && state.cfg != nil && state.cfg.Data.DataDir != "" {
		// A database URL can hold a password, so it must not be an argument.
		cmd.Env = append(cmd.Env,
			buildCacheDataDirEnv+"="+state.cfg.Data.DataDir,
			buildCacheDatabaseURLEnv+"="+state.cfg.Data.DatabaseURL)
	}
	consolewindow.Hide(cmd)
	return cmd, nil
}

func streamBuildCachePipe(
	r io.Reader,
	eventType string,
	emit func(api.CLICacheBuildEvent) error,
) error {
	buf := make([]byte, 32*1024)
	var firstErr error
	for {
		n, err := r.Read(buf)
		if n > 0 && firstErr == nil {
			if emitErr := emit(api.CLICacheBuildEvent{
				Type: eventType,
				Data: string(buf[:n]),
			}); emitErr != nil {
				firstErr = emitErr
			}
		}
		if errors.Is(err, io.EOF) {
			return firstErr
		}
		if err != nil {
			if firstErr != nil {
				return firstErr
			}
			return fmt.Errorf("read build-cache subprocess %s: %w", eventType, err)
		}
	}
}

func buildCacheDaemonChildEnv(base []string, parentPID int) []string {
	out := make([]string, 0, len(base)+1)
	prefix := buildCacheDaemonSubprocessEnv + "="
	value := prefix + strconv.Itoa(parentPID)
	replaced := false
	for _, entry := range base {
		if strings.HasPrefix(entry, prefix) {
			if !replaced {
				out = append(out, value)
				replaced = true
			}
			continue
		}
		out = append(out, entry)
	}
	if !replaced {
		out = append(out, value)
	}
	return out
}

// globalConfigFlagArgs reconstructs the persistent flags that affect
// configuration resolution so a child process loads the same config as
// the running one.
func globalConfigFlagArgs(options ...invocationOptions) []string {
	if len(options) == 0 {
		return nil
	}
	o := options[0]
	var args []string
	if o.cfgFile != "" {
		args = append(args, "--config", o.cfgFile)
	}
	if o.homeDir != "" {
		args = append(args, "--home", o.homeDir)
	}
	if o.useLocal {
		args = append(args, "--local")
	}
	if o.remoteName != "" {
		args = append(args, "--"+remoteFlag, o.remoteName)
	}
	// Forward the logging flags so an explicit level survives into subprocesses.
	// The daemon CLI subprocess otherwise quiets to WARN, defeating a user's
	// explicit --log-level/--verbose/--log-sql request.
	if o.logLevel != "" {
		args = append(args, "--log-level", o.logLevel)
	}
	if o.verbose {
		args = append(args, "--verbose")
	}
	if o.logSQL {
		args = append(args, "--log-sql")
	}
	if o.logSQLSlow != 0 {
		args = append(args, "--log-sql-slow-ms", strconv.FormatInt(o.logSQLSlow, 10))
	}
	return args
}

// rebuildCacheAfterScheduledSync rebuilds the Parquet cache if it is stale
// after a scheduled sync. The cache is SQLite-only, so it is skipped on
// PostgreSQL DSNs. The build runs in a subprocess (see buildCacheSubprocess)
// to keep DuckDB's bundled SQLite library out of a long-lived daemon's
// address space (issue #379).
//
// Readiness and throttle checks run in the background refresher, away from
// the scheduler's operation gate. The caller returns as soon as the request
// is queued; the refresher validates the committed shard fingerprint before
// deciding whether a recent publication can be throttled.
func rebuildCacheAfterScheduledSync(ctx context.Context, identifier string) error {
	state := invocationFromContext(ctx)
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	cfg := state.cfg
	if !cfg.Analytics.AutoBuildCache {
		// AutoBuildCache opts out of automatic daemon rebuilds, even when startup
		// selected a usable DuckDB cache; engine = "sql" is the live-data choice.
		return nil
	}
	dbPath := cfg.DatabaseDSN()
	if store.IsPostgresURL(dbPath) {
		return nil
	}
	if refresher := daemonCacheRefresher; refresher != nil {
		refresher.Request(identifier)
		return nil
	}
	return rebuildCacheNow(ctx, identifier, nil)
}

// cacheBuildFailureRetryDelay spaces automatic retries after a failed
// post-sync cache build.
const cacheBuildFailureRetryDelay = 15 * time.Minute

// rebuildCacheNow runs the locked staleness check and, when a build is due
// and not throttled, the build subprocess. scheduleRetry, when set, receives a
// follow-up request for a throttled or failed build.
func rebuildCacheNow(
	ctx context.Context,
	identifier string,
	scheduleRetry func(time.Duration, string),
) error {
	state := invocationFromContext(ctx)
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	cfg := state.cfg
	logger := repairLogger(state.logger)
	if !cfg.Analytics.AutoBuildCache {
		return nil
	}
	dbPath := cfg.DatabaseDSN()
	if store.IsPostgresURL(dbPath) {
		return nil
	}
	analyticsDir := cfg.AnalyticsDir()
	staleness := cachebuild.NeedsBuildForScheduledRefresh(ctx, dbPath, analyticsDir)
	if err := ctx.Err(); err != nil {
		return err
	}
	if !staleness.NeedsBuild {
		return nil
	}
	if remaining, throttle := cachebuild.ScheduledCacheBuildDelay(
		staleness,
		cfg.Analytics.MinRebuildInterval,
		scheduledCacheBuildNow(),
	); throttle {
		logger.Info("skipping cache rebuild after sync: minimum interval not elapsed",
			"identifier", identifier,
			"min_rebuild_interval", cfg.Analytics.MinRebuildInterval.String(),
			"published_at", staleness.PublishedAt,
			"remaining", remaining.String())
		if scheduleRetry != nil {
			// Readiness was checked authoritatively off the operation gate. Keep
			// one retry for the first point at which the publication can rebuild.
			scheduleRetry(remaining, identifier)
		}
		return nil
	}
	logger.Info("rebuilding cache after sync",
		"identifier", identifier, "reason", staleness.Reason,
		"full_rebuild", staleness.FullRebuild)
	if err := runScheduledBuildCacheSubprocess(ctx); err != nil {
		if ctx.Err() != nil {
			// Shutdown or a backup freeze stopped the build; the caller decides
			// whether it runs again.
			return ctx.Err()
		}
		logger.Error("cache build failed", "error", err)
		if scheduleRetry != nil {
			// Later syncs that write nothing request no build, so a failed
			// build would otherwise leave the cache stale until the next write.
			scheduleRetry(cacheBuildFailureRetryDelay, identifier)
		}
		return fmt.Errorf("refresh analytics cache: %w", err)
	}
	staleness = cachebuild.NeedsBuildContext(ctx, dbPath, analyticsDir)
	if err := ctx.Err(); err != nil {
		return err
	}
	if staleness.NeedsBuild {
		if remaining, throttle := cachebuild.ScheduledCacheBuildDelay(
			staleness,
			cfg.Analytics.MinRebuildInterval,
			scheduledCacheBuildNow(),
		); throttle {
			if scheduleRetry != nil {
				logger.Info("cache rebuild was superseded by a newer publication; retrying after minimum interval",
					"identifier", identifier,
					"published_at", staleness.PublishedAt,
					"remaining", remaining.String())
				scheduleRetry(remaining, identifier)
			} else {
				logger.Warn("cache remains stale under minimum rebuild interval; no retry scheduler is available",
					"identifier", identifier,
					"published_at", staleness.PublishedAt,
					"remaining", remaining.String())
			}
			return nil
		}
		logger.Warn("cache remains stale after scheduled rebuild", "reason", staleness.Reason)
		return nil
	}
	logger.Info("cache build completed")
	return nil
}

func init() {
	rootCmd.AddCommand(buildCacheCmd)
	rootCmd.AddCommand(cacheStatsCmd)
	buildCacheCmd.Flags().BoolVar(&fullRebuild, "full-rebuild", false, "Rebuild all cache files from scratch")
	// --auto marks a daemon-spawned, staleness-derived build whose rebuild
	// decision is re-evaluated under the build lock; explicit user builds
	// stay unconditional. Internal, so hidden.
	buildCacheCmd.Flags().BoolVar(&buildCacheAutoFlag, "auto", false, "Internal: staleness-derived build; re-evaluated under the build lock")
	_ = buildCacheCmd.Flags().MarkHidden("auto")
	buildCacheCmd.Flags().BoolVar(
		&buildCacheDerivedOnlyFlag,
		"derived-only",
		false,
		"Internal: refresh version-15 derived identity datasets",
	)
	_ = buildCacheCmd.Flags().MarkHidden("derived-only")
	buildCacheCmd.Flags().BoolVar(
		&buildCacheScheduledAutoFlag,
		"scheduled-auto",
		false,
		"Internal: scheduled staleness-derived build with lock-held interval recheck",
	)
	_ = buildCacheCmd.Flags().MarkHidden("scheduled-auto")
	buildCacheCmd.Flags().BoolVar(&buildCacheMessagesFlag, "messages", false,
		"Internal: re-export every message and keep unchanged email records")
	_ = buildCacheCmd.Flags().MarkHidden("messages")
	buildCacheCmd.Flags().BoolVar(&buildCacheLockedFlag, "locked", false, "Internal: full rebuild under a lock held by the daemon")
	_ = buildCacheCmd.Flags().MarkHidden("locked")
}
