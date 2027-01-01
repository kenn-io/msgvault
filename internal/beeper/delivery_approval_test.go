package beeper

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
