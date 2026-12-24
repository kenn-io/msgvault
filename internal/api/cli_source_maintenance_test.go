package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/accountops"
	"go.kenn.io/msgvault/internal/agentgrant"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestCLISourceMaintenanceRoutes(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	from, err := st.GetOrCreateSource("beeper", "history-example")
	require.NoError(err)
	into, err := st.GetOrCreateSource("beeper", "live-example")
	require.NoError(err)
	srv := NewServer(&config.Config{}, &cliIdentityDiscoveryTestStore{cliIdentityDiscoveryStoreBackend: st, Store: st}, nil, testLogger())
	post := func(path, body string) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, strings.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		srv.Router().ServeHTTP(response, request)
		return response
	}
	response := post("/api/v1/cli/account", fmt.Sprintf(`{"source_id":%d,"alias":"recovered-history","history_only":true}`, from.ID))
	require.Equal(http.StatusOK, response.Code, response.Body.String())
	var updated struct {
		Alias      string `json:"alias"`
		Identifier string `json:"identifier"`
	}
	require.NoError(json.Unmarshal(response.Body.Bytes(), &updated))
	assert.Equal("recovered-history", updated.Alias)
	assert.Equal(from.Identifier, updated.Identifier)
	settings, err := st.GetSourceSettingsContext(t.Context(), from.ID)
	require.NoError(err)
	assert.Equal("recovered-history", settings.Alias)
	assert.True(settings.HistoryOnly)
	response = post("/api/v1/cli/account/merge", `{"from":"recovered-history","into":"live-example","dry_run":true}`)
	require.Equal(http.StatusOK, response.Code, response.Body.String())
	var preview store.SourceMergeResult
	require.NoError(json.Unmarshal(response.Body.Bytes(), &preview))
	assert.Equal(from.ID, preview.FromSourceID)
	assert.Equal(into.ID, preview.IntoSourceID)
	assert.True(preview.DryRun)
	settings, err = st.GetSourceSettingsContext(t.Context(), from.ID)
	require.NoError(err)
	assert.Zero(settings.MergedIntoSourceID)
	response = post("/api/v1/cli/account/merge", fmt.Sprintf(`{"from_source_id":%d,"into_source_id":%d}`, from.ID, into.ID))
	require.Equal(http.StatusBadRequest, response.Code, "dry_run must be explicit: %s", response.Body.String())
	settings, err = st.GetSourceSettingsContext(t.Context(), from.ID)
	require.NoError(err)
	assert.Zero(settings.MergedIntoSourceID)
	response = post("/api/v1/cli/account/merge", fmt.Sprintf(`{"from_source_id":%d,"into_source_id":%d,"dry_run":null}`, from.ID, into.ID))
	require.Equal(http.StatusBadRequest, response.Code, "null is not a merge decision: %s", response.Body.String())
	response = post("/api/v1/cli/account/merge", fmt.Sprintf(`{"from_source_id":%d,"into_source_id":%d,"dry_run":false}`, from.ID, into.ID))
	require.Equal(http.StatusOK, response.Code, response.Body.String())
	settings, err = st.GetSourceSettingsContext(t.Context(), from.ID)
	require.NoError(err)
	assert.Equal(into.ID, settings.MergedIntoSourceID)
}

func TestCLISourceMergeSchedulesCacheRebuildOnlyAfterNewCommit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		st := testutil.NewTestStore(t)
		from, err := st.GetOrCreateSource("beeper", "history-example")
		require.NoError(err)
		into, err := st.GetOrCreateSource("beeper", "live-example")
		require.NoError(err)
		wrapped := newStubIdentityRebuildStore(st, make(chan bool, 2))
		srv := NewServer(&config.Config{}, wrapped, nil, testLogger())
		defer func() {
			require.NoError(srv.Shutdown(t.Context()))
			synctest.Wait()
		}()

		post := func(body string) *httptest.ResponseRecorder {
			t.Helper()
			request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/cli/account/merge", strings.NewReader(body))
			request.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			srv.Router().ServeHTTP(response, request)
			return response
		}
		body := fmt.Sprintf(`{"from_source_id":%d,"into_source_id":%d`, from.ID, into.ID)

		response := post(body + `,"dry_run":true}`)
		require.Equal(http.StatusOK, response.Code, response.Body.String())
		synctest.Wait()
		assertNoPendingCacheBuild(t, wrapped)

		response = post(body + `,"dry_run":false}`)
		require.Equal(http.StatusOK, response.Code, response.Body.String())
		assert.False(requireCacheBuild(t, wrapped), "the cache builder rechecks drift and chooses the necessary rebuild mode")

		response = post(body + `,"dry_run":false}`)
		require.Equal(http.StatusOK, response.Code, response.Body.String())
		var retry store.SourceMergeResult
		require.NoError(json.Unmarshal(response.Body.Bytes(), &retry))
		assert.True(retry.AlreadyMerged)
		synctest.Wait()
		assertNoPendingCacheBuild(t, wrapped)
	})
}

func TestCLISourceMergeEndsAgentTokensItWouldWiden(t *testing.T) {
	require, assert := require.New(t), assert.New(t)
	st := testutil.NewTestStore(t)
	from, err := st.GetOrCreateSource("beeper", "history-example")
	require.NoError(err)
	into, err := st.GetOrCreateSource("beeper", "live-example")
	require.NoError(err)
	other, err := st.GetOrCreateSource("beeper", "other-example")
	require.NoError(err)
	srv := NewServer(&config.Config{Server: config.ServerConfig{APIKey: "owner", AgentAccess: true}}, &cliIdentityDiscoveryTestStore{cliIdentityDiscoveryStoreBackend: st, Store: st}, nil, testLogger())
	t.Cleanup(srv.agentGrants.Close)
	tokens := map[string]string{}
	for label, sources := range map[string][]*store.Source{"live": {into}, "both": {from, into}, "history": {from}, "other": {other}} {
		var refs []agentgrant.SourceRef
		for _, source := range sources {
			refs = append(refs, agentgrant.SourceRef{ID: source.ID, Type: source.SourceType, Identifier: source.Identifier})
		}
		_, secret, _, err := srv.agentGrants.Issue(label, []agentgrant.Permission{agentgrant.PermissionMessageRead}, refs, time.Time{})
		require.NoError(err)
		tokens[label] = secret
	}
	works := func(label string) bool {
		_, ok := srv.agentGrants.Lookup(tokens[label])
		return ok
	}
	merge := func(into int64, dryRun bool) (int, accountops.AccountMergeResult) {
		request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/cli/account/merge",
			strings.NewReader(fmt.Sprintf(`{"from_source_id":%d,"into_source_id":%d,"dry_run":%t}`, from.ID, into, dryRun)))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("X-Api-Key", "owner")
		response := httptest.NewRecorder()
		srv.Router().ServeHTTP(response, request)
		var result accountops.AccountMergeResult
		require.NoError(json.Unmarshal(response.Body.Bytes(), &result))
		return response.Code, result
	}

	code, preview := merge(into.ID, true)
	require.Equal(http.StatusOK, code)
	assert.Equal([]string{"live"}, preview.AgentTokensEnded)
	assert.True(works("live"), "a dry run ends nothing")

	code, result := merge(into.ID, false)
	require.Equal(http.StatusOK, code)
	assert.Equal([]string{"live"}, result.AgentTokensEnded)
	assert.False(works("live"))
	for _, label := range []string{"both", "history", "other"} {
		assert.True(works(label), label)
	}

	code, _ = merge(other.ID, false)
	require.Equal(http.StatusBadRequest, code, "the source is already merged elsewhere")
	assert.True(works("other"), "a failed merge must leave tokens as they were")
}
