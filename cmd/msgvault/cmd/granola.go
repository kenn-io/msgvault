package cmd

import (
	"context"
	"fmt"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/granola"
	"go.kenn.io/msgvault/internal/meetingsync"
	"go.kenn.io/msgvault/internal/store"
)

var (
	newGranolaClient                      = granola.NewClient
	rebuildGranolaCacheAfterScheduledSync = rebuildCacheAfterScheduledSync
)

const granolaConfigHint = `Add to your config.toml:

  [[granola]]
  identifier = "you@example.com"   # label for this account
  account_email = "you@example.com" # primary identity for organizer attribution
  api_key = "grn_..."              # from the desktop app's settings (Business plan)
  enabled = true
  # schedule = "0 */6 * * *"       # optional daemon schedule`

func granolaSources(cfg *config.Config) meetingSources[config.GranolaSource] {
	sources := meetingSources[config.GranolaSource]{
		table: "granola", hint: granolaConfigHint,
	}
	if cfg != nil {
		sources.configured, sources.lookup = cfg.Granola, cfg.GetGranolaSource
		sources.identifier = func(s config.GranolaSource) string { return s.Identifier }
	}
	return sources
}

func newAddGranolaCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "add-granola [identifier]",
		Short: "Register a Granola account and validate its API key",
		Long: `Register a configured Granola account as a msgvault source.

Reads the API key from the matching [[granola]] entry in config.toml and
validates it with a live API call. Granola API keys are created in the
desktop app's settings and require a Business plan.

Examples:
  msgvault add-granola
  msgvault add-granola you@example.com`,
		Args: cobra.MaximumNArgs(1),
		RunE: runDaemonCLICommandHTTPFromCobra,
	}
}

func (a *storeAPIAdapter) addGranola(cmd *cobra.Command, args []string) error {
	cfg := invocationFromCommand(cmd).cfg
	src, err := granolaSources(cfg).one(args)
	if err != nil {
		return err
	}
	accountEmail, err := src.EffectiveAccountEmail()
	if err != nil {
		return err
	}
	if src.APIKey == "" {
		return fmt.Errorf("[[granola]] entry %q has no api_key\n\n%s", src.Identifier, granolaConfigHint)
	}

	// Live probe: one note is enough to prove the key works.
	client := newGranolaClient(granola.DefaultBaseURL, src.APIKey)
	if _, err := client.ListNotes(cmd.Context(), granola.ListNotesParams{PageSize: 1}); err != nil {
		return fmt.Errorf("validate Granola API key: %w", err)
	}

	if err := a.registerMeeting(cmd.Context(), cmd, sourceTypeGranola, src.Identifier, accountEmail); err != nil {
		return err
	}

	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "\nGranola account registered successfully!\n")
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  Identifier: %s\n\n", src.Identifier)
	_, _ = fmt.Fprintln(cmd.OutOrStdout(), "You can now run:")
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  msgvault sync-granola %s\n", src.Identifier)
	return nil
}

func newSyncGranolaCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "sync-granola [identifier]",
		PreRunE: refuseBlankFlags("after"),
		Short:   "Sync Granola meeting notes and transcripts",
		Long: `Sync meeting notes and transcripts from Granola.

Incremental by default: only notes updated since the last successful run are
fetched. With no identifier, every configured [[granola]] source is synced.

Use --full to ignore the stored cursor and re-fetch everything; --after
bounds a full sync to notes created after the given date. Re-fetched notes
are upserted in place, so --full repairs existing rows without duplicates.

Examples:
  msgvault sync-granola
  msgvault sync-granola you@example.com --limit 5
  msgvault sync-granola --full --after 2024-01-01`,
		Args: cobra.MaximumNArgs(1),
		RunE: runDaemonCLICommandHTTPFromCobra,
	}

	cmd.Flags().Int("limit", 0, "max notes per run (0 = no limit)")
	cmd.Flags().String("after", "", "full-sync only notes created after this date (YYYY-MM-DD; implies --full)")
	cmd.Flags().Bool("full", false, "ignore stored cursor and re-fetch every note (repairs existing rows in place)")
	return addManualSyncCacheFlags(cmd)
}

func (a *storeAPIAdapter) syncGranola(cmd *cobra.Command, args []string) error {
	cfg := invocationFromCommand(cmd).cfg
	ctx := cmd.Context()
	sources, err := granolaSources(cfg).selected(args)
	if err != nil {
		return err
	}

	opts, err := manualMeetingOptions(cmd)
	if err != nil {
		return err
	}
	for _, src := range sources {
		if _, err := src.EffectiveAccountEmail(); err != nil {
			return err
		}
		if src.APIKey == "" {
			return fmt.Errorf("[[granola]] entry %q has no api_key", src.Identifier)
		}
	}
	for _, src := range sources {
		opts.Identifier = src.Identifier
		opts.AccountEmail, _ = src.EffectiveAccountEmail()
		if err := writeMeetingSyncStart(cmd, "Granola", src.Identifier); err != nil {
			return err
		}
		sum, err := opts.Granola(ctx, a.store, newGranolaClient(granola.DefaultBaseURL, src.APIKey))
		if ctx.Err() != nil {
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), "\nInterrupted — re-run sync-granola to resume.")
			err = ctx.Err()
		}
		if err != nil {
			return fmt.Errorf("granola sync %s failed: %w", src.Identifier, err)
		}

		_, _ = fmt.Fprintln(cmd.OutOrStdout())
		_, _ = fmt.Fprintln(cmd.OutOrStdout(), "Granola sync complete!")
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  Duration:        %s\n", sum.Duration.Round(time.Second))
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  Notes processed: %d\n", sum.NotesProcessed)
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  Notes added:     %d\n", sum.NotesAdded)
		if sum.Errors > 0 {
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  Errors:          %d\n", sum.Errors)
		}
	}

	return nil
}

// runConfiguredGranolaSync is the daemon-scheduler entry point for one
// [[granola]] source.
func runConfiguredGranolaSync(ctx context.Context, st *store.Store, src config.GranolaSource) error {
	// Generic scheduler jobs and mutating daemon requests share the operation
	// gate, so a registered source cannot be removed between this precheck and
	// the importer's existing-source GetOrCreateSource call.
	notRegistered := fmt.Errorf("granola source %q is not registered; run msgvault add-granola %s",
		src.Identifier, src.Identifier)
	registered, err := requireRegisteredMeetingSource(ctx, st, granola.SourceType, src.Identifier, notRegistered)
	if err != nil {
		return recordSyncAttempt(ctx, granola.SourceType, src.Identifier, err)
	}
	if registered.MergedIntoSourceID != 0 {
		return nil
	}
	if src.APIKey == "" {
		return recordSyncAttempt(ctx, granola.SourceType, src.Identifier, fmt.Errorf("granola source %q has no api_key", src.Identifier))
	}
	accountEmail, err := src.EffectiveAccountEmail()
	if err != nil {
		return recordSyncAttempt(ctx, granola.SourceType, src.Identifier, err)
	}
	opts := meetingsync.Options{Identifier: src.Identifier, AccountEmail: accountEmail, Location: dayLocation(invocationFromContext(ctx))}
	sum, err := opts.Granola(ctx, st, newGranolaClient(granola.DefaultBaseURL, src.APIKey))
	var writes int64
	if sum != nil {
		writes = sum.NotesAdded + sum.NotesUpdated
	}
	run := meetingSyncRun{provider: "granola", identifier: src.Identifier, writes: writes, err: err}
	_ = recordSyncAttempt(ctx, granola.SourceType, src.Identifier, err)
	return run.finishScheduled(ctx, "granola:"+src.Identifier,
		rebuildGranolaCacheAfterScheduledSync)
}

func init() {
	rootCmd.AddCommand(newAddGranolaCmd(), newSyncGranolaCmd())
}
