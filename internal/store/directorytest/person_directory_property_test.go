//go:build (linux && !android && (amd64 || arm64)) || (darwin && !ios && arm64) || (windows && (amd64 || arm64))

package directorytest

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"hegel.dev/go/hegel"

	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

// On a stable fixture, every generated pagination schedule must enumerate the
// exact eligible set once, including duplicate names and multiple current roles.
func TestDirectoryOrganizationScopePaginationProperty(t *testing.T) {
	must := require.New(t)

	st := testutil.NewTestStore(t)
	org := storetest.MustOrganization(t, st, "Property Company")
	var want []int64
	for i := range 9 {
		person := storetest.CreateDirectoryPerson(t, st, "Same Name", fmt.Sprintf("property-%d@example.invalid", i), "friend", "active", "Independent Company")
		if i%3 != 0 {
			want = append(want, person.ID)
			for role := range 2 {
				_, err := st.AddEmploymentContext(t.Context(), store.EmploymentInput{PersonID: person.ID, OrganizationID: org.ID, Title: new(fmt.Sprintf("Role %d", role)), Source: store.ProvenanceUser})
				must.NoError(err)
			}
		}
	}
	hegel.Test(t, func(ht *hegel.T) {
		check := assert.New(ht)
		must := require.New(ht)

		sort := hegel.Draw(ht, hegel.SampledFrom([]string{
			store.DirectoryPeopleSortName,
			store.DirectoryPeopleSortLastContactAsc,
			store.DirectoryPeopleSortLastContactDesc,
		}))
		query := store.DirectoryPeopleQuery{OrganizationID: org.ID, Sort: sort}
		var got []int64
		for pages := 0; ; pages++ {
			must.Less(pages, len(want)+1, "pagination must terminate")
			query.Limit = hegel.Draw(ht, hegel.Integers(1, store.MaxDirectoryPeopleLimit))
			if hegel.Draw(ht, hegel.Booleans()) {
				query.Limit = hegel.Draw(ht, hegel.Integers(1, len(want)))
			}
			page, err := st.DirectoryPeoplePageContext(t.Context(), query)
			must.NoError(err)
			got = append(got, storetest.DirectoryPersonIDs(page.People)...)
			query.Cursor = page.NextCursor
			if query.Cursor == "" {
				break
			}
		}
		check.ElementsMatch(want, got)
	})
}
