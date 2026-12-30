package activityrepo_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/activityrecord"
	"go.kenn.io/msgvault/internal/store/activityrepo"
	"go.kenn.io/msgvault/internal/testutil/activityfixture"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestProjectActivityBatchMaintainsMonotoneExtremaAndReplayCount(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f, personID := activityfixture.New(t)
	older := time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC)
	newer := time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC)
	newerMessage := f.NewMessage().
		WithSourceMessageID("projection-newer").
		WithSentAt(newer).
		Create(t, f.Store)
	olderMessage := f.NewMessage().
		WithSourceMessageID("projection-older").
		WithSentAt(older).
		Create(t, f.Store)

	_, err := activityrepo.New(f.Store).ProjectActivityBatchContext(t.Context(), []activityrepo.Projection{
		activityfixture.ForMessage(t, f, newerMessage, personID, newer),
	})
	require.NoError(err)
	_, err = activityrepo.New(f.Store).ProjectActivityBatchContext(t.Context(), []activityrepo.Projection{
		activityfixture.ForMessage(t, f, olderMessage, personID, older),
	})
	require.NoError(err)

	state, err := f.Store.ContactStateContext(t.Context(), personID, newer)
	require.NoError(err)
	require.NotNil(state.FirstContactAt)
	require.NotNil(state.LastContactAt)
	assert.Equal(older, state.FirstContactAt.UTC())
	assert.Equal(newer, state.LastContactAt.UTC())
	assert.Equal(fmt.Sprintf("message:%d", olderMessage), state.FirstContactRef)
	assert.Equal(fmt.Sprintf("message:%d", newerMessage), state.LastContactRef)
	assert.Equal(int64(2), state.InteractionCount)

	_, err = activityfixture.Exec(t.Context(), f.Store,
		`UPDATE messages SET metadata = ? WHERE id = ?`, activityfixture.Touch("replayed"), newerMessage)
	require.NoError(err)
	replay := activityfixture.ForMessage(t, f, newerMessage, personID, newer)
	_, err = activityrepo.New(f.Store).ProjectActivityBatchContext(
		t.Context(), []activityrepo.Projection{replay})
	require.NoError(err)
	state, err = f.Store.ContactStateContext(t.Context(), personID, newer)
	require.NoError(err)
	assert.Equal(int64(2), state.InteractionCount,
		"reprojecting one native event cannot increment its interaction twice")
}

func TestProjectActivityBatchExactQueueReplayReportsNoContactWork(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f, personID := activityfixture.New(t)
	occurredAt := time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC)
	messageID := f.NewMessage().
		WithSourceMessageID("projection-exact-replay").
		WithSentAt(occurredAt).
		Create(t, f.Store)
	initial := activityfixture.ForMessage(
		t, f, messageID, personID, occurredAt)
	first, err := activityrepo.New(f.Store).ProjectActivityBatchContext(
		t.Context(), []activityrepo.Projection{initial})
	require.NoError(err)
	assert.Equal(1, first.ContactPersons)

	_, err = activityfixture.Exec(t.Context(), f.Store, `
		UPDATE activity_projection_queue
		SET revision = revision + 1
		WHERE message_id = ?
	`, messageID)
	require.NoError(err)
	replay := activityfixture.ForMessage(
		t, f, messageID, personID, occurredAt)
	result, err := activityrepo.New(f.Store).ProjectActivityBatchContext(
		t.Context(), []activityrepo.Projection{replay})
	require.NoError(err)
	assert.Zero(result.EventsWritten)
	assert.Zero(result.EventsRetracted)
	assert.Zero(result.ContactPersons,
		"queue-only exact replay must not report or lock contact work")
	state, err := f.Store.ContactStateContext(t.Context(), personID, occurredAt)
	require.NoError(err)
	assert.Equal(int64(1), state.InteractionCount)
}

func TestProjectActivityBatchBreaksTimestampTiesByMessageID(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f, personID := activityfixture.New(t)
	same := time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC)
	firstMessage := f.NewMessage().
		WithSourceMessageID("projection-tie-first").
		WithSentAt(same).
		Create(t, f.Store)
	secondMessage := f.NewMessage().
		WithSourceMessageID("projection-tie-second").
		WithSentAt(same).
		Create(t, f.Store)
	lowID, highID := firstMessage, secondMessage
	if lowID > highID {
		lowID, highID = highID, lowID
	}

	_, err := activityrepo.New(f.Store).ProjectActivityBatchContext(t.Context(), []activityrepo.Projection{
		activityfixture.ForMessage(t, f, highID, personID, same),
		activityfixture.ForMessage(t, f, lowID, personID, same),
	})
	require.NoError(err)
	state, err := f.Store.ContactStateContext(t.Context(), personID, same)
	require.NoError(err)
	assert.Equal(fmt.Sprintf("message:%d", lowID), state.FirstContactRef)
	assert.Equal(fmt.Sprintf("message:%d", highID), state.LastContactRef)
}

func TestProjectActivityBatchPreservesMeetingReferenceKindInContactState(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f, personID := activityfixture.New(t)
	occurredAt := time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC)
	message := f.NewMessage().
		WithSourceMessageID("projection-meeting-ref").
		WithSentAt(occurredAt).
		Build()
	message.MessageType = "calendar_event"
	messageID, err := f.Store.UpsertMessage(message)
	require.NoError(err)
	projection := activityfixture.ForMessage(
		t, f, messageID, personID, occurredAt)

	_, err = activityrepo.New(f.Store).ProjectActivityBatchContext(
		t.Context(), []activityrepo.Projection{projection})
	require.NoError(err)
	state, err := f.Store.ContactStateContext(t.Context(), personID, occurredAt)
	require.NoError(err)
	assert.Equal(fmt.Sprintf("meeting:%d", messageID), state.FirstContactRef)
	assert.Equal(fmt.Sprintf("meeting:%d", messageID), state.LastContactRef)
	assert.Equal(fmt.Sprintf("meeting:%d", messageID), state.LastInboundRef)
}

func TestProjectActivityBatchRetractsAndMovesDirectEvidenceAuthoritatively(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f, oldPersonID := activityfixture.New(t)
	newParticipant := f.EnsureParticipant(
		"moved-contact@example.com", "Moved Contact", "example.com")
	newPerson, created, err := f.Store.CreatePersonFromParticipant(newParticipant)
	require.NoError(err)
	require.True(created)
	occurredAt := time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC)
	messageID := f.NewMessage().
		WithSourceMessageID("projection-move").
		WithSentAt(occurredAt).
		Create(t, f.Store)

	initial := activityfixture.ForMessage(t, f, messageID, oldPersonID, occurredAt)
	_, err = activityrepo.New(f.Store).ProjectActivityBatchContext(
		t.Context(), []activityrepo.Projection{initial})
	require.NoError(err)
	assert.Equal(activityfixture.OneInboundContact(initial.Event),
		activityfixture.ReadStoredContact(t, f.Store, oldPersonID))

	_, err = activityfixture.Exec(t.Context(), f.Store,
		`UPDATE messages SET metadata = ? WHERE id = ?`, activityfixture.Touch("move"), messageID)
	require.NoError(err)
	moved := activityfixture.ForMessage(t, f, messageID, newPerson.ID, occurredAt)
	_, err = activityrepo.New(f.Store).ProjectActivityBatchContext(
		t.Context(), []activityrepo.Projection{moved})
	require.NoError(err)
	assert.Equal(activityfixture.StoredContact{},
		activityfixture.ReadStoredContact(t, f.Store, oldPersonID))
	assert.Equal(activityfixture.OneInboundContact(moved.Event),
		activityfixture.ReadStoredContact(t, f.Store, newPerson.ID))

	oldState, err := f.Store.ContactStateContext(t.Context(), oldPersonID, occurredAt)
	require.NoError(err)
	newState, err := f.Store.ContactStateContext(t.Context(), newPerson.ID, occurredAt)
	require.NoError(err)
	assert.Zero(oldState.InteractionCount)
	assert.Nil(oldState.LastContactAt)
	assert.Equal(int64(1), newState.InteractionCount)
	require.NotNil(newState.LastContactAt)
	assert.Equal(occurredAt, newState.LastContactAt.UTC())

	_, err = activityfixture.Exec(t.Context(), f.Store,
		`UPDATE messages SET metadata = ? WHERE id = ?`, activityfixture.Touch("retract"), messageID)
	require.NoError(err)
	retractionCandidate, err := activityrepo.New(f.Store).LoadQueuedActivityCandidatesContext(t.Context(), 10)
	require.NoError(err)
	require.Len(retractionCandidate, 1)
	candidate := retractionCandidate[0]
	retraction := activityrepo.Projection{
		Token: activityrepo.ProjectionToken{
			MessageID:               candidate.MessageID,
			Unsent:                  candidate.Unsent,
			SourceID:                candidate.SourceID,
			LastModified:            candidate.LastModified,
			Queue:                   candidate.Queue,
			TimezoneTransition:      candidate.TimezoneTransition,
			DirectLimitTransition:   candidate.DirectLimitTransition,
			IdentityRevision:        candidate.IdentityRevision,
			AccountIdentityRevision: candidate.AccountIdentityRevision,
			ConversationID:          candidate.ConversationID,
			ConversationType:        candidate.ConversationType,
			MessageType:             candidate.MessageType,
		},
	}
	_, err = activityrepo.New(f.Store).ProjectActivityBatchContext(
		t.Context(), []activityrepo.Projection{retraction})
	require.NoError(err)
	assert.Equal(activityfixture.StoredContact{},
		activityfixture.ReadStoredContact(t, f.Store, newPerson.ID))
	newState, err = f.Store.ContactStateContext(t.Context(), newPerson.ID, occurredAt)
	require.NoError(err)
	assert.Zero(newState.InteractionCount)
	assert.Nil(newState.LastContactAt)
}

func TestProjectActivityBatchRollsBackEveryItemOnLaterFailure(t *testing.T) {
	require := require.New(t)
	f, personID := activityfixture.New(t)
	occurredAt := time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC)
	firstMessage := f.NewMessage().
		WithSourceMessageID("projection-rollback-first").
		WithSentAt(occurredAt).
		Create(t, f.Store)
	secondMessage := f.NewMessage().
		WithSourceMessageID("projection-rollback-second").
		WithSentAt(occurredAt.Add(time.Hour)).
		Create(t, f.Store)
	first := activityfixture.ForMessage(t, f, firstMessage, personID, occurredAt)
	second := activityfixture.ForMessage(
		t, f, secondMessage, personID, occurredAt.Add(time.Hour))
	second.Event.Persons[0].PersonID = 9223372036854775000

	_, err := activityrepo.New(f.Store).ProjectActivityBatchContext(
		t.Context(), []activityrepo.Projection{first, second})
	require.Error(err)

	for _, messageID := range []int64{firstMessage, secondMessage} {
		var eventCount int
		require.NoError(activityfixture.QueryRow(t.Context(), f.Store,
			`SELECT COUNT(*) FROM activity_events WHERE message_id = ?`, messageID,
		).Scan(&eventCount))
		assert.Zero(t, eventCount)
		revision, processed := activityfixture.QueueState(t, f.Store, messageID)
		assert.Less(t, processed, revision)
	}
}

func TestProjectActivityBatchRestoresContactAfterAuthoritativeRetraction(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f, personID := activityfixture.New(t)
	occurredAt := time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC)
	messageID := f.NewMessage().
		WithSourceMessageID("projection-restore").
		WithSentAt(occurredAt).
		Create(t, f.Store)

	initial := activityfixture.ForMessage(t, f, messageID, personID, occurredAt)
	_, err := activityrepo.New(f.Store).ProjectActivityBatchContext(
		t.Context(), []activityrepo.Projection{initial})
	require.NoError(err)

	for _, subject := range []string{"retract", "restore"} {
		_, err = activityfixture.Exec(t.Context(), f.Store,
			`UPDATE messages SET metadata = ? WHERE id = ?`, activityfixture.Touch(subject), messageID)
		require.NoError(err)
		if subject == "retract" {
			candidates, loadErr := activityrepo.New(f.Store).LoadQueuedActivityCandidatesContext(
				t.Context(), 10)
			require.NoError(loadErr)
			require.Len(candidates, 1)
			candidate := candidates[0]
			_, err = activityrepo.New(f.Store).ProjectActivityBatchContext(
				t.Context(), []activityrepo.Projection{{
					Token: activityfixture.ForMessage(
						t, f, messageID, personID, occurredAt).Token,
				}})
			require.NoError(err)
			assert.Equal(messageID, candidate.MessageID)
			continue
		}
		restored := activityfixture.ForMessage(
			t, f, messageID, personID, occurredAt)
		_, err = activityrepo.New(f.Store).ProjectActivityBatchContext(
			t.Context(), []activityrepo.Projection{restored})
		require.NoError(err)
	}

	state, err := f.Store.ContactStateContext(t.Context(), personID, occurredAt)
	require.NoError(err)
	assert.Equal(int64(1), state.InteractionCount)
	require.NotNil(state.FirstContactAt)
	require.NotNil(state.LastContactAt)
	assert.Equal(occurredAt, state.FirstContactAt.UTC())
	assert.Equal(occurredAt, state.LastContactAt.UTC())
}

func TestProjectActivityBatchStaleItemRollsBackWholeBatch(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f, personID := activityfixture.New(t)
	occurredAt := time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC)
	firstMessage := f.NewMessage().
		WithSourceMessageID("projection-stale-first").
		WithSentAt(occurredAt).
		Create(t, f.Store)
	secondMessage := f.NewMessage().
		WithSourceMessageID("projection-stale-second").
		WithSentAt(occurredAt.Add(time.Hour)).
		Create(t, f.Store)
	first := activityfixture.ForMessage(t, f, firstMessage, personID, occurredAt)
	second := activityfixture.ForMessage(
		t, f, secondMessage, personID, occurredAt.Add(time.Hour))

	_, err := activityfixture.Exec(t.Context(), f.Store,
		`UPDATE messages SET metadata = ? WHERE id = ?`, activityfixture.Touch("changed"), secondMessage)
	require.NoError(err)
	_, err = activityrepo.New(f.Store).ProjectActivityBatchContext(
		t.Context(), []activityrepo.Projection{first, second})
	var stale *activityrepo.ErrProjectionStale
	require.ErrorAs(err, &stale)
	assert.Equal(secondMessage, stale.MessageID)

	for _, messageID := range []int64{firstMessage, secondMessage} {
		var count int
		require.NoError(activityfixture.QueryRow(t.Context(), f.Store,
			`SELECT COUNT(*) FROM activity_events WHERE message_id = ?`, messageID,
		).Scan(&count))
		assert.Zero(count)
		revision, processed := activityfixture.QueueState(t, f.Store, messageID)
		assert.Less(processed, revision)
	}
}

func TestProjectActivityBatchRejectsIdentityEpochMismatchWithoutAcknowledging(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f, personID := activityfixture.New(t)
	occurredAt := time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC)
	messageID := f.NewMessage().
		WithSourceMessageID("projection-identity-stale").
		WithSentAt(occurredAt).
		Create(t, f.Store)
	projection := activityfixture.ForMessage(
		t, f, messageID, personID, occurredAt)
	require.NoError(f.Store.AddAccountIdentity(
		f.Source.ID, "new-owner@example.com", "manual"))

	_, err := activityrepo.New(f.Store).ProjectActivityBatchContext(
		t.Context(), []activityrepo.Projection{projection})
	var stale *activityrepo.ErrProjectionStale
	require.ErrorAs(err, &stale)
	assert.Zero(stale.MessageID, "the whole identity epoch is stale")
	var eventCount int
	require.NoError(activityfixture.QueryRow(t.Context(), f.Store,
		`SELECT COUNT(*) FROM activity_events WHERE message_id = ?`, messageID,
	).Scan(&eventCount))
	assert.Zero(eventCount)
	revision, processed := activityfixture.QueueState(t, f.Store, messageID)
	assert.Less(processed, revision)
}

func TestProjectActivityBatchRejectsRetainedDrainedGenerationABA(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f, personID := activityfixture.New(t)
	occurredAt := time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC)
	messageID := f.NewMessage().
		WithSourceMessageID("projection-drained-aba").
		WithSentAt(occurredAt).
		Create(t, f.Store)
	initial := activityfixture.ForMessage(t, f, messageID, personID, occurredAt)
	_, err := activityrepo.New(f.Store).ProjectActivityBatchContext(
		t.Context(), []activityrepo.Projection{initial})
	require.NoError(err)

	_, err = activityfixture.Exec(t.Context(), f.Store,
		`UPDATE messages SET metadata = ? WHERE id = ?`, activityfixture.Touch("generation-2"), messageID)
	require.NoError(err)
	staleProjection := activityfixture.ForMessage(
		t, f, messageID, personID, occurredAt)
	_, err = activityfixture.Exec(t.Context(), f.Store,
		`UPDATE messages SET metadata = ? WHERE id = ?`, activityfixture.Touch("generation-3"), messageID)
	require.NoError(err)
	_, err = activityfixture.Exec(t.Context(), f.Store, `
		UPDATE activity_projection_queue SET processed_revision = revision
		WHERE message_id = ?
	`, messageID)
	require.NoError(err)

	_, err = activityrepo.New(f.Store).ProjectActivityBatchContext(
		t.Context(), []activityrepo.Projection{staleProjection})
	var stale *activityrepo.ErrProjectionStale
	require.ErrorAs(err, &stale)
	assert.Equal(messageID, stale.MessageID)
	revision, processed := activityfixture.QueueState(t, f.Store, messageID)
	assert.Equal(revision, processed,
		"the later drained generation must remain untouched")
}

func TestProjectActivityBatchReservesAbsentLegacyQueueAtomically(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f, personID := activityfixture.New(t)
	occurredAt := time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC)
	messageID := f.NewMessage().
		WithSourceMessageID("projection-legacy-queue").
		WithSentAt(occurredAt).
		Create(t, f.Store)
	_, err := activityfixture.Exec(t.Context(), f.Store,
		`DELETE FROM activity_projection_queue WHERE message_id = ?`, messageID)
	require.NoError(err)
	candidates, err := activityrepo.New(f.Store).ScanForActivityProjectionContext(t.Context(), 0, 10)
	require.NoError(err)
	require.Len(candidates, 1)
	assert.False(candidates[0].Queue.Exists)
	projection := activityfixture.FromCandidate(
		t, candidates[0], personID, occurredAt)

	start := make(chan struct{})
	results := make(chan error, 2)
	for range 2 {
		go func() {
			<-start
			_, projectErr := activityrepo.New(f.Store).ProjectActivityBatchContext(
				t.Context(), []activityrepo.Projection{projection})
			results <- projectErr
		}()
	}
	close(start)
	var successes, staleErrors int
	for range 2 {
		err := <-results
		if err == nil {
			successes++
			continue
		}
		if _, ok := errors.AsType[*activityrepo.ErrProjectionStale](err); ok {
			staleErrors++
			continue
		}
		require.NoError(err)
	}
	assert.Equal(1, successes)
	assert.Equal(1, staleErrors)
	revision, processed := activityfixture.QueueState(t, f.Store, messageID)
	assert.Equal(int64(1), revision)
	assert.Equal(revision, processed)
	state, err := f.Store.ContactStateContext(t.Context(), personID, occurredAt)
	require.NoError(err)
	assert.Equal(int64(1), state.InteractionCount)
}

func TestProjectActivityBatchConcurrentSameTokenCommitsOnce(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f, personID := activityfixture.New(t)
	occurredAt := time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC)
	messageID := f.NewMessage().
		WithSourceMessageID("projection-same-token").
		WithSentAt(occurredAt).
		Create(t, f.Store)
	projection := activityfixture.ForMessage(
		t, f, messageID, personID, occurredAt)

	start := make(chan struct{})
	results := make(chan error, 2)
	for range 2 {
		go func() {
			<-start
			_, projectErr := activityrepo.New(f.Store).ProjectActivityBatchContext(
				t.Context(), []activityrepo.Projection{projection})
			results <- projectErr
		}()
	}
	close(start)
	var successes, staleErrors int
	for range 2 {
		err := <-results
		if err == nil {
			successes++
			continue
		}
		if _, ok := errors.AsType[*activityrepo.ErrProjectionStale](err); ok {
			staleErrors++
			continue
		}
		require.NoError(err)
	}
	assert.Equal(1, successes)
	assert.Equal(1, staleErrors)
	state, err := f.Store.ContactStateContext(t.Context(), personID, occurredAt)
	require.NoError(err)
	assert.Equal(int64(1), state.InteractionCount)
}

func TestProjectActivityBatchRacingMutationLeavesPendingGeneration(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f, personID := activityfixture.New(t)
	occurredAt := time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC)
	messageID := f.NewMessage().
		WithSourceMessageID("projection-racing-mutation").
		WithSentAt(occurredAt).
		Create(t, f.Store)
	projection := activityfixture.ForMessage(
		t, f, messageID, personID, occurredAt)

	start := make(chan struct{})
	projectResult := make(chan error, 1)
	mutationResult := make(chan error, 1)
	go func() {
		<-start
		_, err := activityrepo.New(f.Store).ProjectActivityBatchContext(
			t.Context(), []activityrepo.Projection{projection})
		projectResult <- err
	}()
	go func() {
		<-start
		_, err := activityfixture.Exec(t.Context(), f.Store,
			`UPDATE messages SET metadata = ? WHERE id = ?`, activityfixture.Touch("raced"), messageID)
		mutationResult <- err
	}()
	close(start)
	require.NoError(<-mutationResult)
	projectErr := <-projectResult
	if projectErr != nil {
		var stale *activityrepo.ErrProjectionStale
		require.ErrorAs(projectErr, &stale)
	}
	revision, processed := activityfixture.QueueState(t, f.Store, messageID)
	assert.Greater(revision, processed,
		"a mutation before or behind projection must leave discoverable work")
}

func TestProjectActivityBatchLocksMessageBeforeQueueOnPostgreSQL(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f, personID := activityfixture.New(t)
	if !f.Store.IsPostgreSQL() {
		t.Skip("PostgreSQL row-lock barrier")
	}
	occurredAt := time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC)
	messageID := f.NewMessage().
		WithSourceMessageID("projection-lock-order").
		WithSentAt(occurredAt).
		Create(t, f.Store)
	projection := activityfixture.ForMessage(
		t, f, messageID, personID, occurredAt)

	blocker, err := f.Store.DB().BeginTx(t.Context(), nil)
	require.NoError(err)
	blockerDone := false
	t.Cleanup(func() {
		if !blockerDone {
			_ = blocker.Rollback()
		}
	})
	var queueRevision int64
	require.NoError(blocker.QueryRowContext(t.Context(),
		f.Store.Rebind(`
			SELECT revision
			FROM activity_projection_queue
			WHERE message_id = ?
			FOR UPDATE
		`), messageID).Scan(&queueRevision))

	projectResult := make(chan error, 1)
	go func() {
		_, projectErr := activityrepo.New(f.Store).ProjectActivityBatchContext(
			t.Context(), []activityrepo.Projection{projection})
		projectResult <- projectErr
	}()
	activityfixture.WaitForLockWait(t, f.Store, "%activity_projection_queue%")

	mutationResult := make(chan error, 1)
	go func() {
		_, mutationErr := activityfixture.Exec(t.Context(), f.Store,
			`UPDATE messages SET metadata = ? WHERE id = ?`,
			activityfixture.Touch("blocked-behind-projection"), messageID)
		mutationResult <- mutationErr
	}()
	activityfixture.WaitForLockWait(t, f.Store, "%UPDATE messages SET metadata%")

	require.NoError(blocker.Commit())
	blockerDone = true
	require.NoError(<-projectResult)
	require.NoError(<-mutationResult)
	revision, processed := activityfixture.QueueState(t, f.Store, messageID)
	assert.Greater(revision, processed,
		"the mutation unblocked after projection must leave a higher generation")
}

func TestProjectActivityBatchPureAdditionDoesNotLockHistoricalEvidence(
	t *testing.T,
) {
	assert := assert.New(t)
	require := require.New(t)
	f, personID := activityfixture.New(t)
	if !f.Store.IsPostgreSQL() {
		t.Skip("PostgreSQL row-lock barrier")
	}
	base := time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC)
	historicalMessage := f.NewMessage().
		WithSourceMessageID("projection-addition-historical").
		WithSentAt(base).
		Create(t, f.Store)
	_, err := activityrepo.New(f.Store).ProjectActivityBatchContext(
		t.Context(), []activityrepo.Projection{
			activityfixture.ForMessage(
				t, f, historicalMessage, personID, base),
		})
	require.NoError(err)

	newMessage := f.NewMessage().
		WithSourceMessageID("projection-addition-new").
		WithSentAt(base.Add(time.Hour)).
		Create(t, f.Store)
	addition := activityfixture.ForMessage(
		t, f, newMessage, personID, base.Add(time.Hour))

	blocker, err := f.Store.DB().BeginTx(t.Context(), nil)
	require.NoError(err)
	blockerDone := false
	t.Cleanup(func() {
		if !blockerDone {
			_ = blocker.Rollback()
		}
	})
	var lockedMessageID int64
	require.NoError(blocker.QueryRowContext(t.Context(),
		f.Store.Rebind(`
			SELECT message_id
			FROM activity_event_persons
			WHERE message_id = ? AND person_id = ?
			FOR UPDATE
		`), historicalMessage, personID).Scan(&lockedMessageID))
	assert.Equal(historicalMessage, lockedMessageID)

	projectContext, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	result, err := activityrepo.New(f.Store).ProjectActivityBatchContext(
		projectContext, []activityrepo.Projection{addition})
	require.NoError(err,
		"pure addition must not scan-lock the person's historical evidence")
	assert.Equal(1, result.ContactPersons)
	require.NoError(blocker.Rollback())
	blockerDone = true

	state, err := f.Store.ContactStateContext(t.Context(), personID, base)
	require.NoError(err)
	assert.Equal(int64(2), state.InteractionCount)
}

func TestProjectActivityBatchRacingHardDeleteLeavesNoFreshGhostState(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f, personID := activityfixture.New(t)
	occurredAt := time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC)
	messageID := f.NewMessage().
		WithSourceMessageID("projection-racing-delete").
		WithSentAt(occurredAt).
		Create(t, f.Store)
	projection := activityfixture.ForMessage(
		t, f, messageID, personID, occurredAt)

	start := make(chan struct{})
	projectResult := make(chan error, 1)
	deleteResult := make(chan error, 1)
	go func() {
		<-start
		_, err := activityrepo.New(f.Store).ProjectActivityBatchContext(
			t.Context(), []activityrepo.Projection{projection})
		projectResult <- err
	}()
	go func() {
		<-start
		_, err := activityfixture.Exec(t.Context(), f.Store,
			`DELETE FROM messages WHERE id = ?`, messageID)
		deleteResult <- err
	}()
	close(start)
	require.NoError(<-deleteResult)
	projectErr := <-projectResult
	if projectErr != nil {
		var stale *activityrepo.ErrProjectionStale
		require.ErrorAs(projectErr, &stale)
	}

	var eventCount int
	require.NoError(activityfixture.QueryRow(t.Context(), f.Store,
		`SELECT COUNT(*) FROM activity_events WHERE message_id = ?`, messageID,
	).Scan(&eventCount))
	assert.Zero(eventCount)
	var stateCount int
	// SQLite returns an aggregate over a declared DATETIME column as an
	// untyped string, so database/sql cannot scan MAX(dirty_at) directly into
	// sql.NullTime. The invariant here is only that a surviving state row has a
	// non-NULL dirty marker; cast the aggregate to the portable representation
	// and keep that assertion independent of driver type metadata.
	var dirty sql.NullString
	err := activityfixture.QueryRow(t.Context(), f.Store, `
		SELECT COUNT(*), CAST(MAX(dirty_at) AS TEXT)
		FROM person_contact_state
		WHERE person_id = ?
	`, personID).Scan(&stateCount, &dirty)
	require.NoError(err)
	if stateCount > 0 {
		assert.True(dirty.Valid,
			"a committed projection deleted by cascade must remain recoverably dirty")
	}
}

func TestProjectActivityBatchRecomputesEveryContactRelevantChange(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(
			t *testing.T,
			f *storetest.Fixture,
			projection *activityrepo.Projection,
			personID int64,
		)
		// stored is the summary the second batch must save.
		stored func(event *activityrecord.Event) activityfixture.StoredContact
		check  func(
			t *testing.T,
			state store.ContactState,
			original time.Time,
		)
	}{
		{
			name: "direct to co-presence",
			mutate: func(
				_ *testing.T,
				_ *storetest.Fixture,
				projection *activityrepo.Projection,
				_ int64,
			) {
				projection.Event.Persons[0].Evidence = activityrecord.EvidenceCoPresence
			},
			stored: func(*activityrecord.Event) activityfixture.StoredContact {
				return activityfixture.StoredContact{}
			},
			check: func(t *testing.T, state store.ContactState, _ time.Time) {
				t.Helper()
				assert.Zero(t, state.InteractionCount)
				assert.Nil(t, state.LastContactAt)
			},
		},
		{
			name: "redating",
			mutate: func(
				_ *testing.T,
				_ *storetest.Fixture,
				projection *activityrepo.Projection,
				_ int64,
			) {
				redated := projection.Event.OccurredAt.Add(72 * time.Hour)
				projection.Event.OccurredAt = redated
				projection.Event.LocalDate = redated.Format(time.DateOnly)
			},
			stored: activityfixture.OneInboundContact,
			check: func(t *testing.T, state store.ContactState, original time.Time) {
				t.Helper()
				require.NotNil(t, state.LastContactAt)
				assert.Equal(t, original.Add(72*time.Hour), state.LastContactAt.UTC())
			},
		},
		{
			name: "direction",
			mutate: func(
				_ *testing.T,
				_ *storetest.Fixture,
				projection *activityrepo.Projection,
				_ int64,
			) {
				projection.Event.Direction = activityrecord.DirectionOutbound
			},
			stored: func(event *activityrecord.Event) activityfixture.StoredContact {
				contact := activityfixture.OneInboundContact(event)
				contact.OutboundAt, contact.OutboundID = contact.InboundAt, contact.InboundID
				contact.InboundAt, contact.InboundID = nil, nil
				return contact
			},
			check: func(t *testing.T, state store.ContactState, original time.Time) {
				t.Helper()
				assert.Nil(t, state.LastInboundAt)
				require.NotNil(t, state.LastOutboundAt)
				assert.Equal(t, original, state.LastOutboundAt.UTC())
			},
		},
		{
			name: "channel source and owner",
			mutate: func(
				t *testing.T,
				f *storetest.Fixture,
				projection *activityrepo.Projection,
				_ int64,
			) {
				t.Helper()
				otherSource, err := f.Store.GetOrCreateSource(
					"gmail", "other-owner@example.com")
				require.NoError(t, err)
				_, err = activityfixture.Exec(t.Context(), f.Store,
					`UPDATE messages SET source_id = ? WHERE id = ?`,
					otherSource.ID, projection.Token.MessageID)
				require.NoError(t, err)
				_, err = f.Store.EnsureConversationWithType(
					f.Source.ID, "default-thread", "direct_chat", "Default Thread")
				require.NoError(t, err)
				candidates, err := activityrepo.New(f.Store).LoadQueuedActivityCandidatesContext(
					t.Context(), 10)
				require.NoError(t, err)
				require.Len(t, candidates, 1)
				updated := activityfixture.FromCandidate(
					t, candidates[0], projection.Event.Persons[0].PersonID,
					projection.Event.OccurredAt)
				*projection = updated
				projection.Event.OwnerAddress = "other-owner@example.com"
			},
			stored: activityfixture.OneInboundContact,
			check: func(t *testing.T, state store.ContactState, _ time.Time) {
				t.Helper()
				assert.Equal(t, activityrecord.ChannelChat, state.LastContactChannel)
				require.NotNil(t, state.LastContactSourceID)
				assert.Equal(t, "other-owner@example.com", state.LastContactOwner)
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			require := require.New(t)
			f, personID := activityfixture.New(t)
			occurredAt := time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC)
			messageID := f.NewMessage().
				WithSourceMessageID("projection-recompute-"+test.name).
				WithSentAt(occurredAt).
				Create(t, f.Store)
			initial := activityfixture.ForMessage(
				t, f, messageID, personID, occurredAt)
			_, err := activityrepo.New(f.Store).ProjectActivityBatchContext(
				t.Context(), []activityrepo.Projection{initial})
			require.NoError(err)
			require.Equal(activityfixture.OneInboundContact(initial.Event),
				activityfixture.ReadStoredContact(t, f.Store, personID))

			_, err = activityfixture.Exec(t.Context(), f.Store,
				`UPDATE messages SET metadata = ? WHERE id = ?`, activityfixture.Touch(test.name), messageID)
			require.NoError(err)
			replacement := activityfixture.ForMessage(
				t, f, messageID, personID, occurredAt)
			test.mutate(t, f, &replacement, personID)
			_, err = activityrepo.New(f.Store).ProjectActivityBatchContext(
				t.Context(), []activityrepo.Projection{replacement})
			require.NoError(err)
			assert.Equal(t, test.stored(replacement.Event),
				activityfixture.ReadStoredContact(t, f.Store, personID))
			state, err := f.Store.ContactStateContext(
				t.Context(), personID, occurredAt)
			require.NoError(err)
			test.check(t, state, occurredAt)
		})
	}
}

func TestProjectActivityBatchPreservesDirtyStateUntilEpochReconciles(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f, personID := activityfixture.New(t)
	occurredAt := time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC)
	messageID := f.NewMessage().
		WithSourceMessageID("projection-dirty").
		WithSentAt(occurredAt).
		Create(t, f.Store)
	projection := activityfixture.ForMessage(
		t, f, messageID, personID, occurredAt)

	_, err := activityrepo.New(f.Store).ProjectActivityBatchContext(
		t.Context(), []activityrepo.Projection{projection})
	require.NoError(err)
	state, err := f.Store.ContactStateContext(t.Context(), personID, occurredAt)
	require.NoError(err)
	assert.True(state.Stale, "an unreconciled global epoch cannot look fresh")

	revisions := activityrecord.Revisions{
		IdentityRevision:        projection.Token.IdentityRevision,
		AccountIdentityRevision: projection.Token.AccountIdentityRevision,
	}
	activityfixture.SeedReconciledEpoch(t, f.Store, revisions)
	secondMessage := f.NewMessage().
		WithSourceMessageID("projection-dirty-addition").
		WithSentAt(occurredAt.Add(30*time.Minute)).
		Create(t, f.Store)
	addition := activityfixture.ForMessage(
		t, f, secondMessage, personID, occurredAt.Add(30*time.Minute))
	_, err = activityrepo.New(f.Store).ProjectActivityBatchContext(
		t.Context(), []activityrepo.Projection{addition})
	require.NoError(err)
	state, err = f.Store.ContactStateContext(t.Context(), personID, occurredAt)
	require.NoError(err)
	assert.True(state.Stale, "a pure addition cannot clear pre-existing dirtiness")

	_, err = activityfixture.Exec(t.Context(), f.Store,
		`UPDATE messages SET metadata = ? WHERE id = ?`, activityfixture.Touch("still-dirty"), messageID)
	require.NoError(err)
	replacement := activityfixture.ForMessage(
		t, f, messageID, personID, occurredAt.Add(time.Hour))
	_, err = activityrepo.New(f.Store).ProjectActivityBatchContext(
		t.Context(), []activityrepo.Projection{replacement})
	require.NoError(err)
	state, err = f.Store.ContactStateContext(t.Context(), personID, occurredAt)
	require.NoError(err)
	assert.True(state.Stale,
		"a row dirty before this transaction cannot be declared reconciled")
	require.NotNil(state.LastContactAt)
	assert.Equal(occurredAt.Add(time.Hour), state.LastContactAt.UTC())
}

func TestProjectActivityBatchClearsOnlyTransactionLocalDirtyAtReconciledEpoch(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f, personID := activityfixture.New(t)
	revisions, err := activityrepo.New(f.Store).ContactRevisionsContext(t.Context())
	require.NoError(err)
	activityfixture.SeedReconciledEpoch(t, f.Store, revisions)
	occurredAt := time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC)
	messageID := f.NewMessage().
		WithSourceMessageID("projection-local-dirty").
		WithSentAt(occurredAt).
		Create(t, f.Store)
	initial := activityfixture.ForMessage(
		t, f, messageID, personID, occurredAt)
	_, err = activityrepo.New(f.Store).ProjectActivityBatchContext(
		t.Context(), []activityrepo.Projection{initial})
	require.NoError(err)

	_, err = activityfixture.Exec(t.Context(), f.Store,
		`UPDATE messages SET metadata = ? WHERE id = ?`, activityfixture.Touch("redated"), messageID)
	require.NoError(err)
	replacement := activityfixture.ForMessage(
		t, f, messageID, personID, occurredAt.Add(time.Hour))
	_, err = activityrepo.New(f.Store).ProjectActivityBatchContext(
		t.Context(), []activityrepo.Projection{replacement})
	require.NoError(err)
	state, err := f.Store.ContactStateContext(t.Context(), personID, occurredAt)
	require.NoError(err)
	assert.False(state.Stale)
	var dirty sql.NullTime
	require.NoError(activityfixture.QueryRow(t.Context(), f.Store,
		`SELECT dirty_at FROM person_contact_state WHERE person_id = ?`, personID,
	).Scan(&dirty))
	assert.False(dirty.Valid)
}
