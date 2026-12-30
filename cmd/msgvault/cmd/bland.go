package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/bland"
	"go.kenn.io/msgvault/internal/callsync"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
)

var (
	newBlandClient                      = bland.NewClient
	rebuildBlandCacheAfterScheduledSync = rebuildCacheAfterScheduledSync
)

const blandConfigHint = `Add to config.toml:

  [[bland]]
  identifier = "bland-work"
  account_email = "you@example.com"
  api_key = "your-org-api-key"
  enabled = true
  # schedule = "0 */6 * * *"
  # max_media_mb = 1024`

func blandSources(cfg *config.Config) meetingSources[config.BlandSource] {
	sources := meetingSources[config.BlandSource]{table: "bland", hint: blandConfigHint}
	if cfg != nil {
		sources.configured, sources.lookup = cfg.Bland, cfg.GetBlandSource
		sources.identifier = func(s config.BlandSource) string { return s.Identifier }
	}
	return sources
}

func runBlandProbe(ctx context.Context, out io.Writer, client *bland.Client) error {
	result, err := client.ListCalls(ctx, bland.ListOptions{Limit: 1, Newest: true})
	if err != nil {
		return fmt.Errorf("probe Bland call access: %w", err)
	}
	_, _ = fmt.Fprintf(out, "Bland existing-call access available. Sampled calls: %d\n", len(result.Calls))
	if len(result.Calls) > 0 {
		id := result.Calls[0].ID
		// The importer archives without details or postcall data Bland lacks or
		// refuses, so the probe only notes them.
		if _, err := client.GetCall(ctx, id); !probeNote(out, "Call details", err) {
			return err
		}
		if _, err := client.GetPostCall(ctx, id); !probeNote(out, "Retained postcall history", err) {
			return err
		}
	}
	return nil
}

// probeNote prints what the sampled call's read found and reports whether the
// probe can go on: a missing or refused read is a note, any other error isn't.
func probeNote(out io.Writer, what string, err error) bool {
	httpErr, isHTTP := errors.AsType[*bland.HTTPError](err)
	switch {
	case err == nil:
		_, _ = fmt.Fprintf(out, "%s available.\n", what)
	case errors.Is(err, bland.ErrNotFound):
		_, _ = fmt.Fprintf(out, "%s unavailable for sampled call.\n", what)
	case isHTTP && !httpErr.Retryable():
		_, _ = fmt.Fprintf(out, "%s refused for sampled call (HTTP %d).\n", what, httpErr.StatusCode)
	default:
		return false
	}
	return true
}

// newBlandSourceClient checks one source's API key and builds its client.
func newBlandSourceClient(source config.BlandSource) (*bland.Client, error) {
	if strings.TrimSpace(source.APIKey) == "" {
		return nil, fmt.Errorf("[[bland]] entry %q has no API key\n\n%s", source.Identifier, blandConfigHint)
	}
	client := newBlandClient(bland.DefaultBaseURL, source.APIKey)
	client.EncryptedKey = source.EncryptedKey
	return client, nil
}

var addBlandCmd = &cobra.Command{
	Use:   "add-bland [identifier]",
	Short: "Register and validate a Bland recorded calls source",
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
		source, err := blandSources(cfg).one(args)
		if err != nil {
			return err
		}
		client, err := newBlandSourceClient(*source)
		if err != nil {
			return err
		}
		if err := runBlandProbe(cmd.Context(), cmd.OutOrStdout(), client); err != nil {
			return err
		}
		st, cleanup, err := openWritableStoreAndInitForIngestInvocation(cmd.Context(), state)
		if err != nil {
			return err
		}
		defer cleanup()
		if _, err := registerMeetingSource(cmd.OutOrStdout(), st, bland.SourceType,
			source.Identifier, source.AccountEmail); err != nil {
			return err
		}
		if err := runPostSourceCreateMigrationsForInvocation(cmd.Context(), st, state); err != nil {
			return fmt.Errorf("post-source-create migrations: %w", err)
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "\nBland call source %s registered.\n", source.Identifier)
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Run: msgvault sync-bland %s\n", source.Identifier)
		return nil
	},
}

func newSyncBlandCmd(flags *callSyncFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "sync-bland [identifier]",
		PreRunE: refuseBlankFlags("after"),
		Short:   "Sync Bland recorded calls",
		Long: `Archive Bland calls, their summaries, retained transcripts and recordings as meetings.
With no identifier, sync every configured [[bland]] source. --limit bounds the
calls fetched, and a limited run that stops early prints the command that
resumes it. --after uses a UTC date and implies
--full. --probe reports capabilities without printing call content. This
command does not place calls or request webhooks.
Recordings are stored as MP3 or WAV with a 1 GiB default cap per recording.
Configure max_media_mb to change the cap. Oversized recordings are skipped;
raise the cap and run --full to retry them.`,
		Args: cobra.MaximumNArgs(1),
		RunE: runDaemonCLICommandHTTPFromCobra,
	}

	cmd.Flags().IntVar(&flags.limit, "limit", 0,
		"max calls fetched per run (0 = unlimited)")
	cmd.Flags().StringVar(&flags.after, "after", "",
		"UTC creation lower bound (YYYY-MM-DD; implies --full)")
	cmd.Flags().BoolVar(&flags.full, "full", false,
		"recheck full history and terminal artifact availability")
	cmd.Flags().BoolVar(&flags.probe, "probe", false,
		"validate capabilities and result shape without printing meeting content")

	return addManualSyncCacheFlags(cmd)
}

func blandCallSource(source config.BlandSource) callsync.Source {
	return callsync.Source{
		Type: bland.SourceType, Label: "Bland",
		Options: callsync.Options{Identifier: source.Identifier, AccountEmail: source.AccountEmail, MediaPolicy: source.MediaPolicy()},
		Open: func(st *store.Store) (callsync.Importer, error) {
			client, err := newBlandSourceClient(source)
			if err != nil {
				return nil, err
			}
			return bland.NewImporter(st, client), nil
		},
	}
}

func runConfiguredBlandSync(ctx context.Context, st *store.Store, source config.BlandSource) error {
	return runScheduledCallSync(ctx, st, blandCallSource(source), rebuildBlandCacheAfterScheduledSync)
}

func init() {
	rootCmd.AddCommand(addBlandCmd, newSyncBlandCmd(&callSyncFlags{}))
}
