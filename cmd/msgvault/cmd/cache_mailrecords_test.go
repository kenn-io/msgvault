package cmd

import (
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/cachebuild"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/imessage"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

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
	prevExportNow := cachebuild.CacheExportNow
	cachebuild.CacheExportNow = func() time.Time {
		buildNow = buildNow.Add(time.Minute)
		return buildNow
	}
	t.Cleanup(func() { cachebuild.CacheExportNow = prevExportNow })

	_, err = cachebuild.Build(ctx, dbPath, analytics, true)
	require.NoError(t, err)

	var extracted []int64
	prevHook := cachebuild.StageMessageRecordsHook
	cachebuild.StageMessageRecordsHook = func(id int64) { extracted = append(extracted, id) }
	t.Cleanup(func() { cachebuild.StageMessageRecordsHook = prevHook })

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
