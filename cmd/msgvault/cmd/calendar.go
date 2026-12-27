package cmd

import (
	"context"
	"encoding/json/v2"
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
	"golang.org/x/oauth2"

	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/calcontrol"
	"go.kenn.io/msgvault/internal/calsync"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/gcal"
	"go.kenn.io/msgvault/internal/gmail"
	"go.kenn.io/msgvault/internal/oauth"
	"go.kenn.io/msgvault/internal/store"
)

const calScopeEscalationConfirmedFlag = "scope-escalation-confirmed"

var (
	calAddOAuthApp   string
	calAddHeadless   bool
	calAddWrite      bool
	calAddAll        bool
	calAddMinRole    string
	calAddCalendars  []string
	calAddMicrosoft  bool
	calSyncOAuthApp  string
	calSyncFull      bool
	calSyncLimit     int
	calSyncAfter     string
	calSyncBefore    string
	calSyncNoResume  bool
	calSyncAll       bool
	calSyncMinRole   string
	calSyncCalendars []string
)

func init() {
	rootCmd.AddCommand(newAddCalendarCmd())
	rootCmd.AddCommand(addManualSyncCacheFlags(newSyncCalendarCmd()))
}

func interactiveStdin() bool {
	return isatty.IsTerminal(os.Stdin.Fd()) || isatty.IsCygwinTerminal(os.Stdin.Fd())
}

func newAddCalendarCmd() *cobra.Command {
	cmd := newAddCalendarLocalCmd()
	runLocal := cmd.RunE
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if !isDaemonCLISubprocess() {
			if calAddMicrosoft {
				if err := preflightAddCalendarMicrosoft(cmd, args[0]); err != nil {
					return err
				}
				return runDaemonCLICommandHTTPFromCobra(cmd, args)
			}
			return runAddCalendarHTTP(cmd, args)
		}
		return runLocal(cmd, args)
	}
	return cmd
}

func newAddCalendarLocalCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "add-calendar <email>",
		PreRunE: refuseBlankFlags("calendars", "min-access-role"),
		Short:   "Authorize and register Google or Microsoft calendars",
		Long: "Grants read-only Calendar access (calendar.readonly) to an account and " +
			"registers its calendars for sync. Use --write to also grant calendar.events. " +
			"Source write_calendars and invite_calendars remain explicit opt-ins. If the account already has a Gmail token, " +
			"re-consent bundles Gmail + Calendar together; keep BOTH checked on the consent " +
			"screen so Gmail access is not dropped. With --microsoft, signs in to a Microsoft 365 or " +
			"Outlook.com mailbox and registers the calendars it owns, read-only.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			state := invocationFromCommand(cmd)
			if state == nil || state.cfg == nil {
				return errors.New("configuration is unavailable")
			}
			cfg := state.cfg
			email := normalizeCalendarAccountEmail(args[0])
			ctx := cmd.Context()
			oauthAppExplicit := cmd.Flags().Changed("oauth-app")
			if email == "" {
				return usageErr(cmd, errors.New("account email is required"))
			}
			if calAddMicrosoft {
				return runAddCalendarMicrosoftLocal(cmd, email)
			}
			if err := calsync.ValidateMinAccessRole(calAddMinRole); err != nil {
				return usageErr(cmd, err)
			}

			st, cleanup, err := openWritableStoreAndInitForInvocation(ctx, state)
			if err != nil {
				return err
			}
			defer cleanup()

			appDecision, err := calendarAddOAuthAppDecision(ctx, st, email, calAddOAuthApp, oauthAppExplicit)
			if err != nil {
				return err
			}
			oauthApp := appDecision.OAuthApp

			// A service-account app authenticates by domain-wide delegation:
			// there is no per-user token to inspect and no consent screen to
			// send anyone to, so the whole authorize/escalate dance below does
			// not apply. buildCalendarClient already mints delegated token
			// sources for these apps; RegisterCalendars is then the live proof
			// that the Calendar scope was actually granted.
			if cfg.OAuth.ServiceAccountKeyFor(oauthApp) != "" {
				client, err := buildCalendarClient(ctx, email, oauthApp, false, calAddWrite)
				if err != nil {
					return err
				}
				defer func() { _ = client.Close() }()
				return registerCalendarsAndReport(ctx, cmd.OutOrStdout(), st, client, email, oauthApp,
					oauthAppExplicit || appDecision.BindingChanged)
			}

			secretsPath, err := cfg.OAuth.CredentialsFor(oauthApp)
			if err != nil {
				return err
			}
			mgr, err := newCalendarOAuthManager(ctx, secretsPath, email, state, calAddWrite)
			if err != nil {
				return wrapOAuthError(fmt.Errorf("create oauth manager: %w", err), cfg)
			}
			info, err := mgr.SelectedTokenInfo(ctx, email)
			if err != nil && mgr.CommandTokens() {
				return err
			}
			hasToken := info.Exists
			hasCalendarScope := info.HasScope(oauth.ScopeCalendarReadonly) && (!calAddWrite || info.HasScope(oauth.ScopeCalendarEvents))
			tokenReusable := calendarAddTokenReusable(ctx, mgr, email, appDecision)

			// A token that exists, carries the calendar scope, and matches the
			// client still looks reusable even when its refresh token is expired
			// or revoked. Probe it so a dead token is reauthorized here instead
			// of falling through to buildCalendarClient and failing with a
			// non-interactive invalid_grant that the recovery hint would only
			// tell the user to repeat.
			tokenExpiredOrRevoked := hasToken && hasCalendarScope && tokenReusable &&
				calendarTokenExpiredOrRevoked(ctx, mgr, email)

			// A headless host cannot complete Google's browser consent, and the
			// OAuth device flow does not support Calendar scopes. If this account
			// still needs Calendar authorization, mirror add-account --headless:
			// print copy-the-token instructions and stop — without launching a
			// browser or touching the existing Gmail token. Once the dual-scope
			// token is copied in, re-running add-calendar --headless skips this
			// and registers the calendars (an API call that needs no browser).
			if calAddHeadless && (!hasToken || !hasCalendarScope || !tokenReusable || tokenExpiredOrRevoked) {
				if cfg.OAuth.Tokens.Enabled() {
					accountArgs := oauth.HeadlessAccountArgs("add-calendar", email, oauthApp, false, calAddWrite)
					printCommandHeadlessInstructions(cmd.OutOrStdout(), email, accountArgs, true)
				} else {
					oauth.PrintCalendarHeadlessInstructions(email, cfg.TokensDir(), oauthApp, calAddWrite)
				}
				return nil
			}

			switch {
			case !hasToken:
				fmt.Printf("Authorizing %s for Calendar...\n", email)
				if err := mgr.Authorize(ctx, email); err != nil {
					return wrapOAuthError(err, cfg)
				}
			case tokenExpiredOrRevoked:
				fmt.Printf("Calendar token for %s is expired or revoked. Re-authorizing...\n", email)
				if err := mgr.AuthorizePreservingGrantedScopes(ctx, email); err != nil {
					return wrapOAuthError(err, cfg)
				}
			case !hasCalendarScope:
				headline, body, cancelHint := calendarScopeEscalationPrompt(calAddWrite)
				existingScopes := info.Scopes
				requiredScopes := calendarEscalationScopes(existingScopes,
					calendarShouldPreserveGmail(hasToken, len(info.Scopes) > 0, existingScopes), calAddWrite)
				confirmed, err := cmd.Flags().GetBool(calScopeEscalationConfirmedFlag)
				if err != nil {
					return fmt.Errorf("read --%s flag: %w", calScopeEscalationConfirmedFlag, err)
				}
				if confirmed {
					if err := authorizeScopeEscalation(ctx, email, requiredScopes, mgr); err != nil {
						return err
					}
				} else {
					if err := promptScopeEscalation(ctx, email, requiredScopes,
						headline, body, cancelHint, mgr); err != nil {
						if errors.Is(err, errUserCanceled) {
							return nil
						}
						return err
					}
				}
			case !tokenReusable:
				fmt.Printf("OAuth app for %s requires reauthorization. Authorizing...\n", email)
				if err := mgr.Authorize(ctx, email); err != nil {
					return wrapOAuthError(err, cfg)
				}
			}

			client, err := buildCalendarClient(ctx, email, oauthApp, interactiveStdin(), calAddWrite)
			if err != nil {
				return err
			}
			defer func() { _ = client.Close() }()
			return registerCalendarsAndReport(ctx, cmd.OutOrStdout(), st, client, email, oauthApp,
				oauthAppExplicit || appDecision.BindingChanged)
		},
	}
	cmd.Flags().StringVar(&calAddOAuthApp, "oauth-app", "", "named OAuth app to use")
	cmd.Flags().BoolVar(&calAddWrite, "write", false, "also authorize calendar.events; source configuration still controls writable calendar IDs")
	cmd.Flags().BoolVar(&calAddHeadless, "headless", false, "headless host: print token-copy instructions instead of opening a browser")
	cmd.Flags().BoolVar(&calAddAll, "all-calendars", false, "include reader/freeBusyReader calendars (default: owner+writer)")
	cmd.Flags().StringVar(&calAddMinRole, "min-access-role", "", "minimum access role: owner|writer|reader")
	cmd.Flags().StringSliceVar(&calAddCalendars, "calendars", nil, "comma-separated calendar IDs to register (default: by access role)")
	cmd.Flags().BoolVar(&calAddMicrosoft, "microsoft", false, "archive the calendars of a Microsoft 365 or Outlook.com mailbox through Microsoft Graph (read-only)")
	registerOAuthPreflightedFlag(cmd)
	cmd.Flags().Bool(calScopeEscalationConfirmedFlag, false, "Internal: Calendar scope escalation was already accepted by the frontend CLI")
	if err := cmd.Flags().MarkHidden(calScopeEscalationConfirmedFlag); err != nil {
		panic(err)
	}
	return cmd
}

// registerCalendarsAndReport enumerates the account's calendars through client
// (a live check that Calendar access was actually granted), creates the source
// rows, and reports what was registered plus the follow-up sync command. It is
// shared by add-calendar's user-consent and service-account paths.
func registerCalendarsAndReport(ctx context.Context, out io.Writer, st *store.Store, client gcal.API, email, oauthApp string, oauthAppSet bool) error {
	state := invocationFromContext(ctx)
	var logger *slog.Logger
	if state != nil {
		logger = state.logger
	}
	syncer := calsync.New(client, st, calsync.Options{
		AccountEmail:  email,
		OAuthApp:      oauthApp,
		OAuthAppSet:   oauthAppSet,
		Calendars:     calAddCalendars,
		AllCalendars:  calAddAll,
		MinAccessRole: calAddMinRole,
	})
	if logger != nil {
		syncer = syncer.WithLogger(logger)
	}

	cals, err := syncer.RegisterCalendars(ctx)
	if err != nil {
		return fmt.Errorf("register calendars (was Calendar access granted?): %w", err)
	}
	if len(cals) == 0 {
		_, _ = fmt.Fprintln(out, "No calendars matched the filter (try --all-calendars or --calendars).")
		return nil
	}
	_, _ = fmt.Fprintf(out, "Registered %d calendar(s) for %s:\n", len(cals), email)
	for _, c := range cals {
		_, _ = fmt.Fprintf(out, "  - %s (%s)\n", calendarLabel(c), c.AccessRole)
	}
	_, _ = fmt.Fprintf(out, "\nNext: %s\n", calendarSyncNextCommand(email, oauthApp, calendarSyncNextOptions{
		AllCalendars:  calAddAll,
		MinAccessRole: calAddMinRole,
		Calendars:     calAddCalendars,
	}))
	return nil
}

func runAddCalendarHTTP(cmd *cobra.Command, args []string) error {
	email := normalizeCalendarAccountEmail(args[0])
	if email == "" {
		return usageErr(cmd, errors.New("account email is required"))
	}
	if err := calsync.ValidateMinAccessRole(calAddMinRole); err != nil {
		return usageErr(cmd, err)
	}

	st, _, err := OpenHTTPStore(cmd.Context())
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	plan, err := st.PlanCLIAddCalendar(cmd.Context(), daemonclient.CLIAddCalendarPlanRequest{
		Email:            email,
		OAuthApp:         calAddOAuthApp,
		OAuthAppExplicit: cmd.Flags().Changed("oauth-app"),
		Headless:         calAddHeadless,
		Write:            calAddWrite,
	})
	if err != nil {
		return err
	}
	escalationConfirmed := false
	if plan != nil && plan.NeedsScopeEscalation {
		ok, err := promptAddCalendarScopeEscalation(cmd.InOrStdin(), cmd.OutOrStdout(), *plan)
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
		escalationConfirmed = true
		if err := cmd.Flags().Set(calScopeEscalationConfirmedFlag, "true"); err != nil {
			return fmt.Errorf("set --%s after confirmation: %w", calScopeEscalationConfirmedFlag, err)
		}
	}
	if err := preflightAddCalendarAuthorize(cmd.Context(), email, plan, escalationConfirmed,
		calAddOAuthApp, cmd.Flags().Changed("oauth-app")); err != nil {
		return err
	}
	return runDaemonCLICommandHTTPFromCobra(cmd, args)
}

// preflightCalendarOAuthApp picks the OAuth app for the client-side
// authorization preflight. The daemon-resolved binding wins; against an
// older daemon that does not report one, only an explicitly requested app
// is safe to authorize here (ok=false keeps daemon-side authorization, the
// pre-preflight behavior, instead of guessing the default app and minting
// a token for the wrong client).
func preflightCalendarOAuthApp(
	plan *daemonclient.CLIAddCalendarPlan,
	requestedApp string,
	requestedExplicit bool,
) (app string, needsClientCheck bool, ok bool) {
	if plan.OAuthAppResolved {
		return plan.OAuthApp, plan.NeedsClientCheck, true
	}
	if requestedExplicit {
		return requestedApp, true, true
	}
	return "", false, false
}

// preflightAddCalendarAuthorize completes any Calendar browser authorization
// in this process before proxying, so the daemon subprocess never opens a
// browser or waits on human consent while holding the operation gate. After a
// successful preflight the subprocess re-evaluates the token, finds it valid,
// and skips its own authorization branches. Remote daemons keep daemon-side
// authorization because tokens live on that host; headless mode never opens a
// browser; service-account apps need no browser flow.
func preflightAddCalendarAuthorize(
	ctx context.Context,
	email string,
	plan *daemonclient.CLIAddCalendarPlan,
	escalationConfirmed bool,
	requestedApp string,
	requestedExplicit bool,
) error {
	state := invocationFromContext(ctx)
	if IsRemoteMode(state) || calAddHeadless || plan == nil {
		return nil
	}
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	cfg := state.cfg
	oauthApp, needsClientCheck, ok := preflightCalendarOAuthApp(plan, requestedApp, requestedExplicit)
	if !ok {
		return nil
	}
	if cfg.OAuth.ServiceAccountKeyFor(oauthApp) != "" {
		return nil
	}
	secretsPath, err := cfg.OAuth.CredentialsFor(oauthApp)
	if err != nil {
		return err
	}
	mgr, err := newCalendarOAuthManager(ctx, secretsPath, email, state, calAddWrite)
	if err != nil {
		return wrapOAuthError(fmt.Errorf("create oauth manager: %w", err), cfg)
	}
	info, err := mgr.SelectedTokenInfo(ctx, email)
	if err != nil && mgr.CommandTokens() {
		return err
	}
	hasToken := info.Exists
	hasCalendarScope := info.HasScope(oauth.ScopeCalendarReadonly) && (!calAddWrite || info.HasScope(oauth.ScopeCalendarEvents))
	tokenReusable := hasToken && (!needsClientCheck || mgr.TokenMatchesClient(ctx, email))
	tokenExpiredOrRevoked := hasToken && hasCalendarScope && tokenReusable &&
		calendarTokenExpiredOrRevoked(ctx, mgr, email)

	switch {
	case !hasToken:
		fmt.Printf("Authorizing %s for Calendar...\n", email)
		if err := mgr.Authorize(ctx, email); err != nil {
			return wrapOAuthError(err, cfg)
		}
	case tokenExpiredOrRevoked:
		fmt.Printf("Calendar token for %s is expired or revoked. Re-authorizing...\n", email)
		if err := mgr.AuthorizePreservingGrantedScopes(ctx, email); err != nil {
			return wrapOAuthError(err, cfg)
		}
	case !hasCalendarScope:
		// Scope escalation replaces the granted scope set, so it only runs
		// after the user accepted the plan's warning prompt.
		if !escalationConfirmed {
			return nil
		}
		existingScopes := info.Scopes
		requiredScopes := calendarEscalationScopes(existingScopes,
			calendarShouldPreserveGmail(hasToken, len(info.Scopes) > 0, existingScopes), calAddWrite)
		if err := authorizeScopeEscalation(ctx, email, requiredScopes, mgr); err != nil {
			return err
		}
	case !tokenReusable:
		fmt.Printf("OAuth app for %s requires reauthorization. Authorizing...\n", email)
		if err := mgr.Authorize(ctx, email); err != nil {
			return wrapOAuthError(err, cfg)
		}
	}
	return nil
}

func promptAddCalendarScopeEscalation(
	in io.Reader,
	out io.Writer,
	plan daemonclient.CLIAddCalendarPlan,
) (bool, error) {
	return promptScopeEscalationConfirmation(in, out, plan.Headline, plan.BodyLines, plan.CancelHint)
}

func newSyncCalendarCmd() *cobra.Command {
	cmd := newSyncCalendarLocalCmd()
	runLocal := cmd.RunE
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if !isDaemonCLISubprocess() {
			return runDaemonCLICommandHTTPFromCobra(cmd, args)
		}
		return runLocal(cmd, args)
	}
	return cmd
}

type calendarSyncClientBuilder func(
	context.Context, string, string, bool, ...bool,
) (gcal.API, error)

func newSyncCalendarLocalCmd() *cobra.Command {
	return newSyncCalendarLocalCmdWithClientBuilder(buildCalendarClient)
}

func newSyncCalendarLocalCmdWithClientBuilder(buildClient calendarSyncClientBuilder) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "sync-calendar <name|email>",
		PreRunE: refuseBlankFlags("calendar", "after", "before", "min-access-role"),
		Aliases: []string{"sync-calendar-incremental"},
		Short:   "Sync Google or Microsoft calendar events",
		Long: "Syncs calendar events for an account. The first run (or --full) does a full " +
			"sync that enumerates and registers calendars; subsequent runs are incremental " +
			"via syncToken. The account is resolved from a [[gcal]] config entry (by name or " +
			"email) or used directly as an email. --after/--before bound a full sync only. " +
			"For a Microsoft account, each run reads every event of its registered calendars, " +
			"and --full also registers calendars that the mailbox owns.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) (retErr error) {
			state := invocationFromCommand(cmd)
			if state == nil || state.cfg == nil {
				return errors.New("configuration is unavailable")
			}
			cfg := state.cfg
			logger := state.logger
			ctx := cmd.Context()

			email := normalizeCalendarAccountEmail(args[0])
			oauthAppExplicit := cmd.Flags().Changed("oauth-app")
			oauthAppProvided := oauthAppExplicit
			oauthApp := ""
			if oauthAppProvided {
				oauthApp = calSyncOAuthApp
			}
			calendars := calSyncCalendars
			if src := cfg.GetGCalSource(args[0]); src != nil {
				email = normalizeCalendarAccountEmail(src.Email)
				if !oauthAppProvided && src.OAuthApp != "" {
					oauthApp = src.OAuthApp
					oauthAppProvided = true
				}
				if len(calendars) == 0 {
					calendars = src.Calendars
				}
			}
			if email == "" {
				return usageErr(cmd, errors.New("could not resolve an account email (pass an email or a configured [[gcal]] name)"))
			}

			timeMin, timeMax, err := calendarDateBounds(cmd, calSyncAfter, calSyncBefore)
			if err != nil {
				return err
			}
			if calSyncLimit < 0 {
				return usageErr(cmd, errors.New("--limit must be a non-negative number"))
			}
			hasFullOnlyOptions := calendarSyncHasFullOnlyOptions(timeMin, timeMax, calSyncLimit)
			if err := calsync.ValidateMinAccessRole(calSyncMinRole); err != nil {
				return usageErr(cmd, err)
			}

			st, cleanup, err := openWritableStoreAndInitForInvocation(ctx, state)
			if err != nil {
				return err
			}
			defer cleanup()

			existing, err := st.GetSourcesByTypeAndAccount(sourceTypeCalendar, email)
			if err != nil {
				return fmt.Errorf("load registered calendar sources for %s: %w", email, err)
			}
			hasMS, err := hasMSCalendarSources(st, email)
			if err != nil {
				return err
			}
			if hasMS {
				// With active Google calendars on the same account, the
				// options select among those.
				activeGoogle := len(activeSyncSources(existing)) > 0
				if !activeGoogle {
					if err := rejectMSCalendarSyncFlags(cmd); err != nil {
						return usageErr(cmd, err)
					}
				}
				msErr := runMSCalendarSyncAndReport(ctx, cmd.OutOrStdout(), st, email, calSyncFull, state)
				if !activeGoogle {
					return msErr
				}
				// A Microsoft failure does not stop the Google calendars.
				defer func() { retErr = errors.Join(msErr, retErr) }()
			}
			if err := retiredCalendarSelectionError(existing, calendars); err != nil {
				return err
			}
			activeExisting := activeSyncSources(existing)
			explicitDiscovery := calSyncFull || calSyncAll || calSyncMinRole != "" || hasFullOnlyOptions
			// Scheduled syncs stay quiet when every registered calendar is
			// retired. Explicit full/discovery options still enumerate the account;
			// the syncer skips retired calendars individually while finding new ones.
			if len(existing) > 0 && len(activeExisting) == 0 && len(calendars) == 0 && !explicitDiscovery {
				return nil
			}
			existing = activeExisting
			appDecision, err := calendarSyncOAuthAppDecision(ctx, st, email, existing, oauthApp, oauthAppProvided)
			if err != nil {
				return err
			}
			oauthApp = appDecision.OAuthApp

			client, err := buildClient(ctx, email, oauthApp, interactiveStdin())
			if err != nil {
				return err
			}
			defer func() { _ = client.Close() }()

			syncer := calsync.New(client, st, calsync.Options{
				AccountEmail:  email,
				OAuthApp:      oauthApp,
				OAuthAppSet:   appDecision.OAuthAppSet,
				Calendars:     calendars,
				AllCalendars:  calSyncAll,
				MinAccessRole: calSyncMinRole,
				TimeMin:       timeMin,
				TimeMax:       timeMax,
				Limit:         calSyncLimit,
				NoResume:      calSyncNoResume,
			})
			if logger != nil {
				syncer = syncer.WithLogger(logger)
			}

			var res calsync.Result
			if calendarSyncShouldRunFullForSources(existing, calSyncFull, calSyncAll, calSyncMinRole, calendars, hasFullOnlyOptions) {
				res, err = syncer.Full(ctx)
			} else {
				res, err = syncer.Incremental(ctx)
			}
			if err != nil {
				return err
			}
			fmt.Printf("Calendar sync complete: %d calendar(s), %d event(s) added, %d updated, %d cancelled\n",
				res.CalendarsSynced, res.EventsAdded, res.EventsUpdated, res.EventsCancelled)
			if res.CalendarsRemoved > 0 {
				fmt.Printf("%d calendar(s) no longer on the account; their events are kept and marked deleted.\n"+
					"Later runs skip them. If one comes back, run: %s\n",
					res.CalendarsRemoved, calendarSyncNextCommand(email, oauthApp, calendarSyncNextOptions{
						Full:          true,
						AllCalendars:  calSyncAll,
						MinAccessRole: calSyncMinRole,
						Calendars:     calendars,
					}))
			}
			return rebuildCacheAfterManualSync(cfg.DatabaseDSN(), state)
		},
	}
	cmd.Flags().StringVar(&calSyncOAuthApp, "oauth-app", "", "named OAuth app to use")
	cmd.Flags().BoolVar(&calSyncFull, "full", false, "force a full sync (ignore stored sync tokens)")
	cmd.Flags().IntVar(&calSyncLimit, "limit", 0, "max events per calendar (0 = unlimited)")
	cmd.Flags().StringVar(&calSyncAfter, "after", "", "full-sync only: earliest event date (YYYY-MM-DD)")
	cmd.Flags().StringVar(&calSyncBefore, "before", "", "full-sync only: latest event date (YYYY-MM-DD)")
	cmd.Flags().BoolVar(&calSyncNoResume, "noresume", false, "do not resume an interrupted full sync")
	cmd.Flags().BoolVar(&calSyncAll, "all-calendars", false, "include reader/freeBusyReader calendars")
	cmd.Flags().StringVar(&calSyncMinRole, "min-access-role", "", "minimum access role: owner|writer|reader")
	cmd.Flags().StringSliceVar(&calSyncCalendars, "calendar", nil, "restrict to specific calendar IDs")
	return cmd
}

func calendarAddOAuthScopes(preserveGmail bool, write ...bool) []string {
	scopes := append([]string(nil), oauth.ScopesCalendar...)
	if preserveGmail {
		scopes = append([]string(nil), oauth.ScopesGmailCalendar...)
	}
	if len(write) > 0 && write[0] {
		scopes = appendScopeIfMissing(scopes, oauth.ScopeCalendarEvents)
	}
	return scopes
}

func newCalendarOAuthManager(ctx context.Context, clientSecretsPath config.OAuthApp, account string, state *invocation, write ...bool) (*oauth.Manager, error) {
	state = invocationState(ctx, state)
	if state == nil || state.cfg == nil || state.logger == nil {
		return nil, errors.New("configuration is unavailable")
	}
	cfg := state.cfg
	logger := state.logger
	account = normalizeCalendarAccountEmail(account)
	probe, err := oauth.NewManagerWithCredentials(ctx, clientSecretsPath, cfg.TokensDir(), cfg.OAuth.Tokens, logger, oauth.ScopesCalendar)
	if err != nil {
		return nil, err
	}
	info, err := probe.InspectToken(ctx, account)
	if err != nil && probe.CommandTokens() {
		return nil, err
	}
	scopes := calendarOAuthScopesForAccount(info.Exists, len(info.Scopes) > 0, info.Scopes, write...)
	return probe.WithScopes(scopes).WithTokenInfo(account, info), nil
}

func calendarSyncHasFullOnlyOptions(timeMin, timeMax string, limit int) bool {
	return timeMin != "" || timeMax != "" || limit > 0
}

func calendarSyncShouldRunFullForSources(existing []*store.Source, forceFull bool, allCalendars bool, minRole string, calendars []string, hasFullOnlyOptions bool) bool {
	if forceFull || hasFullOnlyOptions || len(existing) == 0 || allCalendars || minRole != "" {
		return true
	}
	return calendarSelectionMissingRegisteredSource(existing, calendars)
}

func calendarSelectionMissingRegisteredSource(existing []*store.Source, calendars []string) bool {
	registered := calendarRegisteredIDs(existing)
	if len(registered) == 0 {
		return true
	}
	if len(calendars) == 0 {
		return false
	}
	for _, calendarID := range calendars {
		if _, ok := registered[calendarID]; !ok {
			return true
		}
	}
	return false
}

func calendarRegisteredIDs(sources []*store.Source) map[string]struct{} {
	ids := make(map[string]struct{}, len(sources))
	for _, src := range sources {
		if src == nil || !src.SyncConfig.Valid || src.SyncConfig.String == "" {
			continue
		}
		var cfg struct {
			CalendarID string `json:"calendar_id"`
		}
		if err := json.Unmarshal([]byte(src.SyncConfig.String), &cfg); err != nil {
			continue
		}
		if cfg.CalendarID != "" {
			ids[cfg.CalendarID] = struct{}{}
		}
	}
	return ids
}

func retiredCalendarSelectionError(sources []*store.Source, calendarIDs []string) error {
	if len(calendarIDs) == 0 {
		return nil
	}
	selected := make(map[string]struct{}, len(calendarIDs))
	for _, calendarID := range calendarIDs {
		selected[calendarID] = struct{}{}
	}
	for _, src := range sources {
		if src == nil || src.MergedIntoSourceID == 0 || !src.SyncConfig.Valid || src.SyncConfig.String == "" {
			continue
		}
		var cfg struct {
			CalendarID string `json:"calendar_id"`
		}
		if err := json.Unmarshal([]byte(src.SyncConfig.String), &cfg); err != nil {
			continue
		}
		if _, ok := selected[cfg.CalendarID]; ok {
			return fmt.Errorf("calendar %q source is retired: %w", cfg.CalendarID, store.ErrSourceRetired)
		}
	}
	return nil
}

func calendarEscalationScopes(existingScopes []string, preserveGmail bool, write ...bool) []string {
	scopes := append([]string(nil), existingScopes...)
	required := calendarAddOAuthScopes(preserveGmail, write...)
	// Preserving Gmail must not mean re-widening it. calendarAddOAuthScopes
	// returns the full Gmail bundle, so an account narrowed to read-only via
	// `add-account --readonly` would silently regain write access just by
	// adding Calendar. Keep the Gmail access it actually has.
	if oauth.IsNarrowedGmailGrant(existingScopes) {
		required = oauth.WithoutGmailWriteScopes(required)
	}
	for _, scope := range required {
		scopes = appendScopeIfMissing(scopes, scope)
	}
	return scopes
}

func calendarScopeEscalationPrompt(write ...bool) (string, []string, string) {
	if len(write) > 0 && write[0] {
		return "CALENDAR EVENT WRITE ACCESS REQUIRED", []string{
			"Calendar control needs calendar.events permission to create or change events.",
			"Source write_calendars and invite_calendars still restrict allowed calendars.",
			"Re-consent preserves Gmail and other granted Google scopes. Keep every existing permission checked.",
		}, "Cancelled. Calendar write access was not granted."
	}

	return "CALENDAR ACCESS REQUIRED", []string{
		"Calendar sync needs read-only Calendar access.",
		"",
		"Re-authorizing REPLACES the granted scopes, so msgvault will",
		"re-request Gmail, Calendar, and any already granted Google",
		"scopes together. On the consent screen, keep every existing",
		"permission checked or Google will remove that access for this",
		"account.",
	}, "Cancelled. Calendar was not added."
}

func planCLIAddCalendar(
	ctx context.Context,
	st *store.Store,
	req api.CLIAddCalendarPlanRequest,
) (api.CLIAddCalendarPlanResponse, error) {
	state := invocationFromContext(ctx)
	if state == nil || state.cfg == nil {
		return api.CLIAddCalendarPlanResponse{}, errors.New("configuration is unavailable")
	}
	cfg := state.cfg
	email := normalizeCalendarAccountEmail(req.Email)
	if email == "" {
		return api.CLIAddCalendarPlanResponse{}, errors.New("account email is required")
	}
	appDecision, err := calendarAddOAuthAppDecision(ctx, st, email, req.OAuthApp, req.OAuthAppExplicit)
	if err != nil {
		return api.CLIAddCalendarPlanResponse{}, err
	}
	oauthApp := appDecision.OAuthApp

	// A service-account app has no per-user token to inspect and never needs a
	// consent or scope-escalation round trip, so report the resolved binding
	// without reaching for client secrets it does not have.
	if cfg.OAuth.ServiceAccountKeyFor(oauthApp) != "" {
		return api.CLIAddCalendarPlanResponse{
			OAuthApp:         oauthApp,
			OAuthAppResolved: true,
			NeedsClientCheck: appDecision.NeedsClientCheck,
		}, nil
	}

	secretsPath, err := cfg.OAuth.CredentialsFor(oauthApp)
	if err != nil {
		return api.CLIAddCalendarPlanResponse{}, err
	}
	mgr, err := newCalendarOAuthManager(ctx, secretsPath, email, state, req.Write)
	if err != nil {
		return api.CLIAddCalendarPlanResponse{}, wrapOAuthError(fmt.Errorf("create oauth manager: %w", err), cfg)
	}
	// The resolved app binding is returned even when no escalation is
	// needed: the frontend uses it to run any required browser
	// authorization client-side before proxying.
	plan := api.CLIAddCalendarPlanResponse{
		OAuthApp:         oauthApp,
		OAuthAppResolved: true,
		NeedsClientCheck: appDecision.NeedsClientCheck,
	}
	hasToken := mgr.HasToken(ctx, email)
	hasCalendarScope := mgr.HasScope(ctx, email, oauth.ScopeCalendarReadonly) && (!req.Write || mgr.HasScope(ctx, email, oauth.ScopeCalendarEvents))
	if req.Headless || !hasToken || hasCalendarScope {
		return plan, nil
	}

	headline, body, cancelHint := calendarScopeEscalationPrompt(req.Write)
	plan.NeedsScopeEscalation = true
	plan.Headline = headline
	plan.BodyLines = body
	plan.CancelHint = cancelHint
	return plan, nil
}

func calendarOAuthScopesForAccount(hasToken bool, hasScopeMetadata bool, existingScopes []string, write ...bool) []string {
	return calendarEscalationScopes(existingScopes,
		calendarShouldPreserveGmail(hasToken, hasScopeMetadata, existingScopes), write...)
}

func calendarShouldPreserveGmail(hasToken bool, hasScopeMetadata bool, existingScopes []string) bool {
	if hasAnyScope(existingScopes, oauth.Scopes) {
		return true
	}
	return hasToken && !hasScopeMetadata
}

func hasAnyScope(scopes []string, candidates []string) bool {
	for _, scope := range scopes {
		if slices.Contains(candidates, scope) {
			return true
		}
	}
	return false
}

func calendarEscalationScopesForAccount(ctx context.Context, account string, clientSecretsPath config.OAuthApp, state *invocation) ([]string, error) {
	state = invocationState(ctx, state)
	if state == nil || state.cfg == nil || state.logger == nil {
		return nil, errors.New("configuration is unavailable")
	}
	cfg := state.cfg
	logger := state.logger
	account = normalizeCalendarAccountEmail(account)
	mgr, err := oauth.NewManagerWithCredentials(ctx, clientSecretsPath, cfg.TokensDir(), cfg.OAuth.Tokens, logger, oauth.ScopesGmailCalendar)
	if err != nil {
		return nil, fmt.Errorf("create oauth manager: %w", err)
	}
	info, err := mgr.InspectToken(ctx, account)
	if err != nil && mgr.CommandTokens() {
		return nil, err
	}
	return calendarOAuthScopesForAccount(info.Exists, len(info.Scopes) > 0, info.Scopes), nil
}

func calendarStoredOAuthApp(sources []*store.Source) string {
	for _, src := range sources {
		if app := sourceOAuthApp(src); app != "" {
			return app
		}
	}
	return ""
}

func calendarStoredAccountOAuthApp(ctx context.Context, st *store.Store, email string, calendarSources []*store.Source) (string, error) {
	if app := calendarStoredOAuthApp(calendarSources); app != "" {
		return app, nil
	}
	if len(calendarSources) > 0 {
		return "", nil
	}
	src, err := calendarGmailSourceForAccount(ctx, st, email)
	if errors.Is(err, errGmailSourceNotFound) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("look up gmail source for %s: %w", email, err)
	}
	return sourceOAuthApp(src), nil
}

func calendarGmailSourceForAccount(ctx context.Context, st *store.Store, email string) (*store.Source, error) {
	sources, err := st.ListSourcesContext(ctx, sourceTypeGmail)
	if err != nil {
		return nil, err
	}
	for _, src := range sources {
		if store.EqualIdentifier(src.Identifier, email) {
			return src, nil
		}
	}
	return nil, errGmailSourceNotFound
}

func normalizeCalendarAccountEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

type calendarAddOAuthApp struct {
	OAuthApp         string
	BindingChanged   bool
	NeedsClientCheck bool
}

type calendarTokenClientMatcher interface {
	HasToken(ctx context.Context, email string) bool
	TokenMatchesClient(ctx context.Context, email string) bool
}

func calendarAddOAuthAppDecision(ctx context.Context, st *store.Store, email, requestedApp string, explicit bool) (calendarAddOAuthApp, error) {
	email = normalizeCalendarAccountEmail(email)
	sources, err := st.GetSourcesByTypeAndAccountContext(ctx, sourceTypeCalendar, email)
	if err != nil {
		return calendarAddOAuthApp{}, fmt.Errorf("load registered calendar sources for %s: %w", email, err)
	}

	resolvedApp := requestedApp
	if !explicit && resolvedApp == "" {
		resolvedApp, err = calendarStoredAccountOAuthApp(ctx, st, email, sources)
		if err != nil {
			return calendarAddOAuthApp{}, err
		}
	}

	bindingChanged := false
	if explicit {
		for _, src := range sources {
			if sourceOAuthApp(src) != requestedApp {
				bindingChanged = true
				break
			}
		}
	}

	return calendarAddOAuthApp{
		OAuthApp:         resolvedApp,
		BindingChanged:   bindingChanged,
		NeedsClientCheck: bindingChanged || explicit || resolvedApp != "",
	}, nil
}

func calendarAddTokenReusable(
	ctx context.Context, mgr calendarTokenClientMatcher, email string, app calendarAddOAuthApp,
) bool {
	if !mgr.HasToken(ctx, email) {
		return false
	}
	if app.NeedsClientCheck {
		return mgr.TokenMatchesClient(ctx, email)
	}
	return true
}

// calendarTokenRefreshProber is the subset of oauth.Manager used to detect an
// expired or revoked Calendar refresh token.
type calendarTokenRefreshProber interface {
	HasToken(ctx context.Context, email string) bool
	ForceRefresh(ctx context.Context, email string) error
}

// calendarTokenExpiredOrRevoked reports whether a stored Calendar token can no
// longer be refreshed (Google returns invalid_grant). Such a token still passes
// HasToken/HasScope/TokenMatchesClient, so add-calendar would otherwise treat it
// as reusable and fail later in buildCalendarClient with a non-interactive
// invalid_grant. Detecting it up front lets add-calendar reauthorize (browser)
// or print headless copy-token instructions instead. The probe forces a refresh
// grant rather than reading the cached access token, so a revoked refresh token
// is caught even while the stored access token is still unexpired. Transient
// failures (network, context cancellation) are not treated as expiry, so a
// flaky probe does not force a needless reauthorization.
func calendarTokenExpiredOrRevoked(ctx context.Context, mgr calendarTokenRefreshProber, email string) bool {
	if !mgr.HasToken(ctx, email) {
		return false
	}
	if err := mgr.ForceRefresh(ctx, email); err != nil {
		return isAuthInvalidError(err)
	}
	return false
}

type calendarSyncOAuthApp struct {
	OAuthApp    string
	OAuthAppSet bool
}

func calendarSyncOAuthAppDecision(
	ctx context.Context,
	st *store.Store,
	email string,
	existing []*store.Source,
	requestedApp string,
	provided bool,
) (calendarSyncOAuthApp, error) {
	if provided {
		return calendarSyncOAuthApp{OAuthApp: requestedApp, OAuthAppSet: true}, nil
	}
	app, err := calendarStoredAccountOAuthApp(ctx, st, email, existing)
	if err != nil {
		return calendarSyncOAuthApp{}, err
	}
	return calendarSyncOAuthApp{OAuthApp: app}, nil
}

type calendarSyncNextOptions struct {
	Full          bool
	AllCalendars  bool
	MinAccessRole string
	Calendars     []string
}

func calendarSyncNextCommand(email, oauthApp string, opts calendarSyncNextOptions) string {
	parts := []string{daemonService, "sync-calendar"}
	if oauthApp != "" {
		parts = append(parts, "--oauth-app", oauthApp)
	}
	if opts.Full {
		parts = append(parts, "--full")
	}
	if opts.AllCalendars {
		parts = append(parts, "--all-calendars")
	}
	if opts.MinAccessRole != "" {
		parts = append(parts, "--min-access-role", opts.MinAccessRole)
	}
	for _, calendarID := range opts.Calendars {
		calendarID = strings.TrimSpace(calendarID)
		if calendarID == "" {
			continue
		}
		parts = append(parts, "--calendar", calendarID)
	}
	parts = append(parts, email)
	return strings.Join(parts, " ")
}

// buildCalendarClient constructs a gcal.API client. The OAuth token is keyed on
// the account email (never a calendar source identifier). If reauth is needed,
// it preserves Gmail only for existing Gmail/legacy tokens; Calendar-only tokens
// stay Calendar-only. The limiter is sized for the Calendar per-user budget.
func buildCalendarClient(ctx context.Context, accountEmail, oauthApp string, interactive bool, write ...bool) (gcal.API, error) {
	state := invocationFromContext(ctx)
	if state == nil || state.cfg == nil || state.logger == nil {
		return nil, errors.New("configuration is unavailable")
	}
	cfg := state.cfg
	logger := state.logger
	accountEmail = normalizeCalendarAccountEmail(accountEmail)
	var tokenSource oauth2.TokenSource

	if saKeyPath := cfg.OAuth.ServiceAccountKeyFor(oauthApp); saKeyPath != "" {
		saMgr, err := oauth.NewServiceAccountManager(saKeyPath, calendarAddOAuthScopes(false, write...))
		if err != nil {
			return nil, fmt.Errorf("service account: %w", err)
		}
		tokenSource, err = saMgr.TokenSource(ctx, accountEmail)
		if err != nil {
			return nil, err
		}
	} else {
		secretsPath, err := cfg.OAuth.CredentialsFor(oauthApp)
		if err != nil {
			return nil, err
		}
		mgr, err := newCalendarOAuthManager(ctx, secretsPath, accountEmail, state, write...)
		if err != nil {
			return nil, wrapOAuthError(fmt.Errorf("create oauth manager: %w", err), cfg)
		}
		if err := requireCalendarTokenForSync(ctx, mgr, accountEmail); err != nil {
			return nil, err
		}
		if len(write) > 0 && write[0] && !mgr.HasScope(ctx, accountEmail, oauth.ScopeCalendarEvents) {
			return nil, fmt.Errorf("%w: calendar event writes are not authorized; run 'msgvault add-calendar %s --write'", calcontrol.ErrDenied, accountEmail)
		}
		tokenSource, err = getTokenSourceWithReauth(ctx, mgr, accountEmail, interactive, calendarReauthHint)
		if err != nil {
			return nil, err
		}
	}

	return gcal.NewClient(tokenSource,
		gcal.WithLogger(logger),
		gcal.WithRateLimiter(gmail.NewRateLimiterWithCapacity(10, 8)),
	), nil
}

func requireCalendarTokenForSync(ctx context.Context, mgr *oauth.Manager, accountEmail string) error {
	if !mgr.HasToken(ctx, accountEmail) {
		return calendarTokenActionError(accountEmail)
	}
	if !mgr.HasScopeMetadata(ctx, accountEmail) || !mgr.HasScope(ctx, accountEmail, oauth.ScopeCalendarReadonly) {
		return calendarTokenActionError(accountEmail)
	}
	return nil
}

func calendarTokenActionError(accountEmail string) error {
	return fmt.Errorf(
		"%w: calendar access for %s is not authorized; run 'msgvault add-calendar %s' to grant %s",
		calcontrol.ErrDenied,
		accountEmail,
		accountEmail,
		oauth.ScopeCalendarReadonly,
	)
}

// runConfiguredGCalSync runs one configured [[gcal]] source. It is shared by the
// sync-calendar CLI and the daemon scheduler (serve), which passes its single
// Store. The first run full-syncs (and registers calendars); later runs are
// incremental. Embedding is picked up later by scan-and-fill via embed_gen=NULL.
func runConfiguredGCalSync(ctx context.Context, st *store.Store, src config.GCalSource) error {
	return runConfiguredGCalSyncWithClientBuilder(ctx, st, src, buildCalendarClient)
}

func runConfiguredGCalSyncWithClientBuilder(ctx context.Context, st *store.Store, src config.GCalSource, buildClient calendarSyncClientBuilder) (err error) {
	state := invocationFromContext(ctx)
	if state == nil || state.cfg == nil || state.logger == nil {
		return errors.New("configuration is unavailable")
	}
	logger := state.logger
	email := normalizeCalendarAccountEmail(src.Email)
	if email == "" {
		return fmt.Errorf("gcal source %q email is required", src.Name)
	}
	// A [[gcal]] entry also schedules a Microsoft calendar account.
	hasMS, lookupErr := hasMSCalendarSources(st, email)
	if lookupErr != nil {
		return lookupErr
	}
	if hasMS {
		// Even a failed sync can have stored Microsoft events, so every
		// return path refreshes the cache once.
		refreshed := false
		defer func() {
			if !refreshed {
				err = errors.Join(err, rebuildCacheAfterScheduledSync(ctx, "gcal:"+src.Name))
			}
		}()
		_, msErr := runMSCalendarSync(ctx, st, email, false, state)
		google, googleErr := st.GetSourcesByTypeAndAccount(sourceTypeCalendar, email)
		if googleErr != nil {
			return errors.Join(msErr, googleErr)
		}
		// Calendars the entry lists are Google calendars, registered or not.
		if len(activeSyncSources(google)) == 0 && len(src.Calendars) == 0 {
			return msErr
		}
		// A Microsoft failure does not stop the Google calendars.
		return errors.Join(msErr, runConfiguredGoogleCalendarSync(ctx, st, src, email, buildClient, logger, &refreshed))
	}
	return runConfiguredGoogleCalendarSync(ctx, st, src, email, buildClient, logger, nil)
}

// runConfiguredGoogleCalendarSync syncs the Google calendars of a [[gcal]]
// entry. It sets *refreshed when it refreshes the cache itself.
func runConfiguredGoogleCalendarSync(ctx context.Context, st *store.Store, src config.GCalSource, email string, buildClient calendarSyncClientBuilder, logger *slog.Logger, refreshed *bool) error {
	existing, err := st.GetSourcesByTypeAndAccountContext(ctx, sourceTypeCalendar, email)
	if err != nil {
		return fmt.Errorf("load registered calendar sources for %s: %w", email, err)
	}
	activeExisting := activeSyncSources(existing)
	if len(src.Calendars) > 0 {
		retiredIDs := calendarRegisteredIDs(slices.DeleteFunc(slices.Clone(existing), func(source *store.Source) bool {
			return source.MergedIntoSourceID == 0
		}))
		src.Calendars = slices.DeleteFunc(slices.Clone(src.Calendars), func(id string) bool {
			_, retired := retiredIDs[id]
			return retired
		})
		if len(src.Calendars) == 0 {
			return nil
		}
	} else if len(existing) > 0 && len(activeExisting) == 0 {
		return nil
	}
	existing = activeExisting
	appDecision, err := calendarSyncOAuthAppDecision(ctx, st, email, existing, src.OAuthApp, src.OAuthApp != "")
	if err != nil {
		return recordSyncAttempt(ctx, sourceTypeCalendar, email, err)
	}

	client, err := buildClient(ctx, email, appDecision.OAuthApp, false)
	if err != nil {
		return recordSyncAttempt(ctx, sourceTypeCalendar, email, err)
	}
	defer func() { _ = client.Close() }()

	syncer := calsync.New(client, st, calsync.Options{
		AccountEmail: email,
		OAuthApp:     appDecision.OAuthApp,
		OAuthAppSet:  appDecision.OAuthAppSet,
		Calendars:    src.Calendars,
	})
	if logger != nil {
		syncer = syncer.WithLogger(logger)
	}

	if calendarSyncShouldRunFullForSources(existing, false, false, "", src.Calendars, false) {
		_, err = syncer.Full(ctx)
	} else {
		_, err = syncer.Incremental(ctx)
	}
	_ = recordSyncAttempt(ctx, sourceTypeCalendar, email, err)
	if err != nil {
		return err
	}
	if refreshed != nil {
		*refreshed = true
	}
	return rebuildCacheAfterScheduledSync(ctx, "gcal:"+src.Name)
}

func calendarDateBounds(cmd *cobra.Command, after, before string) (string, string, error) {
	var tmin, tmax string
	if after != "" {
		t, err := time.Parse("2006-01-02", after)
		if err != nil {
			return "", "", usageErr(cmd, fmt.Errorf("invalid --after %q (expected YYYY-MM-DD): %w", after, err))
		}
		tmin = t.UTC().Format(time.RFC3339)
	}
	if before != "" {
		t, err := time.Parse("2006-01-02", before)
		if err != nil {
			return "", "", usageErr(cmd, fmt.Errorf("invalid --before %q (expected YYYY-MM-DD): %w", before, err))
		}
		tmax = t.UTC().Format(time.RFC3339)
	}
	return tmin, tmax, nil
}

func calendarLabel(c gcal.Calendar) string {
	if c.Summary != "" {
		return c.Summary + " [" + c.ID + "]"
	}
	return c.ID
}
