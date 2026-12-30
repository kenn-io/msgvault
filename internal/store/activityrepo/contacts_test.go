package activityrepo_test

import (
	"context"
	"fmt"
	"strings"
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

func TestRecomputeContactStateLocksDifferentMessageEvidenceBeforeClearingDirty(
	t *testing.T,
) {
	assert := assert.New(t)
	require := require.New(t)
	f, personID := activityfixture.New(t)
	if !f.Store.IsPostgreSQL() {
		t.Skip("PostgreSQL row-lock barrier")
	}
	revisions, err := activityrepo.New(f.Store).ContactRevisionsContext(t.Context())
	require.NoError(err)
	activityfixture.SeedReconciledEpoch(t, f.Store, revisions)
	base := time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC)
	firstMessage := f.NewMessage().
		WithSourceMessageID("projection-recompute-lock-first").
		WithSentAt(base).
		Create(t, f.Store)
	secondMessage := f.NewMessage().
		WithSourceMessageID("projection-recompute-lock-second").
		WithSentAt(base.Add(time.Hour)).
		Create(t, f.Store)
	_, err = activityrepo.New(f.Store).ProjectActivityBatchContext(t.Context(), []activityrepo.Projection{
		activityfixture.ForMessage(t, f, firstMessage, personID, base),
		activityfixture.ForMessage(
			t, f, secondMessage, personID, base.Add(time.Hour)),
	})
	require.NoError(err)

	blocker, err := f.Store.DB().BeginTx(t.Context(), nil)
	require.NoError(err)
	blockerDone := false
	t.Cleanup(func() {
		if !blockerDone {
			_ = blocker.Rollback()
		}
	})
	var lockedPersonID int64
	require.NoError(blocker.QueryRowContext(t.Context(),
		f.Store.Rebind(`
			SELECT person_id
			FROM person_contact_state
			WHERE person_id = ?
			FOR UPDATE
		`), personID).Scan(&lockedPersonID))
	assert.Equal(personID, lockedPersonID)

	deleteResult := make(chan error, 1)
	go func() {
		_, deleteErr := activityfixture.Exec(t.Context(), f.Store,
			`DELETE FROM activity_event_persons
			 WHERE message_id = ? AND person_id = ?`, secondMessage, personID)
		deleteResult <- deleteErr
	}()
	// Delete the evidence row itself so this barrier tests evidence ordering
	// without also taking the queue freshness lock through a message cascade.
	activityfixture.WaitForLockWait(t, f.Store, "%DELETE FROM activity_event_persons%")

	recomputeResult := make(chan error, 1)
	go func() {
		recomputeResult <- activityrepo.New(f.Store).RecomputeContactStateContext(
			t.Context(), []int64{personID}, revisions)
	}()
	activityfixture.WaitForLockWait(
		t, f.Store, "%SELECT message_id, person_id%activity_event_persons%")

	require.NoError(blocker.Commit())
	blockerDone = true
	require.NoError(<-deleteResult)
	require.NoError(<-recomputeResult)

	state, err := f.Store.ContactStateContext(t.Context(), personID, base)
	require.NoError(err)
	assert.Equal(int64(1), state.InteractionCount,
		"recompute must not publish evidence deleted by the earlier transaction")
	assert.Equal(fmt.Sprintf("message:%d", firstMessage), state.LastContactRef)
	assert.False(state.Stale,
		"same-epoch recompute may clear dirty only after observing the deletion")
}

func TestRecomputeContactStateLocksEvidenceWhenContactRowIsMissing(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f, personID := activityfixture.New(t)
	revisions, err := activityrepo.New(f.Store).ContactRevisionsContext(t.Context())
	require.NoError(err)
	activityfixture.SeedReconciledEpoch(t, f.Store, revisions)
	base := time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC)
	firstMessage := f.NewMessage().
		WithSourceMessageID("projection-missing-state-first").
		WithSentAt(base).
		Create(t, f.Store)
	secondMessage := f.NewMessage().
		WithSourceMessageID("projection-missing-state-second").
		WithSentAt(base.Add(time.Hour)).
		Create(t, f.Store)
	_, err = activityrepo.New(f.Store).ProjectActivityBatchContext(t.Context(), []activityrepo.Projection{
		activityfixture.ForMessage(t, f, firstMessage, personID, base),
		activityfixture.ForMessage(
			t, f, secondMessage, personID, base.Add(time.Hour)),
	})
	require.NoError(err)
	_, err = activityfixture.Exec(t.Context(), f.Store,
		`DELETE FROM person_contact_state WHERE person_id = ?`, personID)
	require.NoError(err)
	if f.Store.IsPostgreSQL() {
		deleting, beginErr := f.Store.DB().BeginTx(t.Context(), nil)
		require.NoError(beginErr)
		deletingDone := false
		t.Cleanup(func() {
			if !deletingDone {
				_ = deleting.Rollback()
			}
		})
		// Keep the queue freshness barrier out of this setup. The invariant under
		// test is that recompute waits on the uncommitted evidence deletion before
		// rebuilding the missing contact row.
		_, err = deleting.ExecContext(t.Context(),
			f.Store.Rebind(`DELETE FROM activity_event_persons
			WHERE message_id = ? AND person_id = ?`), secondMessage, personID)
		require.NoError(err)

		recomputeResult := make(chan error, 1)
		go func() {
			recomputeResult <- activityrepo.New(f.Store).RecomputeContactStateContext(
				t.Context(), []int64{personID}, revisions)
		}()
		activityfixture.WaitForLockWait(t, f.Store, "%activity_event_persons%")
		require.NoError(deleting.Commit())
		deletingDone = true
		require.NoError(<-recomputeResult)
	} else {
		_, err = activityfixture.Exec(t.Context(), f.Store,
			`DELETE FROM messages WHERE id = ?`, secondMessage)
		require.NoError(err)
		require.NoError(activityrepo.New(f.Store).RecomputeContactStateContext(
			t.Context(), []int64{personID}, revisions))
	}
	state, err := f.Store.ContactStateContext(t.Context(), personID, base)
	require.NoError(err)
	assert.Equal(int64(1), state.InteractionCount)
	assert.Equal(fmt.Sprintf("message:%d", firstMessage), state.LastContactRef)
	assert.False(state.Stale)
}

func TestRecomputeContactStateMatchesIncrementalProjection(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f, personID := activityfixture.New(t)
	revisions, err := activityrepo.New(f.Store).ContactRevisionsContext(t.Context())
	require.NoError(err)
	activityfixture.SeedReconciledEpoch(t, f.Store, revisions)
	base := time.Date(2026, 7, 1, 8, 0, 0, 0, time.UTC)
	for index := range 8 {
		occurredAt := base.Add(time.Duration(index) * 13 * time.Hour)
		messageID := f.NewMessage().
			WithSourceMessageID(fmt.Sprintf("projection-equivalent-%d", index)).
			WithSentAt(occurredAt).
			Create(t, f.Store)
		projection := activityfixture.ForMessage(
			t, f, messageID, personID, occurredAt)
		if index%2 == 1 {
			projection.Event.Direction = activityrecord.DirectionOutbound
		}
		_, err = activityrepo.New(f.Store).ProjectActivityBatchContext(
			t.Context(), []activityrepo.Projection{projection})
		require.NoError(err)
	}
	incremental, err := f.Store.ContactStateContext(t.Context(), personID, base)
	require.NoError(err)
	require.NoError(activityrepo.New(f.Store).RecomputeContactStateContext(
		t.Context(), []int64{personID}, revisions))
	recomputed, err := f.Store.ContactStateContext(t.Context(), personID, base)
	require.NoError(err)
	incremental.ComputedAt = recomputed.ComputedAt
	assert.Equal(recomputed, incremental)
	assert.Equal(int64(8), recomputed.InteractionCount)
}

func TestRecomputeContactStateRejectsPendingProjectionQueue(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f, personID := activityfixture.New(t)
	revisions, err := activityrepo.New(f.Store).ContactRevisionsContext(t.Context())
	require.NoError(err)
	activityfixture.SeedReconciledEpoch(t, f.Store, revisions)

	occurredAt := time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC)
	messageID := f.NewMessage().
		WithSourceMessageID("recompute-pending-projection").
		WithSentAt(occurredAt).
		Create(t, f.Store)
	projection := activityfixture.ForMessage(
		t, f, messageID, personID, occurredAt)
	_, err = activityrepo.New(f.Store).ProjectActivityBatchContext(
		t.Context(), []activityrepo.Projection{projection})
	require.NoError(err)
	require.NoError(activityrepo.New(f.Store).MarkAllContactStateDirtyContext(t.Context()))

	_, err = activityfixture.Exec(t.Context(), f.Store,
		`UPDATE messages SET metadata = ? WHERE id = ?`,
		activityfixture.Touch("pending repair"), messageID)
	require.NoError(err)
	err = activityrepo.New(f.Store).RecomputeContactStateContext(
		t.Context(), []int64{personID}, revisions)
	var stale *activityrepo.ErrProjectionStale
	require.ErrorAs(err, &stale)

	state, err := f.Store.ContactStateContext(
		t.Context(), personID, occurredAt)
	require.NoError(err)
	assert.True(state.Stale,
		"recompute must not clear dirtiness while a projection repair is pending")
}

func TestRecomputeContactStateSerializesPostgreSQLQueueInsertBeforeFreshCommit(
	t *testing.T,
) {
	assert := assert.New(t)
	require := require.New(t)
	f, personID := activityfixture.New(t)
	if !f.Store.IsPostgreSQL() {
		t.Skip("PostgreSQL queue-table lock barrier")
	}
	revisions, err := activityrepo.New(f.Store).ContactRevisionsContext(t.Context())
	require.NoError(err)
	activityfixture.SeedReconciledEpoch(t, f.Store, revisions)
	occurredAt := time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC)
	messageID := f.NewMessage().
		WithSourceMessageID("recompute-queue-lock-barrier").
		WithSentAt(occurredAt).
		Create(t, f.Store)
	projection := activityfixture.ForMessage(
		t, f, messageID, personID, occurredAt)
	_, err = activityrepo.New(f.Store).ProjectActivityBatchContext(
		t.Context(), []activityrepo.Projection{projection})
	require.NoError(err)
	require.NoError(activityrepo.New(f.Store).MarkAllContactStateDirtyContext(t.Context()))

	const advisoryLockKey int64 = 7_310_260_731
	_, err = f.Store.DB().ExecContext(t.Context(), fmt.Sprintf(`
		CREATE OR REPLACE FUNCTION pause_activity_contact_recompute()
		RETURNS trigger AS $$
		BEGIN
			PERFORM pg_advisory_xact_lock(%d);
			RETURN NEW;
		END;
		$$ LANGUAGE plpgsql;
		CREATE TRIGGER pause_activity_contact_recompute
		BEFORE INSERT OR UPDATE ON person_contact_state
		FOR EACH ROW EXECUTE FUNCTION pause_activity_contact_recompute()
	`, advisoryLockKey))
	require.NoError(err)

	blocker, err := f.Store.DB().BeginTx(t.Context(), nil)
	require.NoError(err)
	blockerDone := false
	t.Cleanup(func() {
		if !blockerDone {
			_ = blocker.Rollback()
		}
	})
	_, err = blocker.ExecContext(t.Context(),
		`SELECT pg_advisory_xact_lock($1)`, advisoryLockKey)
	require.NoError(err)

	recomputeResult := make(chan error, 1)
	go func() {
		recomputeResult <- activityrepo.New(f.Store).RecomputeContactStateContext(
			t.Context(), []int64{personID}, revisions)
	}()
	activityfixture.WaitForLockWait(t, f.Store, "%person_contact_state%")

	mutationResult := make(chan error, 1)
	go func() {
		_, mutationErr := activityfixture.Exec(t.Context(), f.Store,
			`UPDATE messages SET metadata = ? WHERE id = ?`,
			activityfixture.Touch("queued behind recompute"), messageID)
		mutationResult <- mutationErr
	}()
	mutationBlocked := false
	select {
	case mutationErr := <-mutationResult:
		require.NoError(mutationErr)
	case <-time.After(150 * time.Millisecond): //nolint:kennlint // deadlinetest: absence check: the open freshness transaction keeps the mutation waiting
		mutationBlocked = true
	}
	assert.True(mutationBlocked,
		"trigger queue insert must wait until the freshness transaction commits")

	require.NoError(blocker.Commit())
	blockerDone = true
	require.NoError(<-recomputeResult)
	if mutationBlocked {
		require.NoError(<-mutationResult)
	}
	require.NoError(activityrepo.New(f.Store).MarkAllContactStateDirtyContext(t.Context()))
	pending, err := activityrepo.New(f.Store).ListActivityProjectionQueueContext(t.Context(), 10)
	require.NoError(err)
	require.Len(pending, 1)
	assert.Equal(messageID, pending[0].MessageID)
	state, err := f.Store.ContactStateContext(
		t.Context(), personID, occurredAt)
	require.NoError(err)
	assert.True(state.Stale)
}

func TestContactStateDirtySelectionIsAtomicOrderedAndBounded(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	personIDs := make([]int64, 0, 3)
	for index := range 3 {
		participantID := f.EnsureParticipant(
			fmt.Sprintf("dirty-%d@example.com", index),
			fmt.Sprintf("Dirty %d", index),
			"example.com",
		)
		person, created, err := f.Store.CreatePersonFromParticipant(participantID)
		require.NoError(err)
		require.True(created)
		personIDs = append(personIDs, person.ID)
	}
	activityfixture.CleanContactStates(t, f.Store, personIDs...)

	err := activityrepo.New(f.Store).MarkContactStateDirtyContext(
		t.Context(), personIDs[1], 0, personIDs[1])
	require.Error(err)
	for _, personID := range personIDs {
		assert.False(activityfixture.ContactDirtyAt(t, f.Store, personID).Valid,
			"invalid input must not partially dirty person %d", personID)
	}

	require.NoError(activityrepo.New(f.Store).MarkContactStateDirtyContext(
		t.Context(), personIDs[2], personIDs[0], personIDs[2]))
	stale, err := activityrepo.New(f.Store).StaleContactStatePersonsContext(t.Context(), 1)
	require.NoError(err)
	assert.Equal([]int64{personIDs[0]}, stale)
	stale, err = activityrepo.New(f.Store).StaleContactStatePersonsContext(t.Context(), 10)
	require.NoError(err)
	assert.Equal([]int64{personIDs[0], personIDs[2]}, stale)

	require.NoError(activityrepo.New(f.Store).MarkContactStateDirtyContext(
		t.Context(), personIDs[2]+1000))
	stale, err = activityrepo.New(f.Store).StaleContactStatePersonsContext(t.Context(), 10)
	require.NoError(err)
	assert.Equal([]int64{personIDs[0], personIDs[2]}, stale,
		"persons without contact state are a no-op")

	require.NoError(activityrepo.New(f.Store).MarkAllContactStateDirtyContext(t.Context()))
	stale, err = activityrepo.New(f.Store).StaleContactStatePersonsContext(t.Context(), 10)
	require.NoError(err)
	assert.Equal(personIDs, stale)
}

func TestContactStateDirtyEntrypointsLockIdentityBeforeContactRowsOnPostgreSQL(
	t *testing.T,
) {
	for _, test := range []struct {
		name string
		run  func(context.Context, *store.Store, int64) error
	}{
		{
			name: "targeted",
			run: func(ctx context.Context, st *store.Store, personID int64) error {
				return activityrepo.New(st).MarkContactStateDirtyContext(ctx, personID)
			},
		},
		{
			name: "all",
			run: func(ctx context.Context, st *store.Store, _ int64) error {
				return activityrepo.New(st).MarkAllContactStateDirtyContext(ctx)
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			f := storetest.New(t)
			if !f.Store.IsPostgreSQL() {
				t.Skip("PostgreSQL identity-row lock barrier")
			}
			participantID := f.EnsureParticipant(
				"dirty-lock-"+test.name+"@example.com",
				"Dirty Lock "+test.name,
				"example.com",
			)
			person, created, err := f.Store.CreatePersonFromParticipant(participantID)
			require.NoError(err)
			require.True(created)
			activityfixture.CleanContactStates(t, f.Store, person.ID)

			blocker, err := f.Store.DB().BeginTx(t.Context(), nil)
			require.NoError(err)
			blockerDone := false
			t.Cleanup(func() {
				if !blockerDone {
					_ = blocker.Rollback()
				}
			})
			_, err = blocker.ExecContext(t.Context(), f.Store.Rebind(`
				UPDATE archive_metadata SET value = value WHERE key = ?
			`), "identity_revision")
			require.NoError(err)

			dirtyResult := make(chan error, 1)
			go func() {
				dirtyResult <- test.run(t.Context(), f.Store, person.ID)
			}()
			select {
			case err := <-dirtyResult:
				require.NoError(err)
				require.Fail(
					"dirty entrypoint bypassed identity lock",
					"contact state changed while identity mutation was locked",
				)
			case <-time.After(100 * time.Millisecond): //nolint:kennlint // deadlinetest: absence check: the held identity lock keeps the dirty entrypoint waiting
			}
			activityfixture.WaitForLockWait(
				t, f.Store, "%archive_metadata%")
			assert.False(activityfixture.ContactDirtyAt(t, f.Store, person.ID).Valid,
				"contact row must remain untouched behind the identity lock")

			require.NoError(blocker.Commit())
			blockerDone = true
			require.NoError(<-dirtyResult)
			assert.True(activityfixture.ContactDirtyAt(t, f.Store, person.ID).Valid)
		})
	}
}

func TestStaleContactStateSelectionIncludesRevisionMismatch(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	var personIDs []int64
	for index := range 2 {
		participantID := f.EnsureParticipant(
			fmt.Sprintf("revision-stale-%d@example.com", index),
			fmt.Sprintf("Revision Stale %d", index),
			"example.com",
		)
		person, created, err := f.Store.CreatePersonFromParticipant(participantID)
		require.NoError(err)
		require.True(created)
		personIDs = append(personIDs, person.ID)
	}
	activityfixture.CleanContactStates(t, f.Store, personIDs...)

	fresh, err := activityrepo.New(f.Store).StaleContactStatePersonsContext(t.Context(), 0)
	require.NoError(err)
	assert.Empty(fresh)

	newParticipant := f.EnsureParticipant(
		"revision-stale-new@example.com", "Revision Stale New", "example.com")
	_, created, err := f.Store.CreatePersonFromParticipant(newParticipant)
	require.NoError(err)
	require.True(created)

	stale, err := activityrepo.New(f.Store).StaleContactStatePersonsContext(t.Context(), 0)
	require.NoError(err)
	assert.Equal(personIDs, stale)
	revisions, err := activityrepo.New(f.Store).ContactRevisionsContext(t.Context())
	require.NoError(err)
	require.NoError(activityrepo.New(f.Store).RecomputeContactStateContext(
		t.Context(), personIDs, revisions))
	stillStale, err := activityrepo.New(f.Store).StaleContactStatePersonsContext(t.Context(), 0)
	require.NoError(err)
	assert.Equal(personIDs, stillStale,
		"recomputing from unreconciled historical links must not clear revision staleness")
}

// TestRecomputeContactStateLocksAcrossPersonChunks drives contact recompute
// with more person IDs than one lock chunk (500), so the evidence and
// contact-state lock queries run in several chunked statements; an unchunked
// placeholder list would exceed SQLite's bound-variable limit at maximum
// projection batch sizes.
func TestRecomputeContactStateLocksAcrossPersonChunks(t *testing.T) {
	require := require.New(t)
	f, personID := activityfixture.New(t)
	repo := activityrepo.New(f.Store)
	repo.SetContactLockChunkForTest(10)

	const extraPersons = 25
	values := make([]string, 0, extraPersons)
	args := make([]any, 0, extraPersons)
	for i := range extraPersons {
		values = append(values, "(?)")
		args = append(args, fmt.Sprintf("chunk-lock-person-%d", i))
	}
	_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(
		`INSERT INTO persons (vcard_uid) VALUES `+strings.Join(values, ",")), args...)
	require.NoError(err, "seed persons across several lock chunks")

	personIDs := []int64{personID}
	rows, err := f.Store.DB().QueryContext(
		t.Context(),
		`SELECT id FROM persons WHERE vcard_uid LIKE 'chunk-lock-person-%'`)
	require.NoError(err)
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id int64
		require.NoError(rows.Scan(&id))
		personIDs = append(personIDs, id)
	}
	require.NoError(rows.Err())
	require.Len(personIDs, extraPersons+1)

	revisions, err := repo.ContactRevisionsContext(t.Context())
	require.NoError(err)
	require.NoError(
		repo.RecomputeContactStateContext(t.Context(), personIDs, revisions),
		"recompute must lock and process more persons than one chunk holds")
}
