package cmd

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json/v2"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/gmail"
	"go.kenn.io/msgvault/internal/identityops"
	"go.kenn.io/msgvault/internal/microsoft"
	"go.kenn.io/msgvault/internal/store"
	msgsync "go.kenn.io/msgvault/internal/sync"
	"go.kenn.io/msgvault/internal/testutil"
)

type testTransport func(*http.Request) (*http.Response, error)

func (f testTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestAddServiceAccountDefaultIdentityScheduledSync(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	saveAddAccountFlags(t)
	// Only Google's token and profile responses are simulated. Registration,
	// service-account token creation, scheduled sync, and database writes are real.
	// Scheduled Gmail sync constructs its HTTP client with context.Background(),
	// so oauth2.HTTPClient in the invocation context cannot intercept its requests.
	// Keep this test nonparallel and restore the transport after it runs.
	savedTransport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = savedTransport })
	listed := false
	http.DefaultTransport = testTransport(func(req *http.Request) (*http.Response, error) {
		var body string
		switch req.Method + " " + req.URL.Host + req.URL.Path {
		case "POST token.example.com/oauth2":
			body = `{"access_token":"synthetic-token","token_type":"Bearer","expires_in":3600}`
		case "GET gmail.googleapis.com/gmail/v1/users/me/profile":
			body = `{"emailAddress":"user@example.com","historyId":"100"}`
		case "GET gmail.googleapis.com/gmail/v1/users/me/labels":
			body = `{"labels":[]}`
		case "GET gmail.googleapis.com/gmail/v1/users/me/messages":
			listed = true
			body = `{"resultSizeEstimate":0}`
		default:
			return nil, fmt.Errorf("unexpected request: %s %s", req.Method, req.URL)
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header),
			Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})

	home := t.TempDir()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(err)
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(err)
	keyJSON, err := json.Marshal(map[string]string{
		"type":         "service_account",
		"client_email": "service@example.com",
		"private_key":  string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})),
		"token_uri":    "https://token.example.com/oauth2",
	})
	require.NoError(err)
	keyPath := filepath.Join(home, "service-account.json")
	require.NoError(os.WriteFile(keyPath, keyJSON, 0600))
	cfg := &config.Config{HomeDir: home, Data: config.DataConfig{DataDir: home},
		OAuth: config.OAuthConfig{ServiceAccountKey: keyPath}}
	ctx := testInvocationContext(t.Context(), cfg, invocationOptions{})

	for _, flag := range []string{"--no-default-identity", "", "--no-default-identity=false"} {
		optOut := flag != "--no-default-identity=false"
		cmd := &cobra.Command{Use: addAccountUse, RunE: runAddAccountLocal}
		registerAddAccountFlags(cmd)
		args := []string{"user@example.com"}
		if flag != "" {
			args = append(args, flag)
		}
		cmd.SetArgs(args)
		stop := captureStdout(t)
		err := cmd.ExecuteContext(ctx)
		output := stop()
		require.NoError(err)
		assert.Contains(output, "msgvault sync-full user@example.com\n")
		st, err := store.Open(cfg.DatabaseDSN())
		require.NoError(err)
		t.Cleanup(func() { _ = st.Close() })
		src, err := findGmailSource(st, "user@example.com")
		require.NoError(err)
		if flag == "--no-default-identity" {
			// A first sync that stopped partway leaves a run and no history position.
			stopFullSync(t, st, *msgsync.DefaultOptions())
		}
		summary, err := runScheduledGmailSync(ctx, "user@example.com", src, st, nil, invocationFromContext(ctx))
		require.NoError(err)
		assert.Zero(summary.Errors)
		if flag == "--no-default-identity" {
			assert.True(listed, "a full sync lists the mailbox")
			synced, err := st.GetSourceByID(src.ID)
			require.NoError(err)
			assert.Equal("100", synced.SyncCursor.String)
		}
		ids, err := st.ListAccountIdentities(src.ID)
		require.NoError(err)
		if optOut {
			assert.Empty(ids, "scheduled sync must preserve the service-account opt-out")
		} else {
			require.Len(ids, 1)
			assert.Equal("user@example.com", ids[0].Address)
			if flag == "--no-default-identity=false" {
				removed, err := st.RemoveAccountIdentity(src.ID, "user@example.com")
				require.NoError(err)
				require.EqualValues(1, removed)
				summary, err = runScheduledGmailSync(ctx, "user@example.com", src, st, nil, invocationFromContext(ctx))
				require.NoError(err)
				assert.Zero(summary.Errors)
				ids, err = st.ListAccountIdentities(src.ID)
				require.NoError(err)
				assert.Empty(ids, "scheduled Gmail sync must not restore an explicitly removed last identity")
			}
		}
	}
	// A removed account keeps its schedule, and the service account still has
	// access, so the next scheduled run must not download the mailbox again.
	st, err := store.Open(cfg.DatabaseDSN())
	require.NoError(err)
	t.Cleanup(func() { _ = st.Close() })
	src, err := findGmailSource(st, "user@example.com")
	require.NoError(err)
	require.NoError(st.RemoveSource(src.ID))
	originalRebuild := rebuildCacheAfterScheduledSourceRun
	rebuildCacheAfterScheduledSourceRun = func(context.Context, string) error { return nil }
	t.Cleanup(func() { rebuildCacheAfterScheduledSourceRun = originalRebuild })
	listed = false
	// The first attempt records its own failure, which the second must not
	// mistake for a stopped download.
	state := invocationFromContext(ctx)
	state.syncAttempts = newSyncAttempts(ctx, st, nil, slog.New(slog.DiscardHandler))
	require.NoError(state.syncAttempts.monitor.Refresh(ctx))
	for range 2 {
		err = state.syncAttempts.wrap(func(ctx context.Context) error {
			return runScheduledSync(ctx, "user@example.com", st, nil, state)
		})(ctx)
		require.ErrorContains(err, "run full sync first")
		assert.False(listed, "a removed account's mailbox is not listed")
	}
	// A completed bounded sync leaves no history position either.
	bounded, err := st.GetOrCreateSource(sourceTypeGmail, "user@example.com")
	require.NoError(err)
	runID, err := st.StartSync(bounded.ID, "full")
	require.NoError(err)
	require.NoError(st.CompleteSync(runID, ""))
	_, err = runScheduledGmailSync(ctx, "user@example.com", bounded, st, nil, state)
	require.ErrorContains(err, "run full sync first")
	assert.False(listed, "a bounded sync's mailbox is not listed")
	// A stopped limited or date-filtered sync must not widen to the whole mailbox.
	limited, filtered := *msgsync.DefaultOptions(), *msgsync.DefaultOptions()
	limited.Limit, filtered.Query = 10, "after:2024/01/01"
	for _, opts := range []msgsync.Options{limited, filtered} {
		stopFullSync(t, st, opts)
		_, err = runScheduledGmailSync(ctx, "user@example.com", bounded, st, nil, state)
		require.ErrorContains(err, "run full sync first")
		assert.False(listed, "a narrowed sync's mailbox is not listed")
	}
}

// stopFullSync runs a real full sync of user@example.com that fails while
// listing the mailbox.
func stopFullSync(t *testing.T, st *store.Store, opts msgsync.Options) {
	t.Helper()
	api := gmail.NewMockAPI()
	api.Profile = &gmail.Profile{EmailAddress: "user@example.com", HistoryID: 100}
	api.ListMessagesError = errors.New("interrupted")
	_, err := msgsync.New(api, st, &opts).Full(t.Context(), "user@example.com")
	require.ErrorContains(t, err, "interrupted")
}

func TestScheduledSyncResolvesGmailAliasToCanonicalIdentifier(t *testing.T) {
	require, assert := require.New(t), assert.New(t)
	savedTransport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = savedTransport })
	profileEmail := "reader@example.test"
	http.DefaultTransport = testTransport(func(req *http.Request) (*http.Response, error) {
		var body string
		switch req.Method + " " + req.URL.String() {
		case "POST https://token.example.com/oauth2":
			body = `{"access_token":"synthetic-token","token_type":"Bearer","expires_in":3600}`
		case "GET https://gmail.googleapis.com/gmail/v1/users/me/profile":
			body = fmt.Sprintf(`{"emailAddress":%q,"historyId":"100"}`, profileEmail)
		default:
			return nil, fmt.Errorf("unexpected request: %s %s", req.Method, req.URL)
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header),
			Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})

	home := t.TempDir()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(err)
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(err)
	keyJSON, err := json.Marshal(map[string]string{
		"type": "service_account", "client_email": "service@example.test",
		"private_key": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})),
		"token_uri":   "https://token.example.com/oauth2",
	})
	require.NoError(err)
	keyPath := filepath.Join(home, "service-account.json")
	require.NoError(os.WriteFile(keyPath, keyJSON, 0600))
	cfg := &config.Config{HomeDir: home, Data: config.DataConfig{DataDir: home},
		OAuth: config.OAuthConfig{ServiceAccountKey: keyPath}}
	ctx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())

	canonicalEmail := "reader@example.test"
	source, err := st.GetOrCreateSource(sourceTypeGmail, canonicalEmail)
	require.NoError(err)
	selector := "primary-mailbox"
	_, err = st.UpdateSourceSettingsContext(ctx, source.ID, store.SourceSettingsUpdate{Alias: &selector})
	require.NoError(err)
	require.NoError(st.UpdateSourceSyncCursor(source.ID, "100"))

	originalRebuild := rebuildCacheAfterScheduledSourceRun
	var rebuiltSelectors []string
	rebuildCacheAfterScheduledSourceRun = func(_ context.Context, identifier string) error {
		rebuiltSelectors = append(rebuiltSelectors, identifier)
		return nil
	}
	t.Cleanup(func() { rebuildCacheAfterScheduledSourceRun = originalRebuild })

	assert.Equal(canonicalEmail, scheduledGmailAccountIdentifier(selector, source))
	assert.Equal(selector, scheduledGmailAccountIdentifier(selector, nil),
		"missing sources retain the token-first selector")
	require.NoError(runScheduledSync(ctx, selector, st, nil, invocationFromContext(ctx)))
	assert.Equal([]string{selector}, rebuiltSelectors, "cache rebuild logging keeps the supplied selector")
	resolved, err := st.GetSourceByTypeAndIdentifier(t.Context(), sourceTypeGmail, canonicalEmail)
	require.NoError(err)
	assert.Equal(source.ID, resolved.ID)
	_, err = st.GetSourceByTypeAndIdentifier(t.Context(), sourceTypeGmail, selector)
	assert.ErrorIs(err, store.ErrSourceNotFound, "scheduled sync must not create a source under the alias")
}

func TestAddIMAPDefaultIdentityScheduledSync(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	savedHost, savedPort, savedUsername := imapHost, imapPort, imapUsername
	savedNoTLS, savedSTARTTLS, savedNoDefault := imapNoTLS, imapSTARTTLS, noDefaultIdentityAddImap
	t.Cleanup(func() {
		imapHost, imapPort, imapUsername = savedHost, savedPort, savedUsername
		imapNoTLS, imapSTARTTLS, noDefaultIdentityAddImap = savedNoTLS, savedSTARTTLS, savedNoDefault
	})
	t.Setenv(daemonCLISubprocessEnv, strconv.Itoa(os.Getppid()))
	t.Setenv("MSGVAULT_IMAP_PASSWORD", testutil.IMAPTestPassword)
	addr, _ := testutil.StartIMAPMemServerWithSpecialUse(t, map[string]int{"INBOX": 1}, nil)
	host, port, err := net.SplitHostPort(addr)
	require.NoError(err)
	home := t.TempDir()
	cfg := &config.Config{HomeDir: home, Data: config.DataConfig{DataDir: home}}
	ctx := testInvocationContext(t.Context(), cfg, invocationOptions{})

	// Re-registering preserves the choice unless the flag is explicit.
	for _, flag := range []string{"--no-default-identity", "", "--no-default-identity=false"} {
		optOut := flag != "--no-default-identity=false"
		cmd := newAddIMAPCmd()
		args := []string{"--host", host, "--port", port, "--username", testutil.IMAPTestUsername, "--no-tls"}
		if flag != "" {
			args = append(args, flag)
		}
		cmd.SetArgs(args)
		stop := captureStdout(t)
		err := cmd.ExecuteContext(ctx)
		output := stop()
		require.NoError(err)
		assert.Contains(output, "msgvault sync-full imap://"+testutil.IMAPTestUsername+"@"+net.JoinHostPort(host, port)+"\n")
		st, err := store.Open(cfg.DatabaseDSN())
		require.NoError(err)
		t.Cleanup(func() { _ = st.Close() })
		sources, err := st.ListSources(sourceTypeIMAP)
		require.NoError(err)
		require.Len(sources, 1)
		src := sources[0]
		// Re-enabling defaults creates the identity before this explicit removal.
		// The next scheduled sync must preserve the removal.
		if !optOut {
			removed, err := st.RemoveAccountIdentity(src.ID, testutil.IMAPTestUsername)
			require.NoError(err)
			require.EqualValues(1, removed)
		}
		summary, err := runScheduledIMAPSync(ctx, src, st, invocationFromContext(ctx))
		require.NoError(err)
		assert.Zero(summary.Errors)
		ids, err := st.ListAccountIdentities(src.ID)
		require.NoError(err)
		assert.Empty(ids, "scheduled sync must preserve the saved opt-out or last-identity removal")
	}
}

func TestAddMicrosoftDefaultIdentityOptOut(t *testing.T) {
	savedGraph := o365Graph
	savedO365, savedTeams := noDefaultIdentityAddO365, noDefaultIdentityAddTeams
	savedO365Headless, savedTeamsHeadless := o365Headless, teamsHeadless
	savedO365Tenant, savedTeamsTenant := o365TenantID, teamsTenantID
	t.Cleanup(func() {
		o365Graph = savedGraph
		noDefaultIdentityAddO365, noDefaultIdentityAddTeams = savedO365, savedTeams
		o365Headless, teamsHeadless = savedO365Headless, savedTeamsHeadless
		o365TenantID, teamsTenantID = savedO365Tenant, savedTeamsTenant
	})
	for _, tc := range []struct {
		name       string
		newCommand func() *cobra.Command
		args       []string
		output     string
	}{
		{"o365", newAddO365LocalCmd, nil, "msgvault sync-full user@example.com\n"},
		{"graph", newAddO365LocalCmd, []string{"--graph"}, "msgvault sync user@example.com\n"},
		{"teams", newAddTeamsLocalCmd, nil, "msgvault sync-teams user@example.com"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			home := t.TempDir()
			cfg := &config.Config{HomeDir: home, Data: config.DataConfig{DataDir: home},
				Microsoft: config.MicrosoftConfig{ClientID: "synthetic-client"}}
			ctx := testInvocationContext(t.Context(), cfg, invocationOptions{})
			const email = "user@example.com"
			mgr := microsoft.NewManager(cfg.Microsoft.ClientID, "common", cfg.Microsoft.EffectiveRedirectURI(), cfg.TokensDir(), testDiscardLogger())
			require.NoError(os.MkdirAll(cfg.TokensDir(), 0700))
			require.NoError(os.WriteFile(mgr.TokenPath(email), []byte(`{"access_token":"synthetic-token"}`), 0600))
			for _, flag := range []string{"--no-default-identity", "", "--no-default-identity=false"} {
				cmd := tc.newCommand()
				args := append([]string{email, "--" + oauthPreflightedFlag}, tc.args...)
				if flag != "" {
					args = append(args, flag)
				}
				cmd.SetArgs(args)
				stop := captureStdout(t)
				err := cmd.ExecuteContext(ctx)
				output := stop()
				require.NoError(err)
				assert.Contains(output, tc.output)
				st, err := store.Open(cfg.DatabaseDSN())
				require.NoError(err)
				t.Cleanup(func() { _ = st.Close() })
				sources, err := st.ListSources("")
				require.NoError(err)
				require.Len(sources, 1)
				if tc.name == "graph" {
					// Identity setup precedes token loading. With no Graph token,
					// the real scheduled path stops before making network requests.
					err := runScheduledMSMailSync(ctx, sources[0], st, invocationFromContext(ctx))
					require.ErrorContains(err, "no valid token")
				} else {
					identityops.ConfirmDefaultIdentity(t.Context(), io.Discard, st, sources[0].ID, email, email, "account-identifier", testDiscardLogger())
				}
				ids, err := st.ListAccountIdentities(sources[0].ID)
				require.NoError(err)
				if flag == "--no-default-identity=false" {
					require.Len(ids, 1, "explicit false restores the default")
					assert.Equal(email, ids[0].Address)
				} else {
					assert.Empty(ids, "default identity confirmation must honor the saved opt-out (flag %q)", flag)
				}
			}
		})
	}
}
