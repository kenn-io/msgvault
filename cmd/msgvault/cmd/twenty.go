package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/twenty"
)

var (
	newTwentyClient                      = func(baseURL, key string) (twenty.Source, error) { return twenty.NewClient(baseURL, key) }
	rebuildTwentyCacheAfterScheduledSync = rebuildCacheAfterScheduledSync
)

const twentyConfigHint = `Add to your daemon's config.toml:

  [[twenty]]
  identifier = "work"
  account_email = "you@example.com"
  base_url = "https://api.twenty.com" # Cloud API; self-hosted: instance origin
  api_key = "YOUR_READ_ONLY_API_KEY"
  enabled = true
  # schedule = "15 */6 * * *"`

func twentySources(cfg *config.Config) meetingSources[config.TwentySource] {
	sources := meetingSources[config.TwentySource]{table: "twenty", hint: twentyConfigHint}
	if cfg != nil {
		sources.configured, sources.lookup = cfg.Twenty, cfg.GetTwentySource
		sources.identifier = func(s config.TwentySource) string { return s.Identifier }
	}
	return sources
}

func runTwentyProbe(ctx context.Context, out io.Writer, client twenty.Source) error {
	if err := client.Probe(ctx); err != nil {
		return fmt.Errorf("probe Twenty access: %w", err)
	}
	_, _ = fmt.Fprintln(out, "Twenty probe succeeded.\n  Recording, calendar and participant access: available")
	return nil
}

func newAddTwentyCmd() *cobra.Command {
	return &cobra.Command{
		Use: "add-twenty [identifier]", Short: "Register and validate a Twenty Call Recorder source", Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			request := sourceRequestFrom(cmd)
			if request == nil {
				return runDaemonCLICommandHTTPFromCobra(cmd, args)
			}
			source, err := twentySources(request.cfg).one(args)
			if err != nil {
				return err
			}
			email, err := source.EffectiveAccountEmail()
			if err != nil {
				return err
			}
			client, err := newTwentyClient(source.BaseURL, source.APIKey)
			if err != nil {
				return err
			}
			if err := runTwentyProbe(cmd.Context(), cmd.OutOrStdout(), client); err != nil {
				return err
			}
			env, cleanup, err := request.open(cmd.Context())
			if err != nil {
				return err
			}
			defer cleanup()
			if _, err := registerMeetingSource(cmd.OutOrStdout(), env.Store, sourceTypeTwenty, source.Identifier, email); err != nil {
				return err
			}
			if err := env.Migrate(cmd.Context()); err != nil {
				return fmt.Errorf("post-source-create migrations: %w", err)
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "\nTwenty source %s registered.\nRun: msgvault sync-twenty %s\n", source.Identifier, source.Identifier)
			return nil
		},
	}
}

func newSyncTwentyCmd() *cobra.Command {
	var limit int
	var afterDate string
	var full, probe bool
	cmd := &cobra.Command{
		Use: "sync-twenty [identifier]", PreRunE: refuseBlankFlags("after"), Short: "Sync Twenty Call Recorder meetings",
		Long: `Sync summaries and diarized transcripts from Twenty's read-only API.

Each run reads recordings updated since the last successful run. --full
rescans every recording, which also picks up later attendee edits; when
--limit stops a full rescan, later runs continue it until it completes. --after
filters meeting dates locally. --limit caps eligible meetings and reports
incomplete scans. --probe validates access without archive writes.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			request := sourceRequestFrom(cmd)
			if request == nil {
				return runDaemonCLICommandHTTPFromCobra(cmd, args)
			}
			configured := twentySources(request.cfg)
			var sources []config.TwentySource
			var err error
			if probe {
				// The probe reads one source, so it needs one named or configured.
				var source *config.TwentySource
				if source, err = configured.one(args); err == nil {
					sources = []config.TwentySource{*source}
				}
			} else {
				sources, err = configured.selected(args)
			}
			if err != nil {
				return err
			}
			if limit < 0 {
				return usageErr(cmd, errors.New("--limit must be nonnegative"))
			}
			var after time.Time
			if afterDate != "" {
				after, err = time.Parse(time.DateOnly, afterDate)
				if err != nil {
					return usageErr(cmd, errors.New("invalid --after (expected YYYY-MM-DD)"))
				}
			}
			ctx, out := cmd.Context(), cmd.OutOrStdout()
			if probe {
				source := sources[0]
				_, err := source.EffectiveAccountEmail()
				var client twenty.Source
				if err == nil {
					client, err = newTwentyClient(source.BaseURL, source.APIKey)
				}
				if err == nil {
					err = runTwentyProbe(ctx, out, client)
				}
				if err != nil {
					return fmt.Errorf("twenty source %q: %w", source.Identifier, err)
				}
				return nil
			}
			env, cleanup, err := request.open(ctx)
			if err != nil {
				return err
			}
			defer cleanup()
			var errs []error
			for _, source := range sources {
				if err := ctx.Err(); err != nil {
					errs = append(errs, err)
					break
				}
				started := false
				summary, err := env.Twenty(ctx, source, twenty.ImportOptions{
					Full: full, Limit: limit, StartedAfter: after,
					Progress: func(line string) { _, _ = fmt.Fprintln(out, "  "+line) },
				}, newTwentyClient, func() {
					started = true
					_, _ = fmt.Fprintf(out, "Syncing Twenty meetings for %s\n", source.Identifier)
				})
				// A source that fails does not stop later ones.
				switch {
				case err == nil:
					writeTwentySummary(out, summary)
				case started:
					errs = append(errs, meetingSyncRun{provider: "twenty", identifier: source.Identifier, err: err}.finish(nil))
				default:
					errs = append(errs, fmt.Errorf("twenty source %q: %w", source.Identifier, err))
				}
			}
			return errors.Join(errs...)
		},
	}
	cmd.Flags().IntVar(&limit, "limit", 0, "max eligible meetings processed (0 = unlimited)")
	cmd.Flags().StringVar(&afterDate, "after", "", "local meeting-date lower bound (YYYY-MM-DD, UTC)")
	cmd.Flags().BoolVar(&full, "full", false, "rescan every recording and refresh archive projections and attribution")
	cmd.Flags().BoolVar(&probe, "probe", false, "validate read access without printing content or writing the archive")
	return addManualSyncCacheFlags(cmd)
}

func writeTwentySummary(out io.Writer, summary *twenty.ImportSummary) {
	_, _ = fmt.Fprintf(out, "\nTwenty sync complete!\n  Meetings processed: %d\n  Meetings added: %d\n  Meetings updated: %d\n  Empty: %d\n", summary.MeetingsProcessed, summary.MeetingsAdded, summary.MeetingsUpdated, summary.SkippedEmpty)
	if summary.SkippedInvalid > 0 {
		_, _ = fmt.Fprintf(out, "  Skipped (invalid evidence): %d\n", summary.SkippedInvalid)
	}
	switch {
	case summary.PartialCoverage && summary.FullRescan:
		_, _ = fmt.Fprintln(out, "  Coverage: partial (limit stopped the full rescan; the next run continues it)")
	case summary.PartialCoverage:
		_, _ = fmt.Fprintln(out, "  Coverage: partial (limit stopped catalog scan)")
	}
}

func runConfiguredTwentySync(ctx context.Context, st *store.Store, source config.TwentySource) error {
	notRegistered := fmt.Errorf("twenty source %q is not registered; run msgvault add-twenty %s first", source.Identifier, source.Identifier)
	registered, err := requireRegisteredMeetingSource(ctx, st, twenty.SourceType, source.Identifier, notRegistered)
	if err != nil {
		return recordSyncAttempt(ctx, twenty.SourceType, source.Identifier, err)
	}
	if registered.MergedIntoSourceID != 0 {
		return nil
	}
	env, err := sourceEnv(ctx, st)
	if err != nil {
		return err
	}
	started := false
	summary, err := env.Twenty(ctx, source, twenty.ImportOptions{}, newTwentyClient, func() { started = true })
	if !started {
		return err
	}
	run := meetingSyncRun{provider: "twenty", identifier: source.Identifier, err: err}
	if summary != nil {
		run.writes = summary.MeetingsAdded + summary.MeetingsUpdated
	}
	return run.finishScheduled(ctx, "twenty:"+source.Identifier, rebuildTwentyCacheAfterScheduledSync)
}

func init() { rootCmd.AddCommand(newAddTwentyCmd(), newSyncTwentyCmd()) }
