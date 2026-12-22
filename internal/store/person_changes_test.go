package store_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func personChangesAfter(t *testing.T, st *store.Store, after int64) []store.PersonChange {
	t.Helper()
	page, err := st.ListPersonChangesContext(t.Context(), after, 100)
	require.NoError(t, err)
	for i, change := range page.Changes {
		assert.Equal(t, after+int64(i)+1, change.Sequence)
	}
	assert.Equal(t, after+int64(len(page.Changes)), page.Clock)
	return page.Changes
}

func TestPersonChangesReplay(t *testing.T) {
	f := storetest.New(t)
	ctx := t.Context()
	a := f.EnsureParticipant("first@example.test", "First", "example.test")
	b := f.EnsureParticipant("second@example.test", "Second", "example.test")
	person, _, err := f.Store.CreatePersonFromParticipantContext(ctx, a)
	require.NoError(t, err)
	_, err = f.Store.UpdatePersonDisplayNameContext(ctx, person.ID, person.Revision, new("Renamed"))
	require.NoError(t, err)
	_, err = f.Store.LinkParticipants(a, b)
	require.NoError(t, err)
	_, err = f.Store.UnlinkParticipants(a, b)
	require.NoError(t, err)
	afterUnlink, err := f.Store.GetPersonContext(ctx, person.ID)
	require.NoError(t, err)

	// Neither this unlink (no enrichment consent) nor a projection-only
	// note write changes the person record.
	_, err = f.Store.AppendPersonNoteContext(ctx, store.PersonNoteAppendInput{
		PersonID: person.ID, Text: "A note", Source: store.ProvenanceUser,
	})
	require.NoError(t, err)
	_, err = f.Store.DB().ExecContext(ctx, "UPDATE persons SET revision = revision")
	require.NoError(t, err)
	require.NoError(t, f.Store.DeletePersonContext(ctx, person.ID, afterUnlink.Revision))

	assert.Equal(t, []store.PersonChange{
		{Sequence: 1, PersonID: person.ID, VCardUID: person.VCardUID, ChangeKind: "created"},
		{Sequence: 2, PersonID: person.ID, VCardUID: person.VCardUID, ChangeKind: "updated"},
		{Sequence: 3, PersonID: person.ID, VCardUID: person.VCardUID, ChangeKind: "updated"},
		{Sequence: 4, PersonID: person.ID, VCardUID: person.VCardUID, ChangeKind: "deleted"},
	}, personChangesAfter(t, f.Store, 0))
}

func TestPersonChangesAuthorizedUnlink(t *testing.T) {
	f := newEnrichmentTriggerFixture(t, 1)
	f.grant(t, 0)
	_, err := f.store.SetPersonTrackingContext(t.Context(), f.person.ID, true)
	require.NoError(t, err)
	alias, err := f.store.EnsureParticipant("alias@example.test", "Alias", "example.test")
	require.NoError(t, err)
	first := f.person.ParticipantIDs[0]
	_, err = f.store.LinkParticipants(first, alias)
	require.NoError(t, err)
	before, err := f.store.ListPersonChangesContext(t.Context(), 0, 0)
	require.NoError(t, err)
	_, err = f.store.UnlinkParticipants(first, alias)
	require.NoError(t, err)
	assert.Equal(t, []store.PersonChange{
		{Sequence: before.Clock + 1, PersonID: f.person.ID, VCardUID: f.person.VCardUID, ChangeKind: "updated"},
	}, personChangesAfter(t, f.store, before.Clock))
}

func TestPersonChangesMergeAndSplit(t *testing.T) {
	f := newPersonSplitFixture(t)
	all := personChangesAfter(t, f.store, 0)
	require.GreaterOrEqual(t, len(all), 4)
	assert.Equal(t, "created", all[0].ChangeKind)
	assert.Equal(t, f.survivor.ID, all[0].PersonID)
	assert.Equal(t, "created", all[1].ChangeKind)
	assert.Equal(t, f.absorbed.ID, all[1].PersonID)
	merged, updated := all[len(all)-2], all[len(all)-1]
	assert.Equal(t, "merged", merged.ChangeKind)
	assert.Equal(t, f.absorbed.ID, merged.PersonID)
	assert.Equal(t, f.absorbedUID, merged.VCardUID)
	assert.Equal(t, &f.survivor.ID, merged.SurvivingPersonID)
	assert.Equal(t, "updated", updated.ChangeKind)
	assert.Equal(t, f.survivor.ID, updated.PersonID)

	split, err := f.store.SplitPersonMergeContext(t.Context(), store.PersonSplitRequest{
		SourcePersonID: f.survivor.ID, MergeID: f.merge.Merge.ID,
		ParticipantIDs: f.absorbedParticipants, ExpectedSourceRevision: f.survivor.Revision,
		IdempotencyKey: "journal-split", Actor: "test",
	})
	require.NoError(t, err)
	changes := personChangesAfter(t, f.store, updated.Sequence)
	require.Len(t, changes, 3)
	assert.Equal(t, "created", changes[0].ChangeKind)
	assert.Equal(t, split.NewPerson.ID, changes[0].PersonID)
	assert.Equal(t, split.NewPerson.VCardUID, changes[0].VCardUID)
	// The two revisions move in one UPDATE, with no defined row order.
	assert.Equal(t, "updated", changes[1].ChangeKind)
	assert.Equal(t, "updated", changes[2].ChangeKind)
	assert.ElementsMatch(t, []int64{f.survivor.ID, split.NewPerson.ID},
		[]int64{changes[1].PersonID, changes[2].PersonID})
}

func TestPersonChangesCardDAV(t *testing.T) {
	st, account, book := newCardDAVResourceStore(t)
	ctx := t.Context()
	input := remoteResource(book.CanonicalURL+"person.vcf", "remote-person", "Person", "person@example.test", `"one"`)
	plan := store.CardDAVSyncPlan{
		AddressBookID: book.ID, ConnectionGeneration: account.ConnectionGeneration,
		SyncRevision: book.SyncRevision, ReplaceAll: true, Upserts: []store.CardDAVRemoteResource{input},
	}
	_, err := st.ApplyCardDAVSyncPlanContext(ctx, plan)
	require.NoError(t, err)
	resource, err := st.GetCardDAVResourceContext(ctx, book.ID, input.Href)
	require.NoError(t, err)
	require.NotNil(t, resource.PersonID)
	person, err := st.GetPersonContext(ctx, *resource.PersonID)
	require.NoError(t, err)
	plan.Upserts = nil
	plan.SyncRevision++
	_, err = st.ApplyCardDAVSyncPlanContext(ctx, plan)
	require.NoError(t, err)

	assert.Equal(t, []store.PersonChange{
		{Sequence: 1, PersonID: person.ID, VCardUID: person.VCardUID, ChangeKind: "created"},
		{Sequence: 2, PersonID: person.ID, VCardUID: person.VCardUID, ChangeKind: "deleted"},
	}, personChangesAfter(t, st, 0))
}

func TestPersonChangesMigrationAndRollback(t *testing.T) {
	st := testutil.NewTestStore(t)
	ctx := t.Context()
	first, err := st.CreateStandalonePersonContext(ctx, store.PersonCreateInput{Name: "First"})
	require.NoError(t, err)
	second, err := st.CreateStandalonePersonContext(ctx, store.PersonCreateInput{Name: "Second"})
	require.NoError(t, err)
	want := []store.PersonChange{
		{Sequence: 1, PersonID: second.ID, VCardUID: second.VCardUID, ChangeKind: "updated"},
		{Sequence: 2, PersonID: first.ID, VCardUID: first.VCardUID, ChangeKind: "created"},
		{Sequence: 3, PersonID: second.ID, VCardUID: second.VCardUID, ChangeKind: "created"},
	}
	// Simulate a pre-journal archive, then retry after a lost ledger write.
	_, err = st.DB().ExecContext(ctx, "DELETE FROM person_changes")
	require.NoError(t, err)
	_, err = st.DB().ExecContext(ctx, "UPDATE person_change_clock SET sequence = 0")
	require.NoError(t, err)
	// Another writer edits the second person after trigger installation but before seeding.
	_, err = st.DB().ExecContext(ctx, st.Rebind("UPDATE persons SET revision = revision + 1 WHERE id = ?"), second.ID)
	require.NoError(t, err)
	for range 2 {
		_, err = st.DB().ExecContext(ctx, "DELETE FROM applied_migrations WHERE name = 'person_change_journal_v1'")
		require.NoError(t, err)
		require.NoError(t, st.InitSchemaContext(ctx))
		assert.Equal(t, want, personChangesAfter(t, st, 0))
	}

	// The next committed write must reuse the position the aborted writer took.
	tx, err := st.DB().BeginTx(ctx, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback() })
	_, err = tx.ExecContext(ctx, "INSERT INTO persons (vcard_uid) VALUES ('rolled-back')")
	require.NoError(t, err)
	var sequence int64
	require.NoError(t, tx.QueryRowContext(ctx,
		"SELECT sequence FROM person_changes WHERE vcard_uid = 'rolled-back'").Scan(&sequence))
	require.Equal(t, int64(4), sequence)
	require.NoError(t, tx.Rollback())
	assert.Equal(t, want, personChangesAfter(t, st, 0))

	require.NoError(t, st.DeletePersonContext(ctx, first.ID, first.Revision))
	assert.Equal(t, []store.PersonChange{
		{Sequence: 4, PersonID: first.ID, VCardUID: first.VCardUID, ChangeKind: "deleted"},
	}, personChangesAfter(t, st, 3))
}
