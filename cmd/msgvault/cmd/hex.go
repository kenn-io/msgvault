package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/hex"
	"go.kenn.io/msgvault/internal/store"
)

var (
	syncHexLimit int
	syncHexAfter string
	syncHexFull  bool
	syncHexWatch bool
)

var (
	rebuildHexCacheAfterWrite         = rebuildCacheAfterManualSync
	rebuildHexCacheAfterScheduledSync = rebuildCacheAfterScheduledSync
)

const hexConfigHint = `Add to your config.toml:

  [[hex]]
  identifier = "recorder"             # stable label for this Hex installation
  account_email = "you@example.com"   # you, the person who records the meetings
  enabled = true
  # meetings_dir = "/path/to/hex/meetings"  # uses Hex's platform default when omitted
  schedule = "*/30 * * * *"         # daemon schedule, or remote client --watch`

func hexSources(cfg *config.Config) meetingSources[config.HexSource] {
	sources := meetingSources[config.HexSource]{
		table: "hex", hint: hexConfigHint,
	}
	if cfg != nil {
		sources.configured, sources.lookup = cfg.Hex, cfg.GetHexSource
		sources.identifier = func(s config.HexSource) string { return s.Identifier }
	}
	return sources
}

// probeHexMeetings checks existing storage read-only; Hex may not have created it yet.
func probeHexMeetings(ctx context.Context, source config.HexSource) error {
	reader, err := hex.Open(ctx, source.EffectiveMeetingsDir(), source.MeetingsDir != "")
	if err != nil {
		return fmt.Errorf("%w\n\nCheck meetings_dir in the [[hex]] entry. msgvault reads the folder on the "+
			"recorder's host in remote mode, or daemon's host in same-host mode; check that the reader can access the folder", err)
	}
	return reader.Close()
}

var addHexCmd = &cobra.Command{
	Use:   "add-hex [identifier]",
	Short: "Register a local Hex meeting folder",
	Long: `Register a configured Hex meeting folder as a msgvault meeting source.

Reads meetings_dir from the matching [[hex]] entry in config.toml, or Hex's
platform default when omitted. A configured folder must exist. Relative paths
resolve against the config directory. A missing default folder counts as empty
until the first recording. In remote mode the client reads local files
and securely registers the source with the configured daemon. In same-host
mode the daemon reads the files.

Examples:
  msgvault add-hex
  msgvault add-hex mac`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		state := invocationFromCommand(cmd)
		if state == nil || state.cfg == nil {
			return errors.New("configuration is unavailable")
		}
		cfg := state.cfg
		if !isDaemonCLISubprocess() {
			if isRemoteModeFor(state) {
				return runHexClientAdd(cmd, args)
			}
			return runDaemonCLICommandHTTPFromCobra(cmd, args)
		}
		source, err := hexSources(cfg).one(args)
		if err != nil {
			return err
		}
		accountEmail, err := source.EffectiveAccountEmail()
		if err != nil {
			return err
		}
		if err := probeHexMeetings(cmd.Context(), *source); err != nil {
			return err
		}
		st, cleanup, err := openWritableStoreAndInitForIngestInvocation(cmd.Context(), state)
		if err != nil {
			return err
		}
		defer cleanup()
		if _, err := registerMeetingSource(cmd.OutOrStdout(), st, sourceTypeHex,
			source.Identifier, accountEmail); err != nil {
			return err
		}
		if err := runPostSourceCreateMigrationsForInvocation(cmd.Context(), st, state); err != nil {
			return fmt.Errorf("post-source-create migrations: %w", err)
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "\nHex source %s registered.\n", source.Identifier)
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Run: msgvault sync-hex %s\n%s", source.Identifier, hexCaptureNextStep(*source, false))
		return nil
	},
}

var syncHexCmd = &cobra.Command{
	Use:     "sync-hex [identifier]",
	PreRunE: refuseBlankFlags("after"),
	Short:   "Sync meetings from a local Hex folder",
	Long: `Archive stopped Hex meetings: stored notes, transcript, calendar evidence and
explicit participant emails. With no identifier, every configured [[hex]] source is
synced. An explicit meetings_dir must exist. If omitted, a missing default
folder counts as empty.

Every run reads the whole folder read-only and updates meetings that
changed in place. Meetings still recording or processing wait for a later run.
Meetings deleted in Hex stay archived.

Examples:
  msgvault sync-hex
  msgvault sync-hex mac --limit 5
  msgvault sync-hex --after 2026-01-01   # UTC date
  msgvault sync-hex --full`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if syncHexLimit < 0 {
			return usageErr(cmd, errors.New("--limit must be nonnegative"))
		}
		state := invocationFromCommand(cmd)
		if state == nil || state.cfg == nil {
			return errors.New("configuration is unavailable")
		}
		cfg := state.cfg
		if !isDaemonCLISubprocess() {
			if syncHexWatch && !isRemoteModeFor(state) {
				return errors.New("--watch requires a configured remote archive; same-host sync uses the daemon schedule")
			}
			if isRemoteModeFor(state) {
				return runHexClientSync(cmd, args)
			}
			return runDaemonCLICommandHTTPFromCobra(cmd, args)
		}
		return syncRecorderSources(cmd, args, hexSources(cfg), "Hex", "hex", syncHexAfter, func(s config.HexSource) string { return s.Identifier },
			func(ctx context.Context, st *store.Store, source config.HexSource, after time.Time) (*hex.ImportSummary, error) {
				options := hexImportOptions(source)
				options.AttachmentsDir = cfg.AttachmentsDir()
				options.AccountEmail, _ = source.EffectiveAccountEmail()
				options.Full, options.Limit, options.StartedAfter = syncHexFull, syncHexLimit, after
				options.Progress = func(line string) { _, _ = fmt.Fprintln(cmd.OutOrStdout(), "  "+line) }
				summary, err := hex.NewImporter(st).Import(ctx, options)
				writeFailedHexSync(cmd.OutOrStdout(), summary, err)
				return summary, err
			}, func(s *hex.ImportSummary) int64 { return s.MeetingsAdded + s.MeetingsUpdated }, writeHexSummary, rebuildHexCacheAfterWrite)
	},
}

func writeHexSummary(out io.Writer, summary *hex.ImportSummary) {
	writeRecorderSummary(out, "Hex", summary.Duration, summary.MeetingsProcessed, summary.MeetingsAdded, summary.MeetingsUpdated, summary.RecordingsStored, summary.RecordingsSkipped, summary.SkippedInProgress)
	writeHexIssues(out, summary)
}

// logHexIssues reports a scheduled sync's incompletely archived meetings,
// which no terminal shows, with the same limit, reasons and advice as the
// manual summary and no transcript, notes or attendee content.
func logHexIssues(log *slog.Logger, identifier string, summary *hex.ImportSummary) {
	if summary == nil || len(summary.Issues) == 0 {
		return
	}
	var out strings.Builder
	writeHexIssues(&out, summary)
	log.Warn("Hex meetings not archived in full", "source", identifier, "meetings", len(summary.Issues), "details", strings.TrimSpace(out.String()))
}

// writeFailedHexSync shows a failed sync's incompletely archived meetings
// before its error, without the success heading. A failed sync is when they
// matter most, and the summary is never printed for one.
func writeFailedHexSync(out io.Writer, summary *hex.ImportSummary, err error) {
	if err == nil || summary == nil {
		return
	}
	writeHexIssues(out, summary)
}

// maxHexIssueLines keeps a sync over a damaged folder readable.
const maxHexIssueLines = 20

// writeHexIssues names each meeting a sync could not archive in full, by its
// Hex folder and reason, so the user can keep the originals before Hex
// deletes them. It never prints transcript, notes or attendee content.
func writeHexIssues(out io.Writer, summary *hex.ImportSummary) {
	if len(summary.Issues) == 0 {
		if summary.Warnings > 0 {
			_, _ = fmt.Fprintf(out, "  Source warnings: %d\n", summary.Warnings)
		}
		return
	}
	skipped := 0
	for _, issue := range summary.Issues {
		if issue.Problem.Skipped() {
			skipped++
		}
	}
	_, _ = fmt.Fprintf(out, "  Meetings not archived in full: %d\n", len(summary.Issues))
	for i, issue := range summary.Issues {
		if i == maxHexIssueLines {
			_, _ = fmt.Fprintf(out, "    ... and %d more\n", len(summary.Issues)-i)
			break
		}
		_, _ = fmt.Fprintf(out, "    %s: %s\n", strconv.QuoteToGraphic(issue.Meeting), issue.Problem.Describe())
	}
	if skipped > 0 {
		_, _ = fmt.Fprintf(out, "  %d skipped this run; the archive has at most an older copy of each. Keep their Hex folders, or raise Hex's Keep meetings, until a sync captures them.\n", skipped)
	}
}

// hexImportOptions carries a configured source's paths and recording
// settings into an import.
func hexImportOptions(source config.HexSource) hex.ImportOptions {
	return hex.ImportOptions{
		Recordings: source.RecordingsEnabled(), RecordingMaxBytes: source.EffectiveRecordingMaxBytes(),
		Identifier: source.Identifier, AccountEmail: source.AccountEmail,
		MeetingsDir: source.EffectiveMeetingsDir(), RequireMeetingsDir: source.MeetingsDir != "",
	}
}

// runConfiguredHexSync is the daemon-scheduler entry point for one
// [[hex]] source.
func runConfiguredHexSync(ctx context.Context, st *store.Store, source config.HexSource, attachmentsDir string) error {
	return syncConfiguredRecorder(ctx, st, source, "hex", source.Identifier, func() (*hex.ImportSummary, error) {
		options := hexImportOptions(source)
		options.AttachmentsDir = attachmentsDir
		options.AccountEmail, _ = source.EffectiveAccountEmail()
		summary, err := hex.NewImporter(st).Import(ctx, options)
		logHexIssues(slog.Default(), source.Identifier, summary)
		return summary, err
	}, func(s *hex.ImportSummary) int64 { return s.MeetingsAdded + s.MeetingsUpdated }, rebuildHexCacheAfterScheduledSync)
}

func init() {
	syncHexCmd.Flags().IntVar(&syncHexLimit, "limit", 0, "max meetings processed per run (0 = no limit)")
	syncHexCmd.Flags().StringVar(&syncHexAfter, "after", "", "only meetings that start on or after this UTC date (YYYY-MM-DD)")
	syncHexCmd.Flags().BoolVar(&syncHexFull, "full", false, "rewrite every archived meeting, even unchanged ones (refreshes attribution)")
	syncHexCmd.Flags().BoolVar(&syncHexWatch, "watch", false, "keep rescanning enabled remote recorder sources using their schedules")
	addManualSyncCacheFlags(syncHexCmd)
	rootCmd.AddCommand(addHexCmd)
	rootCmd.AddCommand(syncHexCmd)
}

// hexCaptureNextStep tells the user how scheduled capture will run, or which
// [[hex]] settings it still needs. Hex deletes meetings nobody syncs.
func hexCaptureNextStep(source config.HexSource, remote bool) string {
	const expiry = "Hex normally expires unsynced meetings after 24 hours.\n"
	var missing []string
	if !source.Enabled {
		missing = append(missing, "enabled = true")
	}
	if strings.TrimSpace(source.Schedule) == "" {
		missing = append(missing, "a schedule")
	}
	watch := fmt.Sprintf("  msgvault sync-hex %s --watch\n", source.Identifier)
	switch {
	case len(missing) == 0 && remote:
		return "Keep this running on the recorder for scheduled capture:\n" + watch + expiry
	case len(missing) == 0:
		// The daemon reads schedules only at startup.
		return "Keep the daemon running for scheduled capture. If you added or changed this schedule since the daemon started, run msgvault daemon restart. " + expiry
	case remote:
		return "Scheduled capture is off. Add " + strings.Join(missing, " and ") + " to this [[hex]] entry, then keep this running on the recorder:\n" + watch + expiry
	default:
		return "Scheduled capture is off. Add " + strings.Join(missing, " and ") + " to this [[hex]] entry, run msgvault daemon restart, and keep the daemon running. " + expiry
	}
}
