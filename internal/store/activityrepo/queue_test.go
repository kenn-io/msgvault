package activityrepo_test

import (
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store/activityrepo"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/activityfixture"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestActivityWatermarkRejectsMalformedMetadata(t *testing.T) {
	require := require.New(t)
	st := testutil.NewTestStore(t)

	for _, value := range []string{"not-an-integer", "-1"} {
		_, err := st.DB().ExecContext(t.Context(), st.Rebind(`
			INSERT INTO archive_metadata (key, value) VALUES (?, ?)
			ON CONFLICT(key) DO UPDATE SET value = excluded.value
		`), "activity_spine_watermark", value)
		require.NoError(err)

		_, err = activityrepo.New(st).ActivityWatermarkContext(t.Context())
		require.ErrorContains(err, "invalid activity watermark")
	}
}

func TestActivityCandidateLoadingPreservesExactTimezoneAndQueueObservations(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	first := f.NewMessage().
		WithSourceMessageID("activity-exact-first").
		WithSentAt(time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC)).
		Create(t, f.Store)
	second := f.NewMessage().
		WithSourceMessageID("activity-exact-second").
		WithSentAt(time.Date(2026, 7, 31, 13, 0, 0, 0, time.UTC)).
		Create(t, f.Store)

	_, err := activityfixture.Exec(t.Context(), f.Store, `
		UPDATE activity_projection_queue SET processed_revision = revision
		WHERE message_id = ?
	`, first)
	require.NoError(err)
	_, err = activityfixture.Exec(t.Context(), f.Store,
		`DELETE FROM activity_projection_queue WHERE message_id = ?`, second)
	require.NoError(err)

	transition, err := activityrepo.New(f.Store).ClaimActivityTimezoneTransitionContext(
		t.Context(), "America/New_York")
	require.NoError(err)
	require.True(transition.Active)
	assert.Equal(int64(1), transition.Generation)
	directLimit, err := activityrepo.New(f.Store).ClaimActivityDirectLimitTransitionContext(
		t.Context(), 25)
	require.NoError(err)
	require.True(directLimit.Active)

	candidates, err := activityrepo.New(f.Store).LoadActivityCandidatesByIDContext(
		t.Context(), []int64{second, first, second})
	require.NoError(err)
	require.Len(candidates, 2)
	assert.Equal([]int64{first, second},
		[]int64{candidates[0].MessageID, candidates[1].MessageID})
	assert.True(candidates[0].Queue.Exists)
	assert.Equal(candidates[0].Queue.Revision, candidates[0].Queue.ProcessedRevision)
	assert.False(candidates[1].Queue.Exists)
	for _, candidate := range candidates {
		assert.True(candidate.TimezoneTransition.Active)
		assert.Equal("America/New_York", candidate.TimezoneTransition.Target)
		assert.Equal(int64(1), candidate.TimezoneTransition.Generation)
		assert.Equal(directLimit, candidate.DirectLimitTransition)
	}

	all, err := activityrepo.New(f.Store).ScanAllActivityCandidatesContext(t.Context(), 0, 1)
	require.NoError(err)
	require.Len(all, 1)
	assert.Equal(first, all[0].MessageID)
}

func TestListActivityProjectionQueueIsOrderedAndLimited(t *testing.T) {
	f := storetest.New(t)
	messageIDs := []int64{
		f.CreateMessage("queue-order-first"),
		f.CreateMessage("queue-order-second"),
		f.CreateMessage("queue-order-third"),
	}
	slices.Sort(messageIDs)

	items, err := activityrepo.New(f.Store).ListActivityProjectionQueueContext(t.Context(), 2)
	require.NoError(t, err)
	require.Len(t, items, 2)
	gotMessageIDs := []int64{items[0].MessageID, items[1].MessageID}
	assert.Equal(t, messageIDs[:2], gotMessageIDs)
}

func TestLoadQueuedActivityCandidatesPreservesRevisionOrderAndLimit(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	sent := time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC)
	messageIDs := []int64{
		f.NewMessage().WithSourceMessageID("candidate-first").WithSentAt(sent).Create(t, f.Store),
		f.NewMessage().WithSourceMessageID("candidate-second").WithSentAt(sent).Create(t, f.Store),
		f.NewMessage().WithSourceMessageID("candidate-third").WithSentAt(sent).Create(t, f.Store),
	}
	slices.Sort(messageIDs)
	_, err := activityfixture.Exec(t.Context(), f.Store, `
		UPDATE activity_projection_queue SET processed_revision = revision
		WHERE message_id = ?
	`, messageIDs[0])
	require.NoError(err)

	candidates, err := activityrepo.New(f.Store).LoadQueuedActivityCandidatesContext(t.Context(), 2)
	require.NoError(err)
	require.Len(candidates, 2)
	gotMessageIDs := []int64{candidates[0].MessageID, candidates[1].MessageID}
	assert.Equal(messageIDs[1:], gotMessageIDs)
	for _, candidate := range candidates {
		revision, processedRevision := activityfixture.QueueState(t, f.Store, candidate.MessageID)
		assert.True(candidate.Queue.Exists)
		assert.Equal(revision, candidate.Queue.Revision)
		assert.Equal(processedRevision, candidate.Queue.ProcessedRevision)
		assert.Greater(candidate.Queue.Revision, candidate.Queue.ProcessedRevision)
	}
}

func TestActivityProjectionCursorTokenSelection(t *testing.T) {
	for _, tc := range []struct {
		name, saved, requested string
		want                   int64
	}{
		{"legacy position", "12/34", "", 42},
		{"changed configuration", "UTC/2", "UTC/3", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := testutil.NewTestStore(t)
			require.NoError(t, activityrepo.New(st).SetActivityProjectionCursorContext(t.Context(), "test", tc.saved, 42))
			got, err := activityrepo.New(st).ActivityProjectionCursorContext(t.Context(), "test", tc.requested)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}
