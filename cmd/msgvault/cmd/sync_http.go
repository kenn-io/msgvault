package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"

	"github.com/mattn/go-isatty"
	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	"golang.org/x/oauth2"
)

func runSyncIncrementalHTTP(cmd *cobra.Command, args []string) error {
	force, skip, flagErr := manualSyncCacheFlags(cmd)
	if flagErr != nil {
		return usageErr(cmd, flagErr)
	}
	selector, _, err := incrementalSyncSelector(cmd, args)
	if err != nil {
		return usageErr(cmd, err)
	}
	req := daemonclient.CLISyncRequest{
		RecoverExpiredHistory: syncRecoverExpiredHistory,
		BuildCache:            force,
		NoBuildCache:          skip,
		Folders:               parseFolderFilter(syncFolders),
		SkipFolders:           parseFolderFilter(syncSkipFolders),
		SourceID:              selector.SourceID,
		SourceIDSet:           selector.SourceIDSet,
	}
	if len(args) == 1 {
		req.Email = selector.Account
	}
	return runSyncHTTP(cmd, req)
}

func runSyncFullHTTP(cmd *cobra.Command, args []string) error {
	force, skip, flagErr := manualSyncCacheFlags(cmd)
	if flagErr != nil {
		return usageErr(cmd, flagErr)
	}
	selector, selectorSet, err := syncSourceSelector(cmd, args)
	if err != nil {
		return usageErr(cmd, err)
	}
	if syncRefreshLabels && !selectorSet {
		return usageErr(cmd, errors.New("--refresh-labels requires one explicit Gmail account or --source-id"))
	}
	req := daemonclient.CLISyncRequest{
		BuildCache:    force,
		NoBuildCache:  skip,
		Full:          true,
		Query:         syncQuery,
		NoResume:      syncNoResume,
		RefreshLabels: syncRefreshLabels,
		Before:        syncBefore,
		After:         syncAfter,
		Limit:         syncLimit,
		Folders:       parseFolderFilter(syncFolders),
		SkipFolders:   parseFolderFilter(syncSkipFolders),
		SourceID:      selector.SourceID,
		SourceIDSet:   selector.SourceIDSet,
	}
	if len(args) == 1 {
		req.Email = selector.Account
	}
	resume, err := syncResumeCommand(cmd, args)
	if err != nil {
		return err
	}
	return runSyncFullWithHint(cmd, resume, req.NoResume, func() (bool, error) {
		return runSyncHTTPWithOutcome(cmd, req)
	})
}

func runSyncFullWithHint(cmd *cobra.Command, resume string, noResume bool, run func() (bool, error)) error {
	interrupted, err := run()
	if !interrupted && !errors.Is(err, context.Canceled) {
		return err
	}
	var writeErr error
	if detail := syncInterruptionDetails(err); detail != "" {
		if _, err := fmt.Fprintln(cmd.ErrOrStderr(), detail); err != nil {
			writeErr = fmt.Errorf("write sync error: %w", err)
		}
	}
	if interrupted {
		err = errors.Join(ErrSyncInterrupted, err)
	}
	cmd.SilenceErrors = true
	if noResume {
		explanation := "With --noresume, the sync starts over and skips already-imported messages."
		if syncRefreshLabels {
			explanation = "With --noresume, the sync starts over and refreshes archived labels again."
		}
		if _, err := fmt.Fprintln(cmd.ErrOrStderr(), explanation); err != nil {
			writeErr = errors.Join(writeErr, fmt.Errorf("write sync restart explanation: %w", err))
		}
	}
	return errors.Join(err, writeErr, printSyncResumeCommand(cmd.ErrOrStderr(), resume, runtime.GOOS))
}

func syncInterruptionDetails(err error) string {
	if streamErr, ok := errors.AsType[*daemonclient.CLIRunError](err); ok {
		var details []string
		for line := range strings.SplitSeq(streamErr.Error(), "\n") {
			if line != cliSubprocessExitSentinel {
				details = append(details, line)
			}
		}
		return strings.Join(details, "\n")
	}
	if err == nil || errors.Is(err, context.Canceled) {
		return ""
	}
	return err.Error()
}

func syncResumeCommand(cmd *cobra.Command, args []string) (string, error) {
	runArgs, err := cobraCommandArgs(cmd, args, true)
	if err != nil {
		return "", err
	}
	return formatNativeCommand(runArgs)
}

func printSyncResumeCommand(w io.Writer, command, goos string) error {
	message := "Sync interrupted. To run it again, run:"
	if goos == "windows" {
		message = "Sync interrupted. In PowerShell 7.3+, run:"
	}
	if _, err := fmt.Fprintf(w, "%s\n  %s\n", message, command); err != nil {
		return fmt.Errorf("write sync instruction: %w", err)
	}
	return nil
}

func runSyncHTTP(cmd *cobra.Command, req daemonclient.CLISyncRequest) error {
	_, err := runSyncHTTPWithOutcome(cmd, req)
	return err
}

func runSyncHTTPWithOutcome(cmd *cobra.Command, req daemonclient.CLISyncRequest) (bool, error) {
	st, info, err := OpenHTTPStore(cmd.Context())
	if err != nil {
		return false, err
	}
	defer func() { _ = st.Close() }()
	if req.RefreshLabels {
		accounts, err := st.GetCLIAccounts(cmd.Context())
		if err != nil {
			return false, fmt.Errorf("resolve Gmail label-refresh source: %w", err)
		}
		sourceID, err := gmailLabelRefreshSourceID(accounts, req)
		if err != nil {
			return false, err
		}
		// Pin account-name selection to the validated identity before reauth
		// and execution, even if an alias changes while the request is sent.
		req.Email, req.SourceID, req.SourceIDSet = "", sourceID, true
	}

	if err := preflightReauth(cmd.Context(), buildSyncPreflight(st, info, invocationFromCommand(cmd)), req.Email, req.SourceID); err != nil {
		return false, err
	}

	interrupted := false
	var childExitCode int
	stderr := &childStderr{w: cmd.ErrOrStderr()}
	err = st.RunCLISync(cmd.Context(), req, func(stream, data string) error {
		switch stream {
		case "outcome":
			interrupted = interrupted || data == "interrupted"
		case "exit_code":
			if parsed := parseStreamExitCode(data); parsed > 0 {
				childExitCode = parsed
			}
		case cliStreamStdout:
			if _, err := fmt.Fprint(cmd.OutOrStdout(), data); err != nil {
				return fmt.Errorf("write sync stdout: %w", err)
			}
		case cliStreamStderr:
			if _, err := fmt.Fprint(stderr, data); err != nil {
				return fmt.Errorf("write sync stderr: %w", err)
			}
		}
		return nil
	})
	if err == nil {
		reportCLISyncFinished(cmd, st)
	}
	if interrupted {
		return interrupted, err
	}
	return interrupted, daemonCLIResultWithExit(cmd, stderr, err, childExitCode)
}

func gmailLabelRefreshSourceID(accounts []daemonclient.CLIAccount, req daemonclient.CLISyncRequest) (int64, error) {
	var candidates []preflightAccount
	types := make(map[int64]string)
	for _, account := range accounts {
		if account.MergedIntoSourceID != 0 || (account.Type != sourceTypeGmail && account.Type != sourceTypeIMAP && account.Type != "") {
			continue
		}
		types[account.ID] = account.Type
		candidates = append(candidates, preflightAccount{
			ID: account.ID, Email: account.Email, Alias: account.Alias, DisplayName: account.DisplayName,
		})
	}
	if req.SourceIDSet {
		candidates = filterPreflightAccountsByID(candidates, req.SourceID)
	} else if req.Email != "" {
		candidates = filterPreflightAccounts(candidates, req.Email)
	} else {
		candidates = nil
	}
	if len(candidates) != 1 || types[candidates[0].ID] != sourceTypeGmail {
		return 0, errors.New("--refresh-labels requires exactly one configured Gmail source; use --source-id for ambiguous accounts")
	}
	return candidates[0].ID, nil
}

// preflightReauthManager is the subset of oauth.Manager the sync preflight
// needs. Keeping it an interface lets tests inject a fake without real OAuth.
type preflightReauthManager interface {
	TokenSource(ctx context.Context, email string) (oauth2.TokenSource, error)
	AuthorizePreservingGrantedScopes(ctx context.Context, email string) error
}

// preflightAccount is a single Gmail account the preflight may re-authorize.
type preflightAccount struct {
	ID          int64
	Email       string
	Alias       string
	DisplayName string
	OAuthApp    string
}

// preflightConfig carries the seams the sync preflight depends on. The
// production wiring is built by buildSyncPreflight; tests supply fakes.
type preflightConfig struct {
	// Local is true only when the sync targets this machine's local daemon,
	// whose OAuth tokens share the local filesystem. Reauth is meaningless
	// against a remote daemon.
	Local bool
	// Interactive is true when stdin is a terminal (a browser flow can run).
	Interactive bool
	// OAuthConfigured mirrors cfg.OAuth.HasAnyConfig().
	OAuthConfigured bool
	Out             io.Writer
	// ListGmailAccounts enumerates the daemon's Gmail accounts.
	ListGmailAccounts func(ctx context.Context) ([]preflightAccount, error)
	// ServiceAccountKey returns a non-empty key path when the app uses a
	// service account (tokens minted on demand; no browser reauth needed).
	ServiceAccountKey func(appName string) string
	// ManagerFor resolves the OAuth manager for a given app name.
	ManagerFor func(ctx context.Context, appName string) (preflightReauthManager, error)
}

// buildSyncPreflight wires the production preflight config from global config,
// the daemon client, and the resolved store endpoint.
func buildSyncPreflight(st *daemonclient.Client, info HTTPStoreInfo, state *invocation) preflightConfig {
	getMgr := oauthManagerCache(state)
	var cfg *config.Config
	if state != nil {
		cfg = state.cfg
	}
	var oauthConfigured bool
	var serviceAccountKey func(string) string
	if cfg != nil {
		oauthConfigured = cfg.OAuth.HasAnyConfig()
		serviceAccountKey = cfg.OAuth.ServiceAccountKeyFor
	} else {
		serviceAccountKey = func(string) string { return "" }
	}
	return preflightConfig{
		Local: info.Kind == HTTPStoreLocalDaemon,
		Interactive: isatty.IsTerminal(os.Stdin.Fd()) ||
			isatty.IsCygwinTerminal(os.Stdin.Fd()),
		OAuthConfigured: oauthConfigured,
		Out:             os.Stdout,
		ListGmailAccounts: func(ctx context.Context) ([]preflightAccount, error) {
			accounts, err := st.GetCLIAccounts(ctx)
			if err != nil {
				return nil, err
			}
			gmail := make([]preflightAccount, 0, len(accounts))
			for _, a := range accounts {
				if a.Type != sourceTypeGmail || a.MergedIntoSourceID != 0 {
					continue
				}
				gmail = append(gmail, preflightAccount{
					ID:          a.ID,
					Email:       a.Email,
					Alias:       a.Alias,
					DisplayName: a.DisplayName,
					OAuthApp:    a.OAuthApp,
				})
			}
			return gmail, nil
		},
		ServiceAccountKey: serviceAccountKey,
		ManagerFor: func(ctx context.Context, appName string) (preflightReauthManager, error) {
			mgr, err := getMgr(ctx, appName)
			if err != nil {
				return nil, err
			}
			return mgr, nil
		},
	}
}

// preflightReauth re-authorizes expired Gmail tokens on the local filesystem
// before the sync request is sent to the daemon,
// which cannot open a browser itself. It is strictly best-effort: it only
// re-authorizes tokens that already exist and have expired/been revoked, and
// it never enrolls a new account (that is add-account's job).
func preflightReauth(ctx context.Context, p preflightConfig, reqIdentifier string, reqSourceID int64) error {
	if !p.Local || !p.Interactive || !p.OAuthConfigured {
		return nil
	}

	targets, err := p.ListGmailAccounts(ctx)
	if err != nil {
		return fmt.Errorf("list accounts for reauth preflight: %w", err)
	}
	if reqSourceID > 0 {
		targets = filterPreflightAccountsByID(targets, reqSourceID)
	} else if reqIdentifier != "" {
		targets = filterPreflightAccounts(targets, reqIdentifier)
	}

	for _, target := range targets {
		if err := preflightReauthAccount(ctx, p, target); err != nil {
			return err
		}
	}
	return nil
}

func filterPreflightAccountsByID(accounts []preflightAccount, sourceID int64) []preflightAccount {
	var matched []preflightAccount
	for _, account := range accounts {
		if account.ID == sourceID {
			matched = append(matched, account)
		}
	}
	return matched
}

// filterPreflightAccounts keeps the Gmail accounts whose email, alias or display
// name matches the requested identifier (case-insensitive). All are accepted
// because sync/sync-full resolve their argument via
// GetSourcesByIdentifierOrDisplayName. All matches are returned so a display
// name shared by several accounts re-authorizes every one of them. A request
// for an IMAP or unknown account matches nothing, so the preflight skips it.
func filterPreflightAccounts(accounts []preflightAccount, reqIdentifier string) []preflightAccount {
	var matched []preflightAccount
	for _, a := range accounts {
		if strings.EqualFold(a.Email, reqIdentifier) ||
			strings.EqualFold(a.Alias, reqIdentifier) ||
			strings.EqualFold(a.DisplayName, reqIdentifier) {
			matched = append(matched, a)
		}
	}
	return matched
}

func preflightReauthAccount(ctx context.Context, p preflightConfig, target preflightAccount) error {
	// Service accounts mint tokens on demand; there is nothing to re-authorize.
	if p.ServiceAccountKey(target.OAuthApp) != "" {
		return nil
	}

	mgr, err := p.ManagerFor(ctx, target.OAuthApp)
	if err != nil {
		// A manager build failure is a config problem the daemon reports with
		// its own skip line; don't abort the whole sync over it.
		return nil //nolint:nilerr // best-effort: config errors surface via the daemon
	}

	_, err = mgr.TokenSource(ctx, target.Email)
	if err == nil {
		return nil
	}
	// Only an expired/revoked token warrants reauth; transient errors
	// (network, cancellation) must not trigger a browser flow.
	if !isAuthInvalidError(err) {
		return nil
	}

	if p.Out != nil {
		_, _ = fmt.Fprintf(p.Out,
			"Token for %s is expired; opening browser to re-authorize...\n",
			target.Email)
	}
	if err := mgr.AuthorizePreservingGrantedScopes(ctx, target.Email); err != nil {
		return fmt.Errorf("re-authorize %s: %w", target.Email, err)
	}
	return nil
}
