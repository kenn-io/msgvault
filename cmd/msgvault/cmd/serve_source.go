package cmd

import (
	"context"
	"errors"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/synccmd"
)

// newSourceCommand returns a source command that the daemon runs on its open
// archive, or nil for any other command. Every request gets its own copy, so
// parsed flags are never shared.
func newSourceCommand(args []string) *cobra.Command {
	if len(args) == 0 {
		return nil
	}
	switch args[0] {
	case "sync-calendar":
		return newSyncCalendarCmd()
	case "add-chatwoot":
		return newAddChatwootCmd()
	case "sync-chatwoot":
		return newSyncChatwootCmd()
	case "add-twenty":
		return newAddTwentyCmd()
	case "sync-twenty":
		return newSyncTwentyCmd()
	case "sync-synctech-sms":
		return newSyncSynctechSMSCmd()
	case sourceCommandName:
		if len(args) < 2 {
			return nil
		}
		provider := &cobra.Command{Use: args[1]}
		switch args[1] {
		case "caldav":
			provider.AddCommand(newAddCalDAVCmd(), newSyncCalDAVCmd())
		case "feeds":
			provider.AddCommand(newAddFeedCmd(), newListFeedsCmd(), newRemoveFeedCmd(), newSyncFeedsCmd())
		case "github":
			provider.AddCommand(newSyncGitHubCmd())
		case "parcel":
			provider.AddCommand(newSyncParcelCmd())
		default:
			return nil
		}
		source := &cobra.Command{Use: sourceCommandName}
		source.AddCommand(provider)
		return source
	default:
		return nil
	}
}

// sourceRequest is one source command running in the daemon.
type sourceRequest struct {
	cfg *config.Config
	cwd string
	env synccmd.SourceEnv
}

// sourceRequestFrom returns nil in the CLI, which sends the command to the daemon.
func sourceRequestFrom(cmd *cobra.Command) *sourceRequest {
	archive, ok := cmd.Context().Value(openArchiveKey{}).(openArchive)
	if !ok {
		return nil
	}
	env, err := sourceEnv(cmd.Context(), archive.store)
	if err != nil {
		return nil
	}
	return &sourceRequest{cfg: env.Config, cwd: archive.cwd, env: env}
}

// open prepares the archive for new messages. The returned function finishes
// derived cleanup, even after an interruption.
func (r *sourceRequest) open(ctx context.Context) (synccmd.SourceEnv, func(), error) {
	finish, err := preparePolicyWrite(ctx, r.env.Store)
	return r.env, finish, err
}

// sourceEnv gives a source sync the configuration, logger and sync history of
// the current invocation.
func sourceEnv(ctx context.Context, st *store.Store) (synccmd.SourceEnv, error) {
	state := invocationFromContext(ctx)
	if state == nil || state.cfg == nil {
		return synccmd.SourceEnv{}, errors.New("configuration is unavailable")
	}
	return synccmd.SourceEnv{
		Store: st, Config: state.cfg, Logger: loggerFromContext(ctx), Record: state.recordSyncOutcome,
	}, nil
}
