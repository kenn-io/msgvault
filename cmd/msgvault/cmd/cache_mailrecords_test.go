package cmd

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
	require.NoError(t, st.UpsertMessageBody(snapshot.MessageID, sql.NullString{String: "Your sign-in verification code is 654321", Valid: true}, sql.NullString{}))
	refresh()
	assert.Empty(t, read())
	require.NoError(t, st.UpsertMessageBody(snapshot.MessageID, sql.NullString{}, sql.NullString{}))
	refresh()
	assert.Equal(t, want, read())
	req.Message.Records = nil
	_, err = writer.Write(ctx, req.Message)
	require.NoError(t, err)
	refresh()
	assert.Empty(t, read())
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
