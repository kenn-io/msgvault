package cmd

import (
	"bytes"
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/beeper/desktop"
	"go.kenn.io/msgvault/internal/carddav"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/discord"
	"go.kenn.io/msgvault/internal/microsoft"
	"go.kenn.io/msgvault/internal/mscalendar"
	"go.kenn.io/msgvault/internal/oauth"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

const (
	signInTestEmail  = "user.name@gmail.com"
	signInTestAlias  = "username@gmail.com"
	signInTestUpper  = "User.Name@gmail.com"
	signInTestClient = "client-a"
)

type signInFixture struct {
	t       *testing.T
	cfg     *config.Config
	store   *store.Store
	revoked int
}

// newSignInFixture answers the revoke request itself and fails the test on any
// other request, so nothing reaches a provider.
func newSignInFixture(t *testing.T) *signInFixture {
	t.Helper()
	dir := t.TempDir()
	f := &signInFixture{t: t, cfg: lifecycleTestConfig(dir), store: testutil.NewTestStore(t)}
	require.NoError(t, os.MkdirAll(f.cfg.TokensDir(), 0o700))
	previous := http.DefaultTransport
	http.DefaultTransport = testTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != "https://oauth2.googleapis.com/revoke" {
			return nil, fmt.Errorf("unexpected request to %s", r.URL)
		}
		f.revoked++
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
	})
	t.Cleanup(func() { http.DefaultTransport = previous })
	return f
}

func (f *signInFixture) tokens() *oauth.Manager {
	return oauth.NewStoredTokenManager(f.cfg.TokensDir(), f.cfg.OAuth.Tokens)
}

func (f *signInFixture) saveToken(manager *oauth.Manager, email, client string) {
	f.t.Helper()
	path := manager.TokenPath(email)
	require.NoError(f.t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(f.t, os.WriteFile(path, fmt.Appendf(nil,
		`{"access_token":"synthetic","refresh_token":"synthetic-refresh","client_id":%q}`, client), 0o600))
}

func (f *signInFixture) source(sourceType, identifier string) *store.Source {
	f.t.Helper()
	source, err := f.store.GetOrCreateSource(sourceType, identifier)
	require.NoError(f.t, err)
	return source
}

func (f *signInFixture) calendar(sourceType, email, id string) *store.Source {
	f.t.Helper()
	source := f.source(sourceType, email+"/"+id)
	saved := fmt.Sprintf(`{"account_email":%q,"calendar_id":%q}`, email, id)
	require.NoError(f.t, f.store.UpdateSourceSyncConfig(f.t.Context(), source.ID, saved))
	source.SyncConfig = sql.NullString{String: saved, Valid: true}
	return source
}

func (f *signInFixture) serviceAccountCalendar() {
	f.t.Helper()
	f.cfg.OAuth.Apps = map[string]config.OAuthApp{"robot": {ServiceAccountKey: "synthetic.json"}}
	source := f.calendar(sourceTypeCalendar, signInTestEmail, "robot")
	require.NoError(f.t, f.store.UpdateSourceOAuthApp(f.t.Context(), source.ID, sql.NullString{String: "robot", Valid: true}))
}

// remove deletes the source and then runs clean as remove-account does.
func (f *signInFixture) remove(source *store.Source) string {
	f.t.Helper()
	_, _, err := f.store.RemoveSourceSerialized(f.t.Context(), source.ID)
	require.NoError(f.t, err)
	return f.clean(source)
}

func (f *signInFixture) clean(source *store.Source) string {
	f.t.Helper()
	cmd := newRemoveAccountLocalTestCmd()
	cmd.SetContext(testInvocationContext(f.t.Context(), f.cfg, invocationOptions{}))
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	switch source.SourceType {
	case sourceTypeGmail:
		removeGoogleSignIn(cmd, f.store, f.cfg, sourceTypeGmail, source.Identifier)
	case sourceTypeCalendar:
		removeGoogleSignIn(cmd, f.store, f.cfg, sourceTypeCalendar, calendarSourceAccount(source))
	case mscalendar.SourceType:
		removeMicrosoftCalendarSignIn(cmd, f.store, invocationFromCommand(cmd), calendarSourceAccount(source))
	case sourceTypeBeeper:
		removeBeeperSignIn(cmd, f.store, f.cfg)
	case sourceTypeMSMail:
		require.NoError(f.t, removeMicrosoftMailTokens(cmd, f.store, f.cfg, testDiscardLogger(), source, source.Identifier, true))
	case sourceTypeIMAP:
		require.NoError(f.t, removeMicrosoftMailTokens(cmd, f.store, f.cfg, testDiscardLogger(), source, "user@example.com", false))
	case sourceTypeDiscord:
		manager := discord.NewTokenManager(f.cfg.TokensDir())
		record, err := manager.Resolve(sourceOAuthApp(source))
		require.NoError(f.t, err)
		removeDiscordCredentialAfterCascade(cmd, f.store, f.cfg, manager, &record, false)
	default:
		require.FailNow(f.t, "no sign-in", source.SourceType)
	}
	return out.String()
}

func TestGoogleSignInSharedBetweenSources(t *testing.T) {
	add := map[string]func(*signInFixture) *store.Source{
		"gmail": func(f *signInFixture) *store.Source { return f.source(sourceTypeGmail, signInTestEmail) },
		"calendar": func(f *signInFixture) *store.Source {
			return f.calendar(sourceTypeCalendar, signInTestEmail, "primary")
		},
		"other calendar": func(f *signInFixture) *store.Source { return f.calendar(sourceTypeCalendar, signInTestEmail, "team") },
	}
	for _, pair := range [][2]string{
		{"gmail", "calendar"}, {"calendar", "gmail"}, {"calendar", "other calendar"},
	} {
		t.Run(pair[0]+" before "+pair[1], func(t *testing.T) {
			assert := assert.New(t)
			f := newSignInFixture(t)
			first, last := add[pair[0]](f), add[pair[1]](f)
			f.saveToken(f.tokens(), signInTestEmail, signInTestClient)
			path := f.tokens().TokenPath(signInTestEmail)

			output := f.remove(first)
			assert.FileExists(path)
			assert.Zero(f.revoked)
			assert.Contains(output, "Kept the Google sign-in for "+signInTestEmail+". Still used by: ")
			assert.Contains(output, "myaccount.google.com/permissions")

			assert.Empty(f.remove(last))
			assert.NoFileExists(path)
			assert.Equal(1, f.revoked)
		})
	}
}

func TestGoogleSignInUsedBySettings(t *testing.T) {
	dedicated := func(f *signInFixture) *oauth.Manager { return carddav.DedicatedGoogleTokens(f.tokens(), "") }
	contacts := config.CardDAVConfig{Provider: "google", Username: signInTestEmail}
	for _, tc := range []struct {
		name  string
		setup func(*signInFixture)
		// What remains after the Gmail account and after the calendar is removed.
		gmail, calendar string
	}{
		{name: "nothing else"},
		{name: "calendar settings", setup: func(f *signInFixture) {
			f.cfg.GCal = []config.GCalSource{{Name: "work", Email: "User.Name@gmail.com"}}
		}, gmail: "[[gcal]] entry work"},
		{name: "mail schedule", setup: func(f *signInFixture) {
			f.cfg.Accounts = []config.AccountSchedule{{Email: signInTestEmail, Enabled: true, Schedule: "0 2 * * *"}}
		}, calendar: "[[accounts]] entry " + signInTestEmail},
		{name: "mail schedule beside a mail import", setup: func(f *signInFixture) {
			f.source(sourceTypeMbox, signInTestEmail)
			f.cfg.Accounts = []config.AccountSchedule{{Email: signInTestEmail, Enabled: true, Schedule: "0 2 * * *"}}
		}, calendar: "[[accounts]] entry " + signInTestEmail},
		{name: "mail schedule of a Teams account", setup: func(f *signInFixture) {
			f.source(sourceTypeTeams, signInTestEmail)
			f.cfg.Accounts = []config.AccountSchedule{{Email: signInTestEmail, Enabled: true, Schedule: "0 2 * * *"}}
		}},
		{name: "Google calendars chosen beside Microsoft", setup: func(f *signInFixture) {
			f.calendar(mscalendar.SourceType, signInTestEmail, "a")
			f.cfg.GCal = []config.GCalSource{{Name: "work", Email: signInTestEmail, Calendars: []string{"primary"}}}
		}, gmail: "[[gcal]] entry work"},
		{name: "Microsoft calendar settings", setup: func(f *signInFixture) {
			f.calendar(mscalendar.SourceType, signInTestEmail, "a")
			f.cfg.GCal = []config.GCalSource{{Name: "work", Email: signInTestEmail}}
		}},
		// A calendar that uses a service account remains in both cases.
		{name: "calendar settings override a service account", setup: func(f *signInFixture) {
			f.serviceAccountCalendar()
			f.cfg.OAuth.Apps["user"] = config.OAuthApp{}
			f.cfg.GCal = []config.GCalSource{{Name: "work", Email: signInTestEmail, OAuthApp: "user"}}
		}, gmail: "[[gcal]] entry work", calendar: "[[gcal]] entry work"},
		{name: "calendar settings follow a service account", setup: func(f *signInFixture) {
			f.serviceAccountCalendar()
			f.cfg.GCal = []config.GCalSource{{Name: "work", Email: signInTestEmail}}
		}},
		{name: "Drive backup", setup: func(f *signInFixture) {
			f.cfg.SynctechSMS.Sources = []config.SynctechSMSSource{{Name: "phone", Backend: "drive", GoogleAccount: signInTestEmail}}
		}, gmail: "SMS backup from Google Drive phone", calendar: "SMS backup from Google Drive phone"},
		{name: "local backup", setup: func(f *signInFixture) {
			f.cfg.SynctechSMS.Sources = []config.SynctechSMSSource{{Name: "phone", Backend: "local", GoogleAccount: signInTestEmail}}
		}},
		{name: "contacts", setup: func(f *signInFixture) {
			f.cfg.CardDAV = contacts
		}, gmail: "Google Contacts connection default", calendar: "Google Contacts connection default"},
		{name: "named contacts connection", setup: func(f *signInFixture) {
			f.cfg.CardDAVConnections = map[string]config.CardDAVConfig{"home": contacts}
		}, gmail: "Google Contacts connection home", calendar: "Google Contacts connection home"},
		{name: "contacts of another provider", setup: func(f *signInFixture) {
			f.cfg.CardDAV = config.CardDAVConfig{Provider: "microsoft", Username: signInTestEmail}
		}},
		{name: "another account", setup: func(f *signInFixture) {
			f.source(sourceTypeGmail, "someone@gmail.com")
			f.calendar(sourceTypeCalendar, "someone@gmail.com", "primary")
			f.saveToken(f.tokens(), "someone@gmail.com", signInTestClient)
		}},
		{name: "service account", setup: func(f *signInFixture) {
			f.cfg.OAuth.Apps = map[string]config.OAuthApp{"robot": {ServiceAccountKey: "synthetic.json"}}
			for _, source := range []*store.Source{f.source(sourceTypeGmail, signInTestUpper), f.calendar(sourceTypeCalendar, signInTestEmail, "robot")} {
				require.NoError(f.t, f.store.UpdateSourceOAuthApp(f.t.Context(), source.ID, sql.NullString{String: "robot", Valid: true}))
			}
		}},
	} {
		for _, removed := range []string{sourceTypeGmail, sourceTypeCalendar} {
			t.Run(tc.name+"/"+removed, func(t *testing.T) {
				assert := assert.New(t)
				f := newSignInFixture(t)
				if tc.setup != nil {
					tc.setup(f)
				}
				f.saveToken(f.tokens(), signInTestEmail, signInTestClient)
				source, user := f.source(sourceTypeGmail, signInTestEmail), tc.gmail
				if removed == sourceTypeCalendar {
					_, _, err := f.store.RemoveSourceSerialized(t.Context(), source.ID)
					require.NoError(t, err)
					source, user = f.calendar(sourceTypeCalendar, signInTestEmail, "primary"), tc.calendar
				}
				output := f.remove(source)
				if user == "" {
					assert.Empty(output)
					assert.NoFileExists(f.tokens().TokenPath(signInTestEmail))
					assert.Equal(1, f.revoked)
					return
				}
				assert.Contains(output, "Still used by: "+user+"\n")
				assert.FileExists(f.tokens().TokenPath(signInTestEmail))
				assert.Zero(f.revoked)
			})
		}
	}

	// A dedicated Contacts token doesn't need the shared file, but revoking the
	// same client's grant would stop it too.
	for client, revoked := range map[string]int{signInTestClient: 0, "client-b": 1} {
		t.Run("dedicated contacts token of "+client, func(t *testing.T) {
			f := newSignInFixture(t)
			f.cfg.CardDAV = contacts
			f.saveToken(f.tokens(), signInTestEmail, signInTestClient)
			f.saveToken(dedicated(f), signInTestEmail, client)
			output := f.remove(f.source(sourceTypeGmail, signInTestEmail))
			assert.NoFileExists(t, f.tokens().TokenPath(signInTestEmail))
			assert.FileExists(t, dedicated(f).TokenPath(signInTestEmail))
			assert.Equal(t, revoked, f.revoked)
			assert.Equal(t, revoked == 0, strings.Contains(output, "Google Contacts connection default"))
		})
	}
}

func TestGoogleSignInOfEquivalentAddresses(t *testing.T) {
	for _, other := range []string{signInTestAlias, signInTestUpper} {
		for _, calendar := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s calendar=%t", other, calendar), func(t *testing.T) {
				assert := assert.New(t)
				f := newSignInFixture(t)
				first := f.source(sourceTypeGmail, other)
				last := f.source(sourceTypeGmail, signInTestEmail)
				if calendar {
					_, _, err := f.store.RemoveSourceSerialized(t.Context(), last.ID)
					require.NoError(t, err)
					last = f.calendar(sourceTypeCalendar, signInTestEmail, "primary")
				}
				f.saveToken(f.tokens(), signInTestEmail, signInTestClient)
				// Case-insensitive disks keep both spellings in one file.
				_, statErr := os.Stat(f.tokens().TokenPath(other))
				sameFile := statErr == nil
				f.saveToken(f.tokens(), other, signInTestClient)

				output := f.remove(first)
				assert.Contains(output, "Still used by: ")
				assert.Zero(f.revoked, "both spellings are one Google grant")
				assert.FileExists(f.tokens().TokenPath(signInTestEmail))
				if !sameFile {
					assert.NoFileExists(f.tokens().TokenPath(other))
				}

				assert.Empty(f.remove(last))
				assert.Equal(1, f.revoked)
				assert.NoFileExists(f.tokens().TokenPath(signInTestEmail))
			})
		}
	}

	// Settings of another spelling keep the shared grant, also when they are of
	// the removed kind.
	for _, kind := range []string{sourceTypeGmail, sourceTypeCalendar} {
		t.Run("settings of the other spelling/"+kind, func(t *testing.T) {
			f := newSignInFixture(t)
			f.cfg.Accounts = []config.AccountSchedule{{Email: signInTestAlias, Enabled: true, Schedule: "0 2 * * *"}}
			f.cfg.GCal = []config.GCalSource{{Name: "work", Email: signInTestAlias}}
			f.saveToken(f.tokens(), signInTestEmail, signInTestClient)
			f.saveToken(f.tokens(), signInTestAlias, signInTestClient)
			source := f.source(sourceTypeGmail, signInTestEmail)
			if kind == sourceTypeCalendar {
				_, _, err := f.store.RemoveSourceSerialized(t.Context(), source.ID)
				require.NoError(t, err)
				source = f.calendar(sourceTypeCalendar, signInTestEmail, "primary")
			}
			output := f.remove(source)
			assert.Contains(t, output, "[[accounts]] entry "+signInTestAlias+", [[gcal]] entry work")
			assert.Zero(t, f.revoked)
			assert.NoFileExists(t, f.tokens().TokenPath(signInTestEmail))
			assert.FileExists(t, f.tokens().TokenPath(signInTestAlias))
		})
	}
	t.Run("linked token files", func(t *testing.T) {
		f := newSignInFixture(t)
		first := f.source(sourceTypeGmail, signInTestAlias)
		f.source(sourceTypeGmail, signInTestEmail)
		f.saveToken(f.tokens(), signInTestEmail, signInTestClient)
		alias := f.tokens().TokenPath(signInTestAlias)
		require.NoError(t, os.Link(f.tokens().TokenPath(signInTestEmail), alias))
		f.remove(first)
		assert.FileExists(t, alias)
		assert.Zero(t, f.revoked)
	})
	t.Run("other client", func(t *testing.T) {
		f := newSignInFixture(t)
		first := f.source(sourceTypeGmail, signInTestAlias)
		f.source(sourceTypeGmail, signInTestEmail)
		f.saveToken(f.tokens(), signInTestAlias, signInTestClient)
		f.saveToken(f.tokens(), signInTestEmail, "client-b")
		assert.Empty(t, f.remove(first))
		assert.Equal(t, 1, f.revoked)
		assert.FileExists(t, f.tokens().TokenPath(signInTestEmail))
	})
	t.Run("unreadable token", func(t *testing.T) {
		f := newSignInFixture(t)
		first := f.source(sourceTypeGmail, signInTestAlias)
		f.source(sourceTypeGmail, signInTestEmail)
		f.saveToken(f.tokens(), signInTestAlias, signInTestClient)
		require.NoError(t, os.WriteFile(f.tokens().TokenPath(signInTestEmail), []byte("{"), 0o600))
		assert.Contains(t, f.remove(first), "the credential was preserved")
		assert.FileExists(t, f.tokens().TokenPath(signInTestAlias))
		assert.Zero(t, f.revoked)
	})
}

// Two entries can share a name. The first needs only the access, the second
// needs the token file itself.
func TestGoogleSignInUsedByEntriesOfOneName(t *testing.T) {
	f := newSignInFixture(t)
	f.saveToken(f.tokens(), signInTestEmail, signInTestClient)
	f.saveToken(f.tokens(), signInTestAlias, signInTestClient)
	source := f.source(sourceTypeGmail, signInTestEmail)
	f.cfg.GCal = []config.GCalSource{
		{Name: "work", Email: signInTestAlias},
		{Name: "work", Email: signInTestEmail},
	}
	stubLockedCache(t)
	adapter := &storeAPIAdapter{store: f.store, config: f.cfg}
	out, err := maintenanceOutput(t.Context(), adapter, "remove-account", source.Identifier, "--type", sourceTypeGmail, "--yes")
	require.NoError(t, err, out)
	assert.FileExists(t, f.tokens().TokenPath(signInTestEmail))
	assert.Zero(t, f.revoked)
	assert.Equal(t, 1, strings.Count(out, "[[gcal]] entry work"), out)
}

func TestKeptGmailSignInWarnsAboutLeftoverSchedule(t *testing.T) {
	for name, tc := range map[string]struct {
		accounts []config.AccountSchedule
		warns    bool
	}{
		"none":        {},
		"scheduled":   {[]config.AccountSchedule{{Email: signInTestEmail, Enabled: true, Schedule: "0 2 * * *"}}, true},
		"disabled":    {[]config.AccountSchedule{{Email: signInTestEmail, Schedule: "0 2 * * *"}}, false},
		"no schedule": {[]config.AccountSchedule{{Email: signInTestEmail, Enabled: true}}, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSignInFixture(t)
			f.cfg.Accounts = tc.accounts
			f.calendar(sourceTypeCalendar, signInTestEmail, "primary")
			f.saveToken(f.tokens(), signInTestEmail, signInTestClient)
			output := f.remove(f.source(sourceTypeGmail, signInTestEmail))
			assert.Equal(t, tc.warns, strings.Contains(output, "config.toml still schedules "+signInTestEmail))
		})
	}
}

// On a case-insensitive disk, or through a link, two spellings are one file.
func TestLeftoverScheduleWarningFollowsTokenFile(t *testing.T) {
	f := newSignInFixture(t)
	f.cfg.Accounts = []config.AccountSchedule{{Email: signInTestUpper, Enabled: true, Schedule: "0 2 * * *"}}
	f.calendar(sourceTypeCalendar, signInTestEmail, "primary")
	f.saveToken(f.tokens(), signInTestEmail, signInTestClient)
	if err := os.Link(f.tokens().TokenPath(signInTestEmail), f.tokens().TokenPath(signInTestUpper)); err != nil {
		require.ErrorIs(t, err, os.ErrExist)
	}
	output := f.remove(f.source(sourceTypeGmail, signInTestEmail))
	assert.Contains(t, output, "config.toml still schedules "+signInTestUpper)
}

// Every other provider keeps one sign-in for several accounts too.
func TestSharedSignInOfOtherProviders(t *testing.T) {
	const email, bot = "user@example.com", "333456789012345678"
	for _, tc := range []struct {
		name  string
		pair  func(*signInFixture) (*store.Source, *store.Source)
		token func(*signInFixture) string
	}{
		{"Microsoft calendar", func(f *signInFixture) (*store.Source, *store.Source) {
			return f.calendar(mscalendar.SourceType, email, "a"), f.calendar(mscalendar.SourceType, "User@example.com", "b")
		}, func(f *signInFixture) string {
			path := microsoft.NewGraphCalendarManager("", "", "", f.cfg.TokensDir(), nil).TokenPath(email)
			require.NoError(f.t, os.WriteFile(path, []byte(`{}`), 0o600))
			return path
		}},
		{"Microsoft mail", func(f *signInFixture) (*store.Source, *store.Source) {
			f.cfg.Microsoft.ClientID = "synthetic"
			var pair []*store.Source
			for _, host := range []string{"outlook.office365.com", "outlook.office.com"} {
				source := f.source(sourceTypeIMAP, "imaps://"+email+"@"+host+":993")
				require.NoError(f.t, f.store.UpdateSourceSyncConfig(f.t.Context(), source.ID, `{"username":"user@example.com","auth_method":"xoauth2"}`))
				pair = append(pair, source)
			}
			return pair[0], pair[1]
		}, func(f *signInFixture) string {
			path := microsoft.NewManager("", "", "", f.cfg.TokensDir(), nil).TokenPath(email)
			require.NoError(f.t, os.WriteFile(path, []byte(`{}`), 0o600))
			return path
		}},
		{"Beeper", func(f *signInFixture) (*store.Source, *store.Source) {
			return f.source(sourceTypeBeeper, "account-a"), f.source(sourceTypeBeeper, "account-b")
		}, func(f *signInFixture) string {
			require.NoError(f.t, desktop.SaveToken(f.cfg.TokensDir(), "synthetic"))
			files, err := os.ReadDir(f.cfg.TokensDir())
			require.NoError(f.t, err)
			require.Len(f.t, files, 1)
			return filepath.Join(f.cfg.TokensDir(), files[0].Name())
		}},
		{"Discord", func(f *signInFixture) (*store.Source, *store.Source) {
			return f.source(sourceTypeDiscord, "113456789012345678"), f.source(sourceTypeDiscord, "223456789012345678")
		}, func(f *signInFixture) string {
			manager := discord.NewTokenManager(f.cfg.TokensDir())
			require.NoError(f.t, manager.Save(f.t.Context(), discord.NewTokenRecord(bot, "archive-bot", "synthetic", "")))
			return manager.TokenPath(bot)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			f := newSignInFixture(t)
			first, last := tc.pair(f)
			path := tc.token(f)
			assert.Contains(f.remove(first), "Kept the "+tc.name+" sign-in")
			assert.FileExists(path)
			assert.Empty(f.remove(last))
			assert.NoFileExists(path)
			assert.Zero(f.revoked)
		})
	}
}

func TestSignInKeptWhenAccountsCannotBeRead(t *testing.T) {
	f := newSignInFixture(t)
	gmail := f.source(sourceTypeGmail, signInTestEmail)
	calendar := f.calendar(sourceTypeCalendar, signInTestEmail, "primary")
	msCalendar := f.calendar(mscalendar.SourceType, "user@example.com", "a")
	msMail := f.source(sourceTypeMSMail, "user@example.com")
	beeper := f.source(sourceTypeBeeper, "account-a")
	server := f.source(sourceTypeDiscord, "113456789012345678")

	f.saveToken(f.tokens(), signInTestEmail, signInTestClient)
	tokensDir := f.cfg.TokensDir()
	paths := []string{
		f.tokens().TokenPath(signInTestEmail),
		microsoft.NewGraphCalendarManager("", "", "", tokensDir, nil).TokenPath("user@example.com"),
		microsoft.NewGraphMailManager("", "", "", tokensDir, nil).TokenPath("user@example.com"),
	}
	for _, path := range paths[1:] {
		require.NoError(t, os.WriteFile(path, []byte(`{}`), 0o600))
	}
	require.NoError(t, desktop.SaveToken(tokensDir, "synthetic"))
	manager := discord.NewTokenManager(tokensDir)
	require.NoError(t, manager.Save(t.Context(), discord.NewTokenRecord("333456789012345678", "archive-bot", "synthetic", "")))
	paths = append(paths, manager.TokenPath("333456789012345678"))
	require.NoError(t, f.store.Close())

	for _, source := range []*store.Source{gmail, calendar, msCalendar, msMail, beeper, server} {
		assert.Contains(t, f.clean(source), "the credential was preserved", source.SourceType)
	}
	assert.Zero(t, f.revoked)
	for _, path := range paths {
		assert.FileExists(t, path)
	}
	_, err := desktop.LoadToken(tokensDir)
	assert.NoError(t, err)
}

// Issue 4889, through the command.
func TestRemoveGmailAccountKeepsCalendarSignIn(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := newSignInFixture(t)
	f.cfg.Analytics.AutoBuildCache = false
	f.store = testutil.NewSQLiteTestStoreAt(t, filepath.Join(f.cfg.Data.DataDir, "msgvault.db"))
	f.source(sourceTypeGmail, signInTestEmail)
	calendar := f.calendar(sourceTypeCalendar, signInTestEmail, "primary")
	f.saveToken(f.tokens(), signInTestEmail, signInTestClient)
	run := func(args ...string) {
		cmd := newRemoveAccountLocalTestCmd()
		cmd.SetContext(testInvocationContext(t.Context(), f.cfg, invocationOptions{}))
		cmd.SetArgs(append(args, "--yes"))
		require.NoError(cmd.Execute())
	}

	run(signInTestEmail, "--type", sourceTypeGmail)
	assert.FileExists(f.tokens().TokenPath(signInTestEmail))
	assert.Zero(f.revoked)

	run(calendar.Identifier, "--type", sourceTypeCalendar)
	assert.NoFileExists(f.tokens().TokenPath(signInTestEmail))
	assert.Equal(1, f.revoked)
}
