package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/fileutil"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

const sharedPeopleInferenceSettingsPath = "/api/v1/settings/people-inference"

const sharedPeopleInferenceBaseConfig = `[people.sweep]
enabled = true
provider = "primary"

[people.sweep.providers.primary]
protocol = "openai_chat"
endpoint = "https://api.example.test/v1"
model = "model"
auth = "bearer"
credential = "env"
credential_env = "TEST_KEY_ENV_NAME"
output_mode = "native_json_schema"
token_limit_parameter = "max_completion_tokens"
retention_posture = "zero_retention"
training_posture = "no_training"
allowed_sources = ["conversation_text"]
source_since = "2025-01-01"
request_timeout = "45s"
`

func newSharedSettingsServer(t *testing.T, content string) (*api.Server, *store.Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	cfg, err := config.Load(path, "")
	require.NoError(t, err)
	st := testutil.NewTestStore(t)
	srv := api.NewServerWithOptions(api.ServerOptions{
		Config:               cfg,
		Store:                st,
		PeopleInferenceStore: st,
		Logger:               slog.New(slog.DiscardHandler),
	})
	t.Cleanup(func() { require.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context()))) })
	return srv, st, path
}

func doSharedSettingsRequest(
	t *testing.T,
	srv *api.Server,
	method string,
	path string,
	body []byte,
	ifMatch string,
) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), method, path, bytes.NewReader(body))
	req.RemoteAddr = "127.0.0.1:12345"
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	if ifMatch != "" {
		req.Header.Set("If-Match", ifMatch)
	}
	resp := httptest.NewRecorder()
	srv.Router().ServeHTTP(resp, req)
	return resp
}

func TestPeopleInferenceSharedProvider(t *testing.T) {
	var calls atomic.Int32
	providerServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		assert.Equal(t, "/v1/chat/completions", r.URL.Path)
		_, err := io.WriteString(w, `{"model":"model","choices":[{"message":{"content":"{\"claims\":[]}"},"finish_reason":"stop"}],"usage":{"prompt_tokens":12,"completion_tokens":3}}`)
		assert.NoError(t, err)
	}))
	t.Cleanup(providerServer.Close)
	initial := "[people.sweep.shared]\nlabel = 'Local app'\nendpoint = '" + providerServer.URL + "/v1'\nmodel = 'model'\n"
	srv, st, path := newSharedSettingsServer(t, initial)
	read := doSharedSettingsRequest(t, srv, http.MethodGet, sharedPeopleInferenceSettingsPath, nil, "")
	require.Equal(t, http.StatusOK, read.Code, read.Body.String())
	request := []byte(`{"preset_id":"shared","model":"model","retention_posture":"operator-confirmed","training_posture":"operator-confirmed","allowed_sources":["conversation_text"],"source_since":"2025-01-01","allow_sensitive":false}`)
	changed := []byte(strings.Replace(string(request), `"model":"model"`, `"model":"old"`, 1))
	resp := doSharedSettingsRequest(t, srv, http.MethodPut, sharedPeopleInferenceSettingsPath+"/providers/shared", changed, read.Header().Get("ETag"))
	assert.Equal(t, http.StatusConflict, resp.Code)
	assert.Contains(t, resp.Body.String(), "shared_provider_changed")
	resp = doSharedSettingsRequest(t, srv, http.MethodPut, sharedPeopleInferenceSettingsPath+"/providers/shared", request, read.Header().Get("ETag"))
	require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
	var body api.PeopleInferenceSettingsResponse
	require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &body))
	assert.Equal(t, "Local app", body.SharedLabel)
	require.Len(t, body.Profiles, 1)
	assert.Equal(t, "none", body.Profiles[0].CredentialSource)
	assert.True(t, body.Profiles[0].CredentialConfigured)
	cfg, err := config.Load(path, "")
	require.NoError(t, err)
	saved := cfg.People.Sweep.Providers["shared"]
	assert.Equal(t, "shared", saved.PresetID)
	assert.Equal(t, "Local app", saved.SupplierLabel)
	assert.Equal(t, providerServer.URL+"/v1", saved.Endpoint)
	assert.Equal(t, "model", saved.Model)
	check := doSharedSettingsRequest(t, srv, http.MethodPost, sharedPeopleInferenceSettingsPath+"/providers/shared/check", nil, resp.Header().Get("ETag"))
	require.Equal(t, http.StatusOK, check.Code, check.Body.String())
	var checked api.PeopleInferenceCheckResponse
	require.NoError(t, json.Unmarshal(check.Body.Bytes(), &checked))
	assert.True(t, checked.OK)
	consent := doSharedSettingsRequest(t, srv, http.MethodPost, sharedPeopleInferenceSettingsPath+"/providers/shared/consent", []byte(`{"fingerprint":"`+checked.Fingerprint+`","confirmed":true}`), resp.Header().Get("ETag"))
	require.Equal(t, http.StatusOK, consent.Code, consent.Body.String())
	assert.EqualValues(t, 1, calls.Load())

	content, err := os.ReadFile(path)
	require.NoError(t, err)
	relabeled := strings.Replace(string(content), "\nlabel = 'Local app'", "\nlabel = 'New app'", 1)
	require.NoError(t, os.WriteFile(path, []byte(relabeled), 0o600))
	read = doSharedSettingsRequest(t, srv, http.MethodGet, sharedPeopleInferenceSettingsPath, nil, "")
	require.Equal(t, http.StatusOK, read.Code, read.Body.String())
	body = api.PeopleInferenceSettingsResponse{}
	require.NoError(t, json.Unmarshal(read.Body.Bytes(), &body))
	assert.Equal(t, "New app", body.SharedLabel)
	assert.Equal(t, "Local app", body.Profiles[0].SupplierLabel)

	withdrawn := strings.Replace(relabeled, "\nlabel = 'New app'", "\nlabel = ''", 1)
	require.NoError(t, os.WriteFile(path, []byte(withdrawn), 0o600))
	read = doSharedSettingsRequest(t, srv, http.MethodGet, sharedPeopleInferenceSettingsPath, nil, "")
	require.Equal(t, http.StatusOK, read.Code, read.Body.String())
	assert.NotContains(t, read.Body.String(), "shared_label")
	check = doSharedSettingsRequest(t, srv, http.MethodPost, sharedPeopleInferenceSettingsPath+"/providers/shared/check", nil, read.Header().Get("ETag"))
	assert.NotEqual(t, http.StatusOK, check.Code)
	assert.Contains(t, check.Body.String(), "The shared provider changed or is no longer offered. If it is still offered, reload settings, add a new profile, check it, and give consent.")
	active, err := st.HasActivePersonInferenceConsent(t.Context(), checked.Fingerprint)
	require.NoError(t, err)
	assert.False(t, active)
	verified, err := st.HasSuccessfulPersonInferenceCheck(t.Context(), checked.Fingerprint)
	require.NoError(t, err)
	assert.False(t, verified)
	assert.EqualValues(t, 1, calls.Load())
	resp = doSharedSettingsRequest(t, srv, http.MethodPut, sharedPeopleInferenceSettingsPath+"/providers/again", request, read.Header().Get("ETag"))
	assert.Equal(t, http.StatusConflict, resp.Code, resp.Body.String())
	assert.Contains(t, resp.Body.String(), "shared_provider_unavailable")
	read = doSharedSettingsRequest(t, srv, http.MethodGet, sharedPeopleInferenceSettingsPath, nil, "")
	removed := doSharedSettingsRequest(t, srv, http.MethodDelete, sharedPeopleInferenceSettingsPath+"/providers/shared", nil, read.Header().Get("ETag"))
	require.Equal(t, http.StatusOK, removed.Code, removed.Body.String())
	require.NoError(t, os.WriteFile(path, content, 0o600))
	active, err = st.HasActivePersonInferenceConsent(t.Context(), checked.Fingerprint)
	require.NoError(t, err)
	assert.False(t, active)
	verified, err = st.HasSuccessfulPersonInferenceCheck(t.Context(), checked.Fingerprint)
	require.NoError(t, err)
	assert.False(t, verified)
}

func TestPeopleInferenceSharedOfferChangeDoesNotRequireRestart(t *testing.T) {
	srv, _, path := newSharedSettingsServer(t, sharedPeopleInferenceBaseConfig)

	offer := "\n[people.sweep.shared]\nlabel = 'Local app'\nendpoint = 'http://127.0.0.1:8080/v1'\nmodel = 'model'\n"
	require.NoError(t, os.WriteFile(path, []byte(sharedPeopleInferenceBaseConfig+offer), 0o600))
	read := doSharedSettingsRequest(t, srv, http.MethodGet, sharedPeopleInferenceSettingsPath, nil, "")
	require.Equal(t, http.StatusOK, read.Code, read.Body.String())
	var body api.PeopleInferenceSettingsResponse
	require.NoError(t, json.Unmarshal(read.Body.Bytes(), &body))
	assert.Equal(t, "Local app", body.SharedLabel)
	assert.False(t, body.PendingRestart)

	updated := strings.Replace(offer, "label = 'Local app'", "label = 'New app'", 1)
	require.NoError(t, os.WriteFile(path, []byte(sharedPeopleInferenceBaseConfig+updated), 0o600))
	read = doSharedSettingsRequest(t, srv, http.MethodGet, sharedPeopleInferenceSettingsPath, nil, "")
	require.Equal(t, http.StatusOK, read.Code, read.Body.String())
	body = api.PeopleInferenceSettingsResponse{}
	require.NoError(t, json.Unmarshal(read.Body.Bytes(), &body))
	assert.Equal(t, "New app", body.SharedLabel)
	assert.False(t, body.PendingRestart)

	require.NoError(t, os.WriteFile(path, []byte(sharedPeopleInferenceBaseConfig), 0o600))
	read = doSharedSettingsRequest(t, srv, http.MethodGet, sharedPeopleInferenceSettingsPath, nil, "")
	require.Equal(t, http.StatusOK, read.Code, read.Body.String())
	body = api.PeopleInferenceSettingsResponse{}
	require.NoError(t, json.Unmarshal(read.Body.Bytes(), &body))
	assert.Empty(t, body.SharedLabel)
	assert.False(t, body.PendingRestart)
}

type sharedEnvFixture struct {
	srv     *api.Server
	st      *store.Store
	path    string
	checked api.PeopleInferenceCheckResponse
	calls   *atomic.Int32
}

func TestPeopleInferenceSharedProviderConsentAfterChange(t *testing.T) {
	f := checkedSharedEnvironmentProvider(t)
	content, err := os.ReadFile(f.path)
	require.NoError(t, err)
	changed := strings.Replace(string(content), "label = 'Local app'", "label = 'New app'", 1)
	require.NoError(t, os.WriteFile(f.path, []byte(changed), 0o600))
	read := doSharedSettingsRequest(t, f.srv, http.MethodGet, sharedPeopleInferenceSettingsPath, nil, "")
	consent := doSharedSettingsRequest(t, f.srv, http.MethodPost, sharedPeopleInferenceSettingsPath+"/providers/shared/consent", []byte(`{"fingerprint":"`+f.checked.Fingerprint+`","confirmed":true}`), read.Header().Get("ETag"))
	assert.Equal(t, http.StatusConflict, consent.Code, consent.Body.String())
	assert.Contains(t, consent.Body.String(), "shared_provider_unavailable")
	assert.Contains(t, consent.Body.String(), "The shared provider changed or is no longer offered. If it is still offered, reload settings, add a new profile, check it, and give consent.")
	active, err := f.st.HasActivePersonInferenceConsent(t.Context(), f.checked.Fingerprint)
	require.NoError(t, err)
	assert.False(t, active)
	assert.EqualValues(t, 1, f.calls.Load())
}

func checkedSharedEnvironmentProvider(t *testing.T) sharedEnvFixture {
	t.Helper()
	t.Setenv("MSGVAULT_SHARED_TEST_KEY", "synthetic-token")
	var calls atomic.Int32
	providerServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		assert.Equal(t, "Bearer synthetic-token", r.Header.Get("Authorization"))
		_, err := io.WriteString(w, `{"model":"model","choices":[{"message":{"content":"{\"claims\":[]}"},"finish_reason":"stop"}],"usage":{"prompt_tokens":12,"completion_tokens":3}}`)
		assert.NoError(t, err)
	}))
	t.Cleanup(providerServer.Close)
	initial := "[people.sweep.shared]\nlabel = 'Local app'\nendpoint = '" + providerServer.URL + "/v1'\nmodel = 'model'\nkey_env = 'MSGVAULT_SHARED_TEST_KEY'\n"
	srv, st, path := newSharedSettingsServer(t, initial)
	read := doSharedSettingsRequest(t, srv, http.MethodGet, sharedPeopleInferenceSettingsPath, nil, "")
	request := []byte(`{"preset_id":"shared","model":"model","retention_posture":"operator-confirmed","training_posture":"operator-confirmed","allowed_sources":["conversation_text"],"source_since":"2025-01-01","allow_sensitive":false}`)
	resp := doSharedSettingsRequest(t, srv, http.MethodPut, sharedPeopleInferenceSettingsPath+"/providers/shared", request, read.Header().Get("ETag"))
	require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
	check := doSharedSettingsRequest(t, srv, http.MethodPost, sharedPeopleInferenceSettingsPath+"/providers/shared/check", nil, resp.Header().Get("ETag"))
	require.Equal(t, http.StatusOK, check.Code, check.Body.String())
	var checked api.PeopleInferenceCheckResponse
	require.NoError(t, json.Unmarshal(check.Body.Bytes(), &checked))
	assert.True(t, checked.OK)
	assert.EqualValues(t, 1, calls.Load())

	return sharedEnvFixture{srv: srv, st: st, path: path, checked: checked, calls: &calls}
}

func TestPeopleInferenceSharedProviderEnvironmentCredential(t *testing.T) {
	f := checkedSharedEnvironmentProvider(t)
	t.Setenv("MSGVAULT_SHARED_TEST_KEY", "")
	read := doSharedSettingsRequest(t, f.srv, http.MethodGet, sharedPeopleInferenceSettingsPath, nil, "")
	check := doSharedSettingsRequest(t, f.srv, http.MethodPost, sharedPeopleInferenceSettingsPath+"/providers/shared/check", nil, read.Header().Get("ETag"))
	assert.NotContains(t, check.Body.String(), "withdrawn")
	assert.Contains(t, check.Body.String(), "provider_check_failed")
	assert.EqualValues(t, 1, f.calls.Load())
}

func TestPeopleInferenceSharedProviderFileCredential(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "key")
	require.NoError(t, err)
	_, err = file.WriteString("synthetic-token\n")
	require.NoError(t, err)
	require.NoError(t, file.Close())
	require.NoError(t, fileutil.SecureChmod(file.Name(), 0o600))
	var calls atomic.Int32
	providerServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		assert.Equal(t, "Bearer synthetic-token", r.Header.Get("Authorization"))
		_, err := io.WriteString(w, `{"model":"model","choices":[{"message":{"content":"{\"claims\":[]}"},"finish_reason":"stop"}],"usage":{"prompt_tokens":12,"completion_tokens":3}}`)
		assert.NoError(t, err)
	}))
	t.Cleanup(providerServer.Close)
	initial := "[people.sweep.shared]\nlabel = 'Local app'\nendpoint = '" + providerServer.URL + "/v1'\nmodel = 'model'\nkey_file = '" + file.Name() + "'\n"
	srv, st, configPath := newSharedSettingsServer(t, initial)
	read := doSharedSettingsRequest(t, srv, http.MethodGet, sharedPeopleInferenceSettingsPath, nil, "")
	request := []byte(`{"preset_id":"shared","model":"model","retention_posture":"operator-confirmed","training_posture":"operator-confirmed","allowed_sources":["conversation_text"],"source_since":"2025-01-01","allow_sensitive":false}`)
	resp := doSharedSettingsRequest(t, srv, http.MethodPut, sharedPeopleInferenceSettingsPath+"/providers/shared", request, read.Header().Get("ETag"))
	require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
	read = doSharedSettingsRequest(t, srv, http.MethodGet, sharedPeopleInferenceSettingsPath, nil, "")
	var settings api.PeopleInferenceSettingsResponse
	require.NoError(t, json.Unmarshal(read.Body.Bytes(), &settings))
	require.Len(t, settings.Profiles, 1)
	assert.True(t, settings.Profiles[0].CredentialConfigured)
	assert.NotContains(t, read.Body.String(), file.Name())
	check := doSharedSettingsRequest(t, srv, http.MethodPost, sharedPeopleInferenceSettingsPath+"/providers/shared/check", nil, resp.Header().Get("ETag"))
	require.Equal(t, http.StatusOK, check.Code, check.Body.String())
	var checked api.PeopleInferenceCheckResponse
	require.NoError(t, json.Unmarshal(check.Body.Bytes(), &checked))
	assert.True(t, checked.OK)
	_, _, err = st.GrantPersonInferenceConsent(t.Context(), checked.Fingerprint, "web")
	require.NoError(t, err)
	assert.EqualValues(t, 1, calls.Load())

	require.NoError(t, os.WriteFile(file.Name(), []byte("one\ntwo\n"), 0o600))
	read = doSharedSettingsRequest(t, srv, http.MethodGet, sharedPeopleInferenceSettingsPath, nil, "")
	require.NoError(t, json.Unmarshal(read.Body.Bytes(), &settings))
	assert.False(t, settings.Profiles[0].CredentialConfigured)

	require.NoError(t, os.Remove(file.Name()))
	read = doSharedSettingsRequest(t, srv, http.MethodGet, sharedPeopleInferenceSettingsPath, nil, "")
	require.NoError(t, json.Unmarshal(read.Body.Bytes(), &settings))
	assert.False(t, settings.Profiles[0].CredentialConfigured)
	check = doSharedSettingsRequest(t, srv, http.MethodPost, sharedPeopleInferenceSettingsPath+"/providers/shared/check", nil, read.Header().Get("ETag"))
	assert.NotContains(t, check.Body.String(), "withdrawn")
	assert.Equal(t, http.StatusBadGateway, check.Code)
	assert.Contains(t, check.Body.String(), "provider_check_failed")
	assert.EqualValues(t, 1, calls.Load())
	require.NoError(t, os.WriteFile(file.Name(), []byte("valid-key"), 0o600))
	require.NoError(t, fileutil.SecureChmod(file.Name(), 0o600))
	contents, err := os.ReadFile(configPath)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(configPath, []byte(strings.Replace(string(contents), "label = 'Local app'", "label = ''", 1)), 0o600))
	read = doSharedSettingsRequest(t, srv, http.MethodGet, sharedPeopleInferenceSettingsPath, nil, "")
	check = doSharedSettingsRequest(t, srv, http.MethodPost, sharedPeopleInferenceSettingsPath+"/providers/shared/check", nil, read.Header().Get("ETag"))
	assert.Equal(t, http.StatusConflict, check.Code, check.Body.String())
	active, err := st.HasActivePersonInferenceConsent(t.Context(), checked.Fingerprint)
	require.NoError(t, err)
	assert.False(t, active)
}

func TestSharedProviderRejectsInvalidEnvironmentOffer(t *testing.T) {
	initial := "[people.sweep.shared]\nlabel = 'Local app'\nendpoint = 'http://127.0.0.1:8080/v1'\nmodel = 'model'\nkey_env = 'bad name'\n"
	srv, _, _ := newSharedSettingsServer(t, initial)
	read := doSharedSettingsRequest(t, srv, http.MethodGet, sharedPeopleInferenceSettingsPath, nil, "")
	request := []byte(`{"preset_id":"shared","model":"model","retention_posture":"operator-confirmed","training_posture":"operator-confirmed","allowed_sources":["conversation_text"],"source_since":"2025-01-01"}`)
	resp := doSharedSettingsRequest(t, srv, http.MethodPut, sharedPeopleInferenceSettingsPath+"/providers/shared", request, read.Header().Get("ETag"))
	assert.Equal(t, http.StatusConflict, resp.Code, resp.Body.String())
	assert.Contains(t, resp.Body.String(), "shared_provider_unavailable")
}
