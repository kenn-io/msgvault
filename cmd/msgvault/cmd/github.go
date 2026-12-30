package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/githubsync"
	"go.kenn.io/msgvault/internal/store"
)

// runConfiguredGitHubSync is the [github] scheduler job.
func runConfiguredGitHubSync(ctx context.Context, st *store.Store) error {
	env, err := sourceEnv(ctx, st)
	if err != nil {
		return err
	}
	summary, err := env.GitHub(ctx)
	if err != nil && summary.SourceID == 0 {
		// A sync that fails before it identifies the account starts no run. Count
		// it toward failing-source alerts only when the account is unambiguous.
		sources, listErr := st.ListSourcesContext(ctx, githubsync.SourceType)
		if len(sources) == 1 {
			_ = recordSyncAttempt(ctx, githubsync.SourceType, sources[0].Identifier, err)
		}
		err = errors.Join(err, listErr)
	}
	// Refresh the cache after a cancelled sync to expose any messages already saved.
	return errors.Join(err, rebuildCacheAfterScheduledSync(context.WithoutCancel(ctx), githubsync.SourceType))
}

func newSyncGitHubCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "sync", Short: "Archive threads touched by your GitHub account", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, args []string) error {
		request := sourceRequestFrom(cmd)
		if request == nil {
			if os.Getenv(config.DefaultGitHubTokenEnv) != "" {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Note: %s in this shell is not sent to the daemon; the daemon reads [github] token_file or its own environment.\n", config.DefaultGitHubTokenEnv)
			}
			return runDaemonCLICommandHTTPFromCobra(cmd, args)
		}
		env, cleanup, err := request.open(cmd.Context())
		if err != nil {
			return err
		}
		defer cleanup()
		defer request.noteInterrupt(cmd, "\nInterrupted. Saving GitHub progress...")()
		summary, err := env.GitHub(cmd.Context())
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Archived %d new GitHub messages. Failed: %d; Skipped: %d.\n", summary.Added, summary.Failed, summary.Skipped)
		return err
	}}
	return addManualSyncCacheFlags(cmd)
}

func init() { registerMetaSourceProvider("github", "Archive GitHub activity", newSyncGitHubCmd()) }
