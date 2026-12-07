package cmd

import (
	"bufio"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/beeper"
	"go.kenn.io/msgvault/internal/circleback"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/discord"
	imaplib "go.kenn.io/msgvault/internal/imap"
	"go.kenn.io/msgvault/internal/inline"
	matrixsource "go.kenn.io/msgvault/internal/matrix"
	"go.kenn.io/msgvault/internal/microsoft"
	"go.kenn.io/msgvault/internal/mscalendar"
	"go.kenn.io/msgvault/internal/oauth"
	"go.kenn.io/msgvault/internal/plaud"
	"go.kenn.io/msgvault/internal/slack"
	"go.kenn.io/msgvault/internal/sourceops"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/telegramsync"
)

const (
	removeAccountCommandName   = "remove-account"
	removeAccountConfirmedFlag = "confirmed"
)

// removeAccountAfterCascadeHook pauses tests after the database mutation and
// before the cache rebuild.
var removeAccountAfterCascadeHook func()

// removeAccountBeforeDiscordLifecycleLockHook lets tests observe that store
// initialization has finished before the Discord credential lifecycle lock is
// acquired.
var removeAccountBeforeDiscordLifecycleLockHook func()

func newRemoveAccountCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   removeAccountCommandName + " [account]",
		Short: "Remove an account and all its data",
		Long: `Remove an account and all associated messages, labels, and sync data
from the local database. This is irreversible.

If the same identifier exists for multiple source types (e.g., gmail
and mbox), use --type to specify which one to remove.

The Parquet analytics cache is rebuilt automatically because it is shared
across accounts.

Attachment files on disk that are not shared with another account are deleted.
Shared attachments (same content hash across multiple accounts) are kept.
Unique packed attachments become unreachable immediately; their immutable pack
bytes are reclaimed by attachment maintenance.

Examples:
  msgvault remove-account you@gmail.com
  msgvault remove-account you@gmail.com --yes
  msgvault remove-account you@gmail.com --type mbox`,
		Args: cobra.MaximumNArgs(1),
		RunE: runRemoveAccount,
	}
	cmd.Flags().BoolP("yes", "y", false, "Skip confirmation prompt")
	cmd.Flags().Bool("dry-run", false, "Check removal eligibility without deleting data")
	cmd.Flags().Bool(removeAccountConfirmedFlag, false, "Internal: confirmation was already accepted by the frontend CLI")
	if err := cmd.Flags().MarkHidden(removeAccountConfirmedFlag); err != nil {
		panic(err)
	}
	cmd.Flags().String(
		"type", "",
		"Source type to remove (gmail, mbox, etc.)",
	)
	cmd.Flags().Int64("source-id", 0, "Exact source ID to remove")
	return cmd
}

func runRemoveAccount(cmd *cobra.Command, args []string) error {
	if !isDaemonCLISubprocess() {
		return runRemoveAccountHTTP(cmd, args)
	}
	return runRemoveAccountLocal(cmd, args)
}

func runRemoveAccountHTTP(cmd *cobra.Command, args []string) error {
	if _, err := removeAccountSelector(cmd, args); err != nil {
		return usageErr(cmd, err)
	}
	yes, err := cmd.Flags().GetBool("yes")
	if err != nil {
		return fmt.Errorf("read --yes flag: %w", err)
	}
	dryRun, err := cmd.Flags().GetBool("dry-run")
	if err != nil {
		return fmt.Errorf("read --dry-run flag: %w", err)
	}
	if dryRun {
		return runDaemonCLICommandHTTPFromCobra(cmd, args)
	}
	if !yes {
		dryRunFlag := cmd.Flags().Lookup("dry-run")
		changed := dryRunFlag.Changed
		if err := cmd.Flags().Set("dry-run", "true"); err != nil {
			return fmt.Errorf("prepare removal preflight: %w", err)
		}
		preflightErr := runDaemonCLICommandHTTPFromCobra(cmd, args)
		resetErr := cmd.Flags().Set("dry-run", "false")
		dryRunFlag.Changed = changed
		if err := errors.Join(preflightErr, resetErr); err != nil {
			return err
		}
		ok, err := confirmRemoveAccount(cmd.InOrStdin(), cmd.OutOrStdout())
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
		if err := cmd.Flags().Set(removeAccountConfirmedFlag, "true"); err != nil {
			return fmt.Errorf("set --%s after confirmation: %w", removeAccountConfirmedFlag, err)
		}
	}
	return runDaemonCLICommandHTTPFromCobra(cmd, args)
}

func confirmRemoveAccount(r io.Reader, w io.Writer) (bool, error) {
	_, _ = fmt.Fprint(w, "\nRemove this account and all its data? [y/N] ")
	scanner := bufio.NewScanner(r)
	if !scanner.Scan() {
		if err := scanner.Err(); err != nil {
			return false, fmt.Errorf("read confirmation: %w", err)
		}
		return false, errors.New("no confirmation input (stdin closed); use --yes")
	}
	answer := strings.TrimSpace(strings.ToLower(scanner.Text()))
	if !isYesAnswer(answer) {
		_, _ = fmt.Fprintln(w, "Aborted.")
		return false, nil
	}
	return true, nil
}

func runRemoveAccountLocal(cmd *cobra.Command, args []string) error {
	return runRemoveAccountLocalWithCredentialLock(cmd, args, false)
}

func runRemoveAccountLocalWithCredentialLock(cmd *cobra.Command, args []string, credentialLockHeld bool) error {
	state := invocationFromCommand(cmd)
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	cfg := state.cfg
	yes, err := cmd.Flags().GetBool("yes")
	if err != nil {
		return fmt.Errorf("read --yes flag: %w", err)
	}
	confirmed, err := cmd.Flags().GetBool(removeAccountConfirmedFlag)
	if err != nil {
		return fmt.Errorf("read --%s flag: %w", removeAccountConfirmedFlag, err)
	}
	selector, err := removeAccountSelector(cmd, args)
	if err != nil {
		return usageErr(cmd, err)
	}

	// A Matrix or Telegram account is removed under its credential lock. The
	// lock is taken once the archive is closed, and the removal runs again.
	var underCredentialLock func(remove func() error) error
	err = withArchive(cmd.Context(), state, func(_ context.Context, archive writableStore) error {
		s := archive.Store
		source, err := sourceops.ResolveExactOne(s, selector)
		if err != nil {
			return err
		}
		if err := s.CheckSourceRemovalAllowedContext(cmd.Context(), source.ID); err != nil {
			return err
		}
		dryRun, err := cmd.Flags().GetBool("dry-run")
		if err != nil {
			return fmt.Errorf("read --dry-run flag: %w", err)
		}
		if dryRun {
			active, err := s.GetActiveSync(source.ID)
			if err != nil && !errors.Is(err, store.ErrSyncRunNotFound) {
				return err
			}
			if active != nil && !yes {
				return fmt.Errorf("account %s has an active sync in progress; use --yes to force removal", source.Identifier)
			}
			return nil
		}
		if source.SourceType == sourceTypeMatrix && !credentialLockHeld {
			underCredentialLock = func(remove func() error) error {
				return matrixsource.WithCredentialLifecycleLock(cfg.TokensDir(), remove)
			}
			return nil
		}
		if source.SourceType == telegramsync.SourceType && !credentialLockHeld {
			userID, err := telegramsync.ParseIdentifier(source.Identifier)
			if err != nil {
				return err
			}
			underCredentialLock = func(remove func() error) error {
				return telegramsync.WithSessionLock(cmd.Context(), cfg.TokensDir(), userID, remove)
			}
			return nil
		}
		return removeResolvedAccount(cmd, state, s, source, yes, confirmed)
	})
	if err != nil || underCredentialLock == nil {
		return err
	}
	return underCredentialLock(func() error {
		return runRemoveAccountLocalWithCredentialLock(cmd, args, true)
	})
}

// removeResolvedAccount removes source and its data from the open archive s.
func removeResolvedAccount(
	cmd *cobra.Command, state *invocation, s *store.Store, source *store.Source, yes, confirmed bool,
) (retErr error) {
	cfg := state.cfg
	logger := state.logger
	email := source.Identifier

	activeSync, err := s.GetActiveSync(source.ID)
	if err != nil && !errors.Is(err, store.ErrSyncRunNotFound) {
		return fmt.Errorf("check active sync: %w", err)
	}
	if activeSync != nil && !yes {
		return fmt.Errorf(
			"account %s has an active sync in progress\n"+
				"Use --yes to force removal", email,
		)
	}
	msgCount, err := s.CountMessagesForSource(source.ID)
	if err != nil {
		return fmt.Errorf("count messages: %w", err)
	}

	fmt.Printf("Account:  %s\n", email)
	fmt.Printf("Type:     %s\n", source.SourceType)
	fmt.Printf("Messages: %s\n", formatCount(msgCount))

	if !yes && !confirmed {
		fmt.Print("\nRemove this account and all its data? [y/N] ")
		scanner := bufio.NewScanner(os.Stdin)
		if !scanner.Scan() {
			if err := scanner.Err(); err != nil {
				return fmt.Errorf("read confirmation: %w", err)
			}
			return errors.New("no confirmation input (stdin closed); use --yes")
		}
		answer := strings.TrimSpace(strings.ToLower(scanner.Text()))
		if !isYesAnswer(answer) {
			fmt.Println("Aborted.")
			return nil
		}
	}

	// Keep the source row until the dedicated Matrix device is revoked. A
	// transient homeserver failure must leave both the source and credentials
	// available so remove-account can be retried. If a previous attempt revoked
	// the device but failed later in the local cascade, the missing credential
	// is treated as an already-completed revocation.
	if source.SourceType == sourceTypeMatrix {
		// The credential lifecycle lock has already waited for Matrix sync.
		// Keep execution ownership until the cascade commits so a merge cannot
		// make this source ineligible while the remote logout is in flight.
		release, err := s.AcquireSourceRemovalLockContext(cmd.Context(), source.ID)
		if err != nil {
			return fmt.Errorf("prepare Matrix account removal: %w", err)
		}
		defer func() { retErr = errors.Join(retErr, release()) }()
		if err := revokeMatrixCredentials(cmd.Context(), cfg.TokensDir(), source.Identifier); err != nil {
			return fmt.Errorf("revoke Matrix device (account was not removed): %w", err)
		}
	}

	if source.SourceType == telegramsync.SourceType {
		release, err := s.AcquireSourceRemovalLockContext(cmd.Context(), source.ID)
		if err != nil {
			return fmt.Errorf("prepare Telegram account removal: %w", err)
		}
		defer func() { retErr = errors.Join(retErr, release()) }()
		if err := revokeTelegramSession(cmd.Context(), cfg.TokensDir(), source.Identifier); err != nil {
			return fmt.Errorf("log out Telegram session (account was not removed): %w", err)
		}
	}

	// Collect attachment paths unique to this source before the cascade deletes them.
	attachmentPaths, err := s.AttachmentPathsUniqueToSource(source.ID)
	if err != nil {
		return fmt.Errorf("collect attachment paths: %w", err)
	}

	isSQLite := !store.IsPostgresURL(cfg.DatabaseDSN())
	var unlockCache func() error
	if isSQLite {
		unlockCache, err = lockCacheAndInvalidateSyncState(s, cfg.AnalyticsDir())
		if err != nil {
			return fmt.Errorf("protect analytics cache for account removal: %w", err)
		}
	}

	// RemoveSourceSerialized runs the active-sync check and the cascade
	// under a single exclusive write lock. StartSync blocks on that lock,
	// so a sync started between our check and the delete is either seen
	// as active (we skip file deletion) or fails after we commit because
	// the source is gone.
	var (
		hadActiveSync         bool
		packedMappingsRemoved int64
		removeErr             error
	)
	if source.SourceType == sourceTypeDiscord {
		discordTokens := discord.NewTokenManager(cfg.TokensDir())
		if removeAccountBeforeDiscordLifecycleLockHook != nil {
			removeAccountBeforeDiscordLifecycleLockHook()
		}
		removeErr = discordTokens.WithLifecycleLock(func() error {
			lockedSource, lookupErr := s.GetSourceByID(source.ID)
			if lookupErr != nil {
				return fmt.Errorf("reload Discord source under credential lifecycle lock: %w", lookupErr)
			}
			var discordCredential *discord.TokenRecord
			record, resolveErr := discordTokens.Resolve(sourceOAuthApp(lockedSource))
			if resolveErr != nil {
				fmt.Fprintf(os.Stderr,
					"Warning: could not resolve Discord credential before source removal; token files will be preserved: %v\n",
					resolveErr,
				)
			} else {
				discordCredential = &record
			}

			var cascadeErr error
			hadActiveSync, packedMappingsRemoved, cascadeErr = s.RemoveSourceSerialized(cmd.Context(), source.ID)
			if cascadeErr != nil {
				return cascadeErr
			}
			removeDiscordCredentialAfterCascade(s, discordTokens, discordCredential, hadActiveSync)
			return nil
		})
	} else {
		hadActiveSync, packedMappingsRemoved, removeErr = s.RemoveSourceSerialized(cmd.Context(), source.ID)
	}

	refreshCache := func() error {
		if !isSQLite {
			return nil
		}
		if removeAccountAfterCascadeHook != nil {
			removeAccountAfterCascadeHook()
		}
		fmt.Println("\nRebuilding analytics cache...")
		_, refreshErr := buildCacheLocked(
			cmd.Context(),
			cfg.DatabaseDSN(),
			cfg.AnalyticsDir(),
			true,
			false,
			analyticsBuilderOverrides(cfg.Analytics),
		)
		return errors.Join(
			refreshErr,
			wrapError(unlockCache(), "release analytics cache lock"),
		)
	}
	if removeErr != nil {
		cacheRefreshErr := refreshCache()
		return errors.Join(
			fmt.Errorf("remove account: %w", removeErr),
			wrapError(cacheRefreshErr, "restore analytics cache after failed account removal"),
		)
	}

	var deletedFiles, preservedFiles int
	switch {
	case hadActiveSync:
		if len(attachmentPaths) > 0 {
			fmt.Fprintf(os.Stderr,
				"Warning: a sync is in progress; "+
					"attachment files were not deleted.\n"+
					"Orphaned files may remain in %s\n",
				cfg.AttachmentsDir(),
			)
		}
	default:
		deletedFiles, preservedFiles = deleteOrphanedAttachmentFiles(
			cmd.Context(), s, attachmentPaths, cfg.AttachmentsDir(),
		)
	}

	// Remove credentials for the source type.
	switch source.SourceType {
	case sourceTypeGmail:
		remaining, listErr := s.ListSources(sourceTypeGmail)
		remainingEmails := make([]string, 0, len(remaining))
		for _, remainingSource := range remaining {
			remainingEmails = append(remainingEmails, remainingSource.Identifier)
		}
		tokenManager := oauth.NewStoredTokenManager(cfg.TokensDir(), cfg.OAuth.Tokens)
		grantInUse, grantErr := tokenManager.EquivalentGrantInUse(cmd.Context(), source.Identifier, remainingEmails)
		listErr = errors.Join(listErr, grantErr)
		grantInUse = grantInUse || listErr != nil
		if listErr != nil {
			fmt.Fprintf(os.Stderr,
				"Warning: could not check remaining Gmail accounts; Google grant was not revoked: %v\n",
				listErr,
			)
		}
		// Revoke the grant at Google before deleting the local file, so
		// copies of the refresh token do not outlive the account — a later
		// re-add (read-only or otherwise) has no way to know this grant
		// ever existed. Best-effort, matching the Microsoft path: the
		// credential may already be dead, and removal must still complete.
		// Keep a shared grant while an equivalent Gmail source still uses it.
		if !grantInUse {
			if err := tokenManager.RevokeToken(cmd.Context(), source.Identifier); err != nil &&
				!errors.Is(err, os.ErrNotExist) &&
				!errors.Is(err, oauth.ErrRevokeCredentialInvalid) {
				fmt.Fprintf(os.Stderr,
					"Warning: could not revoke Google grant for %s (revoke it at "+
						"https://myaccount.google.com/permissions): %v\n",
					source.Identifier, err,
				)
			}
		}
		if err := tokenManager.DeleteToken(cmd.Context(), source.Identifier); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: could not remove Google token: %v\n", err)
		}
	case sourceTypeTeams:
		graphMgr := microsoft.NewGraphManager(
			cfg.Microsoft.ClientID,
			cfg.Microsoft.EffectiveTenantID(),
			cfg.Microsoft.EffectiveRedirectURI(),
			cfg.TokensDir(),
			logger,
		)
		if err := graphMgr.DeleteToken(source.Identifier); err != nil {
			fmt.Fprintf(os.Stderr,
				"Warning: could not remove Microsoft Graph token: %v\n", err,
			)
		}
	case sourceTypeMSMail:
		if err := removeMicrosoftMailTokens(s, cfg, logger, source, source.Identifier, true); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: could not remove Microsoft Graph mail token: %v\n", err)
		}
	case mscalendar.SourceType:
		// One token serves every calendar of the account. Keep it while
		// another of its calendars remains.
		var calCfg struct {
			AccountEmail string `json:"account_email"`
		}
		_ = json.Unmarshal([]byte(source.SyncConfig.String), &calCfg)
		remaining, lerr := s.GetSourcesByTypeAndAccount(mscalendar.SourceType, calCfg.AccountEmail)
		switch {
		case lerr != nil:
			fmt.Fprintf(os.Stderr, "Warning: could not check remaining Microsoft calendars: %v\n", lerr)
		case calCfg.AccountEmail != "" && len(remaining) == 0:
			if err := newGraphCalendarManager(state).DeleteToken(calCfg.AccountEmail); err != nil {
				fmt.Fprintf(os.Stderr, "Warning: could not remove Microsoft Graph calendar token: %v\n", err)
			}
		}
	case sourceTypeDiscord:
		// Discord credential cleanup is part of the lifecycle-locked cascade
		// above so a concurrent guild registration cannot lose its bot token.
	case sourceTypeBeeper:
		// The token is shared by every Beeper network-account source; only
		// remove it when the last one is gone. The source row was already
		// removed above, so any remaining rows belong to other accounts.
		remaining, lerr := s.ListSources(sourceTypeBeeper)
		if lerr != nil {
			fmt.Fprintf(os.Stderr,
				"Warning: could not check remaining beeper sources: %v\n", lerr,
			)
		} else if len(remaining) == 0 {
			if err := beeper.DeleteToken(cfg.TokensDir()); err != nil {
				fmt.Fprintf(os.Stderr,
					"Warning: could not remove Beeper token: %v\n", err,
				)
			}
		}
	case sourceTypeMatrix:
		// The dedicated device and local credential were revoked before the
		// source cascade so a remote failure could abort removal safely.
	case sourceTypeSlack:
		if teamID, userID, ok := splitSlackIdentifier(source.Identifier); ok {
			if err := slack.DeleteToken(cfg.TokensDir(), teamID, userID); err != nil {
				fmt.Fprintf(os.Stderr,
					"Warning: could not remove Slack token: %v\n", err,
				)
			}
		}
	case sourceTypePlaud:
		mgr := plaud.NewManager("", cfg.TokensDir(), logger)
		if err := mgr.DeleteToken(source.Identifier); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: could not remove Plaud token: %v\n", err)
		}
	case sourceTypeCircleback:
		circlebackMgr := circleback.NewManager("", cfg.TokensDir(), logger)
		if err := circlebackMgr.DeleteToken(source.Identifier); err != nil {
			fmt.Fprintf(os.Stderr,
				"Warning: could not remove Circleback token: %v\n", err,
			)
		}
	case sourceTypeInline:
		if err := inline.NewOAuthManager("", cfg.TokensDir(), logger).DeleteToken(source.Identifier); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: could not remove Inline OAuth credentials: %v\n", err)
		}
	case sourceTypeIMAP:
		if source.SyncConfig.Valid && source.SyncConfig.String != "" {
			imapCfg, parseErr := imaplib.ConfigFromJSON(source.SyncConfig.String)
			if parseErr == nil {
				switch imapCfg.EffectiveAuthMethod() {
				case imaplib.AuthXOAuth2:
					if err := removeMicrosoftMailTokens(s, cfg, logger, source, imapCfg.Username, false); err != nil {
						fmt.Fprintf(os.Stderr, "Warning: could not remove Microsoft token: %v\n", err)
					}
				default:
					credPath := imaplib.CredentialsPath(
						cfg.TokensDir(), source.Identifier,
					)
					if err := os.Remove(credPath); err != nil && !os.IsNotExist(err) {
						fmt.Fprintf(os.Stderr,
							"Warning: could not remove credentials file %s: %v\n",
							credPath, err,
						)
					}
				}
			}
		} else {
			// No sync_config — try removing credential file as fallback.
			credPath := imaplib.CredentialsPath(
				cfg.TokensDir(), source.Identifier,
			)
			if err := os.Remove(credPath); err != nil && !os.IsNotExist(err) {
				fmt.Fprintf(os.Stderr,
					"Warning: could not remove credentials file %s: %v\n",
					credPath, err,
				)
			}
		}
	}

	// DuckDB's sqlite_scanner embeds a separate SQLite library. On macOS,
	// loading it while this Store remains open can leave the Store with a stale
	// WAL view. Finish every cleanup that queries the Store before rebuilding
	// the analytics cache. The command runs in a short-lived subprocess, so it
	// performs no further database work after the rebuild.
	cacheRefreshErr := refreshCache()
	if cacheRefreshErr != nil {
		return fmt.Errorf(
			"account was removed, but analytics cache refresh failed: %w",
			cacheRefreshErr,
		)
	}

	fmt.Printf("\nAccount %s removed.\n", email)
	if deletedFiles > 0 {
		fmt.Printf("Deleted %d attachment file(s) from disk.\n", deletedFiles)
	}
	if preservedFiles > 0 {
		fmt.Printf(
			"Preserved %d attachment file(s) shared with other accounts.\n",
			preservedFiles,
		)
	}
	if packedMappingsRemoved > 0 {
		fmt.Printf(
			"Removed %d packed blob mapping(s); physical pack bytes will be reclaimed by repack.\n",
			packedMappingsRemoved,
		)
	}
	return nil
}

func removeDiscordCredentialAfterCascade(
	s *store.Store,
	manager *discord.TokenManager,
	removedCredential *discord.TokenRecord,
	hadActiveSync bool,
) {
	if manager == nil || removedCredential == nil {
		return
	}
	if hadActiveSync {
		fmt.Fprintln(os.Stderr,
			"Warning: Discord credential was preserved because the removed source had an active sync")
		return
	}
	remaining, err := s.ListSources(sourceTypeDiscord)
	if err != nil {
		fmt.Fprintf(os.Stderr,
			"Warning: could not check remaining Discord sources; credential was preserved: %v\n", err)
		return
	}
	for _, source := range remaining {
		record, resolveErr := manager.Resolve(sourceOAuthApp(source))
		if resolveErr != nil {
			fmt.Fprintf(os.Stderr,
				"Warning: could not resolve remaining Discord source %s; credential was preserved: %v\n",
				source.Identifier, resolveErr,
			)
			return
		}
		if record.BotUserID == removedCredential.BotUserID {
			return
		}
	}
	if err := manager.Delete(removedCredential.BotUserID); err != nil {
		fmt.Fprintf(os.Stderr,
			"Warning: could not remove Discord credential: %v\n", err)
	}
}

func revokeMatrixCredentials(ctx context.Context, tokensDir, userID string) error {
	// An unfinished add-matrix renewal holds a second live device.
	pending, hasPending, err := matrixsource.LoadPendingCredentials(tokensDir, userID)
	if err != nil {
		return err
	}
	if hasPending {
		if err := logoutMatrixDevice(ctx, pending); err != nil {
			return err
		}
		if err := matrixsource.DeletePendingCredentials(tokensDir, userID); err != nil {
			return fmt.Errorf("remove pending Matrix credentials: %w", err)
		}
	}
	exists, err := matrixsource.CredentialsExist(tokensDir, userID)
	if err != nil {
		return err
	}
	if !exists {
		return nil
	}
	creds, err := matrixsource.LoadCredentials(tokensDir, userID)
	if err != nil {
		return fmt.Errorf("load Matrix credentials: %w", err)
	}
	if err := logoutMatrixDevice(ctx, creds); err != nil {
		return err
	}
	if err := matrixsource.DeleteCredentials(tokensDir, userID); err != nil {
		return fmt.Errorf("remove Matrix credentials: %w", err)
	}
	return nil
}

var telegramLogOut = telegramsync.LogOut

func revokeTelegramSession(ctx context.Context, tokensDir, identifier string) error {
	userID, err := telegramsync.ParseIdentifier(identifier)
	if err != nil {
		return err
	}
	// An unfinished add-telegram replacement may hold a second live session.
	pending, hasPending, err := telegramsync.LoadPendingCredentials(tokensDir, userID)
	if err != nil {
		return err
	}
	if hasPending {
		logoutCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		err := telegramLogOut(logoutCtx, pending, Version)
		cancel()
		if err != nil {
			return err
		}
		if err := telegramsync.DeletePendingCredentials(tokensDir, userID); err != nil {
			return fmt.Errorf("remove pending Telegram credentials: %w", err)
		}
	}
	creds, err := telegramsync.LoadCredentials(tokensDir, userID)
	if errors.Is(err, telegramsync.ErrNoCredentials) {
		return nil
	}
	if err != nil {
		return err
	}
	// Removal must not stop between the remote logout and the local delete.
	logoutCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	if err := telegramLogOut(logoutCtx, creds, Version); err != nil {
		return err
	}
	if err := telegramsync.DeleteCredentials(tokensDir, userID); err != nil {
		return fmt.Errorf("remove Telegram credentials: %w", err)
	}
	return nil
}

func logoutMatrixDevice(ctx context.Context, creds matrixsource.Credentials) error {
	logoutCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := matrixsource.Logout(logoutCtx, creds); err != nil && !matrixsource.IsUnknownToken(err) {
		return fmt.Errorf("log out Matrix device %s: %w", creds.DeviceID, err)
	}
	return nil
}

// Account cleanup holds the write lock so a sync cannot reference a candidate during removal.
func deleteOrphanedAttachmentFiles(
	ctx context.Context,
	s *store.Store,
	paths []string,
	attachmentsDir string,
) (deleted, preserved int) {
	if len(paths) == 0 {
		return 0, 0
	}

	lockErr := s.WithExclusiveLock(ctx, func() error {
		// Catch a sync started after source deletion released its lock.
		running, err := s.HasAnyActiveSync(ctx)
		if err != nil {
			fmt.Fprintf(os.Stderr,
				"Warning: could not check for active syncs: %v; "+
					"attachment files were not deleted.\n"+
					"Orphaned files may remain in %s\n",
				err, attachmentsDir,
			)
			return nil
		}
		if running {
			fmt.Fprintf(os.Stderr,
				"Warning: a sync is in progress; "+
					"attachment files were not deleted.\n"+
					"Orphaned files may remain in %s\n",
				attachmentsDir,
			)
			return nil
		}

		candidates := make([]attachmentFileCandidate, 0, len(paths))
		for _, path := range paths {
			candidates = append(candidates, attachmentFileCandidate{path: path})
		}
		counts, cleanupErr := sweepAttachmentCandidates(context.WithoutCancel(ctx), s, attachmentsDir, candidates, os.Remove)
		deleted, preserved = counts.removed+counts.missing, counts.preserved
		if cleanupErr != nil {
			fmt.Fprintf(os.Stderr, "Warning: could not remove %d attachment file(s) from disk: %v\n",
				len(paths)-deleted-preserved, cleanupErr)
		}
		return nil
	})
	if lockErr != nil {
		fmt.Fprintf(os.Stderr,
			"Warning: could not acquire exclusive lock; "+
				"skipping file deletion: %v\n"+
				"Orphaned files may remain in %s\n",
			lockErr, attachmentsDir,
		)
	}
	return deleted, preserved
}

// resolveSource finds the unique source for the given identifier.
// If multiple source types share the identifier, sourceType is
// required to disambiguate.
func resolveSource(
	s *store.Store, identifier, sourceType string,
) (*store.Source, error) {
	return sourceops.ResolveExactOne(s, sourceops.Selector{
		Account: identifier, SourceType: sourceType,
	})
}

func removeAccountSelector(cmd *cobra.Command, args []string) (sourceops.Selector, error) {
	sourceID, err := cmd.Flags().GetInt64("source-id")
	if err != nil {
		return sourceops.Selector{}, fmt.Errorf("read --source-id flag: %w", err)
	}
	sourceType, err := cmd.Flags().GetString("type")
	if err != nil {
		return sourceops.Selector{}, fmt.Errorf("read --type flag: %w", err)
	}
	account := ""
	if len(args) == 1 {
		account = args[0]
	}
	sourceIDSet := cmd.Flags().Changed("source-id")
	switch {
	case sourceIDSet && sourceID <= 0:
		return sourceops.Selector{}, errors.New("source ID must be positive")
	case sourceIDSet && account != "":
		return sourceops.Selector{}, errors.New("account and source ID are mutually exclusive")
	case sourceIDSet && sourceType != "":
		return sourceops.Selector{}, errors.New("source type and source ID are mutually exclusive")
	case !sourceIDSet && account == "":
		return sourceops.Selector{}, errors.New("account or source ID is required")
	}
	return sourceops.Selector{
		Account: account, SourceID: sourceID, SourceIDSet: sourceIDSet, SourceType: sourceType,
	}, nil
}

func init() {
	rootCmd.AddCommand(newRemoveAccountCmd())
}

func removeMicrosoftMailTokens(s *store.Store, cfg *config.Config, logger *slog.Logger, source *store.Source, email string, graph bool) error {
	dirs := []string{cfg.TokensDir()}
	root := filepath.Join(cfg.TokensDir(), "microsoft-apps")
	entries, err := os.ReadDir(root)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("list Microsoft token directories: %w", err)
	}
	for _, entry := range entries {
		if entry.IsDir() {
			dirs = append(dirs, filepath.Join(root, entry.Name()))
		}
	}
	var current *microsoft.Manager
	if !graph {
		current, _ = newMicrosoftIMAPManager(cfg, logger, source)
	}
	for _, dir := range dirs {
		path := microsoftTokenPath(dir, email, graph)
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return err
		}
		used, err := microsoftMailTokenInUse(s, cfg, email, path, graph)
		if err != nil {
			return err
		}
		if used {
			continue
		}
		if current != nil && filepath.Clean(current.TokenPath(email)) == filepath.Clean(path) {
			err = current.DeleteToken(email)
		} else {
			err = os.Remove(path)
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func microsoftMailTokenInUse(s *store.Store, cfg *config.Config, email, tokenPath string, graph bool) (bool, error) {
	typ := sourceTypeIMAP
	if graph {
		typ = sourceTypeMSMail
	}
	sources, err := s.ListSources(typ)
	if err != nil {
		return false, fmt.Errorf("check remaining Microsoft sources: %w", err)
	}
	for _, source := range sources {
		if source.MergedIntoSourceID != 0 {
			continue
		}
		used, err := microsoftSourceUsesToken(cfg, source, email, tokenPath, graph)
		if err != nil || used {
			return used, err
		}
	}
	return false, nil
}

func microsoftSourceUsesToken(cfg *config.Config, source *store.Source, email, tokenPath string, graph bool) (bool, error) {
	username := source.Identifier
	if !graph {
		imapCfg, err := imaplib.ConfigFromJSON(source.SyncConfig.String)
		if !source.SyncConfig.Valid || err != nil {
			parsed, parseErr := imaplib.ParseIdentifier(source.Identifier)
			if parseErr == nil && !strings.EqualFold(parsed.Username, email) {
				return false, nil
			}
			return false, fmt.Errorf("cannot read IMAP authentication configuration for %s", source.Identifier)
		}
		if imapCfg.EffectiveAuthMethod() != imaplib.AuthXOAuth2 {
			return false, nil
		}
		username = imapCfg.Username
	}
	if !strings.EqualFold(filepath.Base(tokenPath), filepath.Base(microsoftTokenPath(filepath.Dir(tokenPath), username, graph))) {
		return false, nil
	}
	_, dir, err := microsoftMailApp(cfg, sourceOAuthApp(source))
	if err != nil {
		return false, err
	}
	return sameMicrosoftTokenFile(tokenPath, microsoftTokenPath(dir, username, graph))
}

func microsoftTokenPath(dir, email string, graph bool) string {
	if graph {
		return microsoft.NewGraphMailManager("", "", "", dir, nil).TokenPath(email)
	}
	return microsoft.NewManager("", "", "", dir, nil).TokenPath(email)
}

func sameMicrosoftTokenFile(first, second string) (bool, error) {
	if filepath.Clean(first) == filepath.Clean(second) {
		return true, nil
	}
	firstInfo, err := os.Stat(first)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	secondInfo, err := os.Stat(second)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return os.SameFile(firstInfo, secondInfo), nil
}
