package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/mattn/go-isatty"
	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/export"
	"go.kenn.io/msgvault/internal/gmail"
	imaplib "go.kenn.io/msgvault/internal/imap"
	"go.kenn.io/msgvault/internal/imapsync"
	"go.kenn.io/msgvault/internal/importer"
	"go.kenn.io/msgvault/internal/oauth"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/sync"
	"go.kenn.io/msgvault/internal/synccmd"
	"golang.org/x/oauth2"
)

var (
	syncQuery         string
	syncNoResume      bool
	syncRefreshLabels bool
	syncBefore        string
	syncAfter         string
	syncLimit         int
	syncFolders       []string // folder names to include (from --folder flag)
	syncSkipFolders   []string // folder names to exclude (from --skip-folder flag)
)

var syncFullCmd = &cobra.Command{
	Use:     "sync-full [email]",
	PreRunE: refuseBlankSelector("account", "query", "after", "before", "skip-folder"),
	Short:   "Perform a full sync of Gmail accounts",
	Long: `Perform a full synchronization of a Gmail account.

Downloads all messages matching the query (or all messages if no query).
Supports resumption from interruption - just run again to continue.

If no email is specified, syncs all configured accounts sequentially.

Date filters:
  --after 2024-01-01     Only messages on or after this date
  --before 2024-12-31    Only messages before this date

Examples:
  msgvault sync-full                             # Sync all accounts
  msgvault sync-full you@gmail.com
  msgvault sync-full you@gmail.com --after 2024-01-01
  msgvault sync-full you@gmail.com --query "from:someone@example.com"
  msgvault sync-full you@gmail.com --refresh-labels  # Refresh archived memberships
  msgvault sync-full you@gmail.com --noresume    # Force fresh sync`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := validateSyncFullFlags(cmd); err != nil {
			return err
		}
		return runSyncFullHTTP(cmd, args)
	},
}

func validateSyncFolders(cmd *cobra.Command) error {
	for _, folder := range syncFolders {
		if strings.TrimSpace(folder) == "" {
			return usageErr(cmd, errors.New("--folder cannot be blank"))
		}
	}
	return nil
}

func validateSyncFullFlags(cmd *cobra.Command) error {
	if syncRefreshLabels {
		for _, name := range []string{"query", "before", "after", "folder", "skip-folder"} {
			if cmd.Flags().Changed(name) {
				return usageErr(cmd, fmt.Errorf("--refresh-labels cannot be combined with --%s", name))
			}
		}
		if syncLimit != 0 {
			return usageErr(cmd, errors.New("--refresh-labels requires an unlimited full sync"))
		}
	}
	if syncLimit < 0 {
		return usageErr(cmd, errors.New("--limit must be a non-negative number"))
	}
	if err := validateSyncDates(syncAfter, syncBefore); err != nil {
		return usageErr(cmd, err)
	}
	return validateSyncFolders(cmd)
}

func validateSyncDates(after, before string) error {
	if after != "" {
		if _, err := time.Parse("2006-01-02", after); err != nil {
			return fmt.Errorf("invalid --after date %q (expected YYYY-MM-DD): %w", after, err)
		}
	}
	if before != "" {
		if _, err := time.Parse("2006-01-02", before); err != nil {
			return fmt.Errorf("invalid --before date %q (expected YYYY-MM-DD): %w", before, err)
		}
	}
	return nil
}

// buildAPIClient creates the appropriate gmail.API client for the given
// source. saScopes is used when the resolved oauth_app is backed by a
// service account key; for browser-OAuth sources, scopes flow through the
// caller-provided getOAuthMgr factory. Pass nil to use oauth.Scopes; pass
// oauth.ScopesDeletion (or another set) for workflows that need elevated
// access.
func buildAPIClient(ctx context.Context, src *store.Source, getOAuthMgr func(ctx context.Context, _ string) (*oauth.Manager, error), saScopes []string, imapOpts ...imaplib.Option) (gmail.API, error) {
	interactive := isatty.IsTerminal(os.Stdin.Fd()) || isatty.IsCygwinTerminal(os.Stdin.Fd())
	return buildMailClient(ctx, src, getOAuthMgr, saScopes, interactive, imapOpts...)
}

func buildMailClient(ctx context.Context, src *store.Source, getOAuthMgr func(context.Context, string) (*oauth.Manager, error), saScopes []string, interactive bool, imapOpts ...imaplib.Option) (gmail.API, error) {
	state := invocationFromContext(ctx)
	if state == nil || state.cfg == nil || state.logger == nil {
		return nil, errors.New("configuration is unavailable")
	}
	cfg := state.cfg
	logger := state.logger
	switch src.SourceType {
	case sourceTypeGmail, "":
		appName := sourceOAuthApp(src)
		var tokenSource oauth2.TokenSource

		// Check for service account configuration
		if saKeyPath := cfg.OAuth.ServiceAccountKeyFor(appName); saKeyPath != "" {
			scopes := saScopes
			if len(scopes) == 0 {
				scopes = oauth.Scopes
			}
			saMgr, err := oauth.NewServiceAccountManager(saKeyPath, scopes)
			if err != nil {
				return nil, fmt.Errorf("service account: %w", err)
			}
			tokenSource, err = saMgr.TokenSource(ctx, src.Identifier)
			if err != nil {
				return nil, err
			}
		} else {
			oauthMgr, err := getOAuthMgr(ctx, appName)
			if err != nil {
				return nil, err
			}
			tokenSource, err = getTokenSourceWithReauth(ctx, oauthMgr, src.Identifier, interactive, gmailReauthHint)
			if err != nil {
				return nil, err
			}
		}
		rateLimiter := gmail.NewRateLimiter(float64(cfg.Sync.RateLimitQPS))
		return gmail.NewClient(tokenSource,
			gmail.WithLogger(logger),
			gmail.WithRateLimiter(rateLimiter),
		), nil

	case sourceTypeIMAP:
		if !src.SyncConfig.Valid || src.SyncConfig.String == "" {
			return nil, fmt.Errorf("IMAP source %s has no config (run 'add-imap' first)", src.Identifier)
		}
		imapCfg, err := imaplib.ConfigFromJSON(src.SyncConfig.String)
		if err != nil {
			return nil, fmt.Errorf("parse IMAP config: %w", err)
		}

		var opts []imaplib.Option
		opts = append(opts,
			imaplib.WithLogger(logger),
			imaplib.WithMaxCommandsPerMinute(cfg.Sync.IMAPMaxCommandsPerMinute),
		)
		opts = append(opts, imapOpts...)

		switch imapCfg.EffectiveAuthMethod() {
		case imaplib.AuthXOAuth2:
			if sourceOAuthApp(src) == "" && cfg.Microsoft.ClientID == "" {
				return nil, errors.New("microsoft OAuth not configured — add a [microsoft] section with client_id to config.toml")
			}
			msMgr, err := newMicrosoftIMAPManager(cfg, logger, src)
			if err != nil {
				return nil, err
			}
			tokenFn, err := msMgr.TokenSource(ctx, imapCfg.Username)
			if err != nil {
				return nil, fmt.Errorf("load Microsoft token: %w (run 'add-o365' first)", err)
			}
			opts = append(opts, imaplib.WithTokenSource(tokenFn))
			return imaplib.NewClient(imapCfg, "", opts...), nil
		default:
			password, err := imaplib.LoadCredentials(cfg.TokensDir(), src.Identifier)
			if err != nil {
				return nil, fmt.Errorf("load IMAP credentials: %w (run 'add-imap' first)", err)
			}
			return imaplib.NewClient(imapCfg, password, opts...), nil
		}

	default:
		return nil, fmt.Errorf("unsupported source type %q", src.SourceType)
	}
}

func runFullSync(ctx context.Context, s *store.Store, getOAuthMgr func(ctx context.Context, _ string) (*oauth.Manager, error), src *store.Source, state *invocation, req api.CLISyncRequest, out io.Writer, migrate func() error) error {
	cfg := state.cfg
	logger := state.logger
	progress := synccmd.NewProgress(out)

	// --noresume promises a fresh sync, so it must also bypass the
	// saved folder high water marks and re-enumerate every mailbox. A clean
	// completed run still saves fresh high water marks afterwards.
	imapOpts := imapsync.FolderStateOptions(ctx, s, src, req.NoResume, cfg, logger)

	if src.SourceType == sourceTypeIMAP {
		imapOpts = append(imapOpts,
			imapSyncFolderFilter(ctx, s, src.Identifier, state, req.Folders, req.SkipFolders),
			imaplib.WithListProgress(progress.OnIMAPListProgress),
		)
		if req.After != "" || req.Before != "" {
			// Dates were validated before selecting accounts.
			since, _ := time.Parse(time.DateOnly, req.After)
			before, _ := time.Parse(time.DateOnly, req.Before)
			imapOpts = append(imapOpts, imaplib.WithDateFilter(since, before))
		}
	}
	apiClient, err := buildMailClient(ctx, src, getOAuthMgr, nil, false, imapOpts...)
	if err != nil {
		return err
	}
	defer func() { _ = apiClient.Close() }()

	// A token-only Gmail account needs a saved source before account settings
	// can match it. Keep credential setup ahead of the first archive write.
	if src.ID == 0 {
		sourceType := src.SourceType
		if sourceType == "" {
			sourceType = sourceTypeGmail
		}
		src, err = s.GetOrCreateSourceContext(ctx, sourceType, src.Identifier)
		if err != nil {
			return fmt.Errorf("get/create source: %w", err)
		}
		if err := migrate(); err != nil {
			return fmt.Errorf("post-source-create migrations: %w", err)
		}
	}

	// Build the query from the request (Gmail only; IMAP date filters are
	// handled via WithDateFilter on the client).
	query := buildSyncQuery(req)
	if query != "" && src.SourceType == sourceTypeIMAP {
		// --after/--before are handled natively by IMAP SEARCH;
		// only warn about --query which has no IMAP equivalent.
		if req.Query != "" {
			_, _ = fmt.Fprintf(out, "Warning: --query is not supported for IMAP sources and will be ignored.\n\n")
		}
		query = ""
	}

	// Set up sync options
	opts := sync.DefaultOptions()
	opts.SourceType = src.SourceType
	if src.SourceType == sourceTypeGmail || src.SourceType == "" {
		opts.GmailSkipSpamTrash, err = gmailSkipsSpamTrash(ctx, cfg, s, src)
		if err != nil {
			return err
		}
	}
	opts.Query = query
	opts.NoResume = req.NoResume
	opts.RefreshLabels = req.RefreshLabels
	opts.Limit = req.Limit
	opts.OperationID = req.OperationID
	opts.AttachmentsDir = cfg.AttachmentsDir()

	// IMAP page tokens are numeric offsets into a message list
	// rebuilt from live mailbox state each session. Cross-session
	// resume is unreliable because additions or deletions shift
	// the offsets. Already-imported messages are efficiently
	// skipped via MessageExistsWithRawBatch.
	if src.SourceType == sourceTypeIMAP {
		opts.NoResume = true
	}

	// Create syncer with progress reporter
	syncer := newMessageSyncer(apiClient, s, opts, state).
		WithLogger(logger).
		WithProgress(progress)

	// Run sync
	startTime := time.Now()
	displayID := src.Identifier
	if src.DisplayName.Valid && src.DisplayName.String != "" {
		displayID = src.DisplayName.String
	}
	_, _ = fmt.Fprintf(out, "Starting full sync for %s\n", displayID)
	if query != "" && src.SourceType != sourceTypeIMAP {
		_, _ = fmt.Fprintf(out, "Query: %s\n", query)
	}
	_, _ = fmt.Fprintln(out)

	summary, err := syncMailbox(ctx, s, src, apiClient, syncer, opts.Limit)
	if err != nil {
		if !req.Full && ctx.Err() != nil && importer.OnlyErrorsOf(err, ctx.Err()) {
			_, _ = fmt.Fprintln(out, "\nSync interrupted. Run again to restart (already-imported messages will be skipped).")
			return nil
		}
		return fmt.Errorf("sync failed: %w", err)
	}

	// Print summary; skip the spacer when no progress lines were
	// printed so a no-op sync doesn't emit stacked blank lines.
	if progress.PrintedAnything() {
		_, _ = fmt.Fprintln(out)
	}
	_, _ = fmt.Fprintln(out, "Sync complete!")
	_, _ = fmt.Fprintf(out, "  Duration:      %s\n", summary.Duration.Round(time.Second))
	if summary.MessagesUpdated > 0 {
		_, _ = fmt.Fprintf(out, "  Messages:      %d found, %d added, %d updated, %d skipped\n",
			summary.MessagesFound, summary.MessagesAdded, summary.MessagesUpdated, summary.MessagesSkipped)
	} else {
		_, _ = fmt.Fprintf(out, "  Messages:      %d found, %d added, %d skipped\n",
			summary.MessagesFound, summary.MessagesAdded, summary.MessagesSkipped)
	}
	_, _ = fmt.Fprintf(out, "  Downloaded:    %s\n", export.FormatBytesLong(summary.BytesDownloaded))
	if summary.Errors > 0 {
		_, _ = fmt.Fprintf(out, "  Errors:        %d\n", summary.Errors)
	}
	if summary.WasResumed {
		_, _ = fmt.Fprintf(out, "  (Resumed from checkpoint)\n")
	}

	// Print timing stats
	if summary.MessagesAdded > 0 {
		messagesPerSec := float64(summary.MessagesAdded) / summary.Duration.Seconds()
		_, _ = fmt.Fprintf(out, "  Rate:          %.1f messages/sec\n", messagesPerSec)
	}

	elapsed := time.Since(startTime)
	logger.Info("sync completed",
		"identifier", displayID,
		"messages_added", summary.MessagesAdded,
		"elapsed", elapsed,
	)

	return nil
}

// Save IMAP high-water marks before the syncer releases source ownership.
func syncMailbox(ctx context.Context, s *store.Store, src *store.Source, client gmail.API, worker *sync.Syncer, limit int) (*gmail.SyncSummary, error) {
	return worker.FullWithFinalizer(ctx, src, func(summary *gmail.SyncSummary) error {
		if src.SourceType == sourceTypeIMAP {
			if err := imapsync.SaveFolderStates(ctx, s, src, client, summary, limit); err != nil {
				return fmt.Errorf("save IMAP incremental state: %w", err)
			}
		}
		return nil
	})
}

// imapSyncFolderFilter uses saved exclusions unless command folder flags
// replace the saved filter for this run.
func imapSyncFolderFilter(ctx context.Context, s *store.Store, identifier string, state *invocation, folders, skipFolders []string) imaplib.Option {
	folders = parseFolderFilter(folders)
	skipFolders = parseFolderFilter(skipFolders)
	if len(folders) > 0 || len(skipFolders) > 0 {
		return imaplib.WithFolderFilter(folders, skipFolders)
	}
	cfg := state.cfg
	if len(cfg.Sync.IMAPSkipFolders) > 0 {
		state.imapFolderAccounts.Do(func() {
			sources, err := s.ListSourcesContext(ctx, sourceTypeIMAP)
			if err != nil {
				state.logger.Warn("could not check IMAP folder exclusion accounts", "error", err)
				return
			}
			for account := range cfg.Sync.IMAPSkipFolders {
				if !slices.ContainsFunc(sources, func(src *store.Source) bool { return src.Identifier == account }) {
					state.logger.Warn("IMAP folder exclusions match no stored account; copy the ACCOUNT identifier from msgvault list-accounts", "account", account)
				}
			}
		})
	}
	return imaplib.WithSavedFolderExclusions(parseFolderFilter(cfg.Sync.IMAPSkipFolders[identifier]))
}

// parseFolderFilter trims whitespace from folder names and removes empty
// entries. Returns nil when the input slice is empty.
func parseFolderFilter(folders []string) []string {
	if len(folders) == 0 {
		return nil
	}
	kept := make([]string, 0, len(folders))
	for _, f := range folders {
		f = strings.TrimSpace(f)
		if f != "" {
			kept = append(kept, f)
		}
	}
	return kept
}

func buildSyncQuery(req api.CLISyncRequest) string {
	var parts []string
	if req.After != "" {
		parts = append(parts, "after:"+req.After)
	}
	if req.Before != "" {
		parts = append(parts, "before:"+req.Before)
	}
	if req.Query != "" {
		parts = append(parts, req.Query)
	}
	return strings.Join(parts, " ")
}

// imapSkipReason checks whether an IMAP source has the credentials needed to
// sync. Return values:
//   - ("", nil)     — credentials present, source is ready
//   - ("msg", nil)  — credentials absent; print the message and skip
//   - ("", err)     — sync_config is malformed; add to the error list
func imapSkipReason(src *store.Source, cfg *config.Config, logger *slog.Logger) (string, error) {
	if cfg == nil {
		return "", errors.New("configuration is unavailable")
	}
	if !src.SyncConfig.Valid || src.SyncConfig.String == "" {
		if !imaplib.HasCredentials(cfg.TokensDir(), src.Identifier) {
			return fmt.Sprintf("Skipping %s (no credentials — run 'add-imap' or 'add-o365' first)", src.Identifier), nil
		}
		return "", nil
	}
	imapCfg, err := imaplib.ConfigFromJSON(src.SyncConfig.String)
	if err != nil {
		return "", err
	}
	switch imapCfg.EffectiveAuthMethod() {
	case imaplib.AuthXOAuth2:
		if sourceOAuthApp(src) == "" && cfg.Microsoft.ClientID == "" {
			return fmt.Sprintf("Skipping %s (Microsoft OAuth not configured — add client_id to [microsoft] in config.toml)", src.Identifier), nil
		}
		msMgr, err := newMicrosoftIMAPManager(cfg, repairLogger(logger), src)
		if err != nil {
			return fmt.Sprintf("Skipping %s (%v)", src.Identifier, err), nil
		}
		if !msMgr.HasToken(imapCfg.Username) {
			return fmt.Sprintf("Skipping %s (no Microsoft token — run 'add-o365' first)", src.Identifier), nil
		}
	default:
		if !imaplib.HasCredentials(cfg.TokensDir(), src.Identifier) {
			return fmt.Sprintf("Skipping %s (no credentials — run 'add-imap' first)", src.Identifier), nil
		}
	}
	return "", nil
}

func init() {
	syncFullCmd.Flags().Int64("source-id", 0, "Exact source ID to sync")
	syncFullCmd.Flags().StringVar(&syncQuery, "query", "", "Gmail search query")
	syncFullCmd.Flags().BoolVar(&syncNoResume, "noresume", false, "Force fresh sync (don't resume; re-enumerates all IMAP folders)")
	syncFullCmd.Flags().BoolVar(&syncRefreshLabels, "refresh-labels", false, "Refresh archived labels for one unrestricted Gmail source")
	syncFullCmd.Flags().StringVar(&syncBefore, "before", "", "Only messages before this date (YYYY-MM-DD)")
	syncFullCmd.Flags().StringVar(&syncAfter, "after", "", "Only messages after this date (YYYY-MM-DD)")
	syncFullCmd.Flags().IntVar(&syncLimit, "limit", 0, "Limit number of messages (for testing)")
	syncFullCmd.Flags().StringArrayVar(&syncFolders, "folder", []string{}, "IMAP folder to scan; either folder flag replaces saved exclusions for this run (repeatable)")
	syncFullCmd.Flags().StringArrayVar(&syncSkipFolders, "skip-folder", []string{}, "IMAP folder to skip; either folder flag replaces saved exclusions for this run (repeatable)")
	rootCmd.AddCommand(addManualSyncCacheFlags(syncFullCmd))
}
