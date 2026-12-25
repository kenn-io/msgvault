package conversationtest

import (
	"context"
	"database/sql"
	"go.kenn.io/msgvault/internal/personfacts"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/brieftest"
)

func TestPeopleWorkersColdPolicyWithdrawsPersistedCurrentBrief(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	f := brieftest.New(t, "policy-current")
	st := f.Journal.Store
	ctx := t.Context()
	st.DB().SetMaxOpenConns(1)
	person := f.Journal.AlicePersonID
	result, err := f.Worker.Run(ctx, peoplesweep.RunRequest{Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental, PersonID: person, Limit: 1, Brief: peoplesweep.BriefModeForce})
	requirements.NoError(err)
	requirements.Equal(1, result.PeopleSucceeded)
	current, err := st.GetPersonBriefContext(ctx, person, 0)
	requirements.NoError(err)
	requirements.NotEmpty(current.RenderedText)
	requirements.NoError(setPolicyTierAndRefresh(ctx, st, f.Journal.SourceID, "person-sweep-chat", conversationpolicy.Cold))
	_, err = st.GetPersonBriefContext(ctx, person, 0)
	requirements.ErrorIs(err, store.ErrPersonBriefNotFound)
	history, err := st.GetPersonBriefContext(ctx, person, current.Version)
	requirements.NoError(err)
	assertions.Equal(current.RenderedText, history.RenderedText)
	assertions.Equal(store.PersonBriefStatusSuperseded, history.Status)
	requirements.NoError(setPolicyTierAndRefresh(ctx, st, f.Journal.SourceID, "person-sweep-chat", conversationpolicy.Full))
	_, err = st.GetPersonBriefContext(ctx, person, 0)
	requirements.ErrorIs(err, store.ErrPersonBriefNotFound, "promotion cannot resurrect a superseded brief")
}

// A brief whose provider response returns after its cited room turned Cold
// must not publish: dropping the citations would keep text derived from them.
// The sweep keeps its extraction and retries the brief later.
func TestPeopleWorkersColdPolicyRejectsBriefFromColdRoom(t *testing.T) {
	requirements := require.New(t)

	f := brieftest.New(t, "policy-late-cold")
	st := f.Journal.Store
	ctx := t.Context()
	st.DB().SetMaxOpenConns(1)
	f.Runner.AfterBrief = func() {
		requirements.NoError(st.SetConversationPolicyOverride(ctx, f.Journal.SourceID, "person-sweep-chat", conversationpolicy.Cold))
	}
	_, err := f.Worker.Run(ctx, peoplesweep.RunRequest{Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental, PersonID: f.Journal.AlicePersonID, Limit: 1, Brief: peoplesweep.BriefModeForce})
	requirements.NoError(err)
	_, err = st.GetPersonBriefContext(ctx, f.Journal.AlicePersonID, 0)
	requirements.ErrorIs(err, store.ErrPersonBriefNotFound, "the late provider response cannot publish")
}

// A tier change retires only briefs that cite the changed room. Here the
// person also has a fact from the other room, so the rebuild reaches the brief
// check: the fact goes, and the brief built from the first room stays current.
func TestPeopleWorkersColdPolicyKeepsBriefFromOtherRoom(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	f := brieftest.New(t, "policy-other-room")
	st := f.Journal.Store
	ctx := t.Context()
	st.DB().SetMaxOpenConns(1)
	person := f.Journal.AlicePersonID
	result, err := f.Worker.Run(ctx, peoplesweep.RunRequest{Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental, PersonID: person, Limit: 1, Brief: peoplesweep.BriefModeForce})
	requirements.NoError(err)
	requirements.Equal(1, result.PeopleSucceeded)
	current, err := st.GetPersonBriefContext(ctx, person, 0)
	requirements.NoError(err)

	other, err := st.EnsureConversation(ctx, f.Journal.SourceID, "person-sweep-other", "Synthetic other chat")
	requirements.NoError(err)
	requirements.NoError(setPolicyTierAndRefresh(ctx, st, f.Journal.SourceID, "person-sweep-other", conversationpolicy.Full))
	message, err := st.UpsertMessage(&store.Message{SourceID: f.Journal.SourceID, ConversationID: other,
		SourceMessageID: "other-room-fact", MessageType: "chat",
		SenderID: sql.NullInt64{Int64: f.Journal.AliceID, Valid: true},
		SentAt:   sql.NullTime{Time: time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC), Valid: true}})
	requirements.NoError(err)
	requirements.NoError(st.UpsertMessageBodyContext(ctx, message, sql.NullString{String: "Ask me about distributed systems.", Valid: true}, sql.NullString{}))
	inputs, err := st.HydratePersonSweepMessages(ctx, person, []int64{message}, 0)
	requirements.NoError(err)
	requirements.Len(inputs, 1)
	evidence, err := peoplesweep.PersonFactEvidenceInput(inputs[0])
	requirements.NoError(err)
	catalog, err := st.BuildPersonFactCatalogContext(ctx, true)
	requirements.NoError(err)
	var target personfacts.TargetDescriptor
	for _, candidate := range catalog.Targets {
		if candidate.Slug == store.AttributeSlugAskMeAbout {
			target = candidate
		}
	}
	requirements.NotEmpty(target.Key)
	applied, err := st.ApplyPersonFactGenerationContext(ctx, personfacts.GenerationInput{
		PersonID: person, SourceCursors: []personfacts.SourceCursor{{Lane: "fixture", Start: "other-room", End: "other-room-end"}},
		ProgramID: "other-room", ProgramVersion: "v1", ProgramFingerprint: strings.Repeat("a", 64), CatalogFingerprint: "catalog-fixture",
		Provider: "fixture", ProviderVersion: "v1", Model: "fixture", ModelVersion: "v1", ResolvedAt: time.Now().UTC(),
		Policy: personfacts.PolicyContext{ProviderPolicyFingerprint: "policy-v1"},
		Claims: []personfacts.ProposedClaim{{Target: target, Relation: personfacts.RelationSupport,
			SubmittedValue: []byte(`"distributed systems"`), Evidence: []personfacts.EvidenceInput{evidence},
			Origin: personfacts.OriginExtraction, Confidence: personfacts.ConfidenceInputs{ReportedScore: 900}}},
	}, store.PersonSweepEvidenceAligner{Store: st})
	requirements.NoError(err)
	requirements.NotEmpty(applied.Projections)
	otherRoomFact := func() bool {
		t.Helper()
		values, err := st.ListPersonAttributeValuesContext(ctx, person, store.PersonAttributeQuery{DefinitionSlug: store.AttributeSlugAskMeAbout})
		requirements.NoError(err)
		for _, value := range values {
			if value.Value.Text != nil && *value.Value.Text == "distributed systems" {
				return true
			}
		}
		return false
	}
	requirements.True(otherRoomFact())

	requirements.NoError(setPolicyTierAndRefresh(ctx, st, f.Journal.SourceID, "person-sweep-other", conversationpolicy.Cold))

	assertions.False(otherRoomFact(), "the other room's fact is withdrawn")
	still, err := st.GetPersonBriefContext(ctx, person, 0)
	requirements.NoError(err)
	assertions.Equal(current.Version, still.Version, "a brief that never cited the room stays current")
}

// setPolicyTierAndRefresh changes a room's tier and runs the people rebuild
// that the post-commit policy cleanup runs after a tier change.
func setPolicyTierAndRefresh(ctx context.Context, st *store.Store, source int64, key string, tier conversationpolicy.Tier) error {
	if err := st.SetConversationPolicyOverride(ctx, source, key, tier); err != nil {
		return err
	}
	return st.RefreshConversationPolicyPeopleContext(ctx)
}
