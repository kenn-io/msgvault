package activityrepo_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store/activityrecord"
	"go.kenn.io/msgvault/internal/store/activityrepo"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/activityfixture"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestActivityMetadataProtocolsRoundTrip(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	ctx := t.Context()

	watermark, err := activityrepo.New(st).ActivityWatermarkContext(ctx)
	require.NoError(err)
	assert.Zero(watermark)

	require.NoError(activityrepo.New(st).SetActivityWatermarkContext(ctx, 99))
	watermark, err = activityrepo.New(st).ActivityWatermarkContext(ctx)
	require.NoError(err)
	assert.Equal(int64(99), watermark)
	require.NoError(activityrepo.New(st).SetActivityWatermarkContext(ctx, 42))
	watermark, err = activityrepo.New(st).ActivityWatermarkContext(ctx)
	require.NoError(err)
	assert.Equal(int64(99), watermark,
		"repairing work below the frontier cannot lower the durable watermark")

	timezone, err := activityrepo.New(st).ActivityTimezoneTransitionContext(ctx)
	require.NoError(err)
	assert.Equal(activityrecord.TimezoneTransition{}, timezone)

	timezone, err = activityrepo.New(st).ClaimActivityTimezoneTransitionContext(
		ctx, "America/New_York")
	require.NoError(err)
	assert.Equal(activityrecord.TimezoneTransition{
		Active: true, Target: "America/New_York", Generation: 1,
	}, timezone)

	require.NoError(activityrepo.New(st).CompleteActivityTimezoneTransitionContext(ctx, timezone))
	timezone, err = activityrepo.New(st).ActivityTimezoneTransitionContext(ctx)
	require.NoError(err)
	assert.Equal(activityrecord.TimezoneTransition{
		Target: "America/New_York", Generation: 1,
	}, timezone)

	directLimit, err := activityrepo.New(st).ActivityDirectLimitTransitionContext(ctx)
	require.NoError(err)
	assert.Equal(activityrecord.DirectLimitTransition{}, directLimit)
	directLimit, err = activityrepo.New(st).ClaimActivityDirectLimitTransitionContext(ctx, 25)
	require.NoError(err)
	assert.Equal(activityrecord.DirectLimitTransition{
		Active: true, Target: 25, Generation: 1,
	}, directLimit)
	require.NoError(activityrepo.New(st).CompleteActivityDirectLimitTransitionContext(
		ctx, directLimit))
	directLimit, err = activityrepo.New(st).ActivityDirectLimitTransitionContext(ctx)
	require.NoError(err)
	assert.Equal(activityrecord.DirectLimitTransition{
		Target: 25, Generation: 1,
	}, directLimit)
}

func TestActivityTimezoneTransitionRejectsOlderProjectionAndCompletesExactly(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f, personID := activityfixture.New(t)
	occurredAt := time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC)
	messageID := f.NewMessage().
		WithSourceMessageID("activity-timezone-generation").
		WithSentAt(occurredAt).
		Create(t, f.Store)
	stale := activityfixture.ForMessage(t, f, messageID, personID, occurredAt)

	transition, err := activityrepo.New(f.Store).ClaimActivityTimezoneTransitionContext(
		t.Context(), "America/New_York")
	require.NoError(err)
	assert.True(transition.Active)

	_, err = activityrepo.New(f.Store).ProjectActivityBatchContext(
		t.Context(), []activityrepo.Projection{stale})
	var staleErr *activityrepo.ErrProjectionStale
	require.ErrorAs(err, &staleErr)
	assert.Contains(staleErr.Reason, "timezone transition")

	candidate, err := activityrepo.New(f.Store).LoadActivityCandidatesByIDContext(
		t.Context(), []int64{messageID})
	require.NoError(err)
	require.Len(candidate, 1)
	fresh := activityfixture.FromCandidate(t, candidate[0], personID, occurredAt)
	fresh.Event.Timezone = "UTC"
	_, err = activityrepo.New(f.Store).ProjectActivityBatchContext(
		t.Context(), []activityrepo.Projection{fresh})
	require.ErrorIs(err, activityrecord.ErrInvalid)
	fresh = activityfixture.FromCandidate(t, candidate[0], personID, occurredAt)
	fresh.Event.Timezone = "America/New_York"
	fresh.Event.UTCOffsetMinutes = -240
	fresh.Event.LocalDate = "2026-07-31"
	_, err = activityrepo.New(f.Store).ProjectActivityBatchContext(
		t.Context(), []activityrepo.Projection{fresh})
	require.NoError(err)

	require.NoError(activityrepo.New(f.Store).CompleteActivityTimezoneTransitionContext(
		t.Context(), transition))
	completed, err := activityrepo.New(f.Store).ActivityTimezoneTransitionContext(t.Context())
	require.NoError(err)
	assert.False(completed.Active)
	assert.Equal("America/New_York", completed.Target)
	assert.Equal(transition.Generation, completed.Generation)

	err = activityrepo.New(f.Store).CompleteActivityTimezoneTransitionContext(t.Context(), transition)
	require.ErrorAs(err, &staleErr)
}

func TestActivityTimezoneTransitionRejectsCorruptActiveMetadata(t *testing.T) {
	f := storetest.New(t)
	_, err := activityfixture.Exec(t.Context(), f.Store, `
		INSERT INTO archive_metadata (key, value) VALUES
			('activity_spine_timezone_active', 'Not/AZone'),
			('activity_spine_timezone_generation', '0')
	`)
	require.NoError(t, err)

	_, err = activityrepo.New(f.Store).ActivityTimezoneTransitionContext(t.Context())
	assert.Error(t, err)
}

func TestActivityReconciledRevisionCASRequiresCurrentEpoch(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	revisions, err := activityrepo.New(f.Store).ContactRevisionsContext(t.Context())
	require.NoError(err)

	got, reconciled, err := activityrepo.New(f.Store).ActivityReconciledRevisionsContext(t.Context())
	require.NoError(err)
	assert.False(reconciled)
	assert.Zero(got)

	require.NoError(activityrepo.New(f.Store).CompareAndSetActivityReconciledRevisionsContext(
		t.Context(), revisions))
	got, reconciled, err = activityrepo.New(f.Store).ActivityReconciledRevisionsContext(t.Context())
	require.NoError(err)
	assert.True(reconciled)
	assert.Equal(revisions, got)

	require.NoError(f.Store.AddAccountIdentity(
		f.Source.ID, "reconciled-cas@example.com", "manual"))
	err = activityrepo.New(f.Store).CompareAndSetActivityReconciledRevisionsContext(
		t.Context(), revisions)
	var staleErr *activityrepo.ErrProjectionStale
	require.ErrorAs(err, &staleErr)
}

// TestClaimActivityTimezoneTransitionRejectsHostDependentZone guards the
// persistence boundary: time.LoadLocation accepts "Local", but replay keys on
// the persisted zone name, so a host TZ change would skew new projections
// without ever replaying existing rows.
func TestClaimActivityTimezoneTransitionRejectsHostDependentZone(t *testing.T) {
	f := storetest.New(t)
	_, err := activityrepo.New(f.Store).ClaimActivityTimezoneTransitionContext(t.Context(), "Local")
	require.ErrorIs(t, err, activityrecord.ErrInvalid)
}
