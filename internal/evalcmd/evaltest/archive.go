//go:build fts5 && sqlite_vec

package evaltest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

// RankingArchive builds a small real archive in which BM25
// relevance and reverse-chronological order disagree, and in which one
// matching message has been deleted from its source account.
//
//	m1  2020-01-01  subject hit, short body  — most relevant, oldest
//	m2  2024-01-01  body hit, long body      — least relevant, newest
//	m3  2022-01-01  subject hit              — deleted from source
//
// BM25 weights subject ten times body (see store.SQLiteDialect.FTSSearchClause)
// and normalizes by document length, so the ranking is m1, m3, m2 while the
// date ordering is exactly the reverse. Production FTS search returns the
// former, minus m3.
func RankingArchive(t *testing.T, dataDir string) *store.Store {
	t.Helper()
	dbPath := filepath.Join(dataDir, "msgvault.db")
	s := testutil.NewSQLiteTestStoreAt(t, dbPath)

	// A body long enough that BM25's length normalization can tell the two
	// documents apart, with the query term buried once inside it.
	filler := strings.Repeat("quarterly figures and other unrelated correspondence text ", 60)

	_, err := s.DB().ExecContext(t.Context(), `
INSERT INTO sources (id, source_type, identifier) VALUES (1, 'gmail', 'me@example.com');
INSERT INTO conversations (id, source_id, source_conversation_id, conversation_type) VALUES
	(1, 1, 'thread-1', 'email_thread'),
	(2, 1, 'thread-2', 'email_thread'),
	(3, 1, 'thread-3', 'email_thread');
INSERT INTO messages (id, conversation_id, source_id, source_message_id, message_type, subject, sent_at, size_estimate, deleted_from_source_at) VALUES
	(1, 1, 1, '<m1@example.com>', 'email', 'Lease renewal terms', '2020-01-01T00:00:00Z', 100, NULL),
	(2, 2, 1, '<m2@example.com>', 'email', 'Weekly digest',       '2024-01-01T00:00:00Z', 100, NULL),
	(3, 3, 1, '<m3@example.com>', 'email', 'Lease renewal notice','2022-01-01T00:00:00Z', 100, '2023-06-01T00:00:00Z');
`)
	require.NoError(t, err, "seed messages")

	for _, b := range []struct {
		id   int64
		body string
	}{
		{1, "Signed and returned."},
		{2, filler + " renewal " + filler},
		{3, "Notice served."},
	} {
		_, err = s.DB().ExecContext(
			t.Context(),
			`INSERT INTO message_bodies (message_id, body_text) VALUES (?, ?)`, b.id, b.body)
		require.NoError(t, err, "seed body %d", b.id)
	}

	// Index through the production backfill rather than writing messages_fts
	// by hand, so the test scores the documents production would have built.
	indexed, err := s.BackfillFTS(nil)
	require.NoError(t, err, "backfill FTS")
	require.EqualValues(t, 3, indexed, "every message must be indexed")
	return s
}

// TwoSourceArchive builds an archive with two connected accounts whose
// source-assigned ids overlap, which is the shape a multi-source archiver
// routinely ends up in and no single-account benchmark corpus ever has.
//
//	source 1 (gmail)     thread-1 / <shared@example.com>, thread-1 / <s1-only@example.com>
//	source 2 (whatsapp)  thread-1 / <shared@example.com>
//
// Both the message id and the conversation id are shared across the two
// sources, and every message is live, so retrieval can return either copy.
// Passing shareMessageID=false keeps the message ids disjoint while leaving the
// conversation ids shared, so a test can tell the two doc-keys apart.
func TwoSourceArchive(t *testing.T, dataDir string, shareMessageID bool) *store.Store {
	t.Helper()
	require := require.New(t)

	s := testutil.NewSQLiteTestStoreAt(t, filepath.Join(dataDir, "msgvault.db"))

	secondMessageID := "<shared@example.com>"
	if !shareMessageID {
		secondMessageID = "<s2-only@example.com>"
	}
	_, err := s.DB().ExecContext(t.Context(), `
INSERT INTO sources (id, source_type, identifier) VALUES
	(1, 'gmail', 'me@example.com'),
	(2, 'whatsapp', '+15550100');
INSERT INTO conversations (id, source_id, source_conversation_id, conversation_type) VALUES
	(1, 1, 'thread-1', 'email_thread'),
	(2, 2, 'thread-1', 'whatsapp_chat');
INSERT INTO messages
	(id, conversation_id, source_id, source_message_id, message_type, subject, sent_at, size_estimate) VALUES
	(1, 1, 1, '<shared@example.com>',  'email',    'Lease renewal terms', '2020-01-01T00:00:00Z', 100),
	(2, 1, 1, '<s1-only@example.com>', 'email',    'Re: Lease renewal',   '2020-01-02T00:00:00Z', 100),
	(3, 2, 2, ?,                       'whatsapp', 'Lease renewal chat',  '2020-01-03T00:00:00Z', 100);
`, secondMessageID)
	require.NoError(err, "seed two-source archive")

	for id, body := range map[int64]string{
		1: "Signed and returned.",
		2: "Counter-signed.",
		3: "Unrelated chat that happens to reuse the id.",
	} {
		_, err = s.DB().ExecContext(
			t.Context(),
			`INSERT INTO message_bodies (message_id, body_text) VALUES (?, ?)`, id, body)
		require.NoError(err, "seed body %d", id)
	}
	indexed, err := s.BackfillFTS(nil)
	require.NoError(err, "backfill FTS")
	require.EqualValues(3, indexed, "every message must be indexed")
	return s
}

// WriteFile writes one of the run's input files and returns its path.
func WriteFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600), "write %s", name)
	return path
}
