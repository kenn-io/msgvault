package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/githubsync"
	"go.kenn.io/msgvault/internal/store"
)

// newConfiguredGitHubClient authenticates with the daemon's configured GitHub
// token ([github] token_file, token_env, or the default environment variable).
func newConfiguredGitHubClient(cfg *config.Config) (*githubsync.Client, error) {
	token, err := cfg.GitHubToken()
	if err != nil {
		return nil, err
	}
	return githubsync.NewClient(token)
}

func configuredGitHubSync(ctx context.Context, cfg *config.Config, st *store.Store) (githubsync.Summary, error) {
	client, err := newConfiguredGitHubClient(cfg)
	if err != nil {
		return githubsync.Summary{}, err
	}
	return githubsync.NewSyncer(st, client).Sync(ctx)
}

// runConfiguredGitHubSync is the [github] scheduler job.
func runConfiguredGitHubSync(ctx context.Context, st *store.Store) error {
	state := invocationFromContext(ctx)
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	summary, err := configuredGitHubSync(ctx, state.cfg, st)
	if err != nil && summary.SourceID == 0 {
		// A sync that fails before it identifies the account starts no run. Count
		// it toward failing-source alerts only when the account is unambiguous.
		sources, listErr := st.ListSourcesContext(ctx, githubsync.SourceType)
		if len(sources) == 1 {
			_ = recordSyncAttempt(ctx, githubsync.SourceType, sources[0].Identifier, err)
		}
		err = errors.Join(err, listErr)
	}
	err = errors.Join(err, runExportPostImportMigrations(ctx, io.Discard, st, summary.SourceID, true, state))
	// Refresh the cache after a cancelled sync to expose any messages already saved.
	return errors.Join(err, rebuildCacheAfterScheduledSync(context.WithoutCancel(ctx), githubsync.SourceType))
}

func newSyncGitHubCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "sync", Short: "Archive threads touched by your GitHub account", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, args []string) error {
		if !isDaemonCLISubprocess() {
			if os.Getenv(config.DefaultGitHubTokenEnv) != "" {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Note: %s in this shell is not sent to the daemon; the daemon reads [github] token_file or its own environment.\n", config.DefaultGitHubTokenEnv)
			}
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
		summary, err := configuredGitHubSync(ctx, state.cfg, st)
		err = errors.Join(err, runExportPostImportMigrations(ctx, cmd.OutOrStdout(), st, summary.SourceID, true, state))
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Archived %d new GitHub messages. Failed: %d; Skipped: %d.\n", summary.Added, summary.Failed, summary.Skipped)
		return errors.Join(err, rebuildCacheAfterManualSync(state.cfg.DatabaseDSN(), state))
	}}
	return addManualSyncCacheFlags(cmd)
}

func init() { registerMetaSourceProvider("github", "Archive GitHub activity", newSyncGitHubCmd()) }
