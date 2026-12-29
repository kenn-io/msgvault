package directory_test

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api/apitest"
	"go.kenn.io/msgvault/internal/api/directory"
	"go.kenn.io/msgvault/internal/store"
)

func TestPersonDiscoveryHTTPDirectoryForwardsOrganizationID(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	srv, st := newOrganizationTestServerWithStore(t)
	apitest.MustDirectoryPerson(t, st, "Alex Example", "outsider@example.test", "colleague", "Other Cooperative", true)
	organization, err := st.CreateOrganizationContext(t.Context(), store.OrganizationInput{Name: "Example Cooperative", Kind: store.OrganizationKindCompany})
	require.NoError(err)
	member := apitest.MustDirectoryPerson(t, st, "Member Example", "member@example.test", "colleague", "Independent Cooperative", true)
	_, err = st.AddEmploymentContext(t.Context(), store.EmploymentInput{PersonID: member.ID, OrganizationID: organization.ID, Source: store.ProvenanceUser})
	require.NoError(err)
	response := organizationRequest(t, srv, http.MethodGet, fmt.Sprintf("%s/directory?organization_id=%d", directory.PeoplePath, organization.ID), nil, "")
	require.Equal(http.StatusOK, response.Code, response.Body.String())
	assertDirectoryPeopleResponseIDs(t, response, member.ID)
	for _, scope := range []string{"-1", "bad"} {
		invalid := organizationRequest(t, srv, http.MethodGet, directory.PeoplePath+"/directory?organization_id="+scope, nil, "")
		assert.Equal(http.StatusBadRequest, invalid.Code)
	}
}
