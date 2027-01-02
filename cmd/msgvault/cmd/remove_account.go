package cmd

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/beeper/desktop"
	"go.kenn.io/msgvault/internal/cachebuild"
	"go.kenn.io/msgvault/internal/circleback"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/discord"
	imaplib "go.kenn.io/msgvault/internal/imap"
	"go.kenn.io/msgvault/internal/inline"
	matrixsource "go.kenn.io/msgvault/internal/matrix"
	"go.kenn.io/msgvault/internal/mediapurge"
	"go.kenn.io/msgvault/internal/microsoft"
	"go.kenn.io/msgvault/internal/mscalendar"
	"go.kenn.io/msgvault/internal/plaud"
	"go.kenn.io/msgvault/internal/slack"
	"go.kenn.io/msgvault/internal/sourceops"
	"go.kenn.io/msgvault/internal/sqliteutil"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/telegramsync"
	"go.kenn.io/msgvault/internal/vector/pgvector"
	"go.kenn.io/msgvault/internal/vector/sqlitevec"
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

If deduplicate hid a copy of this account's mail in another account, removal
is refused even if that account still shows a copy.
The error gives the "msgvault deduplicate --undo" command that makes the hidden
copies visible again. Run it, then remove the account again. Use --dry-run to
check without removing anything.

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
		RunE: runRemoveAccountHTTP,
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

type removeAccountOperation struct {
	store   *store.Store
	rebuild func(context.Context) error
}

func (op removeAccountOperation) run(cmd *cobra.Command, args []string) error {
	return op.remove(cmd, args, false)
}

func (op removeAccountOperation) remove(cmd *cobra.Command, args []string, credentialLockHeld bool) (retErr error) {
	state := invocationFromCommand(cmd)
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	cfg := state.cfg
	logger := state.logger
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

	s := op.store
	source, err := sourceops.ResolveExactOneContext(cmd.Context(), s, selector)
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
		active, err := s.GetActiveSyncContext(cmd.Context(), source.ID)
		if err != nil && !errors.Is(err, store.ErrSyncRunNotFound) {
			return err
		}
		if active != nil && !yes {
			return fmt.Errorf("account %s has an active sync in progress; use --yes to force removal", source.Identifier)
		}
		return nil
	}
	if source.SourceType == sourceTypeMatrix && !credentialLockHeld {
		return matrixsource.WithCredentialLifecycleLock(cmd.Context(), cfg.TokensDir(), func() error {
			return op.remove(cmd, args, true)
		})
	}
	if source.SourceType == telegramsync.SourceType && !credentialLockHeld {
		userID, err := telegramsync.ParseIdentifier(source.Identifier)
		if err != nil {
			return err
		}
		return telegramsync.WithSessionLock(cmd.Context(), cfg.TokensDir(), userID, func() error {
			return op.remove(cmd, args, true)
		})
	}
	email := source.Identifier

	activeSync, err := s.GetActiveSyncContext(cmd.Context(), source.ID)
	if err != nil && !errors.Is(err, store.ErrSyncRunNotFound) {
		return fmt.Errorf("check active sync: %w", err)
	}
	if activeSync != nil && !yes {
		return fmt.Errorf(
			"account %s has an active sync in progress\n"+
				"Use --yes to force removal", email,
		)
	}
	msgCount, err := s.CountMessagesForSourceContext(cmd.Context(), source.ID)
	if err != nil {
		return fmt.Errorf("count messages: %w", err)
	}

	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Account:  %s\n", email)
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Type:     %s\n", source.SourceType)
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Messages: %s\n", formatCount(msgCount))

	if !yes && !confirmed {
		confirmed, err := confirmRemoveAccount(cmd.InOrStdin(), cmd.OutOrStdout())
		if err != nil || !confirmed {
			return err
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
	attachmentPaths, err := s.AttachmentPathsUniqueToSourceContext(cmd.Context(), source.ID)
	if err != nil {
		return fmt.Errorf("collect attachment paths: %w", err)
	}

	isSQLite := !s.IsPostgreSQL()
	var unlockCache func() error
	if isSQLite {
		unlockCache, err = cachebuild.LockCacheAndInvalidateSyncState(cmd.Context(), s, cfg.AnalyticsDir(), cmd.OutOrStdout())
		if err != nil {
			return fmt.Errorf("protect analytics cache for account removal: %w", err)
		}
		defer func() {
			retErr = errors.Join(retErr, cachebuild.WrapError(unlockCache(), "release analytics cache lock"))
		}()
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
		removeErr = discordTokens.WithLifecycleLock(cmd.Context(), func() error {
			lockedSource, lookupErr := s.GetSourceByIDContext(cmd.Context(), source.ID)
			if lookupErr != nil {
				return fmt.Errorf("reload Discord source under credential lifecycle lock: %w", lookupErr)
			}
			var discordCredential *discord.TokenRecord
			record, resolveErr := discordTokens.Resolve(sourceOAuthApp(lockedSource))
			if resolveErr != nil {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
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
			removeDiscordCredentialAfterCascade(cmd, s, cfg, discordTokens, discordCredential, hadActiveSync)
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
		_, _ = fmt.Fprintln(cmd.OutOrStdout(), "\nRebuilding analytics cache...")
		return op.rebuild(cmd.Context())
	}
	if removeErr != nil {
		cacheRefreshErr := refreshCache()
		return errors.Join(
			fmt.Errorf("remove account: %w", removeErr),
			cachebuild.WrapError(cacheRefreshErr, "restore analytics cache after failed account removal"),
		)
	}

	var deletedFiles, preservedFiles int
	switch {
	case hadActiveSync:
		if len(attachmentPaths) > 0 {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
				"Warning: a sync is in progress; "+
					"attachment files were not deleted.\n"+
					"Orphaned files may remain in %s\n",
				cfg.AttachmentsDir(),
			)
		}
	default:
		var warning string
		deletedFiles, preservedFiles, warning = mediapurge.AfterAccountRemoval(
			cmd.Context(), s, attachmentPaths, cfg.AttachmentsDir(),
		)
		if warning != "" {
			_, _ = fmt.Fprint(cmd.ErrOrStderr(), warning)
		}
	}

	// Remove credentials for the source type.
	switch source.SourceType {
	case sourceTypeGmail:
		removeGoogleSignIn(cmd, s, cfg, sourceTypeGmail, source.Identifier)
	case sourceTypeCalendar:
		removeGoogleSignIn(cmd, s, cfg, sourceTypeCalendar, calendarSourceAccount(source))
	case sourceTypeTeams:
		graphMgr := microsoft.NewGraphManager(
			cfg.Microsoft.ClientID,
			cfg.Microsoft.EffectiveTenantID(),
			cfg.Microsoft.EffectiveRedirectURI(),
			cfg.TokensDir(),
			logger,
		)
		if err := graphMgr.DeleteToken(source.Identifier); err != nil {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
				"Warning: could not remove Microsoft Graph token: %v\n", err,
			)
		}
	case sourceTypeMSMail:
		if err := removeMicrosoftMailTokens(cmd, s, cfg, logger, source, source.Identifier, true); err != nil {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Warning: could not remove Microsoft Graph mail token: %v\n", err)
		}
	case mscalendar.SourceType:
		removeMicrosoftCalendarSignIn(cmd, s, state, calendarSourceAccount(source))
	case sourceTypeDiscord:
		// Discord credential cleanup is part of the lifecycle-locked cascade
		// above so a concurrent guild registration cannot lose its bot token.
	case sourceTypeBeeper:
		removeBeeperSignIn(cmd, s, cfg)
	case sourceTypeMatrix:
		// The dedicated device and local credential were revoked before the
		// source cascade so a remote failure could abort removal safely.
	case sourceTypeSlack:
		if teamID, userID, ok := slack.SplitIdentifier(source.Identifier); ok {
			if err := slack.DeleteToken(cfg.TokensDir(), teamID, userID); err != nil {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
					"Warning: could not remove Slack token: %v\n", err,
				)
			}
		}
	case sourceTypePlaud:
		mgr := plaud.NewManager("", cfg.TokensDir(), logger)
		if err := mgr.DeleteToken(source.Identifier); err != nil {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Warning: could not remove Plaud token: %v\n", err)
		}
	case sourceTypeCircleback:
		circlebackMgr := circleback.NewManager("", cfg.TokensDir(), logger)
		if err := circlebackMgr.DeleteToken(source.Identifier); err != nil {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
				"Warning: could not remove Circleback token: %v\n", err,
			)
		}
	case sourceTypeInline:
		if err := inline.NewOAuthManager("", cfg.TokensDir(), logger).DeleteToken(source.Identifier); err != nil {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Warning: could not remove Inline OAuth credentials: %v\n", err)
		}
	case sourceTypeIMAP:
		if source.SyncConfig.Valid && source.SyncConfig.String != "" {
			imapCfg, parseErr := imaplib.ConfigFromJSON(source.SyncConfig.String)
			if parseErr == nil {
				switch imapCfg.EffectiveAuthMethod() {
				case imaplib.AuthXOAuth2:
					if err := removeMicrosoftMailTokens(cmd, s, cfg, logger, source, imapCfg.Username, false); err != nil {
						_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Warning: could not remove Microsoft token: %v\n", err)
					}
				default:
					credPath := imaplib.CredentialsPath(
						cfg.TokensDir(), source.Identifier,
					)
					if err := os.Remove(credPath); err != nil && !os.IsNotExist(err) {
						_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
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
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
					"Warning: could not remove credentials file %s: %v\n",
					credPath, err,
				)
			}
		}
	}

	// Once the source cascade has committed, vector pruning must finish even if
	// the caller cancels so stale vectors cannot match later reused SQLite IDs.
	vectorPruneCtx, cancelVectorPrune := context.WithTimeout(context.WithoutCancel(cmd.Context()), 5*time.Minute)
	prunedVectors, vectorPruneErr := pruneOrphanVectorsAfterAccountRemoval(vectorPruneCtx, s, cfg)
	cancelVectorPrune()
	cacheRefreshErr := refreshCache()
	if vectorPruneErr != nil || cacheRefreshErr != nil {
		var postErr error
		if vectorPruneErr != nil {
			postErr = errors.Join(postErr, fmt.Errorf(
				"account was removed, but vector cleanup failed (run `msgvault embeddings prune` to retry): %w",
				vectorPruneErr,
			))
		}
		if cacheRefreshErr != nil {
			postErr = errors.Join(postErr, fmt.Errorf(
				"account was removed, but analytics cache refresh failed: %w",
				cacheRefreshErr,
			))
		}
		return postRemovalError{err: postErr}
	}

	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "\nAccount %s removed.\n", email)
	if prunedVectors > 0 {
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Removed %d message vector(s).\n", prunedVectors)
	}
	if deletedFiles > 0 {
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Deleted %d attachment file(s) from disk.\n", deletedFiles)
	}
	if preservedFiles > 0 {
		_, _ = fmt.Fprintf(cmd.OutOrStdout(),
			"Preserved %d attachment file(s) shared with other accounts.\n",
			preservedFiles,
		)
	}
	if packedMappingsRemoved > 0 {
		_, _ = fmt.Fprintf(cmd.OutOrStdout(),
			"Removed %d packed blob mapping(s); physical pack bytes will be reclaimed by repack.\n",
			packedMappingsRemoved,
		)
	}
	return nil
}

type postRemovalError struct {
	err error
}

func (e postRemovalError) Error() string          { return e.err.Error() }
func (e postRemovalError) Unwrap() error          { return e.err }
func (e postRemovalError) RemovalCommitted() bool { return true }

// pruneOrphanVectorsAfterAccountRemoval deletes vectors whose messages were
// removed from the archive. It opens only an existing vector store so archives
// without embeddings never create a new vectors.db file.
func pruneOrphanVectorsAfterAccountRemoval(ctx context.Context, s *store.Store, cfg *config.Config) (int64, error) {
	if s.IsPostgreSQL() {
		present, err := s.ConversationPolicyNativeVectorsPresent(ctx)
		if err != nil {
			return 0, err
		}
		if !present {
			return 0, nil
		}
		return pgvector.PruneOrphanEmbeddings(ctx, s.DB(), "")
	}
	dsn := cfg.Vector.DBPath
	if dsn == "" {
		dsn = filepath.Join(cfg.Data.DataDir, "vectors.db")
	}
	resolvedDSN, filesystemPath, err := sqliteutil.ResolveDSN(dsn)
	if err != nil {
		return 0, fmt.Errorf("resolve vector store path: %w", err)
	}
	if _, err := os.Stat(filesystemPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		return 0, fmt.Errorf("stat vector store: %w", err)
	}
	backend, err := sqlitevec.Open(ctx, sqlitevec.Options{
		Path:         resolvedDSN,
		ExistingOnly: true,
		MainPath:     cfg.DatabaseDSN(),
		MainDB:       s.DB(),
		PolicyStore:  s,
		ReadOnly:     true,
	})
	if err != nil {
		return 0, fmt.Errorf("open vector store: %w", err)
	}
	defer func() { _ = backend.Close() }()
	return backend.PruneOrphanEmbeddings(ctx)
}

func removeDiscordCredentialAfterCascade(
	cmd *cobra.Command, s *store.Store, cfg *config.Config,
	manager *discord.TokenManager,
	removedCredential *discord.TokenRecord,
	hadActiveSync bool,
) {
	if manager == nil || removedCredential == nil {
		return
	}
	if hadActiveSync {
		_, _ = fmt.Fprintln(cmd.ErrOrStderr(),
			"Warning: Discord credential was preserved because the removed source had an active sync")
		return
	}
	users, use, err := signInUsers(cmd.Context(), s, cfg, sourceTypeDiscord, "", func(user signInUser) (signInUse, error) {
		if user.kind != sourceTypeDiscord {
			return signInUnused, nil
		}
		record, err := manager.Resolve(user.app)
		if err != nil || record.BotUserID == removedCredential.BotUserID {
			return signInTokenUsed, err
		}
		return signInUnused, nil
	})
	if use != signInUnused {
		reportKeptSignIn(cmd, "Discord", "the bot", users, err)
		return
	}
	if err := manager.Delete(cmd.Context(), removedCredential.BotUserID); err != nil {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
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

func removeMicrosoftMailTokens(cmd *cobra.Command, s *store.Store, cfg *config.Config, logger *slog.Logger, source *store.Source, email string, graph bool) error {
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
		users, use, err := microsoftMailSignInUsers(cmd.Context(), s, cfg, email, path, graph)
		if use != signInUnused {
			reportKeptSignIn(cmd, "Microsoft mail", email, users, err)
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

func microsoftMailSignInUsers(ctx context.Context, s *store.Store, cfg *config.Config, email, tokenPath string, graph bool) ([]string, signInUse, error) {
	typ := sourceTypeIMAP
	if graph {
		typ = sourceTypeMSMail
	}
	return signInUsers(ctx, s, cfg, typ, email, func(user signInUser) (signInUse, error) {
		if user.kind != typ {
			return signInUnused, nil
		}
		used, err := microsoftSourceUsesToken(cfg, user.source, email, tokenPath, graph)
		if err != nil || used {
			return signInTokenUsed, err
		}
		return signInUnused, nil
	})
}

func removeMicrosoftCalendarSignIn(cmd *cobra.Command, s *store.Store, state *invocation, email string) {
	manager := newGraphCalendarManager(state)
	if _, err := os.Stat(manager.TokenPath(email)); errors.Is(err, os.ErrNotExist) {
		return
	}
	users, use, err := signInUsers(cmd.Context(), s, state.cfg, mscalendar.SourceType, email, func(user signInUser) (signInUse, error) {
		if user.kind == mscalendar.SourceType && strings.EqualFold(user.account, email) {
			return signInTokenUsed, nil
		}
		return signInUnused, nil
	})
	if use != signInUnused {
		reportKeptSignIn(cmd, "Microsoft calendar", email, users, err)
		return
	}
	if err := manager.DeleteToken(email); err != nil {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Warning: could not remove Microsoft Graph calendar token: %v\n", err)
	}
}

// removeBeeperSignIn deletes the token that every Beeper account shares.
func removeBeeperSignIn(cmd *cobra.Command, s *store.Store, cfg *config.Config) {
	users, use, err := signInUsers(cmd.Context(), s, cfg, sourceTypeBeeper, "", func(user signInUser) (signInUse, error) {
		if user.kind == sourceTypeBeeper {
			return signInTokenUsed, nil
		}
		return signInUnused, nil
	})
	if use != signInUnused {
		reportKeptSignIn(cmd, "Beeper", "Beeper Desktop", users, err)
		return
	}
	if err := desktop.DeleteToken(cfg.TokensDir()); err != nil {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Warning: could not remove Beeper token: %v\n", err)
	}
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
	return sameTokenFile(tokenPath, microsoftTokenPath(dir, username, graph))
}

func microsoftTokenPath(dir, email string, graph bool) string {
	if graph {
		return microsoft.NewGraphMailManager("", "", "", dir, nil).TokenPath(email)
	}
	return microsoft.NewManager("", "", "", dir, nil).TokenPath(email)
}
