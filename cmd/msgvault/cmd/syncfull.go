package cmd

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/mattn/go-isatty"
	"github.com/spf13/cobra"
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
	syncOperationID   string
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
		if isDaemonCLISubprocess() {
			return runSyncFullLocal(cmd, args)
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
	if syncAfter != "" {
		if _, err := time.Parse("2006-01-02", syncAfter); err != nil {
			return usageErr(cmd, fmt.Errorf("invalid --after date %q (expected YYYY-MM-DD): %w", syncAfter, err))
		}
	}
	if syncBefore != "" {
		if _, err := time.Parse("2006-01-02", syncBefore); err != nil {
			return usageErr(cmd, fmt.Errorf("invalid --before date %q (expected YYYY-MM-DD): %w", syncBefore, err))
		}
	}
	return validateSyncFolders(cmd)
}

// isFullSyncSource reports whether 'msgvault sync-full' downloads src.
func isFullSyncSource(src *store.Source) bool {
	return src.SourceType == sourceTypeGmail || src.SourceType == sourceTypeIMAP
}

func runSyncFullLocal(cmd *cobra.Command, args []string) error {
	state := invocationFromCommand(cmd)
	if state == nil || state.cfg == nil || state.logger == nil {
		return errors.New("configuration is unavailable")
	}
	cfg := state.cfg
	logger := state.logger
	selector, selectorSet, err := syncSourceSelector(cmd, args)
	if err != nil {
		return usageErr(cmd, err)
	}
	if syncRefreshLabels && !selectorSet {
		return usageErr(cmd, errors.New("--refresh-labels requires one explicit Gmail account or --source-id"))
	}
	s, cleanup, err := openConversationPolicyWriterForInvocation(cmd.Context(), state)
	if err != nil {
		return err
	}
	defer cleanup()
	dbPath := cfg.DatabaseDSN()

	getOAuthMgr := oauthManagerCache(invocationFromCommand(cmd))

	// Determine which sources to sync
	var sources []*store.Source
	var syncErrors []string
	if selectorSet {
		// Look up all sources matching the identifier and
		// keep only syncable types (gmail, imap). Non-syncable
		// sources like mbox/apple-mail imports share the same
		// identifier namespace but cannot be synced.
		allMatches, legacy, err := resolveSyncSources(s, selector)
		if err != nil {
			return err
		}
		if err := rejectExplicitlyRetiredSyncSources(allMatches, selector, isFullSyncableSource); err != nil {
			return err
		}
		for _, src := range activeSyncSources(allMatches) {
			if src.SourceType == sourceTypeGmail || src.SourceType == sourceTypeIMAP || src.SourceType == "" {
				sources = append(sources, src)
			}
		}
		if syncRefreshLabels {
			if len(sources) != 1 || sources[0].SourceType != sourceTypeGmail {
				return errors.New("--refresh-labels requires exactly one configured Gmail source; use --source-id for ambiguous accounts")
			}
		}
		if len(sources) == 0 {
			for _, src := range allMatches {
				if src.SourceType == sourceTypeMSMail {
					return fmt.Errorf("use 'msgvault sync --source-id %d' for initial and later Microsoft Graph mail downloads", src.ID)
				}
			}
			if len(allMatches) > 0 {
				// Identifier exists but has no syncable source types.
				return fmt.Errorf("%s exists but its source type cannot be synced (only gmail and imap are supported)", syncSelectorLabel(selector))
			}
			if legacy {
				// Token not in DB yet - assume Gmail (legacy behaviour).
				sources = []*store.Source{{SourceType: sourceTypeGmail, Identifier: selector.Account}}
			}
		}
	} else {
		// Sync all configured sources
		allSources, err := s.ListSources("")
		if err != nil {
			return fmt.Errorf("list sources: %w", err)
		}
		if !slices.ContainsFunc(allSources, isFullSyncSource) {
			return errors.New("no Gmail or IMAP accounts to sync; add one with 'msgvault add-account <gmail>' or 'msgvault add-imap'; Microsoft Graph mail uses 'msgvault sync' (file imports are not synced)")
		}
		allSources = activeSyncSources(allSources)
		for _, src := range allSources {
			switch src.SourceType {
			case sourceTypeGmail:
				if !cfg.OAuth.HasAnyConfig() {
					fmt.Printf("Skipping %s (OAuth not configured)\n", src.Identifier)
					continue
				}
				appName := sourceOAuthApp(src)
				// Service accounts are always ready — no per-user token needed
				if cfg.OAuth.ServiceAccountKeyFor(appName) == "" {
					mgr, err := getOAuthMgr(cmd.Context(), appName)
					if err != nil {
						syncErrors = append(syncErrors, fmt.Sprintf("%s: %v", src.Identifier, err))
						continue
					}
					info, readErr := mgr.InspectToken(cmd.Context(), src.Identifier)
					if readErr != nil && mgr.CommandTokens() {
						syncErrors = append(syncErrors, fmt.Sprintf("%s: %v", src.Identifier, readErr))
						continue
					}
					if !info.Exists {
						fmt.Printf("Skipping %s (no OAuth token - run 'add-account' first)\n", src.Identifier)
						continue
					}
				}
			case sourceTypeIMAP:
				skipMsg, parseErr := imapSkipReason(src, cfg, logger)
				if parseErr != nil {
					syncErrors = append(syncErrors, fmt.Sprintf("%s: malformed sync_config: %v", src.Identifier, parseErr))
					continue
				}
				if skipMsg != "" {
					fmt.Println(skipMsg)
					continue
				}
			default:
				fmt.Printf("Skipping %s (unsupported source type %q)\n", src.Identifier, src.SourceType)
				continue
			}
			sources = append(sources, src)
		}
		if len(sources) == 0 {
			if len(syncErrors) > 0 {
				return errors.Join(errors.New(syncErrors[0]), cmd.Context().Err())
			}
			return errors.New("no accounts are ready to sync")
		}
	}

	// Set up context with cancellation
	ctx, cancel := context.WithCancel(cmd.Context())
	defer cancel()

	// Handle Ctrl+C gracefully
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sigChan
		fmt.Println("\nInterrupted. Saving checkpoint...")
		cancel()
	}()

	// Embedding is no longer driven by sync: newly-ingested messages
	// get embed_gen = NULL by column default and the scan-and-fill
	// embed worker (msgvault embeddings build / the serve daemon)
	// picks them up.

	var interrupted error
	for _, src := range sources {
		if interrupted = ctx.Err(); interrupted != nil {
			break
		}
		if err := runFullSync(ctx, s, getOAuthMgr, src, state, false); err != nil {
			if ctx.Err() != nil && importer.OnlyErrorsOf(err, ctx.Err()) {
				interrupted = ctx.Err()
				break
			}
			syncErrors = append(syncErrors, fmt.Sprintf("%s: %v", src.Identifier, err))
		}
	}

	cacheErr := rebuildCacheAfterManualSync(dbPath, state)
	var sourceErr error
	if len(syncErrors) > 0 {
		fmt.Println()
		fmt.Println("Errors:")
		for _, e := range syncErrors {
			fmt.Printf("  %s\n", e)
		}
		sourceErr = fmt.Errorf("%d account(s) failed to sync: %s", len(syncErrors), strings.Join(syncErrors, "; "))
	}
	if interrupted != nil {
		cmd.SilenceErrors = true
	}
	return errors.Join(sourceErr, cacheErr, interrupted)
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

		var since, before time.Time
		if syncAfter != "" {
			t, err := time.Parse("2006-01-02", syncAfter)
			if err != nil {
				return nil, fmt.Errorf("invalid --after date %q (expected YYYY-MM-DD): %w", syncAfter, err)
			}
			since = t
		}
		if syncBefore != "" {
			t, err := time.Parse("2006-01-02", syncBefore)
			if err != nil {
				return nil, fmt.Errorf("invalid --before date %q (expected YYYY-MM-DD): %w", syncBefore, err)
			}
			before = t
		}
		if !since.IsZero() || !before.IsZero() {
			opts = append(opts, imaplib.WithDateFilter(since, before))
		}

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

func runFullSync(ctx context.Context, s *store.Store, getOAuthMgr func(ctx context.Context, _ string) (*oauth.Manager, error), src *store.Source, state *invocation, reportInterrupt bool) error {
	if state == nil {
		state = invocationFromContext(ctx)
	}
	if state == nil || state.cfg == nil || state.logger == nil {
		return errors.New("configuration is unavailable")
	}
	cfg := state.cfg
	logger := state.logger
	progress := &synccmd.Progress{}

	// --noresume promises a fresh sync, so it must also bypass the
	// saved folder high water marks and re-enumerate every mailbox. A clean
	// completed run still saves fresh high water marks afterwards.
	imapOpts := imapsync.FolderStateOptions(s, src, syncNoResume, cfg, logger)

	if src.SourceType == sourceTypeIMAP {
		imapOpts = append(imapOpts,
			imapSyncFolderFilter(ctx, s, src.Identifier, state, syncFolders, syncSkipFolders),
			imaplib.WithListProgress(progress.OnIMAPListProgress),
		)
	}
	apiClient, err := buildAPIClient(ctx, src, getOAuthMgr, nil, imapOpts...)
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
	}

	// Build query from flags (Gmail only; IMAP date filters are
	// handled via WithDateFilter on the client).
	query := buildSyncQuery()
	if query != "" && src.SourceType == sourceTypeIMAP {
		// --after/--before are handled natively by IMAP SEARCH;
		// only warn about --query which has no IMAP equivalent.
		if syncQuery != "" {
			fmt.Printf("Warning: --query is not supported for IMAP sources and will be ignored.\n\n")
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
	opts.NoResume = syncNoResume
	opts.RefreshLabels = syncRefreshLabels
	opts.Limit = syncLimit
	opts.OperationID = syncOperationID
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
	fmt.Printf("Starting full sync for %s\n", displayID)
	if query != "" && src.SourceType != sourceTypeIMAP {
		fmt.Printf("Query: %s\n", query)
	}
	fmt.Println()

	summary, err := syncer.FullWithFinalizer(
		ctx,
		src,
		func(summary *gmail.SyncSummary) error {
			if src.SourceType != sourceTypeIMAP {
				return nil
			}
			if err := imapsync.SaveFolderStates(
				ctx, s, src, apiClient, summary, opts.Limit,
			); err != nil {
				return fmt.Errorf("save IMAP incremental state: %w", err)
			}
			return nil
		},
	)
	if err != nil {
		if reportInterrupt && ctx.Err() != nil && importer.OnlyErrorsOf(err, ctx.Err()) {
			if opts.NoResume && opts.RefreshLabels {
				fmt.Println("\nSync interrupted. Run again to restart; archived labels will be refreshed again.")
			} else if opts.NoResume {
				fmt.Println("\nSync interrupted. Run again to restart (already-imported messages will be skipped).")
			} else {
				fmt.Println("\nSync interrupted. Run again to resume.")
			}
			return nil
		}
		return fmt.Errorf("sync failed: %w", err)
	}

	// Print summary; skip the spacer when no progress lines were
	// printed so a no-op sync doesn't emit stacked blank lines.
	if progress.PrintedAnything() {
		fmt.Println()
	}
	fmt.Println("Sync complete!")
	fmt.Printf("  Duration:      %s\n", summary.Duration.Round(time.Second))
	if summary.MessagesUpdated > 0 {
		fmt.Printf("  Messages:      %d found, %d added, %d updated, %d skipped\n",
			summary.MessagesFound, summary.MessagesAdded, summary.MessagesUpdated, summary.MessagesSkipped)
	} else {
		fmt.Printf("  Messages:      %d found, %d added, %d skipped\n",
			summary.MessagesFound, summary.MessagesAdded, summary.MessagesSkipped)
	}
	fmt.Printf("  Downloaded:    %s\n", export.FormatBytesLong(summary.BytesDownloaded))
	if summary.Errors > 0 {
		fmt.Printf("  Errors:        %d\n", summary.Errors)
	}
	if summary.WasResumed {
		fmt.Printf("  (Resumed from checkpoint)\n")
	}

	// Print timing stats
	if summary.MessagesAdded > 0 {
		messagesPerSec := float64(summary.MessagesAdded) / summary.Duration.Seconds()
		fmt.Printf("  Rate:          %.1f messages/sec\n", messagesPerSec)
	}

	elapsed := time.Since(startTime)
	logger.Info("sync completed",
		"identifier", displayID,
		"messages_added", summary.MessagesAdded,
		"elapsed", elapsed,
	)

	return nil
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
func buildSyncQuery() string {
	parts := []string{}

	if syncAfter != "" {
		parts = append(parts, "after:"+syncAfter)
	}
	if syncBefore != "" {
		parts = append(parts, "before:"+syncBefore)
	}
	if syncQuery != "" {
		parts = append(parts, syncQuery)
	}

	result := ""
	var resultSb447 strings.Builder
	for i, p := range parts {
		if i > 0 {
			resultSb447.WriteString(" ")
		}
		resultSb447.WriteString(p)
	}
	result += resultSb447.String()
	return result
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
	syncFullCmd.Flags().StringVar(&syncOperationID, "sync-operation-id", "", "Attribute runs to a daemon sync operation")
	_ = syncFullCmd.Flags().MarkHidden("sync-operation-id")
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
