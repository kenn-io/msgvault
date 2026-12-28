package store_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

// A snapshot's employment set doubles as the projection's retention set, so a
// page-sized read would delete the mapped properties of every employment past
// the first page.
func TestPersonVCardSnapshotRetainsEmploymentsBeyondOnePage(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	ctx := t.Context()
	person := storetest.CreateEnvelopePerson(t, st, "alice@example.com")
	organization, err := st.CreateOrganizationContext(ctx, store.OrganizationInput{
		Name: "Example Org", Kind: store.OrganizationKindCompany,
	})
	require.NoError(err)
	const pageSize = 2
	st.SetEmploymentPageSizeForTest(pageSize)
	const total = pageSize + 1
	created := make([]store.Employment, 0, total)
	for i := range total {
		employment, addErr := st.AddEmploymentContext(ctx, store.EmploymentInput{
			PersonID: person.ID, OrganizationID: organization.ID,
			Title:  new(fmt.Sprintf("Engineer %03d", i)),
			Source: store.ProvenanceUser,
		})
		require.NoError(addErr)
		created = append(created, *employment)
	}

	snapshot, err := st.LoadPersonVCardSnapshotContext(ctx, person.ID)
	require.NoError(err)
	assert.Len(snapshot.Employments, total)
	loaded := make(map[int64]store.PersonVCardEmployment, len(snapshot.Employments))
	for _, entry := range snapshot.Employments {
		loaded[entry.Employment.ID] = entry
	}
	for _, employment := range created {
		entry, present := loaded[employment.ID]
		if !assert.True(present, "employment %d missing from snapshot", employment.ID) {
			continue
		}
		assert.Equal(employment.Title, entry.Employment.Title)
		assert.Equal(organization.ID, entry.Organization.Organization.ID)
	}

	// The paged listing keeps its bounds; only the snapshot reads past them.
	firstPage, err := st.ListEmploymentsContext(
		ctx, store.EmploymentFilter{PersonID: person.ID},
	)
	require.NoError(err)
	assert.Len(firstPage, pageSize)
	secondPage, err := st.ListEmploymentsContext(ctx, store.EmploymentFilter{
		PersonID: person.ID, Limit: 10, Offset: pageSize,
	})
	require.NoError(err)
	require.Len(secondPage, total-pageSize)

	// The last row sorts past the first page: every other employment shares its
	// ordering keys, so the listing falls back to ascending id.
	beyondPage := created[total-1]
	assert.Equal(beyondPage.ID, secondPage[0].ID)
	_, err = st.UpdateEmploymentContext(
		ctx, beyondPage.ID, beyondPage.Revision, store.EmploymentInput{
			PersonID: person.ID, OrganizationID: organization.ID,
			Title: new("Staff Engineer"), Source: store.ProvenanceUser,
		},
	)
	require.NoError(err)
	changed, err := st.LoadPersonVCardSnapshotContext(ctx, person.ID)
	require.NoError(err)
	assert.NotEqual(snapshot.Fingerprint, changed.Fingerprint)
}
