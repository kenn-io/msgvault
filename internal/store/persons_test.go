package store_test

import (
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/brieftest"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestPersonPromoteGetListUpdateAndRevisionConflict(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	alice := f.EnsureParticipant("alice@example.com", "alice", "example.com")
	alias := f.EnsureParticipant("alice+alias@example.com", "alice", "example.com")
	_, err := f.Store.LinkParticipants(alice, alias)
	require.NoError(err)
	revisionBeforePromotion, err := f.Store.IdentityRevision()
	require.NoError(err)

	created, wasCreated, err := f.Store.CreatePersonFromParticipant(alias)
	require.NoError(err)
	assert.True(wasCreated)
	revisionAfterPromotion, err := f.Store.IdentityRevision()
	require.NoError(err)
	assert.Equal(revisionBeforePromotion+1, revisionAfterPromotion)
	assert.Positive(created.ID)
	assert.Regexp(`^[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}$`, created.VCardUID)
	assert.Equal(new("alice"), created.DisplayName)
	assert.Equal(int64(1), created.Revision)
	assert.Equal([]int64{alice, alias}, created.ParticipantIDs)

	promotedAgain, wasCreated, err := f.Store.CreatePersonFromParticipant(alice)
	require.NoError(err)
	assert.False(wasCreated)
	revisionAfterRepromotion, err := f.Store.IdentityRevision()
	require.NoError(err)
	assert.Equal(revisionAfterPromotion, revisionAfterRepromotion)
	assert.Equal(created.ID, promotedAgain.ID)
	assert.Equal(created.VCardUID, promotedAgain.VCardUID)

	got, err := f.Store.GetPerson(created.ID)
	require.NoError(err)
	assert.Equal(*created, *got)

	persons, err := f.Store.ListPersons()
	require.NoError(err)
	require.Len(persons, 1)
	assert.Equal(created.ID, persons[0].ID)
	assert.Equal([]int64{alice, alias}, persons[0].ParticipantIDs)

	displayName := "  alice  "
	updated, err := f.Store.UpdatePersonDisplayName(created.ID, created.Revision, &displayName)
	require.NoError(err)
	require.NotNil(updated.DisplayName)
	assert.Equal("alice", *updated.DisplayName)
	assert.Equal(created.Revision+1, updated.Revision)
	assert.Equal(created.ParticipantIDs, updated.ParticipantIDs)

	_, err = f.Store.UpdatePersonDisplayName(created.ID, created.Revision, &displayName)
	assert.ErrorIs(err, store.ErrPersonRevisionConflict)
}

func TestListPersonUIDsIncludesCanonicalAndRetiredAliases(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	f := storetest.New(t)
	participantID := f.EnsureParticipant("person@example.test", "person", "example.test")
	person, _, err := f.Store.CreatePersonFromParticipant(participantID)
	require.NoError(err)
	testutil.InsertPersonUIDAlias(t, f.Store, "retired-person-uid", &person.ID, "test")

	uids, err := f.Store.ListPersonUIDsContext(t.Context(), person.ID)
	require.NoError(err)
	assert.Equal(t, []string{person.VCardUID, "retired-person-uid"}, uids)
}

func TestLinkParticipantsRejectsDifferentCuratedPersons(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	alice := f.EnsureParticipant("alice@example.com", "alice", "example.com")
	bob := f.EnsureParticipant("bob@example.com", "bob", "example.com")
	alicePerson, _, err := f.Store.CreatePersonFromParticipant(alice)
	require.NoError(err)
	bobPerson, _, err := f.Store.CreatePersonFromParticipant(bob)
	require.NoError(err)

	_, err = f.Store.LinkParticipants(alice, bob)
	require.ErrorIs(err, store.ErrPersonBindingConflict)
	var conflict *store.PersonBindingConflictError
	require.ErrorAs(err, &conflict)
	assert.ElementsMatch([]int64{alicePerson.ID, bobPerson.ID}, conflict.PersonIDs)

	assert.Equal([]int64{alice}, mustClusterMembers(t, f.Store, alice))
	assert.Equal([]int64{bob}, mustClusterMembers(t, f.Store, bob))
}

func TestMergeParticipantsPreservesOrRejectsPersonBinding(t *testing.T) {
	t.Run("preserves loser binding on winner", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		f := storetest.New(t)
		winner := f.EnsureParticipant("alice@example.com", "alice", "example.com")
		loser := f.EnsureParticipant("alice+alias@example.com", "alice", "example.com")
		person, _, err := f.Store.CreatePersonFromParticipant(loser)
		require.NoError(err)

		require.NoError(f.Store.MergeParticipants(loser, winner))
		got, err := f.Store.GetPerson(person.ID)
		require.NoError(err)
		assert.Equal(person.VCardUID, got.VCardUID)
		assert.Equal([]int64{winner}, got.ParticipantIDs)
		assert.Equal(person.Revision+1, got.Revision)
	})

	t.Run("rejects different persons before merge", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		f := storetest.New(t)
		alice := f.EnsureParticipant("alice@example.com", "alice", "example.com")
		bob := f.EnsureParticipant("bob@example.com", "bob", "example.com")
		_, _, err := f.Store.CreatePersonFromParticipant(alice)
		require.NoError(err)
		_, _, err = f.Store.CreatePersonFromParticipant(bob)
		require.NoError(err)

		err = f.Store.MergeParticipants(bob, alice)
		require.ErrorIs(err, store.ErrPersonBindingConflict)
		assert.Equal(int64(1), participantCount(t, f.Store, bob))
	})
}

func TestLinkAutoBindsNewClusterMembers(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	alice := f.EnsureParticipant("alice@example.com", "alice", "example.com")
	alias := f.EnsureParticipant("alice+alias@example.com", "alice", "example.com")
	person, _, err := f.Store.CreatePersonFromParticipant(alice)
	require.NoError(err)
	assert.Equal(int64(1), person.Revision)

	// Linking an unbound participant into the promoted cluster extends the
	// person immediately; no re-promotion is needed.
	_, err = f.Store.LinkParticipants(alice, alias)
	require.NoError(err)
	expanded, err := f.Store.GetPerson(person.ID)
	require.NoError(err)
	assert.Equal(person.Revision+1, expanded.Revision)
	assert.Equal([]int64{alice, alias}, expanded.ParticipantIDs)

	promoted, wasCreated, err := f.Store.CreatePersonFromParticipant(alias)
	require.NoError(err)
	assert.False(wasCreated)
	assert.Equal(person.ID, promoted.ID)
	assert.Equal(expanded.Revision, promoted.Revision)

	displayName := "alice"
	_, err = f.Store.UpdatePersonDisplayName(person.ID, person.Revision, &displayName)
	assert.ErrorIs(err, store.ErrPersonRevisionConflict)
}

func TestLinkWithoutPersonsBindsNothing(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	alice := f.EnsureParticipant("alice@example.com", "alice", "example.com")
	alias := f.EnsureParticipant("alice+alias@example.com", "alice", "example.com")
	_, err := f.Store.LinkParticipants(alice, alias)
	require.NoError(err)

	person, err := f.Store.PersonForParticipants([]int64{alice, alias})
	require.NoError(err)
	assert.Nil(person)
	persons, err := f.Store.ListPersons()
	require.NoError(err)
	assert.Empty(persons)
}

func TestRepromotionThatFillsBindingBumpsIdentityRevisionOnce(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	participantID := f.EnsureParticipant(
		"promotion-fill@example.com", "Promotion Fill", "example.com")
	aliasID := f.EnsureParticipant(
		"promotion-fill-alias@example.com", "Promotion Fill Alias", "example.com")
	person, created, err := f.Store.CreatePersonFromParticipant(participantID)
	require.NoError(err)
	require.True(created)

	// Simulate a pre-chokepoint archive where the cluster edge exists but its
	// newly connected member was never carried into person_participants.
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`
		INSERT INTO participant_links (participant_a, participant_b) VALUES (?, ?)
	`), participantID, aliasID)
	require.NoError(err)
	revisionBefore, err := f.Store.IdentityRevision()
	require.NoError(err)

	promoted, wasCreated, err := f.Store.CreatePersonFromParticipant(aliasID)
	require.NoError(err)
	assert.False(wasCreated)
	assert.Equal(person.ID, promoted.ID)
	assert.Equal([]int64{participantID, aliasID}, promoted.ParticipantIDs)
	revisionAfter, err := f.Store.IdentityRevision()
	require.NoError(err)
	assert.Equal(revisionBefore+1, revisionAfter)
}

func TestPersonIdentitySurvivesLinkUnlinkChurn(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	alice := f.EnsureParticipant("alice@example.com", "alice", "example.com")
	alias := f.EnsureParticipant("alice+alias@example.com", "alice", "example.com")
	bob := f.EnsureParticipant("bob@example.com", "bob", "example.com")
	_, err := f.Store.LinkParticipants(alice, alias)
	require.NoError(err)
	person, _, err := f.Store.CreatePersonFromParticipant(alice)
	require.NoError(err)

	_, err = f.Store.UnlinkParticipants(alice, alias)
	require.NoError(err)
	_, err = f.Store.LinkParticipants(alias, bob)
	require.NoError(err)
	_, err = f.Store.UnlinkParticipants(alias, bob)
	require.NoError(err)
	_, err = f.Store.LinkParticipants(alice, alias)
	require.NoError(err)

	// The person ID and vCard UID survive the churn. Linking bob auto-bound
	// him into the person, and unlink deliberately never unbinds, so bob
	// stays a member after the link is retracted (delete + re-promote is the
	// remedy for an over-wide person).
	got, err := f.Store.GetPerson(person.ID)
	require.NoError(err)
	assert.Equal(person.ID, got.ID)
	assert.Equal(person.VCardUID, got.VCardUID)
	assert.Equal([]int64{alice, alias, bob}, got.ParticipantIDs)
}

func TestConcurrentLinkAndMergeKeepPersonBinding(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	const groups = 8

	for i := range groups {
		winner := f.EnsureParticipant(fmt.Sprintf("alice+%d@example.com", i), "alice", "example.com")
		loser := f.EnsureParticipant(fmt.Sprintf("alice+alias%d@example.com", i), "alice", "example.com")
		person, _, err := f.Store.CreatePersonFromParticipant(winner)
		require.NoError(err)

		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		var linkErr, mergeErr error
		go func() {
			defer wg.Done()
			<-start
			_, linkErr = f.Store.LinkParticipants(winner, loser)
		}()
		go func() {
			defer wg.Done()
			<-start
			mergeErr = f.Store.MergeParticipants(loser, winner)
		}()
		close(start)
		wg.Wait()

		require.NoError(mergeErr)
		if linkErr != nil {
			assert.True(errors.Is(linkErr, store.ErrParticipantNotFound) ||
				errors.Is(linkErr, store.ErrAlreadyLinked), "unexpected link error: %v", linkErr)
		}
		got, err := f.Store.GetPerson(person.ID)
		require.NoError(err)
		assert.Equal([]int64{winner}, got.ParticipantIDs)
	}
}

func TestDeletePersonRetiresProfileAndUnblocksLinking(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	alice := f.EnsureParticipant("alice@example.com", "alice", "example.com")
	bob := f.EnsureParticipant("bob@example.com", "bob", "example.com")
	alicePerson, _, err := f.Store.CreatePersonFromParticipant(alice)
	require.NoError(err)
	bobPerson, _, err := f.Store.CreatePersonFromParticipant(bob)
	require.NoError(err)
	revisionBeforeFailedDeletes, err := f.Store.IdentityRevision()
	require.NoError(err)

	err = f.Store.DeletePerson(bobPerson.ID, bobPerson.Revision+1)
	require.ErrorIs(err, store.ErrPersonRevisionConflict)
	err = f.Store.DeletePerson(bobPerson.ID+1000, 1)
	require.ErrorIs(err, store.ErrPersonNotFound)
	revisionAfterFailedDeletes, err := f.Store.IdentityRevision()
	require.NoError(err)
	assert.Equal(revisionBeforeFailedDeletes, revisionAfterFailedDeletes)

	require.NoError(f.Store.DeletePerson(bobPerson.ID, bobPerson.Revision))
	revisionAfterDelete, err := f.Store.IdentityRevision()
	require.NoError(err)
	assert.Equal(revisionBeforeFailedDeletes+1, revisionAfterDelete)
	_, err = f.Store.GetPerson(bobPerson.ID)
	require.ErrorIs(err, store.ErrPersonNotFound)

	// Deleting bob's profile resolves the binding conflict: the clusters can
	// now be linked, and bob is auto-bound into alice's person.
	_, err = f.Store.LinkParticipants(alice, bob)
	require.NoError(err)
	got, err := f.Store.GetPerson(alicePerson.ID)
	require.NoError(err)
	assert.Equal([]int64{alice, bob}, got.ParticipantIDs)

	// The deleted person's UID is retired: re-promotion mints a new identity.
	require.NoError(f.Store.DeletePerson(alicePerson.ID, got.Revision))
	reborn, wasCreated, err := f.Store.CreatePersonFromParticipant(bob)
	require.NoError(err)
	assert.True(wasCreated)
	assert.NotEqual(alicePerson.ID, reborn.ID)
	assert.NotEqual(alicePerson.VCardUID, reborn.VCardUID)
	assert.Equal([]int64{alice, bob}, reborn.ParticipantIDs)
}

func TestMergeFillsPersonAcrossCombinedCluster(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	absorbed := f.EnsureParticipant("alice@example.com", "alice", "example.com")
	winner := f.EnsureParticipant("alice+alias@example.com", "alice", "example.com")
	sibling := f.EnsureParticipant("alice+work@example.com", "alice", "example.com")
	_, err := f.Store.LinkParticipants(winner, sibling)
	require.NoError(err)
	person, _, err := f.Store.CreatePersonFromParticipant(absorbed)
	require.NoError(err)

	require.NoError(f.Store.MergeParticipants(absorbed, winner))
	got, err := f.Store.GetPerson(person.ID)
	require.NoError(err)
	assert.Equal(person.VCardUID, got.VCardUID)
	assert.Equal([]int64{winner, sibling}, got.ParticipantIDs)
	assert.Greater(got.Revision, person.Revision)
}

func TestPersonMergeInvalidatesSweep(t *testing.T) {
	t.Run("participant merge", func(t *testing.T) {
		checks := assert.New(t)
		requirements := require.New(t)
		f := storetest.New(t)
		absorbed := f.EnsureParticipant(
			"merge-absorbed@example.test", "Absorbed", "example.test")
		survivor := f.EnsureParticipant(
			"merge-survivor@example.test", "Survivor", "example.test")
		messageID := f.CreateMessage("person-sweep-participant-merge")
		_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(
			`UPDATE messages SET sender_id = ? WHERE id = ?`), absorbed, messageID)
		requirements.NoError(err)
		person, _, err := f.Store.CreatePersonFromParticipant(absorbed)
		requirements.NoError(err)
		_, err = f.Store.SetPersonTrackingContext(t.Context(), person.ID, true)
		requirements.NoError(err)
		deletePersonSweepWork(t, f.Store, person.ID)
		before := brieftest.LatestSweepSequence(t, f.Store)

		requirements.NoError(f.Store.MergeParticipants(absorbed, survivor))
		changes := personSweepChangesAfter(t, f.Store, person.ID, before)
		requirements.NotEmpty(changes)
		checks.Contains(archiveEffects(changes),
			peoplesweep.EvidenceEffectIdentityReassigned)
		rows, dirtyThrough := personSweepWorkState(t, f.Store, person.ID)
		checks.Equal(1, rows)
		checks.Equal(changes[len(changes)-1].Sequence, dirtyThrough)
	})

	t.Run("identity split", func(t *testing.T) {
		checks := assert.New(t)
		requirements := require.New(t)
		f := storetest.New(t)
		alice := f.EnsureParticipant("split-alice@example.test", "Alice", "example.test")
		alias := f.EnsureParticipant("split-alias@example.test", "Alias", "example.test")
		_, err := f.Store.LinkParticipants(alice, alias)
		requirements.NoError(err)
		person, _, err := f.Store.CreatePersonFromParticipant(alice)
		requirements.NoError(err)
		messageID := f.CreateMessage("person-sweep-identity-split")
		_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(
			`UPDATE messages SET sender_id = ?, sent_at = ? WHERE id = ?`), alias,
			time.Date(2026, 8, 23, 12, 0, 0, 0, time.UTC), messageID)
		requirements.NoError(err)
		_, err = f.Store.SetPersonTrackingContext(t.Context(), person.ID, true)
		requirements.NoError(err)
		deletePersonSweepWork(t, f.Store, person.ID)
		before := brieftest.LatestSweepSequence(t, f.Store)

		_, err = f.Store.UnlinkParticipants(alice, alias)
		requirements.NoError(err)
		changes := personSweepChangesAfter(t, f.Store, person.ID, before)
		requirements.NotEmpty(changes)
		checks.Contains(archiveEffects(changes),
			peoplesweep.EvidenceEffectIdentityReassigned)
		checks.Equal(messageID, changes[len(changes)-1].MessageID)
		rows, dirtyThrough := personSweepWorkState(t, f.Store, person.ID)
		checks.Equal(1, rows)
		checks.Equal(changes[len(changes)-1].Sequence, dirtyThrough)
	})
}

func TestUntrackedPersonIdentityMutationDoesNotPublishSweep(t *testing.T) {
	t.Run("participant merge", func(t *testing.T) {
		checks := assert.New(t)
		requirements := require.New(t)
		f := storetest.New(t)
		absorbed := f.EnsureParticipant(
			"untracked-merge-absorbed@example.test", "Absorbed", "example.test")
		survivor := f.EnsureParticipant(
			"untracked-merge-survivor@example.test", "Survivor", "example.test")
		messageID := f.CreateMessage("untracked-person-sweep-participant-merge")
		_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(
			`UPDATE messages SET sender_id = ? WHERE id = ?`), absorbed, messageID)
		requirements.NoError(err)
		person, _, err := f.Store.CreatePersonFromParticipant(absorbed)
		requirements.NoError(err)
		before := brieftest.LatestSweepSequence(t, f.Store)

		requirements.NoError(f.Store.MergeParticipants(absorbed, survivor))
		checks.Equal(before, brieftest.LatestSweepSequence(t, f.Store))
		checks.Empty(personSweepChangesAfter(t, f.Store, person.ID, 0))
	})

	t.Run("identity link", func(t *testing.T) {
		checks := assert.New(t)
		requirements := require.New(t)
		f := storetest.New(t)
		alice := f.EnsureParticipant(
			"untracked-link-alice@example.test", "Alice", "example.test")
		alias := f.EnsureParticipant(
			"untracked-link-alias@example.test", "Alias", "example.test")
		person, _, err := f.Store.CreatePersonFromParticipant(alice)
		requirements.NoError(err)
		messageID := f.CreateMessage("untracked-person-sweep-identity-link")
		_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(
			`UPDATE messages SET sender_id = ? WHERE id = ?`), alias, messageID)
		requirements.NoError(err)
		before := brieftest.LatestSweepSequence(t, f.Store)

		_, err = f.Store.LinkParticipants(alice, alias)
		requirements.NoError(err)
		checks.Equal(before, brieftest.LatestSweepSequence(t, f.Store))
		checks.Empty(personSweepChangesAfter(t, f.Store, person.ID, 0))
	})
}

func TestPersonForParticipants(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	alice := f.EnsureParticipant("alice@example.com", "alice", "example.com")
	bob := f.EnsureParticipant("bob@example.com", "bob", "example.com")

	person, err := f.Store.PersonForParticipants([]int64{alice, bob})
	require.NoError(err)
	assert.Nil(person)

	alicePerson, _, err := f.Store.CreatePersonFromParticipant(alice)
	require.NoError(err)
	person, err = f.Store.PersonForParticipants([]int64{alice})
	require.NoError(err)
	require.NotNil(person)
	assert.Equal(alicePerson.ID, person.ID)

	_, _, err = f.Store.CreatePersonFromParticipant(bob)
	require.NoError(err)
	_, err = f.Store.PersonForParticipants([]int64{alice, bob})
	assert.ErrorIs(err, store.ErrPersonBindingConflict)
}

func mustClusterMembers(t *testing.T, st *store.Store, id int64) []int64 {
	t.Helper()
	members, err := st.ClusterMembers(id)
	require.NoError(t, err)
	return members
}

func participantCount(t *testing.T, st *store.Store, id int64) int64 {
	t.Helper()
	var count int64
	require.NoError(t, st.DB().QueryRowContext(
		t.Context(),
		st.Rebind(`SELECT COUNT(*) FROM participants WHERE id = ?`), id,
	).Scan(&count))
	return count
}

func TestGetPersonUsesReadSnapshot(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	oldID := f.EnsureParticipant("person@example.com", "Example Person", "example.com")
	newID := f.EnsureParticipant("alias@example.com", "Example Alias", "example.com")
	person, _, err := f.Store.CreatePersonFromParticipant(oldID)
	require.NoError(err)
	ctx, release, err := f.Store.BeginReadSnapshotContext(t.Context())
	require.NoError(err)
	defer release()
	// Pin the snapshot before a sync merges the person's participant.
	_, err = f.Store.ListSourcesContext(ctx, "")
	require.NoError(err)
	require.NoError(f.Store.MergeParticipants(oldID, newID))
	before, err := f.Store.GetPersonContext(ctx, person.ID)
	require.NoError(err)
	assert.Equal([]int64{oldID}, before.ParticipantIDs)
	after, err := f.Store.GetPerson(person.ID)
	require.NoError(err)
	assert.Equal([]int64{newID}, after.ParticipantIDs)
}

func TestPersonInSourcesEvidence(t *testing.T) {
	f := storetest.New(t)
	sender := f.EnsureParticipant("sender@example.com", "Sender", "example.com")
	recipient := f.EnsureParticipant("recipient@example.com", "Recipient", "example.com")
	roster := f.EnsureParticipant("roster@example.com", "Roster", "example.com")
	absent := f.EnsureParticipant("absent@example.com", "Absent", "example.com")
	id, err := f.Store.UpsertMessage(&store.Message{SourceID: f.Source.ID, ConversationID: f.ConvID, SourceMessageID: "person-evidence", MessageType: "email", SenderID: sql.NullInt64{Int64: sender, Valid: true}})
	require.NoError(t, err)
	require.NoError(t, f.Store.ReplaceMessageRecipients(id, "to", []int64{recipient}, nil))
	require.NoError(t, f.Store.EnsureConversationParticipant(f.ConvID, roster, "member"))
	for _, tc := range []struct {
		name        string
		participant int64
		source      int64
		want        bool
	}{
		{"sender", sender, f.Source.ID, true}, {"recipient", recipient, f.Source.ID, true}, {"roster", roster, f.Source.ID, true}, {"absent", absent, f.Source.ID, false}, {"other source", sender, -1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := f.Store.PersonInSources(t.Context(), []int64{tc.participant}, []int64{tc.source})
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

// A plain caller-owned snapshot cannot be safely paired with a later pool bound:
// changes committed between them could be skipped. The API must fail closed.
func TestChangedMessagesRejectsUnboundedSnapshot(t *testing.T) {
	f := storetest.New(t)
	ctx, release, err := f.Store.BeginReadSnapshotContext(t.Context())
	require.NoError(t, err)
	defer release()
	_, err = f.Store.ListChangedMessages(ctx, store.ChangedMessagesFrom(time.Time{}), 10)
	require.ErrorContains(t, err, "no captured bounds")
}
func TestDeletePersonReportsConcreteReferences(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()
	st := testutil.NewTestStore(t)

	personRefDefInput := storetest.PersonTextDefinition("sponsor")
	personRefDefInput.ValueType = store.AttributeValueRecordReference
	personRefDefInput.FieldType = store.AttributeFieldPerson
	personRefDefInput.RecordTarget = new("person")
	personRefDef, err := st.CreateAttributeDefinitionContext(ctx, personRefDefInput)
	require.NoError(err)

	orgRefDefInput := storetest.PersonTextDefinition("founder")
	orgRefDefInput.ObjectType = store.AttributeObjectOrganization
	orgRefDefInput.ValueType = store.AttributeValueRecordReference
	orgRefDefInput.FieldType = store.AttributeFieldPerson
	orgRefDefInput.RecordTarget = new("person")
	orgRefDef, err := st.CreateAttributeDefinitionContext(ctx, orgRefDefInput)
	require.NoError(err)

	target := storetest.MustPromotedPerson(ctx, t, st, "target@example.test", "Target Person")
	holder := storetest.MustPromotedPerson(ctx, t, st, "holder@example.test", "Holder Person")
	org := storetest.MustOrganization(t, st, "Example Corp")

	_, err = st.SetPersonAttributeValueContext(ctx, store.PersonAttributeValueInput{
		PersonID: holder.ID, DefinitionSlug: personRefDef.Slug,
		Value:  store.AttributeValue{Type: store.AttributeValueRecordReference, RecordType: new("person"), RecordID: &target.ID},
		Source: store.ProvenanceUser,
	})
	require.NoError(err)
	_, err = st.SetOrganizationAttributeValueContext(ctx, store.OrganizationAttributeValueInput{
		OrganizationID: org.ID, DefinitionSlug: orgRefDef.Slug,
		Value:  store.AttributeValue{Type: store.AttributeValueRecordReference, RecordType: new("person"), RecordID: &target.ID},
		Source: store.ProvenanceUser,
	})
	require.NoError(err)

	err = st.DeletePersonContext(ctx, target.ID, target.Revision)
	require.ErrorIs(err, store.ErrPersonReferenced)
	assert.NotContains(err.Error(), "Holder Person", "Error() must not leak private names into logs")
	assert.NotContains(err.Error(), "sponsor", "Error() must not leak field slugs into logs")
	var refErr *store.PersonReferencedError
	require.ErrorAs(err, &refErr)
	assert.Equal(2, refErr.Total)
	detail := refErr.DetailMessage()
	assert.Contains(detail, fmt.Sprintf("person %d (\"Holder Person\") field \"sponsor\"", holder.ID))
	assert.Contains(detail, fmt.Sprintf("organization %d (\"Example Corp\") field \"founder\"", org.ID))
}

func TestUnbindPersonParticipantContext(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()
	f := storetest.New(t)

	a := f.EnsureParticipant("a@example.test", "A", "example.test")
	b := f.EnsureParticipant("b@example.test", "B", "example.test")
	c := f.EnsureParticipant("c@example.test", "C", "example.test")
	// Chain A -- B -- C so unbinding B must keep A and C linked.
	_, err := f.Store.LinkParticipants(a, b)
	require.NoError(err)
	_, err = f.Store.LinkParticipants(b, c)
	require.NoError(err)

	person, _, err := f.Store.CreatePersonFromParticipantContext(ctx, a)
	require.NoError(err)
	require.ElementsMatch([]int64{a, b, c}, person.ParticipantIDs)

	// Unbinding an unbound participant fails with ErrPersonParticipantNotBound.
	other := f.EnsureParticipant("other@example.test", "Other", "example.test")
	_, err = f.Store.UnbindPersonParticipantContext(ctx, person.ID, other, person.Revision)
	require.ErrorIs(err, store.ErrPersonParticipantNotBound)

	// Stale revision fails with ErrPersonRevisionConflict.
	_, err = f.Store.UnbindPersonParticipantContext(ctx, person.ID, b, person.Revision+99)
	require.ErrorIs(err, store.ErrPersonRevisionConflict)

	// Unbind B: remaining members A and C stay bound and linked, B is detached.
	updated, err := f.Store.UnbindPersonParticipantContext(ctx, person.ID, b, person.Revision)
	require.NoError(err)
	assert.Equal(person.Revision+1, updated.Revision)
	assert.ElementsMatch([]int64{a, c}, updated.ParticipantIDs)

	// Verify A and C remain linked while B has no links left.
	identity, err := f.Store.GetParticipantIdentityContext(ctx, []int64{a, b, c})
	require.NoError(err)
	require.Len(identity.Links, 1)
	assert.Equal(a, identity.Links[0].ParticipantA)
	assert.Equal(c, identity.Links[0].ParticipantB)

	// Unbinding a participant in an active unsplit merge is refused with ErrPersonMergeActive.
	otherPerson, _, err := f.Store.CreatePersonFromParticipantContext(ctx, other)
	require.NoError(err)
	merged, err := f.Store.MergePersonsContext(ctx, store.PersonMergeRequest{
		SurvivorID: updated.ID, AbsorbedID: otherPerson.ID,
		ExpectedSurvivorRevision: updated.Revision, ExpectedAbsorbedRevision: otherPerson.Revision,
		IdempotencyKey: "unbind-merge-block", Actor: "test",
	})
	require.NoError(err)
	_, err = f.Store.UnbindPersonParticipantContext(ctx, merged.Person.ID, other, merged.Person.Revision)
	require.ErrorIs(err, store.ErrPersonMergeActive)
}

func TestUnbindPersonParticipantSurvivesSavedContactReconciliationAndPreservesMatchOwned(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	ctx := t.Context()

	a := f.EnsureParticipant("primary-unbind@example.test", "Primary", "example.test")
	b := f.EnsureParticipant("saved-unbind@example.test", "Saved Email", "example.test")
	d := f.EnsureParticipant("auto-member@example.test", "Auto Member", "example.test")

	person, _, err := f.Store.CreatePersonFromParticipantContext(ctx, a)
	require.NoError(err)

	// Save contact points for both B and D so AttachSavedContacts automatically binds them.
	_, err = f.Store.AddPersonContactPointContext(ctx, person.ID, store.PersonContactPointInput{
		AddressKind: store.ContactAddressEmail, OriginalValue: "saved-unbind@example.test",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(err)
	_, err = f.Store.AddPersonContactPointContext(ctx, person.ID, store.PersonContactPointInput{
		AddressKind: store.ContactAddressEmail, OriginalValue: "auto-member@example.test",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(err)

	f.Store.AttachSavedContacts(ctx)
	person, err = f.Store.GetPersonContext(ctx, person.ID)
	require.NoError(err)
	require.ElementsMatch([]int64{a, b, d}, person.ParticipantIDs)

	// Unbind B.
	updated, err := f.Store.UnbindPersonParticipantContext(ctx, person.ID, b, person.Revision)
	require.NoError(err)
	assert.ElementsMatch([]int64{a, d}, updated.ParticipantIDs)

	// Unrelated automatic member D must remain match_owned=TRUE (not confirmed by unbinding B).
	var matchOwned bool
	require.NoError(f.Store.DB().QueryRowContext(ctx, f.Store.Rebind(`SELECT match_owned FROM person_participants WHERE person_id = ? AND participant_id = ?`), person.ID, d).Scan(&matchOwned))
	assert.True(matchOwned, "unbinding B must not confirm unrelated automatic member D")

	// Next saved-contact reconciliation must NOT rebind B.
	f.Store.AttachSavedContacts(ctx)
	afterSync, err := f.Store.GetPersonContext(ctx, person.ID)
	require.NoError(err)
	assert.ElementsMatch([]int64{a, d}, afterSync.ParticipantIDs)
}

func TestUnbindPersonParticipantBlocksSystemMatchAndFullChatSyncMerge(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	ctx := t.Context()

	// 1. Detached bare chat participant must not be merged back into its former
	// profile when a Full chat sync later reports the profile's email.
	emailP := f.EnsureParticipant("chat-detach@example.test", "Chat Detach", "example.test")
	chatP, err := f.Store.EnsureParticipantByIdentifierContext(ctx, "beeper", "@detach:bridge.example", "Chat Detach")
	require.NoError(err)
	_, err = f.Store.LinkParticipants(emailP, chatP)
	require.NoError(err)
	person, _, err := f.Store.CreatePersonFromParticipantContext(ctx, emailP)
	require.NoError(err)
	require.ElementsMatch([]int64{emailP, chatP}, person.ParticipantIDs)

	source, err := f.Store.GetOrCreateSourceContext(ctx, "beeper", "beeper-test")
	require.NoError(err)
	roomID, err := f.Store.EnsureConversationWithTypeContext(ctx, source.ID, "room-detach", "direct_chat", "Chat Detach")
	require.NoError(err)

	updated, err := f.Store.UnbindPersonParticipantContext(ctx, person.ID, chatP, person.Revision)
	require.NoError(err)
	assert.Equal([]int64{emailP}, updated.ParticipantIDs)

	resolved, err := f.Store.ResolveConversationParticipantContext(ctx, roomID, store.ConversationParticipantIdentity{
		IdentifierType:  "beeper",
		IdentifierValue: "@detach:bridge.example",
		Email:           "chat-detach@example.test",
		DisplayName:     "Chat Detach",
	})
	require.NoError(err)
	assert.Equal(chatP, resolved.ParticipantID, "detached chat participant must not merge into former profile email")
	assert.Zero(resolved.MergedParticipantID)

	afterChatSync, err := f.Store.GetPersonContext(ctx, person.ID)
	require.NoError(err)
	assert.Equal([]int64{emailP}, afterChatSync.ParticipantIDs)

	// 2. A system-accepted identity match candidate (e.g. from a new provider
	// identifier linking another member of the person to the detached participant)
	// must be blocked and left unapplied, while an explicit user accept still works.
	member2 := f.EnsureParticipant("member2-detach@example.test", "Member Two", "example.test")
	_, err = f.Store.LinkParticipants(emailP, member2)
	require.NoError(err)
	personNow, err := f.Store.GetPersonContext(ctx, person.ID)
	require.NoError(err)
	require.ElementsMatch([]int64{emailP, member2}, personNow.ParticipantIDs)

	candidate, _, err := f.Store.UpsertIdentityMatchCandidateContext(ctx, store.IdentityMatchCandidateInput{
		LeftKind:        store.IdentityMatchParticipant,
		LeftID:          member2,
		RightKind:       store.IdentityMatchParticipant,
		RightID:         chatP,
		Basis:           store.IdentityMatchStableProviderID,
		NormalizedValue: new("provider:detach-1"),
		State:           store.IdentityMatchStateCandidate,
		Source:          store.ProvenanceArchiveObservation,
	})
	require.NoError(err)
	_, _, err = f.Store.AcceptIdentityMatchCandidateContext(ctx, candidate.ID, "system", nil)
	require.ErrorIs(err, store.ErrIdentityMatchDetachmentSuppressed)
	systemCandidate, err := f.Store.GetIdentityMatchCandidateContext(ctx, candidate.ID)
	require.NoError(err)
	assert.Equal(store.IdentityMatchStateConflict, systemCandidate.State, "system-decided match must not reattach detached participant")

	afterSystemMatch, err := f.Store.GetPersonContext(ctx, person.ID)
	require.NoError(err)
	assert.ElementsMatch([]int64{emailP, member2}, afterSystemMatch.ParticipantIDs)

	// Explicit user acceptance of the match still succeeds.
	userCandidate, _, err := f.Store.AcceptIdentityMatchCandidateContext(ctx, candidate.ID, "user", nil)
	require.NoError(err)
	assert.Equal(store.IdentityMatchStateAccepted, userCandidate.State)
	afterUserMatch, err := f.Store.GetPersonContext(ctx, person.ID)
	require.NoError(err)
	assert.ElementsMatch([]int64{emailP, member2, chatP}, afterUserMatch.ParticipantIDs)
}

func TestResolveConversationParticipantMovesEmailBetweenSavedPeople(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	ctx := t.Context()

	oldEmail := f.EnsureParticipant("old-owner@example.test", "Old Owner", "example.test")
	newEmail := f.EnsureParticipant("new-owner@example.test", "New Owner", "example.test")
	_, _, err := f.Store.CreatePersonFromParticipantContext(ctx, oldEmail)
	require.NoError(err)
	_, _, err = f.Store.CreatePersonFromParticipantContext(ctx, newEmail)
	require.NoError(err)

	source, err := f.Store.GetOrCreateSourceContext(ctx, "slack", "workspace-move")
	require.NoError(err)
	roomID, err := f.Store.EnsureConversationWithTypeContext(ctx, source.ID, "D-move", "direct_chat", "Move")
	require.NoError(err)

	// Initial resolution binds the chat account to oldEmail (person A).
	first, err := f.Store.ResolveConversationParticipantContext(ctx, roomID, store.ConversationParticipantIdentity{
		IdentifierType:  "slack",
		IdentifierValue: "T1:UMOVE",
		Email:           "old-owner@example.test",
		DisplayName:     "Old Owner",
	})
	require.NoError(err)
	require.Equal(oldEmail, first.ParticipantID)

	// When the chat account changes its email to newEmail (person B) without
	// any unbind suppression between them, it must move to newEmail.
	second, err := f.Store.ResolveConversationParticipantContext(ctx, roomID, store.ConversationParticipantIdentity{
		IdentifierType:  "slack",
		IdentifierValue: "T1:UMOVE",
		Email:           "new-owner@example.test",
		DisplayName:     "New Owner",
	})
	require.NoError(err)
	assert.Equal(newEmail, second.ParticipantID)
	assert.Zero(second.MergedParticipantID)
	ownerID, _, err := f.Store.ParticipantByIdentifierContext(ctx, "slack", "T1:UMOVE")
	require.NoError(err)
	assert.Equal(newEmail, ownerID)
}

func TestManualRelinkClearsUnbindRejectionForFutureAutomaticMatches(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	ctx := t.Context()

	primary := f.EnsureParticipant("relink-primary@example.test", "Primary", "example.test")
	detached := f.EnsureParticipant("relink-detached@example.test", "Detached", "example.test")
	unrelated := f.EnsureParticipant("relink-unrelated@example.test", "Unrelated", "example.test")

	_, err := f.Store.LinkParticipants(primary, detached)
	require.NoError(err)
	person, _, err := f.Store.CreatePersonFromParticipantContext(ctx, primary)
	require.NoError(err)

	// Unbind detached, then manually relink it back to primary.
	person, err = f.Store.UnbindPersonParticipantContext(ctx, person.ID, detached, person.Revision)
	require.NoError(err)
	require.Equal([]int64{primary}, person.ParticipantIDs)

	_, err = f.Store.LinkParticipants(primary, detached)
	require.NoError(err)
	person, err = f.Store.GetPersonContext(ctx, person.ID)
	require.NoError(err)
	require.ElementsMatch([]int64{primary, detached}, person.ParticipantIDs)

	// An unrelated automatic match for the same person must now succeed instead
	// of being refused by the cleared unbind suppression.
	_, err = f.Store.AddPersonContactPointContext(ctx, person.ID, store.PersonContactPointInput{
		AddressKind: store.ContactAddressEmail, OriginalValue: "relink-unrelated@example.test",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(err)
	f.Store.AttachSavedContacts(ctx)

	after, err := f.Store.GetPersonContext(ctx, person.ID)
	require.NoError(err)
	assert.ElementsMatch([]int64{primary, detached, unrelated}, after.ParticipantIDs)

	// System-accepted provider matches on the person must also work again.
	otherAuto := f.EnsureParticipant("relink-auto-provider@example.test", "Auto Provider", "example.test")
	cand, _, err := f.Store.UpsertIdentityMatchCandidateContext(ctx, store.IdentityMatchCandidateInput{
		LeftKind: store.IdentityMatchParticipant, LeftID: primary,
		RightKind: store.IdentityMatchParticipant, RightID: otherAuto,
		Basis: store.IdentityMatchStableProviderID, NormalizedValue: new("provider:after-relink"),
		State: store.IdentityMatchStateCandidate, Source: store.ProvenanceArchiveObservation,
	})
	require.NoError(err)
	accepted, _, err := f.Store.AcceptIdentityMatchCandidateContext(ctx, cand.ID, "system", nil)
	require.NoError(err)
	assert.Equal(store.IdentityMatchStateAccepted, accepted.State)
}

func TestMergeParticipantsBlocksDetachedParticipantReattachment(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	ctx := t.Context()

	phoneP, err := f.Store.EnsurePhoneParticipantContext(ctx, "+12025550199", "Alice")
	require.NoError(err)
	aciP, err := f.Store.EnsureParticipantByIdentifierContext(ctx, "signal_aci", "01010101-0101-4000-8000-010101010101", "Alice Signal")
	require.NoError(err)
	_, err = f.Store.LinkParticipants(phoneP, aciP)
	require.NoError(err)
	person, _, err := f.Store.CreatePersonFromParticipantContext(ctx, phoneP)
	require.NoError(err)

	_, err = f.Store.UnbindPersonParticipantContext(ctx, person.ID, aciP, person.Revision)
	require.NoError(err)

	err = f.Store.MergeParticipantsContext(ctx, aciP, phoneP)
	require.ErrorIs(err, store.ErrIdentityMatchDetachmentSuppressed)
	assert.Equal(int64(1), participantCount(t, f.Store, aciP))
	got, err := f.Store.GetPersonContext(ctx, person.ID)
	require.NoError(err)
	assert.Equal([]int64{phoneP}, got.ParticipantIDs)
}
