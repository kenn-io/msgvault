package cmd

import (
	"bytes"
	"database/sql"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/imessage"
	"go.kenn.io/msgvault/internal/mailrecords"
	"go.kenn.io/msgvault/internal/messageimport"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestImportedRecordsCache(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	path, analytics := filepath.Join(root, "archive.db"), filepath.Join(root, "analytics")
	st := testutil.NewSQLiteTestStoreAt(t, path)
	importer := messageimport.NewImporter(st, messageimport.Hooks{})
	fields := map[string]string{"tracking_number": "00123", "carrier": "Example", "status": "in_transit", "expected_arrival_before": "2026-12-16"}
	req := messageimport.Request{
		Source: messageimport.MessageImportSource{Identifier: "dispatch", AccountEmail: "reader@example.test"},
		Message: messageimport.ImportedMessage{
			ExternalID: "status", MessageType: "shipment", Title: "Delivery",
			Conversation: messageimport.MessageImportConversation{ExternalID: "box"},
			Sender:       messageimport.MessageImportSender{Name: "Example"}, SentAt: "2026-12-12T14:00:00Z",
			Records: []mailrecords.ImportedRecord{{Type: "ParcelDelivery", Fields: fields}},
		},
	}
	snapshot, err := importer.Import(ctx, req)
	require.NoError(t, err)
	// A completed import run advances the general update counter and forces
	// a full rebuild. Exercise the journal independently, before that counter
	// advances, as when a connector is interrupted after committing a write.
	source, err := st.GetSourceByIDContext(ctx, snapshot.SourceID)
	require.NoError(t, err)
	writer := messageimport.NewWriter(st, source)
	read := func() [][]any {
		t.Helper()
		engine, err := query.NewArchiveDuckDBEngine(ctx, analytics)
		require.NoError(t, err)
		defer func() { assert.NoError(t, engine.Close()) }()
		result, err := engine.QuerySQL(ctx, `SELECT message_id, basis, carrier, tracking_number, status,
			extra->>'$.fields.expected_arrival_before.value', extra->>'$.fields.carrier.origin'
			FROM message_records WHERE kind = 'shipment'`)
		require.NoError(t, err)
		return result.Rows
	}
	refresh := func() {
		t.Helper()
		stale := cacheNeedsBuild(path, analytics)
		require.False(t, stale.FullRebuild, stale.Reason)
		require.True(t, stale.HasRelatedRowDrift, stale.Reason)
		_, err := buildCacheAuto(ctx, path, analytics)
		require.NoError(t, err)
	}
	// A title or body change also changes message facts, which can rebuild in full.
	rebuild := func() {
		t.Helper()
		_, err := buildCacheAuto(ctx, path, analytics)
		require.NoError(t, err)
	}
	_, err = buildCache(ctx, path, analytics, true)
	require.NoError(t, err)
	assert.Equal(t, [][]any{{snapshot.MessageID, "import", "Example", "00123", "in_transit", "2026-12-16", "importer"}}, read())

	// No change to title, body or event history. An ETA correction still
	// has to replace the published record, even across a timestamp race.
	fields["expected_arrival_before"] = "2026-12-18"
	fields["status"] = "out_for_delivery"
	updated, err := writer.Write(ctx, req.Message)
	require.NoError(t, err)
	require.Equal(t, snapshot.MessageID, updated.MessageID)
	_, err = st.DB().ExecContext(ctx, "UPDATE messages SET last_modified = '2000-01-01 00:00:00' WHERE id = ?", updated.MessageID)
	require.NoError(t, err)
	refresh()
	want := [][]any{{snapshot.MessageID, "import", "Example", "00123", "out_for_delivery", "2026-12-18", "importer"}}
	assert.Equal(t, want, read())
	_, err = buildCache(ctx, path, analytics, true)
	require.NoError(t, err)
	assert.Equal(t, want, read())
	req.Message.BodyText = "Your sign-in verification code is 654321"
	_, err = writer.Write(ctx, req.Message)
	require.NoError(t, err)
	rebuild()
	assert.Empty(t, read())
	req.Message.BodyText = ""
	_, err = writer.Write(ctx, req.Message)
	require.NoError(t, err)
	rebuild()
	assert.Equal(t, want, read())
	// Neither the subject nor a record value is a sign-in message alone.
	for _, claim := range []struct{ title, status string }{
		{"Your sign-in code", "654321"},
		{"Delivery", "https://example.test/reset?token=abcDEF1234567890"},
	} {
		req.Message.Title, fields["status"] = claim.title, claim.status
		_, err = writer.Write(ctx, req.Message)
		require.NoError(t, err)
		rebuild()
		assert.Empty(t, read(), claim.title)
		req.Message.Title, fields["status"] = "Delivery", "out_for_delivery"
		_, err = writer.Write(ctx, req.Message)
		require.NoError(t, err)
		rebuild()
		assert.Equal(t, want, read())
	}
	req.Message.Records = nil
	_, err = writer.Write(ctx, req.Message)
	require.NoError(t, err)
	refresh()
	assert.Empty(t, read())
}

func TestImportedRecordsCacheRetentionAndFirstBody(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	path, analytics := filepath.Join(root, "archive.db"), filepath.Join(root, "analytics")
	st := testutil.NewSQLiteTestStoreAt(t, path)
	src, err := st.GetOrCreateSource("message_import", "dispatch")
	require.NoError(t, err)
	conv, err := st.EnsureConversation(ctx, src.ID, "box", "Box")
	require.NoError(t, err)
	otherSrc, err := st.GetOrCreateSource("beeper", "beeper@example.test")
	require.NoError(t, err)

	// Insert two messages with imported_records metadata and no message_bodies row.
	insertBare := func(key, tracking string) int64 {
		t.Helper()
		id, err := st.UpsertMessage(&store.Message{
			SourceID: src.ID, ConversationID: conv, SourceMessageID: key,
			MessageType: "shipment", Subject: sql.NullString{String: "Delivery", Valid: true},
			SentAt: sql.NullTime{Time: time.Date(2026, 12, 12, 14, 0, 0, 0, time.UTC), Valid: true},
		})
		require.NoError(t, err)
		meta := fmt.Sprintf(`{"imported_records":[{"type":"ParcelDelivery","fields":{"carrier":"Example","tracking_number":%q,"status":"in_transit"}}]}`, tracking)
		require.NoError(t, st.SetMessageMetadataContext(ctx, id, sql.NullString{String: meta, Valid: true}))
		_, err = st.DB().ExecContext(ctx, `UPDATE messages SET last_modified = '2026-10-01 12:00:00' WHERE id = ?`, id)
		require.NoError(t, err)
		return id
	}
	first := insertBare("box-1", "TRK001")
	second := insertBare("box-2", "TRK002")

	var extracted []int64
	prevHook := stageMessageRecordsHook
	stageMessageRecordsHook = func(id int64) { extracted = append(extracted, id) }
	t.Cleanup(func() { stageMessageRecordsHook = prevHook })

	readIDs := func() []int64 {
		t.Helper()
		engine, err := query.NewArchiveDuckDBEngine(ctx, analytics)
		require.NoError(t, err)
		defer func() { assert.NoError(t, engine.Close()) }()
		res, err := engine.QuerySQL(ctx, `SELECT message_id FROM message_records WHERE basis = 'import' ORDER BY message_id`)
		require.NoError(t, err)
		ids := make([]int64, 0, len(res.Rows))
		for _, row := range res.Rows {
			id, ok := row[0].(int64)
			require.True(t, ok, "expected int64 message_id, got %T", row[0])
			ids = append(ids, id)
		}
		return ids
	}

	_, err = buildCache(ctx, path, analytics, true)
	require.NoError(t, err)
	assert.Equal(t, []int64{first, second}, readIDs())

	// Automatic full rebuild (unrelated account identity drift) retains
	// committed import records without re-reading unchanged imported messages.
	require.NoError(t, st.AddAccountIdentity(otherSrc.ID, "beeper@example.test", "manual"))
	staleness := cacheNeedsBuild(path, analytics)
	require.True(t, staleness.FullRebuild)
	extracted = nil
	_, err = buildCacheAuto(ctx, path, analytics)
	require.NoError(t, err)
	assert.Empty(t, extracted, "automatic full rebuild must retain committed import records")
	assert.Equal(t, []int64{first, second}, readIDs())

	// A first body row carrying a verification code, journaled as an import
	// journals it, withholds only that message, even with a past
	// last_modified timestamp.
	require.NoError(t, st.UpsertMessageBody(first, sql.NullString{String: "Your sign-in verification code is 654321", Valid: true}, sql.NullString{}))
	_, err = st.DB().ExecContext(ctx, `UPDATE messages SET last_modified = '2026-10-01 12:00:00' WHERE id = ?`, first)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(ctx, `INSERT INTO cache_related_change_journal (dataset, message_id) VALUES ('message_records', ?)`, first)
	require.NoError(t, err)
	staleness = cacheNeedsBuild(path, analytics)
	require.True(t, staleness.HasRelatedRowDrift)
	require.False(t, staleness.FullRebuild)
	extracted = nil
	_, err = buildCacheAuto(ctx, path, analytics)
	require.NoError(t, err)
	assert.Equal(t, []int64{first}, extracted)
	assert.Equal(t, []int64{second}, readIDs())

	// Adding a verification attachment filename to second withholds it too.
	_, err = st.DB().ExecContext(ctx, `INSERT INTO attachments (message_id, filename, storage_path)
		VALUES (?, 'Your sign-in verification code is 654321.pdf', 'cc/code')`, second)
	require.NoError(t, err)
	extracted = nil
	_, err = buildCacheAuto(ctx, path, analytics)
	require.NoError(t, err)
	assert.Equal(t, []int64{second}, extracted)
	assert.Empty(t, readIDs())

	// Clearing that attachment restores second, then hard-deleting second prunes it.
	_, err = st.DB().ExecContext(ctx, `DELETE FROM attachments WHERE message_id = ?`, second)
	require.NoError(t, err)
	_, err = buildCacheAuto(ctx, path, analytics)
	require.NoError(t, err)
	assert.Equal(t, []int64{second}, readIDs())

	_, err = st.DB().ExecContext(ctx, `DELETE FROM messages WHERE id = ?`, second)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(ctx, `INSERT INTO cache_related_change_journal (dataset, message_id) VALUES ('message_facts', 0)`)
	require.NoError(t, err)
	extracted = nil
	_, err = buildCacheScheduled(ctx, path, analytics, 0, func() time.Time { return time.Now().UTC() })
	require.NoError(t, err)
	assert.Empty(t, extracted)
	assert.Empty(t, readIDs())
}

func TestMailRecordsCache(t *testing.T) {
	for _, mode := range []string{"platform", "csv"} {
		t.Run(mode, func(t *testing.T) {
			if mode == "csv" {
				t.Setenv("MSGVAULT_FORCE_CSV_SNAPSHOT", "1")
			}
			testMailRecordsCache(t)
		})
	}
}

func testMailRecordsCache(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	root := t.TempDir()
	dbPath, analytics := filepath.Join(root, "archive.db"), filepath.Join(root, "analytics")
	st := testutil.NewSQLiteTestStoreAt(t, dbPath)
	source, err := st.GetOrCreateSource("gmail", "reader@example.test")
	require.NoError(t, err)
	conv, err := st.EnsureConversation(ctx, source.ID, "orders", "Orders")
	require.NoError(t, err)
	insert := func(key, messageType, subject, text, html string) int64 {
		t.Helper()
		id, err := st.UpsertMessage(&store.Message{SourceID: source.ID, ConversationID: conv, SourceMessageID: key,
			MessageType: messageType, Subject: sql.NullString{String: subject, Valid: true},
			SentAt: sql.NullTime{Time: time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC), Valid: true}})
		require.NoError(t, err)
		require.NoError(t, st.UpsertMessageBody(id, sql.NullString{String: text, Valid: true}, sql.NullString{String: html, Valid: true}))
		return id
	}
	order := `<p>Order B-42, 19.95 USD</p><script type="application/ld+json">{"@context":"https://schema.org","@type":"Order","orderNumber":"B-42","price":"19.95","priceCurrency":"USD","orderDate":"2026-09-30"}</script>`
	first := insert("first", "email", "Order", "Order B-42, 19.95 USD", order)
	insert("credential", "email", "Your sign-in verification code", "Your sign-in verification code is 654321", order)
	insert("chat", "sms", "Order", "Order B-42, 19.95 USD", order)
	oversized := `<script type="application/ld+json">{"@context":"https://schema.org","@type":"Order","orderNumber":"TOO-LARGE"}</script>`
	insert("oversized", "email", "Large order", "", oversized+strings.Repeat(" ", mailrecords.MaxHTMLBytes))
	_, err = buildCache(ctx, dbPath, analytics, true)
	require.NoError(t, err)

	read := func(statement string) [][]any {
		t.Helper()
		engine, err := query.NewArchiveDuckDBEngine(ctx, analytics)
		require.NoError(t, err)
		defer func() { assert.NoError(t, engine.Close()) }()
		result, err := engine.QuerySQL(ctx, statement)
		require.NoError(t, err)
		return result.Rows
	}
	rows := read(`SELECT message_id, kind, basis, order_number, CAST(amount AS VARCHAR), currency,
		strftime(timezone('UTC', starts_at), '%Y-%m-%d'), extra->>'$.fields.order_number.trust' FROM message_records`)
	require.Len(t, rows, 1, "credential, chat and oversized messages have no records")
	assert.Equal(t, []any{first, "order", "jsonld", "B-42", "19.9500", "USD", "2026-09-30", "untrusted_text"}, rows[0])

	// A message above the published boundary is appended without
	// re-extracting the records already published.
	second := insert("second", "email", "Order", "Order B-42, 19.95 USD", order)
	staleness := cacheNeedsBuild(dbPath, analytics)
	require.True(t, staleness.HasNew)
	require.False(t, staleness.FullRebuild)
	_, err = buildCacheAuto(ctx, dbPath, analytics)
	require.NoError(t, err)
	assert.Equal(t, [][]any{{first}, {second}}, read("SELECT message_id FROM message_records ORDER BY message_id"))

	// A local body edit is journaled, so the next refresh drops the old
	// record even when no new message arrives.
	require.NoError(t, st.UpsertMessageBody(first, sql.NullString{String: "Order B-42", Valid: true},
		sql.NullString{String: "<p>Order B-42</p>", Valid: true}))
	staleness = cacheNeedsBuild(dbPath, analytics)
	require.True(t, staleness.HasRelatedRowDrift)
	require.False(t, staleness.FullRebuild)
	_, err = buildCacheAuto(ctx, dbPath, analytics)
	require.NoError(t, err)
	assert.Equal(t, [][]any{{second}}, read("SELECT message_id FROM message_records ORDER BY message_id"))
	third := insert("third", "email", "Order", "Order B-42, 19.95 USD", order)
	_, err = buildCacheAuto(ctx, dbPath, analytics)
	require.NoError(t, err)
	assert.Equal(t, [][]any{{second}, {third}}, read("SELECT message_id FROM message_records ORDER BY message_id"))

	// A damaged attachment filename still goes through the verification check.
	_, err = st.DB().ExecContext(ctx, `INSERT INTO attachments (message_id, filename, storage_path)
		VALUES (?, CAST(X'FF2E706466' AS TEXT), 'ab/fixture')`, second)
	require.NoError(t, err)
	_, err = buildCache(ctx, dbPath, analytics, true)
	require.NoError(t, err)
	assert.Equal(t, [][]any{{second}, {third}}, read("SELECT message_id FROM message_records ORDER BY message_id"))

	// Only start and end dates become instants; a date-shaped order number
	// stays text.
	dated := insert("dated", "email", "Order", "Order 2026-09-30", strings.ReplaceAll(order, `"orderNumber":"B-42"`, `"orderNumber":"2026-09-30"`))
	_, err = buildCacheAuto(ctx, dbPath, analytics)
	require.NoError(t, err)
	assert.Equal(t, [][]any{{"2026-09-30"}}, read(fmt.Sprintf("SELECT order_number FROM message_records WHERE message_id = %d", dated)))

	// A refresh that republishes conversations re-reads records of messages
	// whose conversation title now marks them as sign-in code mail.
	codes, err := st.EnsureConversation(ctx, source.ID, "codes", "Shipping")
	require.NoError(t, err)
	coded, err := st.UpsertMessage(&store.Message{SourceID: source.ID, ConversationID: codes, SourceMessageID: "coded",
		MessageType: "email", Subject: sql.NullString{String: "Order", Valid: true},
		SentAt: sql.NullTime{Time: time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC), Valid: true}})
	require.NoError(t, err)
	require.NoError(t, st.UpsertMessageBody(coded, sql.NullString{String: "Order 654321 shipped", Valid: true}, sql.NullString{String: order, Valid: true}))
	_, err = buildCacheAuto(ctx, dbPath, analytics)
	require.NoError(t, err)
	require.Equal(t, [][]any{{int64(1)}}, read(fmt.Sprintf("SELECT count(*) FROM message_records WHERE message_id = %d", coded)))
	// The rename keeps an old timestamp; the title comparison still finds it.
	_, err = st.DB().ExecContext(ctx, `UPDATE conversations SET title = 'Your sign-in code', updated_at = '2000-01-01 00:00:00' WHERE id = ?`, codes)
	require.NoError(t, err)
	require.NoError(t, st.UpsertMessageBody(third, sql.NullString{String: "Order B-42", Valid: true}, sql.NullString{String: order + " ", Valid: true}))
	_, err = buildCacheAuto(ctx, dbPath, analytics)
	require.NoError(t, err)
	assert.Equal(t, [][]any{{int64(0)}}, read(fmt.Sprintf("SELECT count(*) FROM message_records WHERE message_id = %d", coded)))

	// Email rows with an empty message type count as email too.
	untyped := insert("untyped", "email", "Order", "Order B-42, 19.95 USD", order)
	_, err = st.DB().ExecContext(ctx, `UPDATE messages SET message_type = '' WHERE id = ?`, untyped)
	require.NoError(t, err)
	_, err = buildCacheAuto(ctx, dbPath, analytics)
	require.NoError(t, err)
	assert.Equal(t, [][]any{{int64(1)}}, read(fmt.Sprintf("SELECT count(*) FROM message_records WHERE message_id = %d", untyped)))
}

func TestMailRecordsCacheRetainsCommittedRecords(t *testing.T) {
	for _, mode := range []string{"platform", "csv"} {
		t.Run(mode, func(t *testing.T) {
			if mode == "csv" {
				t.Setenv("MSGVAULT_FORCE_CSV_SNAPSHOT", "1")
			}
			testMailRecordsCacheRetainsCommittedRecords(t)
		})
	}
}

func testMailRecordsCacheRetainsCommittedRecords(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	root := t.TempDir()
	dbPath, analytics := filepath.Join(root, "archive.db"), filepath.Join(root, "analytics")
	st := testutil.NewSQLiteTestStoreAt(t, dbPath)
	source, err := st.GetOrCreateSource("gmail", "reader@example.test")
	require.NoError(t, err)
	conv, err := st.EnsureConversation(ctx, source.ID, "orders", "Orders")
	require.NoError(t, err)
	chatSource, err := st.GetOrCreateSource("beeper", "beeper@example.test")
	require.NoError(t, err)
	chatConv, err := st.EnsureConversationWithType(chatSource.ID, "room-1", "direct_chat", "Chat")
	require.NoError(t, err)

	// Stamp initial rows with a past last_modified so unchanged rows stay
	// strictly before build watermarks without sleeping.
	const pastTimestamp = "2026-10-01 12:00:00"
	backdate := func(ids ...int64) {
		t.Helper()
		for _, id := range ids {
			_, err := st.DB().ExecContext(ctx, `UPDATE messages SET last_modified = ? WHERE id = ?`, pastTimestamp, id)
			require.NoError(t, err)
		}
	}
	now := func() time.Time { return time.Now().UTC() }

	var extracted []int64
	prevHook := stageMessageRecordsHook
	stageMessageRecordsHook = func(id int64) { extracted = append(extracted, id) }
	t.Cleanup(func() { stageMessageRecordsHook = prevHook })

	resetExtracted := func() { extracted = nil }

	order := `<p>Order B-42, 19.95 USD</p><script type="application/ld+json">{"@context":"https://schema.org","@type":"Order","orderNumber":"B-42","price":"19.95","priceCurrency":"USD","orderDate":"2026-09-30"}</script>`
	insertMsg := func(srcID, convID int64, key, msgType, subject, text, html string) int64 {
		t.Helper()
		id, err := st.UpsertMessage(&store.Message{
			SourceID:        srcID,
			ConversationID:  convID,
			SourceMessageID: key,
			MessageType:     msgType,
			Subject:         sql.NullString{String: subject, Valid: true},
			SentAt:          sql.NullTime{Time: time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC), Valid: true},
		})
		require.NoError(t, err)
		require.NoError(t, st.UpsertMessageBody(id, sql.NullString{String: text, Valid: true}, sql.NullString{String: html, Valid: true}))
		return id
	}
	readRecordIDs := func() []int64 {
		t.Helper()
		engine, err := query.NewArchiveDuckDBEngine(ctx, analytics)
		require.NoError(t, err)
		defer func() { assert.NoError(t, engine.Close()) }()
		res, err := engine.QuerySQL(ctx, "SELECT message_id FROM message_records ORDER BY message_id")
		require.NoError(t, err)
		ids := make([]int64, 0, len(res.Rows))
		for _, row := range res.Rows {
			id, ok := row[0].(int64)
			require.True(t, ok, "expected int64 message_id, got %T", row[0])
			ids = append(ids, id)
		}
		return ids
	}

	readParquetRecordIDs := func() []int64 {
		t.Helper()
		duck, err := sql.Open("duckdb", "")
		require.NoError(t, err)
		defer func() { assert.NoError(t, duck.Close()) }()
		pattern := quoteCacheSQL(filepath.ToSlash(filepath.Join(analytics, tableMessageRecords, "*.parquet")))
		rows, err := duck.QueryContext(ctx, fmt.Sprintf("SELECT message_id FROM read_parquet('%s') ORDER BY message_id", pattern))
		require.NoError(t, err)
		defer func() { assert.NoError(t, rows.Close()) }()
		var ids []int64
		for rows.Next() {
			var id int64
			require.NoError(t, rows.Scan(&id))
			ids = append(ids, id)
		}
		require.NoError(t, rows.Err())
		return ids
	}

	email1 := insertMsg(source.ID, conv, "email-1", "email", "Order 1", "Order B-42, 19.95 USD", order)
	email2 := insertMsg(source.ID, conv, "email-2", "email", "Order 2", "Order B-42, 19.95 USD", order)
	chat1 := insertMsg(chatSource.ID, chatConv, "chat-1", "beeper", "", "hello", "")
	backdate(email1, email2, chat1)

	// Initial explicit build extracts both emails.
	resetExtracted()
	_, err = buildCache(ctx, dbPath, analytics, true)
	require.NoError(t, err)
	assert.Equal(t, []int64{email1, email2}, extracted)
	assert.Equal(t, []int64{email1, email2}, readRecordIDs())

	// 1. Attachment added to a non-email chat message (related-drift-only path):
	// zero email bodies are re-extracted.
	_, err = st.DB().ExecContext(ctx, `INSERT INTO attachments (message_id, filename, storage_path) VALUES (?, 'photo.jpg', 'aa/photo')`, chat1)
	require.NoError(t, err)
	staleness := cacheNeedsBuild(dbPath, analytics)
	require.True(t, staleness.HasRelatedRowDrift)
	require.False(t, staleness.FullRebuild)
	resetExtracted()
	_, err = buildCacheScheduled(ctx, dbPath, analytics, 0, now)
	require.NoError(t, err)
	assert.Empty(t, extracted, "non-email attachment change must not re-extract email bodies")
	assert.Equal(t, []int64{email1, email2}, readRecordIDs())

	// 2. Attachment added to an existing chat message alongside a new chat message
	// (incremental buildCacheLockedAttempt path with relatedKinds.attachments):
	// zero email bodies are re-extracted.
	_, err = st.DB().ExecContext(ctx, `INSERT INTO attachments (message_id, filename, storage_path) VALUES (?, 'clip.mp4', 'bb/clip')`, chat1)
	require.NoError(t, err)
	insertMsg(chatSource.ID, chatConv, "chat-2", "beeper", "", "follow-up", "")
	resetExtracted()
	_, err = buildCacheScheduled(ctx, dbPath, analytics, 0, now)
	require.NoError(t, err)
	assert.Empty(t, extracted, "incremental build with chat attachments must not re-extract email bodies")
	assert.Equal(t, []int64{email1, email2}, readRecordIDs())

	// 3. Attachment added to email2 with a verification filename re-extracts ONLY
	// email2 and drops its record while keeping email1 untouched.
	_, err = st.DB().ExecContext(ctx, `INSERT INTO attachments (message_id, filename, storage_path)
		VALUES (?, 'Your sign-in verification code is 654321.pdf', 'cc/code')`, email2)
	require.NoError(t, err)
	resetExtracted()
	_, err = buildCacheScheduled(ctx, dbPath, analytics, 0, now)
	require.NoError(t, err)
	assert.Equal(t, []int64{email2}, extracted, "attachment edit must re-extract only the affected email")
	assert.Equal(t, []int64{email1}, readRecordIDs(), "verification attachment filename must withhold email2 record")

	// Removing that attachment re-extracts ONLY email2 and restores its record.
	_, err = st.DB().ExecContext(ctx, `DELETE FROM attachments WHERE message_id = ?`, email2)
	require.NoError(t, err)
	resetExtracted()
	_, err = buildCacheScheduled(ctx, dbPath, analytics, 0, now)
	require.NoError(t, err)
	assert.Equal(t, []int64{email2}, extracted)
	assert.Equal(t, []int64{email1, email2}, readRecordIDs())

	// 4. Automatic full rebuild (message_facts change on email2 + new email3)
	// keeps email1's committed records without re-reading email1's body.
	_, err = st.DB().ExecContext(ctx, `UPDATE messages SET subject = 'Order 2 updated' WHERE id = ?`, email2)
	require.NoError(t, err)
	email3 := insertMsg(source.ID, conv, "email-3", "email", "Order 3", "Order B-42, 19.95 USD", order)
	staleness = cacheNeedsBuild(dbPath, analytics)
	require.True(t, staleness.FullRebuild)
	resetExtracted()
	doneStdout := captureStdout(t)
	_, err = buildCacheScheduled(ctx, dbPath, analytics, 0, now)
	output := doneStdout()
	require.NoError(t, err)
	assert.Equal(t, []int64{email2, email3}, extracted, "automatic full rebuild must not re-extract unchanged email1")
	assert.Equal(t, []int64{email1, email2, email3}, readRecordIDs())
	assert.Contains(t, output, "message_records scan...")
	assert.NotContains(t, output, "(full:")
	backdate(email2, email3)

	// 5. A subject update written with an older last_modified timestamp
	// (simulating a transaction that began before the previous cache snapshot
	// and committed afterward) is still caught via the message_facts journal
	// without re-extracting unchanged emails. Unrelated message_facts metadata
	// updates (such as account_address) with an older timestamp re-extract zero
	// email bodies. Each UPDATE writes a distinct past last_modified so
	// trg_messages_last_modified yields to the explicit timestamp.
	_, err = st.DB().ExecContext(ctx, `UPDATE messages SET account_address = 'reader@example.test', last_modified = '2026-10-01 12:00:01' WHERE id = ?`, email1)
	require.NoError(t, err)
	resetExtracted()
	_, err = buildCacheScheduled(ctx, dbPath, analytics, 0, now)
	require.NoError(t, err)
	assert.Empty(t, extracted, "unrelated message_facts metadata change must not re-extract email bodies")
	assert.Equal(t, []int64{email1, email2, email3}, readParquetRecordIDs())

	_, err = st.DB().ExecContext(ctx, `UPDATE messages SET subject = 'Your sign-in verification code is 654321', last_modified = '2026-10-01 12:00:02' WHERE id = ?`, email2)
	require.NoError(t, err)
	resetExtracted()
	_, err = buildCacheScheduled(ctx, dbPath, analytics, 0, now)
	require.NoError(t, err)
	assert.Equal(t, []int64{email2}, extracted, "pre-snapshot subject update must re-extract only the affected email")
	assert.Equal(t, []int64{email1, email3}, readParquetRecordIDs(), "verification subject with older last_modified must withhold email2 record")

	// Restore email2's non-verification subject (again with an older timestamp)
	// and confirm its record returns without touching email1 or email3.
	_, err = st.DB().ExecContext(ctx, `UPDATE messages SET subject = 'Order 2 restored', last_modified = '2026-10-01 12:00:03' WHERE id = ?`, email2)
	require.NoError(t, err)
	resetExtracted()
	_, err = buildCacheScheduled(ctx, dbPath, analytics, 0, now)
	require.NoError(t, err)
	assert.Equal(t, []int64{email2}, extracted)
	assert.Equal(t, []int64{email1, email2, email3}, readParquetRecordIDs())

	// 6. Automatic full rebuild caused by account-identity drift on another
	// source re-extracts zero email bodies.
	require.NoError(t, st.AddAccountIdentity(chatSource.ID, "beeper@example.test", "manual"))
	staleness = cacheNeedsBuild(dbPath, analytics)
	require.True(t, staleness.FullRebuild)
	resetExtracted()
	_, err = buildCacheAuto(ctx, dbPath, analytics)
	require.NoError(t, err)
	assert.Empty(t, extracted, "account identity full rebuild must retain committed message_records")
	assert.Equal(t, []int64{email1, email2, email3}, readParquetRecordIDs())

	// 7. Hard-deleted email BELOW a surviving max message ID (email2 < email3)
	// is pruned from stored message_records/*.parquet without re-extracting
	// surviving emails. Also verify deleting the highest ID (email3).
	_, err = st.DB().ExecContext(ctx, `DELETE FROM messages WHERE id = ?`, email2)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(ctx, `INSERT INTO cache_related_change_journal (dataset, message_id) VALUES ('message_facts', 0)`)
	require.NoError(t, err)
	resetExtracted()
	_, err = buildCacheScheduled(ctx, dbPath, analytics, 0, now)
	require.NoError(t, err)
	assert.Empty(t, extracted, "surviving emails must not be re-extracted after a mid-range email is deleted")
	assert.Equal(t, []int64{email1, email3}, readParquetRecordIDs(), "hard-deleted email below max ID must be pruned from stored parquet")

	_, err = st.DB().ExecContext(ctx, `DELETE FROM messages WHERE id = ?`, email3)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(ctx, `INSERT INTO cache_related_change_journal (dataset, message_id) VALUES ('message_facts', 0)`)
	require.NoError(t, err)
	resetExtracted()
	_, err = buildCacheScheduled(ctx, dbPath, analytics, 0, now)
	require.NoError(t, err)
	assert.Empty(t, extracted, "surviving emails must not be re-extracted after the highest email is deleted")
	assert.Equal(t, []int64{email1}, readParquetRecordIDs(), "hard-deleted highest email must be removed from stored parquet")

	// 8. A dataset-wide attachments journal marker (message_id = 0) falls back to
	// full re-extraction and logs the reason.
	var logBuf bytes.Buffer
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	_, err = st.DB().ExecContext(ctx, `INSERT INTO cache_related_change_journal (dataset, message_id) VALUES ('attachments', 0)`)
	require.NoError(t, err)
	resetExtracted()
	_, err = buildCacheScheduled(ctx, dbPath, analytics, 0, now)
	require.NoError(t, err)
	assert.Equal(t, []int64{email1}, extracted)
	assert.Contains(t, logBuf.String(), "re-extracting all message_records")
	assert.Contains(t, logBuf.String(), "journal requested full message_records refresh")

	// 9. Explicit --full-rebuild still re-extracts every email and reports why.
	logBuf.Reset()
	resetExtracted()
	doneStdout = captureStdout(t)
	_, err = buildCache(ctx, dbPath, analytics, true)
	output = doneStdout()
	require.NoError(t, err)
	assert.Equal(t, []int64{email1}, extracted)
	assert.Contains(t, output, "message_records scan...")
	assert.Contains(t, output, "full: explicit full rebuild")
	assert.Contains(t, logBuf.String(), "explicit full rebuild")
}

func TestImportImessageFullRebuildKeepsMailRecords(t *testing.T) {
	ctx := t.Context()
	home := t.TempDir()
	cfg := config.NewDefaultConfig()
	cfg.HomeDir = home
	cfg.Data.DataDir = home
	dbPath := cfg.DatabaseDSN()
	analytics := cfg.AnalyticsDir()

	st := testutil.NewSQLiteTestStoreAt(t, dbPath)
	mailSrc, err := st.GetOrCreateSource("gmail", "reader@example.test")
	require.NoError(t, err)
	mailConv, err := st.EnsureConversation(ctx, mailSrc.ID, "orders", "Orders")
	require.NoError(t, err)
	order := `<p>Order B-42, 19.95 USD</p><script type="application/ld+json">{"@context":"https://schema.org","@type":"Order","orderNumber":"B-42","price":"19.95","priceCurrency":"USD","orderDate":"2026-09-30"}</script>`
	emailID, err := st.UpsertMessage(&store.Message{
		SourceID: mailSrc.ID, ConversationID: mailConv, SourceMessageID: "mail-1",
		MessageType: "email", Subject: sql.NullString{String: "Order", Valid: true},
		SentAt: sql.NullTime{Time: time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC), Valid: true},
	})
	require.NoError(t, err)
	require.NoError(t, st.UpsertMessageBody(emailID, sql.NullString{String: "Order B-42, 19.95 USD", Valid: true}, sql.NullString{String: order, Valid: true}))

	buildNow := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	prevExportNow := cacheExportNow
	cacheExportNow = func() time.Time {
		buildNow = buildNow.Add(time.Minute)
		return buildNow
	}
	t.Cleanup(func() { cacheExportNow = prevExportNow })

	_, err = buildCache(ctx, dbPath, analytics, true)
	require.NoError(t, err)

	var extracted []int64
	prevHook := stageMessageRecordsHook
	stageMessageRecordsHook = func(id int64) { extracted = append(extracted, id) }
	t.Cleanup(func() { stageMessageRecordsHook = prevHook })

	// Simulate an iMessage import that cleared a sentinel date and therefore
	// forces a full Parquet rebuild of messages/conversations.
	state := &invocation{cfg: cfg}
	require.NoError(t, finishImessageImport(ctx, st, state, &imessage.ImportSummary{DatesCleared: 1}))
	assert.Empty(t, extracted, "iMessage post-import rebuild must not re-extract unchanged email bodies")

	engine, err := query.NewArchiveDuckDBEngine(ctx, analytics)
	require.NoError(t, err)
	defer func() { assert.NoError(t, engine.Close()) }()
	res, err := engine.QuerySQL(ctx, "SELECT message_id FROM message_records")
	require.NoError(t, err)
	assert.Equal(t, [][]any{{emailID}}, res.Rows)
}
