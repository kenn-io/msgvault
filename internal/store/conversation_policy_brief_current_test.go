package store_test

import (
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
	requirements.NoError(st.SetConversationPolicyOverride(ctx, f.journal.sourceID, "person-sweep-chat", conversationpolicy.Cold))
	_, err = st.GetPersonBriefContext(ctx, person, 0)
	requirements.ErrorIs(err, store.ErrPersonBriefNotFound)
	history, err := st.GetPersonBriefContext(ctx, person, current.Version)
	requirements.NoError(err)
	assertions.Equal(current.RenderedText, history.RenderedText)
	assertions.Equal(store.PersonBriefStatusSuperseded, history.Status)
	pointers, err := st.ListPersonBriefEvidenceContext(ctx, current.ID)
	requirements.NoError(err)
	requirements.NotEmpty(pointers)
	for _, pointer := range pointers {
		assertions.False(pointer.Supported)
	}
	requirements.NoError(st.SetConversationPolicyOverride(ctx, f.journal.sourceID, "person-sweep-chat", conversationpolicy.Full))
	_, err = st.GetPersonBriefContext(ctx, person, 0)
	requirements.ErrorIs(err, store.ErrPersonBriefNotFound, "promotion cannot resurrect a superseded brief")
}

// A brief whose provider response returns after its cited room turned Cold,
// or after a cited message changed, must not publish: dropping the citations
// would keep text derived from withdrawn evidence.
func TestPeopleWorkersColdPolicyRejectsBriefFromWithdrawnEvidence(t *testing.T) {
	for _, mode := range []string{"cold", "edited"} {
		t.Run(mode, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)

			f := newBriefWorkerEndToEndFixture(t, "policy-late-"+mode)
			st := f.journal.store
			ctx := t.Context()
			st.DB().SetMaxOpenConns(1)
			f.runner.afterBrief = func() {
				if mode == "edited" {
					_, err := st.DB().ExecContext(ctx, `UPDATE message_bodies SET body_text='Changed synthetic input'`)
					requirements.NoError(err)
					return
				}
				requirements.NoError(st.SetConversationPolicyOverride(ctx, f.journal.sourceID, "person-sweep-chat", conversationpolicy.Cold))
			}
			result, err := f.worker.Run(ctx, peoplesweep.RunRequest{Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental, PersonID: f.journal.alicePersonID, Limit: 1, Brief: peoplesweep.BriefModeForce})
			if err != nil {
				requirements.ErrorIs(err, store.ErrConversationPolicyStale)
			}
			assertions.Zero(result.PeopleSucceeded, "the late provider response cannot publish")
			_, err = st.GetPersonBriefContext(ctx, f.journal.alicePersonID, 0)
			requirements.ErrorIs(err, store.ErrPersonBriefNotFound)
		})
	}
}
