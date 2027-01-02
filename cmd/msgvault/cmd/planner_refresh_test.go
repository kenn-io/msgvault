package cmd

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/store/sqliteplanner"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/cachetest"
	"go.kenn.io/msgvault/internal/testutil/dbtest"
)

func TestDaemonArchiveReloadsPlannerStatistics(t *testing.T) {
	for _, mode := range []string{"success", "fail", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			require, assert := require.New(t), assert.New(t)
			// Keep the fixture above the sample limit so a sampled ANALYZE in
			// this process could not reproduce the external writer's full statistics.
			t.Cleanup(sqliteplanner.OverrideSampledAnalysisLimitForTest(50))
			path := filepath.Join(t.TempDir(), "archive.db")
			s := testutil.NewSQLiteTestStoreAt(t, path)
			s.DB().SetMaxOpenConns(2)
			s.DB().SetMaxIdleConns(2)
			fixture := &dbtest.TestDB{DB: s.DB(), T: t}
			source := fixture.AddSource(dbtest.SourceOpts{Identifier: "account@example.com"})
			conversation := fixture.AddConversation(dbtest.ConversationOpts{SourceID: source})
			_, err := s.DB().ExecContext(t.Context(), `
				WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i + 1 FROM n WHERE i < 202)
				INSERT INTO messages (source_id, conversation_id, source_message_id, message_type, sent_at)
				SELECT ?, ?, 'filler-' || i, 'email', printf('%04d-01-01 00:00:00', 2000 + i % 20) FROM n`, source, conversation)
			require.NoError(err)
			otherSource := fixture.AddSource(dbtest.SourceOpts{Identifier: "other@example.com"})
			otherConversation := fixture.AddConversation(dbtest.ConversationOpts{SourceID: otherSource})
			_, err = s.DB().ExecContext(t.Context(), `INSERT INTO messages (source_id, conversation_id, source_message_id, message_type, sent_at)
				VALUES (?, ?, 'other', 'email', '2010-01-02 00:00:00')`, otherSource, otherConversation)
			require.NoError(err)
			adapter := &storeAPIAdapter{store: s}
			const query = `SELECT id FROM messages WHERE source_id=? AND sent_at>=? AND sent_at<?`
			args := []any{source, "2010-01-01 00:00:00", "2010-01-08 00:00:00"}
			var held []*sql.Conn
			for range 2 {
				assert.Contains(cachetest.ExplainQueryPlan(t, s, query, args...), "idx_messages_source")
				conn, err := s.DB().Conn(t.Context())
				require.NoError(err)
				held = append(held, conn)
				t.Cleanup(func() { _ = conn.Close() })
			}
			for _, conn := range held {
				require.NoError(conn.Close())
			}
			db, err := sql.Open("sqlite3", path)
			require.NoError(err)
			_, err = db.ExecContext(t.Context(), "PRAGMA analysis_limit=0; ANALYZE messages")
			require.NoError(err)
			require.NoError(db.Close())
			adapter.config = lifecycleTestConfig(filepath.Dir(path))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			cmdArgs := []string{"remove-account", "account@example.com", "--dry-run", "--log-sql"}
			if mode == "fail" {
				cmdArgs[1] = "missing@example.com"
			}
			err = adapter.RunCLICommand(ctx, api.CLIRunRequest{Args: cmdArgs}, func(api.CLIRunEvent) error {
				if mode == "cancel" {
					cancel()
				}
				return nil
			})
			switch mode {
			case "success":
				require.NoError(err)
			case "cancel":
				require.ErrorIs(err, context.Canceled)
			case "fail":
				require.EqualError(err, cliSubprocessExitSentinel)
			}
			var stat string
			require.NoError(s.DB().QueryRowContext(t.Context(), `SELECT stat FROM sqlite_stat1 WHERE idx='idx_messages_source'`).Scan(&stat))
			assert.Equal("204 102", stat, "reload preserves the external writer's full statistics")
			// Reserve each checked connection until every serving slot is checked.
			for range 2 {
				assert.Contains(cachetest.ExplainQueryPlan(t, s, query, args...), "idx_messages_sent_at")
				conn, err := s.DB().Conn(t.Context())
				require.NoError(err)
				defer func() { _ = conn.Close() }()
			}
		})
	}
}
