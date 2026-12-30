package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/export"
	"go.kenn.io/msgvault/internal/oauth"
	"go.kenn.io/msgvault/internal/sourceops"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/sync"
	"go.kenn.io/msgvault/internal/synccmd"
)

var syncRecoverExpiredHistory bool

var syncIncrementalCmd = &cobra.Command{
	Use:     "sync [email]",
	PreRunE: refuseBlankSelector("account", "skip-folder"),
	Aliases: []string{"sync-incremental"},
	Short:   "Sync new mail from Gmail, IMAP, and Microsoft accounts",
	Long: `Fetch new and changed mail for email accounts. Gmail uses the History API
after a first 'sync-full'; IMAP compares folder high-water marks; Microsoft
Graph mail (add-o365 --graph) uses per-folder delta cursors. Chat and meeting
sources have their own sync-<source> commands; file imports are not synced.

IMAP accounts use folder-based sync. Unchanged folders are skipped when
UIDVALIDITY/UIDNEXT high water marks are available.

Microsoft Graph mail accounts (add-o365 --graph) use one delta cursor per
folder. The first sync downloads every folder; later syncs fetch only the
changes, including moves and deletes.

If no email is specified, syncs all accounts that have credentials configured.
Accounts without tokens or history IDs are skipped.

If Gmail History is too old, reconciles the complete mailbox by default.
Accounts configured to stop require --recover-expired-history to recover.`,
	Example: `  msgvault sync                 # Sync all accounts
  msgvault sync you@example.com   # Sync specific account`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := validateSyncFolders(cmd); err != nil {
			return err
		}
		return runSyncIncrementalHTTP(cmd, args)
	},
}

func runManualSync(ctx context.Context, s *store.Store, req api.CLISyncRequest, out io.Writer, migrate func() error) error {
	state := invocationFromContext(ctx)
	cfg := state.cfg
	getOAuthMgr := oauthManagerCache(state)
	mail := synccmd.Mail{
		Store: s,
		Out:   out,
		SkipReason: func(ctx context.Context, src *store.Source) (string, error) {
			switch src.SourceType {
			case sourceTypeGmail:
				if !cfg.OAuth.HasAnyConfig() {
					return fmt.Sprintf("Skipping %s (OAuth not configured)", src.Identifier), nil
				}
				if !req.Full && (!src.SyncCursor.Valid || src.SyncCursor.String == "") {
					return fmt.Sprintf("Skipping %s (no history ID - run 'sync-full' first)", src.Identifier), nil
				}
				app := sourceOAuthApp(src)
				if cfg.OAuth.ServiceAccountKeyFor(app) != "" {
					return "", nil
				}
				mgr, err := getOAuthMgr(ctx, app)
				if err != nil {
					return "", err
				}
				info, err := mgr.InspectToken(ctx, src.Identifier)
				if err != nil && mgr.CommandTokens() {
					return "", err
				}
				if !info.Exists {
					return fmt.Sprintf("Skipping %s (no OAuth token - run 'add-account' first)", src.Identifier), nil
				}
			case sourceTypeIMAP:
				reason, err := imapSkipReason(src, cfg, state.logger)
				if err != nil {
					return "", fmt.Errorf("malformed sync_config: %w", err)
				}
				return reason, nil
			case sourceTypeMSMail:
				mgr, err := newGraphMailManager(state, src)
				if err != nil {
					return "", err
				}
				if !mgr.HasToken(src.Identifier) {
					return fmt.Sprintf("Skipping %s (no Microsoft Graph token - run 'add-o365 %s --graph' first)", src.Identifier, src.Identifier), nil
				}
			}
			return "", nil
		},
		SyncAccount: func(ctx context.Context, src *store.Source) error {
			if req.Full || src.SourceType == sourceTypeIMAP {
				if !req.Full {
					_, _ = fmt.Fprintf(out, "Note: IMAP account %s uses folder-based sync. Unchanged folders are skipped when high water marks are available.\n\n", src.Identifier)
				}
				return runFullSync(ctx, s, getOAuthMgr, src, state, req, out, migrate)
			}
			if src.SourceType == sourceTypeMSMail {
				_, _ = fmt.Fprintf(out, "Syncing Microsoft Graph mail for %s\n", src.Identifier)
				sum, err := runMSMailSync(ctx, s, src, func(line string) { _, _ = fmt.Fprintln(out, line) }, state)
				if err != nil {
					return err
				}
				writeMSMailSyncSummary(out, src.Identifier, sum)
				return nil
			}
			if src.ID == 0 {
				return errors.New("no source found - run 'sync-full' first")
			}
			return runIncrementalSync(ctx, s, getOAuthMgr, src, state, req.RecoverExpiredHistory, out)
		},
	}
	return mail.Run(ctx, synccmd.Options{
		Selector:              sourceops.Selector{Account: strings.TrimSpace(req.Email), SourceID: req.SourceID, SourceIDSet: req.SourceIDSet},
		Full:                  req.Full,
		RefreshLabels:         req.RefreshLabels,
		RecoverExpiredHistory: req.RecoverExpiredHistory,
	})
}

func gmailHistoryOptions(ctx context.Context, s *store.Store, source *store.Source, cfg *config.Config, recoverExpiredHistory bool) (*sync.Options, error) {
	opts := sync.DefaultOptions()
	var err error
	opts.GmailSkipSpamTrash, err = gmailSkipsSpamTrash(ctx, cfg, s, source)
	if err != nil {
		return nil, err
	}
	if !recoverExpiredHistory {
		opts.GmailStopOnExpiredHistory, err = gmailStopsOnExpiredHistory(ctx, cfg, s, source)
		if err != nil {
			return nil, err
		}
	}
	opts.AttachmentsDir = cfg.AttachmentsDir()
	return opts, nil
}

func runIncrementalSync(ctx context.Context, s *store.Store, getOAuthMgr func(ctx context.Context, _ string) (*oauth.Manager, error), source *store.Source, state *invocation, recoverExpiredHistory bool, out io.Writer) error {
	cfg := state.cfg
	logger := state.logger
	if !source.SyncCursor.Valid || source.SyncCursor.String == "" {
		return errors.New("no history ID - run 'sync-full' first")
	}

	email := source.Identifier
	client, err := buildMailClient(ctx, source, getOAuthMgr, nil, false)
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()
	opts, err := gmailHistoryOptions(ctx, s, source, cfg, recoverExpiredHistory)
	if err != nil {
		return err
	}
	// Create syncer with progress reporter
	syncer := newMessageSyncer(client, s, opts, state).
		WithLogger(logger).
		WithProgress(synccmd.NewProgress(out))

	// Run incremental sync
	startTime := time.Now()
	_, _ = fmt.Fprintf(out, "Starting incremental sync for %s\n", email)
	_, _ = fmt.Fprintf(out, "Last history ID: %s\n", source.SyncCursor.String)

	summary, err := syncer.IncrementalWithHistoryRecovery(ctx, source, func(resumed bool) {
		if resumed {
			_, _ = fmt.Fprintln(out, "Resuming complete mailbox reconciliation after interruption.")
		} else {
			_, _ = fmt.Fprintln(out, "History ID has expired (Gmail keeps only ~7 days of history).")
			_, _ = fmt.Fprintln(out, "Reconciling the complete mailbox; already-archived messages are skipped.")
		}
		_, _ = fmt.Fprintln(out)
	})
	if err != nil {
		if ctx.Err() != nil {
			_, _ = fmt.Fprintln(out, "\nSync interrupted. Run again to resume.")
			return nil
		}
		return fmt.Errorf("sync failed: %w", err)
	}

	// Print summary
	_, _ = fmt.Fprintln(out)
	_, _ = fmt.Fprintln(out, "Sync complete!")
	_, _ = fmt.Fprintf(out, "  Duration:      %s\n", summary.Duration.Round(time.Second))
	_, _ = fmt.Fprintf(out, "  Changes:       %d processed, %d added\n",
		summary.MessagesFound, summary.MessagesAdded)
	_, _ = fmt.Fprintf(out, "  Downloaded:    %s\n", export.FormatBytesLong(summary.BytesDownloaded))
	if summary.Errors > 0 {
		_, _ = fmt.Fprintf(out, "  Errors:        %d\n", summary.Errors)
	}

	elapsed := time.Since(startTime)
	logger.Info("incremental sync completed",
		keyEmail, email,
		"messages_added", summary.MessagesAdded,
		"elapsed", elapsed,
	)

	return nil
}

func init() {
	syncIncrementalCmd.Flags().BoolVar(&syncRecoverExpiredHistory, "recover-expired-history", false, "Allow recovery when Gmail History expires")
	syncIncrementalCmd.Flags().Int64("source-id", 0, "Exact source ID to sync")
	syncIncrementalCmd.Flags().StringArrayVar(&syncFolders, "folder", []string{}, "IMAP folder to scan; either folder flag replaces saved exclusions for this run (repeatable)")
	syncIncrementalCmd.Flags().StringArrayVar(&syncSkipFolders, "skip-folder", []string{}, "IMAP folder to skip; either folder flag replaces saved exclusions for this run (repeatable)")
	rootCmd.AddCommand(addManualSyncCacheFlags(syncIncrementalCmd))
}
