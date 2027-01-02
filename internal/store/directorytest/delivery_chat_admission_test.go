package directorytest

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/beeperidentity"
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

func TestOlderChatLinkedAfterApprovalNeedsNewApproval(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	f := storetest.New(t)
	ctx := t.Context()

	avery, averyPeer := messagingPerson(t, f.Store, "avery-older-chat")
	samPeer, err := f.Store.EnsureParticipantByIdentifierContext(ctx, "beeper", "beeper:account:@sam:example.test", "Sam Example")
	require.NoError(err)

	setChatTime := func(conversationID int64, ago time.Duration) {
		t.Helper()
		_, err := f.Store.DB().ExecContext(ctx, f.Store.Rebind(`UPDATE conversations SET created_at=? WHERE id=?`),
			time.Now().Add(-ago).UTC().Truncate(time.Second), conversationID)
		require.NoError(err)
	}
	send := func(sourceID int64, chat string) string {
		t.Helper()
		states, err := f.Store.WithChatDeliveryAdmissionContext(ctx, sourceID, chat, func(context.Context) error { return nil })
		if err == nil {
			return "sent"
		}
		admission, ok := errors.AsType[*store.DeliveryAdmissionError](err)
		require.True(ok, "error: %v", err)
		require.Len(states, 1)
		assert.Equal(store.DeliveryDraftOnly, states[0].EffectivePolicy)
		assert.Equal(admission.Reason, states[0].Reason)
		return admission.Reason
	}

	sourceID, averyConvID := messagingConversation(t, f.Store, "account", "!avery-chat:example.test", "direct_chat", averyPeer)
	setChatTime(averyConvID, 4*time.Hour)
	_, samConvID := messagingConversation(t, f.Store, "account", "!sam-older-chat:example.test", "direct_chat", samPeer)
	// Sam's chat predates Avery's approval by days, yet was not linked to Avery when approved.
	setChatTime(samConvID, 48*time.Hour)

	setPersonDeliveryDefault(t, f.Store, avery, store.DeliverySendAllowed)
	assert.Equal("sent", send(sourceID, "!avery-chat:example.test"))

	// Even if Sam's participant is later folded into Avery's participant,
	// Sam's pre-existing chat must not inherit Avery's earlier person-wide approval.
	require.NoError(f.Store.MergeParticipantsContext(ctx, samPeer, averyPeer))
	writeMessagingEvidence(t, f.Store, samConvID, store.MessagingRouteEvidence{
		ChatID: "!sam-older-chat:example.test", AccountID: "account", Network: "whatsapp",
		ProviderType: "single", ObservedAt: time.Now().UTC(), MembershipComplete: true,
		ParticipantIDs: []int64{averyPeer},
	})
	assert.Equal("sent", send(sourceID, "!avery-chat:example.test"))
	assert.Equal("approval_predates_chat", send(sourceID, "!sam-older-chat:example.test"))

	// Explicitly re-approving Avery must not be treated as a no-op and now covers Sam's chat.
	receipt := storetest.SetDeliveryRule(t, f.Store, store.DeliveryPolicyQuery{PersonUID: avery.VCardUID}, store.DeliverySendAllowed)
	require.NotNil(receipt.Audit, "re-approval must record a new audit entry for the newly linked chat")
	assert.Equal("sent", send(sourceID, "!sam-older-chat:example.test"))

	// Clearing or switching to draft_only drops the approved-chat snapshot.
	storetest.SetDeliveryRule(t, f.Store, store.DeliveryPolicyQuery{PersonUID: avery.VCardUID}, store.DeliveryDraftOnly)
	var remaining int
	require.NoError(f.Store.DB().QueryRowContext(ctx, f.Store.Rebind(`SELECT COUNT(*) FROM delivery_policy_approved_chats WHERE person_id=?`), avery.ID).Scan(&remaining))
	assert.Zero(remaining)
}

func TestDeliveryPolicyApprovedChatsUpgradeRequiresFreshApproval(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	f := storetest.New(t)
	ctx := t.Context()

	person, peer := messagingPerson(t, f.Store, "upgrade-fresh-approval")
	sourceID, knownConvID := messagingConversation(t, f.Store, "account", "!known-pre:example.test", "direct_chat", peer)
	_, err := f.Store.DB().ExecContext(ctx, f.Store.Rebind(`UPDATE conversations SET created_at=? WHERE id=?`),
		time.Now().Add(-4*time.Hour).UTC().Truncate(time.Second), knownConvID)
	require.NoError(err)

	setPersonDeliveryDefault(t, f.Store, person, store.DeliverySendAllowed)
	_, err = f.Store.DB().ExecContext(ctx, f.Store.Rebind(`UPDATE delivery_policy_audit SET created_at=? WHERE person_uid=?`),
		time.Now().Add(-2*time.Hour).UTC().Truncate(time.Second), person.VCardUID)
	require.NoError(err)

	// Simulate an existing pre-upgrade archive before delivery_policy_approved_chats existed.
	_, err = f.Store.DB().ExecContext(ctx, `DROP TABLE delivery_policy_approved_chats`)
	require.NoError(err)
	_, err = f.Store.DB().ExecContext(ctx, `UPDATE archive_metadata SET value='91' WHERE key='schema_version'`)
	require.NoError(err)

	// Upgrading an existing archive must recreate the table without guessing
	// which chats were linked when the person-wide approval was recorded.
	require.NoError(f.Store.InitSchemaUnlessCurrentContext(ctx))
	require.NoError(f.Store.ValidateSchemaContext(ctx))
	version, err := f.Store.SchemaVersionContext(ctx)
	require.NoError(err)
	assert.Equal(store.SchemaVersion, version)

	_, err = f.Store.WithChatDeliveryAdmissionContext(ctx, sourceID, "!known-pre:example.test", func(context.Context) error { return nil })
	admission, ok := errors.AsType[*store.DeliveryAdmissionError](err)
	require.True(ok, "pre-upgrade chat must require fresh approval, got: %v", err)
	assert.Equal("approval_predates_chat", admission.Reason)

	// Re-approving the person records a fresh audit and admits the chat.
	receipt := storetest.SetDeliveryRule(t, f.Store, store.DeliveryPolicyQuery{PersonUID: person.VCardUID}, store.DeliverySendAllowed)
	require.NotNil(receipt.Audit)
	_, err = f.Store.WithChatDeliveryAdmissionContext(ctx, sourceID, "!known-pre:example.test", func(context.Context) error { return nil })
	require.NoError(err)

	// Re-running InitSchemaUnlessCurrentContext is idempotent and keeps the snapshot.
	require.NoError(f.Store.InitSchemaUnlessCurrentContext(ctx))
	require.NoError(f.Store.ValidateSchemaContext(ctx))
	_, err = f.Store.WithChatDeliveryAdmissionContext(ctx, sourceID, "!known-pre:example.test", func(context.Context) error { return nil })
	require.NoError(err)
}

func TestChatProfileClaimDoesNotJoinSendApprovedPerson(t *testing.T) {
	for _, tc := range []struct {
		name         string
		accountAllow bool
		usePhone     bool
		existingSam  bool
	}{
		{name: "person_default email existing participant", existingSam: true},
		{name: "person_default phone existing participant", usePhone: true, existingSam: true},
		{name: "person_default email new participant", existingSam: false},
		{name: "account send_allowed email existing participant", accountAllow: true, existingSam: true},
		{name: "account send_allowed phone new participant", accountAllow: true, usePhone: true, existingSam: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			f := storetest.New(t)
			ctx := t.Context()

			var averyPeer int64
			var err error
			if tc.usePhone {
				averyPeer, err = f.Store.EnsureParticipantByPhone(ctx, "+12025550101", "Avery Example", "beeper")
			} else {
				averyPeer, err = f.Store.EnsureParticipantContext(ctx, "avery@example.test", "Avery Example", "example.test")
			}
			require.NoError(err)
			avery, _, err := f.Store.CreatePersonFromParticipantContext(ctx, averyPeer)
			require.NoError(err)

			sourceID, averyConvID := messagingConversation(t, f.Store, "account", "!avery:example.test", "direct_chat", averyPeer)
			var samPeer int64
			if tc.existingSam {
				samPeer, err = f.Store.EnsureParticipantByIdentifierContext(ctx, "beeper", "beeper:account:@sam:example.test", "Sam Example")
				require.NoError(err)
			}
			samConvID, err := f.Store.EnsureConversationWithType(sourceID, "!sam:example.test", "direct_chat", "Sam Example")
			require.NoError(err)
			if tc.existingSam {
				require.NoError(f.Store.EnsureConversationParticipant(samConvID, samPeer, "member"))
			}

			if tc.accountAllow {
				storetest.SetDeliveryRule(t, f.Store, store.DeliveryPolicyQuery{SourceID: sourceID}, store.DeliverySendAllowed)
			} else {
				setPersonDeliveryDefault(t, f.Store, avery, store.DeliverySendAllowed)
			}
			_ = averyConvID

			identity := store.ConversationParticipantIdentity{
				IdentifierType:  "beeper",
				IdentifierValue: "beeper:account:@sam:example.test",
				DisplayName:     "Sam Example",
			}
			if tc.usePhone {
				identity.Phone = "+12025550101"
			} else {
				identity.Email = "avery@example.test"
			}
			resolved, err := f.Store.ResolveConversationParticipantContext(ctx, samConvID, identity)
			require.NoError(err)
			assert.NotEqual(averyPeer, resolved.ParticipantID, "claimed contact detail must not bind Sam to send-approved Avery")
			assert.Zero(resolved.MergedParticipantID)
			if tc.existingSam {
				assert.Equal(samPeer, resolved.ParticipantID)
			}

			require.NoError(f.Store.EnsureConversationParticipant(samConvID, resolved.ParticipantID, "member"))
			writeMessagingEvidence(t, f.Store, samConvID, store.MessagingRouteEvidence{
				ChatID: "!sam:example.test", AccountID: "account", Network: "whatsapp",
				ProviderType: "single", ObservedAt: time.Now().UTC(), MembershipComplete: true,
				ParticipantIDs: []int64{resolved.ParticipantID},
			})

			// Avery's own chat stays allowed; Sam's chat stays unverified and blocked.
			_, err = f.Store.WithChatDeliveryAdmissionContext(ctx, sourceID, "!avery:example.test", func(context.Context) error { return nil })
			require.NoError(err)

			_, err = f.Store.WithChatDeliveryAdmissionContext(ctx, sourceID, "!sam:example.test", func(context.Context) error { return nil })
			admission, ok := errors.AsType[*store.DeliveryAdmissionError](err)
			require.True(ok, "error: %v", err)
			assert.Equal("chat_route_unverified", admission.Reason)
		})
	}

	t.Run("non-beeper directory matching and email-only approvals stay unaffected", func(t *testing.T) {
		assert, require := assert.New(t), require.New(t)
		f := storetest.New(t)
		ctx := t.Context()

		averyPeer, err := f.Store.EnsureParticipantContext(ctx, "avery@example.test", "Avery Example", "example.test")
		require.NoError(err)
		avery, _, err := f.Store.CreatePersonFromParticipantContext(ctx, averyPeer)
		require.NoError(err)
		_, err = f.Store.AddPersonContactPointContext(ctx, avery.ID, store.PersonContactPointInput{
			AddressKind:   store.ContactAddressEmail,
			OriginalValue: "avery@example.test",
			Envelope:      store.ValueEnvelopeInput{Source: store.ProvenanceUser},
		})
		require.NoError(err)

		// Email-only send_allowed on Avery must not block Beeper resolution, and
		// person-wide send_allowed must not block Slack directory resolution.
		storetest.SetDeliveryRule(t, f.Store, store.DeliveryPolicyQuery{
			PersonUID: avery.VCardUID, Endpoint: "avery@example.test",
		}, store.DeliverySendAllowed)

		beeperSrc, err := f.Store.GetOrCreateSource("beeper", "account-email-only")
		require.NoError(err)
		beeperRoom, err := f.Store.EnsureConversationWithType(beeperSrc.ID, "!email-only:example.test", "direct_chat", "Avery")
		require.NoError(err)
		res, err := f.Store.ResolveConversationParticipantContext(ctx, beeperRoom, store.ConversationParticipantIdentity{
			IdentifierType:  "beeper",
			IdentifierValue: "beeper:account-email-only:@avery:example.test",
			DisplayName:     "Avery Example",
			Email:           "avery@example.test",
		})
		require.NoError(err)
		assert.Equal(averyPeer, res.ParticipantID, "email-only approval must not block Beeper participant resolution")

		setPersonDeliveryDefault(t, f.Store, avery, store.DeliverySendAllowed)
		slackSrc, err := f.Store.GetOrCreateSource("slack", "workspace-1")
		require.NoError(err)
		slackRoom, err := f.Store.EnsureConversationWithType(slackSrc.ID, "D123", "direct_chat", "Avery")
		require.NoError(err)
		slackRes, err := f.Store.ResolveConversationParticipantContext(ctx, slackRoom, store.ConversationParticipantIdentity{
			IdentifierType:  "slack",
			IdentifierValue: "T1:U1",
			DisplayName:     "Avery Example",
			Email:           "avery@example.test",
		})
		require.NoError(err)
		assert.Equal(averyPeer, slackRes.ParticipantID, "trusted Slack directory resolution must stay unaffected")
	})
}

func TestChatDeliveryAdmissionBlocksConflictingAndStricterAddressOwners(t *testing.T) {
	t.Run("profile change to draft_only phone resolves to draft_only owner under account allow", func(t *testing.T) {
		assert, require := assert.New(t), require.New(t)
		f := storetest.New(t)
		ctx := t.Context()

		averyPeer, err := f.Store.EnsureParticipantByPhone(ctx, "+12025550101", "Avery Example", "beeper")
		require.NoError(err)
		_, _, err = f.Store.CreatePersonFromParticipantContext(ctx, averyPeer)
		require.NoError(err)

		bobPeer, err := f.Store.EnsureParticipantByPhone(ctx, "+12025550199", "Bob DraftOnly", "beeper")
		require.NoError(err)
		bob, _, err := f.Store.CreatePersonFromParticipantContext(ctx, bobPeer)
		require.NoError(err)

		sourceID, convID := messagingConversation(t, f.Store, "account", "!avery-dm:example.test", "direct_chat", averyPeer)
		require.NoError(f.Store.SetConversationPolicyOverride(ctx, sourceID, "!avery-dm:example.test", "full"))

		// Bind the Beeper identifier to Avery initially.
		initial, err := f.Store.ResolveConversationParticipantContext(ctx, convID, store.ConversationParticipantIdentity{
			IdentifierType:  "beeper",
			IdentifierValue: "beeper:account:@avery:example.test",
			DisplayName:     "Avery Example",
			Phone:           "+12025550101",
		})
		require.NoError(err)
		require.Equal(averyPeer, initial.ParticipantID)

		storetest.SetDeliveryRule(t, f.Store, store.DeliveryPolicyQuery{SourceID: sourceID}, store.DeliverySendAllowed)
		setPersonDeliveryDefault(t, f.Store, bob, store.DeliveryDraftOnly)

		// Allowed before the profile change.
		_, err = f.Store.WithChatDeliveryAdmissionContext(ctx, sourceID, "!avery-dm:example.test", func(context.Context) error { return nil })
		require.NoError(err)

		// Profile changes to Bob's (draft_only) phone number: must resolve to Bob, not stay on Avery.
		changed, err := f.Store.ResolveConversationParticipantContext(ctx, convID, store.ConversationParticipantIdentity{
			IdentifierType:  "beeper",
			IdentifierValue: "beeper:account:@avery:example.test",
			DisplayName:     "Avery Example",
			Phone:           "+12025550199",
		})
		require.NoError(err)
		assert.Equal(bobPeer, changed.ParticipantID, "draft_only target must not be hidden behind previous send_allowed participant")

		require.NoError(f.Store.EnsureConversationParticipant(convID, bobPeer, "member"))
		require.NoError(f.Store.RemoveBeeperRosterMemberContext(ctx, convID, averyPeer))
		writeMessagingEvidence(t, f.Store, convID, store.MessagingRouteEvidence{
			ChatID: "!avery-dm:example.test", AccountID: "account", Network: "whatsapp",
			ProviderType: "single", ObservedAt: time.Now().UTC(), MembershipComplete: true,
			ParticipantIDs: []int64{bobPeer},
		})

		states, err := f.Store.WithChatDeliveryAdmissionContext(ctx, sourceID, "!avery-dm:example.test", func(context.Context) error { return nil })
		admission, ok := errors.AsType[*store.DeliveryAdmissionError](err)
		require.True(ok, "expected delivery denial, got: %v", err)
		assert.Equal("draft_required", admission.Code)
		assert.Equal("draft_required", admission.Reason)
		require.Len(states, 1)
		assert.Equal(bob.VCardUID, states[0].PersonUID)
		assert.Equal(store.DeliveryDraftOnly, states[0].EffectivePolicy)
		assert.Equal("person_default", states[0].InheritanceSource)
	})

	t.Run("first direct chat with draft_only person resolves to draft_only under account allow", func(t *testing.T) {
		assert, require := assert.New(t), require.New(t)
		f := storetest.New(t)
		ctx := t.Context()

		bobPeer, err := f.Store.EnsureParticipantByPhone(ctx, "+12025550199", "Bob DraftOnly", "beeper")
		require.NoError(err)
		bob, _, err := f.Store.CreatePersonFromParticipantContext(ctx, bobPeer)
		require.NoError(err)

		src, err := f.Store.GetOrCreateSource("beeper", "account")
		require.NoError(err)
		_, err = f.Store.DB().ExecContext(ctx, f.Store.Rebind(`UPDATE sources SET last_sync_at=? WHERE id=?`), time.Now().UTC(), src.ID)
		require.NoError(err)
		storetest.SetDeliveryRule(t, f.Store, store.DeliveryPolicyQuery{SourceID: src.ID}, store.DeliverySendAllowed)
		setPersonDeliveryDefault(t, f.Store, bob, store.DeliveryDraftOnly)

		convID, err := f.Store.EnsureConversationWithType(src.ID, "!bob-first:example.test", "direct_chat", "Bob DraftOnly")
		require.NoError(err)
		require.NoError(f.Store.SetConversationPolicyOverride(ctx, src.ID, "!bob-first:example.test", "full"))

		resolved, err := f.Store.ResolveConversationParticipantContext(ctx, convID, store.ConversationParticipantIdentity{
			IdentifierType:  "beeper",
			IdentifierValue: "beeper:account:@bob:example.test",
			DisplayName:     "Bob DraftOnly",
			Phone:           "+12025550199",
		})
		require.NoError(err)
		assert.Equal(bobPeer, resolved.ParticipantID)

		require.NoError(f.Store.EnsureConversationParticipant(convID, resolved.ParticipantID, "member"))
		writeMessagingEvidence(t, f.Store, convID, store.MessagingRouteEvidence{
			ChatID: "!bob-first:example.test", AccountID: "account", Network: "whatsapp",
			ProviderType: "single", ObservedAt: time.Now().UTC(), MembershipComplete: true,
			ParticipantIDs: []int64{resolved.ParticipantID},
		})

		states, err := f.Store.WithChatDeliveryAdmissionContext(ctx, src.ID, "!bob-first:example.test", func(context.Context) error { return nil })
		admission, ok := errors.AsType[*store.DeliveryAdmissionError](err)
		require.True(ok, "expected delivery denial, got: %v", err)
		assert.Equal("draft_required", admission.Code)
		assert.Equal("draft_required", admission.Reason)
		require.Len(states, 1)
		assert.Equal(bob.VCardUID, states[0].PersonUID)
		assert.Equal(store.DeliveryDraftOnly, states[0].EffectivePolicy)
		assert.Equal("person_default", states[0].InheritanceSource)
	})

	t.Run("chat peer carrying observation owned by draft_only or another send_allowed person is blocked", func(t *testing.T) {
		for _, otherDraftOnly := range []bool{true, false} {
			name := "other person send_allowed disagrees"
			if otherDraftOnly {
				name = "other person draft_only stricter policy wins"
			}
			t.Run(name, func(t *testing.T) {
				assert, require := assert.New(t), require.New(t)
				f := storetest.New(t)
				ctx := t.Context()

				averyPeer, err := f.Store.EnsureParticipantByPhone(ctx, "+12025550101", "Avery Example", "beeper")
				require.NoError(err)
				avery, _, err := f.Store.CreatePersonFromParticipantContext(ctx, averyPeer)
				require.NoError(err)

				otherPeer, err := f.Store.EnsureParticipantByPhone(ctx, "+12025550177", "Other Example", "beeper")
				require.NoError(err)
				other, _, err := f.Store.CreatePersonFromParticipantContext(ctx, otherPeer)
				require.NoError(err)

				sourceID, averyConvID := messagingConversation(t, f.Store, "account", "!avery-obs:example.test", "direct_chat", averyPeer)
				_, otherConvID := messagingConversation(t, f.Store, "account", "!other-obs:example.test", "direct_chat", otherPeer)
				require.NoError(f.Store.SetConversationPolicyOverride(ctx, sourceID, "!avery-obs:example.test", "full"))
				require.NoError(f.Store.SetConversationPolicyOverride(ctx, sourceID, "!other-obs:example.test", "full"))
				_ = otherConvID

				storetest.SetDeliveryRule(t, f.Store, store.DeliveryPolicyQuery{SourceID: sourceID}, store.DeliverySendAllowed)
				if otherDraftOnly {
					setPersonDeliveryDefault(t, f.Store, other, store.DeliveryDraftOnly)
				}

				_, err = f.Store.RecordContactObservationContext(ctx, averyPeer, store.ParticipantContactObservationInput{
					SourceID:       new(sourceID),
					ConversationID: new(averyConvID),
					AddressKind:    store.ContactAddressPhone,
					OriginalValue:  "+12025550177",
					Envelope:       store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation},
				})
				require.NoError(err)

				states, err := f.Store.WithChatDeliveryAdmissionContext(ctx, sourceID, "!avery-obs:example.test", func(context.Context) error { return nil })
				admission, ok := errors.AsType[*store.DeliveryAdmissionError](err)
				require.True(ok, "expected delivery denial, got: %v", err)
				assert.Equal("draft_required", admission.Code)
				assert.Equal("chat_address_conflict", admission.Reason)
				require.Len(states, 2)
				assert.Equal(avery.VCardUID, states[0].PersonUID)
				assert.Equal(store.DeliveryDraftOnly, states[0].EffectivePolicy)
				assert.Equal("chat_address_conflict", states[0].Reason)
				assert.Equal(other.VCardUID, states[1].PersonUID)
				if otherDraftOnly {
					assert.Equal(store.DeliveryDraftOnly, states[1].EffectivePolicy)
					assert.Equal("person_default", states[1].InheritanceSource)
					assert.Equal("draft_required", states[1].Reason)
				} else {
					assert.Equal(store.DeliverySendAllowed, states[1].EffectivePolicy)
					// The real owner's own chat must remain allowed despite Avery's secondary observation.
					_, err = f.Store.WithChatDeliveryAdmissionContext(ctx, sourceID, "!other-obs:example.test", func(context.Context) error { return nil })
					require.NoError(err)
				}
			})
		}
	})
}

func TestSelfLinkedPersonApprovalExcludesSelfOnlyAndUnlinkedDirectChats(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	f := storetest.New(t)
	ctx := t.Context()

	me, selfPeer := messagingPerson(t, f.Store, "self-owner")
	peer, err := f.Store.EnsureParticipantByIdentifierContext(ctx, "email", "peer-later@example.test", "Later Peer")
	require.NoError(err)

	src, err := f.Store.GetOrCreateSource("beeper", "account")
	require.NoError(err)
	_, err = f.Store.DB().ExecContext(ctx, f.Store.Rebind(`UPDATE sources SET last_sync_at=? WHERE id=?`), time.Now().UTC(), src.ID)
	require.NoError(err)

	// Chat 1 is a self-only chat; Chat 2 has self plus an unbound peer.
	selfOnlyConvID, err := f.Store.EnsureConversationWithType(src.ID, "!self-only:example.test", "direct_chat", "Self Notes")
	require.NoError(err)
	require.NoError(f.Store.EnsureConversationParticipant(selfOnlyConvID, selfPeer, "member"))
	writeMessagingEvidence(t, f.Store, selfOnlyConvID, store.MessagingRouteEvidence{
		ChatID: "!self-only:example.test", AccountID: "account", Network: "whatsapp", ProviderType: "single",
		ObservedAt: time.Now().UTC(), MembershipComplete: true,
		ParticipantIDs: []int64{selfPeer}, SelfParticipantIDs: []int64{selfPeer},
	})

	peerConvID, err := f.Store.EnsureConversationWithType(src.ID, "!self-and-peer:example.test", "direct_chat", "Later Peer")
	require.NoError(err)
	require.NoError(f.Store.EnsureConversationParticipant(peerConvID, selfPeer, "member"))
	require.NoError(f.Store.EnsureConversationParticipant(peerConvID, peer, "member"))
	writeMessagingEvidence(t, f.Store, peerConvID, store.MessagingRouteEvidence{
		ChatID: "!self-and-peer:example.test", AccountID: "account", Network: "whatsapp", ProviderType: "single",
		ObservedAt: time.Now().UTC(), MembershipComplete: true,
		ParticipantIDs: []int64{selfPeer, peer}, SelfParticipantIDs: []int64{selfPeer},
	})

	// Approving the self-linked person must not snapshot either chat.
	setPersonDeliveryDefault(t, f.Store, me, store.DeliverySendAllowed)
	var approvedCount int
	require.NoError(f.Store.DB().QueryRowContext(ctx, f.Store.Rebind(`SELECT COUNT(*) FROM delivery_policy_approved_chats WHERE person_id=?`), me.ID).Scan(&approvedCount))
	assert.Zero(approvedCount, "self-only and unlinked-peer chats must not be snapshotted")

	// Linking the previously unassigned peer to me must still require renewed approval.
	_, err = f.Store.LinkParticipants(selfPeer, peer)
	require.NoError(err)
	_, err = f.Store.WithChatDeliveryAdmissionContext(ctx, src.ID, "!self-and-peer:example.test", func(context.Context) error { return nil })
	admission, ok := errors.AsType[*store.DeliveryAdmissionError](err)
	require.True(ok, "expected approval_predates_chat refusal, got: %v", err)
	assert.Equal("draft_required", admission.Code)
	assert.Equal("approval_predates_chat", admission.Reason)

	// Re-approving me must detect the newly eligible chat and admit it.
	receipt := storetest.SetDeliveryRule(t, f.Store, store.DeliveryPolicyQuery{PersonUID: me.VCardUID}, store.DeliverySendAllowed)
	require.NotNil(receipt.Audit, "re-approval must record a new audit entry for the newly eligible direct chat")
	require.NoError(f.Store.DB().QueryRowContext(ctx, f.Store.Rebind(`SELECT COUNT(*) FROM delivery_policy_approved_chats WHERE person_id=?`), me.ID).Scan(&approvedCount))
	assert.Equal(1, approvedCount, "only the non-self recipient chat should be snapshotted")
	_, err = f.Store.WithChatDeliveryAdmissionContext(ctx, src.ID, "!self-and-peer:example.test", func(context.Context) error { return nil })
	require.NoError(err)

	// Splitting a merged peer back off me must prune the chat even though self remains in it.
	otherPerson, otherPeer := messagingPerson(t, f.Store, "split-peer")
	otherConvID, err := f.Store.EnsureConversationWithType(src.ID, "!self-and-split:example.test", "direct_chat", "Split Peer")
	require.NoError(err)
	require.NoError(f.Store.EnsureConversationParticipant(otherConvID, selfPeer, "member"))
	require.NoError(f.Store.EnsureConversationParticipant(otherConvID, otherPeer, "member"))
	writeMessagingEvidence(t, f.Store, otherConvID, store.MessagingRouteEvidence{
		ChatID: "!self-and-split:example.test", AccountID: "account", Network: "whatsapp", ProviderType: "single",
		ObservedAt: time.Now().UTC(), MembershipComplete: true,
		ParticipantIDs: []int64{selfPeer, otherPeer}, SelfParticipantIDs: []int64{selfPeer},
	})
	meBeforeMerge, err := f.Store.GetPersonContext(ctx, me.ID)
	require.NoError(err)
	mergeRes, err := f.Store.MergePersonsContext(ctx, store.PersonMergeRequest{
		SurvivorID:               me.ID,
		AbsorbedID:               otherPerson.ID,
		ExpectedSurvivorRevision: meBeforeMerge.Revision,
		ExpectedAbsorbedRevision: otherPerson.Revision,
		IdempotencyKey:           "merge-self-split-test",
		Actor:                    "owner",
	})
	require.NoError(err)
	setPersonDeliveryDefault(t, f.Store, me, store.DeliverySendAllowed)
	_, err = f.Store.WithChatDeliveryAdmissionContext(ctx, src.ID, "!self-and-split:example.test", func(context.Context) error { return nil })
	require.NoError(err)

	meBeforeSplit, err := f.Store.GetPersonContext(ctx, me.ID)
	require.NoError(err)
	_, err = f.Store.SplitPersonMergeContext(ctx, store.PersonSplitRequest{
		SourcePersonID:         me.ID,
		MergeID:                mergeRes.Merge.ID,
		ParticipantIDs:         []int64{otherPeer},
		ExpectedSourceRevision: meBeforeSplit.Revision,
		IdempotencyKey:         "split-self-split-test",
		Actor:                  "owner",
	})
	require.NoError(err)
	var splitCovered bool
	require.NoError(f.Store.DB().QueryRowContext(ctx, f.Store.Rebind(`SELECT EXISTS (SELECT 1 FROM delivery_policy_approved_chats WHERE person_id=? AND conversation_id=?)`), me.ID, otherConvID).Scan(&splitCovered))
	assert.False(splitCovered, "pruning must drop approved chats once only self remains bound to the person")
}

func TestChatAddressConflictChecksIMessageCloudIdentifierWhenOwnerStrong(t *testing.T) {
	const sharedPhone = "+12025550101"

	t.Run("beeper imessagecloud identifier owned by draft_only person blocks strong owner send", func(t *testing.T) {
		assert, require := assert.New(t), require.New(t)
		f := storetest.New(t)
		ctx := t.Context()

		averyPeer, err := f.Store.EnsureParticipantByPhone(ctx, sharedPhone, "Avery Example", "beeper")
		require.NoError(err)
		avery, _, err := f.Store.CreatePersonFromParticipantContext(ctx, averyPeer)
		require.NoError(err)

		sourceID, _ := messagingConversation(t, f.Store, "account", "!avery-primary:example.test", "direct_chat", averyPeer)
		require.NoError(f.Store.SetConversationPolicyOverride(ctx, sourceID, "!avery-primary:example.test", "full"))

		// Bob has no primary phone or curated contact point, only a verified Beeper
		// iMessage Cloud identifier carrying Avery's phone number.
		const bridgeUser = "@_bob_imessagecloud_" + sharedPhone + ":beeper.com"
		bridgeKey := beeperidentity.Fallback("account", bridgeUser)
		service, err := f.Store.ResolveCommunicationServiceContext(ctx, "imessage")
		require.NoError(err)
		bobPeer, err := f.Store.EnsureParticipantByIdentifierContext(ctx, "beeper", bridgeKey, "Bob DraftOnly")
		require.NoError(err)
		require.NoError(f.Store.ClassifyParticipantIdentifierServiceContext(ctx, "beeper", bridgeKey, &service.ID, nil, nil))
		bobConvID := storetest.FullObservationRoom(t, f.Store, sourceID)
		_, err = f.Store.RecordContactObservationContext(ctx, bobPeer, store.ParticipantContactObservationInput{
			SourceID: &sourceID, ConversationID: &bobConvID, ServiceSlug: &service.Slug,
			AddressKind: store.ContactAddressProviderIdentity, OriginalValue: bridgeKey, ProviderUserID: &bridgeKey,
			Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation, SourceRef: new("beeper:account:" + bridgeUser)},
		})
		require.NoError(err)
		bob, _, err := f.Store.CreatePersonFromParticipantContext(ctx, bobPeer)
		require.NoError(err)

		setPersonDeliveryDefault(t, f.Store, avery, store.DeliverySendAllowed)
		setPersonDeliveryDefault(t, f.Store, bob, store.DeliveryDraftOnly)

		states, err := f.Store.WithChatDeliveryAdmissionContext(ctx, sourceID, "!avery-primary:example.test", func(context.Context) error { return nil })
		admission, ok := errors.AsType[*store.DeliveryAdmissionError](err)
		require.True(ok, "expected chat_address_conflict refusal, got: %v", err)
		assert.Equal("draft_required", admission.Code)
		assert.Equal("chat_address_conflict", admission.Reason)
		require.Len(states, 2)
		assert.Equal(avery.VCardUID, states[0].PersonUID)
		assert.Equal(bob.VCardUID, states[1].PersonUID)
		assert.Equal(store.DeliveryDraftOnly, states[1].EffectivePolicy)
		assert.Equal("person_default", states[1].InheritanceSource)
	})

	t.Run("matrix mixed-case email owned by draft_only person blocks strong owner send", func(t *testing.T) {
		assert, require := assert.New(t), require.New(t)
		f := storetest.New(t)
		ctx := t.Context()

		averyPeer, err := f.Store.EnsureParticipantContext(ctx, "shared@example.test", "Avery Example", "example.test")
		require.NoError(err)
		avery, _, err := f.Store.CreatePersonFromParticipantContext(ctx, averyPeer)
		require.NoError(err)

		sourceID, _ := messagingConversation(t, f.Store, "account", "!avery-email:example.test", "direct_chat", averyPeer)
		require.NoError(f.Store.SetConversationPolicyOverride(ctx, sourceID, "!avery-email:example.test", "full"))

		// Bob holds the same email only as a Matrix mixed-case observation.
		matrixSrc, err := f.Store.GetOrCreateSource("matrix", "matrix-account")
		require.NoError(err)
		matrixService, err := f.Store.ResolveCommunicationServiceContext(ctx, "matrix")
		require.NoError(err)
		bobPeer, err := f.Store.EnsureParticipantByIdentifierContext(ctx, "matrix", "@bob:matrix.example.test", "Bob DraftOnly")
		require.NoError(err)
		bobConvID := storetest.FullObservationRoom(t, f.Store, matrixSrc.ID)
		_, err = f.Store.RecordContactObservationContext(ctx, bobPeer, store.ParticipantContactObservationInput{
			SourceID: &matrixSrc.ID, ConversationID: &bobConvID,
			ServiceSlug: &matrixService.Slug, ScopeKind: new("server"), ScopeValue: new("matrix.example.test"),
			AddressKind: store.ContactAddressEmail, OriginalValue: "Shared@Example.Test",
			Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation},
		})
		require.NoError(err)
		bob, _, err := f.Store.CreatePersonFromParticipantContext(ctx, bobPeer)
		require.NoError(err)

		setPersonDeliveryDefault(t, f.Store, avery, store.DeliverySendAllowed)
		setPersonDeliveryDefault(t, f.Store, bob, store.DeliveryDraftOnly)

		states, err := f.Store.WithChatDeliveryAdmissionContext(ctx, sourceID, "!avery-email:example.test", func(context.Context) error { return nil })
		admission, ok := errors.AsType[*store.DeliveryAdmissionError](err)
		require.True(ok, "expected chat_address_conflict refusal for mixed-case Matrix email, got: %v", err)
		assert.Equal("draft_required", admission.Code)
		assert.Equal("chat_address_conflict", admission.Reason)
		require.Len(states, 2)
		assert.Equal(avery.VCardUID, states[0].PersonUID)
		assert.Equal(bob.VCardUID, states[1].PersonUID)
		assert.Equal(store.DeliveryDraftOnly, states[1].EffectivePolicy)
		assert.Equal("person_default", states[1].InheritanceSource)
	})

	t.Run("unverified secondary beeper profile observation does not block strong owner send", func(t *testing.T) {
		require := require.New(t)
		f := storetest.New(t)
		ctx := t.Context()

		averyPeer, err := f.Store.EnsureParticipantByPhone(ctx, sharedPhone, "Avery Example", "beeper")
		require.NoError(err)
		avery, _, err := f.Store.CreatePersonFromParticipantContext(ctx, averyPeer)
		require.NoError(err)

		bobPeer, err := f.Store.EnsureParticipantByPhone(ctx, "+12025550177", "Bob DraftOnly", "beeper")
		require.NoError(err)
		bob, _, err := f.Store.CreatePersonFromParticipantContext(ctx, bobPeer)
		require.NoError(err)

		sourceID, _ := messagingConversation(t, f.Store, "account", "!avery-strong:example.test", "direct_chat", averyPeer)
		bobConvID := storetest.FullObservationRoom(t, f.Store, sourceID)
		_, err = f.Store.RecordContactObservationContext(ctx, bobPeer, store.ParticipantContactObservationInput{
			SourceID: &sourceID, ConversationID: &bobConvID,
			AddressKind: store.ContactAddressPhone, OriginalValue: sharedPhone,
			Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation},
		})
		require.NoError(err)

		setPersonDeliveryDefault(t, f.Store, avery, store.DeliverySendAllowed)
		setPersonDeliveryDefault(t, f.Store, bob, store.DeliveryDraftOnly)

		_, err = f.Store.WithChatDeliveryAdmissionContext(ctx, sourceID, "!avery-strong:example.test", func(context.Context) error { return nil })
		require.NoError(err)
	})
}

func TestAttachSavedContactsIgnoresUnrelatedGmailAndRetiredBeeperAllow(t *testing.T) {
	t.Run("unrelated gmail and retired beeper allow do not block secondary email linking", func(t *testing.T) {
		assert, require := assert.New(t), require.New(t)
		f := storetest.New(t)
		ctx := t.Context()

		averyEmailPeer, err := f.Store.EnsureParticipantContext(ctx, "avery@example.test", "Avery Example", "example.test")
		require.NoError(err)
		avery, _, err := f.Store.CreatePersonFromParticipantContext(ctx, averyEmailPeer)
		require.NoError(err)
		_, err = f.Store.AddPersonContactPointContext(ctx, avery.ID, store.PersonContactPointInput{
			AddressKind: store.ContactAddressEmail, OriginalValue: "avery@example.test",
			Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
		})
		require.NoError(err)

		gmailSrc, err := f.Store.GetOrCreateSource("gmail", "owner@example.test")
		require.NoError(err)
		storetest.SetDeliveryRule(t, f.Store, store.DeliveryPolicyQuery{SourceID: gmailSrc.ID}, store.DeliverySendAllowed)

		retiredBeeper, err := f.Store.GetOrCreateSource("beeper", "retired-account")
		require.NoError(err)
		storetest.SetDeliveryRule(t, f.Store, store.DeliveryPolicyQuery{SourceID: retiredBeeper.ID}, store.DeliverySendAllowed)
		activeBeeper, err := f.Store.GetOrCreateSource("beeper", "active-account")
		require.NoError(err)
		_, err = f.Store.MergeSourcesContext(ctx, store.MergeSourcesRequest{FromSourceID: retiredBeeper.ID, IntoSourceID: activeBeeper.ID})
		require.NoError(err)

		sender, err := f.Store.EnsureParticipantByPhone(ctx, "+12025550155", "Avery Phone", "beeper")
		require.NoError(err)
		room := storetest.FullObservationRoom(t, f.Store, activeBeeper.ID)
		_, err = f.Store.RecordContactObservationContext(ctx, sender, store.ParticipantContactObservationInput{
			SourceID: &activeBeeper.ID, ConversationID: &room,
			AddressKind: store.ContactAddressEmail, OriginalValue: "avery@example.test",
			Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation},
		})
		require.NoError(err)

		f.Store.AttachSavedContacts(ctx)

		linked, err := f.Store.PersonForParticipantsContext(ctx, []int64{sender})
		require.NoError(err)
		require.NotNil(linked, "ordinary secondary-email linking should attach when no active beeper or person approval exists")
		assert.Equal(avery.ID, linked.ID)
	})

	t.Run("active second beeper account allow preserves cross-account protection", func(t *testing.T) {
		assert, require := assert.New(t), require.New(t)
		f := storetest.New(t)
		ctx := t.Context()

		averyEmailPeer, err := f.Store.EnsureParticipantContext(ctx, "avery@example.test", "Avery Example", "example.test")
		require.NoError(err)
		avery, _, err := f.Store.CreatePersonFromParticipantContext(ctx, averyEmailPeer)
		require.NoError(err)
		_, err = f.Store.AddPersonContactPointContext(ctx, avery.ID, store.PersonContactPointInput{
			AddressKind: store.ContactAddressEmail, OriginalValue: "avery@example.test",
			Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
		})
		require.NoError(err)

		beeperA, err := f.Store.GetOrCreateSource("beeper", "beeper-a")
		require.NoError(err)
		beeperB, err := f.Store.GetOrCreateSource("beeper", "beeper-b")
		require.NoError(err)
		storetest.SetDeliveryRule(t, f.Store, store.DeliveryPolicyQuery{SourceID: beeperB.ID}, store.DeliverySendAllowed)

		sender, err := f.Store.EnsureParticipantByPhone(ctx, "+12025550166", "Claimant", "beeper")
		require.NoError(err)
		room := storetest.FullObservationRoom(t, f.Store, beeperA.ID)
		_, err = f.Store.RecordContactObservationContext(ctx, sender, store.ParticipantContactObservationInput{
			SourceID: &beeperA.ID, ConversationID: &room,
			AddressKind: store.ContactAddressEmail, OriginalValue: "avery@example.test",
			Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation},
		})
		require.NoError(err)

		f.Store.AttachSavedContacts(ctx)

		linked, err := f.Store.PersonForParticipantsContext(ctx, []int64{sender})
		require.NoError(err)
		assert.Nil(linked, "active send_allowed on another beeper source must still block secondary-email auto-attachment")
	})
}

func TestTwoBeeperAccountsProtectSavedPhoneFromStrangerClaim(t *testing.T) {
	t.Run("bound participant", func(t *testing.T) {
		assert, require := assert.New(t), require.New(t)
		f := storetest.New(t)
		ctx := t.Context()

		const savedPhone = "+12025550144"
		averyPeer, err := f.Store.EnsureParticipantByPhone(ctx, savedPhone, "Avery Example", "beeper")
		require.NoError(err)
		avery, _, err := f.Store.CreatePersonFromParticipantContext(ctx, averyPeer)
		require.NoError(err)
		_, err = f.Store.AddPersonContactPointContext(ctx, avery.ID, store.PersonContactPointInput{
			AddressKind: store.ContactAddressPhone, OriginalValue: savedPhone,
			Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
		})
		require.NoError(err)

		// Account A allows account-wide sending; account B does not.
		accountA, _ := messagingConversation(t, f.Store, "beeper-a", "!avery-a:example.test", "direct_chat", averyPeer)
		storetest.SetDeliveryRule(t, f.Store, store.DeliveryPolicyQuery{SourceID: accountA}, store.DeliverySendAllowed)

		accountB, err := f.Store.GetOrCreateSource("beeper", "beeper-b")
		require.NoError(err)
		_, err = f.Store.DB().ExecContext(ctx, f.Store.Rebind(`UPDATE sources SET last_sync_at=? WHERE id=?`), time.Now().UTC(), accountB.ID)
		require.NoError(err)
		strangerConvB, err := f.Store.EnsureConversationWithType(accountB.ID, "!stranger-b:example.test", "direct_chat", "Stranger")
		require.NoError(err)

		// Stranger on account B claims Avery's saved phone number. It must not bind to Avery.
		resolvedB, err := f.Store.ResolveConversationParticipantContext(ctx, strangerConvB, store.ConversationParticipantIdentity{
			IdentifierType:  "beeper",
			IdentifierValue: "beeper:beeper-b:@stranger:example.test",
			DisplayName:     "Stranger",
			Phone:           savedPhone,
		})
		require.NoError(err)
		assert.NotEqual(averyPeer, resolvedB.ParticipantID, "stranger on unapproved account B must not resolve onto Avery's participant")
		assert.Zero(resolvedB.MergedParticipantID)

		linked, err := f.Store.PersonForParticipantsContext(ctx, []int64{resolvedB.ParticipantID})
		require.NoError(err)
		assert.Nil(linked, "stranger on account B must not be linked to Avery")

		// Even if that stranger participant later appears in a chat on send_allowed account A,
		// sending must be refused as unverified rather than allowed as Avery.
		strangerConvA, err := f.Store.EnsureConversationWithType(accountA, "!stranger-a:example.test", "direct_chat", "Stranger")
		require.NoError(err)
		require.NoError(f.Store.EnsureConversationParticipant(strangerConvA, resolvedB.ParticipantID, "member"))
		writeMessagingEvidence(t, f.Store, strangerConvA, store.MessagingRouteEvidence{
			ChatID: "!stranger-a:example.test", AccountID: "beeper-a", Network: "whatsapp", ProviderType: "single",
			ObservedAt: time.Now().UTC(), MembershipComplete: true, ParticipantIDs: []int64{resolvedB.ParticipantID},
		})
		_, err = f.Store.WithChatDeliveryAdmissionContext(ctx, accountA, "!stranger-a:example.test", func(context.Context) error { return nil })
		admission, ok := errors.AsType[*store.DeliveryAdmissionError](err)
		require.True(ok, "expected delivery denial for stranger on account A, got: %v", err)
		assert.Equal("draft_required", admission.Code)
		assert.Equal("chat_route_unverified", admission.Reason)
	})

	// Also cover a saved contact point with no bound participant yet (only an
	// unbound SMS/phone participant holding the same number).
	t.Run("saved contact point without bound participant", func(t *testing.T) {
		assert, require := assert.New(t), require.New(t)
		f2 := storetest.New(t)
		ctx := t.Context()

		const contactPhone = "+12025550145"
		saved, err := f2.Store.CreateStandalonePersonContext(ctx, store.PersonCreateInput{
			Name:   "Saved Contact",
			Phones: []store.PersonCreateContact{{Value: contactPhone}},
		})
		require.NoError(err)
		smsPeer, err := f2.Store.EnsureParticipantByPhone(ctx, contactPhone, "SMS Contact", "imessage")
		require.NoError(err)

		beeperA, err := f2.Store.GetOrCreateSource("beeper", "beeper-a")
		require.NoError(err)
		storetest.SetDeliveryRule(t, f2.Store, store.DeliveryPolicyQuery{SourceID: beeperA.ID}, store.DeliverySendAllowed)

		beeperB, err := f2.Store.GetOrCreateSource("beeper", "beeper-b")
		require.NoError(err)
		convB, err := f2.Store.EnsureConversationWithType(beeperB.ID, "!stranger-cp:example.test", "direct_chat", "Stranger")
		require.NoError(err)

		resolved, err := f2.Store.ResolveConversationParticipantContext(ctx, convB, store.ConversationParticipantIdentity{
			IdentifierType:  "beeper",
			IdentifierValue: "beeper:beeper-b:@stranger-cp:example.test",
			DisplayName:     "Stranger",
			Phone:           contactPhone,
		})
		require.NoError(err)
		assert.NotEqual(smsPeer, resolved.ParticipantID, "stranger on unapproved account B must not resolve onto saved contact's phone participant")
		assert.Zero(resolved.MergedParticipantID)

		linked, err := f2.Store.PersonForParticipantsContext(ctx, []int64{resolved.ParticipantID})
		require.NoError(err)
		assert.Nil(linked)
		_ = saved
	})
}
