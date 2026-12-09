package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/githubsync"
	"go.kenn.io/msgvault/internal/store"
)

func configuredGitHubSync(ctx context.Context, st *store.Store, state *invocation) (githubsync.Summary, error) {
	if state == nil || state.cfg == nil {
		return githubsync.Summary{}, errors.New("configuration is unavailable")
	}
	name := "MSGVAULT_GITHUB_TOKEN"
	token := os.Getenv(name)
	if token == "" {
		return githubsync.Summary{}, fmt.Errorf("GitHub token environment variable %s is empty", name)
	}
	client, err := githubsync.NewClient(token)
	if err != nil {
		return githubsync.Summary{}, err
	}
	return githubsync.NewSyncer(st, client).Sync(ctx)
}

func runConfiguredGitHubSync(ctx context.Context, st *store.Store) error {
	state := invocationFromContext(ctx)
	summary, err := configuredGitHubSyncWithAttempts(ctx, st, state)
	err = errors.Join(err, runExportPostImportMigrations(ctx, io.Discard, st, summary.SourceID, false, state))
	// Refresh the cache after a cancelled sync to expose any messages already saved.
	return errors.Join(err, rebuildCacheAfterScheduledSync(context.WithoutCancel(ctx), githubsync.SourceType))
}

func configuredGitHubSyncWithAttempts(ctx context.Context, st *store.Store, state *invocation) (githubsync.Summary, error) {
	summary, err := configuredGitHubSync(ctx, st, state)
	if err != nil {
		sources, listErr := st.ListSourcesContext(ctx, githubsync.SourceType)
		for _, src := range sources {
			recordSyncAttempt(ctx, githubsync.SourceType, src.Identifier, err)
		}
		err = errors.Join(err, listErr)
	}
	return summary, err
}

func newSyncGitHubCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "sync", Short: "Archive threads touched by your GitHub account", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, args []string) error {
		if !isDaemonCLISubprocess() {
			return runDaemonCLICommandHTTPFromCobra(cmd, args)
		}
		state := invocationFromCommand(cmd)
		if state == nil || state.cfg == nil {
			return errors.New("configuration is unavailable")
		}
		st, cleanup, err := openWritableStoreAndInitForIngestInvocation(cmd.Context(), state)
		if err != nil {
			return err
		}
		defer cleanup()
		ctx, stop := withInterruptCancel(cmd, "\nInterrupted. Saving GitHub progress...")
		defer stop()
		summary, err := configuredGitHubSync(ctx, st, state)
		err = errors.Join(err, runExportPostImportMigrations(ctx, cmd.OutOrStdout(), st, summary.SourceID, false, state))
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Archived %d new GitHub messages. Failed: %d; Skipped: %d.\n", summary.Added, summary.Failed, summary.Skipped)
		return errors.Join(err, rebuildCacheAfterManualSync(state.cfg.DatabaseDSN(), state))
	}}
	return addManualSyncCacheFlags(cmd)
}

func init() { registerMetaSourceProvider("github", "Archive GitHub activity", newSyncGitHubCmd()) }
