package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newFTSProbeDB(tb testing.TB, columnsizeZero bool) *sql.DB {
	tb.Helper()
	req := require.New(tb)
	db, err := sql.Open("sqlite3", filepath.Join(tb.TempDir(), "probe.db"))
	req.NoError(err)
	tb.Cleanup(func() { req.NoError(db.Close()) })
	_, err = db.ExecContext(tb.Context(), "CREATE TABLE messages (id INTEGER PRIMARY KEY)")
	req.NoError(err)
	options := ""
	if columnsizeZero {
		options = ", columnsize=0"
	}
	_, err = db.ExecContext(tb.Context(), "CREATE VIRTUAL TABLE messages_fts USING fts5(text"+options+")")
	if err != nil && strings.Contains(err.Error(), "no such module: fts5") {
		tb.Skip("FTS5 not available")
	}
	req.NoError(err)
	return db
}

func TestSQLiteFTSProbePresence(t *testing.T) {
	for _, zero := range []bool{false, true} {
		name := "docsize"
		if zero {
			name = "columnsize_zero"
		}
		t.Run(name, func(t *testing.T) {
			assert := assert.New(t)
			req := require.New(t)
			db := newFTSProbeDB(t, zero)
			d := &SQLiteDialect{}
			ctx := t.Context()
			assert.False(d.FTSNeedsBackfill(db))
			assert.False(d.FTSNeedsBackfillQuick(ctx, db))
			_, err := db.ExecContext(t.Context(), "INSERT INTO messages VALUES (1), (2), (3)")
			req.NoError(err)
			assert.True(d.FTSNeedsBackfill(db))
			assert.True(d.FTSNeedsBackfillQuick(ctx, db))
			_, err = db.ExecContext(t.Context(), "INSERT INTO messages_fts(rowid, text) VALUES (1, ''), (3, 'synthetic'), (4, 'extra')")
			req.NoError(err)
			assert.True(d.FTSNeedsBackfill(db), "equal counts must not hide the interior hole")
			assert.False(d.FTSNeedsBackfillQuick(ctx, db), "quick probe only checks the tail")
			_, err = db.ExecContext(t.Context(), "INSERT INTO messages_fts(rowid, text) VALUES (2, '')")
			req.NoError(err)
			assert.False(d.FTSNeedsBackfill(db), "empty text still counts as indexed")
			assert.False(d.FTSNeedsBackfillQuick(ctx, db))
			_, err = db.ExecContext(t.Context(), "DELETE FROM messages_fts WHERE rowid IN (3, 4)")
			req.NoError(err)
			assert.True(d.FTSNeedsBackfill(db))
			assert.True(d.FTSNeedsBackfillQuick(ctx, db))
			_, err = db.ExecContext(t.Context(), "DELETE FROM messages WHERE id = 3")
			req.NoError(err)
			assert.False(d.FTSNeedsBackfill(db), "deleted messages need no index entry")
			_, err = db.ExecContext(t.Context(), "DELETE FROM messages_fts WHERE rowid = 1")
			req.NoError(err)
			assert.True(d.FTSNeedsBackfill(db), "lowest ID hole must be found")
			assert.False(d.FTSNeedsBackfillQuick(ctx, db))
			_, err = db.ExecContext(t.Context(), "INSERT INTO messages VALUES (4)")
			req.NoError(err)
			assert.True(d.FTSNeedsBackfillQuick(ctx, db), "uncancelled probe must find the tail")
			cancelled, cancel := context.WithCancel(ctx)
			cancel()
			assert.False(d.FTSNeedsBackfillQuick(cancelled, db))
		})
	}
}

func TestSQLiteFTSProbeAvoidsStoredContent(t *testing.T) {
	assert := assert.New(t)
	req := require.New(t)
	db := newFTSProbeDB(t, false)
	_, err := db.ExecContext(t.Context(), "INSERT INTO messages VALUES (1), (2), (3)")
	req.NoError(err)
	_, err = db.ExecContext(t.Context(), "INSERT INTO messages_fts(rowid, text) VALUES (1, 'synthetic')")
	req.NoError(err)
	// The row-ID metadata remains usable even if stored content cannot be read.
	_, err = db.ExecContext(t.Context(), "DROP TABLE messages_fts_content")
	req.NoError(err)
	d := &SQLiteDialect{}
	assert.True(d.FTSNeedsBackfill(db))
	assert.True(d.FTSNeedsBackfillQuick(t.Context(), db))
}

func TestSQLiteFTSProbeErrors(t *testing.T) {
	for _, damage := range []string{"DROP TABLE messages_fts", "DROP TABLE messages_fts_docsize; CREATE TABLE messages_fts_docsize (wrong INTEGER)"} {
		t.Run(damage, func(t *testing.T) {
			assert := assert.New(t)
			req := require.New(t)
			db := newFTSProbeDB(t, false)
			_, err := db.ExecContext(t.Context(), "INSERT INTO messages VALUES (1)")
			req.NoError(err)
			_, err = db.ExecContext(t.Context(), damage)
			req.NoError(err)
			d := &SQLiteDialect{}
			assert.False(d.FTSNeedsBackfill(db), "errors must not be treated as gaps")
			_, err = d.FTSNeedsBackfillContext(t.Context(), db)
			req.Error(err, "context probe exposes SQL errors")
			assert.False(d.FTSNeedsBackfillQuick(t.Context(), db))
		})
	}
}

func TestSQLiteFTSProbeQueryPlan(t *testing.T) {
	for _, batch := range []bool{false, true} {
		name := "completeness"
		if batch {
			name = "missing_batch"
		}
		t.Run(name, func(t *testing.T) {
			assert := assert.New(t)
			req := require.New(t)
			db := newFTSProbeDB(t, false)
			query := sqliteFTSNeedsBackfillDocsizeSQL
			var args []any
			if batch {
				_, err := db.ExecContext(t.Context(), `ALTER TABLE messages ADD COLUMN subject TEXT;
					ALTER TABLE messages ADD COLUMN message_type TEXT;
					ALTER TABLE messages ADD COLUMN sender_id INTEGER;
					ALTER TABLE messages ADD COLUMN source_message_id TEXT;
					ALTER TABLE messages ADD COLUMN conversation_id INTEGER;
					CREATE TABLE conversations (id INTEGER PRIMARY KEY, title TEXT);
					CREATE TABLE message_bodies (message_id INTEGER PRIMARY KEY, body_text TEXT);
					CREATE TABLE voice_transcripts (message_id INTEGER, attachment_id INTEGER, vault_uid TEXT, source_id TEXT, source_version_id TEXT, content_version_id TEXT, transcript_text TEXT);
					CREATE TABLE participants (id INTEGER PRIMARY KEY, email_address TEXT, phone_number TEXT, display_name TEXT);
					CREATE TABLE message_recipients (message_id INTEGER, participant_id INTEGER, recipient_type TEXT, display_name TEXT, email_address TEXT, is_relayed BOOLEAN NOT NULL DEFAULT FALSE);
					DROP TABLE messages_fts;
					CREATE VIRTUAL TABLE messages_fts USING fts5(message_id UNINDEXED, subject, body, from_addr, to_addr, cc_addr)`)
				req.NoError(err)
				query, err = (&SQLiteDialect{}).FTSBackfillMissingBatchSQL(t.Context(), db)
				req.NoError(err)
				args = []any{1, 5001}
			}
			rows, err := db.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query, args...)
			req.NoError(err)
			defer func() { req.NoError(rows.Close()) }()
			var details []string
			for rows.Next() {
				var id, parent, unused int
				var detail string
				req.NoError(rows.Scan(&id, &parent, &unused, &detail))
				details = append(details, detail)
			}
			req.NoError(rows.Err())
			plan := strings.Join(details, "\n")
			assert.Contains(plan, "SEARCH d USING INTEGER PRIMARY KEY (rowid=?)")
			assert.NotContains(plan, "VIRTUAL TABLE")
		})
	}
}

func FuzzSQLiteFTSProbePresence(f *testing.F) {
	f.Add([]byte{}, false)
	f.Add([]byte{1, 1, 1}, false)
	f.Add([]byte{1, 0, 1}, false)
	f.Add([]byte{0, 1, 1}, true)
	f.Add([]byte{1, 1, 0}, true)
	f.Fuzz(func(t *testing.T, indexed []byte, zero bool) {
		assert := assert.New(t)
		req := require.New(t)
		db := newFTSProbeDB(t, zero)
		wantGap := false
		// Bound SQLite fixture work at materialization, retaining arbitrary fuzz inputs.
		if len(indexed) > 64 {
			indexed = indexed[:64]
		}
		for offset, present := range indexed {
			id := offset + 1
			_, err := db.ExecContext(t.Context(), "INSERT INTO messages VALUES (?)", id)
			req.NoError(err)
			if present&1 == 0 {
				wantGap = true
				continue
			}
			_, err = db.ExecContext(t.Context(), "INSERT INTO messages_fts(rowid, text) VALUES (?, '')", id)
			req.NoError(err)
		}
		assert.Equal(wantGap, (&SQLiteDialect{}).FTSNeedsBackfill(db))
	})
}

func BenchmarkSQLiteFTSProbe(b *testing.B) {
	req := require.New(b)
	db := newFTSProbeDB(b, false)
	tx, err := db.BeginTx(b.Context(), nil)
	req.NoError(err)
	text := strings.Repeat("synthetic ", 409) + "sample"
	for id := 1; id <= 10000; id++ {
		_, err = tx.ExecContext(b.Context(), "INSERT INTO messages VALUES (?)", id)
		req.NoError(err)
		_, err = tx.ExecContext(b.Context(), "INSERT INTO messages_fts(rowid, text) VALUES (?, ?)", id, text)
		req.NoError(err)
	}
	req.NoError(tx.Commit())
	b.Run("production", func(b *testing.B) {
		req := require.New(b)
		for range b.N {
			req.False((&SQLiteDialect{}).FTSNeedsBackfill(db))
		}
	})
	b.Run("virtual", func(b *testing.B) {
		req := require.New(b)
		for range b.N {
			var gap bool
			err := db.QueryRowContext(b.Context(), sqliteFTSNeedsBackfillVirtualSQL).Scan(&gap)
			req.NoError(err)
			req.False(gap)
		}
	})
}
