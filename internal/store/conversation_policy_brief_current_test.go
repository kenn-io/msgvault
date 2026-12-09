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

// Exercise the actual public commit with a fresh caller context, as durable
// callers do; the original cited evidence must still be checked in its TX.
type coldBriefCommitSink struct {
	*store.Store

	before func()
	ctx    context.Context
}

func (s coldBriefCommitSink) ApplyPersonSweep(_ context.Context, request peoplesweep.ApplyRequest) (peoplesweep.ApplyResult, error) {
	s.before()
	return s.Store.ApplyPersonSweep(s.ctx, request)
}
