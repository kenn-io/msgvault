package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/caldav"
	"go.kenn.io/msgvault/internal/carddav"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/providercredentials"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/textutil"
)

const calDAVConfigHint = `Add to your daemon's config.toml:

  [[caldav]]
  name = "work"
  url = "https://caldav.example.com/"
  username = "you@example.com"
  password_file = "caldav-work.password"
  enabled = true
  # schedule = "0 */6 * * *"`

// calDAVSources returns the named [[caldav]] entries, or every entry.
func calDAVSources(cfg *config.Config, names []string) ([]config.CalDAVSource, error) {
	if len(cfg.CalDAV) == 0 {
		return nil, fmt.Errorf("no CalDAV account is configured\n\n%s", calDAVConfigHint)
	}
	if len(names) == 0 {
		for _, src := range cfg.CalDAV {
			names = append(names, src.Name)
		}
	}
	out := make([]config.CalDAVSource, 0, len(names))
	for _, name := range names {
		src := cfg.GetCalDAVSource(name)
		if src == nil {
			return nil, fmt.Errorf("no [[caldav]] entry is named %q", name)
		}
		out = append(out, *src)
	}
	return out, nil
}

// newCalDAVClient reads the password file and builds the read-only DAV client.
func newCalDAVClient(src config.CalDAVSource) (*carddav.Client, caldav.Account, error) {
	account := caldav.Account{Name: src.Name, URL: src.URL, Username: src.Username, TimeZone: src.TimeZone, Calendars: src.Calendars}
	password, err := providercredentials.ReadSecretFile(src.PasswordFile)
	if err != nil {
		return nil, account, fmt.Errorf("caldav %s password: %w", src.Name, err)
	}
	origin, err := url.Parse(src.URL)
	if err != nil {
		return nil, account, fmt.Errorf("caldav %s url: %w", src.Name, err)
	}
	trustedOrigin, trustedAddresses, err := src.TrustedDestination()
	if err != nil {
		return nil, account, fmt.Errorf("caldav %s: %w", src.Name, err)
	}
	client, err := carddav.NewClient(carddav.ClientOptions{
		CredentialOrigin: origin, Username: src.Username, Password: password,
		TrustedOrigin: trustedOrigin, TrustedAddresses: trustedAddresses,
	})
	if err != nil {
		return nil, account, fmt.Errorf("caldav %s: %w", src.Name, err)
	}
	return client, account, nil
}

func newAddCalDAVCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "add <name>",
		Short: "Discover and register the calendars of a CalDAV account",
		Long: `Sign in to a [[caldav]] account from the daemon's config, discover its
calendars and register one source per calendar. No events are read; run
msgvault source caldav sync to archive them. The server is only read.`,
		Example: "  msgvault source caldav add work",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !isDaemonCLISubprocess() {
				return runDaemonCLICommandHTTPFromCobra(cmd, args)
			}
			state := invocationFromCommand(cmd)
			if state == nil || state.cfg == nil {
				return errors.New("configuration is unavailable")
			}
			sources, err := calDAVSources(state.cfg, args)
			if err != nil {
				return err
			}
			client, account, err := newCalDAVClient(sources[0])
			if err != nil {
				return err
			}
			st, cleanup, err := openWritableStoreAndInitForIngestInvocation(cmd.Context(), state)
			if err != nil {
				return err
			}
			defer cleanup()
			calendars, err := caldav.Register(cmd.Context(), st, client, account)
			if err != nil {
				return err
			}
			if err := runPostSourceCreateMigrationsForInvocation(cmd.Context(), st, state); err != nil {
				return fmt.Errorf("post-source-create migrations: %w", err)
			}
			out := cmd.OutOrStdout()
			_, _ = fmt.Fprintf(out, "Registered %d CalDAV calendar(s) for %s:\n", len(calendars), account.Name)
			for _, cal := range calendars {
				_, _ = fmt.Fprintf(out, "  %s (%s)\n", textutil.SanitizeTerminal(cal.Name), textutil.SanitizeTerminal(cal.URL))
			}
			_, _ = fmt.Fprintf(out, "\nNext: msgvault source caldav sync %s\n", account.Name)
			return nil
		},
	}
}

func newSyncCalDAVCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "sync [name]...",
		Args:  cobra.ArbitraryArgs,
		Short: "Archive events from CalDAV calendars",
		Long: `Read every calendar of the named [[caldav]] accounts, or of every account,
and archive the events that changed. Calendars that discovery finds for the
first time are registered. An event or calendar deleted on the server stays
in the archive, marked deleted. The server is only read.`,
		Example: `  msgvault source caldav sync
  msgvault source caldav sync work`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if !isDaemonCLISubprocess() {
				return runDaemonCLICommandHTTPFromCobra(cmd, args)
			}
			state := invocationFromCommand(cmd)
			if state == nil || state.cfg == nil {
				return errors.New("configuration is unavailable")
			}
			sources, err := calDAVSources(state.cfg, args)
			if err != nil {
				return err
			}
			st, cleanup, err := openWritableStoreAndInitForIngestInvocation(cmd.Context(), state)
			if err != nil {
				return err
			}
			defer cleanup()
			ctx, stop := withInterruptCancel(cmd, "\nInterrupted. Stopping CalDAV sync...")
			defer stop()
			var errs []error
			for _, src := range sources {
				if err := ctx.Err(); err != nil {
					errs = append(errs, err)
					break
				}
				errs = append(errs, syncCalDAVAccount(ctx, cmd.OutOrStdout(), st, src))
			}
			errs = append(errs, rebuildCacheAfterManualSync(state.cfg.DatabaseDSN(), state))
			return errors.Join(errs...)
		},
	}
	return addManualSyncCacheFlags(cmd)
}

func syncCalDAVAccount(ctx context.Context, out io.Writer, st *store.Store, src config.CalDAVSource) error {
	client, account, err := newCalDAVClient(src)
	var sum *caldav.Summary
	if err == nil {
		sum, err = caldav.Sync(ctx, st, client, account, loggerFromContext(ctx))
		if sum != nil {
			printCalDAVSummary(out, account.Name, sum)
		}
	}
	// Sync history and failure alerts look sources up by identifier, so a
	// failure of the whole account, such as an unreadable password file,
	// counts against each of its calendars.
	calendars, listErr := caldav.Sources(ctx, st, src.Name)
	for _, cal := range calendars {
		calErr := err
		if calErr == nil {
			calErr = sum.Failed[cal.Identifier]
		}
		_ = recordSyncAttempt(ctx, caldav.SourceType, cal.Identifier, calErr)
	}
	return errors.Join(err, sum.Err(), listErr)
}

func printCalDAVSummary(out io.Writer, name string, sum *caldav.Summary) {
	_, _ = fmt.Fprintf(out, "CalDAV sync for %s\n", name)
	_, _ = fmt.Fprintf(out, "  Calendars: %d\n  Events:    %d\n  Changed:   %d\n", sum.Calendars, sum.Events, sum.Changed)
	if sum.Removed > 0 {
		_, _ = fmt.Fprintf(out, "  Deleted:   %d\n", sum.Removed)
	}
	if sum.Skipped > 0 {
		_, _ = fmt.Fprintf(out, "  Skipped:   %d (unreadable; deletions wait until they read)\n", sum.Skipped)
	}
	_, _ = fmt.Fprintf(out, "  Duration:  %s\n", sum.Duration.Round(time.Second))
}

// runConfiguredCalDAVSync is the scheduler job of one [[caldav]] entry.
func runConfiguredCalDAVSync(ctx context.Context, st *store.Store, src config.CalDAVSource) error {
	err := syncCalDAVAccount(ctx, io.Discard, st, src)
	return errors.Join(err, rebuildCacheAfterScheduledSync(context.WithoutCancel(ctx), caldav.SourceType))
}

func init() {
	registerMetaSourceProvider("caldav", "Archive CalDAV calendars (read-only)", newAddCalDAVCmd(), newSyncCalDAVCmd())
}
