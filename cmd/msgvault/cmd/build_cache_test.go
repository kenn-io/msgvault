package cmd

import (
	"bytes"
	"os"
	"strconv"
	"testing"

	_ "github.com/duckdb/duckdb-go/v2"
	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDaemonBuildCacheChildUsesQuietConsolePolicy(t *testing.T) {
	t.Setenv(daemonCLISubprocessEnv, "")
	t.Setenv(buildCacheDaemonSubprocessEnv, strconv.Itoa(os.Getppid()))
	assert.True(t, isDaemonConsoleSubprocess())
}

func TestRunBuildCacheSubprocessCommandStreamsStderrOnSuccess(t *testing.T) {
	cmd := helperProcessCommand(t.Context(), "stdout-stderr-ok")
	var stderr bytes.Buffer

	err := runBuildCacheSubprocessCommand(cmd, &stderr)

	require.NoError(t, err)
	assert.Equal(t, "cache build warning\n", stderr.String())
}

// TestRunBuildCacheLocalSkipsDeferredIdentityMigration pins that the
// daemon-owned build-cache child never applies the deferred legacy identity
// migration: it can run concurrently with an ingest command, and populating
// account_identities before that ingest's ConfirmDefaultIdentity would
// suppress the source's own address.
func TestRunBuildCacheLocalSkipsDeferredIdentityMigration(t *testing.T) {
	cfg := testConfigValue()

	require := require.New(t)
	assert := assert.New(t)
	c, s := openTestDaemonAnalyticsStore(t)
	testCtx := withTUIConfig(t, c)
	cfg.Identity.Addresses = []string{"legacy@example.com"}
	_, err := s.DB().ExecContext(t.Context(), `
		INSERT INTO sources (id, source_type, identifier) VALUES (1, 'gmail', 'user@example.com');
		INSERT INTO conversations (id, source_id, source_conversation_id, conversation_type, title)
			VALUES (1, 1, 'thread1', 'email_thread', 'Hello');
		INSERT INTO messages (id, conversation_id, source_id, source_message_id, message_type, sent_at, subject, snippet)
			VALUES (1, 1, 1, 'msg1', 'email', '2024-01-15 10:00:00', 'Hello', 'Preview');
	`)
	require.NoError(err, "insert test data")

	output := captureStdout(t)
	err = runBuildCacheLocal(t.Context(), false, true, invocationFromContext(testCtx))
	progress := output()
	require.NoError(err)
	assert.Contains(progress, "Building analytics cache")
	assert.NotContains(progress, "Cache build complete!")

	output = captureStdout(t)
	err = runBuildCacheLocal(t.Context(), false, false, invocationFromContext(testCtx))
	summary := output()
	require.NoError(err)
	assert.Contains(summary, "Cache build complete!")

	var identities int
	require.NoError(s.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM account_identities").Scan(&identities))
	assert.Zero(identities,
		"build-cache child must not apply the deferred legacy identity migration")
}

// TestGlobalConfigFlagArgs verifies that the persistent flags affecting
// config resolution are forwarded to the build-cache subprocess so it
// loads identical configuration to the daemon that spawned it.
func TestGlobalConfigFlagArgs(t *testing.T) {
	tests := []struct {
		name       string
		cfgFile    string
		homeDir    string
		local      bool
		logLevel   string
		verbose    bool
		logSQL     bool
		logSQLSlow int64
		want       []string
	}{
		{name: "none set", want: nil},
		{name: "config only", cfgFile: "/etc/msgvault.toml", want: []string{"--config", "/etc/msgvault.toml"}},
		{name: "home only", homeDir: "/data/msgvault", want: []string{"--home", "/data/msgvault"}},
		{name: "local only", local: true, want: []string{"--local"}},
		{name: "log-level only", logLevel: "info", want: []string{"--log-level", "info"}},
		{name: "verbose only", verbose: true, want: []string{"--verbose"}},
		{name: "log-sql only", logSQL: true, want: []string{"--log-sql"}},
		{name: "log-sql-slow-ms only", logSQLSlow: 250, want: []string{"--log-sql-slow-ms", "250"}},
		{
			name:       "all set",
			cfgFile:    "/etc/msgvault.toml",
			homeDir:    "/data/msgvault",
			local:      true,
			logLevel:   "debug",
			verbose:    true,
			logSQL:     true,
			logSQLSlow: 500,
			want: []string{
				"--config", "/etc/msgvault.toml", "--home", "/data/msgvault", "--local",
				"--log-level", "debug", "--verbose", "--log-sql", "--log-sql-slow-ms", "500",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			options := invocationOptions{
				cfgFile: tt.cfgFile, homeDir: tt.homeDir, useLocal: tt.local,
				logLevel: tt.logLevel, verbose: tt.verbose, logSQL: tt.logSQL,
				logSQLSlow: tt.logSQLSlow,
			}
			assert.Equal(t, tt.want, globalConfigFlagArgs(options))
		})
	}
}

func TestBuildCacheDaemonChildEnvMarksSubprocess(t *testing.T) {
	got := buildCacheDaemonChildEnv([]string{
		"OTHER=value",
		buildCacheDaemonSubprocessEnv + "=0",
	}, 4242)

	assert.Contains(t, got, "OTHER=value", "preserves existing environment")
	assert.Contains(t, got, buildCacheDaemonSubprocessEnv+"=4242", "marks daemon-owned subprocess")
	assert.NotContains(t, got, buildCacheDaemonSubprocessEnv+"=0", "replaces stale marker")
}
