package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/fileutil"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/personenrollment"
	"go.kenn.io/msgvault/internal/providercredentials"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

const peopleInferenceSettingsPath = "/api/v1/settings/people-inference"

func TestPeopleInferenceSettingsReportsConfiguredAndRunningState(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	t.Setenv("TEST_KEY_ENV_NAME", "synthetic-private-api-key")
	initial := peopleInferenceSettingsConfig("gpt-first", true)
	srv, path := newSettingsTestServer(t, initial)
	require.NoError(os.WriteFile(path, []byte(peopleInferenceSettingsConfig("gpt-second", false)), 0o600))

	resp := performSettingsRequest(t, srv, http.MethodGet, peopleInferenceSettingsPath, nil, "", "")
	require.Equal(http.StatusOK, resp.Code, resp.Body.String())
	assert.Equal("no-store", resp.Header().Get("Cache-Control"))
	var body PeopleInferenceSettingsResponse
	require.NoError(json.Unmarshal(resp.Body.Bytes(), &body))
	assert.False(body.ConfiguredEnabled)
	assert.True(body.RunningEnabled)
	assert.True(body.PendingRestart)
	assert.Equal("primary", body.ConfiguredName)
	assert.Equal("primary", body.RunningName)
	require.Len(body.Profiles, 1)
	assert.Equal("gpt-second", body.Profiles[0].Model)
	assert.Equal("TEST_KEY_ENV_NAME", body.Profiles[0].CredentialEnv)
	assert.True(body.Profiles[0].CredentialConfigured)
	assert.True(body.Profiles[0].Selected)
	assert.NotEmpty(body.ConfiguredFingerprint)
	assert.NotEmpty(body.RunningFingerprint)
	assert.NotEqual(body.ConfiguredFingerprint, body.RunningFingerprint)
	assert.NotContains(resp.Body.String(), "synthetic-private-api-key")
}

func TestPeopleInferenceRemovalRevokesRunningPolicyBeforeRestart(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	srv, path := newSettingsTestServer(t, peopleInferenceSettingsConfig("first-model", true))
	st := testutil.NewTestStore(t)
	srv.store = st
	running, err := srv.cfg.People.Sweep.Profile()
	require.NoError(err)
	_, err = st.EnsurePersonInferenceProfile(t.Context(), running)
	require.NoError(err)
	require.NoError(st.RecordPersonInferenceCheck(t.Context(), store.PersonInferenceCheck{
		ProfileFingerprint: running.Fingerprint, CheckedAt: time.Now(),
		DriverVersion: running.DriverVersion, OutputMode: running.OutputMode, ModelVersion: running.Model,
	}))
	_, _, err = st.GrantPersonInferenceConsent(t.Context(), running.Fingerprint, "test")
	require.NoError(err)
	// A host config edit leaves the daemon on its original policy until restart.
	require.NoError(os.WriteFile(path, []byte(peopleInferenceSettingsConfig("second-model", false)), 0o600))
	snapshot, err := config.ReadConfigFile(path)
	require.NoError(err)
	backup, err := personenrollment.NewService(path, st).CreateProfile(snapshot.ETag, "backup", completeAPIProvider("EXAMPLE_KEY", "backup-model"))
	require.NoError(err)
	stale := performSettingsRequest(t, srv, http.MethodDelete,
		peopleInferenceSettingsPath+"/providers/primary", nil, snapshot.ETag, "")
	require.Equal(http.StatusPreconditionFailed, stale.Code, stale.Body.String())
	active, err := st.HasActivePersonInferenceConsent(t.Context(), running.Fingerprint)
	require.NoError(err)
	assert.True(active, "a stale request must leave running consent intact")
	removed := performSettingsRequest(t, srv, http.MethodDelete,
		peopleInferenceSettingsPath+"/providers/primary", nil, backup.ETag, "")
	require.Equal(http.StatusOK, removed.Code, removed.Body.String())
	active, err = st.HasActivePersonInferenceConsent(t.Context(), running.Fingerprint)
	require.NoError(err)
	assert.False(active)
	checked, err := st.HasSuccessfulPersonInferenceCheck(t.Context(), running.Fingerprint)
	require.NoError(err)
	assert.False(checked)
}

func TestPeopleInferenceSelectionRequiresCheckAndConsent(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	srv, path := newSettingsTestServer(t, "")
	st := testutil.NewTestStore(t)
	srv.store = st
	before, err := config.ReadConfigFile(path)
	require.NoError(err)
	service := personenrollment.NewService(path, st)
	created, err := service.CreateProfile(before.ETag, "remote", completeAPIProvider("EXAMPLE_KEY", "example-model"))
	require.NoError(err)
	request := []byte(`{"name":"remote"}`)
	selectPath := peopleInferenceSettingsPath + "/select"
	resp := performSettingsRequest(t, srv, http.MethodPost, selectPath, request, created.ETag, "")
	assert.Equal(http.StatusConflict, resp.Code, resp.Body.String())

	configured, err := config.Load(path, "")
	require.NoError(err)
	selected := configured.People.Sweep
	selected.Enabled = true
	selected.Provider.Name = "remote"
	profile, err := selected.Profile()
	require.NoError(err)
	_, err = st.EnsurePersonInferenceProfile(t.Context(), profile)
	require.NoError(err)
	require.NoError(st.RecordPersonInferenceCheck(t.Context(), store.PersonInferenceCheck{
		ProfileFingerprint: profile.Fingerprint, CheckedAt: time.Now(),
		DriverVersion: profile.DriverVersion, OutputMode: profile.OutputMode,
		ModelVersion: profile.Model,
	}))
	resp = performSettingsRequest(t, srv, http.MethodPost, selectPath, request, created.ETag, "")
	assert.Equal(http.StatusConflict, resp.Code, resp.Body.String())
	_, _, err = st.GrantPersonInferenceConsent(t.Context(), profile.Fingerprint, "test")
	require.NoError(err)
	resp = performSettingsRequest(t, srv, http.MethodPost, selectPath, request, created.ETag, "")
	require.Equal(http.StatusOK, resp.Code, resp.Body.String())
	var body PeopleInferenceSettingsResponse
	require.NoError(json.Unmarshal(resp.Body.Bytes(), &body))
	assert.Equal("remote", body.ConfiguredName)
	assert.True(body.ConfiguredEnabled)
	assert.Equal(profile.Fingerprint, body.ConfiguredFingerprint)
	assert.True(body.PendingRestart)
	assert.NotEmpty(resp.Header().Get("ETag"))
}

func TestPeopleInferencePresetCreationUsesStoredKeys(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	srv, _ := newSettingsTestServer(t, "")
	read := performSettingsRequest(t, srv, http.MethodGet, peopleInferenceSettingsPath, nil, "", "")
	require.Equal(http.StatusOK, read.Code, read.Body.String())
	request := []byte(`{"preset_id":"openrouter","model":"example/model","retention_posture":"operator-confirmed","training_posture":"operator-confirmed","allowed_sources":["conversation_text"],"source_since":"2025-01-01","allow_sensitive":false}`)
	created := performSettingsRequest(t, srv, http.MethodPut,
		peopleInferenceSettingsPath+"/providers/remote", request, read.Header().Get("ETag"), "")
	require.Equal(http.StatusOK, created.Code, created.Body.String())
	var body PeopleInferenceSettingsResponse
	require.NoError(json.Unmarshal(created.Body.Bytes(), &body))
	assert.False(body.ConfiguredEnabled)
	assert.True(body.PendingRestart)
	require.Len(body.Profiles, 1)
	var found *PeopleInferenceProfileSetting
	for index := range body.Profiles {
		if body.Profiles[index].Name == "remote" {
			found = &body.Profiles[index]
		}
	}
	require.NotNil(found)
	assert.Equal("https://openrouter.ai/api/v1", found.Endpoint)
	assert.Equal("openrouter", found.PresetID)
	assert.Equal("stored", found.CredentialSource)
	assert.NotEmpty(found.Fingerprint)
	assert.NotContains(created.Body.String(), "api_key")
	stale := performSettingsRequest(t, srv, http.MethodPut,
		peopleInferenceSettingsPath+"/providers/other", request, read.Header().Get("ETag"), "")
	assert.Equal(http.StatusPreconditionFailed, stale.Code)
}

func TestPeopleInferencePresetRejectsDaemonEnvironmentReference(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	t.Setenv("TEST_PEOPLE_PROVIDER_KEY", "synthetic-key")
	srv, _ := newSettingsTestServer(t, "")
	read := performSettingsRequest(t, srv, http.MethodGet, peopleInferenceSettingsPath, nil, "", "")
	require.Equal(http.StatusOK, read.Code)
	request := []byte(`{"preset_id":"venice","model":"example/model","credential_env":"TEST_PEOPLE_PROVIDER_KEY","retention_posture":"operator-confirmed","training_posture":"operator-confirmed","allowed_sources":["conversation_text"],"source_since":"2025-01-01","allow_sensitive":false}`)
	created := performSettingsRequest(t, srv, http.MethodPut,
		peopleInferenceSettingsPath+"/providers/from-env", request, read.Header().Get("ETag"), "")
	require.Equal(http.StatusBadRequest, created.Code, created.Body.String())
	assert.NotContains(created.Body.String(), "synthetic-key")
	after := performSettingsRequest(t, srv, http.MethodGet, peopleInferenceSettingsPath, nil, "", "")
	assert.Equal(read.Header().Get("ETag"), after.Header().Get("ETag"))
}

type failingPeopleInferenceStore struct {
	MessageStore
	peoplesweep.ProviderAuthority
}

func (f failingPeopleInferenceStore) HasSuccessfulPersonInferenceCheck(context.Context, string) (bool, error) {
	return false, errors.New("database unavailable")
}

func TestPeopleInferenceSelectionReportsStoreFailureAsServerError(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	srv, path := newSettingsTestServer(t, "")
	st := testutil.NewTestStore(t)
	srv.store = failingPeopleInferenceStore{MessageStore: st, ProviderAuthority: st}
	before, err := config.ReadConfigFile(path)
	require.NoError(err)
	service := personenrollment.NewService(path, nil)
	created, err := service.CreateProfile(before.ETag, "remote", completeAPIProvider("EXAMPLE_KEY", "example-model"))
	require.NoError(err)
	resp := performSettingsRequest(t, srv, http.MethodPost,
		peopleInferenceSettingsPath+"/select", []byte(`{"name":"remote"}`), created.ETag, "")
	assert.Equal(http.StatusInternalServerError, resp.Code)
	assert.NotContains(resp.Body.String(), "database unavailable")
}

func TestPeopleInferenceKeyWriteUsesSeparateRevisionAndInvalidatesAuthority(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	srv, path := newSettingsTestServer(t, "")
	st := testutil.NewTestStore(t)
	srv.store = st
	before, err := config.ReadConfigFile(path)
	require.NoError(err)
	service := personenrollment.NewService(path, st)
	provider, err := peoplesweep.PresetProviderConfig("openrouter", "example-model")
	require.NoError(err)
	provider.RetentionPosture = "operator-confirmed"
	provider.TrainingPosture = "operator-confirmed"
	provider.AllowedSources = []peoplesweep.SourceClass{peoplesweep.SourceConversationText}
	provider.SourceSince = "2025-01-01"
	created, err := service.CreateProfile(before.ETag, "remote", provider)
	require.NoError(err)
	get := performSettingsRequest(t, srv, http.MethodGet, peopleInferenceSettingsPath, nil, "", "")
	require.Equal(http.StatusOK, get.Code, get.Body.String())
	var status PeopleInferenceSettingsResponse
	require.NoError(json.Unmarshal(get.Body.Bytes(), &status))
	require.Len(status.Profiles, 1)
	initialRevision := status.Profiles[0].CredentialRevision
	assert.NotEmpty(initialRevision)
	assert.False(status.Profiles[0].CredentialConfigured)
	assert.Equal(created.ETag, get.Header().Get("ETag"))

	pathKey := peopleInferenceSettingsPath + "/providers/remote/key"
	write := func(revision, secret string) *httptest.ResponseRecorder {
		request := httptest.NewRequestWithContext(t.Context(), http.MethodPut, pathKey, strings.NewReader(`{"value":"`+secret+`"}`))
		request.RemoteAddr = "127.0.0.1:12345"
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("If-Match", revision)
		response := httptest.NewRecorder()
		srv.Router().ServeHTTP(response, request)
		return response
	}
	first := write(initialRevision, "first-secret")
	require.Equal(http.StatusOK, first.Code, first.Body.String())
	assert.NotContains(first.Body.String(), "first-secret")
	var firstStatus PeopleInferenceSettingsResponse
	require.NoError(json.Unmarshal(first.Body.Bytes(), &firstStatus))
	firstRevision := firstStatus.Profiles[0].CredentialRevision
	assert.NotEqual(initialRevision, firstRevision)
	assert.True(firstStatus.Profiles[0].CredentialConfigured)
	stale := write(initialRevision, "stale-secret")
	assert.Equal(http.StatusPreconditionFailed, stale.Code)
	assert.Contains(stale.Body.String(), "credential_conflict")
	staleDelete := performSettingsRequest(t, srv, http.MethodDelete, pathKey, nil, initialRevision, "")
	assert.Equal(http.StatusPreconditionFailed, staleDelete.Code)
	assert.Contains(staleDelete.Body.String(), "credential_conflict")
	value, err := peoplesweep.NewStoredCredentials(srv.cfg.TokensDir()).Load("remote", provider.Endpoint)
	require.NoError(err)
	assert.Equal("first-secret", value)

	configured, err := config.Load(path, "")
	require.NoError(err)
	selected := configured.People.Sweep
	selected.Enabled = true
	selected.Provider.Name = "remote"
	profile, err := selected.Profile()
	require.NoError(err)
	_, err = st.EnsurePersonInferenceProfile(t.Context(), profile)
	require.NoError(err)
	require.NoError(st.RecordPersonInferenceCheck(t.Context(), store.PersonInferenceCheck{
		ProfileFingerprint: profile.Fingerprint, CheckedAt: time.Now(), DriverVersion: profile.DriverVersion,
		OutputMode: profile.OutputMode, ModelVersion: profile.Model,
	}))
	_, _, err = st.GrantPersonInferenceConsent(t.Context(), profile.Fingerprint, "test")
	require.NoError(err)
	// The daemon still runs the old model while the saved policy awaits restart.
	srv.cfg.People.Sweep = selected
	runningProvider := srv.cfg.People.Sweep.Providers["remote"]
	runningProvider.Model = "previous-model"
	srv.cfg.People.Sweep.Providers["remote"] = runningProvider
	runningProfile, err := srv.cfg.People.Sweep.Profile()
	require.NoError(err)
	_, err = st.EnsurePersonInferenceProfile(t.Context(), runningProfile)
	require.NoError(err)
	grantRunning := func() {
		require.NoError(st.RecordPersonInferenceCheck(t.Context(), store.PersonInferenceCheck{
			ProfileFingerprint: runningProfile.Fingerprint, CheckedAt: time.Now(),
			DriverVersion: runningProfile.DriverVersion, OutputMode: runningProfile.OutputMode,
			ModelVersion: runningProfile.Model,
		}))
		_, _, err := st.GrantPersonInferenceConsent(t.Context(), runningProfile.Fingerprint, "test")
		require.NoError(err)
	}
	assertRunningRevoked := func() {
		checked, err := st.HasSuccessfulPersonInferenceCheck(t.Context(), runningProfile.Fingerprint)
		require.NoError(err)
		assert.False(checked)
		consented, err := st.HasActivePersonInferenceConsent(t.Context(), runningProfile.Fingerprint)
		require.NoError(err)
		assert.False(consented)
	}
	grantRunning()
	second := write(firstRevision, "second-secret")
	require.Equal(http.StatusOK, second.Code, second.Body.String())
	assertRunningRevoked()
	checked, err := st.HasSuccessfulPersonInferenceCheck(t.Context(), profile.Fingerprint)
	require.NoError(err)
	assert.False(checked)
	consented, err := st.HasActivePersonInferenceConsent(t.Context(), profile.Fingerprint)
	require.NoError(err)
	assert.False(consented)
	var secondStatus PeopleInferenceSettingsResponse
	require.NoError(json.Unmarshal(second.Body.Bytes(), &secondStatus))
	secondRevision := secondStatus.Profiles[0].CredentialRevision
	require.NoError(st.RecordPersonInferenceCheck(t.Context(), store.PersonInferenceCheck{
		ProfileFingerprint: profile.Fingerprint, CheckedAt: time.Now(), DriverVersion: profile.DriverVersion,
		OutputMode: profile.OutputMode, ModelVersion: profile.Model,
	}))
	_, _, err = st.GrantPersonInferenceConsent(t.Context(), profile.Fingerprint, "test")
	require.NoError(err)
	grantRunning()
	removed := performSettingsRequest(t, srv, http.MethodDelete, pathKey, nil, secondRevision, "")
	require.Equal(http.StatusOK, removed.Code, removed.Body.String())
	assertRunningRevoked()
	var removedStatus PeopleInferenceSettingsResponse
	require.NoError(json.Unmarshal(removed.Body.Bytes(), &removedStatus))
	assert.False(removedStatus.Profiles[0].CredentialConfigured)
	assert.NotEqual(secondRevision, removedStatus.Profiles[0].CredentialRevision)
	_, err = peoplesweep.NewStoredCredentials(srv.cfg.TokensDir()).Load("remote", provider.Endpoint)
	require.ErrorIs(err, peoplesweep.ErrCredentialNotFound)
	checked, err = st.HasSuccessfulPersonInferenceCheck(t.Context(), profile.Fingerprint)
	require.NoError(err)
	assert.False(checked)
	consented, err = st.HasActivePersonInferenceConsent(t.Context(), profile.Fingerprint)
	require.NoError(err)
	assert.False(consented)
}

type peopleInferenceRewriteTransport struct{ target *url.URL }

func (t peopleInferenceRewriteTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	cloned := request.Clone(request.Context())
	copyURL := *request.URL
	copyURL.Scheme = t.target.Scheme
	copyURL.Host = t.target.Host
	cloned.URL = &copyURL
	return http.DefaultTransport.RoundTrip(cloned)
}

func TestPeopleInferenceCheckRejectsKeyChangedDuringRequest(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	arrived, respond := make(chan struct{}), make(chan struct{})
	providerServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(arrived)
		select {
		case <-respond:
		case <-r.Context().Done():
			return
		}
		_, err := io.WriteString(w, `{"model":"example-model","choices":[{"message":{"content":"{\"claims\":[]}"},"finish_reason":"stop"}]}`)
		assert.NoError(err)
	}))
	defer providerServer.Close()
	defer close(respond)
	srv, path := newSettingsTestServer(t, "")
	st := testutil.NewTestStore(t)
	srv = NewServerWithOptions(ServerOptions{Config: srv.cfg, Store: st, Logger: srv.logger, OperationGate: NewSerialOperationGate()})
	target, err := url.Parse(providerServer.URL)
	require.NoError(err)
	srv.peopleInferenceHTTPClient = &http.Client{Transport: peopleInferenceRewriteTransport{target: target}}
	before, err := config.ReadConfigFile(path)
	require.NoError(err)
	provider, err := peoplesweep.PresetProviderConfig("openai", "example-model")
	require.NoError(err)
	provider.RetentionPosture, provider.TrainingPosture = "operator-confirmed", "operator-confirmed"
	provider.AllowedSources = []peoplesweep.SourceClass{peoplesweep.SourceConversationText}
	provider.SourceSince = "2025-01-01"
	created, err := personenrollment.NewService(path, st).CreateProfile(before.ETag, "remote", provider)
	require.NoError(err)
	credentials := peoplesweep.NewStoredCredentials(srv.cfg.TokensDir())
	revision, _, err := credentials.Revision("remote", provider.Endpoint)
	require.NoError(err)
	keyPath := peopleInferenceSettingsPath + "/providers/remote/key"
	saved := performSettingsRequest(t, srv, http.MethodPut, keyPath, []byte(`{"value":"first-key"}`), revision, "")
	require.Equal(http.StatusOK, saved.Code, saved.Body.String())
	finished := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		finished <- performSettingsRequest(t, srv, http.MethodPost,
			peopleInferenceSettingsPath+"/providers/remote/check", nil, created.ETag, "")
	}()
	select {
	case <-arrived:
	case <-time.After(5 * time.Second):
		require.FailNow("provider did not receive the check")
	}
	revision, _, err = credentials.Revision("remote", provider.Endpoint)
	require.NoError(err)
	changed := performSettingsRequest(t, srv, http.MethodPut, keyPath, []byte(`{"value":"second-key"}`), revision, "")
	require.Equal(http.StatusOK, changed.Code, changed.Body.String())
	respond <- struct{}{}
	check := <-finished
	assert.Equal(http.StatusConflict, check.Code, check.Body.String())
	assert.Contains(check.Body.String(), "credential_conflict")
	checked, err := st.HasSuccessfulPersonInferenceCheck(t.Context(), created.Fingerprint)
	require.NoError(err)
	assert.False(checked)
}

func TestPeopleInferenceAPICheckConsentAndSelectUsesSyntheticProviderPath(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	var seen atomic.Bool
	gate := NewSerialOperationGate()
	providerServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.Store(true)
		_, _, held := gate.Holder()
		assert.False(held, "provider network calls must not hold the archive operation gate")
		assert.Equal("/api/v1/chat/completions", r.URL.Path)
		assert.Equal("Bearer synthetic-key", r.Header.Get("Authorization"))
		body, err := io.ReadAll(r.Body)
		if !assert.NoError(err) {
			return
		}
		assert.Contains(string(body), "Return an object with claims set to an empty array")
		assert.NotContains(string(body), "archive-private-canary")
		_, err = io.WriteString(w, `{"model":"example-model","choices":[{"message":{"content":"{\"claims\":[]}"},"finish_reason":"stop"}],"usage":{"prompt_tokens":12,"completion_tokens":3}}`)
		assert.NoError(err)
	}))
	defer providerServer.Close()
	target, err := url.Parse(providerServer.URL)
	require.NoError(err)

	srv, path := newSettingsTestServer(t, "")
	st := testutil.NewTestStore(t)
	srv = NewServerWithOptions(ServerOptions{Config: srv.cfg, Store: st, Logger: srv.logger, OperationGate: gate})
	srv.peopleInferenceHTTPClient = &http.Client{Transport: peopleInferenceRewriteTransport{target: target}}
	before, err := config.ReadConfigFile(path)
	require.NoError(err)
	provider, err := peoplesweep.PresetProviderConfig("openrouter", "example-model")
	require.NoError(err)
	provider.RetentionPosture = "operator-confirmed"
	provider.TrainingPosture = "operator-confirmed"
	provider.AllowedSources = []peoplesweep.SourceClass{peoplesweep.SourceConversationText}
	provider.SourceSince = "2025-01-01"
	created, err := personenrollment.NewService(path, st).CreateProfile(before.ETag, "remote", provider)
	require.NoError(err)
	get := performSettingsRequest(t, srv, http.MethodGet, peopleInferenceSettingsPath, nil, "", "")
	require.Equal(http.StatusOK, get.Code)
	var status PeopleInferenceSettingsResponse
	require.NoError(json.Unmarshal(get.Body.Bytes(), &status))
	require.Len(status.Profiles, 1)
	revision := status.Profiles[0].CredentialRevision
	keyRequest := httptest.NewRequestWithContext(t.Context(), http.MethodPut,
		peopleInferenceSettingsPath+"/providers/remote/key", strings.NewReader(`{"value":"synthetic-key"}`))
	keyRequest.RemoteAddr = "127.0.0.1:12345"
	keyRequest.Header.Set("Content-Type", "application/json")
	keyRequest.Header.Set("If-Match", revision)
	keyResponse := httptest.NewRecorder()
	srv.Router().ServeHTTP(keyResponse, keyRequest)
	require.Equal(http.StatusOK, keyResponse.Code, keyResponse.Body.String())

	check := performSettingsRequest(t, srv, http.MethodPost,
		peopleInferenceSettingsPath+"/providers/remote/check", nil, created.ETag, "")
	require.Equal(http.StatusOK, check.Code, check.Body.String())
	assert.True(seen.Load())
	var checked PeopleInferenceCheckResponse
	require.NoError(json.Unmarshal(check.Body.Bytes(), &checked))
	assert.True(checked.OK)
	assert.NotEmpty(checked.Fingerprint)
	assert.Equal("example-model", checked.Model)
	consent := performSettingsRequest(t, srv, http.MethodPost,
		peopleInferenceSettingsPath+"/providers/remote/consent",
		[]byte(`{"fingerprint":"`+checked.Fingerprint+`","confirmed":true}`), created.ETag, "")
	require.Equal(http.StatusOK, consent.Code, consent.Body.String())
	var consentStatus PeopleInferenceSettingsResponse
	require.NoError(json.Unmarshal(consent.Body.Bytes(), &consentStatus))
	require.Len(consentStatus.Profiles, 1)
	assert.True(consentStatus.Profiles[0].Checked)
	assert.True(consentStatus.Profiles[0].ConsentActive)
	selected := performSettingsRequest(t, srv, http.MethodPost,
		peopleInferenceSettingsPath+"/select", []byte(`{"name":"remote"}`), created.ETag, "")
	require.Equal(http.StatusOK, selected.Code, selected.Body.String())
	selectedETag := selected.Header().Get("ETag")
	runningConfig, err := config.Load(path, "")
	require.NoError(err)
	srv.cfg.People.Sweep = runningConfig.People.Sweep
	runningProvider := srv.cfg.People.Sweep.Providers["remote"]
	runningProvider.Model = "older-model"
	srv.cfg.People.Sweep.Providers["remote"] = runningProvider
	runningProfile, err := srv.cfg.People.Sweep.Profile()
	require.NoError(err)
	_, err = st.EnsurePersonInferenceProfile(t.Context(), runningProfile)
	require.NoError(err)
	_, _, err = st.GrantPersonInferenceConsent(t.Context(), runningProfile.Fingerprint, "test")
	require.NoError(err)
	revoked := performSettingsRequest(t, srv, http.MethodPost,
		peopleInferenceSettingsPath+"/providers/remote/revoke", nil, selectedETag, "")
	require.Equal(http.StatusOK, revoked.Code, revoked.Body.String())
	var revokedStatus PeopleInferenceSettingsResponse
	require.NoError(json.Unmarshal(revoked.Body.Bytes(), &revokedStatus))
	assert.False(revokedStatus.Profiles[0].ConsentActive)
	runningConsent, err := st.HasActivePersonInferenceConsent(t.Context(), runningProfile.Fingerprint)
	require.NoError(err)
	assert.False(runningConsent)
	_, _, err = st.GrantPersonInferenceConsent(t.Context(), checked.Fingerprint, "test")
	require.NoError(err)
	disabled := performSettingsRequest(t, srv, http.MethodPost,
		peopleInferenceSettingsPath+"/disable", nil, selectedETag, "")
	require.Equal(http.StatusOK, disabled.Code, disabled.Body.String())
	var disabledStatus PeopleInferenceSettingsResponse
	require.NoError(json.Unmarshal(disabled.Body.Bytes(), &disabledStatus))
	assert.False(disabledStatus.ConfiguredEnabled)
	consented, err := st.HasActivePersonInferenceConsent(t.Context(), checked.Fingerprint)
	require.NoError(err)
	assert.False(consented)
	blockedRemove := performSettingsRequest(t, srv, http.MethodDelete,
		peopleInferenceSettingsPath+"/providers/remote", nil, disabled.Header().Get("ETag"), "")
	assert.Equal(http.StatusConflict, blockedRemove.Code)
	invalidRemove := performSettingsRequest(t, srv, http.MethodDelete,
		peopleInferenceSettingsPath+"/providers/bad%20name", nil, disabled.Header().Get("ETag"), "")
	assert.Equal(http.StatusBadRequest, invalidRemove.Code)
	backup, err := personenrollment.NewService(path, st).CreateProfile(disabled.Header().Get("ETag"), "backup", provider)
	require.NoError(err)
	removed := performSettingsRequest(t, srv, http.MethodDelete,
		peopleInferenceSettingsPath+"/providers/remote", nil, backup.ETag, "")
	require.Equal(http.StatusOK, removed.Code, removed.Body.String())
	var removedStatus PeopleInferenceSettingsResponse
	require.NoError(json.Unmarshal(removed.Body.Bytes(), &removedStatus))
	require.Len(removedStatus.Profiles, 1)
	assert.Equal("backup", removedStatus.Profiles[0].Name)
	_, err = peoplesweep.NewStoredCredentials(srv.cfg.TokensDir()).Load("remote", provider.Endpoint)
	assert.ErrorIs(err, peoplesweep.ErrCredentialNotFound)
}

func TestPeopleInferenceKeyMutationDoesNotRequireRestart(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	srv, _ := newSettingsTestServer(t, storedRemotePeopleProviderTOML)
	srv.store = testutil.NewTestStore(t)
	get := performSettingsRequest(t, srv, http.MethodGet, peopleInferenceSettingsPath, nil, "", "")
	require.Equal(http.StatusOK, get.Code, get.Body.String())
	var initial PeopleInferenceSettingsResponse
	require.NoError(json.Unmarshal(get.Body.Bytes(), &initial))
	require.Len(initial.Profiles, 1)
	assert.False(initial.PendingRestart)
	pathKey := peopleInferenceSettingsPath + "/providers/remote/key"
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPut, pathKey, strings.NewReader(`{"value":"synthetic-key"}`))
	request.RemoteAddr = "127.0.0.1:12345"
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("If-Match", initial.Profiles[0].CredentialRevision)
	written := httptest.NewRecorder()
	srv.Router().ServeHTTP(written, request)
	require.Equal(http.StatusOK, written.Code, written.Body.String())
	var afterWrite PeopleInferenceSettingsResponse
	require.NoError(json.Unmarshal(written.Body.Bytes(), &afterWrite))
	assert.False(afterWrite.PendingRestart)
	removed := performSettingsRequest(t, srv, http.MethodDelete, pathKey, nil,
		afterWrite.Profiles[0].CredentialRevision, "")
	require.Equal(http.StatusOK, removed.Code, removed.Body.String())
	var afterDelete PeopleInferenceSettingsResponse
	require.NoError(json.Unmarshal(removed.Body.Bytes(), &afterDelete))
	assert.False(afterDelete.PendingRestart)
}

const storedRemotePeopleProviderTOML = `[people.sweep]
enabled = false
provider = "remote"

[people.sweep.providers.remote]
preset_id = "openrouter"
protocol = "openai_chat"
endpoint = "https://openrouter.ai/api/v1"
model = "example-model"
auth = "bearer"
credential = "stored"
output_mode = "native_json_schema"
token_limit_parameter = "max_completion_tokens"
retention_posture = "operator-confirmed"
training_posture = "operator-confirmed"
allowed_sources = ["conversation_text"]
source_since = "2025-01-01"
request_timeout = "1m"
`

func TestPeopleInferenceKeyRevisionIgnoresOtherCredentialWrites(t *testing.T) {
	require := require.New(t)
	srv, _ := newSettingsTestServer(t, `[vector.embeddings]
endpoint = "https://embeddings.example.test/v1"
model = "synthetic-model"
dimension = 8

`+storedRemotePeopleProviderTOML)
	srv.store = testutil.NewTestStore(t)
	get := performSettingsRequest(t, srv, http.MethodGet, peopleInferenceSettingsPath, nil, "", "")
	require.Equal(http.StatusOK, get.Code, get.Body.String())
	var initial PeopleInferenceSettingsResponse
	require.NoError(json.Unmarshal(get.Body.Bytes(), &initial))
	require.Len(initial.Profiles, 1)
	peopleRevision := initial.Profiles[0].CredentialRevision

	credentials, err := providercredentials.Read(srv.cfg.TokensDir())
	require.NoError(err)
	vector := performSettingsRequest(t, srv, http.MethodPut,
		"/api/v1/settings/provider-credentials/vector.embeddings",
		[]byte(`{"value":"synthetic-vector-key"}`), credentials.ETag, "")
	require.Equal(http.StatusOK, vector.Code, vector.Body.String())

	people := performSettingsRequest(t, srv, http.MethodPut, peopleInferenceSettingsPath+"/providers/remote/key",
		[]byte(`{"value":"synthetic-people-key"}`), peopleRevision, "")
	require.Equal(http.StatusOK, people.Code, people.Body.String())
	value, err := peoplesweep.NewStoredCredentials(srv.cfg.TokensDir()).Load("remote", "https://openrouter.ai/api/v1")
	require.NoError(err)
	assert.Equal(t, "synthetic-people-key", value)
}

func peopleInferenceSettingsConfig(model string, enabled bool) string {
	status := "false"
	if enabled {
		status = "true"
	}
	content := strings.ReplaceAll(`[people.sweep]
enabled = ENABLED
provider = "primary"

[people.sweep.providers.primary]
protocol = "openai_chat"
endpoint = "https://api.example.test/v1"
model = "MODEL"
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
`, "ENABLED", status)
	return strings.ReplaceAll(content, "MODEL", model)
}

func TestPeopleInferenceCredentialNoneForNonSharedProvider(t *testing.T) {
	srv, _ := newSettingsTestServer(t, peopleInferenceSettingsConfig("model", true))
	provider := srv.cfg.People.Sweep.Providers["primary"]
	provider.Credential = peoplesweep.CredentialNone
	srv.cfg.People.Sweep.Providers["primary"] = provider
	response, err := srv.buildPeopleInferenceSettingsResponse(t.Context(), srv.cfg)
	require.NoError(t, err)
	require.Len(t, response.Profiles, 1)
	assert.False(t, response.Profiles[0].CredentialConfigured)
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
	srv, path := newSettingsTestServer(t, initial)
	st := testutil.NewTestStore(t)
	srv = NewServerWithOptions(ServerOptions{Config: srv.cfg, Store: st, Logger: srv.logger})
	read := performSettingsRequest(t, srv, http.MethodGet, peopleInferenceSettingsPath, nil, "", "")
	require.Equal(t, http.StatusOK, read.Code, read.Body.String())
	request := []byte(`{"preset_id":"shared","model":"model","retention_posture":"operator-confirmed","training_posture":"operator-confirmed","allowed_sources":["conversation_text"],"source_since":"2025-01-01","allow_sensitive":false}`)
	changed := []byte(strings.Replace(string(request), `"model":"model"`, `"model":"old"`, 1))
	resp := performSettingsRequest(t, srv, http.MethodPut, peopleInferenceSettingsPath+"/providers/shared", changed, read.Header().Get("ETag"), "")
	assert.Equal(t, http.StatusConflict, resp.Code)
	assert.Contains(t, resp.Body.String(), "shared_provider_changed")
	resp = performSettingsRequest(t, srv, http.MethodPut, peopleInferenceSettingsPath+"/providers/shared", request, read.Header().Get("ETag"), "")
	require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
	var body PeopleInferenceSettingsResponse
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
	check := performSettingsRequest(t, srv, http.MethodPost, peopleInferenceSettingsPath+"/providers/shared/check", nil, resp.Header().Get("ETag"), "")
	require.Equal(t, http.StatusOK, check.Code, check.Body.String())
	var checked PeopleInferenceCheckResponse
	require.NoError(t, json.Unmarshal(check.Body.Bytes(), &checked))
	assert.True(t, checked.OK)
	consent := performSettingsRequest(t, srv, http.MethodPost, peopleInferenceSettingsPath+"/providers/shared/consent", []byte(`{"fingerprint":"`+checked.Fingerprint+`","confirmed":true}`), resp.Header().Get("ETag"), "")
	require.Equal(t, http.StatusOK, consent.Code, consent.Body.String())
	assert.EqualValues(t, 1, calls.Load())

	content, err := os.ReadFile(path)
	require.NoError(t, err)
	relabeled := strings.Replace(string(content), "\nlabel = 'Local app'", "\nlabel = 'New app'", 1)
	require.NoError(t, os.WriteFile(path, []byte(relabeled), 0o600))
	read = performSettingsRequest(t, srv, http.MethodGet, peopleInferenceSettingsPath, nil, "", "")
	require.Equal(t, http.StatusOK, read.Code, read.Body.String())
	body = PeopleInferenceSettingsResponse{}
	require.NoError(t, json.Unmarshal(read.Body.Bytes(), &body))
	assert.Equal(t, "New app", body.SharedLabel)
	assert.Equal(t, "Local app", body.Profiles[0].SupplierLabel)

	withdrawn := strings.Replace(relabeled, "\nlabel = 'New app'", "\nlabel = ''", 1)
	require.NoError(t, os.WriteFile(path, []byte(withdrawn), 0o600))
	read = performSettingsRequest(t, srv, http.MethodGet, peopleInferenceSettingsPath, nil, "", "")
	require.Equal(t, http.StatusOK, read.Code, read.Body.String())
	assert.NotContains(t, read.Body.String(), "shared_label")
	check = performSettingsRequest(t, srv, http.MethodPost, peopleInferenceSettingsPath+"/providers/shared/check", nil, read.Header().Get("ETag"), "")
	assert.NotEqual(t, http.StatusOK, check.Code)
	assert.Contains(t, check.Body.String(), "The shared provider changed or is no longer offered. If it is still offered, reload settings, add a new profile, check it, and give consent.")
	active, err := st.HasActivePersonInferenceConsent(t.Context(), checked.Fingerprint)
	require.NoError(t, err)
	assert.False(t, active)
	verified, err := st.HasSuccessfulPersonInferenceCheck(t.Context(), checked.Fingerprint)
	require.NoError(t, err)
	assert.False(t, verified)
	assert.EqualValues(t, 1, calls.Load())
	resp = performSettingsRequest(t, srv, http.MethodPut, peopleInferenceSettingsPath+"/providers/again", request, read.Header().Get("ETag"), "")
	assert.Equal(t, http.StatusConflict, resp.Code, resp.Body.String())
	assert.Contains(t, resp.Body.String(), "shared_provider_unavailable")
	read = performSettingsRequest(t, srv, http.MethodGet, peopleInferenceSettingsPath, nil, "", "")
	removed := performSettingsRequest(t, srv, http.MethodDelete, peopleInferenceSettingsPath+"/providers/shared", nil, read.Header().Get("ETag"), "")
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
	initial := peopleInferenceSettingsConfig("model", true)
	srv, path := newSettingsTestServer(t, initial)
	srv = NewServerWithOptions(ServerOptions{Config: srv.cfg, Store: testutil.NewTestStore(t), Logger: srv.logger})

	offer := "\n[people.sweep.shared]\nlabel = 'Local app'\nendpoint = 'http://127.0.0.1:8080/v1'\nmodel = 'model'\n"
	require.NoError(t, os.WriteFile(path, []byte(initial+offer), 0o600))
	read := performSettingsRequest(t, srv, http.MethodGet, peopleInferenceSettingsPath, nil, "", "")
	require.Equal(t, http.StatusOK, read.Code, read.Body.String())
	var body PeopleInferenceSettingsResponse
	require.NoError(t, json.Unmarshal(read.Body.Bytes(), &body))
	assert.Equal(t, "Local app", body.SharedLabel)
	assert.False(t, body.PendingRestart)

	updated := strings.Replace(offer, "label = 'Local app'", "label = 'New app'", 1)
	require.NoError(t, os.WriteFile(path, []byte(initial+updated), 0o600))
	read = performSettingsRequest(t, srv, http.MethodGet, peopleInferenceSettingsPath, nil, "", "")
	require.Equal(t, http.StatusOK, read.Code, read.Body.String())
	body = PeopleInferenceSettingsResponse{}
	require.NoError(t, json.Unmarshal(read.Body.Bytes(), &body))
	assert.Equal(t, "New app", body.SharedLabel)
	assert.False(t, body.PendingRestart)

	require.NoError(t, os.WriteFile(path, []byte(initial), 0o600))
	read = performSettingsRequest(t, srv, http.MethodGet, peopleInferenceSettingsPath, nil, "", "")
	require.Equal(t, http.StatusOK, read.Code, read.Body.String())
	body = PeopleInferenceSettingsResponse{}
	require.NoError(t, json.Unmarshal(read.Body.Bytes(), &body))
	assert.Empty(t, body.SharedLabel)
	assert.False(t, body.PendingRestart)
}

func TestPeopleInferenceSharedProviderConsentAfterChange(t *testing.T) {
	srv, path, checked, calls := checkedSharedEnvironmentProvider(t)
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	changed := strings.Replace(string(content), "label = 'Local app'", "label = 'New app'", 1)
	require.NoError(t, os.WriteFile(path, []byte(changed), 0o600))
	read := performSettingsRequest(t, srv, http.MethodGet, peopleInferenceSettingsPath, nil, "", "")
	consent := performSettingsRequest(t, srv, http.MethodPost, peopleInferenceSettingsPath+"/providers/shared/consent", []byte(`{"fingerprint":"`+checked.Fingerprint+`","confirmed":true}`), read.Header().Get("ETag"), "")
	assert.Equal(t, http.StatusConflict, consent.Code, consent.Body.String())
	assert.Contains(t, consent.Body.String(), "shared_provider_unavailable")
	assert.Contains(t, consent.Body.String(), "The shared provider changed or is no longer offered. If it is still offered, reload settings, add a new profile, check it, and give consent.")
	st, ok := srv.store.(peopleInferenceConsentStore)
	require.True(t, ok)
	active, err := st.HasActivePersonInferenceConsent(t.Context(), checked.Fingerprint)
	require.NoError(t, err)
	assert.False(t, active)
	assert.EqualValues(t, 1, calls.Load())
}

func checkedSharedEnvironmentProvider(t *testing.T) (*Server, string, PeopleInferenceCheckResponse, *atomic.Int32) {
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
	srv, path := newSettingsTestServer(t, initial)
	srv = NewServerWithOptions(ServerOptions{Config: srv.cfg, Store: testutil.NewTestStore(t), Logger: srv.logger})
	read := performSettingsRequest(t, srv, http.MethodGet, peopleInferenceSettingsPath, nil, "", "")
	request := []byte(`{"preset_id":"shared","model":"model","retention_posture":"operator-confirmed","training_posture":"operator-confirmed","allowed_sources":["conversation_text"],"source_since":"2025-01-01","allow_sensitive":false}`)
	resp := performSettingsRequest(t, srv, http.MethodPut, peopleInferenceSettingsPath+"/providers/shared", request, read.Header().Get("ETag"), "")
	require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
	check := performSettingsRequest(t, srv, http.MethodPost, peopleInferenceSettingsPath+"/providers/shared/check", nil, resp.Header().Get("ETag"), "")
	require.Equal(t, http.StatusOK, check.Code, check.Body.String())
	var checked PeopleInferenceCheckResponse
	require.NoError(t, json.Unmarshal(check.Body.Bytes(), &checked))
	assert.True(t, checked.OK)
	assert.EqualValues(t, 1, calls.Load())

	return srv, path, checked, &calls
}

func TestPeopleInferenceSharedProviderEnvironmentCredential(t *testing.T) {
	srv, _, _, calls := checkedSharedEnvironmentProvider(t)
	t.Setenv("MSGVAULT_SHARED_TEST_KEY", "")
	read := performSettingsRequest(t, srv, http.MethodGet, peopleInferenceSettingsPath, nil, "", "")
	check := performSettingsRequest(t, srv, http.MethodPost, peopleInferenceSettingsPath+"/providers/shared/check", nil, read.Header().Get("ETag"), "")
	assert.NotContains(t, check.Body.String(), "withdrawn")
	assert.Contains(t, check.Body.String(), "provider_check_failed")
	assert.EqualValues(t, 1, calls.Load())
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
	srv, configPath := newSettingsTestServer(t, initial)
	srv = NewServerWithOptions(ServerOptions{Config: srv.cfg, Store: testutil.NewTestStore(t), Logger: srv.logger})
	read := performSettingsRequest(t, srv, http.MethodGet, peopleInferenceSettingsPath, nil, "", "")
	request := []byte(`{"preset_id":"shared","model":"model","retention_posture":"operator-confirmed","training_posture":"operator-confirmed","allowed_sources":["conversation_text"],"source_since":"2025-01-01","allow_sensitive":false}`)
	resp := performSettingsRequest(t, srv, http.MethodPut, peopleInferenceSettingsPath+"/providers/shared", request, read.Header().Get("ETag"), "")
	require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
	read = performSettingsRequest(t, srv, http.MethodGet, peopleInferenceSettingsPath, nil, "", "")
	var settings PeopleInferenceSettingsResponse
	require.NoError(t, json.Unmarshal(read.Body.Bytes(), &settings))
	require.Len(t, settings.Profiles, 1)
	assert.True(t, settings.Profiles[0].CredentialConfigured)
	assert.NotContains(t, read.Body.String(), file.Name())
	check := performSettingsRequest(t, srv, http.MethodPost, peopleInferenceSettingsPath+"/providers/shared/check", nil, resp.Header().Get("ETag"), "")
	require.Equal(t, http.StatusOK, check.Code, check.Body.String())
	var checked PeopleInferenceCheckResponse
	require.NoError(t, json.Unmarshal(check.Body.Bytes(), &checked))
	assert.True(t, checked.OK)
	st, ok := srv.store.(peopleInferenceConsentStore)
	require.True(t, ok)
	_, _, err = st.GrantPersonInferenceConsent(t.Context(), checked.Fingerprint, "web")
	require.NoError(t, err)
	assert.EqualValues(t, 1, calls.Load())

	require.NoError(t, os.WriteFile(file.Name(), []byte("one\ntwo\n"), 0o600))
	read = performSettingsRequest(t, srv, http.MethodGet, peopleInferenceSettingsPath, nil, "", "")
	require.NoError(t, json.Unmarshal(read.Body.Bytes(), &settings))
	assert.False(t, settings.Profiles[0].CredentialConfigured)

	require.NoError(t, os.Remove(file.Name()))
	read = performSettingsRequest(t, srv, http.MethodGet, peopleInferenceSettingsPath, nil, "", "")
	require.NoError(t, json.Unmarshal(read.Body.Bytes(), &settings))
	assert.False(t, settings.Profiles[0].CredentialConfigured)
	check = performSettingsRequest(t, srv, http.MethodPost, peopleInferenceSettingsPath+"/providers/shared/check", nil, read.Header().Get("ETag"), "")
	assert.NotContains(t, check.Body.String(), "withdrawn")
	assert.Equal(t, http.StatusBadGateway, check.Code)
	assert.Contains(t, check.Body.String(), "provider_check_failed")
	assert.EqualValues(t, 1, calls.Load())
	require.NoError(t, os.WriteFile(file.Name(), []byte("valid-key"), 0o600))
	require.NoError(t, fileutil.SecureChmod(file.Name(), 0o600))
	contents, err := os.ReadFile(configPath)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(configPath, []byte(strings.Replace(string(contents), "label = 'Local app'", "label = ''", 1)), 0o600))
	read = performSettingsRequest(t, srv, http.MethodGet, peopleInferenceSettingsPath, nil, "", "")
	check = performSettingsRequest(t, srv, http.MethodPost, peopleInferenceSettingsPath+"/providers/shared/check", nil, read.Header().Get("ETag"), "")
	assert.Equal(t, http.StatusConflict, check.Code, check.Body.String())
	active, err := st.HasActivePersonInferenceConsent(t.Context(), checked.Fingerprint)
	require.NoError(t, err)
	assert.False(t, active)
}

func TestSharedProviderRejectsInvalidEnvironmentOffer(t *testing.T) {
	initial := "[people.sweep.shared]\nlabel = 'Local app'\nendpoint = 'http://127.0.0.1:8080/v1'\nmodel = 'model'\nkey_env = 'bad name'\n"
	srv, _ := newSettingsTestServer(t, initial)
	read := performSettingsRequest(t, srv, http.MethodGet, peopleInferenceSettingsPath, nil, "", "")
	request := []byte(`{"preset_id":"shared","model":"model","retention_posture":"operator-confirmed","training_posture":"operator-confirmed","allowed_sources":["conversation_text"],"source_since":"2025-01-01"}`)
	resp := performSettingsRequest(t, srv, http.MethodPut, peopleInferenceSettingsPath+"/providers/shared", request, read.Header().Get("ETag"), "")
	assert.Equal(t, http.StatusConflict, resp.Code, resp.Body.String())
	assert.Contains(t, resp.Body.String(), "shared_provider_unavailable")
}

func TestPeopleInferenceExistingProviderMissingEnvironmentCheck(t *testing.T) {
	t.Setenv("TEST_KEY_ENV_NAME", "")
	srv, _ := newSettingsTestServer(t, peopleInferenceSettingsConfig("model", true))
	srv = NewServerWithOptions(ServerOptions{Config: srv.cfg, Store: testutil.NewTestStore(t), Logger: srv.logger})
	read := performSettingsRequest(t, srv, http.MethodGet, peopleInferenceSettingsPath, nil, "", "")
	check := performSettingsRequest(t, srv, http.MethodPost, peopleInferenceSettingsPath+"/providers/primary/check", nil, read.Header().Get("ETag"), "")
	assert.Equal(t, http.StatusBadGateway, check.Code, check.Body.String())
	assert.Contains(t, check.Body.String(), "provider_check_failed")
}
