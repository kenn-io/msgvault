package store_test

import (
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestImessageRawRevisionAdvancesOnArchivedGUIDWrites(t *testing.T) {
	f := storetest.New(t)
	ctx := t.Context()
	if f.Store.IsPostgreSQL() {
		_, ok, err := f.Store.ImessageRawRevisionContext(ctx)
		require.NoError(t, err)
		assert.False(t, ok, "PostgreSQL has no revision triggers")
		return
	}
	id := f.PersistEmail(storetest.EmailSpec{From: "alex@example.test", To: []string{storetest.OwnerAddress}, Body: "hi", SentAt: time.Now()})
	exec := func(statement string, args ...any) {
		t.Helper()
		_, err := f.Store.DB().ExecContext(ctx, f.Store.Rebind(statement), args...)
		require.NoError(t, err)
	}
	revision := func() int64 {
		t.Helper()
		got, ok, err := f.Store.ImessageRawRevisionContext(ctx)
		require.NoError(t, err)
		require.True(t, ok)
		return got
	}
	exec(`DELETE FROM message_raw WHERE message_id = ?`, id)
	for _, step := range []struct {
		name      string
		statement string
		args      []any
		advances  bool
	}{
		{"mime raw insert", `INSERT INTO message_raw(message_id,raw_data,raw_format,compression) VALUES (?, x'01', 'mime', 'none')`, []any{id}, false},
		{"mime raw update", `UPDATE message_raw SET raw_data = x'02' WHERE message_id = ?`, []any{id}, false},
		{"mime raw delete", `DELETE FROM message_raw WHERE message_id = ?`, []any{id}, false},
		{"imessage raw insert", `INSERT INTO message_raw(message_id,raw_data,raw_format,compression) VALUES (?, x'01', 'imessage_json', 'none')`, []any{id}, true},
		{"no-op upsert", `INSERT INTO message_raw(message_id,raw_data,raw_format,compression) VALUES (?, x'01', 'imessage_json', 'none')
			ON CONFLICT(message_id) DO UPDATE SET raw_data = excluded.raw_data, raw_format = excluded.raw_format, compression = excluded.compression`, []any{id}, false},
		{"payload update", `UPDATE message_raw SET raw_data = x'03' WHERE message_id = ?`, []any{id}, true},
		{"compression update", `UPDATE message_raw SET compression = 'zlib' WHERE message_id = ?`, []any{id}, true},
		{"encryption version update", `UPDATE message_raw SET encryption_version = 1 WHERE message_id = ?`, []any{id}, false},
		{"soft delete", `UPDATE messages SET deleted_from_source_at = CURRENT_TIMESTAMP WHERE id = ?`, []any{id}, false},
		{"source message id change", `UPDATE messages SET source_message_id = source_message_id || 'x' WHERE id = ?`, []any{id}, true},
		{"source id re-key to same value", `UPDATE messages SET source_id = source_id, source_message_id = source_message_id WHERE id = ?`, []any{id}, false},
		{"message delete cascades to raw", `DELETE FROM messages WHERE id = ?`, []any{id}, true},
	} {
		before := revision()
		exec(step.statement, step.args...)
		after := revision()
		if step.advances {
			assert.Greater(t, after, before, step.name)
		} else {
			assert.Equal(t, before, after, step.name)
		}
	}
}

func TestImessageRawRevisionTriggersAfterUpgrade(t *testing.T) {
	if os.Getenv("MSGVAULT_TEST_DB") != "" {
		t.Skip("SQLite-specific")
	}
	f := storetest.New(t)
	ctx := t.Context()
	for _, name := range []string{"insert", "update", "delete", "messages_rekey"} {
		_, err := f.Store.DB().ExecContext(ctx, `DROP TRIGGER trg_imessage_raw_revision_`+name)
		require.NoError(t, err)
	}
	_, err := f.Store.DB().ExecContext(ctx, `UPDATE archive_metadata SET value = ? WHERE key = 'schema_version'`, strconv.Itoa(store.SchemaVersion-1))
	require.NoError(t, err)
	require.NoError(t, f.Store.InitSchemaUnlessCurrentContext(ctx))

	id := f.PersistEmail(storetest.EmailSpec{From: "alex@example.test", To: []string{storetest.OwnerAddress}, Body: "hi", SentAt: time.Now()})
	_, err = f.Store.DB().ExecContext(ctx, `DELETE FROM message_raw WHERE message_id = ?`, id)
	require.NoError(t, err)
	before, ok, err := f.Store.ImessageRawRevisionContext(ctx)
	require.NoError(t, err)
	require.True(t, ok)
	_, err = f.Store.DB().ExecContext(ctx, f.Store.Rebind(
		`INSERT INTO message_raw(message_id,raw_data,raw_format,compression) VALUES (?, x'01', 'imessage_json', 'none')`), id)
	require.NoError(t, err)
	after, _, err := f.Store.ImessageRawRevisionContext(ctx)
	require.NoError(t, err)
	assert.Greater(t, after, before, "an upgraded archive advances the revision on iMessage raw writes")
}
