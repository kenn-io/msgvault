package query

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/query/parquettest"
	"go.kenn.io/msgvault/internal/query/parquetviews"
)

func TestDuckDBEngine_QuerySQL(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	builder := parquettest.NewBuilder(t)
	srcID := builder.AddSource("test@example.com")
	bob := builder.AddParticipant(
		"bob@example.com", "example.com", "Bob",
	)
	msgID := builder.AddMessage(parquettest.MessageOpt{
		Subject: "Test", SourceID: srcID, SizeEstimate: 100,
	})
	builder.AddFrom(msgID, bob, "Bob")

	engine := BuildEngine(builder)
	defer func() { _ = engine.Close() }()

	ctx := t.Context()
	result, err := engine.QuerySQL(ctx,
		"SELECT from_email, message_count FROM v_senders")
	require.NoError(err, "QuerySQL")
	require.GreaterOrEqual(len(result.Columns), 2, "columns")
	assert.Equal("from_email", result.Columns[0])
	assert.Equal(1, result.RowCount)
}

func TestDuckDBEngine_QuerySQLDecimals(t *testing.T) {
	t.Parallel()
	engine, err := NewDuckDBEngine(t.Context(), "", "", nil)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, engine.Close()) })

	for _, tt := range []struct {
		name string
		expr string
		want string
	}{
		{"literal", "1.5", "1.5"},
		{"trailing zeros", "CAST(12.30 AS DECIMAL(10,4))", "12.3"},
		{"whole amount", "CAST(1200 AS DECIMAL(10,2))", "1200"},
		{"negative below one", "CAST(-0.05 AS DECIMAL(10,4))", "-0.05"},
		{"zero", "CAST(0 AS DECIMAL(10,4))", "0"},
		{"scale zero", "CAST(-120 AS DECIMAL(10,0))", "-120"},
		{
			"beyond float64 precision",
			"CAST('-1234567890123456789012345678901234.5678' AS DECIMAL(38,4))",
			"-1234567890123456789012345678901234.5678",
		},
		{"sum", "(SELECT SUM(a) FROM (VALUES (12.30::DECIMAL(22,4)), (-0.05)) t(a))", "12.25"},
		{"null", "CAST(NULL AS DECIMAL(10,4))", "null"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			result, err := engine.QuerySQL(t.Context(), "SELECT "+tt.expr+" AS amount")
			require.NoError(t, err)
			encoded, err := json.Marshal(result.Rows)
			require.NoError(t, err)
			assert.Equal(t, "[["+tt.want+"]]", string(encoded))
		})
	}
}

func TestRegisterViews_BaseViews(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	builder := parquettest.NewBuilder(t)
	srcID := builder.AddSource("alice@example.com")
	partID := builder.AddParticipant(
		"bob@example.com", "example.com", "Bob",
	)
	lblID := builder.AddLabel("INBOX")
	msgID := builder.AddMessage(parquettest.MessageOpt{
		Subject:  "Hello",
		SourceID: srcID,
	})
	builder.AddFrom(msgID, partID, "Bob")
	builder.AddMessageLabel(msgID, lblID)
	builder.AddAttachment(msgID, 500, "preview.jpg")

	dir, cleanup := builder.Build()
	defer cleanup()

	engine := BuildEngine(builder)
	defer func() { _ = engine.Close() }()

	require.NoError(parquetviews.RegisterViews(t.Context(), engine.db, dir), "RegisterViews")

	tables := []string{
		"messages", "participants", "message_recipients",
		"labels", "message_labels", "attachments",
		"conversations", "sources",
	}
	for _, table := range tables {
		var count int
		err := engine.db.QueryRowContext(
			t.Context(),
			"SELECT COUNT(*) FROM "+table,
		).Scan(&count)
		require.NoError(err, "query %s", table)
	}

	var id int64
	var subject, messageType string
	var attachmentCount int
	err := engine.db.QueryRowContext(
		t.Context(),
		"SELECT id, subject, attachment_count, message_type FROM messages LIMIT 1",
	).Scan(&id, &subject, &attachmentCount, &messageType)
	require.NoError(err, "scan messages")
	assert.Equal("Hello", subject)

	var attachmentMetadata sql.NullString
	err = engine.db.QueryRowContext(
		t.Context(),
		"SELECT attachment_metadata FROM attachments LIMIT 1",
	).Scan(&attachmentMetadata)
	require.NoError(err, "legacy attachment cache must expose attachment_metadata")
	assert.False(attachmentMetadata.Valid, "legacy attachment rows default to unclassified")
}

func TestRegisterViews_ListsCompatibility(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	listID := "<announce.example.test>"
	builder := parquettest.NewBuilder(t)
	builder.AddSource("test@example.com")
	builder.AddMessage(parquettest.MessageOpt{Subject: "Current cache", ListID: &listID})
	dir, cleanup := builder.Build()
	defer cleanup()

	engine, err := NewDuckDBEngine(t.Context(), "", "", nil)
	require.NoError(err)
	defer func() { _ = engine.Close() }()

	require.NoError(parquetviews.RegisterViews(t.Context(), engine.db, dir))
	var got string
	require.NoError(engine.db.QueryRowContext(t.Context(), "SELECT list_id FROM messages").Scan(&got))
	assert.Equal(t, listID, got)
}

func TestRegisterViews_OldMessagesCacheDefaultsListIDToNull(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	builder := parquettest.NewBuilder(t)
	builder.AddSource("test@example.com")
	builder.AddMessage(parquettest.MessageOpt{Subject: "Old cache"})
	dir, cleanup := builder.Build()
	defer cleanup()

	engine := BuildEngine(builder)
	defer func() { _ = engine.Close() }()

	messageFile := filepath.Join(dir, "messages", "year=2024", "data.parquet")
	oldMessageFile := filepath.Join(dir, "messages", "year=2024", "old.parquet")
	_, err := engine.db.ExecContext(t.Context(), fmt.Sprintf(
		"COPY (SELECT * EXCLUDE (list_id) FROM read_parquet('%s')) TO '%s' (FORMAT PARQUET)",
		parquettest.EscapePath(messageFile), parquettest.EscapePath(oldMessageFile),
	))
	require.NoError(err)
	require.NoError(os.Remove(messageFile))
	require.NoError(os.Rename(oldMessageFile, messageFile))
	fingerprint, err := cachepub.CacheDatasetFingerprint(dir)
	require.NoError(err)
	state, err := cachepub.ReadCacheSyncState(dir)
	require.NoError(err)
	state.DatasetFingerprint = fingerprint
	stateData, err := json.Marshal(state)
	require.NoError(err)
	require.NoError(os.WriteFile(cachepub.CacheStatePath(dir), stateData, 0o600))

	require.NoError(parquetviews.RegisterViews(t.Context(), engine.db, dir))
	var listID sql.NullString
	require.NoError(engine.db.QueryRowContext(t.Context(), "SELECT list_id FROM messages").Scan(&listID))
	assert.False(listID.Valid)

	oldEngine, err := NewDuckDBEngine(t.Context(), dir, "", nil)
	require.NoError(err)
	defer func() { _ = oldEngine.Close() }()
	rows, err := oldEngine.Aggregate(t.Context(), ViewLists, DefaultAggregateOptions())
	require.NoError(err)
	assert.Empty(rows)
}

func TestRegisterViews_ConvenienceViews(t *testing.T) {
	t.Parallel()
	builder := parquettest.NewBuilder(t)
	srcID := builder.AddSource("alice@example.com")
	bob := builder.AddParticipant(
		"bob@corp.com", "corp.com", "Bob Smith",
	)
	carol := builder.AddParticipant(
		"carol@corp.com", "corp.com", "Carol",
	)
	inbox := builder.AddLabel("INBOX")
	sent := builder.AddLabel("SENT")

	msg1 := builder.AddMessage(parquettest.MessageOpt{
		Subject:      "First",
		SourceID:     srcID,
		SizeEstimate: 1000,
	})
	builder.AddFrom(msg1, bob, "Bob Smith")
	builder.AddTo(msg1, carol, "Carol")
	builder.AddMessageLabel(msg1, inbox)
	builder.AddAttachment(msg1, 500, "doc.pdf")

	msg2 := builder.AddMessage(parquettest.MessageOpt{
		Subject:      "Second",
		SourceID:     srcID,
		SizeEstimate: 2000,
	})
	builder.AddFrom(msg2, bob, "Bob Smith")
	builder.AddMessageLabel(msg2, inbox)
	builder.AddMessageLabel(msg2, sent)

	dir, cleanup := builder.Build()
	defer cleanup()
	engine := BuildEngine(builder)
	defer func() { _ = engine.Close() }()

	require.NoError(t, parquetviews.RegisterViews(t.Context(), engine.db, dir), "RegisterViews")
	ctx := t.Context()

	t.Run("v_messages", func(t *testing.T) {
		assert := assert.New(t)
		var fromEmail, fromDomain, labels string
		err := engine.db.QueryRowContext(ctx,
			"SELECT from_email, from_domain, labels "+
				"FROM v_messages WHERE subject = 'First'",
		).Scan(&fromEmail, &fromDomain, &labels)
		require.NoError(t, err, "scan v_messages")
		assert.Equal("bob@corp.com", fromEmail)
		assert.Equal("corp.com", fromDomain)
		assert.Equal(`["INBOX"]`, labels)
	})

	t.Run("v_messages_multi_labels", func(t *testing.T) {
		var labels string
		err := engine.db.QueryRowContext(ctx,
			"SELECT labels FROM v_messages "+
				"WHERE subject = 'Second'",
		).Scan(&labels)
		require.NoError(t, err, "scan v_messages")
		assert.Equal(t, `["INBOX","SENT"]`, labels)
	})

	t.Run("v_senders", func(t *testing.T) {
		assert := assert.New(t)
		var fromName string
		var msgCount int64
		var totalSize int64
		err := engine.db.QueryRowContext(ctx,
			"SELECT from_name, message_count, total_size "+
				"FROM v_senders "+
				"WHERE from_email = 'bob@corp.com'",
		).Scan(&fromName, &msgCount, &totalSize)
		require.NoError(t, err, "scan v_senders")
		assert.Equal("Bob Smith", fromName)
		assert.Equal(int64(2), msgCount)
		assert.Equal(int64(3000), totalSize)
	})

	t.Run("v_domains", func(t *testing.T) {
		var msgCount, senderCount int64
		err := engine.db.QueryRowContext(ctx,
			"SELECT message_count, sender_count "+
				"FROM v_domains "+
				"WHERE domain = 'corp.com'",
		).Scan(&msgCount, &senderCount)
		require.NoError(t, err, "scan v_domains")
		assert.Equal(t, int64(2), msgCount)
		assert.Equal(t, int64(1), senderCount)
	})

	t.Run("v_labels", func(t *testing.T) {
		var msgCount int64
		err := engine.db.QueryRowContext(ctx,
			"SELECT message_count FROM v_labels "+
				"WHERE name = 'INBOX'",
		).Scan(&msgCount)
		require.NoError(t, err, "scan v_labels")
		assert.Equal(t, int64(2), msgCount)
	})

	t.Run("v_threads", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		// Both messages share the same conversation (auto-assigned),
		// so we expect exactly 2 threads (one per conversation).
		var threadCount int
		err := engine.db.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM v_threads",
		).Scan(&threadCount)
		require.NoError(err, "scan v_threads count")
		assert.Equal(2, threadCount)

		// Sum of message_count across all threads should be 2.
		var totalMsgCount int64
		err = engine.db.QueryRowContext(ctx,
			"SELECT SUM(message_count) FROM v_threads",
		).Scan(&totalMsgCount)
		require.NoError(err, "scan v_threads sum")
		assert.Equal(int64(2), totalMsgCount)

		// Verify participant_emails, conversation_title, conversation_type
		var participantEmails sql.NullString
		var convTitle, convType string
		err = engine.db.QueryRowContext(ctx,
			"SELECT participant_emails, conversation_title, conversation_type FROM v_threads LIMIT 1",
		).Scan(&participantEmails, &convTitle, &convType)
		require.NoError(err, "scan v_threads columns")
		assert.Equal("email", convType)
	})
}

// TestRegisterViews_RecipientAddressColumns proves the message_recipients
// view exposes both address columns of cache schema v26: envelope_address
// keeps NULL for rows where no header address was recorded instead of
// coercing them to the empty string, while email_address resolves those rows
// to the participant's current address. A legacy cache lacking both columns
// reads as NULL for each.
func TestRegisterViews_RecipientAddressColumns(t *testing.T) {
	t.Parallel()
	type addresses struct {
		resolved sql.NullString
		envelope sql.NullString
	}
	scan := func(t *testing.T, builder *parquettest.Builder) (populated, absent addresses) {
		t.Helper()
		dir, cleanup := builder.Build()
		t.Cleanup(cleanup)
		engine := BuildEngine(builder)
		t.Cleanup(func() { _ = engine.Close() })
		require.NoError(t, parquetviews.RegisterViews(t.Context(), engine.db, dir), "RegisterViews")

		err := engine.db.QueryRowContext(
			t.Context(),
			`SELECT email_address, envelope_address FROM message_recipients WHERE recipient_type = 'from'`,
		).Scan(&populated.resolved, &populated.envelope)
		require.NoError(t, err, "scan populated row")
		err = engine.db.QueryRowContext(
			t.Context(),
			`SELECT email_address, envelope_address FROM message_recipients WHERE recipient_type = 'to'`,
		).Scan(&absent.resolved, &absent.envelope)
		require.NoError(t, err, "scan absent row")
		return populated, absent
	}

	t.Run("current cache", func(t *testing.T) {
		assert := assert.New(t)
		builder := parquettest.NewBuilder(t)
		srcID := builder.AddSource("owner@example.com")
		alice := builder.AddParticipant("alice@example.com", "example.com", "Alice")
		bob := builder.AddParticipant("bob@example.com", "example.com", "Bob")
		msgID := builder.AddMessage(parquettest.MessageOpt{Subject: "Hello", SourceID: srcID})
		builder.AddRecipientWithEnvelope(msgID, alice, "from", "Alice", "alice-alias@example.com")
		builder.AddRecipient(msgID, bob, "to", "Bob")

		populated, absent := scan(t, builder)
		alias := sql.NullString{String: "alice-alias@example.com", Valid: true}
		assert.Equal(alias, populated.envelope)
		assert.Equal(alias, populated.resolved,
			"a recorded header address is also the resolved address")
		assert.Equal(sql.NullString{}, absent.envelope,
			"row without a recorded address reads as NULL, not ''")
		assert.Equal(sql.NullString{String: "bob@example.com", Valid: true}, absent.resolved,
			"row without a recorded address resolves to the participant's address")
	})

	t.Run("legacy cache without the columns", func(t *testing.T) {
		builder := parquettest.NewBuilder(t)
		builder.LegacyRecipientSchema = true
		srcID := builder.AddSource("owner@example.com")
		alice := builder.AddParticipant("alice@example.com", "example.com", "Alice")
		bob := builder.AddParticipant("bob@example.com", "example.com", "Bob")
		msgID := builder.AddMessage(parquettest.MessageOpt{Subject: "Hello", SourceID: srcID})
		builder.AddFrom(msgID, alice, "Alice")
		builder.AddTo(msgID, bob, "Bob")

		populated, absent := scan(t, builder)
		assert.Equal(t, addresses{}, populated, "legacy cache carries neither column")
		assert.Equal(t, addresses{}, absent)
	})
}

func TestVMessagesKeepUnnamedDirectSenderNamesEmpty(t *testing.T) {
	builder := parquettest.NewBuilder(t)
	builder.AddSource("archive@example.com")
	phone := builder.AddPhoneParticipant("+12025550123", "")
	email := builder.AddParticipant("sender@example.com", "example.com", "")
	ids := []int64{
		builder.AddMessage(parquettest.MessageOpt{SenderID: &phone}),
		builder.AddMessage(parquettest.MessageOpt{SenderID: &email}),
	}
	engine := BuildEngine(builder)
	for _, id := range ids {
		var fromName string
		require.NoError(t, engine.db.QueryRowContext(t.Context(), "SELECT from_name FROM v_messages WHERE id = ?", id).Scan(&fromName))
		assert.Empty(t, fromName, "other readers keep an empty name for unnamed direct senders")
	}
}

func TestMessageRecordsViewFollowsMessageTier(t *testing.T) {
	b := parquettest.NewBuilder(t)
	b.AddSource("archive@example.com")
	fullID := b.AddMessage(parquettest.MessageOpt{Subject: "Order"})
	coldID := b.AddMessage(parquettest.MessageOpt{Subject: "Order"})
	dir, cleanup := b.Build()
	t.Cleanup(cleanup)
	parquettest.RewriteParquet(t, parquettest.FirstRequiredParquet(t, dir, parquetviews.DatasetMessages), parquettest.MessagesCols+", conversation_tier", `
		(1::BIGINT, 1::BIGINT, 'msg1', 200::BIGINT, 'Order', 'Preview', TIMESTAMP '2024-01-15 10:00:00', 0::BIGINT, false, false, 0, NULL::TIMESTAMP, 1::BIGINT, NULL::BIGINT, 'email', NULL::VARCHAR, false, 2024, 1, 'full'),
		(2::BIGINT, 1::BIGINT, 'msg2', 201::BIGINT, 'Order', 'Preview', TIMESTAMP '2024-01-15 10:00:00', 0::BIGINT, false, false, 0, NULL::TIMESTAMP, 1::BIGINT, NULL::BIGINT, 'email', NULL::VARCHAR, false, 2024, 1, 'cold')`)
	recordsDir := filepath.Join(dir, parquetviews.DatasetMessageRecords)
	require.NoError(t, os.MkdirAll(recordsDir, 0o755))
	parquettest.RewriteParquet(t, filepath.Join(recordsDir, "records.parquet"), "message_id, kind",
		fmt.Sprintf("(%d::BIGINT, 'order'), (%d::BIGINT, 'order')", fullID, coldID))
	parquettest.RepublishCacheState(t, dir)
	engine, err := NewDuckDBEngine(t.Context(), dir, "", nil)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, engine.Close()) })

	result, err := engine.QuerySQL(t.Context(), "SELECT message_id FROM message_records")
	require.NoError(t, err)
	assert.Equal(t, [][]any{{fullID}}, result.Rows, "records of messages hidden by conversation policy stay hidden")
}

func TestRegisterViewsLabelCounts(t *testing.T) {
	t.Parallel()
	b := parquettest.NewBuilder(t)
	src := b.AddSource("owner@example.com")
	id := b.AddMessage(parquettest.MessageOpt{SourceID: src, SizeEstimate: 100})
	for _, name := range []string{"Work", "Work", "Receipts", "receipts"} {
		b.AddMessageLabel(id, b.AddLabel(name))
	}
	engine := BuildEngine(b)
	require.NoError(t, parquetviews.RegisterViews(t.Context(), engine.db, engine.analyticsDir))
	for _, name := range []string{"Work", "Receipts", "receipts"} {
		var count, size int64
		require.NoError(t, engine.db.QueryRowContext(t.Context(), "SELECT message_count, total_size FROM v_labels WHERE name = ?", name).Scan(&count, &size))
		assert.Equal(t, int64(1), count)
		assert.Equal(t, int64(100), size)
	}
}
