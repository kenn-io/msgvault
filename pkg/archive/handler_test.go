package archive_test

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/pkg/archive"
)

func TestEmbeddedServerUsesArchiveStoreForPeopleInference(t *testing.T) {
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	cfg := config.NewDefaultConfig()
	cfg.HomeDir = t.TempDir()
	cfg.Data.DataDir = cfg.HomeDir
	provider, err := peoplesweep.PresetProviderConfig("openai", "example-model")
	require.NoError(t, err)
	provider.RetentionPosture, provider.TrainingPosture = "operator-confirmed", "operator-confirmed"
	provider.AllowedSources = []peoplesweep.SourceClass{peoplesweep.SourceConversationText}
	provider.SourceSince = "2025-01-01"
	cfg.People.Sweep.Providers = map[string]peoplesweep.ProviderConfig{"remote": provider}
	cfg.People.Sweep.Provider.Name = "remote"
	cfg.People.Sweep.Enabled = true
	require.NoError(t, cfg.Save())
	cfg, err = config.Load(cfg.ConfigFilePath(), cfg.HomeDir)
	require.NoError(t, err)
	profile, err := cfg.People.Sweep.Profile()
	require.NoError(t, err)
	_, err = st.EnsurePersonInferenceProfile(ctx, profile)
	require.NoError(t, err)
	require.NoError(t, st.RecordPersonInferenceCheck(ctx, store.PersonInferenceCheck{
		ProfileFingerprint: profile.Fingerprint, CheckedAt: time.Now(), DriverVersion: profile.DriverVersion,
		OutputMode: profile.OutputMode, ModelVersion: profile.Model,
	}))
	_, _, err = st.GrantPersonInferenceConsent(ctx, profile.Fingerprint, "test")
	require.NoError(t, err)

	srv := archive.NewServer(archive.ServerOptions{Config: cfg, Store: st})
	t.Cleanup(func() { require.NoError(t, srv.Shutdown(context.WithoutCancel(ctx))) })
	handler := srv.Handler(nil)
	const path = "/api/v1/settings/people-inference"
	get := httptest.NewRecorder()
	handler.ServeHTTP(get, httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil))
	require.Equal(t, http.StatusOK, get.Code, get.Body.String())
	var status api.PeopleInferenceSettingsResponse
	require.NoError(t, json.Unmarshal(get.Body.Bytes(), &status))
	require.Len(t, status.Profiles, 1)
	assert.True(t, status.Profiles[0].Checked)
	assert.True(t, status.Profiles[0].ConsentActive)

	req := httptest.NewRequestWithContext(ctx, http.MethodPut, path+"/providers/remote/key", strings.NewReader(`{"value":"synthetic-key"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("If-Match", status.Profiles[0].CredentialRevision)
	put := httptest.NewRecorder()
	handler.ServeHTTP(put, req)
	require.Equal(t, http.StatusOK, put.Code, put.Body.String())
	active, err := st.HasActivePersonInferenceConsent(ctx, profile.Fingerprint)
	require.NoError(t, err)
	assert.False(t, active)
	checked, err := st.HasSuccessfulPersonInferenceCheck(ctx, profile.Fingerprint)
	require.NoError(t, err)
	assert.False(t, checked)
}

func TestLibraryHandlerCallerPolicy(t *testing.T) {
	for _, tc := range []struct {
		name       string
		origin     string
		allowed    bool
		apiKey     string
		cache      string
		wantStatus int
		wantCache  string
	}{
		{name: "authorized read", allowed: true, wantStatus: http.StatusOK, wantCache: "no-store"},
		{name: "rejected read", wantStatus: http.StatusForbidden, wantCache: "no-store"},
		{name: "same origin", origin: "https://archive.example", allowed: true, wantStatus: http.StatusOK, wantCache: "no-store"},
		{name: "caller allows cross origin", origin: "https://client.example", allowed: true, wantStatus: http.StatusOK, wantCache: "no-store"},
		{name: "caller rejects cross origin", origin: "https://client.example", wantStatus: http.StatusForbidden, wantCache: "no-store"},
		{name: "daemon key does not replace caller policy", allowed: true, apiKey: "synthetic-daemon-key", wantStatus: http.StatusOK, wantCache: "no-store"},
		{name: "caller overrides cache policy", allowed: true, cache: "private, max-age=0", wantStatus: http.StatusOK, wantCache: "private, max-age=0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			st := testutil.NewTestStore(t)
			cfg := &archive.Config{}
			cfg.Server.APIKey = tc.apiKey
			srv := archive.NewServer(archive.ServerOptions{Config: cfg, Store: st})
			// Cleanup runs after t.Context() is canceled.
			t.Cleanup(func() { require.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context()))) })
			handler := srv.Handler(func(w http.ResponseWriter, _ *http.Request, op archive.Operation) bool {
				assert.Equal("GET", op.Method)
				assert.Equal("/api/v1/messages/changes", op.Path)
				if tc.cache != "" {
					w.Header().Set("Cache-Control", tc.cache)
				}
				if !tc.allowed {
					w.WriteHeader(http.StatusForbidden)
				}
				return tc.allowed
			})
			r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://archive.example/api/v1/messages/changes", nil)
			if tc.origin != "" {
				r.Header.Set("Origin", tc.origin)
			}
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, r)
			assert.Equal(tc.wantStatus, w.Code, w.Body.String())
			assert.Equal(tc.wantCache, w.Header().Get("Cache-Control"))
			if tc.allowed {
				assert.Contains(w.Body.String(), `"messages":[]`)
			} else {
				assert.Empty(w.Body.String())
			}
		})
	}
}

// An embedded server gets the archive itself, so the keys that sign history
// page tokens must come from it without further configuration.
func TestEmbeddedServerPagesOperationHistory(t *testing.T) {
	require := require.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("mbox", "history@example.test")
	require.NoError(err)
	for processed := range int64(2) {
		run, err := st.StartSync(source.ID, "import-mbox")
		require.NoError(err)
		require.NoError(st.UpdateSyncCheckpoint(run, &store.Checkpoint{MessagesProcessed: processed + 1}))
		require.NoError(st.CompleteSync(run, ""))
	}
	srv := archive.NewServer(archive.ServerOptions{Store: st, OperationHistoryReader: archive.OperationHistory(st)})
	// Cleanup runs after t.Context() is canceled.
	t.Cleanup(func() { require.NoError(srv.Shutdown(context.WithoutCancel(t.Context()))) })
	handler := srv.Handler(func(http.ResponseWriter, *http.Request, archive.Operation) bool { return true })

	// Each run ID holds random bytes, so tell the runs apart by their counts.
	read := func(cursor string) (processed int64, next string) {
		target := "https://archive.example/api/v1/operations/runs?limit=1"
		if cursor != "" {
			target += "&cursor=" + url.QueryEscape(cursor)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, nil))
		require.Equal(http.StatusOK, w.Code, w.Body.String())
		var page struct {
			Runs []struct {
				Counters []struct {
					Name  string `json:"name"`
					Value int64  `json:"value"`
				} `json:"counters"`
			} `json:"runs"`
			NextCursor string `json:"next_cursor"`
		}
		require.NoError(json.Unmarshal(w.Body.Bytes(), &page))
		require.Len(page.Runs, 1)
		require.Equal("processed", page.Runs[0].Counters[0].Name)
		return page.Runs[0].Counters[0].Value, page.NextCursor
	}
	newest, cursor := read("")
	require.Equal(int64(2), newest)
	require.NotEmpty(cursor)
	oldest, cursor := read(cursor)
	require.Equal(int64(1), oldest)
	require.Empty(cursor)
}
