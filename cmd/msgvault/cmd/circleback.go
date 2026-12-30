package cmd

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/circleback"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/meetingsync"
	"go.kenn.io/msgvault/internal/store"
)

const circlebackConfigHint = `Add to your config.toml:

  [[circleback]]
  identifier = "you@example.com"   # label for this account
  account_email = "you@example.com" # primary identity for organizer attribution
  enabled = true
  # schedule = "30 */6 * * *"      # optional daemon schedule

Then run 'msgvault add-circleback <identifier>' to authorize via browser`

func circlebackSources(cfg *config.Config) meetingSources[config.CirclebackSource] {
	sources := meetingSources[config.CirclebackSource]{
		table: "circleback", hint: circlebackConfigHint,
	}
	if cfg != nil {
		sources.configured, sources.lookup = cfg.Circleback, cfg.GetCirclebackSource
		sources.identifier = func(s config.CirclebackSource) string { return s.Identifier }
	}
	return sources
}

func circlebackManager(src *config.CirclebackSource, state *invocation) *circleback.Manager {
	state = invocationState(context.Background(), state)
	if state == nil || state.cfg == nil {
		return circleback.NewManager(src.Endpoint, "", nil)
	}
	return circleback.NewManager(src.Endpoint, state.cfg.TokensDir(), state.logger)
}

func newAddCirclebackCmd() *cobra.Command {
	cmd := newAddCirclebackLocalCmd()
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if !isDaemonCLISubprocess() {
			if err := preflightAddCirclebackAuthorize(cmd, args); err != nil {
				return err
			}
			return runDaemonCLICommandHTTPFromCobra(cmd, args)
		}
		return runAddCirclebackLocal(cmd, args)
	}
	return cmd
}

// preflightAddCirclebackAuthorize runs the browser OAuth flow in this
// process before proxying, so the daemon subprocess never opens a browser or
// waits on human consent while holding the operation gate (add-teams
// pattern).
func preflightAddCirclebackAuthorize(cmd *cobra.Command, args []string) error {
	state := invocationFromCommand(cmd)
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	if err := validateAddCirclebackOAuthRouting(state); err != nil {
		return err
	}
	src, err := circlebackSources(state.cfg).one(args)
	if err != nil {
		return err
	}
	if _, err := src.EffectiveAccountEmail(); err != nil {
		return err
	}
	fmt.Printf("Authorizing %s with Circleback...\n", src.Identifier)
	if err := circlebackManager(src, state).Authorize(cmd.Context(), src.Identifier); err != nil {
		return fmt.Errorf("authorize Circleback: %w", err)
	}
	if err := cmd.Flags().Set(oauthPreflightedFlag, "true"); err != nil {
		return fmt.Errorf("set --%s after authorization: %w", oauthPreflightedFlag, err)
	}
	return nil
}

func validateAddCirclebackOAuthRouting(state *invocation) error {
	if !IsRemoteMode(state) {
		return nil
	}
	return errors.New("add-circleback cannot run through a configured remote: the localhost OAuth callback would run on the daemon host; run msgvault add-circleback on the daemon host, or use --local to authorize a local account")
}

func newAddCirclebackLocalCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "add-circleback [identifier]",
		Short: "Authorize a Circleback account (browser OAuth)",
		Long: `Authorize a configured Circleback account using OAuth.

This opens a browser for Circleback authorization (their MCP server uses
OAuth with dynamic client registration), then stores the token for meeting
ingestion.

Examples:
  msgvault add-circleback
  msgvault add-circleback you@example.com`,
		Args: cobra.MaximumNArgs(1),
		RunE: runAddCirclebackLocal,
	}
	registerOAuthPreflightedFlag(cmd)
	return cmd
}

func runAddCirclebackLocal(cmd *cobra.Command, args []string) error {
	state := invocationFromCommand(cmd)
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	cfg := state.cfg
	src, err := circlebackSources(cfg).one(args)
	if err != nil {
		return err
	}
	accountEmail, err := src.EffectiveAccountEmail()
	if err != nil {
		return err
	}

	preflighted, err := oauthPreflighted(cmd)
	if err != nil {
		return err
	}
	if !preflighted {
		fmt.Printf("Authorizing %s with Circleback...\n", src.Identifier)
		if err := circlebackManager(src, state).Authorize(cmd.Context(), src.Identifier); err != nil {
			return fmt.Errorf("authorize Circleback: %w", err)
		}
	}

	s, cleanup, err := openWritableStoreAndInitForIngestInvocation(cmd.Context(), state)
	if err != nil {
		return err
	}
	defer cleanup()

	if _, err := registerMeetingSource(
		cmd.Context(), cmd.OutOrStdout(), s, sourceTypeCircleback, src.Identifier, accountEmail,
	); err != nil {
		return err
	}
	if err := runPostSourceCreateMigrationsForInvocation(cmd.Context(), s, state); err != nil {
		return fmt.Errorf("post-source-create migrations: %w", err)
	}

	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "\nCircleback account authorized successfully!\n")
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  Identifier: %s\n\n", src.Identifier)
	_, _ = fmt.Fprintln(cmd.OutOrStdout(), "You can now run:")
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "  msgvault sync-circleback %s\n", src.Identifier)
	return nil
}

func newSyncCirclebackCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "sync-circleback [identifier]",
		PreRunE: refuseBlankFlags("after"),
		Short:   "Sync Circleback meetings, notes, and transcripts",
		Long: `Sync meetings, notes, action items, and transcripts from Circleback.

Incremental by default: each run searches from 48 hours before the last
successful run's newest meeting, so late edits are picked up; re-fetched
meetings are upserted in place. With no identifier, every configured
[[circleback]] source is synced.

Use --full to re-fetch everything; --after bounds a full sync. --probe
prints the server's tool inventory and a sample search result instead of
syncing (for diagnosing schema drift). --limit caps newly searched meetings;
due transcript maintenance items are additional work outside that cap.
Limited runs do not save search traversal position, so repeated limited runs
may revisit the same meetings; an unlimited run is required to complete sync.

Examples:
  msgvault sync-circleback
  msgvault sync-circleback you@example.com --limit 5
  msgvault sync-circleback --full --after 2024-01-01
  msgvault sync-circleback --probe`,
		Args: cobra.MaximumNArgs(1),
		RunE: runDaemonCLICommandHTTPFromCobra,
	}

	cmd.Flags().Int("limit", 0,
		"max newly searched meetings per partial run; maintenance items are additional; an unlimited run is required to complete sync (0 = unlimited)")
	cmd.Flags().String("after", "", "full-sync only meetings after this date (YYYY-MM-DD; implies --full)")
	cmd.Flags().Bool("full", false, "ignore the stored creation watermark and re-fetch every meeting (repairs existing rows in place)")
	cmd.Flags().Bool("probe", false, "print the MCP tool inventory and a sample result instead of syncing")
	return addManualSyncCacheFlags(cmd)
}

func (a *storeAPIAdapter) syncCircleback(cmd *cobra.Command, args []string) error {
	state := invocationFromCommand(cmd)
	cfg := state.cfg
	ctx := cmd.Context()
	sources, err := circlebackSources(cfg).selected(args)
	if err != nil {
		return err
	}
	opts, err := manualMeetingOptions(cmd)
	if err != nil {
		return err
	}
	if probe, _ := cmd.Flags().GetBool("probe"); probe {
		return probeCircleback(cmd, &sources[0])
	}
	for _, src := range sources {
		opts.Identifier = src.Identifier
		opts.AccountEmail, err = src.EffectiveAccountEmail()
		var sum *circleback.ImportSummary
		if err == nil && ctx.Err() == nil {
			if err := writeMeetingSyncStart(cmd, "Circleback", src.Identifier); err != nil {
				return err
			}
			sum, err = opts.Circleback(ctx, a.store, circlebackManager(&src, state))
			if ctx.Err() != nil || errors.Is(err, context.Canceled) {
				_, _ = fmt.Fprintln(cmd.OutOrStdout(), "\nInterrupted — re-run sync-circleback to resume.")
			}
		}
		run := meetingSyncRun{provider: "circleback", identifier: src.Identifier, err: err, canceled: circlebackCanceled(ctx, err)}
		if err := run.finish(nil); err != nil {
			return err
		}
		writeCirclebackSummary(cmd.OutOrStdout(), sum)
	}
	return ctx.Err()
}

// circlebackCanceled reports cancellation from the run's context or from an
// import error that wraps context.Canceled.
func circlebackCanceled(ctx context.Context, importErr error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if errors.Is(importErr, context.Canceled) {
		return context.Canceled
	}
	return nil
}

func writeCirclebackSummary(out io.Writer, sum *circleback.ImportSummary) {
	_, _ = fmt.Fprintln(out)
	_, _ = fmt.Fprintln(out, "Circleback sync complete!")
	_, _ = fmt.Fprintf(out, "  Duration:           %s\n", sum.Duration.Round(time.Second))
	_, _ = fmt.Fprintf(out, "  Meetings processed: %d\n", sum.MeetingsProcessed)
	_, _ = fmt.Fprintf(out, "  Meetings added:     %d\n", sum.MeetingsAdded)
	if sum.MaintenanceRetries > 0 {
		_, _ = fmt.Fprintf(out, "  Maintenance items: %d (outside --limit; includes terminal expiry)\n", sum.MaintenanceRetries)
	}
	if sum.Errors > 0 {
		_, _ = fmt.Fprintf(out, "  Errors:             %d\n", sum.Errors)
	}
}

// probeCircleback prints the MCP tool inventory and one raw SearchMeetings
// result so field-name drift can be diagnosed without touching the archive.
func probeCircleback(cmd *cobra.Command, src *config.CirclebackSource) error {
	mgr := circlebackManager(src, invocationFromCommand(cmd))
	session, err := circleback.Connect(cmd.Context(), mgr.Endpoint(), mgr.Handler(src.Identifier))
	if err != nil {
		return err
	}
	defer func() { _ = session.Close() }()
	return runCirclebackProbe(cmd.Context(), cmd.OutOrStdout(), session)
}

type circlebackProbeSession interface {
	ToolInventory(ctx context.Context) ([]circleback.ToolInfo, error)
	CallToolJSON(ctx context.Context, name string, args map[string]any) (jsontext.Value, error)
}

// runCirclebackProbe prints the provider contract before making one read-only
// first-page search call. Keeping the connected session behind this seam makes
// the probe behavior testable without OAuth or network access.
func runCirclebackProbe(ctx context.Context, out io.Writer, session circlebackProbeSession) error {
	tools, err := session.ToolInventory(ctx)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintln(out, "Tools:")
	for _, tool := range tools {
		schema, err := json.Marshal(tool.InputSchema, jsontext.WithIndent("  "), json.Deterministic(true))
		if err != nil {
			return fmt.Errorf("format input schema for Circleback tool %s: %w", tool.Name, err)
		}
		indentedSchema := "      " + strings.ReplaceAll(string(schema), "\n", "\n      ")
		_, _ = fmt.Fprintf(out, "  %s\n    Description: %s\n    Input schema:\n%s\n",
			tool.Name, tool.Description, indentedSchema)
	}

	raw, err := session.CallToolJSON(ctx, "SearchMeetings", map[string]any{
		"intent":    "Inspecting Circleback meetings for msgvault archival.",
		"pageIndex": 0,
	})
	if err != nil {
		return fmt.Errorf("sample SearchMeetings call: %w", err)
	}
	_, _ = fmt.Fprintln(out, "\nSample SearchMeetings result:")
	_, _ = fmt.Fprintln(out, string(raw))
	return nil
}

// runConfiguredCirclebackSync is the daemon-scheduler entry point for one
// [[circleback]] source.
func runConfiguredCirclebackSync(ctx context.Context, st *store.Store, src config.CirclebackSource) error {
	state := invocationFromContext(ctx)
	if state == nil || state.cfg == nil {
		return recordSyncAttempt(ctx, circleback.SourceType, src.Identifier, errors.New("configuration is unavailable"))
	}
	notRegistered := fmt.Errorf(
		"circleback source %q is not registered; run msgvault add-circleback %s first",
		src.Identifier, src.Identifier)
	registered, err := requireRegisteredMeetingSource(ctx, st, circleback.SourceType, src.Identifier, notRegistered)
	if err != nil {
		return recordSyncAttempt(ctx, circleback.SourceType, src.Identifier, err)
	}
	if registered.MergedIntoSourceID != 0 {
		return nil
	}
	accountEmail, err := src.EffectiveAccountEmail()
	if err != nil {
		return recordSyncAttempt(ctx, circleback.SourceType, src.Identifier, err)
	}
	opts := meetingsync.Options{Identifier: src.Identifier, AccountEmail: accountEmail, Location: dayLocation(state)}
	sum, err := opts.Circleback(ctx, st, circlebackManager(&src, state))
	if sum == nil && err != nil {
		return recordSyncAttempt(ctx, circleback.SourceType, src.Identifier, err)
	}
	var writes int64
	if sum != nil {
		writes = sum.MeetingsAdded + sum.MeetingsUpdated
	}
	run := meetingSyncRun{
		provider: "circleback", identifier: src.Identifier, writes: writes,
		err: err, canceled: circlebackCanceled(ctx, err),
	}
	_ = recordSyncAttempt(ctx, circleback.SourceType, src.Identifier, errors.Join(run.err, run.canceled))
	return run.finishScheduled(ctx, "circleback:"+src.Identifier, rebuildCacheAfterScheduledSync)
}

func init() {
	rootCmd.AddCommand(newAddCirclebackCmd(), newSyncCirclebackCmd())
}
