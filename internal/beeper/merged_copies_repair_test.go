package beeper

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/beeperidentity"
)

func TestMergedCopiesRepairImportedFixture(t *testing.T) {
	f := newFakeBeeper(t)
	f.addChat(&fakeChat{
		ID: "!container:example.test", AccountID: "beeper", MemberAccountIDs: []string{"signal"},
		Merge:   &ChatMerge{ChatIDs: []string{"!member:example.test"}, DefaultChatID: "!member:example.test"},
		Network: "Beeper", Title: "Example", Type: "single", LastActivity: time.Now(),
		Participants: []map[string]any{{"id": "@peer:example.test", "fullName": "Peer"}},
		Msgs:         []fakeMsg{{ID: "101", ChatID: "!member:example.test", AccountID: "signal", SortKey: 101, Timestamp: time.Now().UTC().Truncate(time.Second), Text: "Synthetic message", SenderID: "@peer:example.test", SenderName: "Peer"}},
	})
	imp, st, closeServer := newTestImporter(t, f)
	defer closeServer()
	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(t, err)
	_, err = imp.Import(t.Context(), ImportOptions{AccountID: "beeper", NoMedia: true})
	require.NoError(t, err)
	sender, err := st.EnsureParticipantByIdentifierContext(t.Context(), "beeper", beeperidentity.Fallback("beeper", "@peer:example.test"), "Peer")
	require.NoError(t, err)
	exec := func(q string, args ...any) {
		t.Helper()
		_, err := st.DB().ExecContext(t.Context(), st.Rebind(q), args...)
		require.NoError(t, err)
	}
	exec(`INSERT INTO messages (source_id,conversation_id,source_message_id,message_type,sent_at,sender_id)
 SELECT s.id,c.id,m.source_message_id,m.message_type,m.sent_at,? FROM messages m JOIN sources own ON own.id=m.source_id
 JOIN sources s ON s.identifier='beeper' AND s.source_type='beeper' JOIN conversations c ON c.source_id=s.id AND c.source_conversation_id='!container:example.test'
 WHERE own.identifier='signal' AND m.source_message_id='101'`, sender)
	exec(`INSERT INTO message_raw (message_id,raw_data,raw_format,compression) SELECT copy.id,r.raw_data,r.raw_format,r.compression FROM messages copy JOIN sources cs ON cs.id=copy.source_id AND cs.identifier='beeper' JOIN messages original ON original.source_message_id=copy.source_message_id AND original.id<>copy.id JOIN message_raw r ON r.message_id=original.id WHERE copy.source_message_id='101'`)
	exec(`INSERT INTO message_bodies (message_id,body_text,body_html) SELECT copy.id,b.body_text,b.body_html FROM messages copy JOIN sources cs ON cs.id=copy.source_id AND cs.identifier='beeper' JOIN messages original ON original.source_message_id=copy.source_message_id AND original.id<>copy.id JOIN message_bodies b ON b.message_id=original.id WHERE copy.source_message_id='101'`)
	report, err := st.PreviewBeeperMergedCopies(t.Context())
	require.NoError(t, err)
	require.Len(t, report.Hide, 1)
	_, n, err := st.ApplyBeeperMergedCopies(t.Context())
	require.NoError(t, err)
	require.Equal(t, 1, n)
}
