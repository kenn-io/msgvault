package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/agentgrant"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

// lostMergeAnswer merges the accounts and then reports a lost connection.
type lostMergeAnswer struct{ *cliIdentityDiscoveryTestStore }

func (s *lostMergeAnswer) MergeSourcesContext(ctx context.Context, req store.MergeSourcesRequest) (store.SourceMergeResult, error) {
	result, err := s.Store.MergeSourcesContext(ctx, req)
	if err != nil || req.DryRun {
		return result, err
	}
	return store.SourceMergeResult{}, errors.New("synthetic connection loss")
}

func TestUncertainMergeNamesTheTokensThatEnded(t *testing.T) {
	st := testutil.NewTestStore(t)
	from, err := st.GetOrCreateSource("beeper", "history-example")
	require.NoError(t, err)
	into, err := st.GetOrCreateSource("beeper", "live-example")
	require.NoError(t, err)
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIKey: "owner", AgentAccess: true}}, Logger: testLogger(),
		Store: &lostMergeAnswer{&cliIdentityDiscoveryTestStore{cliIdentityDiscoveryStoreBackend: st, Store: st}},
	})
	t.Cleanup(srv.agentGrants.Close)
	_, token, _, err := srv.agentGrants.Issue("calendar helper", []agentgrant.Permission{agentgrant.PermissionMessageRead},
		[]agentgrant.SourceRef{{ID: into.ID, Type: into.SourceType, Identifier: into.Identifier}}, time.Time{})
	require.NoError(t, err)
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/cli/account/merge", strings.NewReader(
		fmt.Sprintf(`{"from_source_id":%d,"into_source_id":%d,"dry_run":false}`, from.ID, into.ID)))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Api-Key", "owner")
	response := httptest.NewRecorder()
	srv.Router().ServeHTTP(response, request)
	assert.Equal(t, http.StatusInternalServerError, response.Code)
	assert.Contains(t, response.Body.String(), "it may be in the archive")
	assert.Contains(t, response.Body.String(), "calendar helper")
	assert.NotContains(t, response.Body.String(), "synthetic connection loss")
	assert.NotContains(t, response.Body.String(), token)
	assert.Empty(t, srv.agentGrants.List())
}
