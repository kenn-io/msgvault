//go:build cgo

package store

import (
	"path/filepath"
	"testing"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/sqliteutil"
)

func TestConversationPolicyPeopleMovedBatch(t *testing.T) {
	ctx := t.Context()
	s, person, source, first, _ := policyFactFixtureFor(t, "employment", `{"organization":{"name":"Policy Company","domain":"policy.example"},"title":"Engineer"}`, nil)
	if s.IsPostgreSQL() {
		t.Skip("counts SQLite refresh transactions")
	}
	claim := personFactProjectionClaim(person, projectionTargetBySlug(t, s, AttributeSlugPrimaryChannel), `"chat"`, "channel")
	addIndependentPolicyEvidence(t, s, person, source, first, "independent", claim)
	_, err := s.db.Exec(`UPDATE messages SET conversation_id=(SELECT conversation_id FROM messages WHERE id=?) WHERE source_id=?`, first, source)
	require.NoError(t, err)
	_, err = s.db.Exec(`INSERT INTO conversation_policy_people_refresh_messages SELECT id, 1 FROM messages WHERE source_id=?`, source)
	require.NoError(t, err)
	var cited int
	require.NoError(t, s.db.QueryRow(`SELECT COUNT(DISTINCT cited_message_id) FROM person_fact_evidence WHERE person_id=?`, person).Scan(&cited))
	require.Equal(t, 2, cited)
	var queued int
	require.NoError(t, s.db.QueryRow(`SELECT COUNT(*) FROM conversation_policy_people_refresh_messages`).Scan(&queued))
	require.Equal(t, 2, queued)

	// The authorizer counts compilations, so disable statement reuse.
	path := filepath.Join(t.TempDir(), "batch.db")
	_, err = s.db.Exec("VACUUM INTO ?", path)
	require.NoError(t, err)
	s, err = OpenForTest(ctx, path+"?_stmt_cache_size=0")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, s.Close()) })
	s.DB().SetMaxOpenConns(1)
	conn, err := s.DB().Conn(ctx)
	require.NoError(t, err)
	var begins int
	require.NoError(t, conn.Raw(func(raw any) error {
		sqliteConn, ok := sqliteutil.SQLiteConnection(raw)
		require.True(t, ok)
		sqliteConn.RegisterAuthorizer(func(action int, op, _, _ string) int {
			if action == sqlite3.SQLITE_TRANSACTION && op == "BEGIN" {
				begins++
			}
			return sqlite3.SQLITE_OK
		})
		return nil
	}))
	require.NoError(t, conn.Close())
	require.NoError(t, s.refreshConversationPolicyMovedMessagePeople(ctx))
	assert.Equal(t, 1, begins)
	require.NoError(t, s.db.QueryRow(`SELECT COUNT(*) FROM conversation_policy_people_refresh_messages`).Scan(&queued))
	assert.Zero(t, queued)
}
