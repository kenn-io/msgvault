package cmd

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonanalytics"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/deletioncmd"
	"go.kenn.io/msgvault/internal/gmail"
	"go.kenn.io/msgvault/internal/msmail"
	"go.kenn.io/msgvault/internal/oauth"
	"go.kenn.io/msgvault/internal/sourceops"
	"go.kenn.io/msgvault/internal/store"
)

var deletionRuntime = deletioncmd.Runtime{
	Open: func(ctx context.Context, intent daemonanalytics.Intent) (*daemonclient.Client, error) {
		client, _, err := openHTTPStoreWithStartupCacheIntent(ctx, intent)
		return client, err
	},
	ManifestConfig: func(cmd *cobra.Command) (string, *slog.Logger, error) {
		state := invocationFromCommand(cmd)
		if state == nil || state.cfg == nil {
			return "", nil, errors.New("configuration is unavailable")
		}
		return state.cfg.Data.DataDir, state.logger, nil
	},
	RunDaemon:  runDaemonCLICommandHTTPFromCobra,
	UsageError: usageErr,
}

type stagedOptions struct {
	deletioncmd.PlanOptions

	headless bool
}

const (
	deleteStagedConfirmedFlag                = "confirmed"
	deleteStagedSkipPreludeFlag              = "skip-prelude"
	deleteStagedPlannedBatchFlag             = "planned-batch"
	deleteStagedPlanFingerprintFlag          = "plan-fingerprint"
	deleteStagedScopeEscalationConfirmedFlag = "scope-escalation-confirmed"
	deleteStagedScopeEscalationHeadline      = "PERMISSION UPGRADE REQUIRED"
)

func remoteDeleteEnabled(state *invocation) bool {
	var currentCfg *config.Config
	if state != nil {
		currentCfg = state.cfg
	}
	return os.Getenv(deletioncmd.RemoteDeleteEnvVar) == "1" ||
		(currentCfg != nil && currentCfg.Deletion.RemoteEnabled)
}

type deleteStagedScopeEscalation struct {
	Needed            bool
	Account           string
	BatchDelete       bool
	ClientSecretsPath config.OAuthApp
	Headline          string
	BodyLines         []string
	CancelHint        string
}

func deleteStagedScopeEscalationForSource(ctx context.Context,
	account string,
	src *store.Source,
	permanent bool,
	clientSecretsPath config.OAuthApp,
	state *invocation,
) (deleteStagedScopeEscalation, error) {
	if src == nil || src.SourceType != sourceTypeGmail {
		return deleteStagedScopeEscalation{}, nil
	}
	requiredScopes := oauth.Scopes
	if permanent {
		requiredScopes = oauth.ScopesDeletion
	}
	state = invocationState(ctx, state)
	if state == nil || state.cfg == nil || state.logger == nil {
		return deleteStagedScopeEscalation{}, errors.New("configuration is unavailable")
	}
	oauthMgr, err := oauth.NewManagerWithCredentials(ctx, clientSecretsPath, state.cfg.TokensDir(), state.cfg.OAuth.Tokens, state.logger, requiredScopes)
	if err != nil {
		return deleteStagedScopeEscalation{}, wrapOAuthError(fmt.Errorf("create oauth manager: %w", err), state.cfg)
	}
	info, err := oauthMgr.InspectToken(ctx, account)
	if err != nil && oauthMgr.CommandTokens() {
		return deleteStagedScopeEscalation{}, err
	}
	if len(info.Scopes) == 0 {
		if permanent && info.Exists {
			return newDeleteStagedScopeEscalation(account, permanent, clientSecretsPath), nil
		}
		return deleteStagedScopeEscalation{}, nil
	}
	if grantCoversDeletion(info.Scopes, permanent) {
		return deleteStagedScopeEscalation{}, nil
	}
	return newDeleteStagedScopeEscalation(account, permanent, clientSecretsPath), nil
}

// msmailScopeEscalation reports whether a Graph mail token lacks
// Mail.ReadWrite. Trash and permanent delete need the same scope.
func msmailScopeEscalation(account string, src *store.Source, state *invocation) (deleteStagedScopeEscalation, error) {
	if state == nil || state.cfg == nil || state.logger == nil {
		return deleteStagedScopeEscalation{}, errors.New("configuration is unavailable")
	}
	mgr, err := newGraphMailWriteManager(state, src)
	if err != nil {
		return deleteStagedScopeEscalation{}, err
	}
	ok, err := mgr.HasScopes(account)
	if err != nil {
		return deleteStagedScopeEscalation{}, fmt.Errorf("read Microsoft Graph mail token for %s: %w", account, err)
	}
	if ok {
		return deleteStagedScopeEscalation{}, nil
	}
	return deleteStagedScopeEscalation{
		Needed:   true,
		Account:  account,
		Headline: deleteStagedScopeEscalationHeadline,
		BodyLines: []string{
			"Deletion requires the Microsoft Graph Mail.ReadWrite permission.",
			"",
			"Your current token can only read mail. Sign in to grant read and",
			"write access to this mailbox. Your existing token keeps working",
			"until the new grant succeeds.",
		},
		CancelHint: "Cancelled.",
	}, nil
}

// grantCoversDeletion reports whether an account's granted scopes already
// permit the requested deletion, so no re-consent prompt is needed.
//
// Trashing is a capability question, not a scope-list question: gmail.modify
// grants it, and the broader full-access scope grants it too, being a superset.
// Requiring every member of oauth.Scopes would prompt an account that holds
// full access but not modify to "upgrade" to permissions it already exceeds —
// reachable as soon as read-only accounts exist, since narrowing to read-only
// and later escalating for permanent deletion produces exactly that grant.
//
// Permanent deletion still requires the full-access scope; modify does not
// cover batchDelete.
func grantCoversDeletion(grantedScopes []string, permanent bool) bool {
	if slices.Contains(grantedScopes, oauth.ScopeGmailFull) {
		return true
	}
	if permanent {
		return false
	}
	return slices.Contains(grantedScopes, oauth.ScopeGmailModify)
}

func newDeleteStagedScopeEscalation(
	account string,
	permanent bool,
	clientSecretsPath config.OAuthApp,
) deleteStagedScopeEscalation {
	return deleteStagedScopeEscalation{
		Needed:            true,
		Account:           account,
		BatchDelete:       permanent,
		ClientSecretsPath: clientSecretsPath,
		Headline:          deleteStagedScopeEscalationHeadline,
		BodyLines:         deletionScopeEscalationPrompt(permanent),
		CancelHint:        "Cancelled.",
	}
}

func newDeleteStagedCommand(a *storeAPIAdapter, enabled bool) *cobra.Command {
	var opts stagedOptions
	opts.RemoteDeleteEnabled = enabled
	cmd := &cobra.Command{
		Use:     "delete-staged [batch-id]",
		PreRunE: refuseBlankSelector("batch ID", "account"),
		Short:   "Execute staged deletions",
		Args:    cobra.MaximumNArgs(1),
		Long: `Execute staged deletion batches.

Without a batch ID, runs pending and in-progress batches. If there are none,
retries batches with failed messages. Pass a batch ID to retry that batch at
any time. A retry covers only the failed messages and must use the same mode,
so add --permanent if the first run used it. The command exits non-zero if any
message could not be deleted.

By default, messages are moved to the trash: Gmail Trash (recoverable for
30 days), or Deleted Items for Microsoft Graph mail.
Use --permanent for permanent deletion (no recovery).
The default is trash because every other rung of the deletion progression
in msgvault is locally reversible; the remote rung is too unless the user
explicitly opts out of recoverability.

Starting in v0.20.0, remote deletion remains permanently opt-in. In the
invoking CLI's config.toml, enable it durably with:

  [deletion]
  remote_enabled = true

Or enable one command with MSGVAULT_ENABLE_REMOTE_DELETE=1. Both mechanisms
are permanent; there is no planned automatic removal of the guardrail. A
remote daemon's deletion section is not policy for a command invoked
elsewhere. Staging and read-only modes (--list, --dry-run) work without the
gate.

Examples:
  msgvault delete-staged --list         # Show staged batches (always allowed)
  msgvault delete-staged --dry-run      # Preview without executing (always allowed)
  msgvault delete-staged                 # With durable config consent
  msgvault delete-staged batch-123       # Execute one batch, or retry its failed messages
  msgvault delete-staged --permanent     # With durable config consent
  MSGVAULT_ENABLE_REMOTE_DELETE=1 msgvault delete-staged --yes  # One command`,
		RunE: func(cmd *cobra.Command, args []string) error {
			state := invocationFromCommand(cmd)
			if state == nil || state.cfg == nil {
				return errors.New("configuration is unavailable")
			}
			if a == nil {
				return opts.runDeleteStagedHTTP(cmd, args)
			}
			return a.executeStaged(cmd, args, opts)
		},
	}
	cmd.Flags().BoolVar(&opts.headless, "headless", false, "Use device-code sign-in for Microsoft Graph permission upgrades")
	cmd.Flags().BoolVar(&opts.Permanent, "permanent", false, "DESTRUCTIVE: permanently delete via batch API instead of moving to trash (fast, no recovery)")
	cmd.Flags().BoolVarP(&opts.Yes, "yes", "y", false, "Skip confirmation")
	cmd.Flags().BoolVar(&opts.DryRun, "dry-run", false, "Show what would be deleted")
	cmd.Flags().BoolVarP(&opts.List, "list", "l", false, "List staged batches without executing")
	cmd.Flags().StringVar(&opts.Account, "account", "", "Account to use (Gmail, IMAP or Microsoft Graph mail)")
	cmd.Flags().Int64Var(&opts.SourceID, "source-id", 0, "Exact source ID to use")
	cmd.Flags().Bool(deleteStagedConfirmedFlag, false, "Internal confirmation marker")
	cmd.Flags().Bool(deleteStagedSkipPreludeFlag, false, "Internal planning marker")
	cmd.Flags().StringArrayVar(&opts.PlannedBatchIDs, deleteStagedPlannedBatchFlag, nil, "Internal planned batch marker")
	cmd.Flags().String(deleteStagedPlanFingerprintFlag, "", "Internal plan fingerprint marker")
	cmd.Flags().Bool(deleteStagedScopeEscalationConfirmedFlag, false, "Internal scope escalation marker")
	_ = cmd.Flags().MarkHidden(deleteStagedConfirmedFlag)
	_ = cmd.Flags().MarkHidden(deleteStagedSkipPreludeFlag)
	_ = cmd.Flags().MarkHidden(deleteStagedPlannedBatchFlag)
	_ = cmd.Flags().MarkHidden(deleteStagedPlanFingerprintFlag)
	_ = cmd.Flags().MarkHidden(deleteStagedScopeEscalationConfirmedFlag)

	cmd.MarkFlagsMutuallyExclusive("permanent", "yes")
	cmd.MarkFlagsMutuallyExclusive("account", "source-id")
	return cmd
}

func (a *storeAPIAdapter) executeStaged(cmd *cobra.Command, args []string, opts stagedOptions) error {
	state := invocationFromCommand(cmd)
	cfg, logger := state.cfg, state.logger
	ctx := cmd.Context()

	confirmed, err := cmd.Flags().GetBool(deleteStagedConfirmedFlag)
	if err != nil {
		return fmt.Errorf("read --%s flag: %w", deleteStagedConfirmedFlag, err)
	}
	skipPrelude, err := cmd.Flags().GetBool(deleteStagedSkipPreludeFlag)
	if err != nil {
		return fmt.Errorf("read --%s flag: %w", deleteStagedSkipPreludeFlag, err)
	}
	planFingerprint, err := cmd.Flags().GetString(deleteStagedPlanFingerprintFlag)
	if err != nil {
		return fmt.Errorf("read --%s flag: %w", deleteStagedPlanFingerprintFlag, err)
	}
	scopeEscalationConfirmed, err := cmd.Flags().GetBool(deleteStagedScopeEscalationConfirmedFlag)
	if err != nil {
		return fmt.Errorf("read --%s flag: %w", deleteStagedScopeEscalationConfirmedFlag, err)
	}
	if len(args) > 0 {
		opts.BatchID = args[0]
	}
	opts.SourceIDSet = cmd.Flags().Changed("source-id")
	opts.Logger = logger
	plan, err := deletioncmd.BuildPlan(cfg.Data.DataDir, opts.PlanOptions)
	if err != nil {
		return err
	}
	if planFingerprint != "" && plan.PlanFingerprint != planFingerprint {
		return errors.New("staged deletion plan changed since confirmation; run msgvault delete-staged again")
	}
	if !skipPrelude {
		_, _ = fmt.Fprint(cmd.OutOrStdout(), plan.Stdout)
	}
	if !plan.NeedsExecution {
		return nil
	}
	if plan.BlockedError != "" {
		return errors.New(plan.BlockedError)
	}
	if plan.NeedsConfirmation && !confirmed {
		ok, err := confirmDeleteStaged(cmd.InOrStdin(), cmd.OutOrStdout(), plan.ConfirmationMode)
		if err != nil || !ok {
			return err
		}
	}
	s := a.store
	// Resolve the target before any durable claim. The digest-checked claim
	// below rejects a manifest replacement between this preflight and the
	// remote call, while the operation gate keeps the source catalog
	// stable for the duration of the command.
	target, err := deletioncmd.ResolveTarget(
		cmd.Context(),
		s, plan.Manifests, opts.Account, opts.SourceID, opts.SourceIDSet,
	)
	if err != nil {
		if deletioncmd.IsUsageError(err) {
			return usageErr(cmd, err)
		}
		return err
	}
	account := target.Account
	src := target.Source

	// For Gmail, handle scope escalation before building the client.
	// buildAPIClient uses standard scopes; deletion may need elevated ones.
	// Service-account flows get scopes via the JWT assertion (no stored
	// token), so the scope-escalation prompt only applies to browser OAuth.
	var clientSecretsPath config.OAuthApp
	if src.SourceType == sourceTypeGmail {
		if !cfg.OAuth.HasAnyConfig() {
			return errOAuthNotConfigured(cfg)
		}
		appName := sourceOAuthApp(src)
		isServiceAccount := cfg.OAuth.ServiceAccountKeyFor(appName) != ""

		if !isServiceAccount {
			clientSecretsPath, err = cfg.OAuth.CredentialsFor(appName)
			if err != nil {
				return err
			}

			escalation, err := deleteStagedScopeEscalationForSource(ctx, account, src, opts.Permanent, clientSecretsPath, state)
			if err != nil {
				return err
			}
			if escalation.Needed {
				if scopeEscalationConfirmed {
					if err := authorizeDeletionScopeEscalation(ctx, escalation.Account, escalation.BatchDelete, escalation.ClientSecretsPath); err != nil {
						return err
					}
				} else {
					if err := promptDeletionScopeEscalation(ctx, escalation.Account, escalation.BatchDelete, escalation.ClientSecretsPath); err != nil {
						if errors.Is(err, errUserCanceled) {
							return nil
						}
						return err
					}
				}
			}
		}
	}

	if src.SourceType == sourceTypeMSMail {
		escalation, err := msmailScopeEscalation(account, src, state)
		if err != nil {
			return err
		}
		if escalation.Needed {
			if !scopeEscalationConfirmed {
				ok, err := promptScopeEscalationConfirmation(cmd.InOrStdin(), cmd.OutOrStdout(),
					escalation.Headline, escalation.BodyLines, escalation.CancelHint)
				if err != nil || !ok {
					return err
				}
			}
			if err := opts.authorizeGraphMailWrite(ctx, account, sourceOAuthApp(src), state); err != nil {
				return err
			}
		}
	}

	// Build API client — reuses the same factory as sync.
	getOAuthMgr := func(ctx context.Context, appName string) (*oauth.Manager, error) {
		secretsPath := clientSecretsPath
		if secretsPath.ClientSecrets == "" && secretsPath.ClientSecretsCommand == nil {
			var err error
			secretsPath, err = cfg.OAuth.CredentialsFor(appName)
			if err != nil {
				return nil, err
			}
		}
		scopes := oauth.Scopes
		if opts.Permanent {
			scopes = oauth.ScopesDeletion
		}
		return oauth.NewManagerWithCredentials(ctx, secretsPath, cfg.TokensDir(), cfg.OAuth.Tokens, logger, scopes)
	}
	// For permanent deletion (not trash), service-account flows need the
	// elevated mail.google.com scope; trash-only uses the standard set.
	saScopes := oauth.Scopes
	if opts.Permanent {
		saScopes = oauth.ScopesDeletion
	}
	var client gmail.MessageDeleter
	if src.SourceType == sourceTypeMSMail {
		mgr, err := newGraphMailWriteManager(state, src)
		if err != nil {
			return err
		}
		tokenFn, err := mgr.TokenSource(ctx, account)
		if err != nil {
			return err
		}
		client = msmail.NewClient(msmail.GraphBaseURL, tokenFn, msmailQPS)
	} else {
		apiClient, err := buildMailClient(ctx, src, getOAuthMgr, saScopes, false)
		if err != nil {
			return err
		}
		defer func() { _ = apiClient.Close() }()
		client = apiClient
	}

	return (deletioncmd.ExecutionOptions{
		Permanent:      opts.Permanent,
		ServiceAccount: cfg.OAuth.ServiceAccountKeyFor(sourceOAuthApp(src)) != "",
		PromptScope: func(ctx context.Context) error {
			return promptDeletionScopeEscalation(ctx, account, opts.Permanent, clientSecretsPath)
		},
		Refresh: refreshMaintenanceCache,
	}).Execute(ctx, s, plan, target, client, cmd.OutOrStdout(), logger)
}

func (opts stagedOptions) runDeleteStagedHTTP(cmd *cobra.Command, args []string) error {
	batchID := ""
	if len(args) > 0 {
		batchID = args[0]
	}
	remoteDeleteAllowed := remoteDeleteEnabled(invocationFromCommand(cmd))
	st, _, err := OpenHTTPStore(cmd.Context())
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	plan, err := st.PlanCLIDeleteStaged(cmd.Context(), daemonclient.CLIDeleteStagedPlanRequest{
		BatchID:             batchID,
		Permanent:           opts.Permanent,
		Yes:                 opts.Yes,
		DryRun:              opts.DryRun,
		List:                opts.List,
		Account:             opts.Account,
		SourceID:            opts.deleteStagedSourceIDPtr(cmd),
		RemoteDeleteEnabled: remoteDeleteAllowed,
	})
	if err != nil {
		return err
	}
	if plan != nil && plan.Stdout != "" {
		_, _ = fmt.Fprint(cmd.OutOrStdout(), plan.Stdout)
	}
	if plan == nil || !plan.NeedsExecution {
		return nil
	}
	if plan.BlockedError != "" {
		return errors.New(plan.BlockedError)
	}
	promptInput := bufio.NewReader(cmd.InOrStdin())
	if plan.NeedsConfirmation {
		ok, err := confirmDeleteStaged(promptInput, cmd.OutOrStdout(), plan.ConfirmationMode)
		if err != nil || !ok {
			return err
		}
	}
	if plan.NeedsScopeEscalation {
		ok, err := promptScopeEscalationConfirmation(
			promptInput,
			cmd.OutOrStdout(),
			plan.ScopeEscalationHeadline,
			plan.ScopeEscalationBodyLines,
			plan.ScopeEscalationCancelHint,
		)
		if err != nil || !ok {
			return err
		}
		if err := opts.preflightDeleteStagedScopeEscalation(cmd.Context(), plan); err != nil {
			return err
		}
		if err := cmd.Flags().Set(deleteStagedScopeEscalationConfirmedFlag, "true"); err != nil {
			return fmt.Errorf("set --%s after scope confirmation: %w", deleteStagedScopeEscalationConfirmedFlag, err)
		}
	}
	if len(plan.PlannedBatchIDs) == 0 || plan.PlanFingerprint == "" {
		return errors.New("delete-staged plan response did not include pinned batch IDs; upgrade the daemon and retry")
	}
	if err := cmd.Flags().Set(deleteStagedConfirmedFlag, "true"); err != nil {
		return fmt.Errorf("set --%s after confirmation: %w", deleteStagedConfirmedFlag, err)
	}
	if err := cmd.Flags().Set(deleteStagedSkipPreludeFlag, "true"); err != nil {
		return fmt.Errorf("set --%s after planning: %w", deleteStagedSkipPreludeFlag, err)
	}
	if plan.PlanFingerprint != "" {
		if err := cmd.Flags().Set(deleteStagedPlanFingerprintFlag, plan.PlanFingerprint); err != nil {
			return fmt.Errorf("set --%s after planning: %w", deleteStagedPlanFingerprintFlag, err)
		}
	}
	if plan.ResolvedSourceID != nil {
		opts.Account = ""
		if accountFlag := cmd.Flags().Lookup("account"); accountFlag != nil {
			accountFlag.Changed = false
		}
		if err := cmd.Flags().Set("source-id", strconv.FormatInt(*plan.ResolvedSourceID, 10)); err != nil {
			return fmt.Errorf("set resolved deletion source ID: %w", err)
		}
	}
	for _, batchID := range plan.PlannedBatchIDs {
		if err := cmd.Flags().Set(deleteStagedPlannedBatchFlag, batchID); err != nil {
			return fmt.Errorf("set --%s after planning: %w", deleteStagedPlannedBatchFlag, err)
		}
	}
	var env map[string]string
	if remoteDeleteAllowed {
		env = map[string]string{deletioncmd.RemoteDeleteEnvVar: "1"}
	}
	return runDaemonCLICommandHTTPFromCobraWithEnv(cmd, nil, env)
}

func (opts stagedOptions) deleteStagedSourceIDPtr(cmd *cobra.Command) *int64 {
	if !cmd.Flags().Changed("source-id") {
		return nil
	}
	value := opts.SourceID
	return &value
}

// preflightDeleteStagedScopeEscalation performs the confirmed Gmail or Graph scope
// upgrade in this process for local daemons, so the browser consent never
// runs in the daemon while it holds the operation gate. After a
// successful preflight the subprocess re-checks the token, finds the scopes
// present, and skips its own authorization. Remote daemons keep the
// daemon-side flow because tokens live on that host, as do older daemons
// whose plan response does not name the escalation account.
func (opts stagedOptions) preflightDeleteStagedScopeEscalation(ctx context.Context, plan *daemonclient.CLIDeleteStagedPlan) error {
	state := invocationFromContext(ctx)
	if IsRemoteMode(state) || plan.ScopeEscalationAccount == "" {
		return nil
	}
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	if plan.ScopeEscalationSourceType == sourceTypeMSMail {
		return opts.authorizeGraphMailWrite(ctx, plan.ScopeEscalationAccount, plan.ScopeEscalationOAuthApp, state)
	}
	clientSecretsPath, err := state.cfg.OAuth.CredentialsFor(plan.ScopeEscalationOAuthApp)
	if err != nil {
		return err
	}
	return authorizeDeletionScopeEscalation(ctx, plan.ScopeEscalationAccount, opts.Permanent, clientSecretsPath)
}

func (opts stagedOptions) authorizeGraphMailWrite(ctx context.Context, account, appName string, state *invocation) error {
	src := &store.Source{OAuthApp: sql.NullString{String: appName, Valid: appName != ""}}
	mgr, err := newGraphMailWriteManager(state, src)
	if err != nil {
		return err
	}
	if opts.headless {
		mgr.UseDeviceCode()
	}
	var errAuth error
	if state.command != nil {
		errAuth = mgr.AuthorizeWithOutput(ctx, account, state.command.OutOrStdout(), state.command.ErrOrStderr())
	} else {
		errAuth = mgr.Authorize(ctx, account)
	}
	if errAuth != nil {
		return fmt.Errorf("authorize Microsoft Graph mail: %w", errAuth)
	}
	return nil
}

func confirmDeleteStaged(in io.Reader, out io.Writer, mode string) (bool, error) {
	reader := stagedDeletePromptReader(in)
	switch mode {
	case deletioncmd.ConfirmPermanent:
		_, _ = fmt.Fprint(out, `Type "delete" to confirm permanent deletion (no recovery): `)
		answer, ok, err := readStagedDeletePromptLine(reader)
		if err != nil {
			return false, fmt.Errorf("read confirmation: %w", err)
		}
		if !ok || strings.TrimSpace(answer) != "delete" {
			_, _ = fmt.Fprintln(out, "Cancelled.")
			return false, nil
		}
		return true, nil
	case deletioncmd.ConfirmTrash:
		_, _ = fmt.Fprint(out, "Proceed with deletion? Messages move to the trash, where you can restore them. [y/N]: ")
		answer, ok, err := readStagedDeletePromptLine(reader)
		if err != nil {
			return false, fmt.Errorf("read confirmation: %w", err)
		}
		if !ok {
			_, _ = fmt.Fprintln(out, "Cancelled.")
			return false, nil
		}
		if !isYesAnswer(strings.TrimSpace(strings.ToLower(answer))) {
			_, _ = fmt.Fprintln(out, "Cancelled.")
			return false, nil
		}
		return true, nil
	default:
		return false, fmt.Errorf("unknown delete-staged confirmation mode %q", mode)
	}
}

func stagedDeletePromptReader(in io.Reader) *bufio.Reader {
	if reader, ok := in.(*bufio.Reader); ok {
		return reader
	}
	return bufio.NewReader(in)
}

func readStagedDeletePromptLine(reader *bufio.Reader) (string, bool, error) {
	line, err := reader.ReadString('\n')
	if err != nil {
		if !errors.Is(err, io.EOF) {
			return "", false, fmt.Errorf("read prompt line: %w", err)
		}
		if line == "" {
			return "", false, nil
		}
	}
	return strings.TrimSpace(line), true, nil
}

func planCLIDeleteStaged(
	ctx context.Context,
	st *store.Store,
	req api.CLIDeleteStagedPlanRequest,
) (api.CLIDeleteStagedPlanResponse, error) {
	state := invocationFromContext(ctx)
	if state == nil || state.cfg == nil || state.logger == nil {
		return api.CLIDeleteStagedPlanResponse{}, errors.New("configuration is unavailable")
	}
	cfg := state.cfg
	var resolvedSource *store.Source
	if req.SourceID != nil {
		resolved, err := sourceops.ResolveExactOneContext(ctx, st, sourceops.Selector{
			Account: req.Account, SourceID: *req.SourceID, SourceIDSet: true,
		})
		if err != nil {
			return api.CLIDeleteStagedPlanResponse{}, err
		}
		resolvedSource = resolved
	} else if strings.TrimSpace(req.Account) != "" {
		resolved, err := sourceops.ResolveExactOneContext(ctx, st, sourceops.Selector{Account: req.Account})
		if err != nil {
			return api.CLIDeleteStagedPlanResponse{}, err
		}
		resolvedSource = resolved
	}
	resolvedSourceID := int64(0)
	resolvedSourceType := ""
	resolvedSourceIdentifier := ""
	if resolvedSource != nil {
		resolvedSourceID = resolvedSource.ID
		resolvedSourceType = resolvedSource.SourceType
		resolvedSourceIdentifier = resolvedSource.Identifier
	}
	plan, err := deletioncmd.BuildPlan(cfg.Data.DataDir, deletioncmd.PlanOptions{
		BatchID:                  req.BatchID,
		Permanent:                req.Permanent,
		Yes:                      req.Yes,
		DryRun:                   req.DryRun,
		List:                     req.List,
		SourceID:                 resolvedSourceID,
		SourceIDSet:              resolvedSource != nil,
		ResolvedSourceType:       resolvedSourceType,
		ResolvedSourceIdentifier: resolvedSourceIdentifier,
		RemoteDeleteEnabled:      req.RemoteDeleteEnabled,
	})
	if err != nil {
		return api.CLIDeleteStagedPlanResponse{}, err
	}
	response := api.CLIDeleteStagedPlanResponse{
		Stdout:             plan.Stdout,
		NeedsExecution:     plan.NeedsExecution,
		NeedsConfirmation:  plan.NeedsConfirmation,
		ConfirmationMode:   plan.ConfirmationMode,
		PlannedBatchIDs:    plan.PlannedBatchIDs,
		PlanFingerprint:    plan.PlanFingerprint,
		BlockedError:       plan.BlockedError,
		RemoteDeleteEnvVar: deletioncmd.RemoteDeleteEnvVar,
	}
	if plan.NeedsExecution && req.RemoteDeleteEnabled {
		target, err := deletioncmd.ResolveTarget(
			ctx,
			st, plan.Manifests, "", resolvedSourceID, resolvedSource != nil,
		)
		if err != nil {
			return api.CLIDeleteStagedPlanResponse{}, err
		}
		if target.Source.SourceType == sourceTypeMSMail {
			escalation, err := msmailScopeEscalation(target.Account, target.Source, state)
			if err != nil {
				return api.CLIDeleteStagedPlanResponse{}, err
			}
			if escalation.Needed {
				response.NeedsScopeEscalation = true
				response.ScopeEscalationHeadline = escalation.Headline
				response.ScopeEscalationBodyLines = escalation.BodyLines
				response.ScopeEscalationCancelHint = escalation.CancelHint
				response.ScopeEscalationAccount = escalation.Account
				response.ScopeEscalationSourceType = target.Source.SourceType
				response.ScopeEscalationOAuthApp = sourceOAuthApp(target.Source)
			}
		}
		if target.Source.SourceType == sourceTypeGmail {
			if !cfg.OAuth.HasAnyConfig() {
				return api.CLIDeleteStagedPlanResponse{}, errOAuthNotConfigured(cfg)
			}
			appName := sourceOAuthApp(target.Source)
			if cfg.OAuth.ServiceAccountKeyFor(appName) == "" {
				clientSecretsPath, err := cfg.OAuth.CredentialsFor(appName)
				if err != nil {
					return api.CLIDeleteStagedPlanResponse{}, err
				}
				escalation, err := deleteStagedScopeEscalationForSource(ctx, target.Account, target.Source, req.Permanent, clientSecretsPath, state)
				if err != nil {
					return api.CLIDeleteStagedPlanResponse{}, err
				}
				if escalation.Needed {
					response.NeedsScopeEscalation = true
					response.ScopeEscalationHeadline = escalation.Headline
					response.ScopeEscalationBodyLines = escalation.BodyLines
					response.ScopeEscalationCancelHint = escalation.CancelHint
					response.ScopeEscalationAccount = escalation.Account
					response.ScopeEscalationSourceType = target.Source.SourceType
					response.ScopeEscalationOAuthApp = appName
				}
			}
		}
	}
	if resolvedSource != nil {
		response.ResolvedSourceID = &resolvedSourceID
	}
	return response, nil
}

// isTTY reports whether stdout is connected to a terminal.
var errUserCanceled = deletioncmd.ErrUserCanceled

func promptScopeEscalationConfirmation(
	in io.Reader,
	out io.Writer,
	headline string,
	bodyLines []string,
	cancelHint string,
) (bool, error) {
	if _, err := fmt.Fprintln(out, "\n"+strings.Repeat("=", 70)); err != nil {
		return false, fmt.Errorf("write scope escalation prompt: %w", err)
	}
	if _, err := fmt.Fprintln(out, headline); err != nil {
		return false, fmt.Errorf("write scope escalation prompt: %w", err)
	}
	if _, err := fmt.Fprintln(out, strings.Repeat("=", 70)); err != nil {
		return false, fmt.Errorf("write scope escalation prompt: %w", err)
	}
	if _, err := fmt.Fprintln(out); err != nil {
		return false, fmt.Errorf("write scope escalation prompt: %w", err)
	}
	for _, line := range bodyLines {
		if _, err := fmt.Fprintln(out, line); err != nil {
			return false, fmt.Errorf("write scope escalation prompt: %w", err)
		}
	}
	if _, err := fmt.Fprintln(out); err != nil {
		return false, fmt.Errorf("write scope escalation prompt: %w", err)
	}
	if _, err := fmt.Fprint(out, "Upgrade permissions now? [y/N]: "); err != nil {
		return false, fmt.Errorf("write scope escalation prompt: %w", err)
	}
	answer, ok, err := readStagedDeletePromptLine(stagedDeletePromptReader(in))
	if err != nil {
		return false, fmt.Errorf("read scope escalation confirmation: %w", err)
	}
	if !ok {
		return false, errors.New("no confirmation input (stdin closed)")
	}
	if !isYesAnswer(strings.TrimSpace(strings.ToLower(answer))) {
		if cancelHint != "" {
			if _, err := fmt.Fprintln(out, cancelHint); err != nil {
				return false, fmt.Errorf("write scope escalation cancellation: %w", err)
			}
		} else {
			if _, err := fmt.Fprintln(out, "Cancelled."); err != nil {
				return false, fmt.Errorf("write scope escalation cancellation: %w", err)
			}
		}
		return false, nil
	}
	return true, nil
}

// promptScopeEscalation is the generic re-consent flow. It explains why a
// permission upgrade is needed (headline + bodyLines), asks the user, and on
// "yes" re-authorizes with requiredScopes, returning nil on success. The caller
// should re-create its OAuth manager afterward.
//
// The existing token is NOT deleted up front. Authorize runs a fresh consent and
// only overwrites the token file (atomically) AFTER the new grant is validated
// for the right account; on any cancellation or failure it returns an error
// without touching the existing file. Deleting first — as this flow used to —
// would, on a headless host with no reachable browser, leave the account with no
// token at all and break its scheduled syncs. So on success the new token
// replaces the old in place, and on failure the old token is left intact.
//
// requiredScopes MUST list EVERY scope the account still needs, not just the new
// one: browserFlow uses ApprovalForce with no include_granted_scopes, so
// re-consent REPLACES the granted scope set. Omitting a previously-granted scope
// silently drops it (e.g. dropping Gmail when adding Calendar).
func promptScopeEscalation(
	ctx context.Context,
	account string,
	requiredScopes []string,
	headline string,
	bodyLines []string,
	cancelHint string,
	mgr *oauth.Manager,
) error {
	in, out := scopePromptIO(ctx)
	ok, err := promptScopeEscalationConfirmation(in, out, headline, bodyLines, cancelHint)
	if err != nil {
		return err
	}
	if !ok {
		return errUserCanceled
	}

	return authorizeScopeEscalation(ctx, account, requiredScopes, mgr)
}

func scopePromptIO(ctx context.Context) (io.Reader, io.Writer) {
	if state := invocationFromContext(ctx); state != nil && state.command != nil {
		return state.command.InOrStdin(), state.command.OutOrStdout()
	}
	return os.Stdin, os.Stdout
}

func authorizeScopeEscalation(
	ctx context.Context,
	account string,
	requiredScopes []string,
	mgr *oauth.Manager,
) error {
	// Re-authorize with the upgraded scope set. We deliberately do NOT delete
	// the existing token first: Authorize overwrites it atomically only after a
	// successful, validated grant, so the old token survives a cancelled or
	// failed flow (e.g. on a headless host).
	_, out := scopePromptIO(ctx)
	_, _ = fmt.Fprintln(out, "\nStarting OAuth flow...")
	_, _ = fmt.Fprintln(out)

	if err := mgr.WithScopes(requiredScopes).WithAuthorizationOutput(out).Authorize(ctx, account); err != nil {
		return fmt.Errorf("authorize: %w", err)
	}

	_, _ = fmt.Fprintln(out, "\nAuthorization successful!")
	return nil
}

// promptDeletionScopeEscalation is the deletion-specific wrapper that maps the
// batchDelete bool to the right scopes/copy and delegates to the generic helper.
func promptDeletionScopeEscalation(ctx context.Context, account string, batchDelete bool, clientSecretsPath config.OAuthApp) error {
	requiredScopes, mgr, err := deletionEscalationSelection(ctx, account, batchDelete, clientSecretsPath)
	if err != nil {
		return err
	}
	return promptScopeEscalation(ctx, account, requiredScopes,
		deleteStagedScopeEscalationHeadline, deletionScopeEscalationPrompt(batchDelete), "Cancelled.", mgr)
}

func authorizeDeletionScopeEscalation(ctx context.Context, account string, batchDelete bool, clientSecretsPath config.OAuthApp) error {
	requiredScopes, mgr, err := deletionEscalationSelection(ctx, account, batchDelete, clientSecretsPath)
	if err != nil {
		return err
	}
	return authorizeScopeEscalation(ctx, account, requiredScopes, mgr)
}

func deletionScopeEscalationPrompt(batchDelete bool) []string {
	if !batchDelete {
		return []string{
			"Trash deletion requires Gmail modify permissions.",
			"",
			"Your current OAuth token doesn't include the gmail.modify scope.",
			"To proceed, msgvault needs to re-authorize with modify access.",
		}
	}
	return []string{
		"Batch deletion requires elevated Gmail permissions.",
		"",
		"Your current OAuth token was granted with limited permissions that",
		"don't include batch delete. To proceed, msgvault will re-authorize",
		"this account with full Gmail access (mail.google.com scope). Your",
		"existing token keeps working until the new grant succeeds.",
		"",
		"This elevated permission allows msgvault to permanently delete",
		"messages in bulk. You can revoke access anytime at:",
		"  https://myaccount.google.com/permissions",
	}
}

func deletionEscalationScopesForAccountWithState(ctx context.Context, account string, batchDelete bool, credentials config.OAuthApp) ([]string, error) {
	scopes, _, err := deletionEscalationSelection(ctx, account, batchDelete, credentials)
	return scopes, err
}

func deletionEscalationSelection(ctx context.Context, account string, batchDelete bool, credentials config.OAuthApp) ([]string, *oauth.Manager, error) {
	state := invocationFromContext(ctx)
	if state == nil || state.cfg == nil || state.logger == nil {
		return nil, nil, errors.New("configuration is unavailable")
	}
	mgr, err := oauth.NewManagerWithCredentials(ctx, credentials, state.cfg.TokensDir(), state.cfg.OAuth.Tokens, state.logger, oauth.ScopesGmailCalendar)
	if err != nil {
		return nil, nil, fmt.Errorf("create oauth manager: %w", err)
	}
	info, err := mgr.InspectToken(ctx, account)
	if err != nil && mgr.CommandTokens() {
		return nil, nil, err
	}
	return deletionEscalationScopes(batchDelete, info.Scopes), mgr.WithTokenInfo(account, info), nil
}

func deletionEscalationScopes(batchDelete bool, existingScopes []string) []string {
	required := oauth.Scopes
	if batchDelete {
		required = oauth.ScopesDeletion
	}
	scopes := append([]string(nil), existingScopes...)
	for _, scope := range required {
		scopes = appendScopeIfMissing(scopes, scope)
	}
	return scopes
}

func appendScopeIfMissing(scopes []string, scope string) []string {
	if slices.Contains(scopes, scope) {
		return scopes
	}
	return append(scopes, scope)
}

func init() {
	rootCmd.AddCommand(deletionRuntime.List(), deletionRuntime.Show(), deletionRuntime.Cancel(), newDeleteStagedCommand(nil, false))
}
