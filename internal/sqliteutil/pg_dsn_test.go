package sqliteutil

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIsPostgresDSN(t *testing.T) {
	t.Parallel()
	for _, dsn := range []string{
		"postgres://user:secret@127.0.0.1:5432/mail",
		"postgresql://user:secret@127.0.0.1:5432/mail",
		"POSTGRES://user:secret@127.0.0.1:5432/mail",
		"  postgres://user:secret@127.0.0.1:5432/mail  ",
		"host=127.0.0.1 port=5432 dbname=mail password=secret",
		"  host=127.0.0.1 dbname=mail user='my user' password='s e c r e t'  ",
		"dbname=mail sslmode=disable",
	} {
		assert.True(t, IsPostgresDSN(dsn), "expected postgres DSN: %q", dsn)
	}
	for _, dsn := range []string{
		"",
		"/tmp/msgvault.db",
		"/tmp/archive=2024/msgvault.db",
		"archive=2024/msgvault.db",
		"archive=2024",
		"file:/tmp/msgvault.db",
		"mysql://user:secret@127.0.0.1/mail",
		":memory:",
	} {
		assert.False(t, IsPostgresDSN(dsn), "expected non-postgres DSN: %q", dsn)
	}
}

func TestNormalizePostgresDSN(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "postgres://u:p@h/db", NormalizePostgresDSN("  POSTGRES://u:p@h/db "))
	assert.Equal(t, "postgresql://u:p@h/db", NormalizePostgresDSN("PostgreSQL://u:p@h/db"))
	assert.Equal(t, "host=127.0.0.1 dbname=mail", NormalizePostgresDSN("  host=127.0.0.1 dbname=mail  "))
}

func TestValidateSQLiteDSN(t *testing.T) {
	t.Parallel()
	err := ValidateSQLiteDSN("mysql://user:topsecret@127.0.0.1/mail")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "mysql")
	assert.NotContains(t, err.Error(), "topsecret")

	err = ValidateSQLiteDSN("something password=topsecret")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "topsecret")

	assert.NoError(t, ValidateSQLiteDSN("/tmp/archive=2024/msgvault.db"))
	assert.NoError(t, ValidateSQLiteDSN("file:/tmp/msgvault.db"))
}

func TestRedactDatabaseDSN(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "postgres://127.0.0.1:5432/mail", RedactDatabaseDSN("POSTGRES://alice:topsecret@127.0.0.1:5432/mail?sslmode=require"))
	redacted := RedactDatabaseDSN("host=127.0.0.1 port=5432 dbname=mail password=topsecret sslpassword=othersecret")
	assert.NotContains(t, redacted, "topsecret")
	assert.NotContains(t, redacted, "othersecret")
	assert.Contains(t, redacted, "host=127.0.0.1")
	assert.Contains(t, redacted, "password=<redacted>")
}

func TestResolveDSNPreservesQuestionMarkInFolderName(t *testing.T) {
	t.Parallel()
	rawPath := filepath.Join(t.TempDir(), "mail? alice", "msgvault.db")
	normalized, fsPath, err := ResolveDSN(rawPath)
	require.NoError(t, err)
	assert.Equal(t, rawPath, fsPath)
	assert.Contains(t, normalized, "file:")
	assert.Contains(t, normalized, "%3F")

	uri := FileURI(rawPath)
	norm2, fsPath2, err := ResolveDSN(uri)
	require.NoError(t, err)
	assert.Equal(t, rawPath, fsPath2)
	assert.Equal(t, uri, norm2)
}
