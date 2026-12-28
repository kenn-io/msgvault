package directorytest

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
	storetest.SetDeliveryRule(t, st, store.DeliveryPolicyQuery{PersonUID: p.VCardUID}, policy)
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
		wantPerson      bool
		wantScope       string
	}{
		{name: "account allow", account: store.DeliverySendAllowed, wantPerson: true, wantScope: "source"},
		{name: "account off", account: store.DeliveryOff, policy: store.DeliverySendAllowed, reason: "source_off", wantPerson: true, wantScope: "source"},
		{name: "off for group", account: store.DeliveryOff, kind: "group_chat", reason: "source_off", wantScope: "source"},
		{name: "off for missing chat", account: store.DeliveryOff, chat: "!other:example.test", reason: "source_off", wantScope: "source"},
		{name: "person veto", account: store.DeliverySendAllowed, policy: store.DeliveryDraftOnly, reason: "draft_required", wantPerson: true, wantScope: "person_default"},
		{name: "send allowed", policy: store.DeliverySendAllowed, wantPerson: true, wantScope: "person_default"},
		{name: "system default", reason: "draft_required", wantPerson: true, wantScope: "system_default"},
		{name: "explicit draft only", policy: store.DeliveryDraftOnly, reason: "draft_required", wantPerson: true, wantScope: "person_default"},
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
				storetest.SetDeliveryRule(t, f.Store, store.DeliveryPolicyQuery{SourceID: sourceID}, tc.account)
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
			if tc.wantScope == "" {
				assert.Empty(states)
			} else {
				require.Len(states, 1)
				assert.Equal(tc.wantScope, states[0].InheritanceSource)
				if tc.wantPerson {
					assert.Equal(person.VCardUID, states[0].PersonUID)
				} else {
					assert.Empty(states[0].PersonUID)
				}
				if tc.reason != "" {
					assert.Equal(tc.reason, states[0].Reason)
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

func TestChatArchivedAfterApprovalNeedsNewApproval(t *testing.T) {
	f := storetest.New(t)
	person, peer := messagingPerson(t, f.Store, "chat-later")
	setTime := func(query string, id any, ago time.Duration) {
		t.Helper()
		_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(query), time.Now().Add(-ago).UTC().Truncate(time.Second), id)
		require.NoError(t, err)
	}
	const chatTime = `UPDATE conversations SET created_at=? WHERE id=?`
	const approvalTime = `UPDATE delivery_policy_audit SET created_at=? WHERE person_uid=?`
	chat := func(id string, ago time.Duration) int64 {
		t.Helper()
		sourceID, conversationID := messagingConversation(t, f.Store, "account", id, "direct_chat", peer)
		setTime(chatTime, conversationID, ago)
		return sourceID
	}
	send := func(sourceID int64, chat string) string {
		t.Helper()
		states, err := f.Store.WithChatDeliveryAdmissionContext(t.Context(), sourceID, chat, func(context.Context) error { return nil })
		if err == nil {
			return "sent"
		}
		admission, ok := errors.AsType[*store.DeliveryAdmissionError](err)
		require.True(t, ok, "error: %v", err)
		require.Len(t, states, 1)
		assert.Equal(t, store.DeliveryDraftOnly, states[0].EffectivePolicy)
		assert.Equal(t, admission.Reason, states[0].Reason)
		return admission.Reason
	}
	sourceID := chat("!known:example.test", 3*time.Hour)
	setPersonDeliveryDefault(t, f.Store, person, store.DeliverySendAllowed)
	storetest.SetDeliveryRule(t, f.Store, store.DeliveryPolicyQuery{SourceID: sourceID}, store.DeliverySendAllowed)
	setTime(approvalTime, person.VCardUID, 2*time.Hour)
	chat("!later:example.test", time.Hour)
	assert.Equal(t, "sent", send(sourceID, "!known:example.test"))
	assert.Equal(t, "approval_predates_chat", send(sourceID, "!later:example.test"))

	setPersonDeliveryDefault(t, f.Store, person, store.DeliverySendAllowed)
	assert.Equal(t, "sent", send(sourceID, "!later:example.test"), "approving the person again includes the chat")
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
