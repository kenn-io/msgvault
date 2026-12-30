package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"runtime/debug"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/cachebuild"
	"go.kenn.io/msgvault/internal/clioutput"
	"go.kenn.io/msgvault/internal/duckdbutil"
	"go.kenn.io/msgvault/internal/importcmd"
	"go.kenn.io/msgvault/internal/importer"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/sqltrace"
)

// importRunner carries out an import command once its flags are valid. The CLI
// forwards the command to the daemon, and the daemon runs operation.
type importRunner func(cmd *cobra.Command, args []string, operation func(context.Context, importcmd.Archive) error) error

func forwardImport(cmd *cobra.Command, args []string, _ func(context.Context, importcmd.Archive) error) error {
	return runDaemonCLICommandHTTPFromCobraWithLocalFiles(cmd, args)
}

// bindImportResult gives an import --json through clioutput.BindResult. Only the
// daemon has a result to print; the CLI relays what the daemon printed.
func bindImportResult[T any](
	command *cobra.Command, run importRunner,
	operation func(context.Context, importcmd.Archive, []string) (T, error),
	writeText func(io.Writer, T) error,
) {
	var archive importcmd.Archive
	clioutput.BindResult(command, func(cmd *cobra.Command, args []string) (T, error) {
		return operation(cmd.Context(), archive, args)
	}, clioutput.WriteIndentedJSON, writeText)
	command.Flags().Lookup(flagJSON).Usage = "Output structured JSON"
	printResult := command.RunE
	command.RunE = func(cmd *cobra.Command, args []string) error {
		return run(cmd, args, func(ctx context.Context, open importcmd.Archive) error {
			archive = open
			cmd.SetContext(ctx)
			return printResult(cmd, args)
		})
	}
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
	var tree *cobra.Command
	err = a.store.OwnSyncRuns(ctx, func(ctx context.Context) error {
		return runManagedCLI(ctx, req, emit, func(root *cobra.Command) {
			tree = root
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
	})
	if err == nil || emit == nil || ctx.Err() == context.Canceled && importer.OnlyErrorsOf(err, context.Canceled) {
		return err
	}
	// Only this side has the typed error that decides the code and hint, so the
	// error is printed here, and the client must not print another.
	// A canceled mail import that also failed is reported as this failure, not as
	// interrupted.
	command, _, findErr := tree.Find(req.Args)
	if findErr != nil {
		command = tree
	}
	var diagnostic strings.Builder
	renderCLIError(&diagnostic, classifyCommandError(command, err, true), cliJSONRequested(command, req.Args))
	if err := emit(api.CLIRunEvent{Type: cliStreamStderr, Data: diagnostic.String()}); err != nil {
		return err
	}
	return errors.New(cliSubprocessExitSentinel)
}

func (a *storeAPIAdapter) runImport(cmd *cobra.Command, dir string, operation func(context.Context, importcmd.Archive) error) error {
	ctx := cmd.Context()
	state := invocationFromContext(ctx)
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	cfg, err := savedRequestConfig(state.cfg)
	if err != nil {
		return err
	}
	state.cfg = cfg
	if err := refreshConversationPolicyForSync(ctx, a.store, currentConversationPolicySettingsSource(state), time.Now()); err != nil {
		return err
	}
	logger, trace, closeLogs, err := requestLogger(prepareInvocation(cmd), cmd.ErrOrStderr())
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

// buildCacheAfterDaemonImport keeps DuckDB's SQLite library out of the daemon.
// Tests replace it, because the test binary has no build-cache command.
var buildCacheAfterDaemonImport = buildCacheSubprocessStream
