package repaircmd

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/gcal"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/textutil"
)

func TestRepairDisplayNamesBumpsParticipantRevisionWithTheRepair(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	testutil.SkipIfPostgres(t,
		"inserts invalid UTF-8 bytes into a TEXT column; PostgreSQL rejects them")
	st := testutil.NewTestStore(t)

	_, err := st.DB().ExecContext(t.Context(), `
		INSERT INTO participants (email_address, display_name)
		VALUES (?, ?)
	`, "repair-display@example.com", "Repair\xffName")
	require.NoError(err)
	before, err := st.ParticipantDisplayNameRevision()
	require.NoError(err)

	stats := &repairStats{}
	require.NoError(repairDisplayNames(t.Context(), st, stats, slog.New(slog.DiscardHandler)))
	after, err := st.ParticipantDisplayNameRevision()
	require.NoError(err)
	assert.Equal(before+1, after,
		"the participant repair and its cache revision must commit together")

	var repaired string
	require.NoError(st.DB().QueryRowContext(t.Context(), `
		SELECT display_name FROM participants
		WHERE email_address = ?
	`, "repair-display@example.com").Scan(&repaired))
	assert.True(utf8.ValidString(repaired))
}

// TestRepairEncoding_NoScanErrors verifies that normal data produces
// zero skipped rows.
func TestRepairEncoding_NoScanErrors(t *testing.T) {
	require := require.New(t)
	st := testutil.NewTestStore(t)

	stats := &repairStats{}

	_, err := repairMessageFields(t.Context(), st, stats, slog.New(slog.DiscardHandler))
	require.NoError(err, "repairMessageFields")
	require.NoError(repairDisplayNames(t.Context(), st, stats, slog.New(slog.DiscardHandler)), "repairDisplayNames")
	require.NoError(repairOtherStrings(t.Context(), st, stats, slog.New(slog.DiscardHandler)), "repairOtherStrings")

	assert.Zero(t, stats.skippedRows, "skippedRows should be 0 for valid data")
}

func TestRepairEncodingPreservesAndReportsInvalidMessageIDs(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	testutil.SkipIfPostgres(t,
		"inserts invalid UTF-8 bytes into a TEXT column; PostgreSQL rejects them")
	st := testutil.NewTestStore(t)
	db := st.DB()

	_, err := db.ExecContext(t.Context(), `INSERT INTO sources
		(id, source_type, identifier, created_at, updated_at)
		VALUES (1, 'test', 'test@example.com', datetime('now'), datetime('now'))`)
	require.NoError(err, "insert source")
	_, err = db.ExecContext(t.Context(), `INSERT INTO conversations
		(id, source_id, source_conversation_id, conversation_type, title, created_at, updated_at)
		VALUES (1, 1, 'conv-1', 'email_thread', 'title', datetime('now'), datetime('now'))`)
	require.NoError(err, "insert conversation")
	messageIDs := []string{"broken-\xff@example.test", "broken-\xfe@example.test", "broken-\uFFFD@example.test"}
	for i, messageID := range messageIDs {
		_, err = db.ExecContext(t.Context(), `INSERT INTO messages
			(id, conversation_id, source_id, source_message_id, rfc822_message_id,
			 message_type, sent_at, size_estimate)
			VALUES (?, 1, 1, ?, ?, 'email', datetime('now'), 1000)`,
			i+1, strconv.Itoa(i+1), messageID)
		require.NoError(err, "insert message")
	}

	warnings, err := os.CreateTemp(t.TempDir(), "stderr")
	require.NoError(err)
	old := os.Stderr
	t.Cleanup(func() { os.Stderr = old })
	os.Stderr = warnings
	reembedNeededIDs, err := repairEncoding(t.Context(), st, slog.New(slog.DiscardHandler))
	os.Stderr = old
	require.NoError(warnings.Close())
	data, readErr := os.ReadFile(warnings.Name())
	require.NoError(readErr)
	stderr := string(data)
	require.NoError(err, "repair encoding")
	for i, messageID := range messageIDs {
		var got string
		require.NoError(db.QueryRowContext(t.Context(), `SELECT rfc822_message_id FROM messages WHERE id = ?`, i+1).Scan(&got))
		assert.Equal(messageID, got, "repair must preserve distinct identifiers")
	}
	assert.Contains(stderr, "2 RFC 822 Message-ID")
	assert.Contains(stderr, "left unchanged")
	assert.Empty(reembedNeededIDs, "Message-ID does not feed the message embedder")
}

// TestRepairMessageFields_ReembedNeededIDsAndHiddenTextFlag guards the re-embedding
// hook: when any field that feeds the embedder (subject, body_text,
// body_html) is repaired, the affected message id must appear in the
// returned slice so the caller can mark it for re-embedding via
// ResetEmbedGen (embed_gen -> NULL), which the scan-and-fill worker then
// re-picks up. Snippet-only repairs must NOT appear because the embedder
// doesn't read snippet. Repaired HTML must also refresh the hidden-text flag.
func TestRepairMessageFields_ReembedNeededIDsAndHiddenTextFlag(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	testutil.SkipIfPostgres(t, "inserts invalid UTF-8 bytes into TEXT columns; SQLite stores them permissively, PG rejects with invalid_text_representation")
	st := testutil.NewTestStore(t)
	db := st.DB()

	// Force multiple pages on a single connection. Neither the raw lookup
	// nor the write can borrow a second connection while the scan is open.
	db.SetMaxOpenConns(1)
	oldBatchSize := repairEncodingBatchSize
	repairEncodingBatchSize = 2
	t.Cleanup(func() { repairEncodingBatchSize = oldBatchSize })

	// Insert a source and conversation so FKs are satisfied.
	_, err := db.ExecContext(
		t.Context(),
		`INSERT INTO sources (id, source_type, identifier, created_at, updated_at)
		 VALUES (1, 'test', 'test@example.com', datetime('now'), datetime('now'))`)
	require.NoError(err, "insert source")
	_, err = db.ExecContext(
		t.Context(),
		`INSERT INTO conversations (id, source_id, source_conversation_id, conversation_type, title, created_at, updated_at)
		 VALUES (1, 1, 'conv-1', 'email_thread', 'title', datetime('now'), datetime('now'))`)
	require.NoError(err, "insert conversation")

	// Message 10: subject has invalid UTF-8 → subject is repaired
	//             (embedder reads subject, so must be re-enqueued).
	// Message 20: body_text has invalid UTF-8 → body is repaired.
	// Message 30: body_html has invalid UTF-8 → body is repaired.
	// Message 40: only snippet has invalid UTF-8 → snippet-only repair
	//             must NOT be in the re-enqueue list (not embedded).
	// Message 50: all fields clean → nothing repaired.
	inserts := []struct {
		id       int64
		subject  string
		bodyText string
		bodyHTML string
		snippet  string
	}{
		{10, "subj\x80bad", "clean body", "", "clean snippet"},
		{20, "clean subject", "body\xFEbad", "", "snip"},
		{30, "clean subject", "", "<div hidden>body\xFFbad</div>", "snip"},
		{40, "clean subject", "clean body", "", "snip\x81bad"},
		{50, "clean subject", "clean body", "", "clean snippet"},
	}
	for _, ins := range inserts {
		_, execErr := db.ExecContext(
			t.Context(),
			`INSERT INTO messages (id, conversation_id, source_id, source_message_id,
			 message_type, subject, snippet, sent_at, size_estimate)
			 VALUES (?, 1, 1, ?, 'email', ?, ?, datetime('now'), 1000)`,
			ins.id, fmt.Sprintf("src-%d", ins.id), ins.subject, ins.snippet)
		require.NoError(execErr, "insert message %d", ins.id)
		_, execErr = db.ExecContext(
			t.Context(),
			`INSERT INTO message_bodies (message_id, body_text, body_html) VALUES (?, ?, ?)`,
			ins.id, ins.bodyText, ins.bodyHTML)
		require.NoError(execErr, "insert body %d", ins.id)
	}

	stats := &repairStats{}
	ids, err := repairMessageFields(t.Context(), st, stats, slog.New(slog.DiscardHandler))
	require.NoError(err, "repairMessageFields")
	var hidden bool
	require.NoError(db.QueryRowContext(t.Context(), `SELECT hidden_text_present FROM messages WHERE id = 30`).Scan(&hidden))
	assert.True(hidden, "repaired HTML must refresh the stored flag")

	gotSet := map[int64]bool{}
	for _, id := range ids {
		gotSet[id] = true
	}
	for _, want := range []int64{10, 20, 30} {
		assert.True(gotSet[want], "msg %d missing from reembedNeededIDs, got: %v", want, ids)
	}
	assert.False(gotSet[40], "msg 40 (snippet-only repair) must NOT be in reembedNeededIDs, got: %v", ids)
	assert.False(gotSet[50], "msg 50 (no repair) must NOT be in reembedNeededIDs, got: %v", ids)
}

func TestRepairMessageFieldsByteLimit(t *testing.T) {
	oldLimit := repairEncodingMaxBatchBytes
	repairEncodingMaxBatchBytes = 10
	t.Cleanup(func() { repairEncodingMaxBatchBytes = oldLimit })

	for _, tc := range []struct {
		name              string
		damaged, original []string
	}{
		// The last two fields exceed the budget together only on the
		// indicated side of MIME recovery. The first message is oversized.
		{"scan", []string{"longer than limit\xff", "damaged\xff", "bad\xff"}, []string{"A", "B", "C"}},
		{"write", []string{"\xff", "\xff", "\xff"}, []string{"Longer than the limit", "Recovered", "Last"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			st := testutil.NewSQLiteTestStore(t)
			src, err := st.GetOrCreateSourceContext(ctx, "gmail", "repair@example.com")
			require.NoError(t, err)
			convID, err := st.EnsureConversation(ctx, src.ID, "thread", "Thread")
			require.NoError(t, err)

			for i, subject := range tc.original {
				id := i + 1
				_, err := st.DB().ExecContext(ctx, `INSERT INTO messages
					(id, conversation_id, source_id, source_message_id, message_type, subject)
					VALUES (?, ?, ?, ?, 'email', ?)`, id, convID, src.ID, strconv.Itoa(id), tc.damaged[i])
				require.NoError(t, err)
				raw := []byte("Subject: " + subject + "\r\n\r\nBody")
				require.NoError(t, st.UpsertMessageRawWithFormatContext(ctx, int64(id), raw, "mime"))
			}
			_, err = st.DB().ExecContext(ctx, `CREATE TRIGGER fail_last BEFORE UPDATE OF subject ON messages
				WHEN OLD.id = 3 BEGIN SELECT RAISE(ABORT, 'last write failed'); END`)
			require.NoError(t, err)

			ids, err := repairMessageFields(ctx, st, &repairStats{}, slog.New(slog.DiscardHandler))
			require.ErrorContains(t, err, "last write failed")
			assert.Equal(t, []int64{1, 2}, ids)
			for i, want := range []string{tc.original[0], tc.original[1], tc.damaged[2]} {
				var subject string
				require.NoError(t, st.DB().QueryRowContext(ctx, "SELECT subject FROM messages WHERE id = ?", i+1).Scan(&subject))
				assert.Equal(t, want, subject)
			}
		})
	}
}

// TestRepairOtherStrings_FixesNewColumns verifies that repairOtherStrings
// repairs invalid UTF-8 in source_conversation_id, email_address, and domain.
func TestRepairOtherStrings_FixesNewColumns(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	testutil.SkipIfPostgres(t, "inserts invalid UTF-8 bytes into TEXT columns; SQLite stores them permissively, PG rejects with invalid_text_representation")
	st := testutil.NewTestStore(t)
	db := st.DB()

	// Insert a source so foreign key constraints are satisfied.
	_, err := db.ExecContext(
		t.Context(),
		`INSERT INTO sources (id, source_type, identifier, created_at, updated_at)
		 VALUES (1, 'test', 'test@example.com', datetime('now'), datetime('now'))`,
	)
	require.NoError(err, "insert source")

	// Insert conversation with invalid UTF-8 in source_conversation_id.
	_, err = db.ExecContext(
		t.Context(),
		`INSERT INTO conversations (id, source_id, source_conversation_id, conversation_type, title, created_at, updated_at)
		 VALUES (1, 1, ?, 'email_thread', 'valid title', datetime('now'), datetime('now'))`,
		"conv-\x80\x81\x82",
	)
	require.NoError(err, "insert conversation")

	// Insert participant with invalid UTF-8 in email_address and domain.
	_, err = db.ExecContext(
		t.Context(),
		`INSERT INTO participants (id, email_address, domain, created_at, updated_at)
		 VALUES (1, ?, ?, datetime('now'), datetime('now'))`,
		"user\xFE@example.com", "example\xFF.com",
	)
	require.NoError(err, "insert participant")

	stats := &repairStats{}
	require.NoError(repairOtherStrings(t.Context(), st, stats, slog.New(slog.DiscardHandler)), "repairOtherStrings")

	assert.Equal(1, stats.convSourceIDs, "convSourceIDs")
	assert.Equal(1, stats.emailAddrs, "emailAddrs")
	assert.Equal(1, stats.domains, "domains")
}

func TestRepairConversationPreviews_RestoresPreviewStrandedByEarlierRepair(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	testutil.SkipIfPostgres(t, "inserts invalid UTF-8 bytes into TEXT columns; PostgreSQL rejects them")
	st := testutil.NewTestStore(t)
	db := st.DB()

	broken := strings.Repeat("a", 198) + "\xe2\x80"
	want := strings.Repeat("a", 198)
	_, err := db.ExecContext(t.Context(), `INSERT INTO sources
		(id, source_type, identifier, created_at, updated_at)
		VALUES (1, ?, 'alice@example.com/primary', datetime('now'), datetime('now'))`, gcal.SourceType)
	require.NoError(err, "insert source")
	_, err = db.ExecContext(t.Context(), `INSERT INTO conversations
		(id, source_id, source_conversation_id, conversation_type, title, last_message_preview, created_at, updated_at)
		VALUES (1, 1, 'calendar-conversation', ?, 'Calendar', ?, datetime('now'), datetime('now'))`,
		gcal.ConversationType, broken)
	require.NoError(err, "insert conversation with stranded preview")
	_, err = db.ExecContext(t.Context(), `INSERT INTO messages
		(id, conversation_id, source_id, source_message_id, message_type, snippet, sent_at, size_estimate)
		VALUES (10, 1, 1, 'repair-10', ?, ?, datetime('now'), 1000)`,
		gcal.MessageTypeCalendarEvent, want)
	require.NoError(err, "insert previously repaired message")

	stats := &repairStats{}
	require.NoError(repairConversationPreviews(t.Context(), st, stats, slog.New(slog.DiscardHandler)), "repair stranded conversation preview")
	var got string
	require.NoError(db.QueryRowContext(t.Context(), `SELECT last_message_preview FROM conversations WHERE id = 1`).Scan(&got),
		"read repaired conversation preview")
	assert.Equal(want, got, "preview is rederived from the previously repaired latest message")
	assert.Equal(1, stats.convPreviews, "convPreviews")

	require.NoError(repairConversationPreviews(t.Context(), st, stats, slog.New(slog.DiscardHandler)), "rerun preview repair")
	assert.Equal(1, stats.convPreviews, "rerun is idempotent")
}

func TestRepairConversationPreviews_UsesLatestMessageAfterCollidingRepairs(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	testutil.SkipIfPostgres(t, "inserts invalid UTF-8 bytes into TEXT columns; PostgreSQL rejects them")
	st := testutil.NewTestStore(t)
	db := st.DB()

	broken := strings.Repeat("c", 198) + "\xe2\x80"
	calendarBody := strings.Repeat("c", 198) + "\u2014after-boundary"
	_, err := db.ExecContext(t.Context(), `INSERT INTO sources
		(id, source_type, identifier, created_at, updated_at)
		VALUES (1, ?, 'alice@example.com/primary', datetime('now'), datetime('now'))`, gcal.SourceType)
	require.NoError(err, "insert source")
	_, err = db.ExecContext(t.Context(), `INSERT INTO conversations
		(id, source_id, source_conversation_id, conversation_type, title, last_message_preview, created_at, updated_at)
		VALUES (1, 1, 'calendar-conversation', ?, 'Calendar', ?, datetime('now'), datetime('now'))`,
		gcal.ConversationType, broken)
	require.NoError(err, "insert conversation")
	_, err = db.ExecContext(t.Context(), `INSERT INTO messages
		(id, conversation_id, source_id, source_message_id, message_type, snippet, sent_at, size_estimate)
		VALUES (10, 1, 1, 'older-generic', 'email', ?, datetime('now'), 1000),
		       (20, 1, 1, 'latest-calendar', ?, ?, datetime('now', '+1 minute'), 1000)`,
		broken, gcal.MessageTypeCalendarEvent, broken)
	require.NoError(err, "insert colliding damaged snippets")
	_, err = db.ExecContext(t.Context(), `INSERT INTO message_bodies (message_id, body_text)
		VALUES (10, 'generic body'), (20, ?)`, calendarBody)
	require.NoError(err, "insert message bodies")

	stats := &repairStats{}
	_, err = repairMessageFields(t.Context(), st, stats, slog.New(slog.DiscardHandler))
	require.NoError(err, "repair colliding message snippets")
	require.NoError(repairConversationPreviews(t.Context(), st, stats, slog.New(slog.DiscardHandler)), "repair conversation preview")

	var older, latest, preview string
	require.NoError(db.QueryRowContext(t.Context(), `SELECT snippet FROM messages WHERE id = 10`).Scan(&older), "read older snippet")
	require.NoError(db.QueryRowContext(t.Context(), `SELECT snippet FROM messages WHERE id = 20`).Scan(&latest), "read latest snippet")
	require.NoError(db.QueryRowContext(t.Context(), `SELECT last_message_preview FROM conversations WHERE id = 1`).Scan(&preview),
		"read conversation preview")
	assert.Equal(textutil.EnsureUTF8(broken), older, "generic repair keeps its existing behavior")
	assert.Equal(strings.Repeat("c", 198), latest, "calendar repair uses canonical body")
	assert.Equal(latest, preview, "conversation preview follows the latest message after all repairs")
}

func TestRepairMessageFields_RegeneratesOnlyInvalidCalendarSnippetFromCanonicalBody(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	testutil.SkipIfPostgres(t, "inserts invalid UTF-8 bytes into TEXT columns; PostgreSQL rejects them")
	st := testutil.NewTestStore(t)
	db := st.DB()

	_, err := db.ExecContext(t.Context(), `INSERT INTO sources (id, source_type, identifier, created_at, updated_at)
		VALUES (1, ?, 'alice@example.com/primary', datetime('now'), datetime('now')),
		       (2, 'gmail', 'alice@example.com', datetime('now'), datetime('now'))`, gcal.SourceType)
	require.NoError(err, "insert sources")
	_, err = db.ExecContext(t.Context(), `INSERT INTO conversations
		(id, source_id, source_conversation_id, conversation_type, title, created_at, updated_at)
		VALUES (1, 1, 'calendar-conversation', ?, 'Calendar', datetime('now'), datetime('now')),
		       (2, 2, 'email-conversation', 'email_thread', 'Email', datetime('now'), datetime('now'))`,
		gcal.ConversationType)
	require.NoError(err, "insert conversations")

	canonicalBody := strings.Repeat("a", 198) + "\u2014after-boundary"
	bodyPtr := func(value string) *string { return &value }
	rows := []struct {
		id           int64
		conversation int64
		source       int64
		messageType  string
		snippet      string
		body         *string
	}{
		{10, 1, 1, gcal.MessageTypeCalendarEvent, strings.Repeat("a", 198) + "\xe2\x80", &canonicalBody},
		{20, 2, 2, "email", "mail\xff", bodyPtr("email canonical body")},
		{30, 1, 1, gcal.MessageTypeCalendarEvent, "missing\xff", nil},
		{40, 1, 1, gcal.MessageTypeCalendarEvent, "invalid-body\xff", bodyPtr("body\xff")},
		{50, 1, 1, gcal.MessageTypeCalendarEvent, "keep existing preview", &canonicalBody},
		{60, 1, 1, gcal.MessageTypeCalendarEvent, strings.Repeat("a", 198) + "\xe2", &canonicalBody},
		{70, 1, 1, gcal.MessageTypeCalendarEvent, strings.Repeat("b", 198) + "\xe2\x80", &canonicalBody},
	}
	for _, row := range rows {
		_, execErr := db.ExecContext(t.Context(), `INSERT INTO messages
			(id, conversation_id, source_id, source_message_id, message_type, snippet, sent_at, size_estimate)
			VALUES (?, ?, ?, ?, ?, ?, datetime('now'), 1000)`,
			row.id, row.conversation, row.source, fmt.Sprintf("repair-%d", row.id), row.messageType, row.snippet)
		require.NoError(execErr, "insert message %d", row.id)
		if row.body != nil {
			_, execErr = db.ExecContext(t.Context(), `INSERT INTO message_bodies (message_id, body_text) VALUES (?, ?)`, row.id, *row.body)
			require.NoError(execErr, "insert body %d", row.id)
		}
	}
	_, err = db.ExecContext(t.Context(), `UPDATE messages SET sent_at = datetime('now', '+1 minute') WHERE id = 10`)
	require.NoError(err, "make repaired calendar message the conversation's latest")
	_, err = db.ExecContext(t.Context(), `UPDATE conversations SET last_message_preview = ? WHERE id = 1`, rows[0].snippet)
	require.NoError(err, "store copied damaged calendar preview")
	_, err = db.ExecContext(t.Context(), `UPDATE conversations SET last_message_preview = 'sibling sentinel' WHERE id = 2`)
	require.NoError(err, "store unrelated conversation preview")

	stats := &repairStats{}
	reembedNeededIDs, err := repairMessageFields(t.Context(), st, stats, slog.New(slog.DiscardHandler))
	require.NoError(err, "repair message fields")
	require.NoError(repairConversationPreviews(t.Context(), st, stats, slog.New(slog.DiscardHandler)), "repair copied conversation preview")

	got := make(map[int64]string)
	resultRows, err := db.QueryContext(t.Context(), `SELECT id, snippet FROM messages WHERE id IN (10, 20, 30, 40, 50, 60, 70)`)
	require.NoError(err, "query repaired snippets")
	defer func() { assert.NoError(resultRows.Close()) }()
	for resultRows.Next() {
		var id int64
		var snippet string
		require.NoError(resultRows.Scan(&id, &snippet), "scan repaired snippet")
		got[id] = snippet
	}
	require.NoError(resultRows.Err(), "iterate repaired snippets")

	assert.Equal(strings.Repeat("a", 198), got[10], "calendar snippet derives from intact canonical body")
	assert.Equal(textutil.EnsureUTF8("mail\xff"), got[20], "non-calendar snippet retains generic repair")
	assert.Equal(textutil.EnsureUTF8("missing\xff"), got[30], "missing calendar body retains generic repair")
	assert.Equal(textutil.EnsureUTF8("invalid-body\xff"), got[40], "invalid calendar body retains generic repair")
	assert.Equal("keep existing preview", got[50], "valid calendar snippet is not backfilled")
	assert.Equal(textutil.EnsureUTF8(strings.Repeat("a", 198)+"\xe2"), got[60],
		"wrong-length calendar snippet retains generic repair")
	assert.Equal(textutil.EnsureUTF8(strings.Repeat("b", 198)+"\xe2\x80"), got[70],
		"200-byte non-prefix calendar snippet retains generic repair")
	var conversationPreview string
	require.NoError(db.QueryRowContext(t.Context(), `SELECT last_message_preview FROM conversations WHERE id = 1`).Scan(&conversationPreview),
		"read repaired conversation preview")
	assert.Equal(strings.Repeat("a", 198), conversationPreview,
		"copied conversation preview follows the repaired latest message")
	require.NoError(db.QueryRowContext(t.Context(), `SELECT last_message_preview FROM conversations WHERE id = 2`).Scan(&conversationPreview),
		"read unrelated conversation preview")
	assert.Equal("sibling sentinel", conversationPreview,
		"repair does not overwrite a preview that is not the damaged snippet")
	for id, snippet := range got {
		assert.True(utf8.ValidString(snippet), "message %d snippet must be valid UTF-8", id)
	}
	assert.Equal(6, stats.snippets, "only invalid snippets count as repaired")
	assert.Equal(1, stats.convPreviews, "only the copied invalid conversation preview is repaired")
	assert.Contains(reembedNeededIDs, int64(40), "invalid body repair still requests re-embedding")
	assert.NotContains(reembedNeededIDs, int64(10), "snippet-only regeneration does not request re-embedding")
}

// TestRepairOtherStrings_RefreshesOwnershipAtomicallyPerBatch checks that each
// batch advances the identity revision. A later scan can't rediscover emails
// that a previous batch already rewrote as valid UTF-8.
func TestRepairOtherStrings_RefreshesOwnershipAtomicallyPerBatch(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	testutil.SkipIfPostgres(t, "inserts invalid UTF-8 bytes into TEXT columns; SQLite stores them permissively, PG rejects with invalid_text_representation")
	st := testutil.NewTestStore(t)
	db := st.DB()

	oldBatchSize := repairEncodingBatchSize
	repairEncodingBatchSize = 2
	t.Cleanup(func() { repairEncodingBatchSize = oldBatchSize })

	const broken = 3
	for i := range broken {
		_, err := db.ExecContext(t.Context(),
			`INSERT INTO participants (email_address) VALUES (?)`, fmt.Sprintf("user%d\xFE@example.com", i))
		require.NoError(err, "seed broken participant emails")
	}

	revisionBefore, err := st.AccountIdentityRevision()
	require.NoError(err)
	stats := &repairStats{}
	require.NoError(repairOtherStrings(t.Context(), st, stats, slog.New(slog.DiscardHandler)), "repairOtherStrings")
	assert.Equal(broken, stats.emailAddrs)

	revisionAfter, err := st.AccountIdentityRevision()
	require.NoError(err)
	assert.Equal(revisionBefore+2, revisionAfter,
		"each committed batch must advance the revision with its rewrite")

	var stillBroken int
	require.NoError(db.QueryRowContext(
		t.Context(),
		`SELECT COUNT(*) FROM participants
		 WHERE email_address LIKE '%' || CAST(x'FE' AS TEXT) || '%'`,
	).Scan(&stillBroken))
	assert.Zero(stillBroken, "every seeded email must be repaired")
}

// cancelAfterRepairCommit cancels the run at the first database call that
// checks the context once the first repair batch is visible from another
// connection. The cancel then lands right after a real commit, with the real
// archive schema and no production hook.
type cancelAfterRepairCommit struct {
	context.Context

	cancel context.CancelFunc
	probe  *sql.DB
	bad    string
}

func (c cancelAfterRepairCommit) Done() <-chan struct{} {
	var unrepaired int
	// Done has no context parameter; this probe only decides when to cancel.
	err := c.probe.QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM messages WHERE id <= 5 AND subject = ?`, c.bad).Scan(&unrepaired)
	if err == nil && unrepaired == 0 {
		c.cancel()
	}
	return c.Context.Done()
}

func TestRepairEncodingCancelledAfterCommittedBatchResetsEmbeddings(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	oldBatchSize := repairEncodingBatchSize
	repairEncodingBatchSize = 5
	t.Cleanup(func() { repairEncodingBatchSize = oldBatchSize })
	tmpDir := t.TempDir()
	cfg := &config.Config{HomeDir: tmpDir, Data: config.DataConfig{DataDir: tmpDir}}
	dbPath := cfg.DatabaseDSN()
	st := testutil.NewSQLiteTestStoreAt(t, dbPath)
	db := st.DB()
	_, err := db.ExecContext(t.Context(), `INSERT INTO sources (id, source_type, identifier, created_at, updated_at)
		VALUES (1, 'test', 'owner@example.com', datetime('now'), datetime('now'))`)
	require.NoError(err)
	_, err = db.ExecContext(t.Context(), `INSERT INTO conversations
		(id, source_id, source_conversation_id, conversation_type, title, created_at, updated_at)
		VALUES (1, 1, 'conv-1', 'email_thread', 'title', datetime('now'), datetime('now'))`)
	require.NoError(err)
	// Messages 1-5 fill one repair batch, which commits before the
	// message pass ends.
	_, err = db.ExecContext(t.Context(), `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 5)
		INSERT INTO messages (id, conversation_id, source_id, source_message_id,
			message_type, subject, sent_at, size_estimate, embed_gen)
		SELECT i, 1, 1, 'src-' || i, 'email', ?, datetime('now'), 1000, 1 FROM n`, "subj\x80bad")
	require.NoError(err)
	_, err = db.ExecContext(t.Context(), `INSERT INTO messages (id, conversation_id, source_id, source_message_id,
			message_type, subject, sent_at, size_estimate, embed_gen)
		VALUES (6, 1, 1, 'src-6', 'email', 'clean subject', datetime('now'), 1000, 1)`)
	require.NoError(err)
	require.NoError(st.Close())

	probe, err := store.Open(dbPath)
	require.NoError(err)
	defer func() { assert.NoError(probe.Close()) }()
	runCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ctx := cancelAfterRepairCommit{Context: runCtx, cancel: cancel, probe: probe.DB(), bad: "subj\x80bad"}
	rt := localRuntime(cfg)
	require.ErrorIs(rt.RepairEncoding(ctx), context.Canceled)

	st, err = store.Open(dbPath)
	require.NoError(err)
	defer func() { assert.NoError(st.Close()) }()
	var unrepaired int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages
		WHERE id <= 5 AND subject = ?`, "subj\x80bad").Scan(&unrepaired))
	require.Zero(unrepaired, "the cancel must land after the first repair batch commits")
	var repairedStillEmbedded int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages
		WHERE id <= 5 AND embed_gen IS NOT NULL`).Scan(&repairedStillEmbedded))
	assert.Zero(repairedStillEmbedded, "committed repairs must be marked for re-embedding")
	var unrepairedGen sql.NullInt64
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT embed_gen FROM messages WHERE id = 6`).Scan(&unrepairedGen))
	assert.Equal(sql.NullInt64{Int64: 1, Valid: true}, unrepairedGen, "an unrepaired message keeps its embedding")
}
