package cachebuild

import (
	"database/sql"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/importer"
	"go.kenn.io/msgvault/internal/query"
	queryanalytics "go.kenn.io/msgvault/internal/query/analytics"
	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestBuildCacheRelayedAuthors(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "archive.db")
	analytics := filepath.Join(dir, "analytics")
	st := testutil.NewSQLiteTestStoreAt(t, path)
	src, err := st.GetOrCreateSource("gmail", "reader@example.test")
	requirements.NoError(err)
	for _, author := range []struct{ name, login string }{{"Alice", "alice"}, {"Build Bot", "build[bot]"}} {
		raw := []byte("From: " + author.name + " <notifications@github.com>\r\nTo: reader@example.test\r\nX-GitHub-Sender: " + author.login + "\r\nDate: Mon, 01 Jan 2024 12:00:00 +0000\r\nSubject: Notice\r\n\r\nHello")
		requirements.NoError(importer.IngestRawMessage(t.Context(), st, src.ID, src.Identifier, "", nil, author.login, author.login, raw, time.Time{}, slog.Default(), nil))
	}
	author, err := st.EnsureParticipantByIdentifier("github", "alice", "Alice")
	requirements.NoError(err)
	raw := []byte("From: Alice <old@old.test>\r\nTo: reader@example.test\r\nDate: Mon, 01 Jan 2024 12:00:00 +0000\r\nSubject: Ordinary\r\n\r\nHello")
	requirements.NoError(importer.IngestRawMessage(t.Context(), st, src.ID, src.Identifier, "", nil, "ordinary", "ordinary", raw, time.Time{}, slog.Default(), nil))
	alias, err := st.EnsureParticipant("old@old.test", "Alice", "old.test")
	requirements.NoError(err)
	contact, err := st.EnsureParticipant("alice@example.test", "Alice", "example.test")
	requirements.NoError(err)
	requirements.NoError(st.MergeParticipants(author, contact))
	requirements.NoError(st.MergeParticipants(alias, contact))
	requirements.NoError(st.Close())
	_, err = Build(t.Context(), path, analytics, false)
	requirements.NoError(err)
	archive, err := query.NewArchiveDuckDBEngine(t.Context(), analytics)
	requirements.NoError(err)
	engine := &queryanalytics.Engine{DuckDBEngine: archive}
	t.Cleanup(func() { _ = engine.Close() })
	ids := make(map[int64]bool)
	for _, login := range []string{"alice", "build[bot]"} {
		people, err := engine.SearchPeople(t.Context(), query.PersonSearchRequest{Query: login, Page: query.PageSpec{Limit: 10}})
		requirements.NoError(err)
		requirements.Len(people.Rows, 1)
		want := int64(1)
		if login == "alice" {
			want = 2
		}
		assertions.Equal(want, people.Rows[0].ActivityCount)
		ids[people.Rows[0].CanonicalID()] = true
	}
	assertions.Len(ids, 2)
}

func TestRefreshRelatedCacheStatsRelayedSender(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	db, err := sql.Open("duckdb", smallDuckDB)
	requirements.NoError(err)
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.ExecContext(t.Context(), `CREATE SCHEMA sqlite_db;
		CREATE TABLE sqlite_db.sources(id BIGINT, source_type VARCHAR);
		CREATE TABLE sqlite_db.conversations(id BIGINT, source_id BIGINT);
		CREATE TABLE sqlite_db.conversation_policy(conversation_id BIGINT, effective_tier VARCHAR);
		CREATE TABLE sqlite_db.messages(id BIGINT, source_id BIGINT, conversation_id BIGINT, sent_at TIMESTAMP, deleted_at TIMESTAMP);
		INSERT INTO sqlite_db.sources VALUES (1, 'gmail');
		CREATE TABLE sqlite_db.participants(id BIGINT, email_address VARCHAR, domain VARCHAR);
		CREATE TABLE sqlite_db.message_recipients(message_id BIGINT, participant_id BIGINT, recipient_type VARCHAR, email_address VARCHAR, is_relayed BOOLEAN);
		INSERT INTO sqlite_db.messages VALUES (1, 1, NULL, '2024-01-01', NULL), (2, 1, NULL, '2024-01-01', NULL);
		INSERT INTO sqlite_db.participants VALUES (1, 'author@example.test', 'example.test'), (2, 'other@example.test', 'example.test');
		INSERT INTO sqlite_db.message_recipients VALUES (1, 1, 'from', 'relay@relay.test', true), (2, 2, 'from', 'old@old.test', false)`)
	requirements.NoError(err)
	state := cachepub.CacheSyncState{LastMessageID: 2}
	requirements.NoError(refreshRelatedCacheStats(t.Context(), db, &state, relatedChangeKinds{recipients: true}))
	assertions.Equal(int64(2), state.Stats.UniqueSenders)
	assertions.Equal(int64(2), state.Stats.UniqueDomains)
}
