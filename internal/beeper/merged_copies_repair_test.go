package beeper

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/beeper/wire"
	"go.kenn.io/msgvault/internal/testutil/beepertest"
)

func TestMergedCopiesRepairImportedFixture(t *testing.T) {
	f := beepertest.New(t)
	f.AddChat(&beepertest.Chat{
		ID: "!container:example.test", AccountID: "beeper", MemberAccountIDs: []string{"signal"},
		Merge:   &wire.ChatMerge{ChatIDs: []string{"!member:example.test"}, DefaultChatID: "!member:example.test"},
		Network: "Beeper", Title: "Example", Type: "single", LastActivity: time.Now(),
		Participants: []map[string]any{{"id": "@peer:example.test", "fullName": "Peer"}},
		Msgs:         []beepertest.Message{{ID: "101", ChatID: "!member:example.test", AccountID: "signal", SortKey: 101, Timestamp: time.Now().UTC().Truncate(time.Second), Text: "Synthetic message", SenderID: "@peer:example.test", SenderName: "Peer"}},
	})
	imp, st, closeServer := newTestImporter(t, f)
	defer closeServer()
	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(t, err)
	_, err = imp.Import(t.Context(), ImportOptions{AccountID: "beeper", NoMedia: true})
	require.NoError(t, err)
	// Before the account filter, both scopes passed the same decoded payload
	// to persistMessage; sender resolution used the selected account's scoped
	// Beeper identifier.
	var ownerID, sourceID, convID int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT m.id FROM messages m JOIN sources s ON s.id=m.source_id WHERE s.identifier='signal' AND m.source_message_id='101'`).Scan(&ownerID))
	raws, err := st.GetMessageRawsContext(t.Context(), []int64{ownerID})
	require.NoError(t, err)
	var message wire.Message
	require.NoError(t, json.Unmarshal(raws[ownerID], &message))
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT s.id,c.id FROM sources s JOIN conversations c ON c.source_id=s.id WHERE s.identifier='beeper' AND c.source_conversation_id='!container:example.test'`).Scan(&sourceID, &convID))
	imp.res = newParticipantResolver(st, "beeper")
	require.NoError(t, imp.persistMessage(t.Context(), &chatScope{sourceID: sourceID, convID: convID, chatID: "!container:example.test", cs: &ChatState{}, opts: ImportOptions{AccountID: "beeper", NoMedia: true}}, &message, map[string]int64{}, &ImportSummary{}))
	report, err := st.PreviewBeeperMergedCopies(t.Context())
	require.NoError(t, err)
	require.Len(t, report.Hide, 1)
	_, _, err = st.ApplyBeeperMergedCopies(t.Context())
	require.NoError(t, err)
}
