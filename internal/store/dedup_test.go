package store_test

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func newRFC822Message(
	t *testing.T, f *storetest.Fixture, sourceMessageID, rfc822ID string,
) int64 {
	t.Helper()
	id, err := f.Store.UpsertMessage(&store.Message{
		ConversationID:  f.ConvID,
		SourceID:        f.Source.ID,
		SourceMessageID: sourceMessageID,
		RFC822MessageID: sql.NullString{
			String: rfc822ID, Valid: rfc822ID != "",
		},
		MessageType:  "email",
		SizeEstimate: 1000,
	})
	require.NoError(t, err, "UpsertMessage")
	return id
}

func TestStore_FindDuplicatesByRFC822ID(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	idA := newRFC822Message(t, f, "src-a", "rfc822-shared")
	idB := newRFC822Message(t, f, "src-b", "rfc822-shared")
	_ = newRFC822Message(t, f, "src-c", "rfc822-unique")

	groups, err := f.Store.FindDuplicatesByRFC822ID(t.Context())
	require.NoError(err, "FindDuplicatesByRFC822ID")
	require.Len(groups, 1)
	assert.Equal("rfc822-shared", groups[0].RFC822MessageID, "key")
	assert.Equal(2, groups[0].Count, "count")

	_, err = f.Store.MergeDuplicates(t.Context(), idA, []int64{idB}, "batch-test")
	require.NoError(err, "MergeDuplicates")

	groups, err = f.Store.FindDuplicatesByRFC822ID(t.Context())
	require.NoError(err, "FindDuplicatesByRFC822ID after merge")
	assert.Empty(groups, "groups after merge")
}

func TestStore_DuplicateGroupsCanonicalizeBracketedRFC822IDs(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	bracketedID := newRFC822Message(t, f, "sync-copy", "<mixed@example.test>")
	bareID := newRFC822Message(t, f, "backfilled-copy", "mixed@example.test")

	groups, err := f.Store.FindDuplicatesByRFC822ID(t.Context())
	require.NoError(err)
	require.Len(groups, 1)
	assert.Equal("mixed@example.test", groups[0].RFC822MessageID)
	assert.Equal(2, groups[0].Count)

	single, err := f.Store.GetDuplicateGroupMessages("mixed@example.test")
	require.NoError(err)
	require.Len(single, 2)
	assert.ElementsMatch([]int64{bracketedID, bareID}, []int64{single[0].ID, single[1].ID})

	batched, err := f.Store.GetDuplicateGroupMessagesBatch([]string{"mixed@example.test"})
	require.NoError(err)
	require.Contains(batched, "mixed@example.test")
	require.Len(batched["mixed@example.test"], 2)
	assert.ElementsMatch(
		[]int64{bracketedID, bareID},
		[]int64{batched["mixed@example.test"][0].ID, batched["mixed@example.test"][1].ID},
	)
}

func TestStore_DuplicateGroupsPreserveMalformedRFC822IDs(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	const malformedID = "<<malformed@example.test>>"
	firstID := newRFC822Message(t, f, "malformed-first", malformedID)
	secondID := newRFC822Message(t, f, "malformed-second", malformedID)

	groups, err := f.Store.FindDuplicatesByRFC822ID(t.Context())
	require.NoError(err)
	require.Len(groups, 1)
	assert.Equal(malformedID, groups[0].RFC822MessageID)
	assert.Equal(2, groups[0].Count)

	single, err := f.Store.GetDuplicateGroupMessages(malformedID)
	require.NoError(err)
	require.Len(single, 2)
	assert.ElementsMatch([]int64{firstID, secondID}, []int64{single[0].ID, single[1].ID})

	batched, err := f.Store.GetDuplicateGroupMessagesBatch([]string{malformedID})
	require.NoError(err)
	require.Contains(batched, malformedID)
	require.Len(batched[malformedID], 2)
	assert.ElementsMatch(
		[]int64{firstID, secondID},
		[]int64{batched[malformedID][0].ID, batched[malformedID][1].ID},
	)
}

func TestStore_PlanRFC822IDBackfillRejectsMalformedID(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	const malformedID = "<<malformed-backfill@example.test>>"

	backfillID := newRFC822Message(t, f, "malformed-missing", "")
	require.NoError(f.Store.UpsertMessageRaw(backfillID, []byte(
		"Message-ID: "+malformedID+"\r\n\r\nBody")))

	plan, err := f.Store.PlanRFC822IDBackfill(t.Context(), []int64{f.Source.ID})
	require.NoError(err)
	assert.Equal(int64(1), plan.Candidates)
	assert.Zero(plan.Ready)
	assert.Equal(int64(1), plan.Failed)
	assert.Empty(storedRFC822ID(t, f.Store, backfillID))
}

func TestStore_DuplicateGroupFetchMatchesWhitespaceDiscoveryGroups(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	const (
		bracketedID = "< whitespace@example.test>"
		bareID      = " whitespace@example.test"
	)
	bracketedRows := []int64{
		newRFC822Message(t, f, "bracketed-first", bracketedID),
		newRFC822Message(t, f, "bracketed-second", bracketedID),
	}
	bareRows := []int64{
		newRFC822Message(t, f, "bare-first", bareID),
		newRFC822Message(t, f, "bare-second", bareID),
	}

	groups, err := f.Store.FindDuplicatesByRFC822ID(t.Context())
	require.NoError(err)
	require.Len(groups, 2)
	groupCounts := make(map[string]int, len(groups))
	for _, group := range groups {
		groupCounts[group.RFC822MessageID] = group.Count
	}
	assert.Equal(map[string]int{bracketedID: 2, bareID: 2}, groupCounts)

	for groupID, wantIDs := range map[string][]int64{
		bracketedID: bracketedRows,
		bareID:      bareRows,
	} {
		single, err := f.Store.GetDuplicateGroupMessages(groupID)
		require.NoError(err)
		gotIDs := make([]int64, len(single))
		for i, row := range single {
			gotIDs[i] = row.ID
		}
		assert.ElementsMatch(wantIDs, gotIDs, "single fetch for %q", groupID)
	}

	batched, err := f.Store.GetDuplicateGroupMessagesBatch([]string{bracketedID, bareID})
	require.NoError(err)
	require.Len(batched, 2)
	for groupID, wantIDs := range map[string][]int64{
		bracketedID: bracketedRows,
		bareID:      bareRows,
	} {
		rows := batched[groupID]
		gotIDs := make([]int64, len(rows))
		for i, row := range rows {
			gotIDs[i] = row.ID
		}
		assert.ElementsMatch(wantIDs, gotIDs, "batch fetch for %q", groupID)
	}
}

func TestStore_DuplicateGroupFetchPreservesInvalidUTF8(t *testing.T) {
	testutil.SkipIfPostgres(t, "PostgreSQL TEXT rejects invalid UTF-8 before duplicate grouping")
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	invalidID := "invalid-\xff@example.test"
	bareID := newRFC822Message(t, f, "invalid-bare", invalidID)
	bracketedID := newRFC822Message(t, f, "invalid-bracketed", "<"+invalidID+">")

	groups, err := f.Store.FindDuplicatesByRFC822ID(t.Context())
	require.NoError(err)
	require.Len(groups, 1)
	assert.Equal(invalidID, groups[0].RFC822MessageID)
	assert.Equal(2, groups[0].Count)

	single, err := f.Store.GetDuplicateGroupMessages(invalidID)
	require.NoError(err)
	require.Len(single, 2)
	assert.ElementsMatch([]int64{bareID, bracketedID}, []int64{single[0].ID, single[1].ID})

	batched, err := f.Store.GetDuplicateGroupMessagesBatch([]string{invalidID})
	require.NoError(err)
	require.Len(batched[invalidID], 2)
	assert.ElementsMatch(
		[]int64{bareID, bracketedID},
		[]int64{batched[invalidID][0].ID, batched[invalidID][1].ID},
	)
}

func TestStore_DuplicateGroupFetchPreservesEmptyBrackets(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	firstID := newRFC822Message(t, f, "empty-brackets-first", "<>")
	secondID := newRFC822Message(t, f, "empty-brackets-second", "<>")

	groups, err := f.Store.FindDuplicatesByRFC822ID(t.Context())
	require.NoError(err)
	require.Len(groups, 1)
	assert.Equal("<>", groups[0].RFC822MessageID)
	assert.Equal(2, groups[0].Count)

	single, err := f.Store.GetDuplicateGroupMessages("<>")
	require.NoError(err)
	require.Len(single, 2)
	assert.ElementsMatch([]int64{firstID, secondID}, []int64{single[0].ID, single[1].ID})

	batched, err := f.Store.GetDuplicateGroupMessagesBatch([]string{"<>"})
	require.NoError(err)
	require.Len(batched["<>"], 2)
	assert.ElementsMatch(
		[]int64{firstID, secondID},
		[]int64{batched["<>"][0].ID, batched["<>"][1].ID},
	)
}

func TestStore_DuplicateGroupFetchPreservesNonASCIIAndControlEdges(t *testing.T) {
	tests := []struct {
		name   string
		suffix string
	}{
		{name: "tab", suffix: "\t"},
		{name: "newline", suffix: "\n"},
		{name: "non-breaking space", suffix: "\u00a0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			f := storetest.New(t)
			groupID := "edge@example.test" + tt.suffix
			bareID := newRFC822Message(t, f, tt.name+"-bare", groupID)
			bracketedID := newRFC822Message(t, f, tt.name+"-bracketed", "<"+groupID+">")

			groups, err := f.Store.FindDuplicatesByRFC822ID(t.Context())
			require.NoError(err)
			require.Len(groups, 1)
			assert.Equal(groupID, groups[0].RFC822MessageID)
			assert.Equal(2, groups[0].Count)

			single, err := f.Store.GetDuplicateGroupMessages(groupID)
			require.NoError(err)
			require.Len(single, 2)
			assert.ElementsMatch(
				[]int64{bareID, bracketedID},
				[]int64{single[0].ID, single[1].ID},
			)

			batched, err := f.Store.GetDuplicateGroupMessagesBatch([]string{groupID})
			require.NoError(err)
			require.Len(batched[groupID], 2)
			assert.ElementsMatch(
				[]int64{bareID, bracketedID},
				[]int64{batched[groupID][0].ID, batched[groupID][1].ID},
			)
		})
	}
}

func TestStore_DuplicateGroupFetchPreservesEmbeddedNUL(t *testing.T) {
	testutil.SkipIfPostgres(t, "PostgreSQL TEXT rejects embedded NUL bytes")
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	groupID := "nul\x00id@example.test"
	bareID := newRFC822Message(t, f, "nul-bare", groupID)
	bracketedID := newRFC822Message(t, f, "nul-bracketed", "<"+groupID+">")

	groups, err := f.Store.FindDuplicatesByRFC822ID(t.Context())
	require.NoError(err)
	require.Len(groups, 1)
	assert.Equal(groupID, groups[0].RFC822MessageID)
	assert.Equal(2, groups[0].Count)

	single, err := f.Store.GetDuplicateGroupMessages(groupID)
	require.NoError(err)
	require.Len(single, 2)
	assert.ElementsMatch([]int64{bareID, bracketedID}, []int64{single[0].ID, single[1].ID})

	batched, err := f.Store.GetDuplicateGroupMessagesBatch([]string{groupID})
	require.NoError(err)
	require.Len(batched[groupID], 2)
	assert.ElementsMatch(
		[]int64{bareID, bracketedID},
		[]int64{batched[groupID][0].ID, batched[groupID][1].ID},
	)
}

func TestStore_DuplicateDiscoveryDoesNotTruncateAtEmbeddedNUL(t *testing.T) {
	testutil.SkipIfPostgres(t, "PostgreSQL TEXT rejects embedded NUL bytes")
	f := storetest.New(t)
	newRFC822Message(t, f, "nul-tail-c", "<ab>\x00c>")
	newRFC822Message(t, f, "nul-tail-d", "<ab>\x00d>")

	groups, err := f.Store.FindDuplicatesByRFC822ID(t.Context())
	require.NoError(t, err)
	assert.Empty(t, groups)
}

func TestStore_DuplicateGroupsPreserveNULTailAsOwnKey(t *testing.T) {
	testutil.SkipIfPostgres(t, "PostgreSQL TEXT rejects embedded NUL bytes")
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	const cleanID = "tail@example.test"
	nulTailID := "<" + cleanID + ">\x00"
	cleanRows := []int64{
		newRFC822Message(t, f, "clean-bare", cleanID),
		newRFC822Message(t, f, "clean-bracketed", "<"+cleanID+">"),
	}
	nulRows := []int64{
		newRFC822Message(t, f, "nul-tail-first", nulTailID),
		newRFC822Message(t, f, "nul-tail-second", nulTailID),
	}

	groups, err := f.Store.FindDuplicatesByRFC822ID(t.Context())
	require.NoError(err)
	require.Len(groups, 2)
	counts := make(map[string]int, len(groups))
	for _, group := range groups {
		counts[group.RFC822MessageID] = group.Count
	}
	assert.Equal(map[string]int{cleanID: 2, nulTailID: 2}, counts)

	batched, err := f.Store.GetDuplicateGroupMessagesBatch([]string{cleanID, nulTailID})
	require.NoError(err)
	require.Len(batched, 2)
	for groupID, wantIDs := range map[string][]int64{cleanID: cleanRows, nulTailID: nulRows} {
		rows := batched[groupID]
		gotIDs := make([]int64, len(rows))
		for i, row := range rows {
			gotIDs[i] = row.ID
		}
		assert.ElementsMatch(wantIDs, gotIDs, "batch fetch for %q", groupID)
	}
}

func TestStore_DuplicateGroupFetchPreservesMultibyteID(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	const groupID = "héllo@exämple.test"
	bareID := newRFC822Message(t, f, "multibyte-bare", groupID)
	bracketedID := newRFC822Message(t, f, "multibyte-bracketed", "<"+groupID+">")

	groups, err := f.Store.FindDuplicatesByRFC822ID(t.Context())
	require.NoError(err)
	require.Len(groups, 1)
	assert.Equal(groupID, groups[0].RFC822MessageID)
	assert.Equal(2, groups[0].Count)

	batched, err := f.Store.GetDuplicateGroupMessagesBatch([]string{groupID})
	require.NoError(err)
	require.Len(batched[groupID], 2)
	assert.ElementsMatch(
		[]int64{bareID, bracketedID},
		[]int64{batched[groupID][0].ID, batched[groupID][1].ID},
	)
}

func TestStore_GetDuplicateGroupMessages_SentLabel(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	idInbox := newRFC822Message(t, f, "inbox-copy", "rfc822-sent")
	idSent := newRFC822Message(t, f, "sent-copy", "rfc822-sent")

	labels := f.EnsureLabels(
		map[string]string{"SENT": "Sent", "INBOX": "Inbox"}, "system",
	)
	require.NoError(f.Store.LinkMessageLabel(t.Context(), idInbox, labels["INBOX"]), "link INBOX")
	require.NoError(f.Store.LinkMessageLabel(t.Context(), idSent, labels["SENT"]), "link SENT")

	rows, err := f.Store.GetDuplicateGroupMessages("rfc822-sent")
	require.NoError(err, "GetDuplicateGroupMessages")
	require.Len(rows, 2)

	var sentRow, inboxRow *store.DuplicateMessageRow
	for i := range rows {
		switch rows[i].ID {
		case idSent:
			sentRow = &rows[i]
		case idInbox:
			inboxRow = &rows[i]
		}
	}
	require.NotNil(sentRow, "sent row missing")
	require.NotNil(inboxRow, "inbox row missing")
	assert.True(sentRow.HasSentLabel, "sent row: HasSentLabel")
	assert.False(inboxRow.HasSentLabel, "inbox row: HasSentLabel")
}

func TestStore_MergeDuplicates_UnionsLabels(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	idKeep := newRFC822Message(t, f, "keep", "rfc822-merge")
	idDrop := newRFC822Message(t, f, "drop", "rfc822-merge")

	labels := f.EnsureLabels(
		map[string]string{"INBOX": "Inbox", "IMPORTANT": "Important", "WORK": "Work"}, "user",
	)
	require.NoError(f.Store.LinkMessageLabel(t.Context(), idKeep, labels["INBOX"]), "link INBOX to keep")
	require.NoError(f.Store.LinkMessageLabel(t.Context(), idDrop, labels["IMPORTANT"]), "link IMPORTANT to drop")
	require.NoError(f.Store.LinkMessageLabel(t.Context(), idDrop, labels["WORK"]), "link WORK to drop")

	result, err := f.Store.MergeDuplicates(t.Context(), idKeep, []int64{idDrop}, "batch-labels")
	require.NoError(err, "MergeDuplicates")
	assert.Equal(2, result.LabelsTransferred, "labelsTransferred")

	f.AssertLabelCount(idKeep, 3)
	assertDedupDeleted(t, f.Store, idDrop, true)

	restored, err := f.Store.UndoDedup(t.Context(), "batch-labels")
	require.NoError(err, "UndoDedup")
	assert.Equal(int64(1), restored, "restored")
	assertDedupDeleted(t, f.Store, idDrop, false)
}

func assertDedupDeleted(
	t *testing.T, st *store.Store, msgID int64, wantDeleted bool,
) {
	t.Helper()
	var deletedAt sql.NullTime
	err := st.DB().QueryRowContext(
		t.Context(),
		st.Rebind("SELECT deleted_at FROM messages WHERE id = ?"), msgID,
	).Scan(&deletedAt)
	require.NoError(t, err, "query deleted_at")
	if wantDeleted {
		assert.True(t, deletedAt.Valid, "message %d: deleted_at should be set", msgID)
	} else {
		assert.False(t, deletedAt.Valid, "message %d: deleted_at should be NULL", msgID)
	}
}

func TestStore_ApplyRFC822IDBackfillEmptyTable(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	plan, err := f.Store.PlanRFC822IDBackfill(t.Context(), nil)
	require.NoError(err, "PlanRFC822IDBackfill")
	assert.Zero(plan.Candidates)
	assert.Zero(plan.Ready)

	updated, err := f.Store.ApplyRFC822IDBackfill(t.Context(), nil, plan, nil)
	require.NoError(err, "ApplyRFC822IDBackfill")
	assert.Equal(int64(0), updated, "updated")
}

func TestStore_PlanRFC822IDBackfillDoesNotWriteAndSeparatesFailures(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)

	validID := newRFC822Message(t, f, "plan-valid", "")
	malformedID := newRFC822Message(t, f, "plan-malformed", "")
	missingHeaderID := newRFC822Message(t, f, "plan-no-message-id", "")
	noRawID := newRFC822Message(t, f, "plan-no-raw", "")

	require.NoError(f.Store.UpsertMessageRaw(validID, []byte(
		"From: alice@example.com\r\nMessage-ID: <planned@example.com>\r\n\r\nBody")))
	require.NoError(f.Store.UpsertMessageRaw(missingHeaderID, []byte(
		"From: bob@example.com\r\nSubject: no identifier\r\n\r\nBody")))
	_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(
		`INSERT INTO message_raw (message_id, raw_data, raw_format, compression)
		 VALUES (?, ?, 'mime', 'zlib')`), malformedID, []byte("not-zlib"))
	require.NoError(err)

	plan, err := f.Store.PlanRFC822IDBackfill(t.Context(), []int64{f.Source.ID})
	require.NoError(err)
	assert.Equal(int64(3), plan.Candidates)
	assert.Equal(int64(1), plan.Ready)
	assert.Equal(int64(2), plan.Failed)
	assert.NotEmpty(plan.Digest())

	for _, messageID := range []int64{validID, malformedID, missingHeaderID, noRawID} {
		var stored sql.NullString
		require.NoError(f.Store.DB().QueryRowContext(
			t.Context(),
			f.Store.Rebind(`SELECT rfc822_message_id FROM messages WHERE id = ?`), messageID,
		).Scan(&stored))
		assert.False(stored.Valid, "message %d must remain unchanged", messageID)
	}
}

func TestStore_PlanRFC822IDBackfillSanitizesInvalidUTF8(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	messageID := newRFC822Message(t, f, "plan-invalid-utf8", "")
	require.NoError(f.Store.UpsertMessageRaw(messageID, []byte(
		"From: alice@example.com\r\n"+
			"Message-ID: <m-\xfd\xfe@example.com>\r\n"+
			"Content-Type: text/plain\r\n\r\nBody")))

	plan, err := f.Store.PlanRFC822IDBackfill(t.Context(), []int64{f.Source.ID})
	require.NoError(err)
	require.Equal(int64(1), plan.Ready)
	assert.Empty(storedRFC822ID(t, f.Store, messageID))

	updated, err := f.Store.ApplyRFC822IDBackfill(
		t.Context(), []int64{f.Source.ID}, plan, nil)
	require.NoError(err)
	assert.Equal(int64(1), updated)
	storedID := storedRFC822ID(t, f.Store, messageID)
	assert.True(utf8.ValidString(storedID))
	assert.Equal("m-\uFFFD\uFFFD@example.com", storedID)
}

func TestStore_RFC822IDBackfillHandlesNULByBackend(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	messageID := newRFC822Message(t, f, "plan-nul", "")
	derivedID := "nul-\x00@example.test"
	require.NoError(f.Store.UpsertMessageRaw(messageID,
		[]byte("Message-ID: <"+derivedID+">\r\n\r\nBody")))

	plan, err := f.Store.PlanRFC822IDBackfill(t.Context(), []int64{f.Source.ID})
	require.NoError(err)
	require.Equal(int64(1), plan.Candidates)
	if f.Store.IsPostgreSQL() {
		assert.Zero(plan.Ready)
		assert.Equal(int64(1), plan.Failed)
	} else {
		assert.Equal(int64(1), plan.Ready)
		assert.Zero(plan.Failed)
	}

	updated, err := f.Store.ApplyRFC822IDBackfill(
		t.Context(), []int64{f.Source.ID}, plan, nil)
	require.NoError(err)
	if f.Store.IsPostgreSQL() {
		assert.Zero(updated)
		assert.Empty(storedRFC822ID(t, f.Store, messageID))
	} else {
		assert.Equal(int64(1), updated)
		assert.Equal(derivedID, storedRFC822ID(t, f.Store, messageID))
	}
}

func TestStore_RFC822IDBackfillSkipsOversizedID(t *testing.T) {
	require := require.New(t)
	f := storetest.New(t)
	messageID := newRFC822Message(t, f, "oversized", "")
	other := newRFC822Message(t, f, "other", "")
	// Hashes do not compress, so PostgreSQL cannot fit this ID in an index entry.
	require.NoError(f.Store.UpsertMessageRaw(messageID, []byte("Message-ID: <"+unindexableText("id")+">\r\n\r\nBody")))
	require.NoError(f.Store.UpsertMessageRaw(other, []byte("Message-ID: <other@example.test>\r\n\r\nBody")))

	plan, err := f.Store.PlanRFC822IDBackfill(t.Context(), []int64{f.Source.ID})
	require.NoError(err)
	require.Equal(int64(1), plan.Failed)
	updated, err := f.Store.ApplyRFC822IDBackfill(t.Context(), []int64{f.Source.ID}, plan, nil)
	require.NoError(err)
	require.Equal(int64(1), updated)
	require.Empty(storedRFC822ID(t, f.Store, messageID))
	require.Equal("other@example.test", storedRFC822ID(t, f.Store, other))
}

func TestStore_ApplyRFC822IDBackfillCommitsSanitizedInvalidUTF8ID(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	cleanID := newRFC822Message(t, f, "apply-clean", "")
	dirtyID := newRFC822Message(t, f, "apply-invalid-utf8", "")
	require.NoError(f.Store.UpsertMessageRaw(cleanID, []byte(
		"Message-ID: <apply-clean@example.com>\r\n\r\nFirst")))
	require.NoError(f.Store.UpsertMessageRaw(dirtyID, []byte(
		"From: bob@example.com\r\n"+
			"Message-ID: <d-\x80@example.com>\r\n"+
			"Content-Type: text/plain\r\n\r\nSecond")))

	plan, err := f.Store.PlanRFC822IDBackfill(t.Context(), []int64{f.Source.ID})
	require.NoError(err)
	require.Equal(int64(2), plan.Ready)

	progressCalls := 0
	updated, err := f.Store.ApplyRFC822IDBackfill(
		t.Context(), []int64{f.Source.ID}, plan,
		func(_, _ int64) { progressCalls++ },
	)
	require.NoError(err)
	assert.Equal(int64(2), updated)
	assert.Equal(1, progressCalls)
	assert.Equal("apply-clean@example.com", storedRFC822ID(t, f.Store, cleanID))
	storedDirtyID := storedRFC822ID(t, f.Store, dirtyID)
	assert.True(utf8.ValidString(storedDirtyID))
	assert.Equal("d-\uFFFD@example.com", storedDirtyID)
}

func TestStore_PlanRFC822IDBackfillExcludesNonMIMEStoredRows(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)

	messageID := newRFC822Message(t, f, "plan-non-mime", "")
	require.NoError(f.Store.UpsertMessageRaw(messageID, []byte(
		"Message-ID: <must-not-derive@example.com>\r\n\r\nNon-MIME source payload")))
	_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(
		`UPDATE message_raw SET raw_format = ? WHERE message_id = ?`),
		"imessage_archive", messageID)
	require.NoError(err)

	plan, err := f.Store.PlanRFC822IDBackfill(t.Context(), []int64{f.Source.ID})
	require.NoError(err)
	assert.Equal(int64(0), plan.Candidates)
	assert.Equal(int64(0), plan.Ready)
	assert.Equal(int64(0), plan.Failed)
	assert.Empty(storedRFC822ID(t, f.Store, messageID))
}

func TestStore_RFC822IDBackfillPlanDigestBindsRowsAndRawInput(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)

	firstID := newRFC822Message(t, f, "digest-first", "")
	require.NoError(f.Store.UpsertMessageRaw(firstID, []byte(
		"Message-ID: <first@example.com>\r\n\r\nFirst body")))
	firstPlan, err := f.Store.PlanRFC822IDBackfill(t.Context(), nil)
	require.NoError(err)
	require.Equal(int64(1), firstPlan.Ready)

	require.NoError(f.Store.UpsertMessageRaw(firstID, []byte(
		"Message-ID: <replacement@example.com>\r\n\r\nReplacement body")))
	replacedRawPlan, err := f.Store.PlanRFC822IDBackfill(t.Context(), nil)
	require.NoError(err)
	require.Equal(int64(1), replacedRawPlan.Ready)
	assert.NotEqual(firstPlan.Digest(), replacedRawPlan.Digest())

	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(
		`UPDATE messages SET rfc822_message_id = ? WHERE id = ?`), "already-set@example.com", firstID)
	require.NoError(err)
	secondID := newRFC822Message(t, f, "digest-second", "")
	require.NoError(f.Store.UpsertMessageRaw(secondID, []byte(
		"Message-ID: <replacement@example.com>\r\n\r\nReplacement body")))
	replacedRowPlan, err := f.Store.PlanRFC822IDBackfill(t.Context(), nil)
	require.NoError(err)
	require.Equal(int64(1), replacedRowPlan.Ready)
	assert.Equal(replacedRawPlan.Candidates, replacedRowPlan.Candidates)
	assert.NotEqual(replacedRawPlan.Digest(), replacedRowPlan.Digest())
}

func TestStore_RFC822IDBackfillPlanDigestIgnoresNonExecutableCounts(t *testing.T) {
	require := require.New(t)
	f := storetest.New(t)
	messageID := newRFC822Message(t, f, "digest-counts", "")
	require.NoError(f.Store.UpsertMessageRaw(messageID, []byte(
		"Message-ID: <digest-counts@example.com>\r\n\r\nBody")))
	base, err := f.Store.PlanRFC822IDBackfill(t.Context(), nil)
	require.NoError(err)
	require.Equal(int64(1), base.Ready)

	tests := []struct {
		name   string
		mutate func(*store.RFC822IDBackfillPlan)
	}{
		{
			name: "candidate-only substitution",
			mutate: func(plan *store.RFC822IDBackfillPlan) {
				plan.Candidates++
			},
		},
		{
			name: "failed-only substitution",
			mutate: func(plan *store.RFC822IDBackfillPlan) {
				plan.Failed++
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			changed := base
			tt.mutate(&changed)
			assert.Equal(t, base.Digest(), changed.Digest())
		})
	}
}

func TestStore_RFC822IDBackfillRawFingerprintDistinguishesNullCompression(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)

	messageID := newRFC822Message(t, f, "compression-null-empty", "")
	raw := []byte("Message-ID: <compression@example.com>\r\n\r\nBody")
	_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(
		`INSERT INTO message_raw (message_id, raw_data, raw_format, compression)
		 VALUES (?, ?, 'mime', NULL)`), messageID, raw)
	require.NoError(err)
	nullPlan, err := f.Store.PlanRFC822IDBackfill(t.Context(), nil)
	require.NoError(err)
	require.Equal(int64(1), nullPlan.Ready)

	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(
		`UPDATE message_raw SET compression = '' WHERE message_id = ?`), messageID)
	require.NoError(err)
	emptyPlan, err := f.Store.PlanRFC822IDBackfill(t.Context(), nil)
	require.NoError(err)
	require.Equal(int64(1), emptyPlan.Ready)

	assert.NotEqual(nullPlan.Digest(), emptyPlan.Digest())
}

func TestStore_ApplyRFC822IDBackfillCommitsExactPlan(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)

	firstID := newRFC822Message(t, f, "apply-first", "")
	secondID := newRFC822Message(t, f, "apply-second", "")
	require.NoError(f.Store.UpsertMessageRaw(firstID, []byte(
		"Message-ID: <apply-first@example.com>\r\n\r\nFirst")))
	require.NoError(f.Store.UpsertMessageRaw(secondID, []byte(
		"Message-ID: <apply-second@example.com>\r\n\r\nSecond")))
	plan, err := f.Store.PlanRFC822IDBackfill(t.Context(), []int64{f.Source.ID})
	require.NoError(err)
	require.Equal(int64(2), plan.Ready)

	var progressCalls int
	updated, err := f.Store.ApplyRFC822IDBackfill(
		t.Context(), []int64{f.Source.ID}, plan,
		func(done, total int64) {
			progressCalls++
			assert.Equal(plan.Candidates, done)
			assert.Equal(plan.Candidates, total)
			assert.Equal("apply-first@example.com", storedRFC822ID(t, f.Store, firstID))
			assert.Equal("apply-second@example.com", storedRFC822ID(t, f.Store, secondID))
		},
	)
	require.NoError(err)
	assert.Equal(int64(2), updated)
	assert.Equal(1, progressCalls)
	assert.Equal("apply-first@example.com", storedRFC822ID(t, f.Store, firstID))
	assert.Equal("apply-second@example.com", storedRFC822ID(t, f.Store, secondID))
}

func TestStore_ApplyRFC822IDBackfillRollsBackWhenLaterMessageIsStale(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)

	firstID, secondID, plan := twoMessageRFC822IDBackfillPlan(t, f, "stale")
	_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(
		`UPDATE messages SET rfc822_message_id = ? WHERE id = ?`), "claimed@example.com", secondID)
	require.NoError(err)

	updated, err := f.Store.ApplyRFC822IDBackfill(t.Context(), []int64{f.Source.ID}, plan, nil)
	require.ErrorIs(err, store.ErrRFC822IDBackfillPlanChanged)
	assert.Equal(int64(0), updated)
	assert.Empty(storedRFC822ID(t, f.Store, firstID))
	assert.Equal("claimed@example.com", storedRFC822ID(t, f.Store, secondID))
}

func TestStore_ApplyRFC822IDBackfillRollsBackWhenRawMIMEChanged(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)

	firstID, secondID, plan := twoMessageRFC822IDBackfillPlan(t, f, "raw-drift")
	require.NoError(f.Store.UpsertMessageRaw(secondID, []byte(
		"Message-ID: <raw-drift-second@example.com>\r\n\r\nChanged after planning")))

	updated, err := f.Store.ApplyRFC822IDBackfill(t.Context(), []int64{f.Source.ID}, plan, nil)
	require.ErrorIs(err, store.ErrRFC822IDBackfillPlanChanged)
	assert.Equal(int64(0), updated)
	assert.Empty(storedRFC822ID(t, f.Store, firstID))
	assert.Empty(storedRFC822ID(t, f.Store, secondID))
}

func TestStore_ApplyRFC822IDBackfillProgressOnlyAfterCommit(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)

	firstID, secondID, plan := twoMessageRFC822IDBackfillPlan(t, f, "progress")
	_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(
		`UPDATE messages SET rfc822_message_id = ? WHERE id = ?`), "stale@example.com", secondID)
	require.NoError(err)

	progressCalls := 0
	updated, err := f.Store.ApplyRFC822IDBackfill(
		t.Context(), []int64{f.Source.ID}, plan,
		func(_, _ int64) { progressCalls++ },
	)
	require.ErrorIs(err, store.ErrRFC822IDBackfillPlanChanged)
	assert.Equal(int64(0), updated)
	assert.Equal(0, progressCalls)
	assert.Empty(storedRFC822ID(t, f.Store, firstID))
}

func twoMessageRFC822IDBackfillPlan(
	t *testing.T, f *storetest.Fixture, prefix string,
) (int64, int64, store.RFC822IDBackfillPlan) {
	t.Helper()
	firstID := newRFC822Message(t, f, prefix+"-first", "")
	secondID := newRFC822Message(t, f, prefix+"-second", "")
	require.NoError(t, f.Store.UpsertMessageRaw(firstID, []byte(
		"Message-ID: <"+prefix+"-first@example.com>\r\n\r\nFirst")))
	require.NoError(t, f.Store.UpsertMessageRaw(secondID, []byte(
		"Message-ID: <"+prefix+"-second@example.com>\r\n\r\nSecond")))
	plan, err := f.Store.PlanRFC822IDBackfill(t.Context(), []int64{f.Source.ID})
	require.NoError(t, err)
	require.Equal(t, int64(2), plan.Ready)
	return firstID, secondID, plan
}

func storedRFC822ID(t *testing.T, st *store.Store, messageID int64) string {
	t.Helper()
	var value sql.NullString
	require.NoError(t, st.DB().QueryRowContext(
		t.Context(),
		st.Rebind(`SELECT rfc822_message_id FROM messages WHERE id = ?`), messageID,
	).Scan(&value))
	return value.String
}

func TestStore_CountActiveMessages(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	_ = newRFC822Message(t, f, "a", "id-a")
	idB := newRFC822Message(t, f, "b", "id-b")

	total, err := f.Store.CountActiveMessages()
	require.NoError(err, "CountActiveMessages")
	assert.Equal(int64(2), total, "active")

	_, err = f.Store.MergeDuplicates(
		t.Context(),
		newRFC822Message(t, f, "c", "id-c"),
		[]int64{idB},
		"batch-count",
	)
	require.NoError(err, "MergeDuplicates")

	total, err = f.Store.CountActiveMessages()
	require.NoError(err, "CountActiveMessages after merge")
	assert.Equal(int64(2), total, "active after merge")
}

func TestStore_ApplyRFC822IDBackfillParsesFromRawMIME(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)

	id := newRFC822Message(t, f, "needs-backfill", "")

	rawMIME := []byte("From: alice@example.com\r\nTo: bob@example.com\r\nMessage-ID: <unique-123@example.com>\r\nSubject: Backfill test\r\n\r\nBody text")
	require.NoError(f.Store.UpsertMessageRaw(id, rawMIME),
		"UpsertMessageRaw",
	)

	plan, err := f.Store.PlanRFC822IDBackfill(t.Context(), nil)
	require.NoError(err, "PlanRFC822IDBackfill")
	require.Equal(int64(1), plan.Candidates)
	require.Equal(int64(1), plan.Ready)

	updated, err := f.Store.ApplyRFC822IDBackfill(t.Context(), nil, plan, nil)
	require.NoError(err, "ApplyRFC822IDBackfill")
	require.Equal(int64(1), updated, "updated")

	var rfc822ID string
	err = f.Store.DB().QueryRowContext(
		t.Context(),
		f.Store.Rebind("SELECT rfc822_message_id FROM messages WHERE id = ?"), id,
	).Scan(&rfc822ID)
	require.NoError(err, "scan rfc822_message_id")
	assert.Equal("unique-123@example.com", rfc822ID, "rfc822_message_id")

	remaining, err := f.Store.PlanRFC822IDBackfill(t.Context(), nil)
	require.NoError(err, "PlanRFC822IDBackfill after apply")
	assert.Zero(remaining.Candidates)
}

func TestStore_ApplyRFC822IDBackfillDoesNotOvercountRolledBackBatch(t *testing.T) {
	require := require.New(t)
	testutil.SkipIfPostgres(t, "uses SQLite-specific CREATE TRIGGER ... NEW.* / RAISE(FAIL,...) syntax to force a mid-batch rollback")
	f := storetest.New(t)

	idA := newRFC822Message(t, f, "needs-backfill-a", "")
	idB := newRFC822Message(t, f, "needs-backfill-b", "")

	rawA := []byte("From: alice@example.com\r\nMessage-ID: <unique-a@example.com>\r\n\r\nBody")
	rawB := []byte("From: bob@example.com\r\nMessage-ID: <unique-b@example.com>\r\n\r\nBody")
	require.NoError(f.Store.UpsertMessageRaw(idA, rawA), "UpsertMessageRaw A")
	require.NoError(f.Store.UpsertMessageRaw(idB, rawB), "UpsertMessageRaw B")

	_, err := f.Store.DB().ExecContext(t.Context(), fmt.Sprintf(`
		CREATE TRIGGER fail_backfill_second_message
		BEFORE UPDATE OF rfc822_message_id ON messages
		WHEN NEW.id = %d
		BEGIN
			SELECT RAISE(FAIL, 'forced backfill failure');
		END
	`, idB))
	require.NoError(err, "create trigger")

	plan, err := f.Store.PlanRFC822IDBackfill(t.Context(), nil)
	require.NoError(err, "PlanRFC822IDBackfill")
	updated, err := f.Store.ApplyRFC822IDBackfill(t.Context(), nil, plan, nil)
	require.Error(err, "expected backfill error")
	require.Equal(int64(0), updated, "updated after rollback")

	var count int64
	err = f.Store.DB().QueryRowContext(t.Context(), `
		SELECT COUNT(*) FROM messages
		WHERE rfc822_message_id IS NOT NULL AND rfc822_message_id != ''
	`).Scan(&count)
	require.NoError(err, "count backfilled rows")
	require.Equal(int64(0), count, "backfilled rows after rollback")
}

func TestStore_MergeDuplicates_RawHistory(t *testing.T) {
	f := storetest.New(t)
	survivor := newRFC822Message(t, f, "survivor", "history")
	duplicate := newRFC822Message(t, f, "duplicate", "history")
	add := func(id int64, format, replaced string) {
		t.Helper()
		_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`
			INSERT INTO message_raw_history (message_id, raw_data, raw_format, replaced_at)
			VALUES (?, ?, ?, ?)`), id, []byte(format), format, replaced)
		require.NoError(t, err)
	}
	add(survivor, "later", "2024-01-02 00:00:00")
	add(duplicate, "earlier", "2024-01-01 00:00:00")
	add(duplicate, "later", "2024-01-02 00:00:00")

	_, err := f.Store.MergeDuplicates(t.Context(), survivor, []int64{duplicate}, "batch-history")
	require.NoError(t, err)
	msg, err := f.Store.GetMessageContext(t.Context(), survivor)
	require.NoError(t, err)
	require.Len(t, msg.RawVersions, 2)
	assert.Equal(t, "earlier", msg.RawVersions[0].RawFormat)
	assert.Equal(t, "later", msg.RawVersions[1].RawFormat)
}

func TestStore_MergeDuplicates_BackfillsRawMIME(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)

	idSurvivor := newRFC822Message(t, f, "survivor", "rfc822-mime-backfill")
	idDuplicate := newRFC822Message(t, f, "duplicate", "rfc822-mime-backfill")

	rawData := []byte("From: alice@example.com\r\nSubject: Test\r\n\r\nBody")
	require.NoError(f.Store.UpsertMessageRaw(idDuplicate, rawData),
		"UpsertMessageRaw on duplicate",
	)

	_, err := f.Store.GetMessageRaw(idSurvivor)
	require.Error(err, "survivor should not have raw MIME before merge")

	result, err := f.Store.MergeDuplicates(
		t.Context(),
		idSurvivor, []int64{idDuplicate}, "batch-mime",
	)
	require.NoError(err, "MergeDuplicates")
	assert.Equal(1, result.RawMIMEBackfilled, "RawMIMEBackfilled")

	got, err := f.Store.GetMessageRaw(idSurvivor)
	require.NoError(err, "GetMessageRaw survivor after merge")
	assert.NotEmpty(got, "survivor raw MIME should not be empty after backfill")
}

// TestStore_GetDuplicateGroupMessages_PreservesFromCase verifies that the
// FromEmail field returned by GetDuplicateGroupMessages preserves the
// original case of the sender's address. The query layer must NOT
// blanket-lowercase the address — synthetic identifiers like Matrix
// MXIDs (`@Alice:matrix.org`) and chat handles are case-sensitive in
// the rest of the identity subsystem (NormalizeIdentifierForCompare
// preserves case for non-email shapes), so any pre-lowering in SQL
// would prevent dedup's per-source identity match from finding a
// stored case-mixed identity. Regression test for iter12 codex Medium.
func TestStore_GetDuplicateGroupMessages_PreservesFromCase(t *testing.T) {
	require := require.New(t)
	f := storetest.New(t)

	mxid := "@Alice:matrix.org"
	pid := f.EnsureParticipant(mxid, "", "")

	id := newRFC822Message(t, f, "msg-mxid", "rfc822-mxid")

	_, err := f.Store.DB().ExecContext(
		t.Context(),
		f.Store.Rebind(`INSERT INTO message_recipients
			(message_id, participant_id, recipient_type)
			VALUES (?, ?, 'from')`),
		id, pid,
	)
	require.NoError(err, "insert from recipient")

	rows, err := f.Store.GetDuplicateGroupMessages("rfc822-mxid")
	require.NoError(err, "GetDuplicateGroupMessages")
	require.Len(rows, 1)
	assert.Equal(t, mxid, rows[0].FromEmail, "FromEmail (case must be preserved)")
}

// TestStore_GetAllRawMIMECandidates_PreservesFromCase mirrors
// TestStore_GetDuplicateGroupMessages_PreservesFromCase but covers the
// content-hash candidate path. Both queries had the same SQL `LOWER()`
// problem before iter12; both fixes need regression coverage so a
// future refactor that reintroduces lowercasing in either query is
// caught. Iter13 claude follow-up.
func TestStore_GetAllRawMIMECandidates_PreservesFromCase(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)

	mxid := "@Bob:matrix.org"
	pid := f.EnsureParticipant(mxid, "", "")

	id := newRFC822Message(t, f, "msg-mxid-raw", "rfc822-mxid-raw")
	_, err := f.Store.DB().ExecContext(
		t.Context(),
		f.Store.Rebind(`UPDATE messages
			SET size_estimate = ?, has_attachments = ?, attachment_count = ?
			WHERE id = ?`),
		int64(2048), true, 2, id,
	)
	require.NoError(err, "set completeness metadata")

	_, err = f.Store.DB().ExecContext(
		t.Context(),
		f.Store.Rebind(`INSERT INTO message_recipients
			(message_id, participant_id, recipient_type)
			VALUES (?, ?, 'from')`),
		id, pid,
	)
	require.NoError(err, "insert from recipient")

	// GetAllRawMIMECandidates only returns messages that have a raw
	// MIME row, so synthesize one.
	require.NoError(f.Store.UpsertMessageRaw(id, []byte("From: "+mxid+"\r\n\r\nbody")),
		"UpsertMessageRaw",
	)

	cands, err := f.Store.GetAllRawMIMECandidates(t.Context())
	require.NoError(err, "GetAllRawMIMECandidates")
	var got *store.ContentHashCandidate
	for i := range cands {
		if cands[i].ID == id {
			got = &cands[i]
			break
		}
	}
	require.NotNil(got, "test message %d not in candidates: %+v", id, cands)
	assert.Equal(mxid, got.FromEmail, "FromEmail (case must be preserved)")
	assert.Equal(int64(2048), got.PayloadBytes, "PayloadBytes")
	assert.Equal(2, got.AttachmentCount, "AttachmentCount")
	assert.True(got.HasAttachments, "HasAttachments")
}

func TestStore_GetDuplicateGroupMessagesBatch_MatchesPerGroupQuery(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)

	// 600 groups exceeds queryInChunks's chunk size of 500, so this
	// exercises at least two chunk rounds and would catch a bug where the
	// result map is reset per chunk instead of accumulated across chunks.
	// Only a group in the first, a middle and the last chunk has messages.
	const numGroups = 600
	rfc822IDs := make([]string, numGroups)
	for i := range numGroups {
		rfc822IDs[i] = fmt.Sprintf("rfc822-batch-%d", i)
	}
	stored := []string{rfc822IDs[0], rfc822IDs[numGroups/2], rfc822IDs[numGroups-1]}
	for _, rfc822ID := range stored {
		newRFC822Message(t, f, rfc822ID+"-a", rfc822ID)
		newRFC822Message(t, f, rfc822ID+"-b", rfc822ID)
	}

	batched, err := f.Store.GetDuplicateGroupMessagesBatch(rfc822IDs, f.Source.ID)
	require.NoError(err, "GetDuplicateGroupMessagesBatch")
	require.Len(batched, len(stored), "batched group count")

	for _, rfc822ID := range stored {
		want, err := f.Store.GetDuplicateGroupMessages(rfc822ID, f.Source.ID)
		require.NoError(err, "GetDuplicateGroupMessages reference for %s", rfc822ID)
		assert.Equal(want, batched[rfc822ID], "mismatch for group %s", rfc822ID)
	}
}

func TestStore_GetDuplicateGroupMessagesBatch_EmptyInput(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)

	batched, err := f.Store.GetDuplicateGroupMessagesBatch(nil)
	require.NoError(err, "GetDuplicateGroupMessagesBatch with nil input")
	assert.Empty(batched, "no groups requested, no groups returned")
}

func TestStore_GetDuplicateGroupMessagesBatchRejectsOverlappingRequestedForms(t *testing.T) {
	f := storetest.New(t)
	_, err := f.Store.GetDuplicateGroupMessagesBatch([]string{
		"overlap@example.test",
		"<overlap@example.test>",
	})
	require.ErrorIs(t, err, store.ErrRFC822StorageFormCollision)
	require.ErrorContains(t, err, "maps to multiple duplicate groups")

	_, err = f.Store.GetDuplicateGroupMessagesBatch([]string{
		"repeated@example.test",
		"repeated@example.test",
	})
	require.NoError(t, err)
}

func TestStore_GetDuplicateGroupMessagesBatchPreservesOrderAcrossChunks(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	const targetID = "split@example.test"
	bracketedRow := newRFC822Message(t, f, "split-bracketed", "<"+targetID+">")
	bareRow := newRFC822Message(t, f, "split-bare", targetID)

	// 249 clean keys contribute 498 storage forms. The literal-only "<>"
	// occupies slot 499, so targetID's bare and bracketed forms straddle the
	// 500-value query chunk boundary.
	groupIDs := make([]string, 0, 251)
	for i := range 249 {
		groupIDs = append(groupIDs, fmt.Sprintf("padding-%03d@example.test", i))
	}
	groupIDs = append(groupIDs, "<>", targetID)

	single, err := f.Store.GetDuplicateGroupMessages(targetID)
	require.NoError(err)
	require.Len(single, 2)
	assert.Equal([]int64{bracketedRow, bareRow}, []int64{single[0].ID, single[1].ID})

	batched, err := f.Store.GetDuplicateGroupMessagesBatch(groupIDs)
	require.NoError(err)
	require.Len(batched[targetID], 2)
	assert.Equal(
		[]int64{bracketedRow, bareRow},
		[]int64{batched[targetID][0].ID, batched[targetID][1].ID},
	)
}

func TestStore_GetDuplicateGroupMessagesBatchContext_Canceled(t *testing.T) {
	require := require.New(t)
	f := storetest.New(t)
	newRFC822Message(t, f, "src-a", "rfc822-canceled")
	newRFC822Message(t, f, "src-b", "rfc822-canceled")

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	_, err := f.Store.GetDuplicateGroupMessagesBatchContext(
		ctx, []string{"rfc822-canceled"}, f.Source.ID,
	)
	require.ErrorIs(err, context.Canceled)
}

func TestStore_GetDuplicateGroupMessagesBatch_FiltersBySourceID(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	idA := newRFC822Message(t, f, "src-a", "rfc822-scoped")
	idB := newRFC822Message(t, f, "src-b", "rfc822-scoped")

	scoped, err := f.Store.GetDuplicateGroupMessagesBatch(
		[]string{"rfc822-scoped"}, f.Source.ID,
	)
	require.NoError(err, "GetDuplicateGroupMessagesBatch scoped to source")
	require.Len(scoped["rfc822-scoped"], 2)
	assert.Equal(idA, scoped["rfc822-scoped"][0].ID)
	assert.Equal(idB, scoped["rfc822-scoped"][1].ID)
}

func TestStore_DedupMetadataQuality(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, sourceType, metadata, thread string
		want                               int
	}{
		{"gmail provider and RFC ID", "gmail", `{}`, "src", 2},
		{"imap provider and RFC ID", "imap", `{}`, "thread", 2},
		{"msmail provider and RFC ID", "msmail", `{}`, "thread", 2},
		{"synthetic import IDs", "mbox", `{}`, "thread", 1},
		{"historical gmail thread", "gmail", `{}`, "thread", 3},
		{"gmail root or fallback", "gmail", `{"gmail_thread_id":"src"}`, "src", 2},
		{"import reply", "mbox", `{"email_in_reply_to":"parent@example.test"}`, "thread", 2},
		{"orphan reply", "gmail", `{"email_in_reply_to":"missing@example.test"}`, "src", 3},
		{"thread categories count once", "gmail", `{"email_in_reply_to":"parent@example.test"}`, "thread", 3},
		{"whitespace thread", "gmail", `{}`, "  ", 2},
		{"mistyped header", "gmail", `{"email_in_reply_to":123}`, "src", 2},
		{"null header", "gmail", `{"email_in_reply_to":null}`, "src", 2},
		{"import cannot claim provider thread", "emlx", `{"gmail_thread_id":"thread"}`, "thread", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require := require.New(t)
			assert := assert.New(t)
			f := storetest.New(t)
			_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind("UPDATE sources SET source_type = ? WHERE id = ?"), tc.sourceType, f.Source.ID)
			require.NoError(err)
			_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(
				"UPDATE conversations SET source_conversation_id = ? WHERE id = ?"), tc.thread, f.ConvID)
			require.NoError(err)
			id := newRFC822Message(t, f, "src", "quality@example.test")
			require.NoError(f.Store.SetMessageMetadata(id, sql.NullString{String: tc.metadata, Valid: true}))
			require.NoError(f.Store.UpsertMessageRaw(id, []byte("Subject: Quality\r\n\r\nBody")))
			single, err := f.Store.GetDuplicateGroupMessages("quality@example.test")
			require.NoError(err)
			require.Len(single, 1)
			assert.Equal(tc.want, single[0].MetadataQuality)
			batch, err := f.Store.GetDuplicateGroupMessagesBatch([]string{"quality@example.test"})
			require.NoError(err)
			require.Len(batch["quality@example.test"], 1)
			assert.Equal(tc.want, batch["quality@example.test"][0].MetadataQuality)
			raw, err := f.Store.GetAllRawMIMECandidates(t.Context())
			require.NoError(err)
			require.Len(raw, 1)
			assert.Equal(tc.want, raw[0].MetadataQuality)
		})
	}
}

func TestStore_DedupMetadataQualityRejectsFallbackConversationKeys(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, sourceType, key string }{
		{"group fallback", "google-groups", "generated-fallback"},
		{"incomplete provider marker", "google-groups", "google-groups:invalid"},
		{"other import cannot claim group thread", "mbox", "google-groups:" + strings.Repeat("0", 64)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require := require.New(t)
			assert := assert.New(t)
			f := storetest.New(t)
			_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind("UPDATE sources SET source_type = ? WHERE id = ?"), tc.sourceType, f.Source.ID)
			require.NoError(err)
			_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind("UPDATE conversations SET source_conversation_id = ? WHERE id = ?"), tc.key, f.ConvID)
			require.NoError(err)
			id := newRFC822Message(t, f, "src", "conversation@example.test")
			require.NoError(f.Store.UpsertMessageRaw(id, []byte("Subject: Fallback\r\n\r\nBody")))
			single, err := f.Store.GetDuplicateGroupMessages("conversation@example.test")
			require.NoError(err)
			require.Len(single, 1)
			assert.Equal(1, single[0].MetadataQuality)
			batch, err := f.Store.GetDuplicateGroupMessagesBatch([]string{"conversation@example.test"})
			require.NoError(err)
			require.Len(batch["conversation@example.test"], 1)
			assert.Equal(1, batch["conversation@example.test"][0].MetadataQuality)
			raw, err := f.Store.GetAllRawMIMECandidates(t.Context())
			require.NoError(err)
			require.Len(raw, 1)
			assert.Equal(1, raw[0].MetadataQuality)
		})
	}
}

func TestStore_DedupMetadataQualityMissingFacts(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, metadata string
		parent         bool
		want           int
	}{
		{"null metadata", "", false, 0},
		{"whitespace header", `{"email_in_reply_to":" "}`, false, 0},
		{"resolved reply parent", "", true, 1},
		{"mistyped provider thread", `{"gmail_thread_id":true}`, false, 0},
		{"unrelated metadata", `{"note":"saved"}`, false, 0},
		{"damaged metadata", `{"gmail_thread_id":"partial",`, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require := require.New(t)
			f := storetest.New(t)
			if tc.name == "damaged metadata" && f.Store.IsPostgreSQL() {
				t.Skip("PostgreSQL JSONB rejects malformed JSON at write time")
			}
			id := f.CreateMessage("  ")
			if tc.metadata != "" {
				require.NoError(f.Store.SetMessageMetadata(id, sql.NullString{String: tc.metadata, Valid: true}))
			}
			if tc.parent {
				parent := f.CreateMessage("parent")
				_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind("UPDATE messages SET reply_to_message_id = ? WHERE id = ?"), parent, id)
				require.NoError(err)
			}
			require.NoError(f.Store.UpsertMessageRaw(id, []byte("Subject: Missing facts\r\n\r\nBody")))
			raw, err := f.Store.GetAllRawMIMECandidates(t.Context())
			require.NoError(err)
			require.Len(raw, 1)
			assert.Equal(t, tc.want, raw[0].MetadataQuality)
		})
	}
}

func TestDedupCandidatesUseRelayedFrom(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	f := storetest.New(t)
	id := newRFC822Message(t, f, "relay", "relay@example.test")
	participant := f.EnsureParticipant("author@example.test", "Author", "example.test")
	_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`INSERT INTO message_recipients(message_id, participant_id, recipient_type, email_address, is_relayed) VALUES (?, ?, 'from', 'relay@relay.test', TRUE)`), id, participant)
	requirements.NoError(err)
	requirements.NoError(f.Store.UpsertMessageRaw(id, []byte("From: relay@relay.test\r\n\r\nbody")))
	group, err := f.Store.GetDuplicateGroupMessages("relay@example.test")
	requirements.NoError(err)
	requirements.Len(group, 1)
	assertions.Equal("relay@relay.test", group[0].FromEmail)
	candidates, err := f.Store.GetAllRawMIMECandidates(t.Context())
	requirements.NoError(err)
	requirements.Len(candidates, 1)
	assertions.Equal("relay@relay.test", candidates[0].FromEmail)
}

func TestRemoveSourceHiddenCopies(t *testing.T) {
	f := storetest.New(t)
	ctx := t.Context()
	kept := newRFC822Message(t, f, "kept", "<invoice@example.test>")
	other, err := f.Store.GetOrCreateSource("gmail", "other@example.test")
	require.NoError(t, err)
	conv, err := f.Store.EnsureConversation(ctx, other.ID, "other", "Invoice")
	require.NoError(t, err)
	msg := storetest.NewMessage(other.ID, conv).Build()
	msg.RFC822MessageID = sql.NullString{String: "invoice@example.test", Valid: true}
	hidden, err := f.Store.UpsertMessage(msg)
	require.NoError(t, err)
	_, err = f.Store.MergeDuplicates(ctx, kept, []int64{hidden}, "batch-test")
	require.NoError(t, err)

	const undo = "msgvault deduplicate --undo batch-test"
	require.ErrorContains(t, f.Store.RemoveSource(f.Source.ID), undo)
	_, _, err = f.Store.RemoveSourceSerialized(ctx, f.Source.ID)
	require.ErrorContains(t, err, undo)

	restored, err := f.Store.UndoDedup(ctx, "batch-test")
	require.NoError(t, err)
	assert.EqualValues(t, 1, restored)
	require.NoError(t, f.Store.RemoveSource(f.Source.ID))
}

func TestRemoveSourceHiddenCopiesWithLegacyID(t *testing.T) {
	f := storetest.New(t)
	ctx := t.Context()
	kept := newRFC822Message(t, f, "kept", "")
	const raw = "Message-ID: <<legacy@example.test>>\r\n\r\nBody"
	require.NoError(t, f.Store.UpsertMessageRaw(kept, []byte(raw)))

	// A legacy backfill stripped both pairs of brackets from the hidden
	// copy's ID. Unrelated mail in its account has that stored ID.
	add := func(account, body string) int64 {
		t.Helper()
		src, err := f.Store.GetOrCreateSource("gmail", account)
		require.NoError(t, err)
		conv, err := f.Store.EnsureConversation(ctx, src.ID, "other", "Invoice")
		require.NoError(t, err)
		msg := storetest.NewMessage(src.ID, conv).Build()
		msg.RFC822MessageID = sql.NullString{String: "legacy@example.test", Valid: true}
		id, err := f.Store.UpsertMessage(msg)
		require.NoError(t, err)
		require.NoError(t, f.Store.UpsertMessageRaw(id, []byte(body)))
		return id
	}
	hidden := add("other@example.test", raw)
	_, err := f.Store.MergeDuplicates(ctx, kept, []int64{hidden}, "batch-legacy")
	require.NoError(t, err)
	add("other@example.test", "Message-ID: <legacy@example.test>\r\n\r\nUnrelated")

	_, _, err = f.Store.RemoveSourceSerialized(ctx, f.Source.ID)
	require.ErrorContains(t, err, "msgvault deduplicate --undo batch-legacy")
}

func TestRemoveSourceBlocksSameAccountDedup(t *testing.T) {
	f := storetest.New(t)
	ctx := t.Context()
	newRFC822Message(t, f, "overlap", "<invoice@example.test>")
	other, err := f.Store.GetOrCreateSource("gmail", "other@example.test")
	require.NoError(t, err)
	conv, err := f.Store.EnsureConversation(ctx, other.ID, "other", "Invoice")
	require.NoError(t, err)
	add := func() int64 {
		t.Helper()
		msg := storetest.NewMessage(other.ID, conv).Build()
		msg.RFC822MessageID = sql.NullString{String: "invoice@example.test", Valid: true}
		id, err := f.Store.UpsertMessage(msg)
		require.NoError(t, err)
		return id
	}
	_, err = f.Store.MergeDuplicates(ctx, add(), []int64{add()}, "batch-local")
	require.NoError(t, err)
	require.ErrorContains(t, f.Store.RemoveSource(f.Source.ID), "msgvault deduplicate --undo batch-local")
}

func TestRemoveSourceNamesEveryHiddenBatch(t *testing.T) {
	f := storetest.New(t)
	ctx := t.Context()
	other, err := f.Store.GetOrCreateSource("gmail", "other@example.test")
	require.NoError(t, err)
	conv, err := f.Store.EnsureConversation(ctx, other.ID, "other", "Invoice")
	require.NoError(t, err)
	hide := func(kept int64, messageID, raw, batch string) {
		t.Helper()
		msg := storetest.NewMessage(other.ID, conv).Build()
		msg.RFC822MessageID = sql.NullString{String: messageID, Valid: messageID != ""}
		hidden, err := f.Store.UpsertMessage(msg)
		require.NoError(t, err)
		if raw != "" {
			require.NoError(t, f.Store.UpsertMessageRaw(hidden, []byte(raw)))
		}
		_, err = f.Store.MergeDuplicates(ctx, kept, []int64{hidden}, batch)
		require.NoError(t, err)
	}
	archived := newRFC822Message(t, f, "one", "<one@example.test>")
	hide(archived, "one@example.test", "", "batch-c")
	hide(newRFC822Message(t, f, "two", "<two@example.test>"), "two@example.test", "", "batch-a")
	const raw = "Subject: Invoice\n\nBody"
	kept := newRFC822Message(t, f, "three", "")
	require.NoError(t, f.Store.UpsertMessageRaw(kept, []byte(raw)))
	hide(kept, "", raw, "batch-b")
	hide(kept, "", raw, "batch-d")
	setDeletedFromSource(ctx, f, kept)
	setDeletedFromSource(ctx, f, archived)

	require.EqualError(t, f.Store.CheckSourceRemovalAllowedContext(ctx, f.Source.ID),
		"deduplicate hid copies of this account's messages in other accounts\n"+
			"To make those copies visible again, run:\n"+
			"  msgvault deduplicate --undo batch-a --undo batch-b --undo batch-c --undo batch-d\n"+
			"Then remove this account again")
	for _, batch := range []string{"batch-a", "batch-b", "batch-c", "batch-d"} {
		_, err := f.Store.UndoDedup(ctx, batch)
		require.NoError(t, err)
	}
	require.NoError(t, f.Store.RemoveSource(f.Source.ID))
}

func TestRemoveSourceHiddenCopiesWithDifferentStoredID(t *testing.T) {
	const raw = "Message-ID: <invoice@example.test>\r\n\r\nBody"
	for name, stored := range map[string]string{"missing": "", "conflicting": "unrelated@example.test"} {
		t.Run(name, func(t *testing.T) {
			f := storetest.New(t)
			ctx := t.Context()
			kept := newRFC822Message(t, f, "kept", stored)
			require.NoError(t, f.Store.UpsertMessageRaw(kept, []byte(raw)))
			other, err := f.Store.GetOrCreateSource("gmail", "other@example.test")
			require.NoError(t, err)
			conv, err := f.Store.EnsureConversation(ctx, other.ID, "other", "Invoice")
			require.NoError(t, err)
			hidden, err := f.Store.UpsertMessage(storetest.NewMessage(other.ID, conv).Build())
			require.NoError(t, err)
			// Content deduplication ignores line breaks at the end of text mail.
			require.NoError(t, f.Store.UpsertMessageRaw(hidden, []byte(raw+"\r\n")))
			_, err = f.Store.MergeDuplicates(ctx, kept, []int64{hidden}, "batch-content")
			require.NoError(t, err)
			require.ErrorContains(t, f.Store.RemoveSource(f.Source.ID), "msgvault deduplicate --undo batch-content")
		})
	}
}

func TestStore_GetAllRawMIMECandidatesExcludesNonMIMEFormats(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)

	mimeID := newRFC822Message(t, f, "email-mime", "")
	require.NoError(f.Store.UpsertMessageRawWithFormat(mimeID, []byte("Subject: Mail\r\n\r\nBody"), "mime"))

	for _, format := range []string{"gvoice_html", "ics", "beeper_json", "whatsapp_json"} {
		id := newRFC822Message(t, f, "non-mime-"+format, "")
		require.NoError(f.Store.UpsertMessageRawWithFormat(id, []byte("shared payload"), format))
	}

	candidates, err := f.Store.GetAllRawMIMECandidates(t.Context(), f.Source.ID)
	require.NoError(err)
	require.Len(candidates, 1)
	assert.Equal(mimeID, candidates[0].ID)
}

func TestStore_DedupSentAndDraftEvidenceAcrossPasses(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	ctx := t.Context()

	const mid = "evidence-group@example.test"
	raw := []byte("Subject: Evidence\r\n\r\nBody")
	addRow := func(srcMsgID string) int64 {
		id := newRFC822Message(t, f, srcMsgID, mid)
		require.NoError(f.Store.UpsertMessageRawWithFormat(id, raw, "mime"))
		return id
	}
	addLabel := func(msgID int64, name string) {
		lid, err := f.Store.EnsureLabel(ctx, f.Source.ID, name, name, "user")
		require.NoError(err)
		require.NoError(f.Store.LinkMessageLabel(ctx, msgID, lid))
	}

	// 1. Saved IMAP Sent-folder history with no Sent label counts as sent.
	archivedSentID := addRow("imap-sent-origin")
	require.NoError(f.Store.SetMessageMetadata(archivedSentID, sql.NullString{
		String: `{"imap_content_origin":"sent"}`, Valid: true,
	}))

	// 2. Explicitly unsent row stays a draft and never counts as sent even with saved sent origin.
	explicitUnsentID := addRow("explicit-unsent-with-sent-origin")
	require.NoError(f.Store.SetMessageMetadata(explicitUnsentID, sql.NullString{
		String: `{"imap_content_origin":"sent"}`, Valid: true,
	}))
	_, err := f.Store.DB().ExecContext(ctx, f.Store.Rebind(`UPDATE messages SET is_sent = FALSE WHERE id = ?`), explicitUnsentID)
	require.NoError(err)

	// 3. Moved IMAP draft retains draft status via saved drafts origin.
	movedDraftID := addRow("imap-moved-draft")
	require.NoError(f.Store.SetMessageMetadata(movedDraftID, sql.NullString{
		String: `{"imap_content_origin":"drafts"}`, Valid: true,
	}))

	// 4. Nested Sent Mail folder with inherited Drafts label counts as sent, not draft.
	nestedSentID := addRow("nested-sent-mail")
	addLabel(nestedSentID, "[Gmail]/Sent Mail")
	addLabel(nestedSentID, "Drafts")

	want := map[int64]struct {
		hasSent bool
		isDraft bool
	}{
		archivedSentID:   {hasSent: true, isDraft: false},
		explicitUnsentID: {hasSent: false, isDraft: true},
		movedDraftID:     {hasSent: false, isDraft: true},
		nestedSentID:     {hasSent: true, isDraft: false},
	}

	rows, err := f.Store.GetDuplicateGroupMessages(mid, f.Source.ID)
	require.NoError(err)
	require.Len(rows, len(want))
	for _, r := range rows {
		exp := want[r.ID]
		assert.Equal(exp.hasSent, r.HasSentLabel, "message-id row %d HasSentLabel", r.ID)
		assert.Equal(exp.isDraft, r.IsDraft, "message-id row %d IsDraft", r.ID)
	}

	candidates, err := f.Store.GetAllRawMIMECandidates(ctx, f.Source.ID)
	require.NoError(err)
	require.Len(candidates, len(want))
	for _, c := range candidates {
		exp := want[c.ID]
		assert.Equal(exp.hasSent, c.HasSentLabel, "content-hash candidate %d HasSentLabel", c.ID)
		assert.Equal(exp.isDraft, c.IsDraft, "content-hash candidate %d IsDraft", c.ID)
	}
}
