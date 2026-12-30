package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/callsync"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/twilio"
)

var (
	newTwilioClient                      = twilio.NewClient
	rebuildTwilioCacheAfterScheduledSync = rebuildCacheAfterScheduledSync
)

func newTwilioSourceClient(source config.TwilioSource) (*twilio.Client, error) {
	return newTwilioClient(twilio.Options{
		AccountSID: source.AccountSID, APIKeySID: source.APIKeySID,
		APIKeySecret: source.APIKeySecret, AuthToken: source.AuthToken,
		Region: source.Region, IntelligenceServiceSID: source.IntelligenceServiceSID,
	})
}

const twilioConfigHint = `Add to your config.toml:

  [[twilio]]
  identifier = "twilio-personal"      # stable label for this identity
  account_email = "you@example.com"   # primary identity for relationships
  account_sid = "AC..."               # explicit account or subaccount
  api_key_sid = "SK..."               # region-specific key
  api_key_secret = "..."
  # auth_token = "..."                # alternative to API key credentials
  region = "us1"                      # ie1 and au1 are also supported
  enabled = true
  # schedule = "15 */6 * * *"         # optional daemon schedule`

func twilioSources(cfg *config.Config) meetingSources[config.TwilioSource] {
	sources := meetingSources[config.TwilioSource]{table: "twilio", hint: twilioConfigHint}
	if cfg != nil {
		sources.configured, sources.lookup = cfg.Twilio, cfg.GetTwilioSource
		sources.identifier = func(s config.TwilioSource) string { return s.Identifier }
	}
	return sources
}

func runTwilioProbe(ctx context.Context, out io.Writer, client *twilio.Client) error {
	recordings, _, err := client.ListRecordingsPage(ctx, time.Time{}, 1, "")
	if err != nil {
		return fmt.Errorf("probe Twilio recording access: %w", err)
	}
	_, _ = fmt.Fprintln(out, "Twilio recording probe succeeded.")
	_, _ = fmt.Fprintf(out, "  Recordings on first page (sample): %d\n", len(recordings))
	_, _ = fmt.Fprintln(out, "  Transcript products and audio retrieval: checked during sync")
	return nil
}

var addTwilioCmd = &cobra.Command{
	Use:   "add-twilio [identifier]",
	Short: "Register and validate a Twilio call source",
	Args:  cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		state := invocationFromCommand(cmd)
		if state == nil || state.cfg == nil {
			return errors.New("configuration is unavailable")
		}
		cfg := state.cfg
		if !isDaemonCLISubprocess() {
			return runDaemonCLICommandHTTPFromCobra(cmd, args)
		}
		source, err := twilioSources(cfg).one(args)
		if err != nil {
			return err
		}
		client, err := newTwilioSourceClient(*source)
		if err != nil {
			return err
		}
		if err := runTwilioProbe(cmd.Context(), cmd.OutOrStdout(), client); err != nil {
			return err
		}
		st, cleanup, err := openWritableStoreAndInitForIngestInvocation(cmd.Context(), state)
		if err != nil {
			return err
		}
		defer cleanup()
		if _, err := registerMeetingSource(cmd.OutOrStdout(), st, sourceTypeTwilio,
			source.Identifier, source.AccountEmail); err != nil {
			return err
		}
		if err := runPostSourceCreateMigrationsForInvocation(cmd.Context(), st, state); err != nil {
			return fmt.Errorf("post-source-create migrations: %w", err)
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "\nTwilio source %s registered.\n", source.Identifier)
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Run: msgvault sync-twilio %s\n", source.Identifier)
		return nil
	},
}

func newSyncTwilioCmd(flags *callSyncFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "sync-twilio [identifier]",
		PreRunE: refuseBlankFlags("after"),
		Short:   "Sync Twilio calls and recordings",
		Long: `Archive existing Twilio calls, recording audio, and retained transcripts as meetings.
With no identifier, sync every configured [[twilio]] source. --limit bounds call
processing, and a limited run that stops early prints the command that resumes
it. --after uses a UTC date and implies --full. --probe reports sample counts without printing call evidence.
Recordings are stored as WAV with a 1 GiB default cap per recording. Configure
max_media_mb to change the cap. Oversized recordings are skipped; raise the cap
and run --full to retry them.
This command does not place calls or enable paid processing.`,
		Args: cobra.MaximumNArgs(1),
		RunE: runDaemonCLICommandHTTPFromCobra,
	}

	cmd.Flags().IntVar(&flags.limit, "limit", 0,
		"max calls processed per run (0 = unlimited)")
	cmd.Flags().StringVar(&flags.after, "after", "",
		"UTC creation lower bound (YYYY-MM-DD; implies --full)")
	cmd.Flags().BoolVar(&flags.full, "full", false,
		"recheck known calls and unavailable artifacts")
	cmd.Flags().BoolVar(&flags.probe, "probe", false,
		"validate capabilities and result shape without printing meeting content")

	return addManualSyncCacheFlags(cmd)
}

func twilioCallSource(source config.TwilioSource) callsync.Source {
	return callsync.Source{
		Type: twilio.SourceType, Label: "Twilio",
		Options: callsync.Options{Identifier: source.Identifier, AccountEmail: source.AccountEmail, MediaPolicy: source.MediaPolicy()},
		Open: func(st *store.Store) (callsync.Importer, error) {
			client, err := newTwilioSourceClient(source)
			if err != nil {
				return nil, err
			}
			return twilio.NewImporter(st, client), nil
		},
	}
}

func runConfiguredTwilioSync(ctx context.Context, st *store.Store, source config.TwilioSource) error {
	return runScheduledCallSync(ctx, st, twilioCallSource(source), rebuildTwilioCacheAfterScheduledSync)
}

func init() {
	rootCmd.AddCommand(addTwilioCmd, newSyncTwilioCmd(&callSyncFlags{}))
}
