package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func setPersonDeliveryDefault(t *testing.T, st *store.Store, p *store.Person, policy store.DeliveryPolicy) {
	t.Helper()
	setDeliveryRule(t, st, store.DeliveryPolicyQuery{PersonUID: p.VCardUID}, policy)
}

func TestChatDeliveryAdmission(t *testing.T) {
	const chat = "!chat:example.test"
	for _, tc := range []struct {
		name            string
		policy, account store.DeliveryPolicy
		kind            string
		chat            string
		setup           func(t *testing.T, st *store.Store, conversationID, peer int64)
		reason          string
	}{
		{name: "account allow", account: store.DeliverySendAllowed},
		{name: "account off", account: store.DeliveryOff, policy: store.DeliverySendAllowed, reason: "source_off"},
		{name: "off for group", account: store.DeliveryOff, kind: "group_chat", reason: "source_off"},
		{name: "off for missing chat", account: store.DeliveryOff, chat: "!other:example.test", reason: "source_off"},
		{name: "off for unverified chat", account: store.DeliveryOff, reason: "source_off",
			setup: func(t *testing.T, st *store.Store, conversationID, peer int64) {
				t.Helper()
				writeMessagingEvidence(t, st, conversationID, store.MessagingRouteEvidence{
					ChatID: chat, AccountID: "account", Network: "whatsapp", ProviderType: "single",
					ObservedAt: time.Now().UTC(), MembershipComplete: false, ParticipantIDs: []int64{peer},
				})
			}},
		{name: "person veto", account: store.DeliverySendAllowed, policy: store.DeliveryDraftOnly, reason: "draft_required"},
		{name: "send allowed", policy: store.DeliverySendAllowed},
		{name: "system default", reason: "draft_required"},
		{name: "explicit draft only", policy: store.DeliveryDraftOnly, reason: "draft_required"},
		{name: "group chat", account: store.DeliverySendAllowed, policy: store.DeliverySendAllowed, kind: "group_chat", reason: "chat_route_unverified"},
		{name: "chat not archived", policy: store.DeliverySendAllowed, chat: "!other:example.test", reason: "chat_not_archived"},
		{name: "unbound member", policy: store.DeliverySendAllowed, reason: "chat_route_unverified",
			setup: func(t *testing.T, st *store.Store, conversationID, peer int64) {
				t.Helper()
				stranger, err := st.EnsureParticipantByIdentifier("email", "stranger@example.test", "Stranger")
				require.NoError(t, err)
				require.NoError(t, st.EnsureConversationParticipant(conversationID, stranger, "member"))
				writeMessagingEvidence(t, st, conversationID, store.MessagingRouteEvidence{
					ChatID: chat, AccountID: "account", Network: "whatsapp", ProviderType: "single",
					ObservedAt: time.Now().UTC(), MembershipComplete: true, ParticipantIDs: []int64{peer, stranger},
				})
			}},
		{name: "stale evidence", policy: store.DeliverySendAllowed, reason: "chat_route_unverified",
			setup: func(t *testing.T, st *store.Store, conversationID, peer int64) {
				t.Helper()
				writeMessagingEvidence(t, st, conversationID, store.MessagingRouteEvidence{
					ChatID: chat, AccountID: "account", Network: "whatsapp", ProviderType: "single",
					ObservedAt: time.Now().Add(-8 * 24 * time.Hour), MembershipComplete: true, ParticipantIDs: []int64{peer},
				})
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			f := storetest.New(t)
			person, peer := messagingPerson(t, f.Store, "chat-admission")
			kind := tc.kind
			if kind == "" {
				kind = "direct_chat"
			}
			sourceID, conversationID := messagingConversation(t, f.Store, "account", chat, kind, peer)
			if tc.setup != nil {
				tc.setup(t, f.Store, conversationID, peer)
			}
			if tc.policy != "" {
				setPersonDeliveryDefault(t, f.Store, person, tc.policy)
			}
			if tc.account != "" {
				setDeliveryRule(t, f.Store, store.DeliveryPolicyQuery{SourceID: sourceID}, tc.account)
			}
			target := chat
			if tc.chat != "" {
				target = tc.chat
			}
			calls := 0
			states, err := f.Store.WithChatDeliveryAdmissionContext(t.Context(), sourceID, target, func(context.Context) error {
				calls++
				return nil
			})
			if tc.reason == "chat_route_unverified" || tc.reason == "chat_not_archived" {
				assert.Empty(states)
			} else {
				require.Len(states, 1)
				if tc.reason == "source_off" && (tc.kind != "" || tc.chat != "" || tc.setup != nil) {
					assert.Empty(states[0].PersonUID)
					assert.Equal("source_off", states[0].Reason)
				} else {
					assert.Equal(person.VCardUID, states[0].PersonUID)
				}
				if tc.account != "" && tc.policy == "" || tc.account == store.DeliveryOff {
					assert.Equal("source", states[0].InheritanceSource)
				}
			}
			if tc.reason == "" {
				require.NoError(err)
				assert.Equal(1, calls)
				return
			}
			admission, ok := errors.AsType[*store.DeliveryAdmissionError](err)
			require.True(ok, "error: %v", err)
			assert.Equal("draft_required", admission.Code)
			assert.Equal(tc.reason, admission.Reason)
			assert.False(admission.ProviderAttempted)
			assert.Zero(calls)
		})
	}
}

func TestChatDeliveryAdmissionPreservesMergedPersonRestriction(t *testing.T) {
	const chat = "!merged:example.test"
	ctx := t.Context()
	st := storetest.New(t).Store
	survivor, _ := addDeliveryTestPerson(t, st, "Survivor", "")
	absorbed, peer := messagingPerson(t, st, "absorbed")
	sourceID, _ := messagingConversation(t, st, "account", chat, "direct_chat", peer)
	setDeliveryRule(t, st, store.DeliveryPolicyQuery{SourceID: sourceID}, store.DeliverySendAllowed)
	setPersonDeliveryDefault(t, st, absorbed, store.DeliveryDraftOnly)
	merged, err := st.MergePersonsContext(ctx, store.PersonMergeRequest{
		SurvivorID: survivor.ID, AbsorbedID: absorbed.ID,
		ExpectedSurvivorRevision: survivor.Revision, ExpectedAbsorbedRevision: absorbed.Revision,
		IdempotencyKey: "merge-chat-restriction", Actor: "owner",
	})
	require.NoError(t, err)

	noSend := func(context.Context) error {
		assert.Fail(t, "send attempted")
		return nil
	}
	states, err := st.WithChatDeliveryAdmissionContext(ctx, sourceID, chat, noSend)
	require.Error(t, err)
	require.Len(t, states, 1)
	state := states[0]
	assert.Equal(t, survivor.VCardUID, state.PersonUID)
	assert.Equal(t, "person_default", state.InheritanceSource)
	assert.Equal(t, new(store.DeliveryDraftOnly), state.StoredPolicy)
	assert.Equal(t, store.DeliveryDraftOnly, state.EffectivePolicy)
	var count int
	require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind(`SELECT COUNT(*) FROM delivery_policy_audit
		WHERE person_uid=? AND scope=? AND revision=? AND reason='person_merged' AND after_policy='draft_only'`),
		survivor.VCardUID, store.DeliveryPersonAllRoutes, state.Revision).Scan(&count))
	assert.Equal(t, 1, count)

	split, err := st.SplitPersonMergeContext(ctx, store.PersonSplitRequest{
		SourcePersonID: survivor.ID, MergeID: merged.Merge.ID, ParticipantIDs: []int64{peer},
		ExpectedSourceRevision: merged.Person.Revision, IdempotencyKey: "reverse-chat-restriction", Actor: "owner",
	})
	require.NoError(t, err)
	require.True(t, split.ExactReversal)
	states, err = st.WithChatDeliveryAdmissionContext(ctx, sourceID, chat, noSend)
	require.Len(t, states, 1)
	assert.Equal(t, split.NewPerson.VCardUID, states[0].PersonUID)
	assert.Equal(t, new(store.DeliveryDraftOnly), states[0].StoredPolicy)
	assert.Equal(t, store.DeliveryDraftOnly, states[0].EffectivePolicy)
	assert.Error(t, err)
}

func TestChatDeliveryAdmissionReportsUncertainAttempt(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	f := storetest.New(t)
	person, peer := messagingPerson(t, f.Store, "chat-uncertain")
	sourceID, _ := messagingConversation(t, f.Store, "account", "!chat:example.test", "direct_chat", peer)
	setPersonDeliveryDefault(t, f.Store, person, store.DeliverySendAllowed)
	cause := errors.New("connection lost")
	_, err := f.Store.WithChatDeliveryAdmissionContext(t.Context(), sourceID, "!chat:example.test", func(context.Context) error { return cause })
	require.ErrorIs(err, cause)
	admission, ok := errors.AsType[*store.DeliveryAdmissionError](err)
	require.True(ok)
	assert.Equal("delivery_uncertain", admission.Code)
	assert.True(admission.ProviderAttempted)
	require.Len(admission.Policies, 1)
	assert.Equal(person.VCardUID, admission.Policies[0].PersonUID)
}
