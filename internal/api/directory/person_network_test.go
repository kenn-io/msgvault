package directory_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/api/apitest"
	"go.kenn.io/msgvault/internal/personnetwork"
	"go.kenn.io/msgvault/internal/store"
)

func TestPersonNetworkRouteReturnsProjection(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	srv, s := newPersonNetworkTestServer(t)
	root := apitest.MustPerson(t, s, "root@example.test", "Root")
	peer := apitest.MustPerson(t, s, "peer@example.test", "Peer")
	_, err := s.AddPersonRelationshipContext(t.Context(), store.PersonRelationshipInput{
		SourcePersonID: root.ID,
		TargetPersonID: peer.ID,
		TypeSlug:       "friend",
		Source:         store.ProvenanceUser,
		Actor:          "test",
	})
	require.NoError(err)

	got := organizationRequest(t, srv, http.MethodGet,
		fmt.Sprintf("/api/v1/people/%d/network?depth=1", root.ID), nil, "")
	require.Equal(http.StatusOK, got.Code)
	var body personnetwork.PersonNetwork
	require.NoError(json.NewDecoder(got.Body).Decode(&body))
	assert.Equal(t, root.ID, body.RootPersonID)
}

func newPersonNetworkTestServer(t *testing.T) (*api.Server, *store.Store) {
	t.Helper()
	return newOrganizationTestServerWithStore(t)
}

func TestPersonNetworkRouteRejectsInvalidDepth(t *testing.T) {
	t.Parallel()
	srv, s := newPersonNetworkTestServer(t)
	root := apitest.MustPerson(t, s, "root@example.test", "Root")

	got := organizationRequest(t, srv, http.MethodGet,
		fmt.Sprintf("/api/v1/people/%d/network?depth=4", root.ID), nil, "")
	assert.Equal(t, http.StatusBadRequest, got.Code)
	assert.Contains(t, got.Body.String(), "invalid_depth")
}

func TestPersonNetworkRouteReturnsNotFoundForMissingRoot(t *testing.T) {
	t.Parallel()
	srv, _ := newPersonNetworkTestServer(t)

	got := organizationRequest(t, srv, http.MethodGet, "/api/v1/people/999/network?depth=1", nil, "")
	assert.Equal(t, http.StatusNotFound, got.Code)
	assert.Contains(t, got.Body.String(), "person_profile_not_found")
}
