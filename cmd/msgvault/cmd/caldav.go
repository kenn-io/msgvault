package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/caldav"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/synccmd"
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
			request := sourceRequestFrom(cmd)
			if request == nil {
				return runDaemonCLICommandHTTPFromCobra(cmd, args)
			}
			sources, err := calDAVSources(request.cfg, args)
			if err != nil {
				return err
			}
			client, account, err := synccmd.OpenCalDAV(sources[0])
			if err != nil {
				return err
			}
			env, cleanup, err := request.open(cmd.Context())
			if err != nil {
				return err
			}
			defer cleanup()
			calendars, err := caldav.Register(cmd.Context(), env.Store, client, account)
			if err != nil {
				return err
			}
			if err := env.Migrate(cmd.Context()); err != nil {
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
			request := sourceRequestFrom(cmd)
			if request == nil {
				return runDaemonCLICommandHTTPFromCobra(cmd, args)
			}
			sources, err := calDAVSources(request.cfg, args)
			if err != nil {
				return err
			}
			env, cleanup, err := request.open(cmd.Context())
			if err != nil {
				return err
			}
			defer cleanup()
			defer request.noteInterrupt(cmd, "\nInterrupted. Stopping CalDAV sync...")()
			ctx, out := cmd.Context(), cmd.OutOrStdout()
			var errs []error
			for _, src := range sources {
				if err := ctx.Err(); err != nil {
					errs = append(errs, err)
					break
				}
				sum, err := env.CalDAV(ctx, src)
				if sum != nil {
					printCalDAVSummary(out, src.Name, sum)
				}
				errs = append(errs, err)
			}
			return errors.Join(errs...)
		},
	}
	return addManualSyncCacheFlags(cmd)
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
	env, err := sourceEnv(ctx, st)
	if err != nil {
		return err
	}
	_, err = env.CalDAV(ctx, src)
	return errors.Join(err, rebuildCacheAfterScheduledSync(context.WithoutCancel(ctx), caldav.SourceType))
}

func init() {
	registerMetaSourceProvider("caldav", "Archive CalDAV calendars (read-only)", newAddCalDAVCmd(), newSyncCalDAVCmd())
}
