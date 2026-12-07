package cmd

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/mailrecords"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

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
		CAST(starts_at AS DATE)::VARCHAR, extra->>'$.fields.order_number.trust' FROM message_records`)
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

	_, err = buildCache(ctx, dbPath, analytics, true)
	require.NoError(t, err)
	assert.Equal(t, [][]any{{first}, {second}}, read("SELECT message_id FROM message_records ORDER BY message_id"),
		"a full rebuild replaces the appended records instead of duplicating them")
}
