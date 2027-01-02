package beeper

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/beeper/desktop"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/beepertest"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestBeeperProfileSpoofDoesNotGainSendApproval(t *testing.T) {
	for _, tc := range []struct {
		name         string
		accountAllow bool
		spoofField   string
		spoofValue   string
	}{
		{name: "person_default email spoof", spoofField: "email", spoofValue: "avery@example.test"},
		{name: "person_default phone spoof", spoofField: "phoneNumber", spoofValue: "+12025550101"},
		{name: "account send_allowed email spoof", accountAllow: true, spoofField: "email", spoofValue: "avery@example.test"},
		{name: "account send_allowed phone spoof", accountAllow: true, spoofField: "phoneNumber", spoofValue: "+12025550101"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			ctx := t.Context()

			base := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
			f := beepertest.New(t)
			f.AddAccount(map[string]any{
				"accountID": "signal",
				"bridge":    map[string]any{"type": "signal"},
				"status":    "connected",
			})

			averyParticipant := map[string]any{"id": "@avery:example.test", "fullName": "Avery Example", tc.spoofField: tc.spoofValue}
			averyChat := &beepertest.Chat{
				ID:           "!avery-dm:example.test",
				AccountID:    "signal",
				Network:      "Signal",
				Type:         "single",
				LastActivity: base.Add(10 * time.Minute),
				Participants: []map[string]any{
					{"id": "@self:example.test", "fullName": "Self Example", "isSelf": true},
					averyParticipant,
				},
				Msgs: []beepertest.Message{
					{ID: "m-avery-1", ChatID: "!avery-dm:example.test", AccountID: "signal", SortKey: 1, Timestamp: base.Add(10 * time.Minute), Text: "hello from Avery", SenderID: "@avery:example.test"},
				},
			}
			samChat := &beepertest.Chat{
				ID:           "!sam-dm:example.test",
				AccountID:    "signal",
				Network:      "Signal",
				Type:         "single",
				LastActivity: base,
				Participants: []map[string]any{
					{"id": "@self:example.test", "fullName": "Self Example", "isSelf": true},
					{"id": "@sam:example.test", "fullName": "Sam Example"},
				},
				Msgs: []beepertest.Message{
					{ID: "m-sam-1", ChatID: "!sam-dm:example.test", AccountID: "signal", SortKey: 1, Timestamp: base, Text: "older chat from Sam", SenderID: "@sam:example.test"},
				},
			}
			f.AddChat(averyChat)
			f.AddChat(samChat)

			imp, st, closeServer := newTestImporter(t, f)
			t.Cleanup(closeServer)
			opts := ImportOptions{AccountID: "signal", NoMedia: true}

			sum, err := imp.Import(ctx, opts)
			require.NoError(err)

			// Bind Avery's synced participant into a durable person.
			var averyPID int64
			if tc.spoofField == "email" {
				averyPID, err = st.EnsureParticipantContext(ctx, "avery@example.test", "Avery Example", "example.test")
			} else {
				averyPID, err = st.EnsureParticipantByPhone(ctx, "+12025550101", "Avery Example", participantIdentifierType)
			}
			require.NoError(err)
			avery, _, err := st.CreatePersonFromParticipantContext(ctx, averyPID)
			require.NoError(err)
			if tc.accountAllow {
				storetest.SetDeliveryRule(t, st, store.DeliveryPolicyQuery{SourceID: sum.SourceID}, store.DeliverySendAllowed)
			} else {
				storetest.SetDeliveryRule(t, st, store.DeliveryPolicyQuery{PersonUID: avery.VCardUID}, store.DeliverySendAllowed)
			}

			// Confirm Avery's own direct chat is allowed before the spoof attempt.
			_, err = st.WithChatDeliveryAdmissionContext(ctx, sum.SourceID, "!avery-dm:example.test", func(context.Context) error { return nil })
			require.NoError(err)

			// Sam updates their profile to claim Avery's email or phone and sends a message.
			later := base.Add(30 * time.Minute)
			f.Mu.Lock()
			samChat.LastActivity = later
			samChat.Participants = []map[string]any{
				{"id": "@self:example.test", "fullName": "Self Example", "isSelf": true},
				{"id": "@sam:example.test", "fullName": "Sam Example", tc.spoofField: tc.spoofValue},
			}
			samChat.Msgs = append(samChat.Msgs, beepertest.Message{
				ID: "m-sam-2", ChatID: "!sam-dm:example.test", AccountID: "signal", SortKey: 2,
				Timestamp: later, Text: "now claiming Avery's contact detail", SenderID: "@sam:example.test",
			})
			f.Mu.Unlock()

			_, err = imp.Import(ctx, opts)
			require.NoError(err)

			// Verify the second import actually processed Sam's updated profile
			// and recorded the spoofed address as an observation on Sam's own
			// participant rather than skipping the update or binding to Avery.
			obsKind := store.ContactAddressEmail
			if tc.spoofField == "phoneNumber" {
				obsKind = store.ContactAddressPhone
			}
			var obsCount int
			require.NoError(st.DB().QueryRowContext(ctx, st.Rebind(`
				SELECT COUNT(DISTINCT o.participant_id) FROM participant_contact_observations o
				WHERE o.participant_id <> ?
				  AND o.address_kind = ?
				  AND o.normalized_value = ?`), averyPID, obsKind, tc.spoofValue).Scan(&obsCount))
			assert.Equal(1, obsCount, "second import must record Sam's claimed address as an observation on Sam's separate participant")

			// Avery's own chat stays allowed.
			_, err = st.WithChatDeliveryAdmissionContext(ctx, sum.SourceID, "!avery-dm:example.test", func(context.Context) error { return nil })
			require.NoError(err)

			// Sam's chat must remain refused even though Sam's chat predated approval.
			called := false
			_, err = st.WithChatDeliveryAdmissionContext(ctx, sum.SourceID, "!sam-dm:example.test", func(context.Context) error {
				called = true
				return nil
			})
			assert.False(called)
			admission, ok := errors.AsType[*store.DeliveryAdmissionError](err)
			require.True(ok, "expected delivery denial, got: %v", err)
			assert.Equal("draft_required", admission.Code)
			assert.Equal("chat_route_unverified", admission.Reason)
		})
	}
}

func TestBeeperSavedContactPointSpoofDoesNotGainSendApproval(t *testing.T) {
	for _, tc := range []struct {
		name         string
		accountAllow bool
		existingChat bool
		spoofField   string
		spoofValue   string
		contactKind  store.ContactAddressKind
	}{
		{
			name:         "account send_allowed new sender claims saved email",
			accountAllow: true, spoofField: "email", spoofValue: "saved-only@example.test",
			contactKind: store.ContactAddressEmail,
		},
		{
			name:         "account send_allowed existing sender claims saved email",
			accountAllow: true, existingChat: true, spoofField: "email", spoofValue: "saved-only@example.test",
			contactKind: store.ContactAddressEmail,
		},
		{
			name:         "account send_allowed new sender claims saved phone",
			accountAllow: true, spoofField: "phoneNumber", spoofValue: "+12025550199",
			contactKind: store.ContactAddressPhone,
		},
		{
			name:         "person send_allowed existing sender claims saved phone",
			accountAllow: false, existingChat: true, spoofField: "phoneNumber", spoofValue: "+12025550199",
			contactKind: store.ContactAddressPhone,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			ctx := t.Context()

			base := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
			f := beepertest.New(t)
			f.AddAccount(map[string]any{
				"accountID": "signal",
				"bridge":    map[string]any{"type": "signal"},
				"status":    "connected",
			})
			seedChat := &beepertest.Chat{
				ID: "!seed-dm:example.test", AccountID: "signal", Network: "Signal",
				Type: "single", LastActivity: base,
				Participants: []map[string]any{
					{"id": "@self:example.test", "fullName": "Self Example", "isSelf": true},
					{"id": "@seed:example.test", "fullName": "Seed Contact"},
				},
				Msgs: []beepertest.Message{
					{ID: "m-seed-1", ChatID: "!seed-dm:example.test", AccountID: "signal", SortKey: 1, Timestamp: base, Text: "seed", SenderID: "@seed:example.test"},
				},
			}
			f.AddChat(seedChat)
			var samChat *beepertest.Chat
			if tc.existingChat {
				samChat = &beepertest.Chat{
					ID: "!sam-saved-dm:example.test", AccountID: "signal", Network: "Signal",
					Type: "single", LastActivity: base,
					Participants: []map[string]any{
						{"id": "@self:example.test", "fullName": "Self Example", "isSelf": true},
						{"id": "@sam:example.test", "fullName": "Sam Example"},
					},
					Msgs: []beepertest.Message{
						{ID: "m-sam-1", ChatID: "!sam-saved-dm:example.test", AccountID: "signal", SortKey: 1, Timestamp: base, Text: "prior chat", SenderID: "@sam:example.test"},
					},
				}
				f.AddChat(samChat)
			}

			imp, st, closeServer := newTestImporter(t, f)
			t.Cleanup(closeServer)
			opts := ImportOptions{AccountID: "signal", NoMedia: true}

			sum, err := imp.Import(ctx, opts)
			require.NoError(err)

			// Create a standalone person whose address exists ONLY as a saved
			// contact point (no participants row holds this email or phone).
			contactInput := store.PersonCreateInput{Name: "Avery Saved"}
			if tc.contactKind == store.ContactAddressEmail {
				contactInput.Emails = []store.PersonCreateContact{{Value: tc.spoofValue}}
			} else {
				contactInput.Phones = []store.PersonCreateContact{{Value: tc.spoofValue}}
			}
			avery, err := st.CreateStandalonePersonContext(ctx, contactInput)
			require.NoError(err)

			if tc.accountAllow {
				storetest.SetDeliveryRule(t, st, store.DeliveryPolicyQuery{SourceID: sum.SourceID}, store.DeliverySendAllowed)
			} else {
				storetest.SetDeliveryRule(t, st, store.DeliveryPolicyQuery{PersonUID: avery.VCardUID}, store.DeliverySendAllowed)
			}

			later := base.Add(30 * time.Minute)
			if samChat != nil {
				f.Mu.Lock()
				samChat.LastActivity = later
				samChat.Participants = []map[string]any{
					{"id": "@self:example.test", "fullName": "Self Example", "isSelf": true},
					{"id": "@sam:example.test", "fullName": "Sam Example", tc.spoofField: tc.spoofValue},
				}
				samChat.Msgs = append(samChat.Msgs, beepertest.Message{
					ID: "m-sam-2", ChatID: "!sam-saved-dm:example.test", AccountID: "signal", SortKey: 2,
					Timestamp: later, Text: "spoofing saved contact", SenderID: "@sam:example.test",
				})
				f.Mu.Unlock()
			} else {
				f.AddChat(&beepertest.Chat{
					ID: "!sam-saved-dm:example.test", AccountID: "signal", Network: "Signal",
					Type: "single", LastActivity: later,
					Participants: []map[string]any{
						{"id": "@self:example.test", "fullName": "Self Example", "isSelf": true},
						{"id": "@sam:example.test", "fullName": "Sam Example", tc.spoofField: tc.spoofValue},
					},
					Msgs: []beepertest.Message{
						{ID: "m-sam-1", ChatID: "!sam-saved-dm:example.test", AccountID: "signal", SortKey: 1, Timestamp: later, Text: "spoofing saved contact", SenderID: "@sam:example.test"},
					},
				})
			}

			_, err = imp.Import(ctx, opts)
			require.NoError(err)

			// Run post-import saved contact attachment: Sam must NOT attach to Avery.
			st.AttachSavedContacts(ctx)

			personAfter, err := st.GetPersonContext(ctx, avery.ID)
			require.NoError(err)
			assert.Empty(personAfter.ParticipantIDs, "spoofing a saved-only contact point must not attach Sam to Avery")

			called := false
			_, err = st.WithChatDeliveryAdmissionContext(ctx, sum.SourceID, "!sam-saved-dm:example.test", func(context.Context) error {
				called = true
				return nil
			})
			assert.False(called)
			admission, ok := errors.AsType[*store.DeliveryAdmissionError](err)
			require.True(ok, "expected delivery denial, got: %v", err)
			assert.Equal("draft_required", admission.Code)
			assert.Equal("chat_route_unverified", admission.Reason)
		})
	}
}

func TestBeeperDualPhoneAndEmailAttachesToSavedEmailWithoutDeliveryApproval(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	ctx := t.Context()

	base := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
	f := beepertest.New(t)
	f.AddAccount(map[string]any{
		"accountID": "signal",
		"bridge":    map[string]any{"type": "signal"},
		"status":    "connected",
	})
	f.AddChat(&beepertest.Chat{
		ID: "!dual-dm:example.test", AccountID: "signal", Network: "Signal",
		Type: "single", LastActivity: base,
		Participants: []map[string]any{
			{"id": "@self:example.test", "fullName": "Self Example", "isSelf": true},
			{
				"id":          "@pat:example.test",
				"fullName":    "Pat Example",
				"phoneNumber": "+12025550142",
				"email":       "pat-only-email@example.test",
			},
		},
		Msgs: []beepertest.Message{
			{ID: "m-pat-1", ChatID: "!dual-dm:example.test", AccountID: "signal", SortKey: 1, Timestamp: base, Text: "hello", SenderID: "@pat:example.test"},
		},
	})

	imp, st, closeServer := newTestImporter(t, f)
	t.Cleanup(closeServer)

	pat, err := st.CreateStandalonePersonContext(ctx, store.PersonCreateInput{
		Name:   "Pat Saved",
		Emails: []store.PersonCreateContact{{Value: "pat-only-email@example.test"}},
	})
	require.NoError(err)

	_, err = imp.Import(ctx, ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)
	st.AttachSavedContacts(ctx)

	after, err := st.GetPersonContext(ctx, pat.ID)
	require.NoError(err)
	assert.Len(after.ParticipantIDs, 1, "ordinary Beeper contact with phone+email should attach to saved email when no delivery approval applies")
}

func TestBeeperRetiringUnrelatedPhoneKeepsApprovedSecondaryEmailLink(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	ctx := t.Context()

	base := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
	f := beepertest.New(t)
	f.AddAccount(map[string]any{
		"accountID": "signal",
		"bridge":    map[string]any{"type": "signal"},
		"status":    "connected",
	})
	f.AddChat(&beepertest.Chat{
		ID: "!keep-link-dm:example.test", AccountID: "signal", Network: "Signal",
		Type: "single", LastActivity: base,
		Participants: []map[string]any{
			{"id": "@self:example.test", "fullName": "Self Example", "isSelf": true},
			{
				"id":          "@pat-keep:example.test",
				"fullName":    "Pat Keep",
				"phoneNumber": "+12025550142",
				"email":       "pat-keep@example.test",
			},
		},
		Msgs: []beepertest.Message{
			{ID: "m-keep-1", ChatID: "!keep-link-dm:example.test", AccountID: "signal", SortKey: 1, Timestamp: base, Text: "hello", SenderID: "@pat-keep:example.test"},
		},
	})

	imp, st, closeServer := newTestImporter(t, f)
	t.Cleanup(closeServer)

	pat, err := st.CreateStandalonePersonContext(ctx, store.PersonCreateInput{
		Name:   "Pat Keep",
		Emails: []store.PersonCreateContact{{Value: "pat-keep@example.test"}},
		Phones: []store.PersonCreateContact{{Value: "+12025550199"}},
	})
	require.NoError(err)

	sum, err := imp.Import(ctx, ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)
	st.AttachSavedContacts(ctx)

	linked, err := st.GetPersonContext(ctx, pat.ID)
	require.NoError(err)
	require.Len(linked.ParticipantIDs, 1, "Beeper contact should auto-link through saved secondary email before approval")

	storetest.SetDeliveryRule(t, st, store.DeliveryPolicyQuery{PersonUID: pat.VCardUID}, store.DeliverySendAllowed)

	// Retire the unrelated phone number; the existing secondary-email link and
	// delivery approval must both remain intact.
	points, err := st.ListPersonContactPointsContext(ctx, pat.ID, true)
	require.NoError(err)
	var phoneID int64
	for _, pt := range points {
		if pt.AddressKind == store.ContactAddressPhone {
			phoneID = pt.Envelope.ID
		}
	}
	require.NotZero(phoneID)
	require.NoError(st.SupersedePersonContactPointContext(ctx, pat.ID, phoneID, nil))

	after, err := st.GetPersonContext(ctx, pat.ID)
	require.NoError(err)
	assert.Len(after.ParticipantIDs, 1, "retiring an unrelated phone must not drop an approved secondary-email link")

	called := false
	_, err = st.WithChatDeliveryAdmissionContext(ctx, sum.SourceID, "!keep-link-dm:example.test", func(context.Context) error {
		called = true
		return nil
	})
	require.NoError(err)
	assert.True(called, "retiring an unrelated phone must not revoke delivery approval for the surviving link")
}

func TestBeeperDualPhoneAndSpoofedSavedEmailBlockedUnderDeliveryApproval(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	ctx := t.Context()

	base := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
	f := beepertest.New(t)
	f.AddAccount(map[string]any{
		"accountID": "signal",
		"bridge":    map[string]any{"type": "signal"},
		"status":    "connected",
	})
	f.AddChat(&beepertest.Chat{
		ID: "!dual-spoof-dm:example.test", AccountID: "signal", Network: "Signal",
		Type: "single", LastActivity: base,
		Participants: []map[string]any{
			{"id": "@self:example.test", "fullName": "Self Example", "isSelf": true},
			{
				"id":          "@mallory:example.test",
				"fullName":    "Mallory",
				"phoneNumber": "+12025550188",
				"email":       "approved-victim@example.test",
			},
		},
		Msgs: []beepertest.Message{
			{ID: "m-mal-1", ChatID: "!dual-spoof-dm:example.test", AccountID: "signal", SortKey: 1, Timestamp: base, Text: "hi", SenderID: "@mallory:example.test"},
		},
	})

	imp, st, closeServer := newTestImporter(t, f)
	t.Cleanup(closeServer)

	victim, err := st.CreateStandalonePersonContext(ctx, store.PersonCreateInput{
		Name:   "Approved Victim",
		Emails: []store.PersonCreateContact{{Value: "approved-victim@example.test"}},
	})
	require.NoError(err)
	storetest.SetDeliveryRule(t, st, store.DeliveryPolicyQuery{PersonUID: victim.VCardUID}, store.DeliverySendAllowed)

	sum, err := imp.Import(ctx, ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)
	st.AttachSavedContacts(ctx)

	after, err := st.GetPersonContext(ctx, victim.ID)
	require.NoError(err)
	assert.Empty(after.ParticipantIDs, "Beeper profile pairing attacker phone with approved person's saved email must not attach")

	called := false
	_, err = st.WithChatDeliveryAdmissionContext(ctx, sum.SourceID, "!dual-spoof-dm:example.test", func(context.Context) error {
		called = true
		return nil
	})
	assert.False(called)
	admission, ok := errors.AsType[*store.DeliveryAdmissionError](err)
	require.True(ok, "expected delivery denial, got: %v", err)
	assert.Equal("draft_required", admission.Code)
}

func TestBeeperConflictingPhoneAndApprovedEmailStaysUnlinked(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	ctx := t.Context()

	base := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
	f := beepertest.New(t)
	f.AddAccount(map[string]any{
		"accountID": "signal",
		"bridge":    map[string]any{"type": "signal"},
		"status":    "connected",
	})
	f.AddChat(&beepertest.Chat{
		ID: "!conflict-dm:example.test", AccountID: "signal", Network: "Signal",
		Type: "single", LastActivity: base,
		Participants: []map[string]any{
			{"id": "@self:example.test", "fullName": "Self Example", "isSelf": true},
			{
				"id":          "@ambiguous:example.test",
				"fullName":    "Ambiguous Sender",
				"phoneNumber": "+12025550177",
				"email":       "bob-approved@example.test",
			},
		},
		Msgs: []beepertest.Message{
			{ID: "m-amb-1", ChatID: "!conflict-dm:example.test", AccountID: "signal", SortKey: 1, Timestamp: base, Text: "hi", SenderID: "@ambiguous:example.test"},
		},
	})

	imp, st, closeServer := newTestImporter(t, f)
	t.Cleanup(closeServer)

	alice, err := st.CreateStandalonePersonContext(ctx, store.PersonCreateInput{
		Name:   "Alice Phone",
		Phones: []store.PersonCreateContact{{Value: "+12025550177"}},
	})
	require.NoError(err)
	bob, err := st.CreateStandalonePersonContext(ctx, store.PersonCreateInput{
		Name:   "Bob Email",
		Emails: []store.PersonCreateContact{{Value: "bob-approved@example.test"}},
	})
	require.NoError(err)
	storetest.SetDeliveryRule(t, st, store.DeliveryPolicyQuery{PersonUID: bob.VCardUID}, store.DeliverySendAllowed)

	sum, err := imp.Import(ctx, ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)
	// Approve the Beeper source too so even source-wide delivery approval cannot
	// turn an ambiguous conflict into an automatic link to Alice.
	storetest.SetDeliveryRule(t, st, store.DeliveryPolicyQuery{SourceID: sum.SourceID}, store.DeliverySendAllowed)
	st.AttachSavedContacts(ctx)

	afterAlice, err := st.GetPersonContext(ctx, alice.ID)
	require.NoError(err)
	assert.Empty(afterAlice.ParticipantIDs, "conflicting approved email evidence must keep the chat unlinked from the phone owner")

	afterBob, err := st.GetPersonContext(ctx, bob.ID)
	require.NoError(err)
	assert.Empty(afterBob.ParticipantIDs, "conflicting chat must also remain unlinked from the email owner")

	called := false
	_, err = st.WithChatDeliveryAdmissionContext(ctx, sum.SourceID, "!conflict-dm:example.test", func(context.Context) error {
		called = true
		return nil
	})
	assert.False(called)
	admission, ok := errors.AsType[*store.DeliveryAdmissionError](err)
	require.True(ok, "expected delivery denial, got: %v", err)
	assert.Equal("draft_required", admission.Code)
}

func TestBeeperUnapprovedAccountClaimCannotBypassApprovedAccountSourcePolicy(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	ctx := t.Context()

	base := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
	f := beepertest.New(t)
	f.AddAccount(map[string]any{
		"accountID": "signal-approved",
		"bridge":    map[string]any{"type": "signal"},
		"status":    "connected",
	})
	f.AddAccount(map[string]any{
		"accountID": "signal-unapproved",
		"bridge":    map[string]any{"type": "signal"},
		"status":    "connected",
	})
	f.AddChat(&beepertest.Chat{
		ID: "!approved-acct-dm:example.test", AccountID: "signal-approved", Network: "Signal",
		Type: "single", LastActivity: base,
		Participants: []map[string]any{
			{"id": "@self:example.test", "fullName": "Self Example", "isSelf": true},
			{"id": "@stranger:example.test", "fullName": "Stranger", "phoneNumber": "+12025550166"},
		},
		Msgs: []beepertest.Message{
			{ID: "m-app-1", ChatID: "!approved-acct-dm:example.test", AccountID: "signal-approved", SortKey: 1, Timestamp: base, Text: "hi", SenderID: "@stranger:example.test"},
		},
	})
	f.AddChat(&beepertest.Chat{
		ID: "!unapproved-acct-dm:example.test", AccountID: "signal-unapproved", Network: "Signal",
		Type: "single", LastActivity: base.Add(time.Minute),
		Participants: []map[string]any{
			{"id": "@self:example.test", "fullName": "Self Example", "isSelf": true},
			{
				"id":          "@stranger:example.test",
				"fullName":    "Stranger",
				"phoneNumber": "+12025550166",
				"email":       "target-saved@example.test",
			},
		},
		Msgs: []beepertest.Message{
			{ID: "m-unapp-1", ChatID: "!unapproved-acct-dm:example.test", AccountID: "signal-unapproved", SortKey: 1, Timestamp: base.Add(time.Minute), Text: "hi", SenderID: "@stranger:example.test"},
		},
	})

	imp, st, closeServer := newTestImporter(t, f)
	t.Cleanup(closeServer)

	target, err := st.CreateStandalonePersonContext(ctx, store.PersonCreateInput{
		Name:   "Saved Target",
		Emails: []store.PersonCreateContact{{Value: "target-saved@example.test"}},
	})
	require.NoError(err)

	approvedSum, err := imp.Import(ctx, ImportOptions{AccountID: "signal-approved", NoMedia: true})
	require.NoError(err)
	storetest.SetDeliveryRule(t, st, store.DeliveryPolicyQuery{SourceID: approvedSum.SourceID}, store.DeliverySendAllowed)

	// Importing the stranger's claim on an unapproved second Beeper account must
	// not link the shared participant onto the saved contact and unlock delivery
	// on the approved Beeper account.
	_, err = imp.Import(ctx, ImportOptions{AccountID: "signal-unapproved", NoMedia: true})
	require.NoError(err)
	st.AttachSavedContacts(ctx)

	after, err := st.GetPersonContext(ctx, target.ID)
	require.NoError(err)
	assert.Empty(after.ParticipantIDs, "secondary email claim from an unapproved Beeper account must not attach while another source has send_allowed")

	called := false
	_, err = st.WithChatDeliveryAdmissionContext(ctx, approvedSum.SourceID, "!approved-acct-dm:example.test", func(context.Context) error {
		called = true
		return nil
	})
	assert.False(called)
	admission, ok := errors.AsType[*store.DeliveryAdmissionError](err)
	require.True(ok, "expected delivery denial, got: %v", err)
	assert.Equal("draft_required", admission.Code)
}

func TestBeeperProfileChangeToDraftOnlyPhoneBlocksSendUnderAccountAllow(t *testing.T) {
	newDualBackendImporter := func(t *testing.T, f *beepertest.Server) (*Importer, *store.Store) {
		t.Helper()
		srv := f.HTTPServer()
		t.Cleanup(srv.Close)
		st := storetest.New(t).Store
		return NewImporter(st, desktop.NewClient(srv.URL, beepertest.Token, 10000)), st
	}

	t.Run("existing chat profile changes to draft_only person phone participant", func(t *testing.T) {
		assert, require := assert.New(t), require.New(t)
		ctx := t.Context()

		base := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
		f := beepertest.New(t)
		f.AddAccount(map[string]any{
			"accountID": "signal",
			"bridge":    map[string]any{"type": "signal"},
			"status":    "connected",
		})
		averyChat := &beepertest.Chat{
			ID:           "!avery-dm:example.test",
			AccountID:    "signal",
			Network:      "Signal",
			Type:         "single",
			LastActivity: base,
			Participants: []map[string]any{
				{"id": "@self:example.test", "fullName": "Self Example", "isSelf": true},
				{"id": "@avery:example.test", "fullName": "Avery Example", "phoneNumber": "+12025550101"},
			},
			Msgs: []beepertest.Message{
				{ID: "m-avery-1", ChatID: "!avery-dm:example.test", AccountID: "signal", SortKey: 1, Timestamp: base, Text: "hello", SenderID: "@avery:example.test"},
			},
		}
		f.AddChat(averyChat)

		imp, st := newDualBackendImporter(t, f)
		opts := ImportOptions{AccountID: "signal", NoMedia: true}

		sum, err := imp.Import(ctx, opts)
		require.NoError(err)

		averyPID, err := st.EnsureParticipantByPhone(ctx, "+12025550101", "Avery Example", participantIdentifierType)
		require.NoError(err)
		_, _, err = st.CreatePersonFromParticipantContext(ctx, averyPID)
		require.NoError(err)

		bobPID, err := st.EnsureParticipantByPhone(ctx, "+12025550199", "Bob DraftOnly", participantIdentifierType)
		require.NoError(err)
		bob, _, err := st.CreatePersonFromParticipantContext(ctx, bobPID)
		require.NoError(err)

		storetest.SetDeliveryRule(t, st, store.DeliveryPolicyQuery{SourceID: sum.SourceID}, store.DeliverySendAllowed)
		storetest.SetDeliveryRule(t, st, store.DeliveryPolicyQuery{PersonUID: bob.VCardUID}, store.DeliveryDraftOnly)

		// Avery's chat is allowed before the profile change.
		_, err = st.WithChatDeliveryAdmissionContext(ctx, sum.SourceID, "!avery-dm:example.test", func(context.Context) error { return nil })
		require.NoError(err)

		// Contact updates their profile phone to Bob's (draft_only) phone number.
		later := base.Add(30 * time.Minute)
		f.Mu.Lock()
		averyChat.LastActivity = later
		averyChat.Participants = []map[string]any{
			{"id": "@self:example.test", "fullName": "Self Example", "isSelf": true},
			{"id": "@avery:example.test", "fullName": "Avery Example", "phoneNumber": "+12025550199"},
		}
		averyChat.Msgs = append(averyChat.Msgs, beepertest.Message{
			ID: "m-avery-2", ChatID: "!avery-dm:example.test", AccountID: "signal", SortKey: 2,
			Timestamp: later, Text: "number changed", SenderID: "@avery:example.test",
		})
		f.Mu.Unlock()

		_, err = imp.Import(ctx, opts)
		require.NoError(err)

		called := false
		states, err := st.WithChatDeliveryAdmissionContext(ctx, sum.SourceID, "!avery-dm:example.test", func(context.Context) error {
			called = true
			return nil
		})
		assert.False(called)
		admission, ok := errors.AsType[*store.DeliveryAdmissionError](err)
		require.True(ok, "expected delivery denial after profile changed to draft_only phone, got: %v", err)
		assert.Equal("draft_required", admission.Code)
		assert.Equal("draft_required", admission.Reason)
		require.NotEmpty(states)
		assert.Contains(states, store.DeliveryPolicyState{
			PersonUID:         bob.VCardUID,
			PersonID:          bob.ID,
			Revision:          states[len(states)-1].Revision,
			StoredPolicy:      states[len(states)-1].StoredPolicy,
			EffectivePolicy:   store.DeliveryDraftOnly,
			InheritanceSource: "person_default",
			Reason:            "draft_required",
		})
	})

	t.Run("existing chat email peer changes to draft_only saved phone only", func(t *testing.T) {
		assert, require := assert.New(t), require.New(t)
		ctx := t.Context()

		base := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
		f := beepertest.New(t)
		f.AddAccount(map[string]any{
			"accountID": "signal",
			"bridge":    map[string]any{"type": "signal"},
			"status":    "connected",
		})
		averyChat := &beepertest.Chat{
			ID:           "!avery-email-dm:example.test",
			AccountID:    "signal",
			Network:      "Signal",
			Type:         "single",
			LastActivity: base,
			Participants: []map[string]any{
				{"id": "@self:example.test", "fullName": "Self Example", "isSelf": true},
				{"id": "@avery:example.test", "fullName": "Avery Example", "email": "avery@example.test"},
			},
			Msgs: []beepertest.Message{
				{ID: "m-avery-1", ChatID: "!avery-email-dm:example.test", AccountID: "signal", SortKey: 1, Timestamp: base, Text: "hello", SenderID: "@avery:example.test"},
			},
		}
		f.AddChat(averyChat)

		imp, st := newDualBackendImporter(t, f)
		opts := ImportOptions{AccountID: "signal", NoMedia: true}

		sum, err := imp.Import(ctx, opts)
		require.NoError(err)

		averyPID, err := st.EnsureParticipantContext(ctx, "avery@example.test", "Avery Example", "example.test")
		require.NoError(err)
		_, _, err = st.CreatePersonFromParticipantContext(ctx, averyPID)
		require.NoError(err)

		bob, err := st.CreateStandalonePersonContext(ctx, store.PersonCreateInput{
			Name:   "Bob DraftOnly",
			Phones: []store.PersonCreateContact{{Value: "+12025550199"}},
		})
		require.NoError(err)

		storetest.SetDeliveryRule(t, st, store.DeliveryPolicyQuery{SourceID: sum.SourceID}, store.DeliverySendAllowed)
		storetest.SetDeliveryRule(t, st, store.DeliveryPolicyQuery{PersonUID: bob.VCardUID}, store.DeliveryDraftOnly)

		_, err = st.WithChatDeliveryAdmissionContext(ctx, sum.SourceID, "!avery-email-dm:example.test", func(context.Context) error { return nil })
		require.NoError(err)

		later := base.Add(30 * time.Minute)
		f.Mu.Lock()
		averyChat.LastActivity = later
		averyChat.Participants = []map[string]any{
			{"id": "@self:example.test", "fullName": "Self Example", "isSelf": true},
			{"id": "@avery:example.test", "fullName": "Avery Example", "phoneNumber": "+12025550199"},
		}
		averyChat.Msgs = append(averyChat.Msgs, beepertest.Message{
			ID: "m-avery-2", ChatID: "!avery-email-dm:example.test", AccountID: "signal", SortKey: 2,
			Timestamp: later, Text: "number changed", SenderID: "@avery:example.test",
		})
		f.Mu.Unlock()

		_, err = imp.Import(ctx, opts)
		require.NoError(err)

		called := false
		states, err := st.WithChatDeliveryAdmissionContext(ctx, sum.SourceID, "!avery-email-dm:example.test", func(context.Context) error {
			called = true
			return nil
		})
		assert.False(called)
		admission, ok := errors.AsType[*store.DeliveryAdmissionError](err)
		require.True(ok, "expected delivery denial when email peer claims draft_only saved phone, got: %v", err)
		assert.Equal("draft_required", admission.Code)
		assert.Equal("chat_address_conflict", admission.Reason)
		require.Len(states, 2)
		assert.Equal(bob.VCardUID, states[1].PersonUID)
		assert.Equal(store.DeliveryDraftOnly, states[1].EffectivePolicy)
		assert.Equal("person_default", states[1].InheritanceSource)
	})

	t.Run("first direct chat with draft_only person blocks send", func(t *testing.T) {
		for _, savedOnly := range []bool{false, true} {
			name := "existing participant"
			if savedOnly {
				name = "saved phone only"
			}
			t.Run(name, func(t *testing.T) {
				assert, require := assert.New(t), require.New(t)
				ctx := t.Context()

				base := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
				f := beepertest.New(t)
				f.AddAccount(map[string]any{
					"accountID": "signal",
					"bridge":    map[string]any{"type": "signal"},
					"status":    "connected",
				})
				// Seed an initial chat so the source exists and can have account-wide send_allowed.
				f.AddChat(&beepertest.Chat{
					ID:           "!seed-dm:example.test",
					AccountID:    "signal",
					Network:      "Signal",
					Type:         "single",
					LastActivity: base,
					Participants: []map[string]any{
						{"id": "@self:example.test", "fullName": "Self Example", "isSelf": true},
						{"id": "@seed:example.test", "fullName": "Seed Example", "phoneNumber": "+12025550100"},
					},
					Msgs: []beepertest.Message{
						{ID: "m-seed-1", ChatID: "!seed-dm:example.test", AccountID: "signal", SortKey: 1, Timestamp: base, Text: "seed", SenderID: "@seed:example.test"},
					},
				})

				imp, st := newDualBackendImporter(t, f)
				opts := ImportOptions{AccountID: "signal", NoMedia: true}

				sum, err := imp.Import(ctx, opts)
				require.NoError(err)

				var bob *store.Person
				if savedOnly {
					bob, err = st.CreateStandalonePersonContext(ctx, store.PersonCreateInput{
						Name:   "Bob DraftOnly",
						Phones: []store.PersonCreateContact{{Value: "+12025550199"}},
					})
					require.NoError(err)
				} else {
					bobPID, err := st.EnsureParticipantByPhone(ctx, "+12025550199", "Bob DraftOnly", participantIdentifierType)
					require.NoError(err)
					bob, _, err = st.CreatePersonFromParticipantContext(ctx, bobPID)
					require.NoError(err)
				}

				storetest.SetDeliveryRule(t, st, store.DeliveryPolicyQuery{SourceID: sum.SourceID}, store.DeliverySendAllowed)
				storetest.SetDeliveryRule(t, st, store.DeliveryPolicyQuery{PersonUID: bob.VCardUID}, store.DeliveryDraftOnly)

				// First direct chat with Bob arrives after account-wide sending is enabled.
				later := base.Add(30 * time.Minute)
				f.AddChat(&beepertest.Chat{
					ID:           "!bob-first-dm:example.test",
					AccountID:    "signal",
					Network:      "Signal",
					Type:         "single",
					LastActivity: later,
					Participants: []map[string]any{
						{"id": "@self:example.test", "fullName": "Self Example", "isSelf": true},
						{"id": "@bob:example.test", "fullName": "Bob DraftOnly", "phoneNumber": "+12025550199"},
					},
					Msgs: []beepertest.Message{
						{ID: "m-bob-1", ChatID: "!bob-first-dm:example.test", AccountID: "signal", SortKey: 1, Timestamp: later, Text: "first dm", SenderID: "@bob:example.test"},
					},
				})

				_, err = imp.Import(ctx, opts)
				require.NoError(err)

				called := false
				states, err := st.WithChatDeliveryAdmissionContext(ctx, sum.SourceID, "!bob-first-dm:example.test", func(context.Context) error {
					called = true
					return nil
				})
				assert.False(called)
				admission, ok := errors.AsType[*store.DeliveryAdmissionError](err)
				require.True(ok, "expected delivery denial for first direct chat with draft_only person, got: %v", err)
				assert.Equal("draft_required", admission.Code)
				assert.Equal("draft_required", admission.Reason)
				require.Len(states, 1)
				assert.Equal(bob.VCardUID, states[0].PersonUID)
				assert.Equal("person_default", states[0].InheritanceSource)
				assert.Equal(store.DeliveryDraftOnly, states[0].EffectivePolicy)
			})
		}
	})

	t.Run("existing chat profile changes to another send_allowed person stops with conflict", func(t *testing.T) {
		assert, require := assert.New(t), require.New(t)
		ctx := t.Context()

		base := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
		f := beepertest.New(t)
		f.AddAccount(map[string]any{
			"accountID": "signal",
			"bridge":    map[string]any{"type": "signal"},
			"status":    "connected",
		})
		averyChat := &beepertest.Chat{
			ID:           "!avery-conflict-dm:example.test",
			AccountID:    "signal",
			Network:      "Signal",
			Type:         "single",
			LastActivity: base,
			Participants: []map[string]any{
				{"id": "@self:example.test", "fullName": "Self Example", "isSelf": true},
				{"id": "@avery:example.test", "fullName": "Avery Example", "phoneNumber": "+12025550101"},
			},
			Msgs: []beepertest.Message{
				{ID: "m-avery-1", ChatID: "!avery-conflict-dm:example.test", AccountID: "signal", SortKey: 1, Timestamp: base, Text: "hello", SenderID: "@avery:example.test"},
			},
		}
		carolChat := &beepertest.Chat{
			ID:           "!carol-dm:example.test",
			AccountID:    "signal",
			Network:      "Signal",
			Type:         "single",
			LastActivity: base,
			Participants: []map[string]any{
				{"id": "@self:example.test", "fullName": "Self Example", "isSelf": true},
				{"id": "@carol:example.test", "fullName": "Carol Example", "phoneNumber": "+12025550177"},
			},
			Msgs: []beepertest.Message{
				{ID: "m-carol-1", ChatID: "!carol-dm:example.test", AccountID: "signal", SortKey: 1, Timestamp: base, Text: "hello", SenderID: "@carol:example.test"},
			},
		}
		f.AddChat(averyChat)
		f.AddChat(carolChat)

		imp, st := newDualBackendImporter(t, f)
		opts := ImportOptions{AccountID: "signal", NoMedia: true}

		sum, err := imp.Import(ctx, opts)
		require.NoError(err)

		averyPID, err := st.EnsureParticipantByPhone(ctx, "+12025550101", "Avery Example", participantIdentifierType)
		require.NoError(err)
		_, _, err = st.CreatePersonFromParticipantContext(ctx, averyPID)
		require.NoError(err)

		carolPID, err := st.EnsureParticipantByPhone(ctx, "+12025550177", "Carol Example", participantIdentifierType)
		require.NoError(err)
		_, _, err = st.CreatePersonFromParticipantContext(ctx, carolPID)
		require.NoError(err)

		storetest.SetDeliveryRule(t, st, store.DeliveryPolicyQuery{SourceID: sum.SourceID}, store.DeliverySendAllowed)

		// Avery's contact updates their profile phone to Carol's phone number.
		later := base.Add(30 * time.Minute)
		f.Mu.Lock()
		averyChat.LastActivity = later
		averyChat.Participants = []map[string]any{
			{"id": "@self:example.test", "fullName": "Self Example", "isSelf": true},
			{"id": "@avery:example.test", "fullName": "Avery Example", "phoneNumber": "+12025550177"},
		}
		averyChat.Msgs = append(averyChat.Msgs, beepertest.Message{
			ID: "m-avery-2", ChatID: "!avery-conflict-dm:example.test", AccountID: "signal", SortKey: 2,
			Timestamp: later, Text: "claimed carol's number", SenderID: "@avery:example.test",
		})
		f.Mu.Unlock()

		_, err = imp.Import(ctx, opts)
		require.NoError(err)

		// Sending to Avery's chat must stop because its current address belongs to Carol.
		called := false
		_, err = st.WithChatDeliveryAdmissionContext(ctx, sum.SourceID, "!avery-conflict-dm:example.test", func(context.Context) error {
			called = true
			return nil
		})
		assert.False(called)
		admission, ok := errors.AsType[*store.DeliveryAdmissionError](err)
		require.True(ok, "expected delivery denial when chat address belongs to another person, got: %v", err)
		assert.Equal("draft_required", admission.Code)
		assert.Equal("chat_address_conflict", admission.Reason)

		// Carol's own legitimate chat must remain unaffected by Avery's claim.
		_, err = st.WithChatDeliveryAdmissionContext(ctx, sum.SourceID, "!carol-dm:example.test", func(context.Context) error { return nil })
		require.NoError(err)
	})
}
