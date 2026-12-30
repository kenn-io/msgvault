package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/meetingsync"
	"go.kenn.io/msgvault/internal/pocket"
	"go.kenn.io/msgvault/internal/store"
)

func resolvePocketSources(args []string, cfg *config.Config) ([]config.PocketSource, error) {
	if cfg == nil {
		return nil, errors.New("configuration is unavailable")
	}
	if len(cfg.Pocket) == 0 {
		return nil, errors.New("no [[pocket]] sources configured; add account_email and api_key_env to config.toml")
	}
	if len(args) == 0 {
		return cfg.Pocket, nil
	}
	src := cfg.GetPocketSource(args[0])
	if src == nil {
		return nil, fmt.Errorf("no [[pocket]] entry with identifier %q", args[0])
	}
	return []config.PocketSource{*src}, nil
}

var newPocketClient = pocket.NewClient

func pocketClient(src config.PocketSource, env map[string]string) (*pocket.Client, error) {
	keyEnv := src.APIKeyEnv
	if keyEnv == "" {
		keyEnv = "POCKET_API_KEY"
	}
	key, ok := env[keyEnv]
	if !ok {
		key = os.Getenv(keyEnv)
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return nil, fmt.Errorf("pocket API key environment variable %s is not set on the daemon host", keyEnv)
	}
	return newPocketClient(pocket.DefaultBaseURL, pocket.DefaultMCPEndpoint, key), nil
}

func newAddPocketCmd() *cobra.Command {
	return &cobra.Command{Use: "add-pocket [identifier]", Short: "Verify and register a personal Pocket account", Long: `Validate the API key of a [[pocket]] entry in config.toml and register it
as a meeting source. The identifier may be omitted when exactly one
[[pocket]] entry exists. The daemon reads the key from api_key_env
(default POCKET_API_KEY); the live account email must match account_email.`, Example: "  msgvault add-pocket personal", Args: cobra.MaximumNArgs(1), RunE: runDaemonCLICommandHTTPFromCobra}
}

func (a *storeAPIAdapter) addPocket(cmd *cobra.Command, args []string, env map[string]string) error {
	state := invocationFromCommand(cmd)
	sources, err := resolvePocketSources(args, state.cfg)
	if err != nil {
		return err
	}
	if len(sources) != 1 {
		return errors.New("multiple [[pocket]] sources configured; pass an identifier")
	}
	src := sources[0]
	email, err := src.EffectiveAccountEmail()
	if err != nil {
		return err
	}
	client, err := pocketClient(src, env)
	if err != nil {
		return err
	}
	account, err := client.CurrentAccount(cmd.Context())
	if err != nil {
		return err
	}
	if account.Email != email {
		return errors.New("pocket account email does not match configuration")
	}

	if _, err = pocket.RegisterSource(cmd.Context(), a.store, src.Identifier, account); err != nil {
		return err
	}
	if err = runStartupMigrationsTo(cmd.Context(), a.store, state, cmd.ErrOrStderr()); err != nil {
		return fmt.Errorf("post-source-create migrations: %w", err)
	}
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Pocket source %s registered. Run msgvault sync-pocket %s.\n", src.Identifier, src.Identifier)
	return nil
}

func pocketImportOptions(cmd *cobra.Command) (meetingsync.Options, error) {
	var opts meetingsync.Options
	var err error
	opts.Limit, err = cmd.Flags().GetInt("limit")
	if err != nil {
		return opts, fmt.Errorf("read --limit: %w", err)
	}
	if opts.Limit < 0 {
		return opts, errors.New("--limit must be nonnegative")
	}
	opts.Full, err = cmd.Flags().GetBool("full")
	if err != nil {
		return opts, fmt.Errorf("read --full: %w", err)
	}
	after, err := cmd.Flags().GetString("after")
	if err != nil {
		return opts, fmt.Errorf("read --after: %w", err)
	}
	if after != "" {
		date, err := time.Parse(time.DateOnly, after)
		if err != nil {
			return opts, errors.New("invalid --after; expected YYYY-MM-DD")
		}
		opts.After = &date
		opts.Full = true
	}
	return opts, nil
}

func newSyncPocketCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "sync-pocket [identifier]", PreRunE: refuseBlankFlags("after"), Short: "Sync Pocket transcripts, summaries, and actions", Long: `Sync configured personal Pocket accounts into the meeting archive.

Each run enumerates all metadata and fetches details in least-attempted order.
Limited and failed runs preserve that order. Processing sections retain prior
content; successful explicit empty sections clear it. Source deletions do not
remove archived meetings. --full repairs projections and invalid sync state.
The daemon reads API keys from the configured environment variables.`, Args: cobra.MaximumNArgs(1)}
	cmd.Example = `  msgvault sync-pocket personal --limit 10
  msgvault sync-pocket personal --full --after 2026-01-01`
	cmd.Flags().Int("limit", 0, "maximum recordings fetched in this run (0 = unlimited)")
	cmd.Flags().String("after", "", "include meetings on or after this UTC date (YYYY-MM-DD; implies --full)")
	cmd.Flags().Bool("full", false, "repair projections and invalid state while preserving valid attempt order")
	addManualSyncCacheFlags(cmd)
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if _, err := pocketImportOptions(cmd); err != nil {
			return usageErr(cmd, err)
		}
		return runDaemonCLICommandHTTPFromCobra(cmd, args)
	}
	return cmd
}

func (a *storeAPIAdapter) syncPocket(cmd *cobra.Command, args []string, env map[string]string) error {
	opts, err := pocketImportOptions(cmd)
	if err != nil {
		return usageErr(cmd, err)
	}
	state := invocationFromCommand(cmd)
	sources, err := resolvePocketSources(args, state.cfg)
	if err != nil {
		return err
	}
	opts.Location = dayLocation(state)
	opts.Progress = meetingProgress(cmd)
	return syncPocketSources(cmd.Context(), sources, func(ctx context.Context, src config.PocketSource) (*pocket.ImportSummary, error) {
		email, err := src.EffectiveAccountEmail()
		if err != nil {
			return nil, err
		}
		client, err := pocketClient(src, env)
		if err != nil {
			return nil, err
		}
		opts.AccountEmail, opts.Identifier = email, src.Identifier
		return opts.Pocket(ctx, a.store, client)
	}, func(src config.PocketSource, sum *pocket.ImportSummary) {
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Pocket %s: %d processed, %d added, %d updated, %d errors\n", src.Identifier, sum.MeetingsProcessed, sum.MeetingsAdded, sum.MeetingsUpdated, sum.Errors)
	})
}

func syncPocketSources(
	ctx context.Context,
	sources []config.PocketSource,
	run func(context.Context, config.PocketSource) (*pocket.ImportSummary, error),
	onSummary func(config.PocketSource, *pocket.ImportSummary),
) error {
	var errs []error
	for _, src := range sources {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		sum, err := run(ctx, src)
		if sum != nil && onSummary != nil {
			onSummary(src, sum)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("pocket source %q: %w", src.Identifier, err))
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			if !errors.Is(err, ctxErr) {
				errs = append(errs, ctxErr)
			}
			break
		}
	}
	return errors.Join(errs...)
}

func finishPocketImport(ctx context.Context, sum *pocket.ImportSummary, importErr error, refresh func(context.Context) error) error {
	err := errors.Join(importErr, ctx.Err())
	if refresh != nil && (err == nil || sum != nil && sum.MeetingsAdded+sum.MeetingsUpdated > 0) {
		err = errors.Join(err, refresh(context.WithoutCancel(ctx)))
	}
	return err
}

func runConfiguredPocketSync(ctx context.Context, st *store.Store, src config.PocketSource) error {
	if _, err := st.GetSourceByTypeAndIdentifier(ctx, pocket.SourceType, src.Identifier); err != nil {
		return recordSyncAttempt(ctx, pocket.SourceType, src.Identifier, fmt.Errorf("register Pocket with add-pocket first: %w", err))
	}
	email, err := src.EffectiveAccountEmail()
	if err != nil {
		return recordSyncAttempt(ctx, pocket.SourceType, src.Identifier, err)
	}
	client, err := pocketClient(src, nil)
	if err != nil {
		return recordSyncAttempt(ctx, pocket.SourceType, src.Identifier, err)
	}
	opts := meetingsync.Options{Identifier: src.Identifier, AccountEmail: email, Location: dayLocation(invocationFromContext(ctx))}
	sum, err := opts.Pocket(ctx, st, client)
	_ = recordSyncAttempt(ctx, pocket.SourceType, src.Identifier, err)
	return finishPocketImport(ctx, sum, err, func(refreshCtx context.Context) error {
		return rebuildCacheAfterScheduledSync(refreshCtx, "pocket:"+src.Identifier)
	})
}

func init() { rootCmd.AddCommand(newAddPocketCmd(), newSyncPocketCmd()) }
