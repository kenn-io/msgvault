package store_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
)

func TestBeeperGhostLinksUndoAfterReviewedRejection(t *testing.T) {
	s, a, b := twitterGhosts(t)
	ctx := t.Context()
	person, _, err := s.CreatePersonFromParticipantContext(ctx, a.id)
	require.NoError(t, err)
	first := ghostApply(t, s)
	require.Equal(t, 1, first.Memberships)

	reviews, err := s.ListIdentityMatchReviewsContext(ctx, []store.IdentityMatchState{store.IdentityMatchStateAccepted}, 10, 0)
	require.NoError(t, err)
	require.Len(t, reviews, 1)
	match := reviews[0]
	_, _, err = s.DecideIdentityMatchReviewedContext(ctx, match.ID, match.ReviewToken, store.IdentityMatchStateRejected, nil)
	require.NoError(t, err)
	require.False(t, linkedPair(t, s, a.id, b.id))
	require.Zero(t, ghostUndo(t, s, first).Memberships)
	got, err := s.GetPersonContext(ctx, person.ID)
	require.NoError(t, err)
	require.ElementsMatch(t, []int64{a.id, b.id}, got.ParticipantIDs)

	// Exclude A so only B's retained assignment can support C.
	require.NoError(t, s.SetConversationPolicyOverride(ctx, a.source, "identity-test-room", conversationpolicy.Cold))
	c := addGhost(t, s, "third", "@twitter_123:beeper.local", "x", "")
	second := ghostApply(t, s)
	require.Equal(t, 1, second.Memberships)
	require.True(t, linkedPair(t, s, b.id, c.id))
	assert.Equal(t, 1, ghostUndo(t, s, second).Memberships)
	got, err = s.GetPersonContext(ctx, person.ID)
	require.NoError(t, err)
	assert.ElementsMatch(t, []int64{a.id, b.id}, got.ParticipantIDs)
}

func TestBeeperGhostLinksUndoAfterOverlappingSplit(t *testing.T) {
	for _, action := range []string{"unlink", "reject"} {
		t.Run(action, func(t *testing.T) {
			s, a, b := twitterGhosts(t)
			ctx := t.Context()
			person, _, err := s.CreatePersonFromParticipantContext(ctx, b.id)
			require.NoError(t, err)
			first := ghostApply(t, s)
			require.Equal(t, 1, first.Memberships)
			c := addGhost(t, s, "third", "@twitter_123:beeper.local", "x", "")
			second := ghostApply(t, s)
			require.Equal(t, 1, second.Memberships)

			// Splitting A-B keeps A's assignment even while A-C is active.
			if action == "unlink" {
				_, err = s.UnlinkParticipants(a.id, b.id)
			} else {
				reviews, listErr := s.ListIdentityMatchReviewsContext(ctx, []store.IdentityMatchState{store.IdentityMatchStateAccepted}, 10, 0)
				require.NoError(t, listErr)
				require.Len(t, reviews, 2)
				match := reviews[0]
				require.Equal(t, b.id, match.RightID)
				_, _, err = s.DecideIdentityMatchReviewedContext(ctx, match.ID, match.ReviewToken, store.IdentityMatchStateRejected, nil)
			}
			require.NoError(t, err)
			require.False(t, linkedPair(t, s, a.id, b.id))
			require.True(t, linkedPair(t, s, a.id, c.id))
			assert.Equal(t, 1, ghostUndo(t, s, second).Memberships)
			got, err := s.GetPersonContext(ctx, person.ID)
			require.NoError(t, err)
			assert.ElementsMatch(t, []int64{a.id, b.id}, got.ParticipantIDs)
		})
	}
}

func TestBeeperGhostLinksUndoAlreadyGoneCount(t *testing.T) {
	s, a, b := twitterGhosts(t)
	batch := ghostApply(t, s)
	require.Equal(t, 1, batch.Links)
	_, err := s.UnlinkParticipants(a.id, b.id)
	require.NoError(t, err)
	require.False(t, linkedPair(t, s, a.id, b.id))

	undo := ghostUndo(t, s, batch)
	assert.Contains(t, undo.Skipped, store.BeeperGhostSkip{Reason: "already_gone", Count: 1})
	assert.Zero(t, undo.Links)
	assert.Zero(t, undo.Kept)
}
