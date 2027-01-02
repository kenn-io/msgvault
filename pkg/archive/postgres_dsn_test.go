package archive

import (
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPostgreSQLConnectionURLPreservesKeywordDSNWithSchema(t *testing.T) {
	t.Parallel()
	pg := PostgreSQL{
		URL:    "host=127.0.0.1 port=5432 dbname=mail user=alice",
		Schema: "archive_a",
	}
	connStr, err := pg.connectionURL("extensions", "")
	require.NoError(t, err)
	assert.Contains(t, connStr, `search_path='"archive_a",pg_catalog,"extensions"'`)

	parsed, err := pgx.ParseConfig(connStr)
	require.NoError(t, err)
	assert.Equal(t, "127.0.0.1", parsed.Host)
	assert.Equal(t, uint16(5432), parsed.Port)
	assert.Equal(t, "mail", parsed.Database)
	assert.Equal(t, "alice", parsed.User)
	assert.Equal(t, `"archive_a",pg_catalog,"extensions"`, parsed.RuntimeParams["search_path"])
}
