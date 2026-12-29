package messagetest

import (
	"cmp"
	"database/sql"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

// The sender's label is built in Go and a recipient's label in SQL. The same
// person must look the same in both.
func TestSenderAndRecipientLabelsMatch(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("gmail", "labels@example.com")
	require.NoError(err)
	convID, err := st.EnsureConversation(t.Context(), source.ID, "labels", "Labels")
	require.NoError(err)

	want := map[string]string{}
	for i := range 48 {
		n := strconv.Itoa(i)
		var email, phone, name, seenName, envelope sql.NullString
		wantName, wantAddress, wantIdentifier := "", "", ""
		if i&1 != 0 {
			phone = sql.NullString{String: "+155500000" + strconv.Itoa(10+i), Valid: true}
			wantAddress = phone.String
		}
		if i&2 != 0 {
			email = sql.NullString{String: "person" + n + "@example.com", Valid: true}
			wantAddress = email.String
		}
		name = sql.NullString{String: "  ", Valid: true}
		if i&4 != 0 {
			name.String = " Person " + n + " "
			wantName = "Person " + n
		}
		switch i / 16 {
		case 1:
			seenName = sql.NullString{String: "Seen " + n, Valid: true}
			wantName = seenName.String
		case 2:
			envelope = sql.NullString{String: "relay" + n + "@example.com", Valid: true}
			wantAddress = envelope.String
		}
		var personID int64
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
			`INSERT INTO participants (email_address, phone_number, display_name) VALUES (?, ?, ?) RETURNING id`),
			email, phone, name).Scan(&personID))
		if i&8 != 0 {
			wantIdentifier = "user" + n
			_, err = st.DB().ExecContext(t.Context(), st.Rebind(
				`INSERT INTO participant_identifiers (participant_id, identifier_type, identifier_value) VALUES (?, 'x_user', ?)`),
				personID, wantIdentifier)
			require.NoError(err)
		}
		msgID, err := st.UpsertMessage(&store.Message{
			ConversationID: convID, SourceID: source.ID, SourceMessageID: n, MessageType: "email",
		})
		require.NoError(err)
		for _, recipientType := range []string{"from", "to", "cc", "bcc"} {
			_, err = st.DB().ExecContext(t.Context(), st.Rebind(
				`INSERT INTO message_recipients (message_id, participant_id, recipient_type, display_name, email_address, is_relayed) VALUES (?, ?, ?, ?, ?, ?)`),
				msgID, personID, recipientType, seenName, envelope, envelope.Valid)
			require.NoError(err)
		}
		want[n] = cmp.Or(wantAddress, wantName, wantIdentifier)
		if wantName != "" && wantAddress != "" {
			want[n] = wantName + " <" + wantAddress + ">"
		}
	}

	messages, _, err := st.ListMessages(0, 100)
	require.NoError(err)
	require.Len(messages, len(want))
	for _, listed := range messages {
		detail, err := st.GetMessage(listed.ID)
		require.NoError(err)
		label := want[listed.SourceMessageID]
		for _, message := range []*store.APIMessage{&listed, detail} {
			assert.Equal(label, message.From, "message %s", listed.SourceMessageID)
			var recipients []string
			if label != "" {
				recipients = []string{label}
			}
			assert.Equal(recipients, message.To, "message %s", listed.SourceMessageID)
			assert.Equal(recipients, message.Cc, "message %s", listed.SourceMessageID)
			assert.Equal(recipients, message.Bcc, "message %s", listed.SourceMessageID)
		}
	}
}
