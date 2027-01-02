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
		"host = 127.0.0.1 port = 5432 dbname = my\\ db password = secret",
		"host=localhost dbname=mail user=Åke",
		"host=localhost dbname=mail hnsw.ef_search=40",
		"host=localhost dbname=mail user=alice\u00a0smith",
		"password=EXAMPLE host=localhost dbname=mail application_name=https://app.example",
		"dbname=mail sslmode=disable",
		"dbname=team\\ mail",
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
		"user=alice/archive.db",
		`user=alice\archive.db`,
	} {
		assert.False(t, IsPostgresDSN(dsn), "expected non-postgres DSN: %q", dsn)
	}
}

func TestNormalizePostgresDSN(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "postgres://u:p@h/db", NormalizePostgresDSN("  POSTGRES://u:p@h/db "))
	assert.Equal(t, "postgresql://u:p@h/db", NormalizePostgresDSN("PostgreSQL://u:p@h/db"))
	assert.Equal(t, "host=127.0.0.1 dbname=mail password=a\\ ", NormalizePostgresDSN("host=127.0.0.1 dbname=mail password=a\\ "))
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

	err = ValidateSQLiteDSN("sslpassword='unterminatedsecret")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "unterminatedsecret")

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

	withSchemeVal := RedactDatabaseDSN("password=topsecret host=localhost dbname=mail application_name=https://app.example")
	assert.NotContains(t, withSchemeVal, "topsecret")
	assert.Contains(t, withSchemeVal, "password=<redacted>")
	assert.Contains(t, withSchemeVal, "application_name=https://app.example")

	spaced := RedactDatabaseDSN("host = 127.0.0.1 dbname = my\\ db password = topsecret")
	assert.NotContains(t, spaced, "topsecret")
	assert.Contains(t, spaced, "password=<redacted>")

	emptyVal := RedactDatabaseDSN("port=invalid dbname= password=example")
	assert.NotContains(t, emptyVal, "example")
	assert.Contains(t, emptyVal, "<redacted>")
}

func TestResolveDSNPreservesQuestionMarkInFolderNameAndSQLiteOptions(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	rawPath := filepath.Join(dir, "mail? alice", "msgvault.db")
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

	locPath := filepath.Join(dir, "mail.db")
	normLoc, fsLoc, err := ResolveDSN(locPath + "?_loc=Europe/Paris")
	require.NoError(t, err)
	assert.Equal(t, locPath, fsLoc)
	assert.Equal(t, locPath+"?_loc=Europe/Paris", normLoc)

	qWithOpt := rawPath + "?_busy_timeout=1200"
	normOpt, fsOpt, err := ResolveDSN(qWithOpt)
	require.NoError(t, err)
	assert.Equal(t, rawPath, fsOpt)
	assert.Equal(t, FileURI(rawPath)+"?_busy_timeout=1200", normOpt)

	stmtCachePath := filepath.Join(dir, "mail.db")
	normStmt, fsStmt, err := ResolveDSN(stmtCachePath + "?_stmt_cache_size=0")
	require.NoError(t, err)
	assert.Equal(t, stmtCachePath, fsStmt)
	assert.Equal(t, stmtCachePath+"?_stmt_cache_size=0", normStmt)

	trailingAmpPath := filepath.Join(dir, "archive.db")
	normAmp, fsAmp, err := ResolveDSN(trailingAmpPath + "?_busy_timeout=5432&")
	require.NoError(t, err)
	assert.Equal(t, trailingAmpPath, fsAmp)
	assert.Equal(t, trailingAmpPath+"?_busy_timeout=5432&", normAmp)

	modeofFolder := filepath.Join(dir, "mail?modeof=alice", "archive.db")
	normModeof, fsModeof, err := ResolveDSN(modeofFolder)
	require.NoError(t, err)
	assert.Equal(t, modeofFolder, fsModeof)
	assert.Equal(t, FileURI(modeofFolder), normModeof)

	encodedKeyPath := filepath.Join(dir, "archive.db")
	normEnc, fsEnc, err := ResolveDSN(encodedKeyPath + "?%5Fbusy_timeout=1234")
	require.NoError(t, err)
	assert.Equal(t, encodedKeyPath, fsEnc)
	assert.Equal(t, encodedKeyPath+"?%5Fbusy_timeout=1234", normEnc)

	extraParamPath := filepath.Join(dir, "archive.db")
	normExtra, fsExtra, err := ResolveDSN(extraParamPath + "?_busy_timeout=1234&custom=1")
	require.NoError(t, err)
	assert.Equal(t, extraParamPath, fsExtra)
	assert.Equal(t, extraParamPath+"?_busy_timeout=1234&custom=1", normExtra)

	normFlag, fsFlag, err := ResolveDSN(extraParamPath + "?_busy_timeout=1234&custom")
	require.NoError(t, err)
	assert.Equal(t, extraParamPath, fsFlag)
	assert.Equal(t, extraParamPath+"?_busy_timeout=1234&custom", normFlag)
}
