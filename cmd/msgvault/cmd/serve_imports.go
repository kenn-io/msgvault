package cmd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"runtime/debug"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/cachebuild"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/duckdbutil"
	"go.kenn.io/msgvault/internal/importcmd"
	"go.kenn.io/msgvault/internal/importer"
	"go.kenn.io/msgvault/internal/logging"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/sqltrace"
)

// importRunner carries out an import command once its flags are valid. The CLI
// forwards the command to the daemon, and the daemon runs operation.
type importRunner func(cmd *cobra.Command, args []string, operation func(context.Context, importcmd.Archive) error) error

func forwardImport(cmd *cobra.Command, args []string, _ func(context.Context, importcmd.Archive) error) error {
	return runDaemonCLICommandHTTPFromCobraWithLocalFiles(cmd, args)
}

// importCommand reports a file import, which the daemon runs itself.
func importCommand(args []string) bool {
	return len(args) > 0 && (args[0] == "import" || strings.HasPrefix(args[0], "import-"))
}

func (a *storeAPIAdapter) runCLIImport(ctx context.Context, req api.CLIRunRequest, emit func(api.CLIRunEvent) error) (err error) {
	defer func() {
		// Without this the caller would only see its connection close.
		if recovered := recover(); recovered != nil {
			repairLogger(a.logger).Error("import panicked", "panic", recovered, "stack", string(debug.Stack()))
			err = fmt.Errorf("import stopped by an internal error: %v", recovered)
		}
	}()
	defer a.store.ReloadSQLitePlannerStatistics(ctx)
	dir := req.Cwd
	if dir != "" && filepath.Separator != '\\' {
		// Checkpoints record the directory as a process running in it sees it:
		// without symbolic links, except on Windows.
		if dir, err = filepath.EvalSymlinks(dir); err != nil {
			return fmt.Errorf("open the import's working directory: %w", err)
		}
	}
	run := func(cmd *cobra.Command, _ []string, operation func(context.Context, importcmd.Archive) error) error {
		return a.runImport(cmd, dir, operation)
	}
	err = runManagedCLI(ctx, req, emit, func(root *cobra.Command) {
		group := &cobra.Command{Use: "import", RunE: func(*cobra.Command, []string) error {
			return errors.New("choose an import format")
		}}
		group.AddCommand(newImportGoogleChatCmd(run), newImportInstagramCmd(run),
			newImportSignalExportCmd(run), newImportWeechatCmd(run))
		root.AddCommand(group, newImportDiscordPackageCmd(run), newImportEMLCommand(run), newImportEmlxCmd(run),
			newImportGvoiceCmd(run), newImportICSCommand(run),
			newImportIMazingCSVCmd(run), newImportImessageCmd(run), newImportLineCmd(run), newImportLinkedInCmd(run),
			newImportMaildirCommand(run), newImportMboxCmd(run), newImportMessagesCmd(run), newImportMessengerCmd(run),
			newImportPstCmd(run), newImportRedditCmd(run), newImportSignalCmd(run),
			newImportSlackdumpCmd(run), newImportSynctechSMSCmd(run), newImportTelegramCmd(run),
			newImportTikTokCmd(run), newImportWhatsAppCmd(run), newImportXCmd(run))
	})
	if errors.Is(err, context.Canceled) && !importer.OnlyErrorsOf(err, context.Canceled) {
		// The API reports a canceled mail import as interrupted. One that also
		// failed must stay a failure.
		return errors.New(err.Error())
	}
	return err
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
	build := func(ctx context.Context, mode buildCacheMode) error {
		return buildCacheAfterDaemonImport(ctx, mode, func(event api.CLICacheBuildEvent) error {
			w := out
			if event.Type == cliStreamStderr {
				w = errOut
			}
			// The build outlives a caller that disconnects.
			_, _ = io.WriteString(w, event.Data)
			return nil
		})
	}
	return operation(ctx, importcmd.Archive{
		Store: a.store, Config: cfg, Dir: dir,
		Logger: logger, Out: out, Err: errOut, RemoteImages: configuredRemoteImageFetcher(cfg),
		Migrate: func(ctx context.Context) error {
			return runStartupMigrationsWithNotice(ctx, a.store, state, errOut)
		},
		RefreshCache: func(ctx context.Context) error {
			return cachebuild.RefreshAfterWrite(ctx, cfg.DatabaseDSN(), cfg, logger,
				func(ctx context.Context, _, _ string, _ ...duckdbutil.BuilderOverrides) (*cachebuild.Result, error) {
					// The child process reports its own progress.
					return &cachebuild.Result{Skipped: true}, build(ctx, buildCacheModeAuto)
				})
		},
		RebuildCache: func(ctx context.Context) error {
			if store.IsPostgresURL(cfg.DatabaseDSN()) {
				return nil
			}
			if err := build(context.WithoutCancel(ctx), buildCacheModeMessages); err != nil {
				return fmt.Errorf("refresh analytics cache: %w", err)
			}
			return nil
		},
		SettlePolicy: func(ctx context.Context) error {
			return initializeConversationPolicy(ctx, a.store, cfg, time.Now())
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
var buildCacheAfterDaemonImport = buildCacheSubprocessStream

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
