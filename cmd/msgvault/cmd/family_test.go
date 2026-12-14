package cmd

import (
	"bytes"
	"database/sql"
	"encoding/json/v2"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func persistRelatedMail(t *testing.T, st *store.Store, sourceID, conv int64, key, messageID, headers string) int64 {
	t.Helper()
	id, err := st.PersistMessageContext(t.Context(), &store.MessagePersistData{
		Message: &store.Message{
			SourceID: sourceID, ConversationID: conv, SourceMessageID: key, MessageType: "email",
			RFC822MessageID: sql.NullString{String: messageID, Valid: true}, Subject: sql.NullString{String: "Quote", Valid: true},
		},
		RawMIME: []byte("Message-ID: <" + messageID + ">\r\n" + headers + "\r\n"),
	})
	require.NoError(t, err)
	return id
}

func TestFamilyShowListsCopiesAndReplies(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewSQLiteTestStore(t)
	work, err := st.GetOrCreateSource("imap", "work@example.test")
	require.NoError(err)
	home, err := st.GetOrCreateSource("imap", "home@example.test")
	require.NoError(err)
	workConv, err := st.EnsureConversation(t.Context(), work.ID, "thread", "Quote")
	require.NoError(err)
	homeConv, err := st.EnsureConversation(t.Context(), home.ID, "thread", "Quote")
	require.NoError(err)
	id := persistRelatedMail(t, st, work.ID, workConv, "m1", "quote@example.test", "")
	copyID := persistRelatedMail(t, st, home.ID, homeConv, "m2", "quote@example.test", "")
	replyID := persistRelatedMail(t, st, home.ID, homeConv, "m3", "reply@example.test", "In-Reply-To: <quote@example.test>\r\n")

	run := func(args ...string) (string, string) {
		cmd, out, _ := emlArchiveCommand(t, st, nil)
		related := newFamilyCmd()
		related.SetContext(cmd.Context())
		stderr := &bytes.Buffer{}
		related.SetOut(out)
		related.SetErr(stderr)
		related.SetArgs(append([]string{"show"}, args...))
		require.NoError(related.Execute())
		return out.String(), stderr.String()
	}
	text, stderr := run(strconv.FormatInt(id, 10))
	assert.Contains(text, "Message "+strconv.FormatInt(id, 10)+": 2 related copies")
	assert.Contains(text, "2 related copies\n"+strconv.FormatInt(id, 10)+"\tAccount: work@example.test\treceived\t")
	assert.Contains(text, strconv.FormatInt(copyID, 10)+"\tAccount: home@example.test\t")
	assert.Contains(text, "\tsame message\tQuote")
	assert.Contains(text, strconv.FormatInt(replyID, 10)+"\tAccount: home@example.test\t")
	assert.Contains(text, "\treply\tQuote")
	assert.Empty(stderr)

	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET email_linkage_outcome = NULL WHERE id = ?`), replyID)
	require.NoError(err)
	_, stderr = run(strconv.FormatInt(id, 10))
	assert.Equal("Awaiting indexing: 1 of 3 messages shown. Related emails may be missing. Sync or run repair-derived, then retry.\n", stderr)

	otherConv, err := st.EnsureConversation(t.Context(), home.ID, "other-thread", "Other")
	require.NoError(err)
	otherID := persistRelatedMail(t, st, home.ID, otherConv, "m4", "other@example.test", "")
	text, stderr = run(strconv.FormatInt(otherID, 10))
	assert.Contains(text, "0 related copies")
	assert.Equal("All messages shown are indexed. Other archived emails are awaiting indexing and may be related.\n", stderr)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET email_linkage_outcome = NULL WHERE id = ?`), otherID)
	require.NoError(err)
	// Only the pending reply is visible, even though another email also awaits indexing.
	_, stderr = run(strconv.FormatInt(id, 10))
	assert.Equal("Awaiting indexing: 1 of 3 messages shown. Related emails may be missing. Sync or run repair-derived, then retry.\n", stderr)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET email_linkage_outcome = 'complete' WHERE id = ?`), replyID)
	require.NoError(err)
	_, stderr = run(strconv.FormatInt(id, 10))
	assert.Equal("All messages shown are indexed. Other archived emails are awaiting indexing and may be related.\n", stderr)

	// An oversized copy keeps no header links, as derivation stores none
	// for it, but its stored Message-ID still matches the opened email.
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`DELETE FROM email_link_keys WHERE message_id = ?`), copyID)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET email_linkage_outcome = 'size_limit' WHERE id = ?`), copyID)
	require.NoError(err)
	text, stderr = run(strconv.FormatInt(id, 10))
	assert.Contains(text, strconv.FormatInt(copyID, 10)+"\tAccount: home@example.test\t")
	assert.Contains(text, "(headers not fully read)")
	assert.Contains(stderr, "1 copies may have related emails this output cannot show")
	assert.NotContains(stderr, "repair-derived")
	assert.NotContains(stderr, "All messages shown are indexed")
	assert.Contains(stderr, "Other archived emails are awaiting indexing")
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET email_linkage_outcome = 'complete' WHERE id = ?`), otherID)
	require.NoError(err)

	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET email_linkage_outcome = NULL WHERE id = ?`), copyID)
	require.NoError(err)
	_, err = st.RepairEmailLinkageContext(t.Context(), home.ID, nil)
	require.NoError(err)

	// A reply indexed from complete headers but without its own stored
	// Message-ID is reported as such, not as unreadable headers.
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET email_linkage_outcome = 'complete', rfc822_message_id = NULL WHERE id = ?`), replyID)
	require.NoError(err)
	text, stderr = run(strconv.FormatInt(id, 10))
	assert.Contains(text, "\treply (no stored Message-ID)\tQuote")
	assert.NotContains(text, "headers not fully read")
	assert.Contains(stderr, "1 copies may have related emails this output cannot show")

	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET email_linkage_outcome = NULL WHERE id = ?`), replyID)
	require.NoError(err)
	asJSON, _ := run(strconv.FormatInt(id, 10), "--json")
	var family store.EmailFamily
	require.NoError(json.Unmarshal([]byte(asJSON), &family))
	assert.Equal(id, family.AnchorMessageID)
}

func TestFamilyShowRejectsBadAndMissingIDs(t *testing.T) {
	st := testutil.NewSQLiteTestStore(t)
	for _, arg := range []string{"0", "abc", "999999"} {
		cmd, out, _ := emlArchiveCommand(t, st, nil)
		related := newFamilyCmd()
		related.SetContext(cmd.Context())
		related.SetOut(out)
		related.SetErr(out)
		related.SetArgs([]string{"show", arg})
		assert.Error(t, related.Execute(), arg)
	}
}
