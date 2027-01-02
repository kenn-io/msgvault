package cmd

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/gcal"
	"go.kenn.io/msgvault/internal/oauth"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/telemetry"
	"go.kenn.io/msgvault/internal/testutil"
	"golang.org/x/oauth2"
)

func TestCalendarAccountOutcomes(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	cfg := lifecycleTestConfig(t.TempDir())
	cfg.Analytics.AutoBuildCache = true
	state := testInvocationWithConfig(cfg)
	events := 0
	state.syncFailures = &telemetry.SyncFailures{Capture: func(event string, props map[string]any) error {
		assert.Equal("sync_failed", event)
		assert.Equal(map[string]any{"sync_source": "gcal", "reason": "other"}, props)
		events++
		return nil
	}}
	ctx := withInvocation(t.Context(), state)
	src := config.GCalSource{Email: "user@example.com"}
	setupErr := errors.New("client unavailable")
	buildClient := func(context.Context, string, string, bool, ...bool) (gcal.API, error) { return nil, setupErr }
	require.ErrorIs(runConfiguredGCalSyncWithClientBuilder(ctx, st, src, buildClient), setupErr)
	assert.Equal(1, events, "first-run failure starts one outage")
	cacheErr := errors.New("cache unavailable")
	oldBuild := runScheduledBuildCacheSubprocess
	runScheduledBuildCacheSubprocess = func(context.Context) error { return cacheErr }
	t.Cleanup(func() { runScheduledBuildCacheSubprocess = oldBuild })
	client := gcal.NewMockAPI()
	err := runConfiguredGCalSyncWithClientBuilder(ctx, st, src,
		func(context.Context, string, string, bool, ...bool) (gcal.API, error) { return client, nil })
	require.ErrorIs(err, cacheErr)
	assert.Equal(1, events, "cache maintenance starts no outage")
	require.ErrorIs(runConfiguredGCalSyncWithClientBuilder(ctx, st, src, buildClient), setupErr)
	assert.Equal(2, events, "source success clears the outage despite cache failure")
}

func TestCalendarScheduledSyncRefreshesCacheOnPartialUnknownCalendarError(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	cfg := lifecycleTestConfig(t.TempDir())
	cfg.Analytics.AutoBuildCache = true
	ctx := withInvocation(t.Context(), testInvocationWithConfig(cfg))

	cacheRefreshes := 0
	oldBuild := runScheduledBuildCacheSubprocess
	runScheduledBuildCacheSubprocess = func(context.Context) error {
		cacheRefreshes++
		return nil
	}
	t.Cleanup(func() { runScheduledBuildCacheSubprocess = oldBuild })

	client := gcal.NewMockAPI()
	client.Calendars = []gcal.Calendar{{ID: "team@example.com", Summary: "Team", AccessRole: "owner"}}
	client.FullEvents["team@example.com"] = [][]gcal.Event{{
		{ID: "ev1", Status: gcal.StatusConfirmed, Summary: "Standup"},
	}}
	client.FullSyncToken["team@example.com"] = "T1"

	err := runConfiguredGCalSyncWithClientBuilder(ctx, st, config.GCalSource{
		Name:      "work",
		Email:     "user@example.com",
		Calendars: []string{"team@example.com", "typo@example.com"},
	}, func(context.Context, string, string, bool, ...bool) (gcal.API, error) {
		return client, nil
	})
	require.ErrorContains(err, "typo@example.com")
	assert.Equal(1, cacheRefreshes, "committed partial calendar sync must still refresh the cache")
}

func TestCalendarDateBounds(t *testing.T) {
	cmd := &cobra.Command{}
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true

	t.Run("valid bounds map to RFC3339 UTC", func(t *testing.T) {
		tmin, tmax, err := calendarDateBounds(cmd, "2024-01-15", "2024-12-31")
		require.NoError(t, err)
		assert.Equal(t, "2024-01-15T00:00:00Z", tmin)
		assert.Equal(t, "2024-12-31T00:00:00Z", tmax)
	})

	t.Run("empty bounds yield empty strings", func(t *testing.T) {
		tmin, tmax, err := calendarDateBounds(cmd, "", "")
		require.NoError(t, err)
		assert.Empty(t, tmin)
		assert.Empty(t, tmax)
	})

	t.Run("invalid after is rejected", func(t *testing.T) {
		_, _, err := calendarDateBounds(cmd, "01/15/2024", "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--after")
	})

	t.Run("invalid before is rejected", func(t *testing.T) {
		_, _, err := calendarDateBounds(cmd, "", "not-a-date")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--before")
	})
}

func TestCalendarLabel(t *testing.T) {
	assert.Equal(t, "Personal [primary]", calendarLabel(gcal.Calendar{ID: "primary", Summary: "Personal"}))
	assert.Equal(t, "holidays@x", calendarLabel(gcal.Calendar{ID: "holidays@x"}))
}

func TestCalendarAddOAuthScopes(t *testing.T) {
	assert.ElementsMatch(t, oauth.ScopesCalendar, calendarAddOAuthScopes(false),
		"a new calendar-only account should request only Calendar")
	assert.ElementsMatch(t, oauth.ScopesGmailCalendar, calendarAddOAuthScopes(true),
		"an existing Gmail token must preserve Gmail while adding Calendar")
}

func TestBuildCalendarClientRejectsLegacyTokenWithoutCalendarScope(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	tokenPath, restore := seedTokenEnv(t, legacyTokenJSON)
	defer restore()
	configHome := filepath.Dir(filepath.Dir(tokenPath))
	cfg := config.NewDefaultConfig()
	cfg.HomeDir = configHome
	cfg.Data.DataDir = configHome
	cfg.OAuth.ClientSecrets = filepath.Join(configHome, "client_secret.json")
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})

	before, err := os.ReadFile(tokenPath)
	require.NoError(err, "read seeded token")

	client, err := buildCalendarClient(testCtx, scopeEscalationAccount, "", false)
	if client != nil {
		defer func() { _ = client.Close() }()
	}

	require.Error(err)
	require.ErrorContains(err, "add-calendar")
	require.ErrorContains(err, oauth.ScopeCalendarReadonly)
	after, readErr := os.ReadFile(tokenPath)
	require.NoError(readErr, "read token after rejected client build")
	assert.Equal(string(before), string(after), "legacy token must not be rewritten with Calendar metadata")
}

func TestCalendarStoredOAuthAppUsesRegisteredSource(t *testing.T) {
	sources := []*store.Source{
		{OAuthApp: sql.NullString{}},
		{OAuthApp: sql.NullString{String: "personal", Valid: true}},
	}

	assert.Equal(t, "personal", calendarStoredOAuthApp(sources))
}

func TestCalendarAddOAuthAppDecisionInheritsStoredBinding(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st := newCalendarDecisionStore(t)
	src, err := st.GetOrCreateSource(sourceTypeCalendar, "user@acme.com/primary")
	require.NoError(err)
	require.NoError(st.UpdateSourceSyncConfig(t.Context(), src.ID,
		`{"account_email":"user@acme.com","calendar_id":"primary"}`))
	require.NoError(st.UpdateSourceOAuthApp(t.Context(), src.ID, sql.NullString{String: "acme", Valid: true}))

	decision, err := calendarAddOAuthAppDecision(t.Context(), st, "user@acme.com", "", false)
	require.NoError(err)

	assert.Equal("acme", decision.OAuthApp)
	assert.False(decision.BindingChanged)
	assert.True(decision.NeedsClientCheck)
}

func TestCalendarAddOAuthAppDecisionFallsBackToGmailBinding(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st := newCalendarDecisionStore(t)
	src, err := st.GetOrCreateSource(sourceTypeGmail, "User@example.com")
	require.NoError(err)
	require.NoError(st.UpdateSourceOAuthApp(t.Context(), src.ID, sql.NullString{String: "acme", Valid: true}))

	decision, err := calendarAddOAuthAppDecision(t.Context(), st, "user@example.com", "", false)
	require.NoError(err)

	assert.Equal("acme", decision.OAuthApp)
	assert.False(decision.BindingChanged)
	assert.True(decision.NeedsClientCheck)
}

func TestCalendarAddOAuthAppDecisionKeepsCalendarDefaultOverGmailBinding(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st := newCalendarDecisionStore(t)
	gmailSrc, err := st.GetOrCreateSource(sourceTypeGmail, "User@Acme.com")
	require.NoError(err)
	require.NoError(st.UpdateSourceOAuthApp(t.Context(), gmailSrc.ID, sql.NullString{String: "acme", Valid: true}))
	calendarSrc, err := st.GetOrCreateSource(sourceTypeCalendar, "user@acme.com/primary")
	require.NoError(err)
	require.NoError(st.UpdateSourceSyncConfig(t.Context(), calendarSrc.ID,
		`{"account_email":"user@acme.com","calendar_id":"primary"}`))

	decision, err := calendarAddOAuthAppDecision(t.Context(), st, "user@acme.com", "", false)
	require.NoError(err)

	assert.Empty(decision.OAuthApp)
	assert.False(decision.BindingChanged)
	assert.False(decision.NeedsClientCheck)
}

func TestAddCalendarHeadlessNormalizesAccountEmail(t *testing.T) {
	cfg := testConfigValue()
	logger := testLoggerValue()

	assert := assert.New(t)
	require := require.New(t)

	tmpDir := t.TempDir()
	secretsPath := filepath.Join(tmpDir, "client_secret.json")
	require.NoError(os.WriteFile(secretsPath, []byte(fakeClientSecrets), 0600))

	savedCfg, savedLogger := cfg, logger

	defer func() {
		cfg, logger = savedCfg, savedLogger
	}()
	cfg = &config.Config{
		HomeDir: tmpDir,
		Data:    config.DataConfig{DataDir: tmpDir},
		OAuth:   config.OAuthConfig{ClientSecrets: secretsPath},
	}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	testutil.WriteSQLiteTestArchive(t, cfg.DatabaseDSN())
	logger = slog.New(slog.NewTextHandler(os.Stderr, nil))

	addCmd := newAddCalendarLocalCmd()
	addCmd.SetContext(testCtx)
	addCmd.SetArgs([]string{"--headless", "Alice.Example@Example.COM"})

	getOutput := captureStdout(t)
	err := addCmd.ExecuteContext(testSourceContext(testCtx, t))
	out := getOutput()

	require.NoError(err)
	assert.Contains(out, "msgvault add-calendar alice.example@example.com",
		"headless instructions must use the normalized token key")
	assert.Contains(out, "alice.example@example.com.json",
		"token copy path must use the normalized token filename")
	assert.NotContains(out, "Alice.Example@Example.COM")
}

func TestCalendarAddOAuthAppDecisionDetectsExplicitRebind(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st := newCalendarDecisionStore(t)
	src, err := st.GetOrCreateSource(sourceTypeCalendar, "user@acme.com/primary")
	require.NoError(err)
	require.NoError(st.UpdateSourceSyncConfig(t.Context(), src.ID,
		`{"account_email":"user@acme.com","calendar_id":"primary"}`))
	require.NoError(st.UpdateSourceOAuthApp(t.Context(), src.ID, sql.NullString{String: "old-app", Valid: true}))

	decision, err := calendarAddOAuthAppDecision(t.Context(), st, "user@acme.com", "new-app", true)
	require.NoError(err)

	assert.Equal("new-app", decision.OAuthApp)
	assert.True(decision.BindingChanged)
	assert.True(decision.NeedsClientCheck)
}

func TestCalendarSyncOAuthAppDecisionRespectsExplicitDefault(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st := newCalendarDecisionStore(t)
	existing := []*store.Source{
		{OAuthApp: sql.NullString{String: "old-app", Valid: true}},
	}

	decision, err := calendarSyncOAuthAppDecision(t.Context(), st, "user@acme.com", existing, "", true)
	require.NoError(err)

	assert.Empty(decision.OAuthApp)
	assert.True(decision.OAuthAppSet, "explicit --oauth-app= must clear rather than inherit")
}

func TestCalendarSyncOAuthAppDecisionFallsBackToGmailBinding(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st := newCalendarDecisionStore(t)
	src, err := st.GetOrCreateSource(sourceTypeGmail, "User@example.com")
	require.NoError(err)
	require.NoError(st.UpdateSourceOAuthApp(t.Context(), src.ID, sql.NullString{String: "acme", Valid: true}))

	decision, err := calendarSyncOAuthAppDecision(t.Context(), st, "user@example.com", nil, "", false)
	require.NoError(err)

	assert.Equal("acme", decision.OAuthApp)
	assert.False(decision.OAuthAppSet)
}

func TestCalendarSyncOAuthAppDecisionKeepsCalendarDefaultOverGmailBinding(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st := newCalendarDecisionStore(t)
	gmailSrc, err := st.GetOrCreateSource(sourceTypeGmail, "User@Acme.com")
	require.NoError(err)
	require.NoError(st.UpdateSourceOAuthApp(t.Context(), gmailSrc.ID, sql.NullString{String: "acme", Valid: true}))
	calendarSrc, err := st.GetOrCreateSource(sourceTypeCalendar, "user@acme.com/primary")
	require.NoError(err)
	require.NoError(st.UpdateSourceSyncConfig(t.Context(), calendarSrc.ID,
		`{"account_email":"user@acme.com","calendar_id":"primary"}`))
	existing, err := st.GetSourcesByTypeAndAccount(sourceTypeCalendar, "user@acme.com")
	require.NoError(err)

	decision, err := calendarSyncOAuthAppDecision(t.Context(), st, "user@acme.com", existing, "", false)
	require.NoError(err)

	assert.Empty(decision.OAuthApp)
	assert.False(decision.OAuthAppSet)
}

func TestRunConfiguredGCalSyncSkipsRetiredSourcesBeforeCredentials(t *testing.T) {
	require := require.New(t)
	st := testutil.NewTestStore(t)
	retired, err := st.GetOrCreateSource(sourceTypeCalendar, "user@example.com/primary")
	require.NoError(err)
	require.NoError(st.UpdateSourceSyncConfig(t.Context(), retired.ID,
		`{"account_email":"user@example.com","calendar_id":"primary"}`))
	require.NoError(st.AddAccountIdentity(retired.ID, "user@example.com", "account-email"))
	active, err := st.GetOrCreateSource(sourceTypeCalendar, "archive@example.net/primary")
	require.NoError(err)
	_, err = st.MergeSourcesContext(t.Context(), store.MergeSourcesRequest{
		FromSourceID: retired.ID,
		IntoSourceID: active.ID,
	})
	require.NoError(err)

	cfg := testConfigValue()
	ctx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	invocationFromContext(ctx).logger = testDiscardLogger()
	err = runConfiguredGCalSync(ctx, st, config.GCalSource{Name: "primary", Email: "user@example.com"})
	require.NoError(err)
}

func TestSyncCalendarExplicitDiscoveryWithOnlyRetiredSources(t *testing.T) {
	tests := []struct {
		name    string
		flag    string
		newRole string
	}{
		{name: "full", flag: "--full", newRole: "owner"},
		{name: "all calendars", flag: "--all-calendars", newRole: "reader"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			dataDir := t.TempDir()
			cfg := &config.Config{
				HomeDir: dataDir,
				Data:    config.DataConfig{DataDir: dataDir},
			}
			seed := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
			retired, err := seed.GetOrCreateSource(sourceTypeCalendar, "user@example.test/primary")
			require.NoError(err)
			require.NoError(seed.UpdateSourceSyncConfig(t.Context(), retired.ID,
				`{"account_email":"user@example.test","calendar_id":"primary"}`))
			active, err := seed.GetOrCreateSource(sourceTypeCalendar, "archive@example.test/primary")
			require.NoError(err)
			_, err = seed.MergeSourcesContext(t.Context(), store.MergeSourcesRequest{
				FromSourceID: retired.ID,
				IntoSourceID: active.ID,
			})
			require.NoError(err)
			client := gcal.NewMockAPI()
			client.Calendars = []gcal.Calendar{
				{ID: "primary", AccessRole: "owner"},
				{ID: "discovered", AccessRole: tt.newRole},
			}
			var clientBuilds int
			previous := newCalendarSyncClient
			t.Cleanup(func() { newCalendarSyncClient = previous })
			newCalendarSyncClient = func(context.Context, string, string, bool, ...bool) (gcal.API, error) {
				clientBuilds++
				return client, nil
			}
			out, stderr, err := runDaemonSource(t.Context(), t, &storeAPIAdapter{store: seed, config: cfg}, "sync-calendar", tt.flag, "user@example.test")
			require.NoError(err, stderr)
			assert.Contains(out, "Calendar sync complete: 1 calendar(s)")

			assert.Equal(1, clientBuilds, "explicit discovery should reach the client builder")
			assert.Equal(1, client.ListCalendarsCalls(), "explicit discovery should enumerate provider calendars")
			assert.Equal(1, client.ListEventsCalls(), "the retired calendar is skipped while the new calendar is synced")

			discovered, err := seed.GetSourceByTypeAndIdentifier(t.Context(), sourceTypeCalendar, "user@example.test/discovered")
			require.NoError(err)
			assert.Zero(discovered.MergedIntoSourceID)
		})
	}
}

func TestCalendarSyncResumeCommandKeepsSelection(t *testing.T) {
	require := require.New(t)
	daemon := &storeAPIAdapter{store: testutil.NewTestStore(t), config: sourceTestConfig(t)}
	client := gcal.NewMockAPI()
	client.Calendars = []gcal.Calendar{{ID: "shared@example.test", AccessRole: "reader"}}
	previous := newCalendarSyncClient
	t.Cleanup(func() { newCalendarSyncClient = previous })
	newCalendarSyncClient = func(context.Context, string, string, bool, ...bool) (gcal.API, error) {
		return client, nil
	}
	run := func() string {
		out, stderr, err := runDaemonSource(t.Context(), t, daemon,
			"sync-calendar", "--calendar", "shared@example.test", "user@example.test")
		require.NoError(err, stderr)
		return out
	}
	require.NotContains(run(), "no longer on the account")

	client.Calendars = nil
	client.MissingCalendars = map[string]bool{"shared@example.test": true}
	require.Contains(run(), "run: msgvault sync-calendar --full --calendar shared@example.test user@example.test\n")
}

func TestCalendarAddTokenReusableRejectsMismatchedInheritedClient(t *testing.T) {
	cfg := testConfigValue()
	logger := testLoggerValue()

	assert := assert.New(t)
	require := require.New(t)

	tmpDir := t.TempDir()
	secretsPath := filepath.Join(tmpDir, "client_secret.json")
	require.NoError(os.WriteFile(secretsPath, []byte(fakeClientSecrets), 0600))
	tokensDir := filepath.Join(tmpDir, "tokens")
	require.NoError(os.MkdirAll(tokensDir, 0700))
	writeCalendarToken(t, tokensDir, "user-a@example.com", "wrong-client.apps.googleusercontent.com")

	savedCfg, savedLogger := cfg, logger
	defer func() { cfg, logger = savedCfg, savedLogger }()
	cfg = &config.Config{
		HomeDir: tmpDir,
		Data:    config.DataConfig{DataDir: tmpDir},
		OAuth: config.OAuthConfig{
			Apps: map[string]config.OAuthApp{
				"acme": {ClientSecrets: secretsPath},
			},
		},
	}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	logger = slog.New(slog.NewTextHandler(os.Stderr, nil))

	mgr, err := newCalendarOAuthManager(t.Context(),
		config.OAuthApp{ClientSecrets: secretsPath},
		"user-a@example.com",
		invocationFromContext(testCtx),
	)
	require.NoError(err)
	decision := calendarAddOAuthApp{OAuthApp: "acme", NeedsClientCheck: true}

	assert.False(calendarAddTokenReusable(t.Context(), mgr, "user-a@example.com", decision),
		"a calendar token minted by another OAuth client must force reauthorization")
}

type fakeCalendarTokenProber struct {
	hasToken   bool
	refreshErr error
}

func (f fakeCalendarTokenProber) HasToken(context.Context, string) bool { return f.hasToken }

func (f fakeCalendarTokenProber) ForceRefresh(context.Context, string) error {
	return f.refreshErr
}

func TestCalendarTokenExpiredOrRevoked(t *testing.T) {
	invalidGrant := &oauth2.RetrieveError{ErrorCode: "invalid_grant"}
	tests := []struct {
		name  string
		prber fakeCalendarTokenProber
		want  bool
	}{
		{
			name:  "no token is not treated as expired",
			prber: fakeCalendarTokenProber{hasToken: false},
			want:  false,
		},
		{
			name: "forced refresh returning invalid_grant is expired or revoked",
			prber: fakeCalendarTokenProber{
				hasToken:   true,
				refreshErr: invalidGrant,
			},
			want: true,
		},
		{
			name: "wrapped invalid_grant is expired or revoked",
			prber: fakeCalendarTokenProber{
				hasToken:   true,
				refreshErr: fmt.Errorf("refresh token: %w", invalidGrant),
			},
			want: true,
		},
		{
			name: "a token that refreshes is not expired",
			prber: fakeCalendarTokenProber{
				hasToken: true,
			},
			want: false,
		},
		{
			name: "a transient refresh error is not treated as expiry",
			prber: fakeCalendarTokenProber{
				hasToken:   true,
				refreshErr: errors.New("network unreachable"),
			},
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := calendarTokenExpiredOrRevoked(t.Context(), tt.prber, "user@example.com")
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestCalendarSyncNextCommandIncludesOAuthApp(t *testing.T) {
	assert.Equal(t,
		"msgvault sync-calendar --oauth-app personal user@example.com",
		calendarSyncNextCommand("user@example.com", "personal", calendarSyncNextOptions{}))
	assert.Equal(t,
		"msgvault sync-calendar user@example.com",
		calendarSyncNextCommand("user@example.com", "", calendarSyncNextOptions{}))
}

func TestCalendarSyncNextCommandIncludesSelectionFlags(t *testing.T) {
	assert := assert.New(t)

	assert.Equal(
		"msgvault sync-calendar --oauth-app personal --all-calendars user@example.com",
		calendarSyncNextCommand("user@example.com", "personal", calendarSyncNextOptions{AllCalendars: true}))
	assert.Equal(
		"msgvault sync-calendar --min-access-role reader user@example.com",
		calendarSyncNextCommand("user@example.com", "", calendarSyncNextOptions{MinAccessRole: "reader"}))
	assert.Equal(
		"msgvault sync-calendar --calendar primary --calendar team@example.com user@example.com",
		calendarSyncNextCommand("user@example.com", "", calendarSyncNextOptions{
			Calendars: []string{"primary", "team@example.com"},
		}))
}

func newCalendarDecisionStore(t *testing.T) *store.Store {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "msgvault.db")
	st := testutil.NewSQLiteTestStoreAt(t, dbPath)
	return st
}

func writeCalendarToken(t *testing.T, tokensDir, email, clientID string) {
	t.Helper()
	tokenData, err := json.Marshal(map[string]any{
		"access_token":  "fake-access",
		"refresh_token": "fake-refresh",
		"token_type":    "Bearer",
		"client_id":     clientID,
		"scopes":        oauth.ScopesCalendar,
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(tokensDir, email+".json"), tokenData, 0600))
}
