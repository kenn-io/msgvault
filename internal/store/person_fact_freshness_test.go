package store

import (
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/personfacts"
)

func TestClaimFreshness(t *testing.T) {
	revision := "sha256:" + strings.Repeat("a", 64)
	now := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	until := now.Add(24 * time.Hour)
	tests := []struct {
		name   string
		target personfacts.TargetRef
		until  *time.Time
		kind   personfacts.FactKind
		days   int
		status personfacts.FreshnessStatus
	}{
		{"commitment", personfacts.TargetRef{Kind: personfacts.TargetCommitment, Key: "commitment", Revision: revision}, nil, personfacts.KindCommitment, 90, personfacts.StatusFresh},
		{"expired employment", personfacts.TargetRef{Kind: personfacts.TargetEmployment, Key: "system:employment", Revision: revision}, &now, personfacts.KindFact, 365, personfacts.StatusExpired},
		{"finite employment", personfacts.TargetRef{Kind: personfacts.TargetEmployment, Key: "system:employment", Revision: revision}, &until, personfacts.KindFact, 365, personfacts.StatusFresh},
		{"event", personfacts.TargetRef{Kind: personfacts.TargetAttribute, Key: "custom-event", Revision: revision}, &until, personfacts.KindEvent, 7, personfacts.StatusFresh},
		{"custom", personfacts.TargetRef{Kind: personfacts.TargetAttribute, Key: "custom-favorites-food", Revision: revision}, nil, personfacts.KindFact, 365, personfacts.StatusFresh},
		{"contact_frequency", personfacts.TargetRef{Kind: personfacts.TargetAttribute, Key: AttributeUniversalIDContactFrequency, Revision: revision}, &until, personfacts.KindPreference, 90, personfacts.StatusFresh},
		{"primary_channel", personfacts.TargetRef{Kind: personfacts.TargetAttribute, Key: AttributeUniversalIDPrimaryChannel, Revision: revision}, &until, personfacts.KindPreference, 90, personfacts.StatusFresh},
		{"ask_me_about", personfacts.TargetRef{Kind: personfacts.TargetAttribute, Key: AttributeUniversalIDAskMeAbout, Revision: revision}, &until, personfacts.KindPreference, 90, personfacts.StatusFresh},
		{"interests_fun_now", personfacts.TargetRef{Kind: personfacts.TargetAttribute, Key: AttributeUniversalIDInterestsFunNow, Revision: revision}, &until, personfacts.KindPreference, 90, personfacts.StatusFresh},
		{"interests_fun_growing_up", personfacts.TargetRef{Kind: personfacts.TargetAttribute, Key: AttributeUniversalIDInterestsFunGrowingUp, Revision: revision}, &until, personfacts.KindPreference, 90, personfacts.StatusFresh},
		{"favorites_food", personfacts.TargetRef{Kind: personfacts.TargetAttribute, Key: AttributeUniversalIDFavoritesFood, Revision: revision}, &until, personfacts.KindPreference, 90, personfacts.StatusFresh},
		{"favorites_place", personfacts.TargetRef{Kind: personfacts.TargetAttribute, Key: AttributeUniversalIDFavoritesPlace, Revision: revision}, &until, personfacts.KindPreference, 90, personfacts.StatusFresh},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := assert.New(t)
			freshTime := now.Add(-time.Duration(tt.days) * 24 * time.Hour).Add(time.Nanosecond)
			metadata := describePersonFactFreshness(tt.target, tt.until, &freshTime, now)
			a.Equal(tt.kind, metadata.Kind)
			a.Equal(tt.status, metadata.Status)
		})
	}
	for _, tt := range []struct {
		name   string
		target personfacts.TargetRef
		until  *time.Time
		days   int
	}{
		{"employment", personfacts.TargetRef{Kind: personfacts.TargetEmployment, Key: "system:employment", Revision: revision}, &until, 365},
		{"event", personfacts.TargetRef{Kind: personfacts.TargetAttribute, Key: "custom-event", Revision: revision}, &until, 7},
		{"fact", personfacts.TargetRef{Kind: personfacts.TargetAttribute, Key: "custom-favorites-food", Revision: revision}, nil, 365},
		{"preference", personfacts.TargetRef{Kind: personfacts.TargetAttribute, Key: AttributeUniversalIDContactFrequency, Revision: revision}, &until, 90},
	} {
		t.Run(tt.name+" boundary", func(t *testing.T) {
			boundary := now.Add(-time.Duration(tt.days) * 24 * time.Hour)
			assert.Equal(t, personfacts.StatusStale, describePersonFactFreshness(tt.target, tt.until, &boundary, now).Status)
		})
	}
	assert.Equal(t, personfacts.StatusStale, describePersonFactFreshness(personfacts.TargetRef{Kind: personfacts.TargetEmployment, Key: "system:employment", Revision: revision}, &until, nil, now).Status)
}

func TestClaimFreshnessUsesSupportedEvidence(t *testing.T) {
	local := time.Local
	time.Local = time.FixedZone("test", -12*60*60)
	t.Cleanup(func() { time.Local = local })
	r, a := require.New(t), assert.New(t)
	st, personID := newPersonFactLedgerStore(t)
	claim := personFactLedgerClaim(personID, "freshness", `"value"`, "freshness-old")
	old := time.Now().Add(-400 * 24 * time.Hour)
	recent := time.Now().Add(-time.Hour)
	claim.Evidence[0].EventTime = old
	second := claim.Evidence[0]
	second.SourceRef = "freshness-new"
	second.EventTime = recent
	claim.Evidence = append(claim.Evidence, second)
	future := claim.Evidence[0]
	future.SourceRef = "freshness-future"
	future.EventTime = time.Now().Add(24 * time.Hour)
	claim.Evidence = append(claim.Evidence, future)
	prepared := preparePersonFactLedgerGeneration(t, personID, "freshness", []personfacts.ProposedClaim{claim}, nil)
	stored := persistPersonFactLedgerGeneration(t, st, prepared, nil)
	r.Len(stored.Claims, 1)
	page, err := st.ListPersonFactClaimsContext(t.Context(), personID, personfacts.ClaimFilter{Limit: 1})
	r.NoError(err)
	r.Len(page, 1)
	r.NotNil(page[0].Freshness.LatestSupportedAt)
	a.WithinDuration(recent, *page[0].Freshness.LatestSupportedAt, time.Microsecond)
	var newest personfacts.Evidence
	for _, e := range stored.Evidence {
		if e.Input.SourceRef == second.SourceRef {
			newest = e
		}
	}
	r.NotZero(newest.ID)
	change := personfacts.EvidenceStatusChange{EvidenceKey: newest.Key, SourceVersion: newest.Input.SourceVersion,
		Supported: false, Reason: personfacts.EvidenceStatusSourceDeleted}
	persistPersonFactLedgerGeneration(t, st, preparePersonFactLedgerGeneration(t, personID, "withdraw-new", nil,
		[]personfacts.EvidenceStatusChange{change}), nil)
	page, err = st.ListPersonFactClaimsContext(t.Context(), personID, personfacts.ClaimFilter{Limit: 1})
	r.NoError(err)
	r.Len(page, 1)
	r.NotNil(page[0].Freshness.LatestSupportedAt)
	a.WithinDuration(old, *page[0].Freshness.LatestSupportedAt, time.Microsecond)
	change.Supported = true
	change.Reason = personfacts.EvidenceStatusSourceReimported
	persistPersonFactLedgerGeneration(t, st, preparePersonFactLedgerGeneration(t, personID, "reimport-new", nil,
		[]personfacts.EvidenceStatusChange{change}), nil)
	page, err = st.ListPersonFactClaimsContext(t.Context(), personID, personfacts.ClaimFilter{Limit: 1})
	r.NoError(err)
	r.Len(page, 1)
	r.NotNil(page[0].Freshness.LatestSupportedAt)
	a.WithinDuration(recent, *page[0].Freshness.LatestSupportedAt, time.Microsecond)
}

func TestClaimFreshnessExcludesColdConversationEvidence(t *testing.T) {
	r, a := require.New(t), assert.New(t)
	st, personID := newPersonFactLedgerStore(t)
	source, err := st.GetOrCreateSource("slack", "freshness-policy@example.test")
	r.NoError(err)
	participantID, err := st.EnsureParticipant("alice@example.com", "Alice", "example.com")
	r.NoError(err)

	now := time.Now().UTC()
	recent := now.Add(-time.Hour)
	old := now.Add(-400 * 24 * time.Hour)
	future := now.Add(24 * time.Hour)

	persistArchiveEvidence := func(sourceConvID, sourceMsgID, excerpt string, eventTime time.Time) personfacts.EvidenceInput {
		t.Helper()
		msgID, persistErr := st.PersistMessage(&MessagePersistData{
			Message: &Message{
				SourceID: source.ID, SourceMessageID: sourceMsgID, MessageType: "chat",
				SenderID: sql.NullInt64{Int64: participantID, Valid: true},
				SentAt:   sql.NullTime{Time: eventTime, Valid: true},
			},
			Conversation: &ConversationPersistData{SourceConversationID: sourceConvID, ConversationType: "channel"},
			Recipients:   []RecipientSet{{Type: "from", ParticipantIDs: []int64{participantID}}},
			BodyText:     sql.NullString{String: excerpt, Valid: true},
		})
		r.NoError(persistErr)
		r.NoError(st.SetConversationPolicyOverride(t.Context(), source.ID, sourceConvID, conversationpolicy.Full))
		items, _, hydrateErr := st.hydratePersonSweepMessageSet(t.Context(), personID, peoplesweep.SourceConversationText, []int64{msgID}, 0)
		r.NoError(hydrateErr)
		r.Len(items, 1)
		item := items[0]
		ref, encodeErr := peoplesweep.EncodePersonSweepEvidenceRef(item.Ref)
		r.NoError(encodeErr)
		start, end := int64(item.Highlight.Start), int64(item.Highlight.End)
		return personfacts.EvidenceInput{
			PersonID: personID, SubjectPersonID: item.SubjectPersonID,
			SourceClass: personfacts.EvidenceArchive, Directness: item.Directness,
			Authority: item.Authority, SourceRef: ref,
			SpanStart: &start, SpanEnd: &end, Excerpt: item.Excerpt,
			ContentSHA256: item.ContentSHA256, SourceVersion: item.SourceVersion,
			EventTime: item.EventTime, RecordedTime: item.RecordedTime,
			IdentityScore: item.IdentityBasisPoints,
		}
	}

	recentColdable := persistArchiveEvidence("room-toggle", "msg-recent", "Recent room message", recent)
	oldFull := persistArchiveEvidence("room-full", "msg-old", "Older full room message", old)
	futureFull := persistArchiveEvidence("room-full", "msg-future", "Future full room message", future)

	onlyColdable := personFactLedgerClaim(personID, "only-coldable", `"alpha"`, "only-coldable")
	onlyColdable.Evidence = []personfacts.EvidenceInput{recentColdable, futureFull}
	withFallback := personFactLedgerClaim(personID, "with-fallback", `"beta"`, "with-fallback")
	withFallback.Evidence = []personfacts.EvidenceInput{recentColdable, oldFull}

	prepared, err := personfacts.PreparePersonFactGeneration(
		t.Context(),
		personFactLedgerGenerationInput(personID, "policy-freshness",
			[]personfacts.ProposedClaim{onlyColdable, withFallback}, nil),
		PersonSweepEvidenceAligner{Store: st},
	)
	r.NoError(err)
	stored := persistPersonFactLedgerGeneration(t, st, prepared, nil)
	r.Len(stored.Claims, 2)

	readByTarget := func() map[string]personfacts.Claim {
		t.Helper()
		page, listErr := st.ListPersonFactClaimsContext(t.Context(), personID, personfacts.ClaimFilter{Limit: 10})
		r.NoError(listErr)
		r.Len(page, 2)
		byKey := make(map[string]personfacts.Claim, len(page))
		for _, claim := range page {
			byKey[claim.Target.Key] = claim
		}
		return byKey
	}

	// Both claims start fresh while room-toggle is Full.
	initial := readByTarget()
	a.Equal(personfacts.StatusFresh, initial["only-coldable"].Freshness.Status)
	r.NotNil(initial["only-coldable"].Freshness.LatestSupportedAt)
	a.WithinDuration(recent, *initial["only-coldable"].Freshness.LatestSupportedAt, time.Microsecond)
	a.Equal(personfacts.StatusFresh, initial["with-fallback"].Freshness.Status)
	r.NotNil(initial["with-fallback"].Freshness.LatestSupportedAt)
	a.WithinDuration(recent, *initial["with-fallback"].Freshness.LatestSupportedAt, time.Microsecond)

	// Moving room-toggle from Full to Cold withdraws its support for freshness.
	r.NoError(st.SetConversationPolicyOverride(t.Context(), source.ID, "room-toggle", conversationpolicy.Cold))
	whileCold := readByTarget()
	a.Equal(personfacts.StatusStale, whileCold["only-coldable"].Freshness.Status)
	a.Nil(whileCold["only-coldable"].Freshness.LatestSupportedAt)
	a.Equal(personfacts.StatusStale, whileCold["with-fallback"].Freshness.Status)
	r.NotNil(whileCold["with-fallback"].Freshness.LatestSupportedAt)
	a.WithinDuration(old, *whileCold["with-fallback"].Freshness.LatestSupportedAt, time.Microsecond)

	// Confirm the evidence endpoint agrees that the Cold-room evidence is unsupported.
	var recentEvidence personfacts.Evidence
	for _, item := range stored.Evidence {
		if item.Input.SourceRef == recentColdable.SourceRef {
			recentEvidence = item
		}
	}
	r.NotZero(recentEvidence.ID)
	evidencePage, err := st.ListPersonFactEvidenceContext(t.Context(), personID, personfacts.EvidenceFilter{EvidenceID: recentEvidence.ID, Limit: 1})
	r.NoError(err)
	r.Len(evidencePage, 1)
	a.False(evidencePage[0].Supported)
	a.True(evidencePage[0].PolicyExcluded)

	// Source-reimport status history cannot override a Cold conversation.
	reimport := personfacts.EvidenceStatusChange{
		EvidenceKey: recentEvidence.Key, SourceVersion: recentEvidence.Input.SourceVersion,
		Supported: true, Reason: personfacts.EvidenceStatusSourceReimported,
	}
	persistPersonFactLedgerGeneration(t, st, preparePersonFactLedgerGeneration(t, personID, "reimport-cold",
		nil, []personfacts.EvidenceStatusChange{reimport}), nil)
	stillCold := readByTarget()
	a.Equal(personfacts.StatusStale, stillCold["only-coldable"].Freshness.Status)
	a.Nil(stillCold["only-coldable"].Freshness.LatestSupportedAt)

	// Restoring room-toggle to Full counts the recent evidence again.
	r.NoError(st.SetConversationPolicyOverride(t.Context(), source.ID, "room-toggle", conversationpolicy.Full))
	restored := readByTarget()
	a.Equal(personfacts.StatusFresh, restored["only-coldable"].Freshness.Status)
	r.NotNil(restored["only-coldable"].Freshness.LatestSupportedAt)
	a.WithinDuration(recent, *restored["only-coldable"].Freshness.LatestSupportedAt, time.Microsecond)
	a.Equal(personfacts.StatusFresh, restored["with-fallback"].Freshness.Status)
	r.NotNil(restored["with-fallback"].Freshness.LatestSupportedAt)
	a.WithinDuration(recent, *restored["with-fallback"].Freshness.LatestSupportedAt, time.Microsecond)
}

func TestCommitmentClaimFreshnessFollowsConversationPolicy(t *testing.T) {
	r, a, ctx := require.New(t), assert.New(t), t.Context()
	f := newPersonSweepApplyFixture(t, "promise-freshness-policy", false)
	source, persist := newCommitmentTestConversation(t, f)
	persist("promise", "I will call.", -time.Hour)
	cfg, _ := commitmentTestConfig()
	applyCommitmentTestSources(t, f, cfg.Commitments, nil)

	check := func(excluded bool) {
		t.Helper()
		evidence, err := f.store.ListPersonFactEvidenceContext(ctx, f.personID, personfacts.EvidenceFilter{Limit: 10})
		r.NoError(err)
		r.Len(evidence, 1)
		a.Equal(excluded, evidence[0].PolicyExcluded)
		a.Equal(!excluded, evidence[0].Supported)
		claims, err := f.store.ListPersonFactClaimsContext(ctx, f.personID, personfacts.ClaimFilter{Limit: 10})
		r.NoError(err)
		r.Len(claims, 1)
		if excluded {
			a.Nil(claims[0].Freshness.LatestSupportedAt)
		} else {
			r.NotNil(claims[0].Freshness.LatestSupportedAt)
			a.WithinDuration(personFactLedgerNow.Add(-time.Hour), *claims[0].Freshness.LatestSupportedAt, time.Microsecond)
		}
	}
	check(false)
	r.NoError(f.store.SetConversationPolicyOverride(ctx, source, "direct", conversationpolicy.Cold))
	check(true)
	r.NoError(f.store.SetConversationPolicyOverride(ctx, source, "direct", conversationpolicy.Full))
	check(false)
}
