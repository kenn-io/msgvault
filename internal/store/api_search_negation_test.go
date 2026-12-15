package store

import (
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/search"
)

// TestSearchMessagesQueryNegation verifies Gmail-like '-' exclusion across both
// the FTS path and the no-FTS LIKE fallback, including NULL columns, negated-only
// queries, phrase exclusions, hyphenated words, tokenless exclusions, and pipe OR.
func TestSearchMessagesQueryNegation(t *testing.T) {
	require := require.New(t)
	st := openTestStore(t)

	src, err := st.GetOrCreateSource("gmail", "owner@example.com")
	require.NoError(err)
	conv1, err := st.EnsureConversation(t.Context(), src.ID, "thread-1", "Thread 1")
	require.NoError(err)
	conv2, err := st.EnsureConversation(t.Context(), src.ID, "thread-2", "Thread 2")
	require.NoError(err)

	alice, err := st.EnsureParticipant("alice@example.com", "Alice", "example.com")
	require.NoError(err)
	bob, err := st.EnsureParticipant("bob@example.org", "Bob", "example.org")
	require.NoError(err)
	carol, err := st.EnsureParticipant("carol@example.net", "Carol", "example.net")
	require.NoError(err)

	spamLbl, err := st.EnsureLabel(t.Context(), src.ID, "SPAM", "SPAM", "system")
	require.NoError(err)
	inboxLbl, err := st.EnsureLabel(t.Context(), src.ID, "INBOX", "INBOX", "system")
	require.NoError(err)

	jan := time.Date(2024, 1, 10, 12, 0, 0, 0, time.UTC)
	mar := time.Date(2024, 3, 10, 12, 0, 0, 0, time.UTC)
	jun := time.Date(2024, 6, 10, 12, 0, 0, 0, time.UTC)

	insertMsg := func(sourceMsgID string, convID int64, msgType string, subject, snippet, body string, sentAt time.Time, size int64, hasAttach bool, listID, acctAddr, acctPath string) int64 {
		m := &Message{
			ConversationID:  convID,
			SourceID:        src.ID,
			SourceMessageID: sourceMsgID,
			MessageType:     msgType,
			SentAt:          sql.NullTime{Time: sentAt, Valid: true},
			SizeEstimate:    size,
			HasAttachments:  hasAttach,
		}
		if subject != "" {
			m.Subject = sql.NullString{String: subject, Valid: true}
		}
		if snippet != "" {
			m.Snippet = sql.NullString{String: snippet, Valid: true}
		}
		id, err := st.UpsertMessage(m)
		require.NoError(err)
		require.NoError(st.UpsertMessageBody(id, sql.NullString{String: body, Valid: true}, sql.NullString{}))
		if listID != "" {
			_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET list_id = ? WHERE id = ?`), listID, id)
			require.NoError(err)
		}
		if acctAddr != "" {
			_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET account_address = ?, account_path = ? WHERE id = ?`), acctAddr, acctPath, id)
			require.NoError(err)
		}
		return id
	}

	// m1: matches "quarterly review", mentions "sam", label SPAM, from alice, to bob, has attachment, large, Jan
	m1 := insertMsg("neg-1", conv1, "email",
		"Quarterly review notes", "Quarterly review from sam", "Quarterly review body mentioning sam and weekly digest",
		jan, 10_000, true, "<alerts.example.org>", "", "")
	require.NoError(st.ReplaceMessageRecipients(m1, "from", []int64{alice}, nil))
	require.NoError(st.ReplaceMessageRecipients(m1, "to", []int64{bob}, nil))
	require.NoError(st.AddMessageLabels(t.Context(), m1, []int64{spamLbl, inboxLbl}))
	require.NoError(st.UpsertAttachment(t.Context(), m1, "budget.pdf", "application/pdf", "/tmp/budget.pdf", "hash1", 500))
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET account_address = ?, account_path = ? WHERE id = ?`), "work@example.org", "inbound", m1)
	require.NoError(err)

	// m2: matches "quarterly review", co-op mention, label INBOX only, from bob, cc carol, no attachment, medium, Mar
	m2 := insertMsg("neg-2", conv1, "email",
		"Quarterly review co-op", "Quarterly review co-op update", "Quarterly review body about co-op plans",
		mar, 2_000, false, "", "", "")
	require.NoError(st.ReplaceMessageRecipients(m2, "from", []int64{bob}, nil))
	require.NoError(st.ReplaceMessageRecipients(m2, "cc", []int64{carol}, nil))
	require.NoError(st.AddMessageLabels(t.Context(), m2, []int64{inboxLbl}))
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET account_address = ?, account_path = ? WHERE id = ?`), "work@example.org", "sent", m2)
	require.NoError(err)

	// m3: matches "quarterly review", NULL subject & list_id & account_address, sms type, small, Jun, conv2
	m3 := insertMsg("neg-3", conv2, "sms",
		"", "Quarterly review quick sms", "Quarterly review quick sms without weekly phrase",
		jun, 200, false, "", "", "")
	require.NoError(st.ReplaceMessageRecipients(m3, "from", []int64{carol}, nil))
	require.NoError(st.ReplaceMessageRecipients(m3, "bcc", []int64{alice}, nil))

	// Backfill FTS so all three rows are indexed.
	for _, doc := range []FTSDoc{
		{MessageID: m1, Subject: "Quarterly review notes", Body: "Quarterly review body mentioning sam and weekly digest", FromAddr: "alice@example.com", ToAddrs: "bob@example.org"},
		{MessageID: m2, Subject: "Quarterly review co-op", Body: "Quarterly review body about co-op plans", FromAddr: "bob@example.org", CcAddrs: "carol@example.net"},
		{MessageID: m3, Subject: "", Body: "Quarterly review quick sms without weekly phrase", FromAddr: "carol@example.net"},
	} {
		require.NoError(st.dialect.FTSUpsert(st.db, doc))
	}

	cases := []struct {
		name     string
		query    string
		wantIDs  []int64
		skipNoFT bool // body-only FTS exclusions aren't visible to subject/snippet LIKE fallback
	}{
		{"baseline matches all three", "quarterly review", []int64{m1, m2, m3}, false},
		{"exclude label SPAM", "quarterly review -label:SPAM", []int64{m2, m3}, false},
		{"exclude label INBOX", "quarterly review -label:INBOX", []int64{m3}, false},
		{"exclude multiple labels", "-label:SPAM -label:INBOX", []int64{m3}, false},
		{"exclude sender address", "quarterly review -from:alice@example.com", []int64{m2, m3}, false},
		{"exclude sender domain", "quarterly review -from:example.org", []int64{m1, m3}, false},
		{"exclude to recipient", "-to:bob@example.org", []int64{m2, m3}, false},
		{"exclude cc recipient", "-cc:carol@example.net", []int64{m1, m3}, false},
		{"exclude bcc recipient", "-bcc:alice@example.com", []int64{m1, m2}, false},
		{"exclude word", "quarterly review -sam", []int64{m2, m3}, false},
		{"negated-only word", "-sam", []int64{m2, m3}, false},
		{"exclude quoted phrase", `quarterly review -"weekly digest"`, []int64{m2, m3}, true},
		{"hyphenated word stays positive", "quarterly co-op", []int64{m2}, false},
		{"negated hyphenated word", "quarterly -co-op", []int64{m1, m3}, false},
		{"exclude subject keeps NULL subject", "-subject:notes", []int64{m2, m3}, false},
		{"exclude filename", "-filename:budget.pdf", []int64{m2, m3}, false},
		{"exclude list keeps NULL list_id", "-list:alerts.example.org", []int64{m2, m3}, false},
		{"exclude has attachment", "-has:attachment", []int64{m2, m3}, false},
		{"contradictory has attachment", "has:attachment -has:attachment", []int64{}, false},
		{"exclude before date", "-before:2024-03-01", []int64{m2, m3}, false},
		{"exclude after date", "-after:2024-03-01", []int64{m1}, false},
		{"exclude larger size", "-larger:5000", []int64{m2, m3}, false},
		{"exclude smaller size", "-smaller:1000", []int64{m1, m2}, false},
		{"exclude message_type sms", "-message_type:sms", []int64{m1, m2}, false},
		{"exclude message_type email", "-message_type:email", []int64{m3}, false},
		{"exclude account keeps NULL", "-account:work@example.org", []int64{m3}, false},
		{"exclude received keeps sent and NULL", "-received:work@example.org", []int64{m2, m3}, false},
		{"exclude conversation_id", "-conversation_id:" + sqlInt64(conv1), []int64{m3}, false},
		{"tokenless exclusion is a no-op", `quarterly review -"!!!"`, []int64{m1, m2, m3}, false},
		{"non-indexed symbol in required terms is skipped", `quarterly review ©`, []int64{m1, m2, m3}, false},
		{"non-indexed symbol exclusion is a no-op", `quarterly review -©`, []int64{m1, m2, m3}, false},
		{"pipe OR with exclusions", "from:alice@example.com -label:SPAM | -from:alice@example.com -message_type:sms", []int64{m2}, false},
	}

	for _, tc := range cases {
		t.Run("fts/"+tc.name, func(t *testing.T) {
			q := search.ParseOR(tc.query)
			require.NoError(q.Err())

			msgs, total, err := st.searchMessagesQueryImpl(t.Context(), q, 0, 50, true)
			require.NoError(err)
			got := make([]int64, len(msgs))
			for i, m := range msgs {
				got[i] = m.ID
			}
			assert.ElementsMatch(t, tc.wantIDs, got)
			assert.Equal(t, int64(len(tc.wantIDs)), total)

			ids, idTotal, err := st.searchMessageIDsQuery(t.Context(), q, 50, true, false)
			require.NoError(err)
			assert.ElementsMatch(t, tc.wantIDs, ids)
			assert.Equal(t, int64(len(tc.wantIDs)), idTotal)
		})

		if tc.skipNoFT {
			continue
		}
		t.Run("nofts/"+tc.name, func(t *testing.T) {
			q := search.ParseOR(tc.query)
			require.NoError(q.Err())

			msgs, total, err := st.searchMessagesQueryImpl(t.Context(), q, 0, 50, false)
			require.NoError(err)
			got := make([]int64, len(msgs))
			for i, m := range msgs {
				got[i] = m.ID
			}
			assert.ElementsMatch(t, tc.wantIDs, got)
			assert.Equal(t, int64(len(tc.wantIDs)), total)
		})
	}

	t.Run("fts/excludes_unicode61_emoji", func(t *testing.T) {
		if st.IsPostgreSQL() {
			t.Skip("SQLite unicode61 emoji tokenization regression")
		}
		mEmoji, err := st.UpsertMessage(&Message{
			ConversationID:  conv1,
			SourceID:        src.ID,
			SourceMessageID: "neg-emoji-1",
			MessageType:     "email",
			Subject:         sql.NullString{String: "needle marker", Valid: true},
			Snippet:         sql.NullString{String: "needle 🫨 marker", Valid: true},
			SentAt:          sql.NullTime{Time: time.Date(2024, 5, 1, 10, 0, 0, 0, time.UTC), Valid: true},
			SizeEstimate:    200,
		})
		require.NoError(err)
		require.NoError(st.UpsertMessageBody(mEmoji, sql.NullString{String: "needle 🫨 marker", Valid: true}, sql.NullString{}))

		mPlain, err := st.UpsertMessage(&Message{
			ConversationID:  conv1,
			SourceID:        src.ID,
			SourceMessageID: "neg-emoji-2",
			MessageType:     "email",
			Subject:         sql.NullString{String: "needle only", Valid: true},
			Snippet:         sql.NullString{String: "needle only", Valid: true},
			SentAt:          sql.NullTime{Time: time.Date(2024, 5, 2, 10, 0, 0, 0, time.UTC), Valid: true},
			SizeEstimate:    200,
		})
		require.NoError(err)
		require.NoError(st.UpsertMessageBody(mPlain, sql.NullString{String: "needle only", Valid: true}, sql.NullString{}))
		_, err = st.RebuildFTSContext(t.Context(), nil)
		require.NoError(err)

		q := search.Parse("needle -🫨")
		require.NoError(q.Err())
		msgs, total, err := st.searchMessagesQueryImpl(t.Context(), q, 0, 50, true)
		require.NoError(err)
		assert.Equal(t, int64(1), total)
		require.Len(msgs, 1)
		assert.Equal(t, mPlain, msgs[0].ID)
	})
}

func sqlInt64(v int64) string {
	return search.Format(&search.Query{ConversationIDs: []int64{v}})[len("conversation_id:"):]
}
