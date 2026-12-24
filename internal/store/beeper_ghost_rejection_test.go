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

func TestBeeperGhostLinksUndoAfterRejectingUnappliedMatch(t *testing.T) {
	s, a, b := twitterGhosts(t)
	ctx := t.Context()
	person, _, err := s.CreatePersonFromParticipantContext(ctx, a.id)
	require.NoError(t, err)
	batch := ghostApply(t, s)
	require.Equal(t, 1, batch.Memberships)

	// Interrupt automatic acceptance after the B-C decision, before linking.
	key := store.ProviderIdentityKey("x", "account", "new", "123")
	c := addGhost(t, s, "new", "@twitter_123:beeper.com", "x", key)
	match, _, err := s.UpsertIdentityMatchCandidateContext(ctx, store.IdentityMatchCandidateInput{
		LeftKind: store.IdentityMatchParticipant, LeftID: b.id,
		RightKind: store.IdentityMatchParticipant, RightID: c.id,
		Basis: store.IdentityMatchStableProviderID, NormalizedValue: &key, ServiceSlug: new("x"),
		State: store.IdentityMatchStateCandidate, Source: store.ProvenanceArchiveObservation, SourceID: &c.source,
	})
	require.NoError(t, err)
	_, err = s.DecideIdentityMatchCandidateContext(ctx, match.ID, store.IdentityMatchStateAccepted, "system", nil)
	require.NoError(t, err)
	review, err := s.GetIdentityMatchReviewContext(ctx, match.ID)
	require.NoError(t, err)
	require.True(t, review.ApplicationPending)
	require.False(t, linkedPair(t, s, b.id, c.id))

	_, _, err = s.DecideIdentityMatchReviewedContext(ctx, match.ID, review.ReviewToken, store.IdentityMatchStateRejected, nil)
	require.NoError(t, err)
	require.True(t, linkedPair(t, s, a.id, b.id))

	undo := ghostUndo(t, s, batch)
	assert.Equal(t, 1, undo.Links)
	assert.Equal(t, 1, undo.Memberships)
	got, err := s.GetPersonContext(ctx, person.ID)
	require.NoError(t, err)
	assert.Equal(t, []int64{a.id}, got.ParticipantIDs)
}

func TestBeeperGhostLinksUndoAfterOverlappingSplit(t *testing.T) {
	for _, tc := range []struct {
		name         string
		reject, card bool
	}{
		{name: "unlink"},
		{name: "reject", reject: true},
		{name: "unlink with CardDAV", card: true},
		{name: "reject with CardDAV", reject: true, card: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, account, book := newCardDAVResourceStore(t)
			a := addGhost(t, s, "old", "@twitter_123:beeper.com", "x", "")
			b := addGhost(t, s, "new", "@sh-twitter_123:beeper.local", "x", store.ProviderIdentityKey("x", "account", "new", "123"))
			ctx := t.Context()
			var person *store.Person
			var err error
			if tc.card {
				recordGhostEmail(t, s, b, "new@example.test")
				card := remoteResource(book.CanonicalURL+"new.vcf", "new", "New", "new@example.test", "one")
				applyParticipantBindingCards(t, s, account, book, card)
				person = bindingCardPerson(t, s, book, card.Href)
			} else {
				person, _, err = s.CreatePersonFromParticipantContext(ctx, b.id)
				require.NoError(t, err)
			}
			first := ghostApply(t, s)
			require.Equal(t, 1, first.Memberships)
			c := addGhost(t, s, "third", "@twitter_123:beeper.local", "x", "")
			second := ghostApply(t, s)
			require.Equal(t, 1, second.Memberships)

			// A retains its original ownership until the next cleanup.
			require.Equal(t, tc.card, bindingOwned(t, s, a.id))
			if !tc.reject {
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
			assert.Equal(t, tc.card, bindingOwned(t, s, a.id))
			assert.Equal(t, tc.card, bindingOwned(t, s, b.id))
			assert.Equal(t, tc.card, bindingOwned(t, s, c.id))
			assert.Equal(t, 1, ghostUndo(t, s, second).Memberships)
			got, err := s.GetPersonContext(ctx, person.ID)
			require.NoError(t, err)
			want := []int64{b.id}
			if !tc.card {
				want = append(want, a.id)
			}
			assert.ElementsMatch(t, want, got.ParticipantIDs)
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
