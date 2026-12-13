package cmd

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/duckdbutil"
	"go.kenn.io/msgvault/internal/query"
)

func TestDaemonArchiveSQLUsesRestrictedEngine(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	c, s := openTestDaemonAnalyticsStore(t)
	c.Analytics.AutoBuildCache = false
	_, err := s.DB().ExecContext(t.Context(), `
		INSERT INTO sources (id, source_type, identifier) VALUES (1, 'gmail', 'user@example.com');
		INSERT INTO conversations (id, source_id, source_conversation_id, conversation_type)
			VALUES (1, 1, 'thread-1', 'email_thread');
		INSERT INTO messages (id, source_id, source_message_id, conversation_id, message_type, sent_at)
			VALUES (1, 1, 'message-1', 1, 'email', '2024-01-01 00:00:00');
	`)
	requirements.NoError(err)
	_, err = buildCache(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
	requirements.NoError(err)
	ownerEngine, err := openDaemonDuckDBEngine(t.Context(), c, s)
	requirements.NoError(err)
	t.Cleanup(func() { requirements.NoError(ownerEngine.Close()) })
	jobs := newCacheBuildJobs(t.Context(), nil, func(context.Context, buildCacheMode) error { return nil })

	result, accepted, err := runDaemonSQLQueryWithJobs(t.Context(), c, s, ownerEngine,
		"SELECT COUNT(*) FROM messages", daemonSQLQueryOptions{archiveOnly: true}, jobs)
	requirements.NoError(err)
	assertions.Nil(accepted)
	requirements.Len(result.Rows, 1)
	assertions.EqualValues(1, result.Rows[0][0])

	outside := filepath.Join(t.TempDir(), "outside.txt")
	requirements.NoError(os.WriteFile(outside, []byte("synthetic outside content"), 0o600))
	sql := "SELECT content FROM read_text('" + strings.ReplaceAll(filepath.ToSlash(outside), "'", "''") + "')"
	_, _, err = runDaemonSQLQueryWithJobs(t.Context(), c, s, ownerEngine,
		sql, daemonSQLQueryOptions{archiveOnly: true}, jobs)
	requirements.Error(err)
	assertions.Contains(err.Error(), "Permission Error")

	result, _, err = runDaemonSQLQueryWithJobs(t.Context(), c, s, ownerEngine,
		sql, daemonSQLQueryOptions{}, jobs)
	requirements.NoError(err)
	assertions.Equal("synthetic outside content", result.Rows[0][0])
}

func TestDaemonRequestSQLEngineMemoryLimit(t *testing.T) {
	for _, tc := range []struct{ name, configured, want string }{
		{"unset", "", "488.2 MiB"},
		{"explicit", "1GiB", "1.0 GiB"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requirements := require.New(t)
			c, s := openTestDaemonAnalyticsStore(t)
			c.Analytics.AutoBuildCache = false
			c.Analytics.QueryMemoryLimit = tc.configured
			_, err := buildCache(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
			requirements.NoError(err)
			jobs := newCacheBuildJobs(t.Context(), nil, func(context.Context, buildCacheMode) error { return nil })

			// A nil owner engine makes both routes open a per-request engine.
			for _, archiveOnly := range []bool{true, false} {
				result, _, err := runDaemonSQLQueryWithJobs(t.Context(), c, s, nil,
					"SELECT current_setting('memory_limit')",
					daemonSQLQueryOptions{archiveOnly: archiveOnly}, jobs)
				requirements.NoError(err)
				requirements.Len(result.Rows, 1)
				assert.Equal(t, tc.want, result.Rows[0][0], "archiveOnly=%t", archiveOnly)
			}
		})
	}
}

func TestDaemonDuckDBEngineMemoryLimit(t *testing.T) {
	// DuckDB reports 512MB, the fixed per-request default, as 488.2 MiB.
	const fixed = "488.2 MiB"
	for _, tc := range []struct{ name, configured string }{
		{"unset", ""},
		{"explicit", "1GiB"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requirements := require.New(t)
			if tc.configured == "" {
				// DuckDB rounds what it reports, so budgets just above the floor
				// look like the fixed default too.
				db, err := duckdbutil.Open(t.Context(), duckdbutil.InteractivePolicy(t.TempDir()))
				requirements.NoError(err)
				var adaptive string
				requirements.NoError(db.QueryRowContext(t.Context(),
					"SELECT current_setting('memory_limit')").Scan(&adaptive))
				requirements.NoError(db.Close())
				if adaptive == fixed {
					t.Skip("too little available memory to tell the adaptive default from 512MB")
				}
			}
			c, s := openTestDaemonAnalyticsStore(t)
			c.Analytics.AutoBuildCache = false
			c.Analytics.QueryMemoryLimit = tc.configured
			_, err := buildCache(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
			requirements.NoError(err)
			e, err := openDaemonDuckDBEngine(t.Context(), c, s)
			requirements.NoError(err)
			t.Cleanup(func() { requirements.NoError(e.Close()) })

			result, err := e.QuerySQL(t.Context(), "SELECT current_setting('memory_limit')")
			requirements.NoError(err)
			requirements.Len(result.Rows, 1)
			if tc.configured == "" {
				assert.NotEqual(t, fixed, result.Rows[0][0])
			} else {
				assert.Equal(t, "1.0 GiB", result.Rows[0][0])
			}
		})
	}
}

func TestDaemonArchiveSQLRejectsLivePolicyDrift(t *testing.T) {
	requirements := require.New(t)

	c, s := openTestDaemonAnalyticsStore(t)
	c.Analytics.AutoBuildCache = false
	_, err := s.DB().ExecContext(t.Context(), `INSERT INTO sources (id,source_type,identifier) VALUES (1,'beeper','cache@example.com'); INSERT INTO conversations (id,source_id,source_conversation_id,conversation_type) VALUES (1,1,'room','group'); INSERT INTO messages (id,source_id,source_message_id,conversation_id,message_type,sent_at) VALUES (1,1,'m1',1,'chat','2024-01-01 00:00:00')`)
	requirements.NoError(err)
	_, err = buildCache(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
	requirements.NoError(err)
	e, err := openDaemonDuckDBEngine(t.Context(), c, s)
	requirements.NoError(err)
	t.Cleanup(func() { require.NoError(t, e.Close()) })
	jobs := newCacheBuildJobs(t.Context(), nil, func(context.Context, buildCacheMode) error { return nil })
	_, _, err = runDaemonSQLQueryWithJobs(t.Context(), c, s, e, "SELECT COUNT(*) FROM messages", daemonSQLQueryOptions{archiveOnly: true}, jobs)
	requirements.NoError(err)
	requirements.NoError(s.SetConversationPolicyOverride(t.Context(), 1, "room", conversationpolicy.Cold))
	_, err = e.QuerySQL(t.Context(), "SELECT COUNT(*) FROM messages")
	requirements.ErrorIs(err, query.ErrCacheUnavailable)
	_, _, err = runDaemonSQLQueryWithJobs(t.Context(), c, s, e, "SELECT COUNT(*) FROM messages", daemonSQLQueryOptions{archiveOnly: true}, jobs)
	requirements.ErrorIs(err, api.ErrSQLQueryEngineUnavailable)
}
