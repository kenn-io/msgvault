package cmd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"runtime/debug"
	"sync"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/beeper"
	"go.kenn.io/msgvault/internal/beeper/desktop"
	"go.kenn.io/msgvault/internal/chatsync"
	"go.kenn.io/msgvault/internal/clirun"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/discord"
	"go.kenn.io/msgvault/internal/logging"
	"go.kenn.io/msgvault/internal/scheduler/attachmentjobs"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/sqltrace"
)

func newChatRunner(state *invocation, s *store.Store, out io.Writer) chatsync.Runner {
	return chatsync.Runner{
		Store:               s,
		Config:              state.cfg,
		Logger:              state.logger,
		Out:                 out,
		NewBeeperClient:     func(token string) *desktop.Client { return beeperClient(state.cfg, token) },
		SyncTelegramAccount: defaultTelegramAccountSyncer,
		DiscordAPIURL:       discord.DefaultBaseURL,
		RefreshPolicy: func(ctx context.Context) error {
			return refreshConversationPolicyForSync(ctx, s, currentConversationPolicySettingsSource(state), time.Now())
		},
		RecordAttempt: recordSyncAttempt,
		RefreshCache:  func(ctx context.Context) error { return refreshCacheAfterDaemonWrite(ctx, state.cfg) },
	}
}

// newDaemonChatSyncCmd returns the chat command that args select, bound to the
// daemon's open archive, or nil for any other command. Each request gets a new
// command, so requests never share flag values. cwd is the caller's directory.
func (a *storeAPIAdapter) newDaemonChatSyncCmd(args []string, cwd string) *cobra.Command {
	path, command := a.chatCommand(args, cwd)
	if command == nil {
		return nil
	}
	clirun.AddLoggingFlags(command.Flags())
	// Hints name the command by its full path, so rebuild its parents.
	root := &cobra.Command{Use: rootCmd.Name(), SilenceErrors: true, SilenceUsage: true}
	root.CompletionOptions.DisableDefaultCmd = true
	parent := root
	for _, name := range path[:len(path)-1] {
		child := &cobra.Command{Use: name}
		parent.AddCommand(child)
		parent = child
	}
	parent.AddCommand(command)
	root.SetArgs(args)
	return command
}

// chatCommand binds the command that args name and returns its path.
func (a *storeAPIAdapter) chatCommand(args []string, cwd string) ([]string, *cobra.Command) {
	if len(args) == 0 {
		return nil, nil
	}
	if args[0] == "source" {
		if len(args) < 3 || args[2] != "sync" {
			return nil, nil
		}
		return args[:3], a.metaSyncCommand(args[1])
	}
	if len(args) > 1 && args[0] == "sync-beeper" && args[1] == "reanchor" {
		return args[:2], newSyncBeeperReanchorCmd(func(cmd *cobra.Command, opts chatsync.BeeperReanchorOptions) (report *beeper.ReanchorReport, err error) {
			run := a.runChatRequest // a preview changes nothing, conversation tiers included
			if opts.Apply {
				run = a.runChatCommand
			}
			err = run(cmd, chatNoteStopping, func(ctx context.Context, r chatsync.Runner) (err error) {
				report, err = r.ReanchorBeeper(ctx, opts)
				return err
			})
			return report, err
		})
	}
	return args[:1], a.accountSyncCommand(args, cwd)
}

const (
	chatNoteSaving   = "\nInterrupted. Saving checkpoint..."
	chatNoteStopping = "\nInterrupted. Stopping..."
	chatNoteInline   = "Interrupted. Re-run to resume Inline sync."
)

func (a *storeAPIAdapter) metaSyncCommand(source string) *cobra.Command {
	bind := func(what string, sync func(chatsync.Runner, context.Context, chatsync.MetaOptions) error) func(*cobra.Command, chatsync.MetaOptions) error {
		return func(cmd *cobra.Command, opts chatsync.MetaOptions) error {
			return a.runChatCommand(cmd, "\nInterrupted. Saving "+what+" checkpoints...", func(ctx context.Context, r chatsync.Runner) error { return sync(r, ctx, opts) })
		}
	}
	inbox := func(provider chatsync.InboxProvider) func(*cobra.Command, chatsync.MetaOptions) error {
		return bind("inbox", func(r chatsync.Runner, ctx context.Context, opts chatsync.MetaOptions) error {
			return r.SyncInbox(ctx, provider, opts)
		})
	}
	switch source {
	case "facebook-comments":
		return newSyncFacebookCommentsCmd(bind("Facebook comment", chatsync.Runner.SyncFacebookComments))
	case "instagram-comments":
		return newSyncInstagramCommentsCmd(bind("Instagram comment", chatsync.Runner.SyncInstagramComments))
	case "instagram-mentions":
		return newSyncInstagramMentionsCmd(bind("Instagram mentions", chatsync.Runner.SyncInstagramMentions))
	case chatsync.FacebookInbox.Name:
		return newSyncFacebookInboxCmd(inbox(chatsync.FacebookInbox))
	case chatsync.InstagramInbox.Name:
		return newSyncInstagramInboxCmd(inbox(chatsync.InstagramInbox))
	default:
		return nil
	}
}

func (a *storeAPIAdapter) accountSyncCommand(args []string, cwd string) *cobra.Command {
	switch args[0] {
	case "sync-beeper":
		if !attachmentProducingCommand(args) {
			return nil // repair-merged does not sync
		}
		return newSyncBeeperCmd(func(cmd *cobra.Command, opts chatsync.BeeperOptions) error {
			return a.runChatCommand(cmd, chatNoteSaving, func(ctx context.Context, r chatsync.Runner) error { return r.SyncBeeper(ctx, opts) })
		})
	case "backfill-beeper-media":
		return newBackfillBeeperMediaCmd(func(cmd *cobra.Command, accounts []string) error {
			return a.runChatCommand(cmd, chatNoteStopping, func(ctx context.Context, r chatsync.Runner) error { return r.BackfillBeeperMedia(ctx, accounts) })
		})
	case "sync-slack":
		return newSyncSlackCmd(func(cmd *cobra.Command, opts chatsync.SlackOptions) error {
			return a.runChatCommand(cmd, chatNoteSaving, func(ctx context.Context, r chatsync.Runner) error { return r.SyncSlack(ctx, opts) })
		})
	case "backfill-slack-media":
		return newBackfillSlackMediaCmd(func(cmd *cobra.Command, team string) error {
			return a.runChatCommand(cmd, "\nInterrupted.", func(ctx context.Context, r chatsync.Runner) error { return r.BackfillSlackMedia(ctx, team) })
		})
	case "sync-teams":
		return newSyncTeamsCmd(func(cmd *cobra.Command, opts chatsync.TeamsOptions) error {
			return a.runChatCommand(cmd, chatNoteSaving, func(ctx context.Context, r chatsync.Runner) error {
				if err := requireMicrosoftOAuthConfig(r.Config); err != nil {
					return err
				}
				return r.SyncTeams(ctx, opts)
			})
		})
	case "backfill-teams-media":
		return newBackfillTeamsMediaCmd(func(cmd *cobra.Command, email string, onlyIncomplete bool) error {
			return a.runChatCommand(cmd, chatNoteStopping, func(ctx context.Context, r chatsync.Runner) error {
				if err := requireMicrosoftOAuthConfig(r.Config); err != nil {
					return err
				}
				return r.BackfillTeamsMedia(ctx, email, onlyIncomplete)
			})
		})
	case "sync-matrix":
		return newSyncMatrixCmd(func(cmd *cobra.Command, opts chatsync.MatrixOptions) error {
			return a.runChatCommand(cmd, "\nInterrupted. Saving Matrix checkpoint...", func(ctx context.Context, r chatsync.Runner) error { return r.SyncMatrix(ctx, opts) })
		})
	case "sync-telegram":
		return newSyncTelegramCmd(func(cmd *cobra.Command, opts chatsync.TelegramOptions) error {
			return a.runChatCommand(cmd, "\nInterrupted. Saving Telegram checkpoint...", func(ctx context.Context, r chatsync.Runner) error {
				paused, err := r.SyncTelegram(ctx, opts)
				if err == nil && paused {
					return ErrSyncPaused
				}
				return err
			})
		})
	case "sync-discord":
		return newSyncDiscordCmd(func(cmd *cobra.Command, opts chatsync.DiscordOptions) error {
			return a.runChatCommand(cmd, "", func(ctx context.Context, r chatsync.Runner) error { return r.SyncDiscord(ctx, opts) })
		})
	case "backfill-discord-media":
		return newBackfillDiscordMediaCmd(func(cmd *cobra.Command, guild string, onlyIncomplete bool) error {
			return a.runChatCommand(cmd, "", func(ctx context.Context, r chatsync.Runner) error {
				return r.BackfillDiscordMedia(ctx, guild, onlyIncomplete)
			})
		})
	case "sync-inline":
		return newInlineReadCommand(false, func(cmd *cobra.Command, opts chatsync.InlineOptions) error {
			run := a.runChatCommand
			if opts.Probe {
				run = a.runChatRequest // a probe writes nothing to the archive
			}
			return run(cmd, chatNoteInline, func(ctx context.Context, r chatsync.Runner) error {
				r.WorkDir = cwd
				return r.SyncInline(ctx, opts)
			})
		})
	case "backfill-inline-media":
		return newInlineReadCommand(true, func(cmd *cobra.Command, opts chatsync.InlineOptions) error {
			return a.runChatCommand(cmd, chatNoteInline, func(ctx context.Context, r chatsync.Runner) error {
				r.WorkDir = cwd
				return r.BackfillInlineMedia(ctx, opts)
			})
		})
	default:
		return nil
	}
}

// runDaemonChatSync runs command and streams its output. The caller holds the
// operation gate, which keeps manual and scheduled syncs apart.
func (a *storeAPIAdapter) runDaemonChatSync(ctx context.Context, command *cobra.Command, args []string, emit func(stream, data string) error) error {
	defer a.store.ReloadSQLitePlannerStatistics(ctx)
	out := &commandOutput{emit: emit}
	root := command.Root()
	root.SetOut(out.stream(cliStreamStdout))
	root.SetErr(out.stream(cliStreamStderr))
	run := func(ctx context.Context) (err error) {
		// A panic must not leave the attachment lease or the operation gate held.
		defer func() {
			if recovered := recover(); recovered != nil {
				repairLogger(a.logger).Error("chat sync panic", "command", command.CommandPath(),
					"panic", fmt.Sprint(recovered), "stack", string(debug.Stack()))
				err = errors.New("unexpected internal failure")
			}
		}()
		return root.ExecuteContext(ctx)
	}
	var runErr error
	if attachmentProducingCommand(args) {
		runErr = attachmentjobs.Ingest(ctx, a.attachmentMaintenance, run)
	} else {
		runErr = run(ctx)
	}
	if errors.Is(runErr, ErrSyncPaused) {
		out.write("outcome", "paused")
		runErr = nil
	} else if runErr == nil && ctx.Err() != nil {
		runErr = fmt.Errorf("interrupted: %w", ctx.Err())
	}
	if runErr != nil {
		diagnostic := classifyCLIError(command, runErr)
		if _, ok := errors.AsType[net.Error](runErr); ok {
			// The daemon is running, so only the provider's own hint applies.
			diagnostic.Hint = recoveryHint(runErr)
		}
		renderCLIError(command.ErrOrStderr(), diagnostic, cliJSONRequested(command, args))
		// The client prints nothing more for this sentinel.
		runErr = fmt.Errorf("%s: %w", cliSubprocessExitSentinel, runErr)
	}
	if err := out.close(); err != nil {
		return err
	}
	return runErr
}

// runChatRequest prepares one request's settings and logger, then runs sync.
// note, when set, is shown when the request is canceled.
func (a *storeAPIAdapter) runChatRequest(cmd *cobra.Command, note string, sync func(context.Context, chatsync.Runner) error) error {
	cfg, err := a.savedConfig()
	if err != nil {
		return err
	}
	ctx, state, err := a.requestInvocation(cmd, cfg)
	if err != nil {
		return err
	}
	if note != "" {
		noted := make(chan struct{})
		stop := context.AfterFunc(ctx, func() {
			defer close(noted)
			_, _ = fmt.Fprintln(cmd.ErrOrStderr(), note)
		})
		defer func() {
			if !stop() {
				<-noted
			}
		}()
	}
	return sync(ctx, newChatRunner(state, a.store, cmd.OutOrStdout()))
}

// runChatCommand is runChatRequest for a command that can write messages. It
// applies the saved conversation policy first.
func (a *storeAPIAdapter) runChatCommand(cmd *cobra.Command, note string, sync func(context.Context, chatsync.Runner) error) error {
	return a.runChatRequest(cmd, note, func(ctx context.Context, r chatsync.Runner) error {
		if err := initializeConversationPolicy(ctx, a.store, r.Config, time.Now()); err != nil {
			return err
		}
		defer func() {
			// Finish derived cleanup even after an interrupted sync.
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			defer cancel()
			if err := cleanupConversationPolicyRuntime(cleanupCtx, a.store); err != nil {
				r.Logger.Warn("conversation policy derived cleanup pending", "error", err)
			}
		}()
		return sync(ctx, r)
	})
}

// savedConfig reads config.toml again, so a manual sync uses saved edits
// without a daemon restart. The archive stays the one the daemon opened.
func (a *storeAPIAdapter) savedConfig() (*config.Config, error) {
	if a.config == nil {
		return nil, errors.New("configuration is unavailable")
	}
	snapshot, err := config.ReadConfigFile(a.config.ConfigFilePath())
	if err != nil {
		return nil, fmt.Errorf("load config: %w", err)
	}
	if !snapshot.Exists {
		return a.config, nil
	}
	cfg, err := config.LoadClientConfigFile(snapshot, a.config.HomeDir)
	if err != nil {
		return nil, fmt.Errorf("load config: %w", err)
	}
	cfg.Data = a.config.Data
	return cfg, nil
}

// requestInvocation sends a request's log records and SQL traces to its stderr
// stream at the level its flags or the configuration ask for, and only
// warnings otherwise. Nothing changes for the daemon or other requests.
func (a *storeAPIAdapter) requestInvocation(cmd *cobra.Command, cfg *config.Config) (context.Context, *invocation, error) {
	flags := cmd.Flags()
	level := cmp.Or(invocationStringFlag(flags, "log-level"), cfg.Log.Level)
	if err := logging.ValidateLevel(level); err != nil {
		return nil, nil, err
	}
	verbose := invocationBoolFlag(flags, "verbose")
	traceSQL := invocationBoolFlag(flags, "log-sql") || cfg.Log.SQLTrace
	var override *slog.Level
	human := false
	if verbose {
		override = new(slog.LevelDebug)
	} else if !traceSQL {
		override = logging.ResolveConsoleLevel(level, false, true, false, true)
		human = override != nil
	}
	result, err := logging.BuildHandler(logging.Options{
		FileDisabled: true, LevelOverride: override, LevelString: level,
		HumanConsole: human, Stderr: cmd.ErrOrStderr(),
	})
	if err != nil {
		return nil, nil, fmt.Errorf("build logger: %w", err)
	}
	logger := slog.New(result.Handler)
	state := newInvocationWithLogger(logger)
	state.cfg, state.options = cfg, a.options
	ctx := logging.WithLogger(withInvocation(cmd.Context(), state), logger)
	return sqltrace.WithLogger(ctx, logger, sqltrace.Options{
		FullTrace: traceSQL,
		SlowMs:    cmp.Or(invocationInt64Flag(flags, "log-sql-slow-ms"), cfg.Log.SQLSlowMs),
	}), state, nil
}

// commandOutput streams a command's stdout and stderr to its caller. The first
// failed write ends the stream but not the command, which keeps syncing until
// its context is canceled; close reports that failure.
type commandOutput struct {
	mu     sync.Mutex
	emit   func(stream, data string) error
	err    error
	closed bool
}

func (o *commandOutput) stream(name string) io.Writer {
	return archiveOutput(func(data string) error {
		o.write(name, data)
		return nil
	})
}

func (o *commandOutput) write(stream, data string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed || o.err != nil || o.emit == nil {
		return
	}
	o.err = o.emit(stream, data)
}

// close stops later writes, because the HTTP response ends with the command.
func (o *commandOutput) close() error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.closed = true
	return o.err
}
