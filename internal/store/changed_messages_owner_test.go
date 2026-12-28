package store_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestChangedMessagesNeedEvidenceForOwnerSentMail(t *testing.T) {
	st := testutil.NewTestStore(t)
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := st.DB().ExecContext(t.Context(), st.Rebind(query), args...)
		require.NoError(t, err)
	}
	want := map[string]bool{}
	add := func(sourceType, key, messageType string, label *store.LabelInfo, metadata string, sentByOwner bool) {
		t.Helper()
		source, err := st.GetOrCreateSource(sourceType, "me@example.com")
		require.NoError(t, err)
		conversation, err := st.EnsureConversation(t.Context(), source.ID, key, "")
		require.NoError(t, err)
		id, err := st.UpsertMessage(&store.Message{SourceID: source.ID, ConversationID: conversation, SourceMessageID: key, MessageType: messageType})
		require.NoError(t, err)
		exec(`UPDATE messages SET is_from_me = TRUE WHERE id = ?`, id)
		if metadata != "" {
			exec(`UPDATE messages SET metadata = ? WHERE id = ?`, metadata, id)
		}
		if label != nil {
			labels, err := st.EnsureLabelsBatch(t.Context(), source.ID, map[string]store.LabelInfo{label.Name: *label})
			require.NoError(t, err)
			require.NoError(t, st.AddMessageLabels(t.Context(), id, []int64{labels[label.Name]}))
		}
		want[key] = sentByOwner
	}
	sent := &store.LabelInfo{Name: "SENT", Type: "system", SystemRole: store.LabelSystemRoleSent}
	drafts := &store.LabelInfo{Name: "Drafts", Type: "system", SystemRole: store.LabelSystemRoleDrafts}
	inbox := &store.LabelInfo{Name: "INBOX", Type: "system"}
	add("gmail", "gmail-sent", "email", sent, "", true)
	add("gmail", "gmail-inbox", "email", inbox, "", false)
	add("msmail", "outlook-sent", "email", sent, "", true)
	add("msmail", "outlook-draft", "email", drafts, "", true)
	add("msmail", "outlook-inbox", "email", inbox, "", false)
	add("imap", "imap-sent", "email", sent, "", true)
	add("imap", "imap-moved", "email", inbox, `{"imap_content_origin":"sent"}`, true)
	add("mbox", "import", "email", nil, "", true)
	add("gmail", "eml-0011", "email", nil, "", true)
	add("teams", "chat", "teams", nil, "", true)

	settleFeedClock(t, st) // rows of the current instant are not listed yet
	page, err := st.ListChangedMessages(t.Context(), store.ChangedMessagesCursor{}, 100)
	require.NoError(t, err)
	got := map[string]bool{}
	for _, message := range page.Messages {
		got[message.SourceMessageID] = message.SentByOwner
	}
	assert.Equal(t, want, got)
}
