package carddavtest

import (
	"bytes"
	"context"
	"fmt"
	"testing"
	"time"

	"go.kenn.io/msgvault/internal/store/carddavrecord"
	"go.kenn.io/msgvault/internal/store/carddavrepo"
	"go.kenn.io/msgvault/internal/testutil/storetest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/carddavfixture"
)

func TestCardDAVOversizedConflictDoesNotAdvanceMapping(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st, _, _, mapping := carddavfixture.SeededConflictMapping(t)
	capture := carddavfixture.ConflictCapture(mapping)
	capture.LocalBody = bytes.Repeat([]byte("x"), carddavrecord.MaxConflictSnapshotBytes)
	capture.RemoteBody = []byte("y")

	_, err := st.RecordCardDAVConflictContext(t.Context(), capture)
	require.ErrorIs(err, carddavrecord.ErrConflictTooLarge)

	after, err := carddavrepo.New(st.Core()).GetResource(t.Context(), mapping.AddressBookID, mapping.Href)
	require.NoError(err)
	assert.Equal(mapping.MappingRevision, after.MappingRevision)
	conflicts, err := carddavrepo.New(st.Core()).ListConflicts(t.Context(), true, carddavrecord.AllAccounts)
	require.NoError(err)
	assert.Empty(conflicts)
}

func TestCardDAVConflictRefreshKeepsOneUnresolvedRowPerMapping(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st, _, _, mapping := carddavfixture.SeededConflictMapping(t)
	first, err := st.RecordCardDAVConflictContext(t.Context(), carddavfixture.ConflictCapture(mapping))
	require.NoError(err)

	refreshedCapture := carddavfixture.ConflictCapture(mapping)
	refreshedCapture.ExpectedMappingRevision = first.MappingRevision
	refreshedCapture.RemoteETag = `"three"`
	refreshedCapture.RemoteBody = []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:remote-alice\r\nFN:Latest Remote\r\nEND:VCARD\r\n")
	second, err := st.RecordCardDAVConflictContext(t.Context(), refreshedCapture)
	require.NoError(err)

	assert.Equal(first.ID, second.ID)
	assert.Equal(first.MappingRevision+1, second.MappingRevision)
	assert.Equal(refreshedCapture.RemoteETag, second.RemoteETag)
	assert.Equal(refreshedCapture.RemoteBody, second.RemoteBody)
	conflicts, err := carddavrepo.New(st.Core()).ListConflicts(t.Context(), true, carddavrecord.AllAccounts)
	require.NoError(err)
	require.Len(conflicts, 1)
}

func TestCardDAVKeepRemoteResolutionRefusesReplacedConflictRevision(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st, _, _, mapping := carddavfixture.SeededConflictMapping(t)
	person, err := st.GetPersonContext(t.Context(), *mapping.PersonID)
	require.NoError(err)
	_, err = st.UpdatePersonDisplayNameContext(t.Context(), person.ID, person.Revision, nil)
	require.NoError(err)
	snapshot, err := st.LoadPersonVCardSnapshotContext(t.Context(), person.ID)
	require.NoError(err)
	capture := carddavfixture.ConflictCapture(mapping)
	capture.LocalHash = snapshot.Fingerprint
	approved, err := st.RecordCardDAVConflictContext(t.Context(), capture)
	require.NoError(err)
	// A later sync replaces the remote side under the same conflict ID.
	capture.ExpectedMappingRevision = approved.MappingRevision
	capture.RemoteETag = `"three"`
	capture.RemoteBody = []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:remote-alice\r\nFN:Latest Remote\r\nEND:VCARD\r\n")
	current, err := st.RecordCardDAVConflictContext(t.Context(), capture)
	require.NoError(err)
	require.Equal(approved.ID, current.ID)
	require.NotEqual(approved.ReviewRevision, current.ReviewRevision)
	resolution := store.CardDAVConflictRemoteResolution{
		ConflictID: current.ID, ExpectedMappingRevision: current.MappingRevision,
		ExpectedReviewRevision: &approved.ReviewRevision,
		Remote:                 carddavfixture.RetainedRemote(mapping.Href, capture.RemoteETag, capture.RemoteBody),
	}

	_, err = st.ResolveCardDAVConflictRemoteContext(t.Context(), resolution)
	require.ErrorIs(err, carddavrecord.ErrConflictStale)
	unresolved, err := carddavrepo.New(st.Core()).GetConflict(t.Context(), current.ID)
	require.NoError(err)
	assert.Equal(carddavrecord.ConflictUnresolved, unresolved.Status)

	resolution.ExpectedReviewRevision = &current.ReviewRevision
	resolved, err := st.ResolveCardDAVConflictRemoteContext(t.Context(), resolution)
	require.NoError(err)
	assert.Equal(carddavrecord.ConflictResolved, resolved.Status)
}

func TestCardDAVKeepLocalResolutionRefusesReplacedConflictRevision(t *testing.T) {
	require := require.New(t)

	st, _, _, mapping := carddavfixture.SeededConflictMapping(t)
	person, err := st.GetPersonContext(t.Context(), *mapping.PersonID)
	require.NoError(err)
	snapshot, err := st.LoadPersonVCardSnapshotContext(t.Context(), person.ID)
	require.NoError(err)
	capture := carddavfixture.ConflictCapture(mapping)
	capture.LocalHash = snapshot.Fingerprint
	approved, err := st.RecordCardDAVConflictContext(t.Context(), capture)
	require.NoError(err)
	capture.ExpectedMappingRevision = approved.MappingRevision
	capture.RemoteETag = `"three"`
	capture.RemoteBody = []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:remote-alice\r\nFN:Latest Remote\r\nEND:VCARD\r\n")
	current, err := st.RecordCardDAVConflictContext(t.Context(), capture)
	require.NoError(err)
	require.Equal(approved.ID, current.ID)
	require.NotEqual(approved.ReviewRevision, current.ReviewRevision)

	plan := store.CardDAVConflictLocalPlan{
		ConflictID:              current.ID,
		ExpectedMappingRevision: current.MappingRevision,
		ExpectedReviewRevision:  &approved.ReviewRevision,
		RemoteETag:              capture.RemoteETag,
		OutgoingSemanticHash:    "local-hash",
	}
	_, err = st.PrepareCardDAVConflictLocalContext(t.Context(), plan)
	require.ErrorIs(err, carddavrecord.ErrConflictStale)

	plan.ExpectedReviewRevision = &current.ReviewRevision
	prepared, err := st.PrepareCardDAVConflictLocalContext(t.Context(), plan)
	require.NoError(err)

	pendingConflict, err := carddavrepo.New(st.Core()).GetConflict(t.Context(), current.ID)
	require.NoError(err)
	require.NotEqual(current.ReviewRevision, pendingConflict.ReviewRevision)

	stalePending := *prepared
	stalePending.ExpectedConflictReviewRevision = &current.ReviewRevision
	_, err = st.RefreshCardDAVConflictLocalIntentContext(t.Context(), stalePending)
	require.ErrorIs(err, carddavrecord.ErrConflictStale)

	currentPending := *prepared
	currentPending.ExpectedConflictReviewRevision = &pendingConflict.ReviewRevision
	refreshed, err := st.RefreshCardDAVConflictLocalIntentContext(t.Context(), currentPending)
	require.NoError(err)
	assert.Equal(t, current.ID, refreshed.ResolutionConflictID)
}

func TestCardDAVKeepRemoteResolutionAppliesRetainedSnapshotAndAuditsChoice(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st, _, _, mapping := carddavfixture.SeededConflictMapping(t)
	person, err := st.GetPersonContext(t.Context(), *mapping.PersonID)
	require.NoError(err)
	_, err = st.UpdatePersonDisplayNameContext(t.Context(), person.ID, person.Revision, nil)
	require.NoError(err)
	snapshot, err := st.LoadPersonVCardSnapshotContext(t.Context(), person.ID)
	require.NoError(err)
	capture := carddavfixture.ConflictCapture(mapping)
	capture.LocalHash = snapshot.Fingerprint
	conflict, err := st.RecordCardDAVConflictContext(t.Context(), capture)
	require.NoError(err)
	retained := carddavfixture.RetainedRemote(mapping.Href, capture.RemoteETag, capture.RemoteBody)

	resolved, err := st.ResolveCardDAVConflictRemoteContext(t.Context(), store.CardDAVConflictRemoteResolution{
		ConflictID: conflict.ID, ExpectedMappingRevision: conflict.MappingRevision,
		Remote: retained,
	})
	require.NoError(err)
	assert.Equal(carddavrecord.ConflictResolved, resolved.Status)
	assert.Equal(carddavrecord.ResolutionKeepRemote, resolved.Resolution)
	assert.NotNil(resolved.ResolvedAt)

	after, err := carddavrepo.New(st.Core()).GetResource(t.Context(), mapping.AddressBookID, mapping.Href)
	require.NoError(err)
	assert.Equal(capture.RemoteBody, after.RemoteBody)
	assert.Equal(capture.RemoteETag, after.RemoteETag)
	require.NotNil(after.PersonID)
	assert.True(after.OwnsDisplayName)
	person, err = st.GetPersonContext(t.Context(), *after.PersonID)
	require.NoError(err)
	assert.Equal(new("Remote"), person.DisplayName)
	snapshot, err = st.LoadPersonVCardSnapshotContext(t.Context(), *after.PersonID)
	require.NoError(err)
	assert.Equal(snapshot.Fingerprint, after.LocalHash)
}

func TestCardDAVKeepLocalUsesCapableSubscribedSourceBook(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st, _, book, mapping := carddavfixture.SeededConflictMapping(t)
	capture := carddavfixture.ConflictCapture(mapping)
	conflict, err := st.RecordCardDAVConflictContext(t.Context(), capture)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE carddav_address_books SET
		is_write_target = FALSE, is_subscribed = TRUE, can_update = FALSE WHERE id = ?`), book.ID)
	require.NoError(err)

	plan := store.CardDAVConflictLocalPlan{
		ConflictID: conflict.ID, ExpectedMappingRevision: conflict.MappingRevision,
		RemoteETag: conflict.RemoteETag, OutgoingSemanticHash: "local-semantic",
	}
	_, err = st.PrepareCardDAVConflictLocalContext(t.Context(), plan)
	require.ErrorIs(err, carddavrecord.ErrNoWriteTarget)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE carddav_address_books SET can_update = TRUE WHERE id = ?`), book.ID)
	require.NoError(err)

	prepared, err := st.PrepareCardDAVConflictLocalContext(t.Context(), plan)
	require.NoError(err)
	require.NotNil(prepared)
	assert.Equal(book.ID, prepared.AddressBookID)
	assert.Equal(mapping.Href, prepared.Href)
	assert.Equal(carddavrecord.MutationUpdate, prepared.PendingOperation)
}

func prepareCardDAVKeepLocalCreate(t *testing.T) (
	*store.Store, carddavrecord.Account, carddavrecord.AddressBook,
	*carddavrecord.Resource, *carddavrecord.Conflict, *carddavrecord.Publication,
) {
	t.Helper()
	require := require.New(t)
	st, account, book, mapping := carddavfixture.SeededConflictMapping(t)
	personID := *mapping.PersonID
	snapshot, err := st.LoadPersonVCardSnapshotContext(t.Context(), personID)
	require.NoError(err)
	_, err = st.PrepareCardDAVPublicationContext(t.Context(), store.CardDAVPublicationPlan{
		PersonID: personID, Desired: true, AddressBookID: book.ID, Href: mapping.Href,
		OutgoingBody: mapping.RemoteBody, OutgoingSemanticHash: mapping.RemoteSemanticHash,
		LocalHash: snapshot.Fingerprint,
	})
	require.NoError(err)

	mapping, err = carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, mapping.Href)
	require.NoError(err)
	capture := carddavfixture.ConflictCapture(mapping)
	capture.LocalHash = snapshot.Fingerprint
	capture.LocalBody = mapping.RemoteBody
	capture.RemoteETag, capture.RemoteBody, capture.RemoteTombstone = "", nil, true
	conflict, err := st.RecordCardDAVConflictContext(t.Context(), capture)
	require.NoError(err)
	pending, err := st.PrepareCardDAVConflictLocalContext(t.Context(), store.CardDAVConflictLocalPlan{
		ConflictID: conflict.ID, ExpectedMappingRevision: conflict.MappingRevision,
		RemoteTombstone: true, OutgoingSemanticHash: "keep-local-recreation",
	})
	require.NoError(err)
	return st, account, book, mapping, conflict, pending
}

func TestCardDAVKeepLocalCreateRollbackRestoresMappingFence(t *testing.T) {
	for _, mode := range []string{"rejected", "oversized", "repeated oversized after recovery", "rollback after recovery"} {
		t.Run(mode, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			st, _, book, mapping, conflict, pending := prepareCardDAVKeepLocalCreate(t)
			personID := *mapping.PersonID
			require.Equal(carddavrecord.MutationCreate, pending.PendingOperation)
			require.Positive(pending.PreviousMappingRevision)
			assert.Equal(pending.PreviousMappingRevision+1, pending.MappingRevision)

			switch mode {
			case "rejected":
				require.NoError(st.RollbackCardDAVPublicationContext(t.Context(), pending))
			default:
				recordOversized := func(pending *carddavrecord.Publication, retaining bool, etag string) {
					t.Helper()
					current, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, mapping.Href)
					require.NoError(err)
					capture := carddavfixture.ConflictCapture(current)
					capture.LocalHash = pending.LocalHash
					capture.RemoteETag = etag
					capture.RemoteBody = bytes.Repeat([]byte("x"), carddavrecord.MaxConflictSnapshotBytes+1)
					if retaining {
						_, err = st.RecordCardDAVPublicationConflictRetainingIntentContext(t.Context(), *pending, capture)
					} else {
						_, err = st.RecordCardDAVPublicationConflictContext(t.Context(), *pending, capture)
					}
					require.ErrorIs(err, carddavrecord.ErrConflictTooLarge)
				}
				retaining := mode != "oversized"
				recordOversized(pending, retaining, `"oversized-one"`)
				if retaining {
					recovered, err := st.PrepareCardDAVConflictLocalContext(t.Context(), store.CardDAVConflictLocalPlan{
						ConflictID: conflict.ID, ExpectedMappingRevision: conflict.MappingRevision,
						RemoteTombstone: true, OutgoingSemanticHash: "keep-local-recreation",
					})
					require.NoError(err)
					require.True(recovered.RecoveryOnly)
					require.Equal(conflict.ID, recovered.ResolutionConflictID)
					if mode == "rollback after recovery" {
						require.NoError(st.RollbackCardDAVPublicationContext(t.Context(), recovered))
					} else {
						recordOversized(recovered, true, `"oversized-two"`)
					}
				}
			}

			after, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, mapping.Href)
			require.NoError(err)
			assert.Equal(pending.PreviousMappingRevision, after.MappingRevision)
			assert.Equal(carddavrecord.MappingMapped, after.MappingStatus)
			require.NotNil(after.PersonID)
			assert.Equal(personID, *after.PersonID)
			publication, err := carddavrepo.New(st.Core()).GetPublication(t.Context(), personID)
			require.NoError(err)
			assert.True(publication.Desired)
			if mode == "repeated oversized after recovery" {
				assert.Equal(carddavrecord.MutationCreate, publication.PendingOperation)
				assert.Equal(pending.PreviousMappingRevision, publication.MappingRevision)
				assert.Equal(pending.PreviousMappingRevision, publication.PreviousMappingRevision)
			} else {
				assert.Empty(publication.PendingOperation)
			}
			remaining, err := carddavrepo.New(st.Core()).GetConflict(t.Context(), conflict.ID)
			require.NoError(err)
			assert.Equal(carddavrecord.ConflictUnresolved, remaining.Status)
			assert.Equal(after.MappingRevision, remaining.MappingRevision)
			if mode == "repeated oversized after recovery" || mode == "rollback after recovery" {
				var envelopes int
				require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM vcard_resource_envelopes
					WHERE source_ref = ? AND source_resource_uid = ?`), fmt.Sprintf("carddav:%d", book.ID), mapping.Href).Scan(&envelopes))
				assert.Equal(1, envelopes)
			}
		})
	}
}

func TestCardDAVKeepRemoteAndPullUseCanonicalPostgresLockOrder(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st, account, book, mapping := carddavfixture.SeededConflictMapping(t)
	if !st.IsPostgreSQL() {
		t.Skip("PostgreSQL row locks are required for the CardDAV resolution/pull deadlock regression")
	}
	firstCapture := carddavfixture.ConflictCapture(mapping)
	conflict, err := st.RecordCardDAVConflictContext(t.Context(), firstCapture)
	require.NoError(err)
	retained := carddavfixture.RetainedRemote(mapping.Href, firstCapture.RemoteETag, firstCapture.RemoteBody)
	current, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, mapping.Href)
	require.NoError(err)
	latestRemote := carddavfixture.RemoteResource(mapping.Href, "remote-alice", "Latest Remote", "latest@example.test", `"latest"`)
	latestRemote.SemanticHash = "latest-semantic"
	latestCapture := carddavfixture.ConflictCapture(current)
	latestCapture.RemoteETag = latestRemote.RemoteETag
	latestCapture.RemoteBody = latestRemote.RemoteBody
	books, err := carddavrepo.New(st.Core()).ListAddressBooks(t.Context(), carddavrecord.AllAccounts)
	require.NoError(err)
	require.Len(books, 1)

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	blocker, err := st.DB().BeginTx(ctx, nil)
	require.NoError(err)
	t.Cleanup(func() { _ = blocker.Rollback() })
	var lockedBookID int64
	require.NoError(blocker.QueryRowContext(ctx,
		`SELECT id FROM carddav_address_books WHERE id = $1 FOR UPDATE`, book.ID).Scan(&lockedBookID))
	waitingBefore := storetest.PostgreSQLWaitingLockCount(t, st)

	pullDone := make(chan error, 1)
	go func() {
		_, pullErr := st.ApplyCardDAVSyncPlanContext(ctx, carddavrecord.SyncPlan{
			AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
			SyncRevision: books[0].SyncRevision, NextSyncToken: "latest-token",
			Upserts:   []carddavrecord.RemoteResource{latestRemote},
			Conflicts: []carddavrecord.ConflictCapture{latestCapture},
		})
		pullDone <- pullErr
	}()
	require.Eventually(func() bool {
		return storetest.PostgreSQLWaitingLockCount(t, st) >= waitingBefore+1
	}, 5*time.Second, 10*time.Millisecond, "pull did not wait on the held book lock")

	resolveDone := make(chan error, 1)
	go func() {
		_, resolveErr := st.ResolveCardDAVConflictRemoteContext(ctx, store.CardDAVConflictRemoteResolution{
			ConflictID: conflict.ID, ExpectedMappingRevision: conflict.MappingRevision,
			Remote: retained,
		})
		resolveDone <- resolveErr
	}()
	require.Eventually(func() bool {
		return storetest.PostgreSQLWaitingLockCount(t, st) >= waitingBefore+2
	}, 5*time.Second, 10*time.Millisecond, "resolution did not wait behind the pull book lock")
	require.NoError(blocker.Commit())

	select {
	case pullErr := <-pullDone:
		require.NoError(pullErr, "pull must win the canonical lock order without a deadlock")
	case <-ctx.Done():
		require.FailNow("pull did not finish", ctx.Err())
	}
	select {
	case resolveErr := <-resolveDone:
		require.ErrorIs(resolveErr, carddavrecord.ErrConflictStale,
			"resolution must revalidate to stale, got %v", resolveErr)
	case <-ctx.Done():
		require.FailNow("resolution did not finish", ctx.Err())
	}

	after, err := carddavrepo.New(st.Core()).GetConflict(t.Context(), conflict.ID)
	require.NoError(err)
	assert.Equal(carddavrecord.ConflictUnresolved, after.Status)
	assert.Equal(latestRemote.RemoteBody, after.RemoteBody)
	afterMapping, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, mapping.Href)
	require.NoError(err)
	assert.Equal(after.MappingRevision, afterMapping.MappingRevision)
}

func TestCardDAVKeepRemoteReconcilesUnboundMappingByBookRole(t *testing.T) {
	for _, test := range []struct {
		name       string
		subscribed bool
	}{
		{name: "subscribed reimports", subscribed: true},
		{name: "lookup-only stays unbound", subscribed: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)

			st, account, book := storetest.NewCardDAVStore(t)
			base := carddavfixture.RemoteResource(book.CanonicalURL+"alice.vcf", "remote-alice", "Alice", "alice@example.test", `"one"`)
			_, err := st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
				AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
				SyncRevision: book.SyncRevision, Upserts: []carddavrecord.RemoteResource{base},
			})
			require.NoError(err)
			mapping, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, base.Href)
			require.NoError(err)
			require.NotNil(mapping.PersonID)
			person, err := st.GetPersonContext(t.Context(), *mapping.PersonID)
			require.NoError(err)
			require.NoError(st.DeletePersonContext(t.Context(), person.ID, person.Revision))
			if !test.subscribed {
				_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE carddav_address_books SET
					is_write_target = FALSE, is_subscribed = FALSE,
					is_lookup_source = TRUE WHERE id = ?`), book.ID)
				require.NoError(err)
			}
			unbound, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, base.Href)
			require.NoError(err)
			require.Nil(unbound.PersonID)
			latest := carddavfixture.RemoteResource(base.Href, "remote-alice", "Alice Retained", "alice-new@example.test", `"two"`)
			latest.SemanticHash = "semantic-latest"
			conflict, err := st.RecordCardDAVConflictContext(t.Context(), carddavrecord.ConflictCapture{
				AddressBookID: book.ID, Href: unbound.Href,
				ExpectedMappingRevision: unbound.MappingRevision,
				BaseLocalHash:           unbound.LocalHash, LocalHash: unbound.LocalHash,
				BaseRemoteHash: unbound.RemoteSemanticHash, BaseRemoteETag: unbound.RemoteETag,
				RemoteETag: latest.RemoteETag, RemoteBody: latest.RemoteBody,
				LocalTombstone: true,
			})
			require.NoError(err)

			_, err = st.ResolveCardDAVConflictRemoteContext(t.Context(), store.CardDAVConflictRemoteResolution{
				ConflictID: conflict.ID, ExpectedMappingRevision: conflict.MappingRevision,
				Remote: latest,
			})
			require.NoError(err)
			after, err := carddavrepo.New(st.Core()).GetResource(t.Context(), book.ID, base.Href)
			require.NoError(err)
			assert.Equal(latest.RemoteBody, after.RemoteBody)
			if test.subscribed {
				require.NotNil(after.PersonID)
				assert.NotEqual(person.ID, *after.PersonID)
				assert.Equal(carddavrecord.GovernanceRemote, after.Governance)
				envelope, envelopeErr := st.GetVCardResourceEnvelopeContext(t.Context(), "carddav:1", base.Href)
				require.NoError(envelopeErr)
				assert.Equal(latest.RemoteBody, envelope.StoredBody)
				assert.Equal(*after.PersonID, envelope.PersonID)
			} else {
				assert.Nil(after.PersonID)
				assert.Equal(carddavrecord.MappingUnbound, after.MappingStatus)
			}
			publicationIDs, err := carddavrepo.New(st.Core()).ListPublicationPersonIDs(t.Context(), carddavrecord.AllAccounts)
			require.NoError(err)
			assert.Empty(publicationIDs, "keep-remote must not synthesize publication replay state")
		})
	}
}
