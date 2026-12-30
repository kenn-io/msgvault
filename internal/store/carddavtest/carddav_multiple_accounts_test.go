package carddavtest

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/carddavrecord"
	"go.kenn.io/msgvault/internal/store/carddavrepo"
	"go.kenn.io/msgvault/internal/testutil/carddavfixture"
)

func TestCardDAVMultipleAccountDiscoveryAndFences(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			assertions := assert.New(t)
			require := require.New(t)

			st := carddavfixture.MultiBackendStore(t, backend)
			input := carddavfixture.ConcurrentInput("personal@example.com", "shared")
			input.Books[0].CanCreate = new(true)
			personal, personalBooks, err := st.ReplaceCardDAVDiscoveryContext(t.Context(), input)
			require.NoError(err)
			input.ConnectionName, input.Username = "work", "work@example.com"
			work, workBooks, err := st.ReplaceCardDAVDiscoveryContext(t.Context(), input)
			require.NoError(err)
			assertions.Equal(int64(1), personal.ID)
			assertions.Greater(work.ID, int64(1))
			assertions.NotEqual(personalBooks[0].ID, workBooks[0].ID)
			assertions.Equal(personalBooks[0].CanonicalURL, workBooks[0].CanonicalURL)
			assertions.True(personalBooks[0].IsWriteTarget)
			assertions.False(workBooks[0].IsWriteTarget)
			assertions.True(workBooks[0].IsLookupSource)
			owner, err := carddavrepo.New(st.Core()).GetAccountForBook(t.Context(), workBooks[0].ID)
			require.NoError(err)
			assertions.Equal(work, owner)
			accounts, err := carddavrepo.New(st.Core()).ListAccounts(t.Context())
			require.NoError(err)
			assertions.Len(accounts, 2)
			plan := carddavrecord.SyncPlan{AddressBookID: workBooks[0].ID,
				ConnectionGeneration: work.ConnectionGeneration, SyncRevision: workBooks[0].SyncRevision,
				Upserts: []carddavrecord.RemoteResource{carddavfixture.RemoteResource(workBooks[0].CanonicalURL+"person.vcf", "work-person", "Work Example", "work-person@example.com", `"one"`)}}
			// Changing another connection's fence must not invalidate this plan.
			defaultInput := carddavfixture.ConcurrentInput("personal@example.com", "shared")
			defaultInput.Books[0].CanCreate, defaultInput.CredentialsChanged = new(true), true
			_, _, err = st.ReplaceCardDAVDiscoveryContext(t.Context(), defaultInput)
			require.NoError(err)
			_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), plan)
			require.NoError(err)
			books, err := carddavrepo.New(st.Core()).ListAddressBooks(t.Context(), work.ID)
			require.NoError(err)
			require.Len(books, 2)
			plan.SyncRevision = books[0].SyncRevision
			input.CredentialsChanged = true
			next, _, err := st.ReplaceCardDAVDiscoveryContext(t.Context(), input)
			require.NoError(err)
			assertions.Equal(work.ConnectionGeneration+1, next.ConnectionGeneration)
			_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), plan)
			require.ErrorIs(err, carddavrecord.ErrStalePlan)
			defaultAccount, err := carddavrepo.New(st.Core()).GetAccountByID(t.Context(), carddavrecord.DefaultAccountID)
			require.NoError(err)
			assertions.Equal("personal@example.com", defaultAccount.Username)
		})
	}
}

func TestCardDAVMultipleAccountOwnershipBlockers(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			assertions := assert.New(t)
			require := require.New(t)

			st := carddavfixture.MultiBackendStore(t, backend)
			input := carddavfixture.ConcurrentInput("personal@example.com", "shared")
			input.Books[0].CanCreate = new(true)
			account, books, err := st.ReplaceCardDAVDiscoveryContext(t.Context(), input)
			require.NoError(err)
			resource := carddavfixture.RemoteResource(books[0].CanonicalURL+"person.vcf", "personal-person", "Personal Example", "personal-person@example.com", `"one"`)
			_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{AddressBookID: books[0].ID,
				ConnectionGeneration: account.ConnectionGeneration, SyncRevision: books[0].SyncRevision,
				Upserts: []carddavrecord.RemoteResource{resource}})
			require.NoError(err)
			mapping, err := carddavrepo.New(st.Core()).GetResource(t.Context(), books[0].ID, resource.Href)
			require.NoError(err)
			require.NotNil(mapping.PersonID)
			snapshot, err := st.LoadPersonVCardSnapshotContext(t.Context(), *mapping.PersonID)
			require.NoError(err)
			_, err = st.PrepareCardDAVPublicationContext(t.Context(), store.CardDAVPublicationPlan{
				PersonID: *mapping.PersonID, Desired: true, AddressBookID: books[0].ID, Href: resource.Href,
				OutgoingBody: resource.RemoteBody, OutgoingSemanticHash: "changed", LocalHash: snapshot.Fingerprint})
			require.NoError(err)
			input.ConnectionName, input.Username = "work", "work@example.com"
			work, workBooks, err := st.ReplaceCardDAVDiscoveryContext(t.Context(), input)
			require.NoError(err)
			input.CredentialsChanged = true
			_, _, err = st.ReplaceCardDAVDiscoveryContext(t.Context(), input)
			require.NoError(err, "pending default writes do not block changing work credentials")
			err = st.SetCardDAVBookRolesContext(t.Context(), workBooks[0].ID, store.CardDAVBookRoles{
				IsWriteTarget: true, IsSubscribed: true, IsLookupSource: true}, nil)
			require.ErrorIs(err, store.ErrCardDAVRoleChangePending, "global target switch must protect the prior account")
			ids, err := carddavrepo.New(st.Core()).ListPublicationPersonIDs(t.Context(), work.ID)
			require.NoError(err)
			assertions.Empty(ids)
		})
	}
}

func TestCardDAVMultipleAccountUnboundIntentRouting(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			assertions := assert.New(t)
			require := require.New(t)

			st := carddavfixture.MultiBackendStore(t, backend)
			input := carddavfixture.ConcurrentInput("personal@example.com", "shared")
			input.Books[0].CanCreate = new(true)
			_, _, err := st.ReplaceCardDAVDiscoveryContext(t.Context(), input)
			require.NoError(err)
			input.ConnectionName, input.Username = "work", "work@example.com"
			work, _, err := st.ReplaceCardDAVDiscoveryContext(t.Context(), input)
			require.NoError(err)
			var desiredID, abandonedID int64
			for _, entry := range []struct {
				uid     string
				desired bool
				id      *int64
			}{
				{"example-desired", true, &desiredID}, {"example-abandoned", false, &abandonedID},
			} {
				require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`INSERT INTO persons (vcard_uid) VALUES (?) RETURNING id`), entry.uid).Scan(entry.id))
				_, err := st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO carddav_publications (person_id, desired) VALUES (?, ?)`), *entry.id, entry.desired)
				require.NoError(err)
			}
			personalIDs, err := carddavrepo.New(st.Core()).ListPublicationPersonIDs(t.Context(), carddavrecord.DefaultAccountID)
			require.NoError(err)
			assertions.ElementsMatch([]int64{desiredID, abandonedID}, personalIDs)
			workIDs, err := carddavrepo.New(st.Core()).ListPublicationPersonIDs(t.Context(), work.ID)
			require.NoError(err)
			assertions.Empty(workIDs, "an account without the global write target must not reconcile unbound publication intents")
		})
	}
}
