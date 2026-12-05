package beeper

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/beeperidentity"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
)

// servedPolicyRoom serves one Beeper group so ensureConversation can verify
// its roster. Synthetic members pad the room to size.
func servedPolicyRoom(t *testing.T, accountID, chatID string, size int, members ...map[string]any) (*Importer, *store.Store, int64, *Chat) {
	t.Helper()
	for i := len(members); i < size; i++ {
		members = append(members, map[string]any{"id": fmt.Sprintf("@member%d:beeper.local", i), "fullName": fmt.Sprintf("Member %d", i)})
	}
	f := newFakeBeeper(t)
	f.addChat(&fakeChat{ID: chatID, AccountID: accountID, Network: "Signal", Title: "Room", Type: "group", Participants: members})
	imp, st, closeServer := newTestImporter(t, f)
	t.Cleanup(closeServer)
	sourceID := newBeeperTestSource(t, st, accountID)
	chat, err := imp.client.GetChat(t.Context(), chatID)
	require.NoError(t, err)
	return imp, st, sourceID, chat
}

func TestBeeperColdPolicyKeepsEstablishedIdentityAndSelfActivity(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	imp, s, sourceID, chat := servedPolicyRoom(t, "account", "cold", 1,
		map[string]any{"id": "synthetic-self", "phoneNumber": "+12025550124", "isSelf": true})
	imp.res.accountID = "account"
	existing, err := imp.res.resolveUser(t.Context(), &chat.Participants.Items[0].User)
	requirements.NoError(err)
	_, err = s.EnsureConversation(t.Context(), sourceID, chat.ID, "Cold")
	requirements.NoError(err)
	requirements.NoError(s.SetConversationPolicyOverride(t.Context(), sourceID, chat.ID, conversationpolicy.Cold))
	room, _, _, err := imp.ensureConversation(t.Context(), 0, sourceID, chat, ImportOptions{AccountID: "account"}, &ImportSummary{})
	requirements.NoError(err)
	pid, _, err := s.ParticipantByIdentifier("beeper", beeperidentity.Fallback("account", "synthetic-self"))
	requirements.NoError(err)
	assertions.Equal(existing, pid)
	now := time.Now().UTC().Truncate(time.Second)
	_, err = s.UpsertMessage(&store.Message{SourceID: sourceID, ConversationID: room, SourceMessageID: "own", MessageType: "beeper", SenderID: sql.NullInt64{Int64: pid, Valid: true}, IsFromMe: true, SentAt: sql.NullTime{Time: now, Valid: true}})
	requirements.NoError(err)
	activity, err := s.ConversationLastActivityContext(t.Context(), room, now)
	requirements.NoError(err)
	assertions.Equal(now, activity)
}

func TestBeeperIdleSyncSkipsExclusivePolicyFence(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	members := []map[string]any{
		{"id": "@self:example.test", "fullName": "Self", "isSelf": true},
	}
	for i := range 21 {
		members = append(members, map[string]any{"id": fmt.Sprintf("@peer%02d:example.test", i), "fullName": fmt.Sprintf("Peer %02d", i)})
	}
	f := newFakeBeeper(t)
	chat := &fakeChat{
		ID:           "!idle-cold:example.test",
		AccountID:    "signal",
		Network:      "Signal",
		Title:        "Idle Cold",
		Type:         "group",
		LastActivity: time.Now().UTC().Add(-time.Hour),
		Participants: members,
		Msgs: []fakeMsg{{
			ID:         "msg-1",
			SortKey:    100,
			Timestamp:  time.Now().UTC().Add(-time.Hour),
			Text:       "quiet message",
			SenderID:   "@peer00:example.test",
			SenderName: "Peer 00",
		}},
	}
	f.addChat(chat)
	// The connected account lets the import record a usable self proof, so
	// the second sync renews proof that actually feeds room activity.
	imp, st, closeServer := coldPolicyImporter(t, f)
	t.Cleanup(closeServer)

	sum, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal", NoMedia: true})
	requirements.NoError(err)
	requirements.Zero(sum.Errors)
	var raw string
	requirements.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT CAST(metadata AS TEXT) FROM conversations WHERE source_conversation_id=?`), chat.ID).Scan(&raw))
	var metadata struct {
		Route store.MessagingRouteEvidence `json:"messaging_route"`
	}
	requirements.NoError(json.Unmarshal([]byte(raw), &metadata))
	requirements.Empty(metadata.Route.Failure, "the first import must record a usable self proof")
	requirements.NotEmpty(metadata.Route.SelfParticipantIDs, "the first import must record a usable self proof")

	// Hold the shared policy fence during a second idle sync where Beeper
	// refreshes route evidence with a newer ObservedAt timestamp on the same
	// verified roster. RefreshConversationPolicyIfNeeded must skip the exclusive fence.
	var release func()
	if st.IsPostgreSQL() {
		tx, txErr := st.DB().BeginTx(t.Context(), nil)
		requirements.NoError(txErr)
		requirements.NoError(st.LockPostgresConversationPolicyTx(t.Context(), tx, store.ConversationPolicyShared))
		release = func() { _ = tx.Rollback() }
	} else {
		var fenceErr error
		release, fenceErr = st.AcquireSQLiteConversationPolicyFence(t.Context(), store.ConversationPolicyShared)
		requirements.NoError(fenceErr)
	}
	defer release()

	idleCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	sum, err = imp.Import(idleCtx, ImportOptions{AccountID: "signal", NoMedia: true})
	cancel()
	requirements.NoError(err, "idle Beeper sync with newer ObservedAt must not block on the exclusive policy fence")
	assertions.Zero(sum.Errors)
}
