package store_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/store"
)

func TestPeopleWorkersColdPolicyWithdrawsPersistedCurrentBrief(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	f := newBriefWorkerEndToEndFixture(t, "policy-current")
	st := f.journal.store
	ctx := t.Context()
	st.DB().SetMaxOpenConns(1)
	person := f.journal.alicePersonID
	result, err := f.worker.Run(ctx, peoplesweep.RunRequest{Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental, PersonID: person, Limit: 1, Brief: peoplesweep.BriefModeForce})
	requirements.NoError(err)
	requirements.Equal(1, result.PeopleSucceeded)
	current, err := st.GetPersonBriefContext(ctx, person, 0)
	requirements.NoError(err)
	requirements.NotEmpty(current.RenderedText)
	requirements.NoError(setPolicyTierAndRefresh(ctx, st, f.journal.sourceID, "person-sweep-chat", conversationpolicy.Cold))
	_, err = st.GetPersonBriefContext(ctx, person, 0)
	requirements.ErrorIs(err, store.ErrPersonBriefNotFound)
	history, err := st.GetPersonBriefContext(ctx, person, current.Version)
	requirements.NoError(err)
	assertions.Equal(current.RenderedText, history.RenderedText)
	assertions.Equal(store.PersonBriefStatusSuperseded, history.Status)
	requirements.NoError(setPolicyTierAndRefresh(ctx, st, f.journal.sourceID, "person-sweep-chat", conversationpolicy.Full))
	_, err = st.GetPersonBriefContext(ctx, person, 0)
	requirements.ErrorIs(err, store.ErrPersonBriefNotFound, "promotion cannot resurrect a superseded brief")
}

// A brief whose provider response returns after its cited room turned Cold
// must not publish: dropping the citations would keep text derived from them.
// The sweep keeps its extraction and retries the brief later.
func TestPeopleWorkersColdPolicyRejectsBriefFromColdRoom(t *testing.T) {
	requirements := require.New(t)

	f := newBriefWorkerEndToEndFixture(t, "policy-late-cold")
	st := f.journal.store
	ctx := t.Context()
	st.DB().SetMaxOpenConns(1)
	f.runner.afterBrief = func() {
		requirements.NoError(st.SetConversationPolicyOverride(ctx, f.journal.sourceID, "person-sweep-chat", conversationpolicy.Cold))
	}
	_, err := f.worker.Run(ctx, peoplesweep.RunRequest{Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental, PersonID: f.journal.alicePersonID, Limit: 1, Brief: peoplesweep.BriefModeForce})
	requirements.NoError(err)
	_, err = st.GetPersonBriefContext(ctx, f.journal.alicePersonID, 0)
	requirements.ErrorIs(err, store.ErrPersonBriefNotFound, "the late provider response cannot publish")
}

// A tier change retires only briefs that cite the changed room. A brief built
// from another room stays current even though its person belongs to both.
func TestPeopleWorkersColdPolicyKeepsBriefFromOtherRoom(t *testing.T) {
	requirements := require.New(t)

	f := newBriefWorkerEndToEndFixture(t, "policy-other-room")
	st := f.journal.store
	ctx := t.Context()
	st.DB().SetMaxOpenConns(1)
	person := f.journal.alicePersonID
	result, err := f.worker.Run(ctx, peoplesweep.RunRequest{Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental, PersonID: person, Limit: 1, Brief: peoplesweep.BriefModeForce})
	requirements.NoError(err)
	requirements.Equal(1, result.PeopleSucceeded)
	current, err := st.GetPersonBriefContext(ctx, person, 0)
	requirements.NoError(err)

	other, err := st.EnsureConversation(ctx, f.journal.sourceID, "person-sweep-other", "Synthetic other chat")
	requirements.NoError(err)
	requirements.NoError(setPolicyTierAndRefresh(ctx, st, f.journal.sourceID, "person-sweep-other", conversationpolicy.Full))
	requirements.NoError(st.EnsureConversationParticipant(other, f.journal.aliceID, "member"))
	requirements.NoError(setPolicyTierAndRefresh(ctx, st, f.journal.sourceID, "person-sweep-other", conversationpolicy.Cold))

	still, err := st.GetPersonBriefContext(ctx, person, 0)
	requirements.NoError(err)
	requirements.Equal(current.Version, still.Version, "a brief that never cited the room stays current")
}

// setPolicyTierAndRefresh changes a room's tier and runs the people rebuild
// that the post-commit policy cleanup runs after a tier change.
func setPolicyTierAndRefresh(ctx context.Context, st *store.Store, source int64, key string, tier conversationpolicy.Tier) error {
	if err := st.SetConversationPolicyOverride(ctx, source, key, tier); err != nil {
		return err
	}
	return st.RefreshConversationPolicyPeopleContext(ctx)
}
