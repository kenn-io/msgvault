package cmd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/cachebuild"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/duckdbutil"
	"go.kenn.io/msgvault/internal/importcmd"
	"go.kenn.io/msgvault/internal/logging"
	"go.kenn.io/msgvault/internal/store/sqltrace"
)

// importRunner carries out an import command once its flags are valid. The CLI
// forwards the command to the daemon, and the daemon runs operation.
type importRunner func(cmd *cobra.Command, args []string, operation func(context.Context, importcmd.Archive) error) error

func forwardImport(cmd *cobra.Command, args []string, _ func(context.Context, importcmd.Archive) error) error {
	return runDaemonCLICommandHTTPFromCobraWithLocalFiles(cmd, args)
}

// daemonImportCommand reports an import that runCLIImport runs. Every other
// import still runs in a child process.
func daemonImportCommand(args []string) bool {
	if len(args) == 0 {
		return false
	}
	switch args[0] {
	case "import", "import-discord-package", "import-ics", "import-line", "import-linkedin",
		"import-reddit", "import-telegram", "import-tiktok", "import-x":
		return true
	default:
		return false
	}
}

func (a *storeAPIAdapter) runCLIImport(ctx context.Context, req api.CLIRunRequest, emit func(api.CLIRunEvent) error) (err error) {
	defer func() {
		// A panic must not skip the callers that release the attachment lease.
		if recovered := recover(); recovered != nil {
			repairLogger(a.logger).Error("import panicked", "panic", recovered, "stack", string(debug.Stack()))
			err = fmt.Errorf("import stopped by an internal error: %v", recovered)
		}
	}()
	defer a.store.ReloadSQLitePlannerStatistics(ctx)
	dir := req.Cwd
	if dir != "" && runtime.GOOS != "windows" {
		// Checkpoints record the directory as a process running in it sees it:
		// without symbolic links, except on Windows.
		if dir, err = filepath.EvalSymlinks(dir); err != nil {
			return fmt.Errorf("open the import's working directory: %w", err)
		}
	}
	run := func(cmd *cobra.Command, _ []string, operation func(context.Context, importcmd.Archive) error) error {
		return a.runImport(cmd, dir, operation)
	}
	return runManagedCLI(ctx, req, emit, func(root *cobra.Command) {
		group := &cobra.Command{Use: "import", RunE: func(*cobra.Command, []string) error {
			return errors.New("choose an import format")
		}}
		group.AddCommand(newImportGoogleChatCmd(run), newImportInstagramCmd(run),
			newImportSignalExportCmd(run), newImportWeechatCmd(run))
		root.AddCommand(group, newImportDiscordPackageCmd(run), newImportICSCommand(run), newImportLineCmd(run),
			newImportLinkedInCmd(run), newImportRedditCmd(run), newImportTelegramCmd(run),
			newImportTikTokCmd(run), newImportXCmd(run))
	})
}

func (a *storeAPIAdapter) runImport(cmd *cobra.Command, dir string, operation func(context.Context, importcmd.Archive) error) error {
	ctx := cmd.Context()
	state := invocationFromContext(ctx)
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	cfg, err := savedImportConfig(state.cfg)
	if err != nil {
		return err
	}
	state.cfg = cfg
	if err := refreshConversationPolicyForSync(ctx, a.store, currentConversationPolicySettingsSource(state), time.Now()); err != nil {
		return err
	}
	logger, trace, closeLogs, err := importLogger(cmd)
	if err != nil {
		return err
	}
	defer closeLogs()
	ctx = sqltrace.WithLogger(ctx, logger, trace)
	state.logger = logger
	out, errOut := cmd.OutOrStdout(), cmd.ErrOrStderr()
	return operation(ctx, importcmd.Archive{
		Store: a.store, AttachmentsDir: cfg.AttachmentsDir(), Dir: dir,
		Logger: logger, Out: out, Err: errOut,
		Migrate: func(ctx context.Context) error {
			return runStartupMigrationsWithNotice(ctx, a.store, state, errOut)
		},
		RefreshCache: func(ctx context.Context) error {
			build := func(ctx context.Context, _, _ string, _ ...duckdbutil.BuilderOverrides) (*cachebuild.Result, error) {
				// The child process reports its own progress.
				return &cachebuild.Result{Skipped: true}, buildCacheAfterDaemonImport(ctx, func(event api.CLICacheBuildEvent) error {
					w := out
					if event.Type == cliStreamStderr {
						w = errOut
					}
					// The build outlives a caller that disconnects.
					_, _ = io.WriteString(w, event.Data)
					return nil
				})
			}
			return cachebuild.RefreshAfterWrite(ctx, cfg.DatabaseDSN(), cfg, logger, build)
		},
	})
}

// savedImportConfig applies settings saved since the daemon started. Storage
// locations stay with the archive the daemon has open.
func savedImportConfig(running *config.Config) (*config.Config, error) {
	snapshot, err := config.ReadConfigFile(running.ConfigFilePath())
	if err != nil || !snapshot.Exists {
		return running, err
	}
	saved, err := config.LoadClientConfigFile(snapshot, running.HomeDir)
	if err != nil {
		return nil, fmt.Errorf("load saved configuration: %w", err)
	}
	saved.Data = running.Data
	return saved, nil
}

// buildCacheAfterDaemonImport keeps DuckDB's SQLite library out of the daemon.
// Tests replace it, because the test binary has no build-cache command.
var buildCacheAfterDaemonImport = func(ctx context.Context, emit func(api.CLICacheBuildEvent) error) error {
	return buildCacheSubprocessStream(ctx, false, true, emit)
}

// importLogger writes one request's log to its caller, at the level the caller
// chose or else warnings only. SQL tracing asks for info-level output.
func importLogger(cmd *cobra.Command) (*slog.Logger, sqltrace.Options, func(), error) {
	state := prepareInvocation(cmd)
	trace := sqltrace.Options{
		FullTrace: state.options.logSQL || state.cfg.Log.SQLTrace,
		SlowMs:    cmp.Or(state.options.logSQLSlow, state.cfg.Log.SQLSlowMs),
	}
	level := cmp.Or(state.options.logLevel, state.cfg.Log.Level)
	if err := logging.ValidateLevel(level); err != nil {
		return nil, trace, nil, err
	}
	var override *slog.Level
	human := false
	if state.options.verbose {
		override = new(slog.LevelDebug)
	} else if !trace.FullTrace {
		override = logging.ResolveConsoleLevel(level, false, true, false, true)
		human = override != nil
	}
	logs, err := logging.BuildHandler(logging.Options{
		FileDisabled: true, LevelString: level, LevelOverride: override,
		Stderr: cmd.ErrOrStderr(), HumanConsole: human,
	})
	if err != nil {
		return nil, trace, nil, err
	}
	return slog.New(logs.Handler), trace, logs.Close, nil
}
