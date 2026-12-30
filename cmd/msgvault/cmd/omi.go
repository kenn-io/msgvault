package cmd

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/meetingsync"
	"go.kenn.io/msgvault/internal/omi"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store"
)

var (
	newOmiClient                      = omi.NewPacedClient
	rebuildOmiCacheAfterScheduledSync = rebuildCacheAfterScheduledSync
)

// omiPaceDir holds request pacing shared by manual and scheduled runs.
func omiPaceDir(cfg *config.Config) string {
	if cfg.Data.DataDir == "" {
		return ""
	}
	return filepath.Join(cfg.Data.DataDir, "omi")
}

const omiConfigHint = `Add to your config.toml:

  [[omi]]
  identifier = "you@example.com"   # label for this account
  account_email = "you@example.com" # primary archive identity
  api_key = "omi_dev_..."              # Developer API key with conversations:read
  # base_url = "http://localhost:8000" # self-hosted backend root
  enabled = true
  # schedule = "0 */6 * * *"       # optional daemon schedule`

const omiPassRuntime = 5 * time.Minute

func omiSources(cfg *config.Config) meetingSources[config.OmiSource] {
	m := meetingSources[config.OmiSource]{table: "omi", hint: omiConfigHint, identifier: func(s config.OmiSource) string { return s.Identifier }}
	if cfg != nil {
		m.configured, m.lookup = cfg.Omi, cfg.GetOmiSource
	}
	return m
}

func resolveOmiSource(args []string, cfg *config.Config) (*config.OmiSource, error) {
	return omiSources(cfg).one(args)
}

func newAddOmiCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "add-omi [identifier]",
		Short: "Register an Omi account and validate its API key",
		Long: `Register a configured Omi account as a msgvault source.

Reads the API key from the matching [[omi]] entry in config.toml and
validates conversation and transcript access with a live API call. Create a
Developer API key with conversations:read in Omi Settings > Developer.
Set base_url to your backend root for a self-hosted instance.

Examples:
  msgvault add-omi
  msgvault add-omi you@example.com`,
		Args: cobra.MaximumNArgs(1),
		RunE: runDaemonCLICommandHTTPFromCobra,
	}
}

func (a *storeAPIAdapter) addOmi(cmd *cobra.Command, args []string) error {
	cfg := invocationFromCommand(cmd).cfg
	src, err := resolveOmiSource(args, cfg)
	if err != nil {
		return err
	}
	accountEmail, err := src.EffectiveAccountEmail()
	if err != nil {
		return err
	}
	if src.APIKey == "" {
		return fmt.Errorf("[[omi]] entry %q has no api_key\n\n%s", src.Identifier, omiConfigHint)
	}

	// Probe conversation access with transcript inclusion.
	client := newOmiClient(src.BaseURL, src.APIKey, omiPaceDir(cfg))
	ctx, cancel := context.WithTimeout(cmd.Context(), omiPassRuntime)
	defer cancel()
	if _, err := client.ListConversations(ctx, omi.ListParams{Limit: 1}); err != nil {
		return fmt.Errorf("validate Omi API key: %w", err)
	}

	if err := a.registerMeeting(ctx, cmd, omi.SourceType, src.Identifier, accountEmail); err != nil {
		return err
	}

	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "\nOmi account registered successfully!\n")
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  Identifier: %s\n\n", src.Identifier)
	_, _ = fmt.Fprintln(cmd.OutOrStdout(), "You can now run:")
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  msgvault sync-omi %s\n", src.Identifier)
	return nil
}

func newSyncOmiCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "sync-omi [identifier]",
		PreRunE: refuseBlankFlags("after"),
		Short:   "Sync Omi meeting conversations and transcripts",
		Long: `Sync meeting conversations and transcripts from Omi.

Each source gets a resumable pass of up to five minutes. Run the same
command again to continue its saved creation-date window. The first scan reads accessible
completed conversations. Later runs read
conversations created since the last complete sync, reaching back 48 hours to
pick up late processing and recent edits, and skip unchanged archive writes.
With no identifier, every configured [[omi]] source is synced.

Use --full to rescan history, picking up edits to older conversations and
rewriting derived projections; --after bounds a full sync to conversations
created after the given date. Re-fetched conversations are upserted in place,
so --full repairs existing rows without duplicates.

Examples:
  msgvault sync-omi
  msgvault sync-omi you@example.com --limit 5
  msgvault sync-omi --full --after 2024-01-01`,
		Args: cobra.MaximumNArgs(1),
		RunE: runDaemonCLICommandHTTPFromCobra,
	}

	cmd.Flags().Int("limit", 0, "max conversations per run (0 = no limit)")
	cmd.Flags().String("after", "", "full-sync only conversations created after this date (YYYY-MM-DD; implies --full)")
	cmd.Flags().Bool("full", false, "rewrite every conversation projection (repairs existing rows in place)")
	return addManualSyncCacheFlags(cmd)
}

func (a *storeAPIAdapter) syncOmi(cmd *cobra.Command, args []string) error {
	cfg := invocationFromCommand(cmd).cfg
	ctx := cmd.Context()
	sources, err := omiSources(cfg).selected(args)
	if err != nil {
		return err
	}

	if limit, _ := cmd.Flags().GetInt("limit"); limit < 0 {
		return usageErr(cmd, errors.New("--limit cannot be negative"))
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
			return fmt.Errorf("[[omi]] entry %q has no api_key", src.Identifier)
		}
	}
	paused := false
	explicit := cmd.Flags().Changed("full") || cmd.Flags().Changed("limit") || cmd.Flags().Changed("after")
	for _, src := range sources {
		opts.Identifier = src.Identifier
		opts.AccountEmail, _ = src.EffectiveAccountEmail()
		if err := writeMeetingSyncStart(cmd, "Omi", src.Identifier); err != nil {
			return err
		}
		pass, cancel := context.WithTimeoutCause(ctx, omiPassRuntime, jobctx.ErrRunBudgetExceeded)
		sum, err := opts.Omi(pass, a.store, newOmiClient(src.BaseURL, src.APIKey, omiPaceDir(cfg)), explicit)
		cancel()
		if err == nil && sum != nil && sum.PauseReason != nil {
			paused = true
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Omi sync for %s paused. Run the same command again", src.Identifier)
			if sum.CheckpointSaved {
				_, _ = fmt.Fprint(cmd.OutOrStdout(), " to continue the saved scan")
			}
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), ".")
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), sum.PauseReason)
			continue
		}
		if ctx.Err() != nil {
			_, _ = fmt.Fprint(cmd.OutOrStdout(), "\nInterrupted.")
			if sum != nil && sum.CheckpointSaved {
				_, _ = fmt.Fprint(cmd.OutOrStdout(), " Run sync-omi again to resume.")
			}
			_, _ = fmt.Fprintln(cmd.OutOrStdout())
			if err == nil {
				err = ctx.Err()
			}
		}
		if err != nil {
			return fmt.Errorf("omi sync %s failed: %w", src.Identifier, err)
		}

		_, _ = fmt.Fprintln(cmd.OutOrStdout())
		_, _ = fmt.Fprintln(cmd.OutOrStdout(), "Omi sync complete!")
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  Duration:           %s\n", sum.Duration.Round(time.Second))
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  Meetings processed: %d\n", sum.MeetingsProcessed)
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  Meetings added:     %d\n", sum.MeetingsAdded)
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  Meetings updated:   %d\n", sum.MeetingsUpdated)
		if sum.Errors > 0 {
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  Errors:             %d\n", sum.Errors)
		}
	}

	if paused {
		return ErrSyncPaused
	}
	return nil
}

// runConfiguredOmiSync is the daemon-scheduler entry point for one
// [[omi]] source.
func runConfiguredOmiSync(ctx context.Context, st *store.Store, paceDir string, src config.OmiSource) error {
	source, err := st.GetSourceByTypeAndIdentifier(ctx, omi.SourceType, src.Identifier)
	if err != nil && !errors.Is(err, store.ErrSourceNotFound) {
		return recordSyncAttempt(ctx, omi.SourceType, src.Identifier, err)
	}
	if source != nil && source.MergedIntoSourceID != 0 {
		return nil
	}
	if src.APIKey == "" {
		return recordSyncAttempt(ctx, omi.SourceType, src.Identifier, fmt.Errorf("omi source %q has no api_key", src.Identifier))
	}
	accountEmail, err := src.EffectiveAccountEmail()
	if err != nil {
		return recordSyncAttempt(ctx, omi.SourceType, src.Identifier, err)
	}
	opts := meetingsync.Options{Identifier: src.Identifier, AccountEmail: accountEmail, Location: dayLocation(invocationFromContext(ctx))}
	sum, err := opts.Omi(ctx, st, newOmiClient(src.BaseURL, src.APIKey, paceDir), false)
	var writes int64
	if sum != nil {
		writes = sum.MeetingsAdded + sum.MeetingsUpdated
	}
	if sum == nil || sum.PauseReason == nil {
		_ = recordSyncAttempt(context.WithoutCancel(ctx), omi.SourceType, src.Identifier, err)
	}
	err = (meetingSyncRun{provider: "omi", identifier: src.Identifier, writes: writes, err: err}).finishScheduled(ctx, "omi:"+src.Identifier, rebuildOmiCacheAfterScheduledSync)
	if err == nil && sum != nil && sum.PauseReason != nil {
		var cooldown *omi.CooldownError
		if errors.As(sum.PauseReason, &cooldown) || (!jobctx.HasProgress(ctx) && errors.Is(context.Cause(ctx), jobctx.ErrRunBudgetExceeded)) {
			return scheduler.ErrDeferUntilNextTrigger
		}
	}
	return err
}

func init() {
	rootCmd.AddCommand(newAddOmiCmd(), newSyncOmiCmd())
}

// registerScheduledOmiJob uses the same source-to-job mapping as API status.
func registerScheduledOmiJob(sched *scheduler.Scheduler, state *invocation, st *store.Store, source config.OmiSource) error {
	jobName, ok := api.SchedulerJobNameForSource(omi.SourceType, source.Identifier)
	if !ok {
		return fmt.Errorf("no scheduler job mapping for omi source %q", source.Identifier)
	}
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	paceDir := omiPaceDir(state.cfg)
	return sched.AddJob(scheduler.Job{
		Name:        jobName,
		Schedule:    source.Schedule,
		Preemptible: true,
		MaxRuntime:  omiPassRuntime,
		Run: projectionAfterScheduledSource(sched, invocationBoundJobRun(state, func(ctx context.Context) error {
			return runConfiguredOmiSync(ctx, st, paceDir, source)
		})),
	})
}
