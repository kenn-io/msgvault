package cmd

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/carddav"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/mscalendar"
	"go.kenn.io/msgvault/internal/oauth"
	"go.kenn.io/msgvault/internal/store"
)

// Settings that use a sign-in without having a source of their own.
const (
	signInKindSchedule       = "accounts"
	signInKindDriveBackup    = "synctech_sms"
	signInKindGoogleContacts = "carddav-google"
)

// signInUser is an account or setting that may use a stored sign-in.
type signInUser struct {
	kind    string // source type, or one of the signInKind constants
	name    string // shown to the user
	account string
	app     string
	source  *store.Source // nil for a setting
}

type signInUse int

const (
	signInUnused signInUse = iota
	// signInGrantUsed means that another stored token has the same access at
	// the provider, so revoking either one stops both.
	signInGrantUsed
	signInTokenUsed
)

// signInUsers names everything that still uses a sign-in after a source of kind
// and account is gone. uses decides for one candidate. When any answer is
// unknown, the error comes with signInTokenUsed: a sign-in that is left behind
// does less harm than lost access.
func signInUsers(
	ctx context.Context, s *store.Store, cfg *config.Config, kind, account string,
	uses func(signInUser) (signInUse, error),
) ([]string, signInUse, error) {
	candidates, err := signInCandidates(ctx, s, cfg, kind, account)
	if err != nil {
		return nil, signInTokenUsed, err
	}
	var names []string
	result := signInUnused
	for _, user := range candidates {
		if slices.Contains(names, user.name) {
			continue
		}
		use, err := uses(user)
		if err != nil {
			return nil, signInTokenUsed, fmt.Errorf("%s: %w", user.name, err)
		}
		if use != signInUnused {
			names = append(names, user.name)
			result = max(result, use)
		}
	}
	return names, result, nil
}

// signInCandidates lists live sources and the settings that need no source. The
// removed account's own settings don't count once nothing else uses them, because
// removal leaves them behind.
func signInCandidates(ctx context.Context, s *store.Store, cfg *config.Config, kind, account string) ([]signInUser, error) {
	sources, err := s.ListSourcesContext(ctx, "")
	if err != nil {
		return nil, fmt.Errorf("list remaining accounts: %w", err)
	}
	var users []signInUser
	for _, source := range sources {
		if source.MergedIntoSourceID != 0 {
			continue
		}
		user := signInUser{kind: source.SourceType, account: source.Identifier, app: sourceOAuthApp(source), source: source}
		switch source.SourceType {
		case sourceTypeGmail, "":
			user.kind, user.name = sourceTypeGmail, "Gmail account "+source.Identifier
		case sourceTypeCalendar:
			user.account = calendarSourceAccount(source)
			user.name = "Google calendars of " + user.account
		case mscalendar.SourceType:
			user.account = calendarSourceAccount(source)
			user.name = "Microsoft calendars of " + user.account
		case sourceTypeMSMail:
			user.name = "Microsoft mail account " + source.Identifier
		case sourceTypeIMAP:
			user.name = "IMAP account " + source.Identifier
		case sourceTypeBeeper:
			user.name = "Beeper account " + source.Identifier
		case sourceTypeDiscord:
			user.name = "Discord server " + source.Identifier
		default:
			continue
		}
		users = append(users, user)
	}
	calendarsOf := func(kind, account string) []*store.Source {
		var calendars []*store.Source
		for _, user := range users {
			if user.kind == kind && user.account == account {
				calendars = append(calendars, user.source)
			}
		}
		return calendars
	}
	var settings []signInUser
	for _, entry := range cfg.Accounts {
		if kind == sourceTypeGmail && entry.Email == account {
			continue
		}
		direct, err := schedulesGmailDirectly(ctx, s, entry.Email)
		if err != nil {
			return nil, err
		}
		if direct {
			settings = append(settings, signInUser{kind: signInKindSchedule, account: entry.Email,
				name: "[[accounts]] entry " + entry.Email})
		}
	}
	for _, entry := range cfg.GCal {
		email := normalizeCalendarAccountEmail(entry.Email)
		google := calendarsOf(sourceTypeCalendar, email)
		if kind == sourceTypeCalendar && email == account && len(google) == 0 {
			continue
		}
		// As in the scheduled sync, an entry can stand for a Microsoft account
		// only, and without an app of its own it signs in as its calendars do.
		if len(google) == 0 && len(entry.Calendars) == 0 && len(calendarsOf(mscalendar.SourceType, email)) > 0 {
			continue
		}
		settings = append(settings, signInUser{kind: sourceTypeCalendar, account: email,
			app: cmp.Or(entry.OAuthApp, calendarStoredOAuthApp(google)), name: "[[gcal]] entry " + entry.Name})
	}
	users = append(users, settings...)
	for _, entry := range cfg.SynctechSMS.Sources {
		if entry.Backend == "drive" {
			users = append(users, signInUser{kind: signInKindDriveBackup, account: entry.GoogleAccount,
				app: entry.OAuthApp, name: "SMS backup from Google Drive " + entry.Name})
		}
	}
	contacts := maps.Clone(cfg.CardDAVConnections)
	if contacts == nil {
		contacts = make(map[string]config.CardDAVConfig, 1)
	}
	contacts[config.DefaultCardDAVConnection] = cfg.CardDAV
	for _, name := range slices.Sorted(maps.Keys(contacts)) {
		if entry := contacts[name]; entry.Provider == "google" {
			users = append(users, signInUser{kind: signInKindGoogleContacts, account: entry.Username,
				app: entry.OAuthApp, name: "Google Contacts connection " + name})
		}
	}
	return users, nil
}

// schedulesGmailDirectly reports whether a scheduled sync of email finds no
// source and so signs in to Gmail with email itself.
func schedulesGmailDirectly(ctx context.Context, s *store.Store, email string) (bool, error) {
	sources, retired, err := findScheduledSyncSources(ctx, s, email)
	if err != nil {
		return false, fmt.Errorf("find scheduled account %s: %w", email, err)
	}
	return len(sources) == 0 && !retired, nil
}

// calendarSourceAccount returns the address that signs in for a calendar.
// Identifiers are "<account>/<calendar>".
func calendarSourceAccount(source *store.Source) string {
	var saved struct {
		AccountEmail string `json:"account_email"`
	}
	if err := json.Unmarshal([]byte(source.SyncConfig.String), &saved); err != nil || strings.TrimSpace(saved.AccountEmail) == "" {
		saved.AccountEmail, _, _ = strings.Cut(source.Identifier, "/")
	}
	return normalizeCalendarAccountEmail(saved.AccountEmail)
}

// reportKeptSignIn tells the user why a removal left a sign-in in place.
func reportKeptSignIn(cmd *cobra.Command, provider, account string, users []string, err error) {
	if err != nil {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
			"Warning: could not check what still uses the %s sign-in for %s; the credential was preserved: %v\n",
			provider, account, err)
		return
	}
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Kept the %s sign-in for %s. Still used by: %s\n",
		provider, account, strings.Join(users, ", "))
}

// removeGoogleSignIn revokes and deletes a Google sign-in unless something else
// still uses it. A token whose access is shared through another stored token is
// deleted without revoking.
func removeGoogleSignIn(cmd *cobra.Command, s *store.Store, cfg *config.Config, removedType, email string) {
	ctx := cmd.Context()
	manager := oauth.NewStoredTokenManager(cfg.TokensDir(), cfg.OAuth.Tokens)
	if info, err := manager.InspectToken(ctx, email); err == nil && !info.Exists {
		return
	}
	users, use, err := signInUsers(ctx, s, cfg, removedType, email, func(user signInUser) (signInUse, error) {
		return googleSignInUse(ctx, cfg, manager, email, user)
	})
	if use != signInUnused {
		reportKeptSignIn(cmd, "Google", email, users, err)
	}
	if use != signInUnused && err == nil {
		_, _ = fmt.Fprintln(cmd.OutOrStdout(), "To end all of this access anyway, go to https://myaccount.google.com/permissions")
	}
	if use == signInTokenUsed {
		if removedType == sourceTypeGmail {
			warnLeftoverGmailSchedule(cmd, s, cfg, manager, email)
		}
		return
	}
	// Revoke the grant at Google before deleting the local file, so copies of
	// the refresh token do not outlive the account: a later re-add has no way
	// to know this grant ever existed. Best-effort, because the credential may
	// already be dead and removal must still complete.
	if use == signInUnused {
		if err := manager.RevokeToken(ctx, email); err != nil &&
			!errors.Is(err, os.ErrNotExist) && !errors.Is(err, oauth.ErrRevokeCredentialInvalid) {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
				"Warning: could not revoke Google grant for %s (revoke it at https://myaccount.google.com/permissions): %v\n",
				email, err)
		}
	}
	if err := manager.DeleteToken(ctx, email); err != nil {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Warning: could not remove Google token: %v\n", err)
	}
}

func googleSignInUse(ctx context.Context, cfg *config.Config, manager *oauth.Manager, email string, user signInUser) (signInUse, error) {
	switch user.kind {
	case sourceTypeGmail, sourceTypeCalendar, signInKindSchedule, signInKindDriveBackup, signInKindGoogleContacts:
	default:
		return signInUnused, nil
	}
	if !oauth.SameGoogleAccount(email, user.account) {
		return signInUnused, nil
	}
	owner := manager
	if user.kind == signInKindGoogleContacts {
		dedicated := carddav.DedicatedGoogleTokens(manager, user.app)
		info, err := dedicated.InspectToken(ctx, user.account)
		if err != nil && !errors.Is(err, oauth.ErrInvalidTokenJSON) {
			return signInTokenUsed, err
		}
		if info.Exists {
			owner = dedicated
		}
	} else if user.kind != signInKindDriveBackup && cfg.OAuth.ServiceAccountKeyFor(user.app) != "" {
		return signInUnused, nil
	}
	if owner == manager {
		same, err := sameTokenFile(manager.TokenPath(email), manager.TokenPath(user.account))
		if err != nil || same {
			return signInTokenUsed, err
		}
	}
	shared, err := manager.SharesGrant(ctx, email, owner, user.account)
	if err != nil {
		return signInTokenUsed, err
	}
	if shared {
		return signInGrantUsed, nil
	}
	return signInUnused, nil
}

// warnLeftoverGmailSchedule covers a removed account that is still scheduled.
// Its sign-in still works, so the next run would add the account again.
func warnLeftoverGmailSchedule(cmd *cobra.Command, s *store.Store, cfg *config.Config, manager *oauth.Manager, email string) {
	for _, entry := range cfg.ScheduledAccounts() {
		if same, err := sameTokenFile(manager.TokenPath(entry.Email), manager.TokenPath(email)); err != nil || !same {
			continue
		}
		if direct, err := schedulesGmailDirectly(cmd.Context(), s, entry.Email); err != nil || !direct {
			continue
		}
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(),
			"Warning: config.toml still schedules %s. Delete its [[accounts]] entry and restart the daemon, or the next scheduled sync adds the account again without its mail.\n",
			entry.Email)
		return
	}
}

func sameTokenFile(first, second string) (bool, error) {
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
