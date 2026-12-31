package cmd

import (
	"context"
	"io"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/beeper"
	"go.kenn.io/msgvault/internal/beeper/desktop"
	"go.kenn.io/msgvault/internal/chatsync"
	"go.kenn.io/msgvault/internal/discord"
	"go.kenn.io/msgvault/internal/store"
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
		RefreshCache: func(ctx context.Context) error {
			return refreshCacheAfterDaemonWrite(ctx, state.cfg, callerStderr(state))
		},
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
	// Hints name the command by its full path, so rebuild its parents.
	for i := len(path) - 2; i >= 0; i-- {
		parent := &cobra.Command{Use: path[i]}
		parent.AddCommand(command)
		command = parent
	}
	return command
}

// chatCommand binds the command that args name and returns its path.
func (a *storeAPIAdapter) chatCommand(args []string, cwd string) ([]string, *cobra.Command) {
	if len(args) == 0 {
		return nil, nil
	}
	if args[0] == sourceCommandName {
		if len(args) < 3 || args[2] != "sync" {
			return nil, nil
		}
		return args[:3], a.metaSyncCommand(args[1])
	}
	if len(args) > 1 && args[0] == syncBeeperCommandName && args[1] == "reanchor" {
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
	case syncBeeperCommandName:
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

// runChatRequest runs sync for one request. note, when set, is shown when the
// request is canceled.
func (a *storeAPIAdapter) runChatRequest(cmd *cobra.Command, note string, sync func(context.Context, chatsync.Runner) error) error {
	ctx := cmd.Context()
	if note != "" {
		defer noteInterrupt(cmd, note)()
	}
	if err := sync(ctx, newChatRunner(invocationFromContext(ctx), a.store, cmd.OutOrStdout())); err != nil {
		return err
	}
	// Some importers save their progress and stop without an error.
	return ctx.Err()
}

// runChatCommand is runChatRequest for a command that can write messages. It
// applies the saved conversation policy first.
func (a *storeAPIAdapter) runChatCommand(cmd *cobra.Command, note string, sync func(context.Context, chatsync.Runner) error) error {
	return a.runChatRequest(cmd, note, func(ctx context.Context, r chatsync.Runner) error {
		finish, err := preparePolicyWrite(ctx, a.store)
		if err != nil {
			return err
		}
		defer finish()
		return sync(ctx, r)
	})
}
