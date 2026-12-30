package cmd

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/cachebuild"
	"go.kenn.io/msgvault/internal/clirun"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/dedupcmd"
	"go.kenn.io/msgvault/internal/deletioncmd"
	"go.kenn.io/msgvault/internal/logging"
	"go.kenn.io/msgvault/internal/mediapurge"
	"go.kenn.io/msgvault/internal/repaircmd"
	"go.kenn.io/msgvault/internal/scheduler/attachmentjobs"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/sqltrace"
)

// The wire format is still argv. Bind it once to fresh options, without
// executing the process root, its startup hooks or its shared flag values.
func (a *storeAPIAdapter) maintenanceCommand(req api.CLIRunRequest) (*cobra.Command, []string) {
	if len(req.Args) == 0 {
		return nil, nil
	}
	args := req.Args[1:]
	repairs := repaircmd.Commands{
		Now:             time.Now,
		CheckIdentifier: refuseBlankSelector("identifier"),
		Local: func(cmd *cobra.Command) (repaircmd.Runtime, error) {
			return repaircmd.Runtime{Store: a.store, Config: invocationFromCommand(cmd).cfg, Logger: loggerFromContext(cmd.Context()), Refresh: refreshMaintenanceCache, RebuildLocked: rebuildLockedCache}, nil
		},
	}
	manifests := deletioncmd.Runtime{ManifestConfig: deletionRuntime.ManifestConfig, UsageError: usageErr}
	switch req.Args[0] {
	case "repair-dates":
		return repairs.Dates(), args
	case "gc":
		return newGCCmd(a.store), args
	case "deduplicate":
		var opts dedupcmd.Options
		cmd := newDeduplicateCmd(&opts)
		cmd.RunE = func(cmd *cobra.Command, _ []string) error {
			if err := opts.ValidateChatFlags(); err != nil {
				return err
			}
			state := invocationFromCommand(cmd)
			return opts.RunLocal(cmd, a.store, state.cfg, state.logger)
		}
		return cmd, args
	case "deletion":
		parent := &cobra.Command{Use: "deletion"}
		parent.AddCommand(newDeletionMarkCommand(a.store), newMarkMissingCmd(a.store, req.Cwd))
		return parent, args
	case "delete-staged":
		return newDeleteStagedCommand(a, req.Env[deletioncmd.RemoteDeleteEnvVar] == "1"), args
	case "list-deletions":
		return manifests.List(), args
	case "show-deletion":
		return manifests.Show(), args
	case "cancel-deletion":
		return manifests.Cancel(), args
	case "policy":
		return newPolicyCmd(a.store), args
	case mediapurge.CommandName:
		return mediapurge.Runtime{Open: func(ctx context.Context) (*store.Store, *config.Config, func(), error) {
			return a.store, invocationFromContext(ctx).cfg, func() {}, nil
		}}.Command(), args
	case "pack-attachments":
		return &cobra.Command{Use: "pack-attachments", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
			if a.attachmentMaintenance == nil {
				return errors.New("attachment maintenance is unavailable")
			}
			stats, err := a.attachmentMaintenance.Pack(cmd.Context(), 0)
			if err != nil {
				return err
			}
			writePackAttachmentsStats(cmd.OutOrStdout(), stats)
			return nil
		}}, args
	case "repair-attachment-roles":
		return repairs.AttachmentRoles(), args
	case "repair-labels":
		return repairs.Labels(), args
	case "repair-list-ids":
		return repairs.ListIDs(), args
	case "repair-senders":
		return repairs.Senders(), args
	case "repair-derived":
		return newRepairDerivedCmd(a), args
	case "repair-identity":
		return newRepairIdentityCmd(a.store), args
	case syncBeeperCommandName:
		flags := clirun.NewFlagSet()
		flags.SetInterspersed(false)
		if err := flags.Parse(args); err == nil && flags.Arg(0) == "repair-merged" {
			parent := &cobra.Command{Use: syncBeeperCommandName}
			parent.AddCommand(newSyncBeeperRepairMergedCmd(a.store))
			return parent, args
		}
	}
	return nil, nil
}

func (a *storeAPIAdapter) runMaintenance(ctx context.Context, command *cobra.Command, args []string, emit func(string, string) error) (err error) {
	defer a.recoverMaintenance(&err)
	if err := ctx.Err(); err != nil {
		return err
	}
	if a.config == nil || a.store == nil {
		return errors.New("archive configuration is unavailable")
	}
	ctx, cancel := context.WithCancel(a.invocationContext(ctx))
	defer cancel()
	defer a.store.ReloadSQLitePlannerStatistics(ctx)
	var mu sync.Mutex
	var streamErr error
	send := func(stream, data string) error {
		mu.Lock()
		defer mu.Unlock()
		if streamErr == nil && emit != nil {
			streamErr = emit(stream, data)
			if streamErr != nil {
				cancel()
			}
		}
		return streamErr
	}
	out := archiveOutput(func(data string) error { return send(cliStreamStdout, data) })
	stderr := archiveOutput(func(data string) error { return send(cliStreamStderr, data) })
	command.SetOut(out)
	command.SetErr(stderr)
	command.SetIn(strings.NewReader(""))
	command.SetArgs(args)
	command.SilenceErrors, command.SilenceUsage = true, true
	command.SetFlagErrorFunc(cliFlagError)
	clirun.AddLoggingFlags(command.PersistentFlags())
	state := invocationFromContext(ctx)
	defer func() {
		if state.logResult != nil {
			state.logResult.Close()
		}
	}()
	command.PersistentPreRunE = func(cmd *cobra.Command, _ []string) error {
		if err := prepareMaintenance(cmd); err != nil {
			return fmt.Errorf("prepare command: %w", err)
		}
		return nil
	}
	if command.Name() == "gc" || command.Name() == mediapurge.CommandName {
		a.wrapRemoval(command, emit)
	}
	executed, err := command.ExecuteContextC(ctx)
	if streamErr != nil {
		return streamErr
	}
	if err == nil {
		return ctx.Err()
	}
	if ctx.Err() != nil {
		return errors.Join(ctx.Err(), err)
	}
	renderCLIError(stderr, classifyCommandError(executed, err, true), cliJSONRequested(executed, args))
	if streamErr != nil {
		return streamErr
	}
	return errors.New(cliSubprocessExitSentinel)
}

func (a *storeAPIAdapter) recoverMaintenance(err *error) {
	if r := recover(); r != nil {
		repairLogger(a.logger).Error("archive maintenance panicked", "panic", r)
		*err = errors.New("archive maintenance failed unexpectedly")
	}
}

func prepareMaintenance(cmd *cobra.Command) error {
	state := prepareInvocation(cmd)
	snapshot, err := config.ReadConfigFile(state.cfg.ConfigFilePath())
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	if snapshot.Exists {
		cfg, err := state.cfg.ReloadClientConfigFile(snapshot)
		if err != nil {
			return fmt.Errorf("load config: %w", err)
		}
		cfg.Data = state.cfg.Data
		state.cfg = cfg
	}
	level := state.options.logLevel
	if level == "" {
		level = state.cfg.Log.Level
	}
	if err := logging.ValidateLevel(level); err != nil {
		if state.options.logLevel != "" {
			return withHint(validationErr(cmd, err), "choose one of: debug, info, warn, error")
		}
		return err
	}
	trace := state.options.logSQL || state.cfg.Log.SQLTrace
	override := logging.ResolveConsoleLevel(level, state.options.verbose, true, false, true)
	human := override != nil
	if state.options.verbose {
		override = new(slog.LevelDebug)
	} else if trace {
		override = nil
		human = false
	}
	logs, err := logging.BuildHandler(logging.Options{FileDisabled: true, LevelString: level, LevelOverride: override, HumanConsole: human, Stderr: cmd.ErrOrStderr()})
	if err != nil {
		return fmt.Errorf("build logger: %w", err)
	}
	state.logResult = logs
	state.logger = slog.New(logs.Handler)
	slow := state.options.logSQLSlow
	if slow == 0 {
		slow = state.cfg.Log.SQLSlowMs
	}
	cmd.SetContext(sqltrace.WithLogger(cmd.Context(), state.logger, sqltrace.Options{FullTrace: trace, SlowMs: slow}))
	return nil
}

var streamMaintenanceCache = buildCacheSubprocessStream

func refreshMaintenanceCache(ctx context.Context) error {
	// Partial writes must reach the cache even if the stream disconnected.
	ctx = context.WithoutCancel(ctx)
	cfg := invocationFromContext(ctx).cfg
	if store.IsPostgresURL(cfg.DatabaseDSN()) || !cachebuild.NeedsBuildContext(ctx, cfg.DatabaseDSN(), cfg.AnalyticsDir()).NeedsBuild {
		return nil
	}
	// Only the DuckDB build needs a separate process. Keep its progress
	// on the request that performed the write.
	return streamMaintenanceBuild(ctx, buildCacheModeAuto)
}

func rebuildLockedCache(ctx context.Context) error {
	return streamMaintenanceBuild(ctx, buildCacheModeLocked)
}

func streamMaintenanceBuild(ctx context.Context, mode buildCacheMode) error {
	cmd := invocationFromContext(ctx).command
	err := streamMaintenanceCache(ctx, mode, func(event api.CLICacheBuildEvent) error {
		out := cmd.OutOrStdout()
		if event.Type == cliStreamStderr {
			out = cmd.ErrOrStderr()
		}
		if _, err := fmt.Fprint(out, event.Data); err != nil {
			return fmt.Errorf("stream cache progress: %w", err)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("refresh analytics cache: %w", err)
	}
	return nil
}

// Take the mutation lease only after Cobra has resolved confirmation and
// dry-run flags. Recover inside the lease so a panic cannot strand it.
func (a *storeAPIAdapter) wrapRemoval(cmd *cobra.Command, emit func(string, string) error) {
	remove := cmd.RunE
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if cmd.Name() == mediapurge.CommandName {
			flags := cmd.Flags()
			dry, _ := flags.GetBool("dry-run")
			yes, _ := flags.GetBool("yes")
			confirmed, _ := flags.GetBool(mediapurge.ConfirmedFlag)
			if dry || (!yes && !confirmed) {
				return remove(cmd, args)
			}
		}
		return attachmentjobs.Remove(cmd.Context(), a.attachmentMaintenance, func(ctx context.Context) (err error) {
			defer a.recoverMaintenance(&err)
			cmd.SetContext(ctx)
			return remove(cmd, args)
		}, func(message string) error {
			// A warning after the commit must not fail the removal.
			return emit(cliStreamStderr, message)
		})
	}
}

func preparePolicyWrite(ctx context.Context, st *store.Store) (func(), error) {
	if err := initializeConversationPolicy(ctx, st, invocationFromContext(ctx).cfg, time.Now()); err != nil {
		return nil, err
	}
	return func() {
		// Finish derived cleanup even when the client disconnects after a commit.
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		if err := cleanupConversationPolicyRuntime(cleanup, st); err != nil {
			loggerFromContext(ctx).Warn("conversation policy derived cleanup pending", "error", err)
		}
	}, nil
}
