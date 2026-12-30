package carddavtest

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/carddavrecord"
	"go.kenn.io/msgvault/internal/store/carddavrepo"
	"go.kenn.io/msgvault/internal/testutil/carddavfixture"
)

func TestConflictOwnedCreateRetryUsesCapturedApprovalScope(t *testing.T) {
	for _, change := range []string{"none", "inference", "generation", "book", "body"} {
		t.Run(change, func(t *testing.T) {
			require := require.New(t)
			st, c := carddavfixture.ApprovedStandaloneConflict(t)
			_, err := st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE carddav_conflicts SET remote_tombstone=TRUE,remote_etag=NULL WHERE id=?`), c.ID)
			require.NoError(err)
			// Approve the current tombstone artifact explicitly before preparing create.
			plan := carddavfixture.ConflictApprovalPlan(t, st, c.ID)
			require.NoError(st.ApproveCardDAVConflictLocalContext(t.Context(), plan))
			c, err = carddavrepo.New(st.Core()).GetConflict(t.Context(), c.ID)
			require.NoError(err)
			pending, err := st.PrepareCardDAVConflictLocalContext(t.Context(), store.CardDAVConflictLocalPlan{ConflictID: c.ID, ExpectedMappingRevision: c.MappingRevision, RemoteTombstone: true, OutgoingSemanticHash: "approved"})
			require.NoError(err)
			switch change {
			case "inference":
				_, err = st.AppendPersonNoteContext(t.Context(), store.PersonNoteAppendInput{PersonID: pending.PersonID, Text: "Later", Source: store.ProvenanceExtraction})
			case "generation":
				_, err = st.DB().ExecContext(t.Context(), `UPDATE carddav_accounts SET connection_generation=connection_generation+1`)
			case "book":
				_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE carddav_address_books SET sync_revision=sync_revision+1 WHERE id=?`), pending.AddressBookID)
			case "body":
				pending.OutgoingBody = append(pending.OutgoingBody, '\n')
			}
			require.NoError(err)
			if change != "body" {
				pending, err = st.RefreshCardDAVConflictLocalIntentContext(t.Context(), *pending)
				require.NoError(err)
			}
			err = st.ValidateCardDAVConflictCreateRetryContext(t.Context(), *pending)
			switch change {
			case "none", "inference":
				require.NoError(err)
			case "generation", "book":
				require.ErrorIs(err, store.ErrCardDAVReviewStale)
			case "body":
				require.ErrorIs(err, carddavrecord.ErrStalePlan)
			}
		})
	}
}

func TestConflictOwnedReprepareRejectsOldCanonicalResult(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st, c := carddavfixture.StandaloneConflict(t, false)
	plan := store.CardDAVConflictLocalPlan{ConflictID: c.ID, ExpectedMappingRevision: c.MappingRevision, RemoteETag: c.RemoteETag, OutgoingSemanticHash: "same-body"}
	first, err := st.PrepareCardDAVConflictLocalContext(t.Context(), plan)
	require.NoError(err)
	require.NoError(st.RollbackCardDAVConflictLocalIntentContext(t.Context(), *first))
	second, err := st.PrepareCardDAVConflictLocalContext(t.Context(), plan)
	require.NoError(err)
	assert.Equal(first.OutgoingBody, second.OutgoingBody)
	assert.Greater(second.MutationRevision, first.MutationRevision)
	remote := carddavrecord.RemoteResource{Href: first.Href, RemoteUID: "standalone", RemoteETag: `"canonical"`, RemoteBody: first.OutgoingBody, SemanticHash: first.OutgoingSemanticHash}
	require.ErrorIs(st.CommitCardDAVConflictLocalIntentContext(t.Context(), store.CardDAVCanonicalMutation{Publication: *first, Remote: remote}), carddavrecord.ErrStalePlan)
	require.NoError(st.CommitCardDAVConflictLocalIntentContext(t.Context(), store.CardDAVCanonicalMutation{Publication: *second, Remote: remote}))
}

func TestConflictOwnedIntentProtectsConnectionChangeUntilRollback(t *testing.T) {
	require := require.New(t)
	st, c := carddavfixture.ApprovedStandaloneConflict(t)
	pending, err := st.PrepareCardDAVConflictLocalContext(t.Context(), store.CardDAVConflictLocalPlan{ConflictID: c.ID, ExpectedMappingRevision: c.MappingRevision, RemoteETag: c.RemoteETag, OutgoingSemanticHash: "approved"})
	require.NoError(err)
	account, err := carddavrepo.New(st.Core()).GetAccountByID(t.Context(), carddavrecord.DefaultAccountID)
	require.NoError(err)
	require.ErrorIs(carddavrepo.New(st.Core()).ValidateConnectionChange(t.Context(), account.BaseURL, account.Username, true, "default"), carddavrecord.ErrCredentialChangePending)
	require.NoError(st.RollbackCardDAVConflictLocalIntentContext(t.Context(), *pending))
	require.NoError(carddavrepo.New(st.Core()).ValidateConnectionChange(t.Context(), account.BaseURL, account.Username, true, "default"))
}

func TestConflictOwnedIntentRejectsPullBeforeAdvancingSyncToken(t *testing.T) {
	for _, tombstone := range []bool{false, true} {
		t.Run(fmt.Sprintf("tombstone_%t", tombstone), func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			st, c := carddavfixture.ApprovedStandaloneConflict(t)
			pending, err := st.PrepareCardDAVConflictLocalContext(t.Context(), store.CardDAVConflictLocalPlan{ConflictID: c.ID, ExpectedMappingRevision: c.MappingRevision, RemoteETag: c.RemoteETag, OutgoingSemanticHash: "approved"})
			require.NoError(err)
			source, err := st.LoadCardDAVConflictReviewSourceContext(t.Context(), c.ID)
			require.NoError(err)
			capture := carddavfixture.ConflictCapture(source.Resource)
			capture.LocalHash = source.Snapshot.Fingerprint
			capture.RemoteETag = `"newer"`
			capture.RemoteTombstone = tombstone
			plan := carddavrecord.SyncPlan{AddressBookID: source.Book.ID, ConnectionGeneration: source.ConnectionGeneration, SyncRevision: source.Book.SyncRevision, NextSyncToken: "newer-token"}
			if tombstone {
				capture.RemoteBody, capture.RemoteETag = nil, ""
				plan.RemovedHrefs = []string{capture.Href}
			} else {
				plan.Upserts = []carddavrecord.RemoteResource{{Href: capture.Href, RemoteUID: source.Resource.RemoteUID, RemoteETag: capture.RemoteETag, RemoteBody: capture.RemoteBody, SemanticHash: "newer"}}
			}
			plan.Conflicts = []carddavrecord.ConflictCapture{capture}
			_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), plan)
			require.ErrorIs(err, carddavrecord.ErrPublicationPending)
			books, err := carddavrepo.New(st.Core()).ListAddressBooks(t.Context(), carddavrecord.AllAccounts)
			require.NoError(err)
			assert.Equal(source.Book.SyncToken, books[0].SyncToken)
			assert.Equal(source.Book.SyncRevision, books[0].SyncRevision)
			// After recovery releases the intent, the same delta is still usable.
			require.NoError(st.RollbackCardDAVConflictLocalIntentContext(t.Context(), *pending))
			plan.Conflicts[0].ExpectedMappingRevision = pending.PreviousMappingRevision
			_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), plan)
			require.NoError(err)
			updated, err := carddavrepo.New(st.Core()).GetConflict(t.Context(), c.ID)
			require.NoError(err)
			assert.Equal(capture.RemoteBody, updated.RemoteBody)
			assert.Equal(tombstone, updated.RemoteTombstone)
			assert.Equal(capture.RemoteETag, updated.RemoteETag)
		})
	}
}
