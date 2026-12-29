package profile

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/chatwoot"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/chatwootapi"
	"go.kenn.io/msgvault/internal/testutil/clitest"
)

var testProfile = Runtime{
	NewClient:     clitest.NewChatwootClient,
	RecordAttempt: func(_ context.Context, _, _ string, err error) error { return err },
}

func TestChatwootRegisteredInboxSelection(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	src := config.ChatwootSource{Identifier: "support", URL: "https://chatwoot.example.com", AccountID: 9, ExcludeInboxes: []int64{8}}
	cfg := &config.Config{Chatwoot: []config.ChatwootSource{src, {Identifier: "sales", URL: src.URL, AccountID: 10}}}
	_, err := Resolve(nil, cfg, true)
	require.ErrorContains(err, "pass an identifier with --inbox")
	profiles, err := Resolve(nil, cfg, false)
	require.NoError(err)
	assert.Equal(cfg.Chatwoot, profiles)
	profiles, err = Resolve([]string{"support"}, cfg, true)
	require.NoError(err)
	assert.Equal([]config.ChatwootSource{src}, profiles)
	cfg.Chatwoot = cfg.Chatwoot[:1]
	profiles, err = Resolve(nil, cfg, true)
	require.NoError(err)
	assert.Equal(cfg.Chatwoot, profiles)
	for _, id := range []string{chatwoot.SourceIdentifier(src.URL, 9, 7), chatwoot.SourceIdentifier(src.URL, 9, 8), chatwoot.SourceIdentifier(src.URL, 10, 7)} {
		_, err := st.GetOrCreateSource(chatwoot.SourceType, id)
		require.NoError(err)
	}
	ids, err := ResolveInboxes(t.Context(), st, src, nil)
	require.NoError(err)
	assert.Equal([]int64{7}, ids)
	ids, err = ResolveInboxes(t.Context(), st, src, []int64{7, 7})
	require.NoError(err)
	assert.Equal([]int64{7}, ids)
	_, err = ResolveInboxes(t.Context(), st, src, []int64{8})
	require.ErrorContains(err, "excluded")
	_, err = ResolveInboxes(t.Context(), st, src, []int64{99})
	require.ErrorContains(err, "not registered")
	src.Inboxes = []int64{7, 999}
	ids, err = ResolveInboxes(t.Context(), st, src, nil)
	require.NoError(err)
	assert.Equal([]int64{7}, ids)
	src.ExcludeInboxes = append(src.ExcludeInboxes, 999)
	ids, err = ResolveInboxes(t.Context(), st, src, nil)
	require.NoError(err)
	assert.Equal([]int64{7}, ids)
}

func TestChatwootOptionsPreserveSourcePolicies(t *testing.T) {
	assert := assert.New(t)
	cfg := config.NewDefaultConfig()
	cfg.HomeDir = t.TempDir()
	cfg.Data.DataDir = cfg.HomeDir
	no := false
	yes := true
	src := config.ChatwootSource{SelfAgentIDs: []int64{201}, IncludePrivate: &yes, Media: &no, MaxMediaMB: 3, RecordingMaxBytes: 3 << 30, ReconcileIntervalHours: 2}
	opts := importOptions(src, 7, cfg)
	assert.Equal(int64(7), opts.InboxID)
	assert.Equal([]int64{201}, opts.SelfAgentIDs)
	assert.True(opts.IncludePrivate)
	assert.Equal(attachmentpolicy.SkipAccountPolicy, opts.Policy.DisabledReason)
	assert.Equal(int64(3<<20), opts.Policy.MaxBytes)
	assert.Equal(int64(3<<30), opts.RecordingMaxBytes)
	assert.Equal(int64(4<<30), importOptions(config.ChatwootSource{}, 7, cfg).RecordingMaxBytes)
	assert.Equal(2*time.Hour, opts.ReconcileInterval)
	assert.Equal(cfg.AttachmentsDir(), opts.AttachmentsDir)
}

func TestChatwootRegistrationUsesDaemonEnvironmentAndExcludesInboxes(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	t.Setenv("EXAMPLE_CHATWOOT_TOKEN", "synthetic-token")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal("synthetic-token", r.Header.Get("Api_access_token"))
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/accounts/9/inboxes":
			_, _ = w.Write([]byte(`{"payload":[{"id":7,"name":"Support","channel_type":"Channel::Api","auth_token":"do-not-store"},{"id":8,"name":"Excluded","channel_type":"Channel::Api"}]}`))
		default:
			assert.Fail("unexpected request", r.URL.Path)
		}
	}))
	defer srv.Close()
	registered, err := testProfile.Register(t.Context(), st, config.ChatwootSource{Identifier: "support", URL: srv.URL, AccountID: 9, APIKeyEnv: "EXAMPLE_CHATWOOT_TOKEN", ExcludeInboxes: []int64{8}})
	require.NoError(err)
	require.Len(registered, 1)
	assert.Equal(srv.URL+"/accounts/9/inboxes/7", registered[0].Identifier)
	sources, err := st.ListSources(chatwoot.SourceType)
	require.NoError(err)
	require.Len(sources, 1)
	assert.NotContains(fmt.Sprintf("%+v", *sources[0]), "do-not-store", "inbox channel credentials are not stored")
}

func TestChatwootSyncWarnsForMissingRegisteredInbox(t *testing.T) {
	for _, mode := range []string{"include", "exclude", "all"} {
		t.Run(mode, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			st := testutil.NewTestStore(t)
			t.Setenv("EXAMPLE_CHATWOOT_TOKEN", "synthetic-token")
			var logs bytes.Buffer
			logger := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(logger) })
			var synced atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/api/v1/accounts/9/inboxes":
					_, _ = w.Write([]byte(`{"payload":[{"id":7}]}`))
				case "/api/v1/accounts/9/agents":
					_, _ = w.Write([]byte(`[]`))
				case "/api/v1/accounts/9/conversations":
					if r.URL.Query().Get("inbox_id") == "999" {
						http.NotFound(w, r)
						return
					}
					synced.Store(true)
					_, _ = w.Write([]byte(`{"data":{"payload":[]}}`))
				default:
					assert.Fail("unexpected request", r.URL.Path)
				}
			}))
			t.Cleanup(server.Close)
			src := config.ChatwootSource{Identifier: "support", URL: server.URL, AccountID: 9, APIKeyEnv: "EXAMPLE_CHATWOOT_TOKEN"}
			switch mode {
			case "include":
				src.Inboxes = []int64{7, 999}
			case "exclude":
				src.ExcludeInboxes = []int64{8}
			}
			for _, id := range []int64{7, 999} {
				_, err := st.GetOrCreateSource(chatwoot.SourceType, chatwoot.SourceIdentifier(src.URL, 9, id))
				require.NoError(err)
			}
			cfg := config.NewDefaultConfig()
			cfg.HomeDir = t.TempDir()
			cfg.Data.DataDir = cfg.HomeDir
			sum, err := testProfile.Import(t.Context(), st, src, RunOptions{}, cfg)
			require.NoError(err)
			assert.Equal(1, sum.Sources)
			assert.True(synced.Load())
			assert.Contains(logs.String(), "inaccessible")
			assert.Contains(logs.String(), "inbox=999")
		})
	}
}

func TestChatwootProfileSyncRejectsDisablingArchivedPrivateNotes(t *testing.T) {
	require := require.New(t)
	cfg := config.NewDefaultConfig()
	cfg.HomeDir = t.TempDir()
	cfg.Data.DataDir = cfg.HomeDir
	st := testutil.NewTestStore(t)
	t.Setenv("EXAMPLE_CHATWOOT_TOKEN", "synthetic-token")
	message := chatwootapi.Message(101, 1700000000, nil)
	message["private"] = true
	fixture := chatwootapi.New(20, []map[string]any{message}, time.Now)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/accounts/3/inboxes" {
			_, _ = w.Write([]byte(`{"payload":[{"id":7}]}`))
			return
		}
		fixture.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	yes, no := true, false
	src := config.ChatwootSource{Identifier: "support", URL: server.URL, AccountID: 3, APIKeyEnv: "EXAMPLE_CHATWOOT_TOKEN", IncludePrivate: &yes}
	_, err := st.GetOrCreateSource(chatwoot.SourceType, chatwoot.SourceIdentifier(src.URL, 3, 7))
	require.NoError(err)
	sum, err := testProfile.Import(t.Context(), st, src, RunOptions{}, cfg)
	require.NoError(err)
	require.Equal(1, sum.MessagesAdded)
	for _, includePrivate := range []*bool{&no, nil} {
		src.IncludePrivate = includePrivate
		_, err = testProfile.Import(t.Context(), st, src, RunOptions{}, cfg)
		require.EqualError(err, "chatwoot inbox 7: chatwoot include_private cannot be turned off after private notes are archived; set include_private = true")
	}
}

func TestChatwootLimitedProfileSyncReportsResumableWork(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	cfg := config.NewDefaultConfig()
	cfg.HomeDir = t.TempDir()
	cfg.Data.DataDir = cfg.HomeDir
	st := testutil.NewTestStore(t)
	t.Setenv("EXAMPLE_CHATWOOT_TOKEN", "synthetic-token")
	fixture := chatwootapi.New(20, []map[string]any{
		chatwootapi.Message(101, 1700000000, nil),
		chatwootapi.Message(102, 1700000001, nil),
	}, time.Now)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/accounts/3/inboxes" {
			_, _ = w.Write([]byte(`{"payload":[{"id":7}]}`))
			return
		}
		fixture.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	src := config.ChatwootSource{Identifier: "support", URL: server.URL, AccountID: 3, APIKeyEnv: "EXAMPLE_CHATWOOT_TOKEN"}
	_, err := st.GetOrCreateSource(chatwoot.SourceType, chatwoot.SourceIdentifier(src.URL, 3, 7))
	require.NoError(err)
	sum, err := testProfile.Import(t.Context(), st, src, RunOptions{Limit: 1}, cfg)
	require.NoError(err)
	require.NotNil(sum)
	assert.True(sum.Partial)
	assert.Equal(1, sum.MessagesProcessed)
	var output bytes.Buffer
	PrintSummary(&output, src.Identifier, sum)
	assert.Contains(output.String(), "1 messages processed (1 added)")
	assert.Contains(output.String(), "Unfinished history or artifact work will resume on the next sync.")
}
