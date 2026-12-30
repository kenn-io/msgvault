package beeper

import (
	"encoding/json/v2"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/beeper/bridge"
	"go.kenn.io/msgvault/internal/beeper/desktop"
	"go.kenn.io/msgvault/internal/beeper/wire"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/beepertest"
)

func TestRosterVerificationRejectsChangedSnapshot(t *testing.T) {
	t.Run("addition changes again", func(t *testing.T) {
		assert, require := assert.New(t), require.New(t)
		f := beepertest.New(t)
		chat := budgetTestChat("!verify-addition:example.test", 2, time.Now())
		f.AddChat(chat)
		imp, st := newHandlerTestImporter(t, f)
		t.Cleanup(func() { require.NoError(st.Close()) })
		sourceID := newBeeperTestSource(t, st, "signal")
		work := &rosterWork{}
		detail, err := imp.client.GetChat(t.Context(), chat.ID)
		require.NoError(err)
		_, complete, _, err := imp.ensureConversation(t.Context(), 0, sourceID, detail, ImportOptions{AccountID: "signal", rosterState: work}, &ImportSummary{})
		require.NoError(err)
		require.True(complete)
		f.Mu.Lock()
		chat.Participants = append(chat.Participants, map[string]any{"id": "@signal_joined:example.test"})
		f.Mu.Unlock()
		detail, err = imp.client.GetChat(t.Context(), chat.ID)
		require.NoError(err)
		f.Mu.Lock()
		chat.Participants = append(chat.Participants, map[string]any{"id": "@signal_later:example.test"})
		f.Mu.Unlock()
		_, complete, _, err = imp.ensureConversation(t.Context(), 0, sourceID, detail, ImportOptions{AccountID: "signal", rosterState: work}, &ImportSummary{})
		require.NoError(err)
		assert.False(complete)
		assert.False(work.Verified)
		assert.Len(rosterMembers(t, st, sourceID, chat.ID), 3)
		receipts, err := st.BeeperRosterReceiptsContext(t.Context(), sourceID, rosterProvider(chat.ID))
		require.NoError(err)
		assert.Len(receipts, 3)
		pending, err := st.ListUnresolvedConversationIDs(t.Context(), sourceID)
		require.NoError(err)
		assert.Contains(pending, chat.ID)
	})
	for _, tc := range []struct {
		name   string
		change func(*beepertest.Chat)
	}{
		{"member", func(c *beepertest.Chat) { c.Participants[1]["id"] = "@changed:example.test" }},
		{"role", func(c *beepertest.Chat) { c.Participants[1]["isAdmin"] = true }},
		{"identity", func(c *beepertest.Chat) { c.Participants[1]["providerID"] = "changed-native-id" }},
		{"failed read", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			f := beepertest.New(t)
			chat := budgetTestChat("!verify:example.test", 2, time.Now())
			chat.Participants = append(chat.Participants, map[string]any{"id": "@signal_departed:example.test"})
			f.AddChat(chat)
			imp, st := newHandlerTestImporter(t, f)
			t.Cleanup(func() { require.NoError(st.Close()) })
			sourceID := newBeeperTestSource(t, st, "signal")
			work := &rosterWork{}
			detail, err := imp.client.GetChat(t.Context(), chat.ID)
			require.NoError(err)
			_, complete, _, err := imp.ensureConversation(t.Context(), 0, sourceID, detail, ImportOptions{AccountID: "signal", rosterState: work}, &ImportSummary{})
			require.NoError(err)
			require.True(complete)
			before := rosterMembers(t, st, sourceID, chat.ID)
			// The departure needs a removal, which a changed second read must block.
			f.Mu.Lock()
			chat.Participants = chat.Participants[:2]
			f.Mu.Unlock()
			detail, err = imp.client.GetChat(t.Context(), chat.ID)
			require.NoError(err)
			if tc.change == nil {
				f.SetChatGetFailure(chat.ID, true)
			} else {
				f.Mu.Lock()
				tc.change(chat)
				f.Mu.Unlock()
			}
			sum := &ImportSummary{}
			_, complete, _, err = imp.ensureConversation(t.Context(), 0, sourceID, detail, ImportOptions{AccountID: "signal", rosterState: work}, sum)
			require.NoError(err)
			assert.False(complete)
			assert.Zero(sum.FetchErrors)
			assert.Equal(before, rosterMembers(t, st, sourceID, chat.ID), "the departed member stays until a read confirms the roster")
			assert.False(work.Verified)
			unresolved, err := st.ListUnresolvedConversationIDs(t.Context(), sourceID)
			require.NoError(err)
			assert.Contains(unresolved, chat.ID)
		})
	}
}

func TestTruncatedChangedListingDefersRoster(t *testing.T) {
	for _, tc := range []struct {
		name             string
		hidden, verified bool
		phase            string
		next             int
	}{
		{"visible", false, false, "members", 0},
		{"hidden", true, true, "matching", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			f := beepertest.New(t)
			chat := budgetTestChat("!changed-listing:example.test", 2, time.Now())
			chat.Participants = append(chat.Participants, map[string]any{"id": "@signal_hidden_old:example.test"})
			chat.ParticipantsTruncated = true
			f.AddChat(chat)
			imp, st := newHandlerTestImporter(t, f)
			t.Cleanup(func() { require.NoError(st.Close()) })
			sum, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal", NoMedia: true})
			require.NoError(err)
			state := latestBeeperState(t, imp).Chats[chat.ID]
			require.True(state.RosterWork.Verified)
			state.RosterWork.Phase = "matching"
			state.RosterWork.Next = 1
			f.Mu.Lock()
			if tc.hidden {
				chat.Participants[2] = map[string]any{"id": "@signal_hidden_new:example.test"}
			} else {
				chat.Participants[0]["fullName"] = "Changed"
			}
			f.Mu.Unlock()
			listing, err := imp.client.SearchChats(t.Context(), desktop.SearchChatsParams{AccountID: "signal"})
			require.NoError(err)
			require.Len(listing.Items, 1)
			_, complete, _, err := imp.ensureConversation(t.Context(), 0, sum.SourceID, &listing.Items[0], ImportOptions{AccountID: "signal", skipRoster: true, rosterState: state.RosterWork, routeAccount: &wire.Account{AccountID: "signal", Bridge: &wire.AccountBridge{Type: "signal"}, Status: "connected"}}, &ImportSummary{})
			require.NoError(err)
			assert.False(complete)
			unresolved, err := st.ListUnresolvedConversationIDs(t.Context(), sum.SourceID)
			require.NoError(err)
			assert.Contains(unresolved, chat.ID)
			assert.Equal(tc.verified, state.RosterWork.Verified)
			assert.Equal(tc.phase, state.RosterWork.Phase)
			assert.Equal(tc.next, state.RosterWork.Next)
			var convID int64
			require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT id FROM conversations WHERE source_id = ? AND source_conversation_id = ?`), sum.SourceID, chat.ID).Scan(&convID))
			metadata, err := st.GetConversationMetadataContext(t.Context(), convID)
			require.NoError(err)
			var value struct {
				Route struct {
					MembershipComplete bool `json:"membership_complete"`
				} `json:"messaging_route"`
			}
			require.NoError(json.Unmarshal([]byte(metadata.String), &value))
			assert.False(value.Route.MembershipComplete)
		})
	}
}

func TestImportVerifiesSmallRosterBeforeReplacement(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	f := beepertest.New(t)
	chat := budgetTestChat("!small-roster:example.test", 2, time.Now().Add(-time.Hour))
	f.AddChat(chat)
	imp, st := newHandlerTestImporter(t, f)
	t.Cleanup(func() { require.NoError(st.Close()) })
	detailRequests := func() int {
		f.Mu.Lock()
		defer f.Mu.Unlock()
		n := 0
		for _, req := range f.Reqs {
			if strings.HasPrefix(req, "/v1/chats/"+chat.ID+"?") {
				n++
			}
		}
		f.Reqs = nil
		return n
	}
	sum, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)
	assert.Equal(1, detailRequests(), "the first import verifies the roster")
	assert.Len(rosterMembers(t, st, sum.SourceID, chat.ID), 2)
	f.Mu.Lock()
	chat.Participants[1]["fullName"] = "Ann Renamed"
	chat.LastActivity = time.Now()
	chat.Msgs = append(chat.Msgs, beepertest.Message{ID: "renamed", SortKey: 99, Timestamp: chat.LastActivity, Text: "new", SenderID: "@signal_ann:beeper.local"})
	f.Mu.Unlock()
	_, err = imp.Import(t.Context(), ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)
	assert.Equal(1, detailRequests(), "a rename is verified before replacement")
	f.Mu.Lock()
	chat.Participants = append(chat.Participants, map[string]any{"id": "@signal_joined:example.test", "fullName": "Joined"})
	chat.LastActivity = time.Now()
	chat.Msgs = append(chat.Msgs, beepertest.Message{ID: "joined", SortKey: 100, Timestamp: chat.LastActivity, Text: "joined", SenderID: "@signal_ann:beeper.local"})
	f.Mu.Unlock()
	detailRequests()
	sum, err = imp.Import(t.Context(), ImportOptions{AccountID: "signal", NoMedia: true, ShouldStop: func() bool {
		var members int
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM conversation_participants WHERE conversation_id = (SELECT id FROM conversations WHERE source_id = ? AND source_conversation_id = ?)`), sum.SourceID, chat.ID).Scan(&members))
		return members >= 3
	}})
	require.NoError(err)
	require.True(sum.Stopped)
	assert.Zero(detailRequests(), "a yield after the final member commit must not start verification")
}

func TestRosterSignatureIgnoresOrder(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	ch := &wire.Chat{ID: "room", AccountID: "account", Type: "group", Network: "signal", Participants: wire.ChatParticipants{Total: 2, Items: []wire.Participant{{ID: "a", IsAdmin: false}, {ID: "b", IsAdmin: true}}}}
	signature, err := rosterSignature(ch, "account")
	require.NoError(err)
	ch.Participants.Items[0], ch.Participants.Items[1] = ch.Participants.Items[1], ch.Participants.Items[0]
	reordered, err := rosterSignature(ch, "account")
	require.NoError(err)
	assert.Equal(signature, reordered)
	ch.Network = "other"
	changed, err := rosterSignature(ch, "account")
	require.NoError(err)
	assert.NotEqual(signature, changed)
}

func TestRosterResumeUsesMergedParticipant(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	f := beepertest.New(t)
	chat := budgetTestChat("!merged-roster:example.test", 2, time.Now())
	chat.Participants[1]["phoneNumber"] = "+12025550123"
	f.AddChat(chat)
	imp, st := newHandlerTestImporter(t, f)
	t.Cleanup(func() { require.NoError(st.Close()) })
	sourceID := newBeeperTestSource(t, st, "signal")
	detail, err := imp.client.GetChat(t.Context(), chat.ID)
	require.NoError(err)
	imp.res.accountID = "signal"
	first := &detail.Participants.Items[0].User
	old, err := imp.res.resolveUser(t.Context(), first)
	require.NoError(err)
	other := &detail.Participants.Items[1].User
	require.NoError(st.SetParticipantIdentifierContext(t.Context(), old, participantIdentifierType, imp.res.identifierForUser(other.ID)))
	signature, err := rosterSignature(detail, "signal")
	require.NoError(err)
	work := &rosterWork{Signature: signature, Phase: "members"}
	imp = NewImporter(st, imp.client)
	_, _, _, err = imp.ensureConversation(t.Context(), 0, sourceID, detail, ImportOptions{AccountID: "signal", rosterState: work}, &ImportSummary{}) //nolint:dogsled // Only the error matters here.
	require.NoError(err)
	winner := participantForBeeperUser(t, st, other.ID)
	assert.NotEqual(old, winner, "resolving the second member merges the first binding")
	assert.Contains(rosterMembers(t, st, sourceID, chat.ID), winner)
	assert.NotContains(rosterMembers(t, st, sourceID, chat.ID), old)
}

func TestRosterResumeResolvesRicherIdentityAndName(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	f := beepertest.New(t)
	chat := budgetTestChat("!roster-rich:example.test", 2, time.Now().Add(-48*time.Hour))
	chat.Participants[1]["fullName"] = ""
	f.AddChat(chat)
	imp, st := newHandlerTestImporter(t, f)
	t.Cleanup(func() { require.NoError(st.Close()) })
	sum, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)
	work := &rosterWork{}
	saved := func() (name, email string) {
		id := participantForBeeperUser(t, st, "@signal_ann:beeper.local")
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COALESCE(display_name, ''), COALESCE(email_address, '') FROM participants WHERE id = ?`), id).Scan(&name, &email))
		return name, email
	}
	for _, update := range []struct{ key, value string }{
		{"fullName", "Updated Name"},
		{"email", "updated@example.test"},
		{"phoneNumber", "+12025550123"},
	} {
		f.Mu.Lock()
		chat.Participants[1][update.key] = update.value
		f.Mu.Unlock()
		detail, err := imp.client.GetChat(t.Context(), chat.ID)
		require.NoError(err)
		imp = NewImporter(st, imp.client)
		_, complete, _, err := imp.ensureConversation(t.Context(), 0, sum.SourceID, detail, ImportOptions{AccountID: "signal", rosterState: work}, &ImportSummary{})
		require.NoError(err)
		require.True(complete)
		name, email := saved()
		switch update.key {
		case "fullName":
			assert.Equal("Updated Name", name, "the name refresh is saved before any richer identity arrives")
		case "email":
			assert.Equal("updated@example.test", email, "the email refresh rebinds the user to its email participant")
			assert.Equal("Updated Name", name)
		}
	}
	id := participantForBeeperUser(t, st, "@signal_ann:beeper.local")
	var name, phone string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COALESCE(display_name, ''), COALESCE(phone_number, '') FROM participants WHERE id = ?`), id).Scan(&name, &phone))
	assert.Equal("Updated Name", name)
	assert.Equal("+12025550123", phone)
	assert.Contains(rosterMembers(t, st, sum.SourceID, chat.ID), id)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE participants SET display_name = NULL WHERE id = ?`), id)
	require.NoError(err)
	imp = NewImporter(st, imp.client)
	_, err = imp.Import(t.Context(), ImportOptions{AccountID: "signal", NoMedia: true, Full: true})
	require.NoError(err)
	name, _ = saved()
	assert.Equal("Updated Name", name)
}

func TestReboundMemberRematchesSettledRoster(t *testing.T) {
	t.Parallel()
	assert, require := assert.New(t), require.New(t)
	f := beepertest.New(t)
	base := time.Now().Add(-48 * time.Hour)
	// The phone chat is listed first, so each import rebinds ann before the
	// username chat is visited.
	phoneChat := budgetTestChat("!rebind-phone:example.test", 1, base)
	phoneChat.Participants[1]["phoneNumber"] = "+12025550123"
	usernameChat := budgetTestChat("!rebind-username:example.test", 1, base)
	usernameChat.Participants[1]["username"] = "annhandle"
	f.AddChat(phoneChat)
	f.AddChat(usernameChat)
	imp, st := newHandlerTestImporter(t, f)
	t.Cleanup(func() { require.NoError(st.Close()) })
	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)
	previous := participantForBeeperUser(t, st, "@signal_ann:beeper.local")
	require.Equal("annhandle", observationValues(t, st, previous)[store.ContactAddressUsername])

	f.Mu.Lock()
	phoneChat.Participants[1]["phoneNumber"] = "+12025550199"
	f.Mu.Unlock()
	for _, chat := range []*beepertest.Chat{phoneChat, usernameChat} {
		f.AppendMsg(chat.ID, beepertest.Message{
			ID: chat.ID + "-new", SortKey: 1, Timestamp: time.Now(), Text: "new", SenderID: "@signal_ann:beeper.local",
		})
	}
	_, err = imp.Import(t.Context(), ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	current := participantForBeeperUser(t, st, "@signal_ann:beeper.local")
	require.NotEqual(previous, current, "the changed phone rebinds ann")
	assert.Equal("annhandle", observationValues(t, st, current)[store.ContactAddressUsername],
		"the username chat must record ann's username for the new participant")
}

func TestMessageTurnRecordsAuthoritativeMemberCount(t *testing.T) {
	for _, tc := range []struct {
		name             string
		initial, current int
	}{
		{"increase", 2, 3}, {"decrease", 3, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			f := beepertest.New(t)
			chat := budgetTestChat("!member-count:example.test", 1, time.Now().Add(-time.Hour))
			if tc.initial == 3 {
				chat.Participants = append(chat.Participants, map[string]any{"id": "@signal_new:beeper.local"})
			}
			f.AddChat(chat)
			imp, st := newHandlerTestImporter(t, f)
			t.Cleanup(func() { require.NoError(st.Close()) })
			sum, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal", NoMedia: true})
			require.NoError(err)
			members := rosterMembers(t, st, sum.SourceID, chat.ID)
			run, err := st.GetLastSuccessfulSync(sum.SourceID)
			require.NoError(err)
			state, err := LoadSyncState(run.CursorAfter.String)
			require.NoError(err)
			state.Chats[chat.ID].RosterWork.MemberFirst = false
			cursor, err := state.Marshal()
			require.NoError(err)
			_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE sync_runs SET cursor_after = ? WHERE id = ?`), cursor, run.ID)
			require.NoError(err)
			f.Mu.Lock()
			if tc.current == 3 {
				chat.Participants = append(chat.Participants, map[string]any{"id": "@signal_new:beeper.local"})
			} else {
				chat.Participants = chat.Participants[:2]
			}
			f.Mu.Unlock()
			f.AppendMsg(chat.ID, beepertest.Message{ID: "new-count-message", SortKey: 100, Timestamp: time.Now(), Text: "new", SenderID: "@signal_ann:beeper.local"})
			f.ResetRequests()
			imp = NewImporter(st, imp.client)
			_, err = imp.Import(t.Context(), ImportOptions{AccountID: "signal", NoMedia: true, Scheduled: true})
			require.NoError(err)
			for _, request := range f.Requests() {
				require.NotContains(request, "/v1/chats/"+chat.ID+"?", "message turn must defer detail")
			}
			var messageID int64
			require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT id FROM messages WHERE source_id = ? AND source_message_id = ?`), sum.SourceID, "new-count-message").Scan(&messageID))
			membership, err := st.AttachmentConversationMembershipContext(t.Context(), messageID)
			require.NoError(err)
			require.False(membership.RosterArchived)
			assert.Equal(tc.current, membership.Conversation.ParticipantCount)
			assert.ElementsMatch(members, rosterMembers(t, st, sum.SourceID, chat.ID), "membership replacement waits for a roster turn")
		})
	}
}

// Receipts saved before member resolution linked contact observations to their
// room still match an unchanged roster. The inputs revision makes a normal sync
// resolve such a room's members once more, so a Full room supports them again.
func TestRosterReplaysOnceForReceiptsSavedBeforeRoomLinks(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	f := beepertest.New(t)
	chat := budgetTestChat("!upgrade-links:example.test", 2, time.Now())
	chat.Participants = append(chat.Participants, map[string]any{
		"id": "@signal_linked:example.test", "fullName": "Synthetic Linked", "phoneNumber": "+12025550190",
	})
	f.AddChat(chat)
	imp, st := newHandlerTestImporter(t, f)
	t.Cleanup(func() { require.NoError(st.Close()) })
	opts := ImportOptions{AccountID: "signal", NoMedia: true}
	sum, err := imp.Import(t.Context(), opts)
	require.NoError(err)
	require.NoError(st.SetConversationPolicyOverride(t.Context(), sum.SourceID, chat.ID, conversationpolicy.Full))
	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)

	roomLinks := func() int {
		var count int
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*)
			FROM participant_contact_observation_conversations edge
			JOIN participant_contact_observations o ON o.id = edge.observation_id
			JOIN conversations c ON c.id = edge.conversation_id
			WHERE c.source_conversation_id = ? AND o.address_kind = 'phone'`), chat.ID).Scan(&count))
		return count
	}
	require.Equal(1, roomLinks(), "the Full room supports its member's number")

	// An archive from before room links: the same receipts without the
	// revision, and observations that name no room.
	_, err = st.DB().ExecContext(t.Context(), `DELETE FROM participant_contact_observation_conversations`)
	require.NoError(err)
	detail, err := imp.client.GetChat(t.Context(), chat.ID)
	require.NoError(err)
	items := detail.Participants.Items
	bridgePrefix := ""
	if !detail.Participants.HasMore {
		bridgePrefix = bridge.ParticipantPrefix(items)
	}
	provider := rosterProvider(chat.ID)
	receipts, err := st.BeeperRosterReceiptsContext(t.Context(), sum.SourceID, provider)
	require.NoError(err)
	for i, key := range imp.rosterKeys(items) {
		receipt, ok := receipts[key]
		require.True(ok)
		owner, err := strconv.ParseInt(receipt.Name, 10, 64)
		require.NoError(err)
		inputs, err := rosterMemberInputs(&items[i], detail, "signal", bridgePrefix, false)
		require.NoError(err)
		inputs = strings.TrimSuffix(inputs, rosterInputsRevision)
		_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE source_import_items SET checksum = ?
			WHERE source_id = ? AND provider = ? AND provider_id = ?`),
			store.BeeperRosterReceiptChecksum(inputs, owner), sum.SourceID, provider, key)
		require.NoError(err)
	}
	require.Zero(roomLinks())

	_, err = NewImporter(st, imp.client).Import(t.Context(), opts)
	require.NoError(err)
	assert.Equal(1, roomLinks(), "a normal sync links the member's number to the room again")
}
