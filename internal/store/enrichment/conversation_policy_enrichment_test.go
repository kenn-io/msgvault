package enrichment_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/conversationpolicy"
)

// A room's tier change and its people rebuild must commit while a profile
// lookup for one of its people is being dispatched. The tier change advances
// the person's revision at once, which makes that lookup's result stale.
func TestConversationPolicyTierChangeCommitsDuringEnrichmentDispatch(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	f := newEnrichmentWorkFixture(t)
	ctx := t.Context()
	var participant int64
	requirements.NoError(f.store.DB().QueryRowContext(ctx, f.store.Rebind(
		`SELECT participant_id FROM person_participants WHERE person_id = ?`), f.person.ID).Scan(&participant))
	source, err := f.store.GetOrCreateSource("slack", "tier-change-enrichment")
	requirements.NoError(err)
	room, err := f.store.EnsureConversation(ctx, source.ID, "tier-room", "Tier room")
	requirements.NoError(err)
	requirements.NoError(f.store.SetConversationPolicyOverride(ctx, source.ID, "tier-room", conversationpolicy.Full))
	requirements.NoError(f.store.EnsureConversationParticipant(room, participant, "member"))

	run := f.startRun(t, "tier-change")
	f.enqueue(t)
	lease := f.claim(t, run.ID, "tier-change-worker")
	attempt, _, err := f.repo.BeginAttempt(ctx, lease.Token, testAttemptStart(&f, run.ID, "e"))
	requirements.NoError(err)
	requirements.NoError(f.repo.AuthorizeAttemptDispatch(ctx, attempt.Token))
	before, err := f.store.GetPersonContext(ctx, f.person.ID)
	requirements.NoError(err)

	requirements.NoError(f.store.SetConversationPolicyOverride(ctx, source.ID, "tier-room", conversationpolicy.Cold))

	// The tier change itself makes the lookup stale, before any people rebuild.
	after, err := f.store.GetPersonContext(ctx, f.person.ID)
	requirements.NoError(err)
	assertions.Greater(after.Revision, before.Revision)
	requirements.NoError(f.store.RefreshConversationPolicyPeopleContext(ctx))
	var authorized bool
	requirements.NoError(f.store.DB().QueryRowContext(ctx, f.store.Rebind(
		`SELECT dispatch_authorized_at IS NOT NULL FROM person_enrichment_attempts WHERE id = ?`),
		attempt.ID).Scan(&authorized))
	assertions.True(authorized, "the dispatched lookup keeps its lease and accounting")
}
