package activity

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	_ "time/tzdata" // named zones without a system database

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/activityrecord"
	"go.kenn.io/msgvault/internal/store/activityrepo"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestProjectorRunOnceDrainsQueueAndBuildsContactState(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f, messageID, personID := projectorFixture(
		t, time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC), false)
	projector, err := NewProjector(activityrepo.New(f.Store), Options{
		Timezone:              "UTC",
		BatchSize:             1,
		MaxDirectCounterparts: 25,
	})
	require.NoError(err)

	result, err := projector.RunOnce(t.Context())
	require.NoError(err)
	assert.Positive(result.Processed)
	assert.Positive(result.EventsWritten)

	queued, err := activityrepo.New(f.Store).ListActivityProjectionQueueContext(t.Context(), 10)
	require.NoError(err)
	assert.Empty(queued)
	state, err := f.Store.ContactStateContext(
		t.Context(), personID, time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC))
	require.NoError(err)
	assert.Equal("message:"+formatProjectorID(messageID), state.LastContactRef)
	assert.False(state.Stale)
}

func TestProjectorCommitsStaleContactsBeforeYield(t *testing.T) {
	ctx := t.Context()
	f, _, first := projectorFixture(t, time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC), false)
	participant := f.EnsureParticipant("second@example.com", "Second", "example.com")
	second, _, err := f.Store.CreatePersonFromParticipant(participant)
	require.NoError(t, err)
	initial, err := NewProjector(activityrepo.New(f.Store), Options{})
	require.NoError(t, err)
	_, err = initial.RunOnce(ctx)
	require.NoError(t, err)
	_, err = f.Store.DB().ExecContext(ctx, f.Store.Rebind(`INSERT INTO person_contact_state(person_id) VALUES (?)`), second.ID)
	require.NoError(t, err)
	require.NoError(t, activityrepo.New(f.Store).MarkAllContactStateDirtyContext(ctx))
	stale, err := activityrepo.New(f.Store).StaleContactStatePersonsContext(ctx, 10)
	require.NoError(t, err)
	require.Equal(t, []int64{first, second.ID}, stale)

	limited, err := NewProjector(activityrepo.New(f.Store), Options{MaxBatches: 1})
	require.NoError(t, err)
	ctx = jobctx.WithProgress(ctx)
	result, err := limited.RunOnce(ctx)
	require.ErrorIs(t, err, ErrWorkRemaining)
	assert.True(t, jobctx.HasProgress(ctx))
	assert.Equal(t, 1, result.PersonsRecomputed)
	stale, err = activityrepo.New(f.Store).StaleContactStatePersonsContext(ctx, 10)
	require.NoError(t, err)
	assert.Equal(t, []int64{second.ID}, stale)
	_, err = limited.RunOnce(ctx)
	require.NoError(t, err)
	stale, err = activityrepo.New(f.Store).StaleContactStatePersonsContext(ctx, 10)
	require.NoError(t, err)
	assert.Empty(t, stale)
}

func TestProjectorSkipsUnsentMessagesForContactState(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f, receivedID, personID := projectorFixture(t, time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC), false)
	owner := f.EnsureParticipant("owner@example.com", "Owner", "example.com")
	counterpart := f.EnsureParticipant("counterpart@example.com", "Counterpart", "example.com")
	unsentID := f.NewMessage().WithSentAt(time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC)).WithIsFromMe(true).Create(t, f.Store)
	require.NoError(f.Store.ReplaceMessageRecipients(unsentID, "from", []int64{owner}, []string{"Owner"}))
	require.NoError(f.Store.ReplaceMessageRecipients(unsentID, "to", []int64{counterpart}, []string{"Counterpart"}))
	labels := f.EnsureLabels(map[string]string{"DRAFT": "Drafts"}, "system")
	require.NoError(f.Store.AddMessageLabels(t.Context(), unsentID, []int64{labels["DRAFT"]}))
	projector, err := NewProjector(activityrepo.New(f.Store), Options{Timezone: "UTC"})
	require.NoError(err)
	_, err = projector.RunOnce(t.Context())
	require.NoError(err)
	state, err := f.Store.ContactStateContext(t.Context(), personID, time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC))
	require.NoError(err)
	assert.Equal("message:"+formatProjectorID(receivedID), state.LastContactRef)
	assert.Equal([]string{"message:" + formatProjectorID(receivedID)}, projectedActivityRefs(t, f.Store))
}

func TestProjectorRefreshesAfterIMAPDraftFlagCleared(t *testing.T) {
	f := storetest.New(t)
	var err error
	f.Source, err = f.Store.GetOrCreateSource("imap", "imaps://owner%40example.com@mail.example.com:993")
	require.NoError(t, err)
	f.ConvID, err = f.Store.EnsureConversation(t.Context(), f.Source.ID, "thread", "Thread")
	require.NoError(t, err)
	at := time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC)
	f, messageID, personID := seedProjectorFixture(t, f, at, false)
	folder := store.IMAPFolderState{Mailbox: "Scratch", UIDValidity: 3, UIDNext: 2}
	observation := store.IMAPMembershipObservation{Mailbox: "Scratch", UIDValidity: 3, UID: 1, SourceMessageID: "projector-fixture", Flags: []string{"\\Draft"}}
	require.NoError(t, f.Store.ApplyIMAPMailboxDeltas(f.Source.ID, []store.IMAPMailboxDelta{{Mailbox: "Scratch", State: folder, Memberships: []store.IMAPMembershipObservation{observation}}}))
	projector, err := NewProjector(activityrepo.New(f.Store), Options{Timezone: "UTC"})
	require.NoError(t, err)
	_, err = projector.RunOnce(t.Context())
	require.NoError(t, err)
	state, err := f.Store.ContactStateContext(t.Context(), personID, at)
	require.NoError(t, err)
	require.Empty(t, state.LastContactRef)

	observation.Flags = nil
	require.NoError(t, f.Store.ApplyIMAPMailboxDeltas(f.Source.ID, []store.IMAPMailboxDelta{{Mailbox: "Scratch", State: folder, Memberships: []store.IMAPMembershipObservation{observation}}}))
	_, err = projector.RunOnce(t.Context())
	require.NoError(t, err)
	state, err = f.Store.ContactStateContext(t.Context(), personID, at)
	require.NoError(t, err)
	assert.Equal(t, "message:"+formatProjectorID(messageID), state.LastContactRef)
}

func TestProjectorRetractsMessageThatBecomesUnsent(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f, messageID, personID := projectorFixture(
		t, time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC), false)
	projector, err := NewProjector(activityrepo.New(f.Store), Options{Timezone: "UTC", BatchSize: 1})
	require.NoError(err)
	_, err = projector.RunOnce(t.Context())
	require.NoError(err)
	state, err := f.Store.ContactStateContext(t.Context(), personID, time.Now())
	require.NoError(err)
	require.Equal("message:"+formatProjectorID(messageID), state.LastContactRef)

	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(
		`UPDATE messages SET is_sent = FALSE WHERE id = ?`), messageID)
	require.NoError(err)
	_, err = projector.RunOnce(t.Context())
	require.NoError(err)
	state, err = f.Store.ContactStateContext(t.Context(), personID, time.Now())
	require.NoError(err)
	assert.Empty(state.LastContactRef)
}

func TestProjectorCompletesAfterNullLastModifiedUpgrade(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f, messageID, personID := projectorFixture(
		t, time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC), false)
	unchangedID := f.CreateMessage("already-stamped")
	undatedID := f.CreateMessage("undated-bodyless")
	_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(
		`UPDATE messages SET last_modified = NULL WHERE id <> ?`), unchangedID)
	require.NoError(err)
	unchangedStamp := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(
		`UPDATE messages SET last_modified = ? WHERE id = ?`), unchangedStamp, unchangedID)
	require.NoError(err)
	projector, err := NewProjector(activityrepo.New(f.Store), Options{Timezone: "UTC", BatchSize: 1})
	require.NoError(err)
	_, err = projector.RunOnce(t.Context())
	require.ErrorIs(err, activityrecord.ErrInvalid)
	require.ErrorContains(err, fmt.Sprintf("message %d", messageID))
	// Reproduce an archive that already ran the original backfill but has
	// since imported bodyless messages through a column without a DEFAULT.
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(
		`DELETE FROM applied_migrations WHERE name = ?`), "messages_last_modified_null_repair")
	require.NoError(err)
	require.NoError(f.Store.InitSchema())
	var stamp time.Time
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(
		`SELECT last_modified FROM messages WHERE id = ?`), unchangedID).Scan(&stamp))
	assert.Equal(unchangedStamp, stamp.UTC(), "repair must preserve existing timestamps")

	result, err := projector.RunOnce(t.Context())
	require.NoError(err)
	assert.Equal(undatedID, result.Watermark, "projection must advance past both repaired rows")
	queued, err := activityrepo.New(f.Store).ListActivityProjectionQueueContext(t.Context(), 10)
	require.NoError(err)
	assert.Empty(queued)
	state, err := f.Store.ContactStateContext(t.Context(), personID, time.Now())
	require.NoError(err)
	assert.Equal("message:"+formatProjectorID(messageID), state.LastContactRef)
	assert.False(state.Stale)
	revisions, err := activityrepo.New(f.Store).ContactRevisionsContext(t.Context())
	require.NoError(err)
	reconciled, ok, err := activityrepo.New(f.Store).ActivityReconciledRevisionsContext(t.Context())
	require.NoError(err)
	assert.True(ok)
	assert.Equal(revisions, reconciled)

	result, err = projector.RunOnce(t.Context())
	require.NoError(err)
	assert.Zero(result.Processed, "the next run must be an incremental no-op")
}

func TestProjectorIncludesChannelMembersWhenFromRecipientExists(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	conversationID, err := f.Store.EnsureConversationWithType(
		f.Source.ID, "activity-channel", "channel", "Activity channel")
	require.NoError(err)
	require.NoError(f.Store.AddAccountIdentity(
		f.Source.ID, "owner@example.com", "manual"))
	owner := f.EnsureParticipant("owner@example.com", "Owner", "example.com")
	sender := f.EnsureParticipant("sender@example.com", "Sender", "example.com")
	member := f.EnsureParticipant("member@example.com", "Member", "example.com")
	senderPerson, _, err := f.Store.CreatePersonFromParticipant(sender)
	require.NoError(err)
	memberPerson, _, err := f.Store.CreatePersonFromParticipant(member)
	require.NoError(err)
	for _, participantID := range []int64{owner, sender, member} {
		require.NoError(f.Store.EnsureConversationParticipant(
			conversationID, participantID, "member"))
	}
	message := f.NewMessage().
		WithSourceMessageID("activity-channel-from-member").
		WithSentAt(time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC)).
		Build()
	message.ConversationID = conversationID
	messageID, err := f.Store.UpsertMessage(message)
	require.NoError(err)
	require.NoError(f.Store.ReplaceMessageRecipients(
		messageID, "from", []int64{sender}, []string{"Sender"}))

	projector, err := NewProjector(activityrepo.New(f.Store), Options{
		Timezone: "UTC", BatchSize: 1,
	})
	require.NoError(err)
	_, err = projector.RunOnce(t.Context())
	require.NoError(err)

	rows, err := f.Store.DB().QueryContext(t.Context(), f.Store.Rebind(`
		SELECT person_id, role, evidence
		FROM activity_event_persons
		WHERE message_id = ?
		ORDER BY person_id
	`), messageID)
	require.NoError(err)
	defer func() { require.NoError(rows.Close()) }()
	type personLink struct {
		personID int64
		role     string
		evidence string
	}
	var got []personLink
	for rows.Next() {
		var link personLink
		require.NoError(rows.Scan(&link.personID, &link.role, &link.evidence))
		got = append(got, link)
	}
	require.NoError(rows.Err())
	assert.Equal([]personLink{
		{personID: senderPerson.ID, role: "sender", evidence: "direct"},
		{personID: memberPerson.ID, role: "member", evidence: "co_presence"},
	}, got)
}

func TestProjectorReconcilesConversationMemberMutations(t *testing.T) {
	req := require.New(t)
	f := storetest.New(t)
	req.NoError(f.Store.AddAccountIdentity(f.Source.ID, "owner@example.com", "manual"))
	sender := f.EnsureParticipant("sender@example.com", "Sender", "example.com")
	existing := f.EnsureParticipant("existing@example.com", "Existing", "example.com")
	member := f.EnsureParticipant("member@example.com", "Member", "example.com")
	senderPerson, _, err := f.Store.CreatePersonFromParticipant(sender)
	req.NoError(err)
	_, _, err = f.Store.CreatePersonFromParticipant(existing)
	req.NoError(err)
	memberPerson, _, err := f.Store.CreatePersonFromParticipant(member)
	req.NoError(err)
	first, err := f.Store.EnsureConversationWithType(f.Source.ID, "first-chat", "group_chat", "First chat")
	req.NoError(err)
	for _, id := range []int64{sender, existing} {
		req.NoError(f.Store.EnsureConversationParticipant(first, id, "member"))
	}
	var messageIDs []int64
	now := time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC)
	for i := range 2 {
		message := f.NewMessage().WithSourceMessageID(fmt.Sprintf("member-mutation-%d", i)).WithSentAt(now).Build()
		message.ConversationID = first
		id, err := f.Store.UpsertMessage(message)
		req.NoError(err)
		messageIDs = append(messageIDs, id)
		req.NoError(f.Store.ReplaceMessageRecipients(id, "from", []int64{sender}, []string{"Sender"}))
	}
	projector, err := NewProjector(activityrepo.New(f.Store), Options{Timezone: "UTC", BatchSize: 1})
	req.NoError(err)
	_, err = projector.RunOnce(t.Context())
	req.NoError(err)
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`INSERT INTO conversation_participants (conversation_id, participant_id, role) VALUES (?, ?, 'member')`), first, member)
	req.NoError(err)
	state, err := f.Store.ContactStateContext(t.Context(), senderPerson.ID, now)
	req.NoError(err)
	assert.True(t, state.Stale)
	_, err = projector.RunOnce(t.Context())
	req.NoError(err)
	rows, err := f.Store.DB().QueryContext(t.Context(), f.Store.Rebind(`SELECT message_id FROM activity_event_persons WHERE person_id = ? ORDER BY message_id`), memberPerson.ID)
	req.NoError(err)
	defer func() { req.NoError(rows.Close()) }()
	var got []int64
	for rows.Next() {
		var id int64
		req.NoError(rows.Scan(&id))
		got = append(got, id)
	}
	req.NoError(rows.Err())
	assert.Equal(t, messageIDs, got)
}

func TestProjectorReconcilesChangedDirectCounterpartLimit(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	require.NoError(f.Store.AddAccountIdentity(
		f.Source.ID, "owner@example.com", "manual"))
	owner := f.EnsureParticipant("owner@example.com", "Owner", "example.com")
	first := f.EnsureParticipant("first@example.com", "First", "example.com")
	second := f.EnsureParticipant("second@example.com", "Second", "example.com")
	_, _, err := f.Store.CreatePersonFromParticipant(first)
	require.NoError(err)
	_, _, err = f.Store.CreatePersonFromParticipant(second)
	require.NoError(err)
	messageID := f.NewMessage().
		WithSourceMessageID("activity-direct-limit-change").
		WithSentAt(time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC)).
		Create(t, f.Store)
	require.NoError(f.Store.ReplaceMessageRecipients(
		messageID, "from", []int64{owner}, []string{"Owner"}))
	require.NoError(f.Store.ReplaceMessageRecipients(
		messageID, "to", []int64{first, second}, []string{"First", "Second"}))

	initial, err := NewProjector(activityrepo.New(f.Store), Options{
		Timezone: "UTC", BatchSize: 1, MaxDirectCounterparts: 1,
	})
	require.NoError(err)
	_, err = initial.RunOnce(t.Context())
	require.NoError(err)
	assert.Equal(int64(2), activityEvidenceCount(
		t, f.Store, messageID, activityrecord.EvidenceCoPresence))

	changed, err := NewProjector(activityrepo.New(f.Store), Options{
		Timezone: "UTC", BatchSize: 1, MaxDirectCounterparts: 2,
	})
	require.NoError(err)
	result, err := changed.RunOnce(t.Context())
	require.NoError(err)
	assert.Positive(result.EventsWritten)
	assert.Equal(int64(2), activityEvidenceCount(
		t, f.Store, messageID, activityrecord.EvidenceDirect))
	transition, err := activityrepo.New(f.Store).ActivityDirectLimitTransitionContext(t.Context())
	require.NoError(err)
	assert.False(transition.Active)
	assert.Equal(2, transition.Target)
	assert.Equal(int64(2), transition.Generation)
}

func activityEvidenceCount(
	t *testing.T,
	st *store.Store,
	messageID int64,
	evidence activityrecord.Evidence,
) int64 {
	t.Helper()
	var count int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COUNT(*) FROM activity_event_persons
		WHERE message_id = ? AND evidence = ?
	`), messageID, evidence).Scan(&count))
	return count
}

func TestProjectorHelpsCrashedTimezoneTransitionBeforeConfiguredTarget(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f, messageID, _ := projectorFixture(
		t, time.Date(2026, 7, 31, 23, 30, 0, 0, time.UTC), false)
	claimed, err := activityrepo.New(f.Store).ClaimActivityTimezoneTransitionContext(
		t.Context(), "America/New_York")
	require.NoError(err)
	require.True(claimed.Active)

	projector, err := NewProjector(activityrepo.New(f.Store), Options{
		Timezone:  "Pacific/Kiritimati",
		BatchSize: 1,
	})
	require.NoError(err)
	_, err = projector.RunOnce(t.Context())
	require.NoError(err)

	transition, err := activityrepo.New(f.Store).ActivityTimezoneTransitionContext(t.Context())
	require.NoError(err)
	assert.False(transition.Active)
	assert.Equal("Pacific/Kiritimati", transition.Target)
	assert.Greater(transition.Generation, claimed.Generation)

	var timezone, localDate string
	err = f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`
		SELECT timezone, local_date FROM activity_events WHERE message_id = ?
	`), messageID).Scan(&timezone, &localDate)
	require.NoError(err)
	assert.Equal("Pacific/Kiritimati", timezone)
	assert.Equal("2026-08-01", localDate)
}

func TestProjectorBackstopReconstructsClearedDerivedState(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f, messageID, _ := projectorFixture(
		t, time.Date(2026, 7, 31, 10, 0, 0, 0, time.UTC), false)
	projector, err := NewProjector(activityrepo.New(f.Store), Options{Timezone: "UTC", BatchSize: 1})
	require.NoError(err)
	_, err = projector.RunOnce(t.Context())
	require.NoError(err)
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(
		`DELETE FROM activity_events WHERE message_id = ?`), messageID)
	require.NoError(err)

	result, err := projector.RunBackstop(t.Context())
	require.NoError(err)
	assert.Positive(result.EventsWritten)
	var count int
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(
		`SELECT COUNT(*) FROM activity_events WHERE message_id = ?`),
		messageID).Scan(&count))
	assert.Equal(1, count)
}

func TestProjectorBackstopRestoresMissingContactState(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f, _, personID := projectorFixture(
		t, time.Date(2026, 7, 31, 10, 0, 0, 0, time.UTC), false)
	projector, err := NewProjector(activityrepo.New(f.Store), Options{Timezone: "UTC", BatchSize: 1})
	require.NoError(err)
	_, err = projector.RunOnce(t.Context())
	require.NoError(err)
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(
		`DELETE FROM person_contact_state WHERE person_id = ?`), personID)
	require.NoError(err)

	_, err = projector.RunBackstop(t.Context())
	require.NoError(err)
	state, err := f.Store.ContactStateContext(t.Context(), personID, time.Now())
	require.NoError(err)
	assert.Equal(int64(1), state.InteractionCount)
	assert.False(state.Stale)
}

func TestProjectorBackstopRepairsCorruptFreshContactState(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f, _, personID := projectorFixture(
		t, time.Date(2026, 7, 31, 10, 0, 0, 0, time.UTC), false)
	projector, err := NewProjector(activityrepo.New(f.Store), Options{Timezone: "UTC", BatchSize: 1})
	require.NoError(err)
	_, err = projector.RunOnce(t.Context())
	require.NoError(err)
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`
		UPDATE person_contact_state
		SET interaction_count = 99, first_contact_at = NULL,
		    first_contact_message_id = NULL
		WHERE person_id = ?
	`), personID)
	require.NoError(err)

	_, err = projector.RunBackstop(t.Context())
	require.NoError(err)
	state, err := f.Store.ContactStateContext(t.Context(), personID, time.Now())
	require.NoError(err)
	assert.Equal(int64(1), state.InteractionCount)
	assert.NotNil(state.FirstContactAt)
	assert.False(state.Stale)
}

func TestProjectorRunOnceProcessesSevenMessagesAtBatchSizeThree(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f, lastMessageID := projectorManyFixture(t, 7)
	projector, err := NewProjector(activityrepo.New(f.Store), Options{
		Timezone:  "UTC",
		BatchSize: 3,
	})
	require.NoError(err)

	result, err := projector.RunOnce(t.Context())
	require.NoError(err)
	assert.Equal(7, result.EventsProjected)
	assert.Equal(7, result.EventsWritten)
	assert.Equal(7, result.Processed)
	assert.GreaterOrEqual(result.Batches, 3)
	assert.Equal(lastMessageID, result.Watermark)

	resumed, err := projector.RunOnce(t.Context())
	require.NoError(err)
	assert.Zero(resumed.EventsProjected)
	assert.Equal(lastMessageID, resumed.Watermark)
}

func TestProjectorBoundsStaleTokenReloads(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f, _, _ := projectorFixture(
		t, time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC), false)
	stale := &alwaysStaleProjectorStore{projectorStore: activityrepo.New(f.Store)}
	projector, err := NewProjector(stale, Options{
		Timezone: "UTC", BatchSize: 1,
	})
	require.NoError(err)

	_, err = projector.RunOnce(t.Context())
	var staleErr *activityrepo.ErrProjectionStale
	require.ErrorAs(err, &staleErr)
	assert.Contains(err.Error(), "projection stayed stale after 3 attempts")
	assert.Equal(int64(projectorStaleRetries), stale.calls.Load())
	assert.Equal(int64(projectorStaleRetries-1), stale.loads.Load())
}

func TestProjectorReloadsAndReclassifiesChangedStaleCandidate(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f, messageID, _ := projectorFixture(
		t, time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC), false)
	initial, err := NewProjector(activityrepo.New(f.Store), Options{
		Timezone: "UTC", BatchSize: 1,
	})
	require.NoError(err)
	_, err = initial.RunOnce(t.Context())
	require.NoError(err)
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`
		UPDATE messages SET metadata = ? WHERE id = ?
	`), activityTouch("queued reclassification"), messageID)
	require.NoError(err)

	reclassifying := &reclassifyingStaleProjectorStore{
		projectorStore: activityrepo.New(f.Store), Store: f.Store, messageID: messageID,
	}
	projector, err := NewProjector(reclassifying, Options{
		Timezone: "UTC", BatchSize: 1,
	})
	require.NoError(err)
	_, err = projector.RunOnce(t.Context())
	require.NoError(err)

	assert.Equal(int64(2), reclassifying.calls.Load())
	assert.Equal(int64(1), reclassifying.loads.Load())
	var eventCount int
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`
		SELECT COUNT(*) FROM activity_events WHERE message_id = ?
	`), messageID).Scan(&eventCount))
	assert.Zero(eventCount,
		"the exact reload must reclassify the newly deleted message as a retraction")
	pending, err := activityrepo.New(f.Store).ListActivityProjectionQueueContext(t.Context(), 10)
	require.NoError(err)
	assert.Empty(pending)
}

func TestProjectorProcessesQueuedRepairBelowWatermark(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f, watermark := projectorManyFixture(t, 3)
	projector, err := NewProjector(activityrepo.New(f.Store), Options{
		Timezone: "UTC", BatchSize: 2,
	})
	require.NoError(err)
	_, err = projector.RunOnce(t.Context())
	require.NoError(err)

	var messageID int64
	require.NoError(f.Store.DB().QueryRowContext(t.Context(),
		`SELECT MIN(message_id) FROM activity_events`).Scan(&messageID))
	require.Less(messageID, watermark)
	repaired := time.Date(2026, 8, 2, 15, 0, 0, 0, time.UTC)
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`
		UPDATE messages SET sent_at = ? WHERE id = ?
	`), repaired, messageID)
	require.NoError(err)

	result, err := projector.RunOnce(t.Context())
	require.NoError(err)
	assert.Positive(result.Processed)
	assert.Equal(watermark, result.Watermark)
	pending, err := activityrepo.New(f.Store).ListActivityProjectionQueueContext(t.Context(), 10)
	require.NoError(err)
	assert.Empty(pending)
	var occurredAt time.Time
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`
		SELECT occurred_at FROM activity_events WHERE message_id = ?
	`), messageID).Scan(&occurredAt))
	assert.True(repaired.Equal(occurredAt.UTC()))
}

func TestProjectorRepairQueueFailureCannotClearOldContactState(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f, messageID, personID := projectorFixture(
		t, time.Date(2026, 7, 31, 10, 0, 0, 0, time.UTC), false)
	projector, err := NewProjector(activityrepo.New(f.Store), Options{Timezone: "UTC", BatchSize: 1})
	require.NoError(err)
	_, err = projector.RunOnce(t.Context())
	require.NoError(err)

	repaired := time.Date(2026, 8, 2, 14, 0, 0, 0, time.UTC)
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`
		UPDATE messages SET sent_at = ? WHERE id = ?
	`), repaired, messageID)
	require.NoError(err)
	require.NoError(activityrepo.New(f.Store).MarkAllContactStateDirtyContext(t.Context()))

	injected := errors.New("injected projection failure")
	failing, err := NewProjector(
		&failingActivityProjectorStore{projectorStore: activityrepo.New(f.Store), err: injected},
		Options{Timezone: "UTC", BatchSize: 1},
	)
	require.NoError(err)
	_, err = failing.RunOnce(t.Context())
	require.ErrorIs(err, injected)

	state, err := f.Store.ContactStateContext(t.Context(), personID, time.Now())
	require.NoError(err)
	assert.True(state.Stale,
		"queued repair must fail before stale cleanup can bless the old date")
	require.NotNil(state.LastContactAt)
	assert.NotEqual(repaired, state.LastContactAt.UTC())
}

func TestProjectorPostDrainRepairFailureCannotPublishFreshOldFacts(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f, messageID, personID := projectorFixture(
		t, time.Date(2026, 7, 31, 10, 0, 0, 0, time.UTC), false)
	projector, err := NewProjector(activityrepo.New(f.Store), Options{Timezone: "UTC", BatchSize: 1})
	require.NoError(err)
	_, err = projector.RunOnce(t.Context())
	require.NoError(err)
	require.NoError(activityrepo.New(f.Store).MarkAllContactStateDirtyContext(t.Context()))

	injected := errors.New("injected post-drain projection failure")
	racing := &postDrainRepairFailureStore{
		projectorStore: activityrepo.New(f.Store),
		Store:          f.Store,
		messageID:      messageID,
		repaired:       time.Date(2026, 8, 2, 14, 0, 0, 0, time.UTC),
		failure:        injected,
	}
	failing, err := NewProjector(racing, Options{
		Timezone: "UTC", BatchSize: 1,
	})
	require.NoError(err)
	_, err = failing.RunOnce(t.Context())
	require.ErrorIs(err, injected)

	state, err := f.Store.ContactStateContext(t.Context(), personID, time.Now())
	require.NoError(err)
	assert.True(state.Stale,
		"a queued repair cannot leave old evidence marked fresh when its drain fails")
	require.NotNil(state.LastContactAt)
	assert.NotEqual(racing.repaired, state.LastContactAt.UTC())
}

func TestProjectorRestartsWhenAnotherWorkerChangesTimezoneGeneration(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f, messageID, _ := projectorFixture(
		t, time.Date(2026, 7, 31, 23, 30, 0, 0, time.UTC), false)
	_, err := activityrepo.New(f.Store).ClaimActivityTimezoneTransitionContext(
		t.Context(), "America/New_York")
	require.NoError(err)

	racing := &timezoneRacingProjectorStore{projectorStore: activityrepo.New(f.Store)}
	projector, err := NewProjector(racing, Options{
		Timezone: "America/New_York", BatchSize: 1,
	})
	require.NoError(err)
	_, err = projector.RunOnce(t.Context())
	require.NoError(err)

	transition, err := activityrepo.New(f.Store).ActivityTimezoneTransitionContext(t.Context())
	require.NoError(err)
	assert.False(transition.Active)
	assert.Equal("America/New_York", transition.Target)
	assert.GreaterOrEqual(transition.Generation, int64(3))
	var timezone string
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(
		`SELECT timezone FROM activity_events WHERE message_id = ?`),
		messageID).Scan(&timezone))
	assert.Equal("America/New_York", timezone)
}

func TestProjectorTimezoneChangeKeepsDayPrecisionCalendarStable(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	occurredAt := time.Date(2026, 7, 31, 0, 0, 0, 0, time.UTC)
	f, messageID, _ := projectorFixture(t, occurredAt, true)
	utc, err := NewProjector(activityrepo.New(f.Store), Options{Timezone: "UTC", BatchSize: 1})
	require.NoError(err)
	_, err = utc.RunOnce(t.Context())
	require.NoError(err)
	kiritimati, err := NewProjector(activityrepo.New(f.Store), Options{
		Timezone: "Pacific/Kiritimati", BatchSize: 1,
	})
	require.NoError(err)
	_, err = kiritimati.RunOnce(t.Context())
	require.NoError(err)

	var timezone, localDate, precision string
	var offset int
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`
		SELECT timezone, local_date, date_precision, utc_offset_minutes
		FROM activity_events WHERE message_id = ?
	`), messageID).Scan(&timezone, &localDate, &precision, &offset))
	assert.Equal("UTC", timezone)
	assert.Equal("2026-07-31", localDate)
	assert.Equal("day", precision)
	assert.Zero(offset)
}

func TestProjectorMigratesLegacyCompletedTimezoneWithoutGeneration(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	occurredAt := time.Date(2026, 7, 31, 23, 30, 0, 0, time.UTC)
	f, messageID, _ := projectorFixture(t, occurredAt, false)
	utc, err := NewProjector(activityrepo.New(f.Store), Options{Timezone: "UTC", BatchSize: 1})
	require.NoError(err)
	_, err = utc.RunOnce(t.Context())
	require.NoError(err)

	_, err = f.Store.DB().ExecContext(t.Context(), `
		UPDATE archive_metadata
		SET value = 'America/New_York'
		WHERE key = 'activity_spine_timezone'
	`)
	require.NoError(err)
	_, err = f.Store.DB().ExecContext(t.Context(), `
		DELETE FROM archive_metadata
		WHERE key = 'activity_spine_timezone_generation'
	`)
	require.NoError(err)

	newYork, err := NewProjector(activityrepo.New(f.Store), Options{
		Timezone: "America/New_York", BatchSize: 1,
	})
	require.NoError(err)
	_, err = newYork.RunOnce(t.Context())
	require.NoError(err)

	var timezone, localDate string
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`
		SELECT timezone, local_date
		FROM activity_events
		WHERE message_id = ?
	`), messageID).Scan(&timezone, &localDate))
	assert.Equal("America/New_York", timezone)
	assert.Equal("2026-07-31", localDate)
	transition, err := activityrepo.New(f.Store).ActivityTimezoneTransitionContext(t.Context())
	require.NoError(err)
	assert.False(transition.Active)
	assert.Equal("America/New_York", transition.Target)
	assert.Positive(transition.Generation)
}

func TestConcurrentDifferentTimezoneWorkersRejectStaleGeneration(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	primary, secondary := newConcurrentActivityStores(t)
	source, err := primary.GetOrCreateSource("gmail", "test@example.com")
	require.NoError(err)
	conversationID, err := primary.EnsureConversation(
		t.Context(),
		source.ID, "timezone-race", "Timezone Race")
	require.NoError(err)
	f := &storetest.Fixture{
		T: t, Store: primary, Source: source, ConvID: conversationID,
	}
	_, messageID, _ := seedProjectorFixture(
		t, f, time.Date(2026, 7, 31, 23, 30, 0, 0, time.UTC), false)
	utc, err := NewProjector(activityrepo.New(primary), Options{Timezone: "UTC", BatchSize: 1})
	require.NoError(err)
	_, err = utc.RunOnce(t.Context())
	require.NoError(err)
	candidates, err := activityrepo.New(primary).LoadActivityCandidatesByIDContext(
		t.Context(), []int64{messageID})
	require.NoError(err)
	require.Len(candidates, 1)
	staleUTC, err := utc.projections(
		candidates, time.UTC, utc.maxDirectCounterparts)
	require.NoError(err)
	_, err = activityrepo.New(secondary).ClaimActivityTimezoneTransitionContext(
		t.Context(), "America/New_York")
	require.NoError(err)
	newYork, err := NewProjector(activityrepo.New(secondary), Options{
		Timezone: "America/New_York", BatchSize: 1,
	})
	require.NoError(err)

	start := make(chan struct{})
	staleResult := make(chan error, 1)
	transitionResult := make(chan error, 1)
	go func() {
		<-start
		_, projectErr := activityrepo.New(primary).ProjectActivityBatchContext(
			t.Context(), staleUTC)
		staleResult <- projectErr
	}()
	go func() {
		<-start
		_, projectErr := newYork.RunOnce(t.Context())
		transitionResult <- projectErr
	}()
	close(start)

	require.NoError(<-transitionResult)
	var staleErr *activityrepo.ErrProjectionStale
	require.ErrorAs(<-staleResult, &staleErr)
	transition, err := activityrepo.New(primary).ActivityTimezoneTransitionContext(t.Context())
	require.NoError(err)
	assert.False(transition.Active)
	assert.Equal("America/New_York", transition.Target)
	var timezone, localDate string
	require.NoError(primary.DB().QueryRowContext(t.Context(), primary.Rebind(`
		SELECT timezone, local_date
		FROM activity_events
		WHERE message_id = ?
	`), messageID).Scan(&timezone, &localDate))
	assert.Equal("America/New_York", timezone)
	assert.Equal("2026-07-31", localDate)
}

func TestProjectorRestartAfterPartialTimezonePassDoesNotDoubleCount(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f, _ := projectorManyFixture(t, 3)
	injected := errors.New("injected crash")
	crashing := &failNthActivityProjectorStore{
		projectorStore: activityrepo.New(f.Store), failAt: 2, err: injected,
	}
	projector, err := NewProjector(crashing, Options{
		Timezone: "UTC", BatchSize: 1,
	})
	require.NoError(err)
	_, err = projector.RunOnce(t.Context())
	require.ErrorIs(err, injected)

	transition, err := activityrepo.New(f.Store).ActivityTimezoneTransitionContext(t.Context())
	require.NoError(err)
	assert.True(transition.Active,
		"a partial pass must leave completion metadata unchanged")

	resumed, err := NewProjector(activityrepo.New(f.Store), Options{
		Timezone: "UTC", BatchSize: 1,
	})
	require.NoError(err)
	_, err = resumed.RunOnce(t.Context())
	require.NoError(err)

	var interactionCount int64
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), `
		SELECT interaction_count FROM person_contact_state
	`).Scan(&interactionCount))
	assert.Equal(int64(3), interactionCount)
	transition, err = activityrepo.New(f.Store).ActivityTimezoneTransitionContext(t.Context())
	require.NoError(err)
	assert.False(transition.Active)
	assert.Equal("UTC", transition.Target)
}

func TestProjectorMutationDuringCommitLeavesAndDrainsHigherGeneration(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f, messageID, _ := projectorFixture(
		t, time.Date(2026, 7, 31, 10, 0, 0, 0, time.UTC), false)
	projector, err := NewProjector(
		&mutatingAfterProjectionStore{projectorStore: activityrepo.New(f.Store), Store: f.Store, messageID: messageID},
		Options{Timezone: "UTC", BatchSize: 1},
	)
	require.NoError(err)
	result, err := projector.RunOnce(t.Context())
	require.NoError(err)
	assert.GreaterOrEqual(result.Processed, 2)
	pending, err := activityrepo.New(f.Store).ListActivityProjectionQueueContext(t.Context(), 10)
	require.NoError(err)
	assert.Empty(pending)
}

func TestProjectorIdentityChangeMidPassRestartsAtNewEpoch(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f, _ := projectorManyFixture(t, 3)
	initial, err := NewProjector(activityrepo.New(f.Store), Options{Timezone: "UTC", BatchSize: 1})
	require.NoError(err)
	_, err = initial.RunOnce(t.Context())
	require.NoError(err)

	participant := f.EnsureParticipant(
		"epoch-bump@example.com", "Epoch Bump", "example.com")
	linked := f.EnsureParticipant(
		"epoch-bump-alias@example.com", "Epoch Bump Alias", "example.com")
	_, err = f.Store.LinkParticipants(participant, linked)
	require.NoError(err)
	racing := &identityRacingProjectorStore{projectorStore: activityrepo.New(f.Store), Store: f.Store}
	projector, err := NewProjector(racing, Options{
		Timezone: "UTC", BatchSize: 1,
	})
	require.NoError(err)
	_, err = projector.RunOnce(t.Context())
	require.NoError(err)

	current, err := activityrepo.New(f.Store).ContactRevisionsContext(t.Context())
	require.NoError(err)
	reconciled, ok, err := activityrepo.New(f.Store).ActivityReconciledRevisionsContext(t.Context())
	require.NoError(err)
	assert.True(ok)
	assert.Equal(current, reconciled)
	var mismatched int
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`
		SELECT COUNT(*) FROM activity_events
		WHERE projected_identity_revision <> ?
		   OR projected_account_identity_revision <> ?
	`), current.IdentityRevision, current.AccountIdentityRevision).Scan(&mismatched))
	assert.Zero(mismatched)
}

func TestProjectorAccountRevisionChangeDuringStaleRecomputeConverges(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f, _ := projectorManyFixture(t, 3)
	initial, err := NewProjector(activityrepo.New(f.Store), Options{
		Timezone: "UTC", BatchSize: 1,
	})
	require.NoError(err)
	_, err = initial.RunOnce(t.Context())
	require.NoError(err)
	require.NoError(activityrepo.New(f.Store).MarkAllContactStateDirtyContext(t.Context()))

	racing := &recomputeRevisionRacingStore{
		projectorStore: activityrepo.New(f.Store), Store: f.Store, sourceID: f.Source.ID,
	}
	projector, err := NewProjector(racing, Options{
		Timezone: "UTC", BatchSize: 1,
	})
	require.NoError(err)
	_, err = projector.RunOnce(t.Context())
	require.NoError(err)

	current, err := activityrepo.New(f.Store).ContactRevisionsContext(t.Context())
	require.NoError(err)
	reconciled, ok, err := activityrepo.New(f.Store).ActivityReconciledRevisionsContext(t.Context())
	require.NoError(err)
	assert.True(ok)
	assert.Equal(current, reconciled)
	stale, err := activityrepo.New(f.Store).StaleContactStatePersonsContext(t.Context(), 10)
	require.NoError(err)
	assert.Empty(stale)
	assert.LessOrEqual(racing.calls.Load(), int64(3),
		"revision restart must not spin on the same stale contact batch")
}

func TestProjectorBackstopMatchesReverseExactProjection(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f, _ := projectorManyFixture(t, 5)
	projector, err := NewProjector(activityrepo.New(f.Store), Options{Timezone: "UTC", BatchSize: 2})
	require.NoError(err)
	_, err = projector.RunOnce(t.Context())
	require.NoError(err)
	candidates, err := activityrepo.New(f.Store).ScanAllActivityCandidatesContext(t.Context(), 0, 10)
	require.NoError(err)
	ids := make([]int64, len(candidates))
	for index := range candidates {
		ids[index] = candidates[len(candidates)-1-index].MessageID
	}
	require.NoError(clearProjectorDerivedState(t.Context(), f.Store))
	for _, messageID := range ids {
		_, err = projector.ProjectMessages(t.Context(), []int64{messageID})
		require.NoError(err)
	}
	var personID int64
	require.NoError(f.Store.DB().QueryRowContext(t.Context(),
		`SELECT person_id FROM person_contact_state`).Scan(&personID))
	incremental, err := f.Store.ContactStateContext(
		t.Context(), personID, time.Now())
	require.NoError(err)
	incrementalRefs := projectedActivityRefs(t, f.Store)

	require.NoError(clearProjectorDerivedState(t.Context(), f.Store))
	_, err = projector.RunBackstop(t.Context())
	require.NoError(err)
	backfilled, err := f.Store.ContactStateContext(
		t.Context(), personID, time.Now())
	require.NoError(err)
	incremental.ComputedAt = backfilled.ComputedAt
	assert.Equal(incremental, backfilled)
	assert.Equal(incrementalRefs, projectedActivityRefs(t, f.Store))
}

type failingActivityProjectorStore struct {
	projectorStore

	err error
}

type alwaysStaleProjectorStore struct {
	projectorStore

	calls atomic.Int64
	loads atomic.Int64
}

func (s *alwaysStaleProjectorStore) ProjectActivityBatchContext(
	context.Context,
	[]activityrepo.Projection,
) (activityrepo.ProjectionResult, error) {
	s.calls.Add(1)
	return activityrepo.ProjectionResult{}, &activityrepo.ErrProjectionStale{
		Reason: "injected stale token",
	}
}

func (s *alwaysStaleProjectorStore) LoadActivityCandidatesByIDContext(
	ctx context.Context,
	messageIDs []int64,
) ([]activityrecord.Candidate, error) {
	s.loads.Add(1)
	return s.projectorStore.LoadActivityCandidatesByIDContext(ctx, messageIDs)
}

// activityTouch renders a metadata payload that requeues a message without
// changing its derived event; see the store package helper of the same name.
func activityTouch(marker string) string {
	return `{"touch":` + strconv.Quote(marker) + `}`
}

type reclassifyingStaleProjectorStore struct {
	projectorStore

	Store     *store.Store
	messageID int64
	calls     atomic.Int64
	loads     atomic.Int64
	once      sync.Once
	err       error
}

func (s *reclassifyingStaleProjectorStore) ProjectActivityBatchContext(
	ctx context.Context,
	items []activityrepo.Projection,
) (activityrepo.ProjectionResult, error) {
	s.calls.Add(1)
	first := false
	s.once.Do(func() {
		first = true
		_, s.err = s.Store.DB().ExecContext(ctx, s.Store.Rebind(`
			UPDATE messages
			SET deleted_from_source_at = CURRENT_TIMESTAMP
			WHERE id = ?
		`), s.messageID)
	})
	if s.err != nil {
		return activityrepo.ProjectionResult{}, s.err
	}
	if first {
		return activityrepo.ProjectionResult{},
			&activityrepo.ErrProjectionStale{
				MessageID: s.messageID,
				Reason:    "candidate changed before commit",
			}
	}
	return activityrepo.New(s.Store).ProjectActivityBatchContext(ctx, items)
}

func (s *reclassifyingStaleProjectorStore) LoadActivityCandidatesByIDContext(
	ctx context.Context,
	messageIDs []int64,
) ([]activityrecord.Candidate, error) {
	s.loads.Add(1)
	return activityrepo.New(s.Store).LoadActivityCandidatesByIDContext(ctx, messageIDs)
}

type postDrainRepairFailureStore struct {
	projectorStore

	Store     *store.Store
	messageID int64
	repaired  time.Time
	once      sync.Once
	hookErr   error
	failure   error
}

func (r *postDrainRepairFailureStore) StaleContactStatePersonsContext(
	ctx context.Context,
	limit int,
) ([]int64, error) {
	personIDs, err := activityrepo.New(r.Store).StaleContactStatePersonsContext(ctx, limit)
	if err != nil {
		return nil, err
	}
	r.once.Do(func() {
		_, r.hookErr = r.Store.DB().ExecContext(ctx, r.Store.Rebind(`
			UPDATE messages SET sent_at = ? WHERE id = ?
		`), r.repaired, r.messageID)
		if r.hookErr == nil {
			r.hookErr = r.MarkAllContactStateDirtyContext(ctx)
		}
	})
	return personIDs, r.hookErr
}

func (r *postDrainRepairFailureStore) ProjectActivityBatchContext(
	context.Context,
	[]activityrepo.Projection,
) (activityrepo.ProjectionResult, error) {
	return activityrepo.ProjectionResult{}, r.failure
}

func (f *failingActivityProjectorStore) ProjectActivityBatchContext(
	context.Context,
	[]activityrepo.Projection,
) (activityrepo.ProjectionResult, error) {
	return activityrepo.ProjectionResult{}, f.err
}

type timezoneRacingProjectorStore struct {
	projectorStore

	once sync.Once
	err  error
}

type failNthActivityProjectorStore struct {
	projectorStore

	calls  atomic.Int64
	failAt int64
	err    error
}

func (f *failNthActivityProjectorStore) ProjectActivityBatchContext(
	ctx context.Context,
	items []activityrepo.Projection,
) (activityrepo.ProjectionResult, error) {
	if f.calls.Add(1) == f.failAt {
		return activityrepo.ProjectionResult{}, f.err
	}
	return f.projectorStore.ProjectActivityBatchContext(ctx, items)
}

type mutatingAfterProjectionStore struct {
	projectorStore

	Store     *store.Store
	messageID int64
	once      sync.Once
	err       error
}

func (m *mutatingAfterProjectionStore) ProjectActivityBatchContext(
	ctx context.Context,
	items []activityrepo.Projection,
) (activityrepo.ProjectionResult, error) {
	result, err := activityrepo.New(m.Store).ProjectActivityBatchContext(ctx, items)
	if err != nil {
		return result, err
	}
	m.once.Do(func() {
		_, m.err = m.Store.DB().ExecContext(ctx, m.Store.Rebind(`
			UPDATE messages SET metadata = '{"touch":"changed while projecting"}'
			WHERE id = ?
		`), m.messageID)
	})
	return result, m.err
}

type identityRacingProjectorStore struct {
	projectorStore

	Store *store.Store
	once  sync.Once
	err   error
}

type recomputeRevisionRacingStore struct {
	projectorStore

	Store    *store.Store
	sourceID int64
	once     sync.Once
	calls    atomic.Int64
	err      error
}

func (r *recomputeRevisionRacingStore) StaleContactStatePersonsContext(
	ctx context.Context,
	limit int,
) ([]int64, error) {
	r.calls.Add(1)
	personIDs, err := activityrepo.New(r.Store).StaleContactStatePersonsContext(ctx, limit)
	if err != nil || len(personIDs) == 0 {
		return personIDs, err
	}
	r.once.Do(func() {
		r.err = r.Store.AddAccountIdentityContext(
			ctx,
			r.sourceID, "recompute-epoch-owner@example.com", "manual")
	})
	return personIDs, r.err
}

func (r *identityRacingProjectorStore) ProjectActivityBatchContext(
	ctx context.Context,
	items []activityrepo.Projection,
) (activityrepo.ProjectionResult, error) {
	r.once.Do(func() {
		r.err = r.Store.AddAccountIdentityContext(
			ctx,
			items[0].Token.SourceID, "epoch-race-owner@example.com", "manual")
	})
	if r.err != nil {
		return activityrepo.ProjectionResult{}, r.err
	}
	return activityrepo.New(r.Store).ProjectActivityBatchContext(ctx, items)
}

func clearProjectorDerivedState(ctx context.Context, st *store.Store) error {
	for _, statement := range []string{
		`DELETE FROM person_contact_state`,
		`DELETE FROM activity_event_persons`,
		`DELETE FROM activity_events`,
	} {
		if _, err := st.DB().ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	return nil
}

func projectedActivityRefs(t *testing.T, st *store.Store) []string {
	t.Helper()
	rows, err := st.DB().QueryContext(t.Context(), `
		SELECT ref_kind, message_id
		FROM activity_events
		ORDER BY ref_kind, message_id
	`)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	var refs []string
	for rows.Next() {
		var kind string
		var messageID int64
		require.NoError(t, rows.Scan(&kind, &messageID))
		refs = append(refs, kind+":"+formatProjectorID(messageID))
	}
	require.NoError(t, rows.Err())
	return refs
}

func (r *timezoneRacingProjectorStore) ProjectActivityBatchContext(
	ctx context.Context,
	items []activityrepo.Projection,
) (activityrepo.ProjectionResult, error) {
	r.once.Do(func() {
		helper, err := NewProjector(r.projectorStore, Options{
			Timezone: "America/New_York", BatchSize: 1,
		})
		if err != nil {
			r.err = err
			return
		}
		if _, err := helper.RunOnce(ctx); err != nil {
			r.err = err
			return
		}
		_, r.err = r.ClaimActivityTimezoneTransitionContext(
			ctx, "Pacific/Kiritimati")
	})
	if r.err != nil {
		return activityrepo.ProjectionResult{}, r.err
	}
	return r.projectorStore.ProjectActivityBatchContext(ctx, items)
}

func projectorFixture(
	t *testing.T,
	occurredAt time.Time,
	dateOnly bool,
) (*storetest.Fixture, int64, int64) {
	t.Helper()
	f := storetest.New(t)
	return seedProjectorFixture(t, f, occurredAt, dateOnly)
}

func seedProjectorFixture(
	t *testing.T,
	f *storetest.Fixture,
	occurredAt time.Time,
	dateOnly bool,
) (*storetest.Fixture, int64, int64) {
	t.Helper()
	require.NoError(t, f.Store.AddAccountIdentity(
		f.Source.ID, "owner@example.com", "manual"))
	owner := f.EnsureParticipant("owner@example.com", "Owner", "example.com")
	counterpart := f.EnsureParticipant(
		"counterpart@example.com", "Counterpart", "example.com")
	person, created, err := f.Store.CreatePersonFromParticipant(counterpart)
	require.NoError(t, err)
	require.True(t, created)
	message := f.NewMessage().
		WithSourceMessageID("projector-fixture").
		WithSentAt(occurredAt).
		Build()
	if dateOnly {
		message.MessageType = "calendar_event"
	}
	messageID, err := f.Store.UpsertMessage(message)
	require.NoError(t, err)
	require.NoError(t, f.Store.ReplaceMessageRecipients(
		messageID, "from", []int64{counterpart}, []string{"Counterpart"}))
	require.NoError(t, f.Store.ReplaceMessageRecipients(
		messageID, "to", []int64{owner}, []string{"Owner"}))
	if dateOnly {
		require.NoError(t, f.Store.SetMessageMetadata(messageID,
			sql.NullString{String: `{"all_day":true}`, Valid: true}))
	}
	return f, messageID, person.ID
}

var concurrentActivityStoreSequence atomic.Uint64

func newConcurrentActivityStores(t *testing.T) (*store.Store, *store.Store) {
	t.Helper()
	databaseURL := os.Getenv("MSGVAULT_TEST_DB")
	var first, second *store.Store
	if strings.HasPrefix(databaseURL, "postgres://") ||
		strings.HasPrefix(databaseURL, "postgresql://") {
		schema := fmt.Sprintf(
			"msgvault_activity_concurrency_%d_%d",
			time.Now().UnixNano(),
			concurrentActivityStoreSequence.Add(1),
		)
		setup, err := sql.Open("pgx", databaseURL)
		require.NoError(t, err)
		_, err = setup.ExecContext(t.Context(), "CREATE SCHEMA "+schema)
		require.NoError(t, err)
		require.NoError(t, setup.Close())
		separator := "?"
		if strings.Contains(databaseURL, "?") {
			separator = "&"
		}
		testURL := databaseURL + separator + "search_path=" + schema
		first, err = store.Open(testURL)
		require.NoError(t, err)
		second, err = store.Open(testURL)
		require.NoError(t, err)
		// Cleanup runs after t.Context() is canceled.
		t.Cleanup(func() {
			_ = first.Close()
			_ = second.Close()
			cleanup, cleanupErr := sql.Open("pgx", databaseURL)
			if cleanupErr == nil {
				_, _ = cleanup.ExecContext(context.WithoutCancel(t.Context()), "DROP SCHEMA "+schema+" CASCADE")
				_ = cleanup.Close()
			}
		})
	} else {
		databasePath := filepath.Join(t.TempDir(), "activity-concurrency.db")
		var err error
		first, err = store.OpenForTest(t.Context(), databasePath)
		require.NoError(t, err)
		second, err = store.OpenForTest(t.Context(), databasePath)
		require.NoError(t, err)
		t.Cleanup(func() {
			_ = first.Close()
			_ = second.Close()
		})
	}
	require.NoError(t, first.InitSchema())
	return first, second
}

func projectorManyFixture(
	t *testing.T,
	count int,
) (*storetest.Fixture, int64) {
	t.Helper()
	f := storetest.New(t)
	require.NoError(t, f.Store.AddAccountIdentity(
		f.Source.ID, "owner@example.com", "manual"))
	owner := f.EnsureParticipant("owner@example.com", "Owner", "example.com")
	counterpart := f.EnsureParticipant(
		"counterpart@example.com", "Counterpart", "example.com")
	_, _, err := f.Store.CreatePersonFromParticipant(counterpart)
	require.NoError(t, err)
	var last int64
	for index := range count {
		last = f.NewMessage().
			WithSourceMessageID(fmt.Sprintf("projector-many-%d", index)).
			WithSentAt(time.Date(
				2026, 7, 31, 0, index, 0, 0, time.UTC)).
			Create(t, f.Store)
		require.NoError(t, f.Store.ReplaceMessageRecipients(
			last, "from", []int64{counterpart}, []string{"Counterpart"}))
		require.NoError(t, f.Store.ReplaceMessageRecipients(
			last, "to", []int64{owner}, []string{"Owner"}))
	}
	return f, last
}

func formatProjectorID(value int64) string {
	return strconv.FormatInt(value, 10)
}

func TestRevisionReconciliationResumesAcrossBoundedRuns(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f, lastID := projectorManyFixture(t, 7)
	initial, err := NewProjector(activityrepo.New(f.Store), Options{Timezone: "UTC", BatchSize: 1})
	require.NoError(err)
	_, err = initial.RunOnce(t.Context())
	require.NoError(err)
	require.NoError(f.Store.AddAccountIdentity(f.Source.ID, "alias@example.com", "manual"))
	revisions, err := activityrepo.New(f.Store).ContactRevisionsContext(t.Context())
	require.NoError(err)
	var total int
	previousCursor := int64(-1)
	for range 10 {
		// Reconstruct the projector to prove progress is durable.
		observed := &recordActivityScanStore{projectorStore: activityrepo.New(f.Store), Store: f.Store}
		p, err := NewProjector(observed, Options{Timezone: "UTC", BatchSize: 1, MaxBatches: 2})
		require.NoError(err)
		result, err := p.RunOnce(t.Context())
		require.True(err == nil || errors.Is(err, ErrWorkRemaining), "%v", err)
		require.NotEmpty(observed.afterIDs)
		assert.Greater(observed.afterIDs[0], previousCursor, "a new projector resumes beyond the previous pass start")
		previousCursor = observed.afterIDs[0]
		assert.LessOrEqual(result.Batches, 2)
		total += result.Processed
		if err == nil {
			break
		}
		got, reconciled, err := activityrepo.New(f.Store).ActivityReconciledRevisionsContext(t.Context())
		require.NoError(err)
		assert.True(reconciled)
		assert.NotEqual(revisions, got, "partial runs cannot declare the epoch reconciled")
	}
	assert.Equal(7, total, "committed batches are not replayed on resume")
	got, reconciled, err := activityrepo.New(f.Store).ActivityReconciledRevisionsContext(t.Context())
	require.NoError(err)
	assert.True(reconciled)
	assert.Equal(revisions, got)
	candidates, err := activityrepo.New(f.Store).ScanForActivityProjectionContext(t.Context(), 0, 10)
	require.NoError(err)
	assert.Empty(candidates)
	watermark, err := activityrepo.New(f.Store).ActivityWatermarkContext(t.Context())
	require.NoError(err)
	assert.Equal(lastID, watermark)
}

func TestRevisionReconciliationResumesAcrossIdentityChanges(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f, _ := projectorManyFixture(t, 7)
	initial, err := NewProjector(activityrepo.New(f.Store), Options{Timezone: "UTC", BatchSize: 1})
	require.NoError(err)
	_, err = initial.RunOnce(t.Context())
	require.NoError(err)

	var cursor int64
	var complete bool
	for run := range 12 {
		if run < 3 {
			require.NoError(f.Store.AddAccountIdentityContext(t.Context(), f.Source.ID,
				fmt.Sprintf("alias-%d@example.com", run), "manual"))
		}
		observed := &recordActivityScanStore{projectorStore: activityrepo.New(f.Store), Store: f.Store}
		p, err := NewProjector(observed, Options{Timezone: "UTC", BatchSize: 1, MaxBatches: 2})
		require.NoError(err)
		_, err = p.RunOnce(t.Context())
		require.True(err == nil || errors.Is(err, ErrWorkRemaining), "%v", err)
		require.NotEmpty(observed.afterIDs)
		assert.Equal(cursor, observed.afterIDs[0], "resume the last committed position despite identity churn")
		cursor, err = activityrepo.New(f.Store).ActivityProjectionCursorContext(t.Context(), "revisions", "")
		require.NoError(err)
		current, err := activityrepo.New(f.Store).ContactRevisionsContext(t.Context())
		require.NoError(err)
		got, ok, err := activityrepo.New(f.Store).ActivityReconciledRevisionsContext(t.Context())
		require.NoError(err)
		require.True(ok)
		candidates, err := activityrepo.New(f.Store).ScanForActivityProjectionContext(t.Context(), 0, 10)
		require.NoError(err)
		if len(candidates) == 0 {
			assert.Equal(current, got)
			complete = true
			break
		}
	}
	assert.True(complete, "reconciliation completes once identity churn stops")
}

func TestRevisionReconciliationFiniteIdentityChurn(t *testing.T) {
	for _, changes := range []int{projectorPassRetries - 1, projectorPassRetries} {
		t.Run(fmt.Sprintf("changes_%d", changes), func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			f, _ := projectorManyFixture(t, 7)
			initial, err := NewProjector(activityrepo.New(f.Store), Options{Timezone: "UTC", BatchSize: 1})
			require.NoError(err)
			_, err = initial.RunOnce(t.Context())
			require.NoError(err)
			require.NoError(f.Store.AddAccountIdentityContext(t.Context(), f.Source.ID, "start@example.com", "manual"))
			candidates, err := activityrepo.New(f.Store).ScanForActivityProjectionContext(t.Context(), 0, 1)
			require.NoError(err)
			require.Len(candidates, 1)
			tracing := &finiteRevisionChurnStore{
				projectorStore: activityrepo.New(f.Store), Store: f.Store,
				sourceID: f.Source.ID, firstID: candidates[0].MessageID, maxChanges: changes,
				freshnessChanges: changes == projectorPassRetries,
			}
			p, err := NewProjector(tracing, Options{Timezone: "UTC", BatchSize: 1})
			require.NoError(err)
			_, err = p.RunOnce(t.Context())
			if changes < projectorPassRetries {
				require.GreaterOrEqual(len(tracing.afterIDs), 3)
				assert.Equal(tracing.firstID, tracing.afterIDs[2], "epoch retry keeps committed progress")
				require.NoError(err, "manual build retains the base retry tolerance for finite identity churn")
			} else {
				require.ErrorContains(err, fmt.Sprintf("identity reconciliation did not stabilize after %d passes", projectorPassRetries))
				assert.Equal(projectorPassRetries, tracing.zeroStartRemainders, "stale walks starting at zero spend the retry budget")
			}
			assert.Equal(changes, tracing.changes)
			current, readErr := activityrepo.New(f.Store).ContactRevisionsContext(t.Context())
			require.NoError(readErr)
			got, ok, readErr := activityrepo.New(f.Store).ActivityReconciledRevisionsContext(t.Context())
			require.NoError(readErr)
			require.True(ok)
			stale, readErr := activityrepo.New(f.Store).ScanForActivityProjectionContext(t.Context(), 0, 10)
			require.NoError(readErr)
			if err == nil {
				assert.Equal(current, got)
				assert.Empty(stale)
			} else {
				assert.NotEqual(current, got)
				assert.NotEmpty(stale)
			}
		})
	}
}

type finiteRevisionChurnStore struct {
	recordActivityScanStore

	sourceID, firstID                            int64
	changes, maxChanges                          int
	freshnessChanges, tailReached, startedAtZero bool
	zeroStartRemainders                          int
}

func (s *finiteRevisionChurnStore) SetActivityProjectionCursorContext(ctx context.Context, pass, token string, afterID int64) error {
	if err := activityrepo.New(s.Store).SetActivityProjectionCursorContext(ctx, pass, token, afterID); err != nil {
		return err
	}
	if !s.freshnessChanges && pass == "revisions" && afterID == s.firstID && s.changes < s.maxChanges {
		s.changes++
		return s.Store.AddAccountIdentityContext(ctx, s.sourceID,
			fmt.Sprintf("churn-%d@example.com", s.changes), "manual")
	}
	return nil
}

func (s *finiteRevisionChurnStore) ActivityProjectionCursorContext(ctx context.Context, pass, token string) (int64, error) {
	afterID, err := activityrepo.New(s.Store).ActivityProjectionCursorContext(ctx, pass, token)
	if pass == "revisions" {
		s.startedAtZero = afterID == 0
	}
	return afterID, err
}

func (s *finiteRevisionChurnStore) ScanForActivityProjectionContext(ctx context.Context, afterID int64, limit int) ([]activityrecord.Candidate, error) {
	// An identity write can race the gap after the final queue drain and before
	// the freshness scan, leaving stale rows even after a walk started at zero.
	freshness := s.freshnessChanges && s.tailReached && afterID == 0
	if freshness {
		s.tailReached = false
		if s.changes < s.maxChanges {
			s.changes++
			if err := s.Store.AddAccountIdentityContext(ctx, s.sourceID,
				fmt.Sprintf("churn-%d@example.com", s.changes), "manual"); err != nil {
				return nil, err
			}
		}
	}
	items, err := s.recordActivityScanStore.ScanForActivityProjectionContext(ctx, afterID, limit)
	if err == nil {
		if afterID > 0 && len(items) == 0 {
			s.tailReached = true
		}
		if freshness && s.startedAtZero && len(items) > 0 {
			s.zeroStartRemainders++
		}
	}
	return items, err
}

func TestBoundedProjectionCompletesConfigurationTransitions(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f, _ := projectorManyFixture(t, 7)
	for _, timezone := range []string{"UTC", "America/New_York"} {
		var total int
		for range 15 {
			p, err := NewProjector(activityrepo.New(f.Store), Options{Timezone: timezone, BatchSize: 1, MaxBatches: 2})
			require.NoError(err)
			result, err := p.RunOnce(t.Context())
			require.True(err == nil || errors.Is(err, ErrWorkRemaining), "%v", err)
			assert.LessOrEqual(result.Batches, 2)
			total += result.Processed
			if err == nil {
				break
			}
		}
		assert.Equal(7, total, "a partial configuration pass resumes from its committed cursor")
		transition, err := activityrepo.New(f.Store).ActivityTimezoneTransitionContext(t.Context())
		require.NoError(err)
		assert.False(transition.Active)
		assert.Equal(timezone, transition.Target)
	}
}

func TestProjectionYieldsAtBatchBoundary(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f, _ := projectorManyFixture(t, 5)
	initial, err := NewProjector(activityrepo.New(f.Store), Options{Timezone: "UTC", BatchSize: 1})
	require.NoError(err)
	_, err = initial.RunOnce(t.Context())
	require.NoError(err)
	require.NoError(f.Store.AddAccountIdentity(f.Source.ID, "yield-alias@example.com", "manual"))
	ctx, preempt := jobctx.WithPreemption(t.Context())
	st := &preemptAfterActivityBatchStore{projectorStore: activityrepo.New(f.Store), preempt: preempt}
	p, err := NewProjector(st, Options{Timezone: "UTC", BatchSize: 1})
	require.NoError(err)
	result, err := p.RunOnce(ctx)
	require.ErrorIs(err, ErrWorkRemaining)
	assert.Equal(1, result.Processed)
	require.NoError(ctx.Err(), "cooperative yield finishes the committed batch")
	result, err = initial.RunOnce(t.Context())
	require.NoError(err)
	assert.Equal(4, result.Processed)
}

type preemptAfterActivityBatchStore struct {
	projectorStore

	preempt func()
}

func (s *preemptAfterActivityBatchStore) ProjectActivityBatchContext(ctx context.Context, items []activityrepo.Projection) (activityrepo.ProjectionResult, error) {
	result, err := s.projectorStore.ProjectActivityBatchContext(ctx, items)
	if err == nil {
		s.preempt()
	}
	return result, err
}

type recordActivityScanStore struct {
	projectorStore

	Store    *store.Store
	afterIDs []int64
}

func (s *recordActivityScanStore) ScanForActivityProjectionContext(ctx context.Context, afterID int64, limit int) ([]activityrecord.Candidate, error) {
	s.afterIDs = append(s.afterIDs, afterID)
	return s.projectorStore.ScanForActivityProjectionContext(ctx, afterID, limit)
}

func TestTimezoneTransitionResumesAcrossIdentityChange(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f, _ := projectorManyFixture(t, 7)
	initial, err := NewProjector(activityrepo.New(f.Store), Options{Timezone: "UTC", BatchSize: 1})
	require.NoError(err)
	_, err = initial.RunOnce(t.Context())
	require.NoError(err)
	limited, err := NewProjector(activityrepo.New(f.Store), Options{Timezone: "America/New_York", BatchSize: 1, MaxBatches: 2})
	require.NoError(err)
	_, err = limited.RunOnce(t.Context())
	require.ErrorIs(err, ErrWorkRemaining)
	require.NoError(f.Store.AddAccountIdentity(f.Source.ID, "tz-alias@example.com", "manual"))
	observed := &recordActivityScanAllStore{projectorStore: activityrepo.New(f.Store)}
	resumed, err := NewProjector(observed, Options{Timezone: "America/New_York", BatchSize: 1, MaxBatches: 2})
	require.NoError(err)
	_, err = resumed.RunOnce(t.Context())
	require.ErrorIs(err, ErrWorkRemaining)
	require.NotEmpty(observed.afterIDs)
	assert.Positive(observed.afterIDs[0], "an identity change does not restart the timezone scan")
	for range 15 {
		_, err = resumed.RunOnce(t.Context())
		require.True(err == nil || errors.Is(err, ErrWorkRemaining), "%v", err)
		if err == nil {
			break
		}
	}
	require.NoError(err)
	transition, err := activityrepo.New(f.Store).ActivityTimezoneTransitionContext(t.Context())
	require.NoError(err)
	assert.False(transition.Active)
	assert.Equal("America/New_York", transition.Target)
	candidates, err := activityrepo.New(f.Store).ScanForActivityProjectionContext(t.Context(), 0, 10)
	require.NoError(err)
	assert.Empty(candidates, "identity reconciliation re-projects rows the timezone scan stamped earlier")
}

type recordActivityScanAllStore struct {
	projectorStore

	afterIDs []int64
}

func (s *recordActivityScanAllStore) ScanAllActivityCandidatesContext(ctx context.Context, afterID int64, limit int) ([]activityrecord.Candidate, error) {
	s.afterIDs = append(s.afterIDs, afterID)
	return s.projectorStore.ScanAllActivityCandidatesContext(ctx, afterID, limit)
}

func TestConversationExpansionHonorsPreemptionAndBatchBudget(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f, _ := projectorManyFixture(t, 3)
	initial, err := NewProjector(activityrepo.New(f.Store), Options{Timezone: "UTC"})
	require.NoError(err)
	_, err = initial.RunOnce(t.Context())
	require.NoError(err)
	member := f.EnsureParticipant("new-member@example.com", "New Member", "example.com")
	require.NoError(f.Store.EnsureConversationParticipant(f.ConvID, member, "member"))
	var before, after int64
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), `SELECT SUM(revision) FROM activity_projection_queue`).Scan(&before))
	ctx, preempt := jobctx.WithPreemption(t.Context())
	preempt()
	result, err := initial.RunOnce(ctx)
	require.ErrorIs(err, ErrWorkRemaining)
	assert.Zero(result.Batches)
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), `SELECT SUM(revision) FROM activity_projection_queue`).Scan(&after))
	assert.Equal(before, after, "preemption leaves membership expansion untouched")
	var pending int
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM activity_projection_conversation_queue`).Scan(&pending))
	assert.Equal(1, pending)

	limited, err := NewProjector(activityrepo.New(f.Store), Options{Timezone: "UTC", MaxBatches: 1})
	require.NoError(err)
	result, err = limited.RunOnce(t.Context())
	require.ErrorIs(err, ErrWorkRemaining)
	assert.Zero(result.Processed, "expansion consumes the only batch before projection")
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM activity_projection_conversation_queue`).Scan(&pending))
	assert.Zero(pending)
}

func TestProjectorCompletesDespiteAnImpossibleMessageDate(t *testing.T) {
	for _, sentAt := range []time.Time{
		time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC),
		time.Date(9999, 12, 30, 0, 0, 0, 0, time.UTC),
	} {
		t.Run(sentAt.Format(time.DateOnly), func(t *testing.T) {
			require := require.New(t)
			f, _, _ := projectorFixture(t, sentAt, false)
			ordinary := f.NewMessage().WithSourceMessageID("ordinary").
				WithSentAt(time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC)).Build()
			_, err := f.Store.UpsertMessage(ordinary)
			require.NoError(err)
			projector, err := NewProjector(activityrepo.New(f.Store), Options{Timezone: "Asia/Tokyo", BatchSize: 10, MaxDirectCounterparts: 25})
			require.NoError(err)
			result, err := projector.RunOnce(t.Context())
			require.NoError(err)
			assert.Equal(t, 1, result.EventsWritten)
			queued, err := activityrepo.New(f.Store).ListActivityProjectionQueueContext(t.Context(), 10)
			require.NoError(err)
			assert.Empty(t, queued)
		})
	}
}
