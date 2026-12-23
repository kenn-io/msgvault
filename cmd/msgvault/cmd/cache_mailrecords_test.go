package cmd

import (
	"bytes"
	"database/sql"
	"fmt"
	"log/slog"
	"os"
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
	_, err = buildCache(ctx, path, analytics, true)
	require.NoError(t, err)
	engine, err := query.NewArchiveDuckDBEngine(ctx, analytics)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, engine.Close()) })
	const shipment = `SELECT message_id, basis, carrier, tracking_number, status,
			extra->>'$.fields.expected_arrival_before.value', extra->>'$.fields.carrier.origin' FROM `
	read := func() [][]any {
		t.Helper()
		result, err := engine.QuerySQL(ctx, shipment+`message_records WHERE kind = 'shipment'`)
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
	records := req.Message.Records
	req.Message.Records = nil
	_, err = writer.Write(ctx, req.Message)
	require.NoError(t, err)
	refresh()
	assert.Empty(t, read())

	// Classify each envelope through the record exporter alone. The initial
	// clean export must agree with the journal repair, as must every restore.
	req.Message.Records = records
	_, err = writer.Write(ctx, req.Message)
	require.NoError(t, err)
	duck, err := sql.Open("duckdb", "?threads=1&async_threads=1")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, duck.Close()) })
	checkRecord := func(visible bool) {
		t.Helper()
		shard := exportRecordShard(t, path, analytics, t.TempDir(), mailRecordsRefresh{})
		rows, err := duck.QueryContext(ctx, shipment+`read_parquet(?) WHERE kind = 'shipment'`, shard)
		require.NoError(t, err)
		defer func() { assert.NoError(t, rows.Close()) }()
		if visible {
			require.True(t, rows.Next())
			var id int64
			var basis, carrier, tracking, status, eta, origin string
			require.NoError(t, rows.Scan(&id, &basis, &carrier, &tracking, &status, &eta, &origin))
			got := []any{id, basis, carrier, tracking, status, eta, origin}
			assert.Equal(t, want[0], got)
		}
		assert.False(t, rows.Next())
		require.NoError(t, rows.Err())
	}
	checkRecord(true)
	req.Message.BodyText = "Your sign-in verification code is 654321"
	_, err = writer.Write(ctx, req.Message)
	require.NoError(t, err)
	checkRecord(false)
	req.Message.BodyText = ""
	_, err = writer.Write(ctx, req.Message)
	require.NoError(t, err)
	checkRecord(true)
	// Neither the subject nor a record value is a sign-in message alone.
	for _, claim := range []struct{ title, status string }{
		{"Your sign-in code", "654321"},
		{"Delivery", "https://example.test/reset?token=abcDEF1234567890"},
	} {
		req.Message.Title, fields["status"] = claim.title, claim.status
		_, err = writer.Write(ctx, req.Message)
		require.NoError(t, err)
		checkRecord(false)
		req.Message.Title, fields["status"] = "Delivery", "out_for_delivery"
		_, err = writer.Write(ctx, req.Message)
		require.NoError(t, err)
		checkRecord(true)
	}
	// Attachment changes must reclassify imported records too.
	_, err = st.DB().ExecContext(ctx, `INSERT INTO attachments (message_id, filename, storage_path)
		VALUES (?, 'Your sign-in verification code is 654321.pdf', 'cc/code')`, snapshot.MessageID)
	require.NoError(t, err)
	checkRecord(false)
	_, err = st.DB().ExecContext(ctx, `DELETE FROM attachments WHERE message_id = ?`, snapshot.MessageID)
	require.NoError(t, err)
	checkRecord(true)
}

// exportRecordShard runs just the production record scan and Parquet export.
// Only the messages projection is needed to filter deleted records.
func exportRecordShard(t *testing.T, path, previous, dest string, refresh mailRecordsRefresh) string {
	t.Helper()
	ctx := t.Context()
	db, err := sql.Open("duckdb", "?threads=1&async_threads=1")
	require.NoError(t, err)
	defer func() { assert.NoError(t, db.Close()) }()
	snapshot, err := openCacheSourceSnapshot(ctx, db, path)
	require.NoError(t, err)
	defer func() { assert.NoError(t, snapshot.Close()) }()
	var through int64
	require.NoError(t, snapshot.QueryRowContext(ctx, "SELECT MAX(id) FROM messages WHERE sent_at IS NOT NULL").Scan(&through))
	refresh.KeepThrough = min(refresh.KeepThrough, through)
	_, err = stageMailRecords(ctx, snapshot, previous, refresh, through)
	require.NoError(t, err)
	require.NoError(t, snapshot.PrepareDatasets(ctx, through, tableMessages))
	require.NoError(t, exportMailRecords(ctx, snapshot, cacheExport{root: dest}))
	return filepath.Join(dest, tableMessageRecords, "*.parquet")
}

func parquetRecordIDs(t *testing.T, db *sql.DB, shard, basis string) []int64 {
	t.Helper()
	rows, err := db.QueryContext(t.Context(), "SELECT message_id FROM read_parquet(?) WHERE (? = '' OR basis = ?) ORDER BY message_id", shard, basis, basis)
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

func TestImportedRecordsCacheWithoutBody(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	path, analytics := filepath.Join(root, "archive.db"), filepath.Join(root, "analytics")
	st := testutil.NewSQLiteTestStoreAt(t, path)
	src, err := st.GetOrCreateSource("message_import", "dispatch")
	require.NoError(t, err)
	conv, err := st.EnsureConversation(ctx, src.ID, "box", "Box")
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

	duck, err := sql.Open("duckdb", "?threads=1&async_threads=1")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, duck.Close()) })
	// Keep the preceding record shard for each incremental scan.
	var refresh mailRecordsRefresh
	readIDs := func() []int64 {
		t.Helper()
		next := t.TempDir()
		shard := exportRecordShard(t, path, analytics, next, refresh)
		ids := parquetRecordIDs(t, duck, shard, "import")
		analytics = next
		refresh.KeepThrough = second
		refresh.Since = time.Now()
		require.NoError(t, st.DB().QueryRowContext(ctx,
			"SELECT COALESCE(MAX(seq), 0) FROM cache_related_change_journal").Scan(&refresh.JournalAfter))
		return ids
	}
	assert.Equal(t, []int64{first, second}, readIDs())

	// An attachment change re-reads a non-email import: a verification
	// filename withholds its records, and clearing it restores them.
	_, err = st.DB().ExecContext(ctx, `INSERT INTO attachments (message_id, filename, storage_path)
		VALUES (?, 'Your sign-in verification code is 654321.pdf', 'cc/code')`, second)
	require.NoError(t, err)
	assert.Equal(t, []int64{first}, readIDs())
	_, err = st.DB().ExecContext(ctx, `DELETE FROM attachments WHERE message_id = ?`, second)
	require.NoError(t, err)
	assert.Equal(t, []int64{first, second}, readIDs())

	// Hard-deleting a message prunes its records.
	_, err = st.DB().ExecContext(ctx, `DELETE FROM messages WHERE id = ?`, second)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(ctx, `INSERT INTO cache_related_change_journal (dataset, message_id) VALUES ('message_facts', 0)`)
	require.NoError(t, err)
	assert.Equal(t, []int64{first}, readIDs())
}

func TestMailRecordsCache(t *testing.T) {
	for _, mode := range []string{"platform", "csv"} {
		t.Run(mode, func(t *testing.T) {
			setPairedCacheSnapshotMode(t, mode == "csv")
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
	// A damaged attachment filename still goes through the verification check.
	_, err = st.DB().ExecContext(ctx, `INSERT INTO attachments (message_id, filename, storage_path)
		VALUES (?, CAST(X'FF2E706466' AS TEXT), 'ab/fixture')`, first)
	require.NoError(t, err)
	_, err = buildCache(ctx, dbPath, analytics, true)
	require.NoError(t, err)

	engine, err := query.NewArchiveDuckDBEngine(ctx, analytics)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, engine.Close()) })
	read := func(statement string) [][]any {
		t.Helper()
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

	// Append the independent extraction cases in one generation after repair.
	third := insert("third", "email", "Order", "Order B-42, 19.95 USD", order)
	// Email rows with an empty message type count as email too.
	untyped := insert("untyped", "email", "Order", "Order B-42, 19.95 USD", order)
	_, err = st.DB().ExecContext(ctx, `UPDATE messages SET message_type = '' WHERE id = ?`, untyped)
	require.NoError(t, err)
	// Only start and end dates become instants; a date-shaped order number
	// stays text.
	dated := insert("dated", "email", "Order", "Order 2026-09-30", strings.ReplaceAll(order, `"orderNumber":"B-42"`, `"orderNumber":"2026-09-30"`))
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
	require.Equal(t, [][]any{{second}, {third}, {untyped}, {dated}, {coded}},
		read("SELECT message_id FROM message_records ORDER BY message_id"))
	assert.Equal(t, [][]any{{"2026-09-30"}}, read(fmt.Sprintf("SELECT order_number FROM message_records WHERE message_id = %d", dated)))

	// The rename keeps an old timestamp; the title comparison still finds it.
	_, err = st.DB().ExecContext(ctx, `UPDATE conversations SET title = 'Your sign-in code', updated_at = '2000-01-01 00:00:00' WHERE id = ?`, codes)
	require.NoError(t, err)
	require.NoError(t, st.UpsertMessageBody(third, sql.NullString{String: "Order B-42", Valid: true}, sql.NullString{String: order + " ", Valid: true}))
	_, err = buildCacheAuto(ctx, dbPath, analytics)
	require.NoError(t, err)
	assert.Equal(t, [][]any{{int64(0)}}, read(fmt.Sprintf("SELECT count(*) FROM message_records WHERE message_id = %d", coded)))
}

func TestMailRecordsCacheRetainsCommittedRecords(t *testing.T) {
	for _, mode := range []string{"platform", "csv"} {
		t.Run(mode, func(t *testing.T) {
			setPairedCacheSnapshotMode(t, mode == "csv")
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
	email1 := insertMsg(source.ID, conv, "email-1", "email", "Order 1", "Order B-42, 19.95 USD", order)
	email2 := insertMsg(source.ID, conv, "email-2", "email", "Order 2", "Order B-42, 19.95 USD", order)
	chat1 := insertMsg(chatSource.ID, chatConv, "chat-1", "beeper", "", "hello", "")
	backdate(email1, email2, chat1)

	// Initial explicit build extracts both emails.
	resetExtracted()
	_, err = buildCache(ctx, dbPath, analytics, true)
	require.NoError(t, err)
	assert.Equal(t, []int64{email1, email2}, extracted)
	engine, err := query.NewArchiveDuckDBEngine(ctx, analytics)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, engine.Close()) })
	duck, err := sql.Open("duckdb", "?threads=1&async_threads=1")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, duck.Close()) })
	readRecordIDs := func() []int64 {
		t.Helper()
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
		return parquetRecordIDs(t, duck, filepath.Join(analytics, tableMessageRecords, "*.parquet"), "")
	}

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

	// Automatic full rebuild caused by account-identity drift on another
	// source re-extracts zero email bodies.
	require.NoError(t, st.AddAccountIdentity(chatSource.ID, "beeper@example.test", "manual"))
	staleness = cacheNeedsBuild(dbPath, analytics)
	require.True(t, staleness.FullRebuild)
	resetExtracted()
	_, err = buildCacheAuto(ctx, dbPath, analytics)
	require.NoError(t, err)
	assert.Empty(t, extracted, "account identity full rebuild must retain committed message_records")
	assert.Equal(t, []int64{email1, email2, email3}, readParquetRecordIDs())

	// Check each edit against the same published facts. The staging hook
	// distinguishes a fresh extraction from blindly retaining a prior row.
	state, err := query.ReadCacheSyncState(analytics)
	require.NoError(t, err)
	stageIDs := func() []int64 {
		t.Helper()
		shard := exportRecordShard(t, dbPath, analytics, t.TempDir(), mailRecordsRefresh{
			KeepThrough: state.LastMessageID, Since: state.LastSyncAt, JournalAfter: state.LastRelatedChangeSeq,
		})
		return parquetRecordIDs(t, duck, shard, "")
	}

	// A subject update written with an older last_modified timestamp
	// (simulating a transaction that began before the previous cache snapshot
	// and committed afterward) is still caught via the message_facts journal
	// without re-extracting unchanged emails. Unrelated message_facts metadata
	// updates (such as account_address) with an older timestamp re-extract zero
	// email bodies. Each UPDATE writes a distinct past last_modified so
	// trg_messages_last_modified yields to the explicit timestamp.
	_, err = st.DB().ExecContext(ctx, `UPDATE messages SET account_address = 'reader@example.test', last_modified = '2026-10-01 12:00:01' WHERE id = ?`, email1)
	require.NoError(t, err)
	resetExtracted()
	staged := stageIDs()
	assert.Empty(t, extracted, "unrelated message_facts metadata change must not re-extract email bodies")
	assert.Equal(t, []int64{email1, email2, email3}, staged)

	_, err = st.DB().ExecContext(ctx, `UPDATE messages SET subject = 'Your sign-in verification code is 654321', last_modified = '2026-10-01 12:00:02' WHERE id = ?`, email2)
	require.NoError(t, err)
	resetExtracted()
	staged = stageIDs()
	assert.Equal(t, []int64{email2}, extracted, "pre-snapshot subject update must re-extract only the affected email")
	assert.Equal(t, []int64{email1, email3}, staged, "verification subject with older last_modified must withhold email2 record")

	// Restore email2's non-verification subject (again with an older timestamp)
	// and confirm its record returns without touching email1 or email3.
	_, err = st.DB().ExecContext(ctx, `UPDATE messages SET subject = 'Order 2 restored', last_modified = '2026-10-01 12:00:03' WHERE id = ?`, email2)
	require.NoError(t, err)
	resetExtracted()
	staged = stageIDs()
	assert.Equal(t, []int64{email2}, extracted)
	assert.Equal(t, []int64{email1, email2, email3}, staged)

	// Hard-deleted email BELOW a surviving max message ID (email2 < email3)
	// is pruned from stored message_records/*.parquet without re-extracting
	// surviving emails. Also verify deleting the highest ID (email3).
	_, err = st.DB().ExecContext(ctx, `DELETE FROM messages WHERE id = ?`, email2)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(ctx, `INSERT INTO cache_related_change_journal (dataset, message_id) VALUES ('message_facts', 0)`)
	require.NoError(t, err)
	resetExtracted()
	staged = stageIDs()
	assert.Empty(t, extracted, "surviving emails must not be re-extracted after a mid-range email is deleted")
	assert.Equal(t, []int64{email1, email3}, staged, "hard-deleted email below max ID must be pruned from stored parquet")

	_, err = st.DB().ExecContext(ctx, `DELETE FROM messages WHERE id = ?`, email3)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(ctx, `INSERT INTO cache_related_change_journal (dataset, message_id) VALUES ('message_facts', 0)`)
	require.NoError(t, err)
	resetExtracted()
	staged = stageIDs()
	assert.Empty(t, extracted, "surviving emails must not be re-extracted after the highest email is deleted")
	assert.Equal(t, []int64{email1}, staged, "hard-deleted highest email must be removed from stored parquet")

	// A dataset-wide attachments journal marker (message_id = 0) falls back to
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

	// Explicit --full-rebuild still re-extracts every email and reports why.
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

	// A damaged committed record must not prevent automatic recovery. The
	// retry needs fresh body extraction as well as fresh Parquet files.
	require.NoError(t, st.AddAccountIdentity(chatSource.ID, "another@example.test", "manual"))
	require.True(t, cacheNeedsBuild(dbPath, analytics).FullRebuild)
	records := filepath.Join(analytics, tableMessageRecords, tableMessageRecords+".parquet")
	// Damage the file after readiness validation so the builder has already
	// selected reuse. A file damaged before validation is rebuilt directly.
	previous := buildCacheAfterSnapshotHook
	t.Cleanup(func() { buildCacheAfterSnapshotHook = previous })
	buildCacheAfterSnapshotHook = func() {
		buildCacheAfterSnapshotHook = previous
		require.NoError(t, os.WriteFile(records, []byte("broken"), 0o600))
	}
	resetExtracted()
	_, err = buildCacheAuto(ctx, dbPath, analytics)
	require.NoError(t, err)
	assert.Equal(t, []int64{email1}, extracted)
	assert.Equal(t, []int64{email1}, readParquetRecordIDs())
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
