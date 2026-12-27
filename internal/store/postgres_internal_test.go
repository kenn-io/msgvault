package store

import (
	"database/sql"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPostgresConnConfigRuntimeParams(t *testing.T) {
	assert := assert.New(t)
	cfg, err := postgresConnConfig("postgres://user:pass@example.com:5432/msgvault", true)
	require.NoError(t, err, "postgresConnConfig")

	assert.Equal("30s", cfg.RuntimeParams["statement_timeout"])
	assert.Equal("off", cfg.RuntimeParams["jit"])
	assert.Equal("on", cfg.RuntimeParams["default_transaction_read_only"])
	// hnsw.ef_search must be raised above pgvector's default of 40 so the
	// vector backend's inner ANN over-fetch is not throttled below k.
	assert.Equal(strconv.Itoa(HNSWEfSearch), cfg.RuntimeParams["hnsw.ef_search"])
}

func TestPostgresStoreConnectionsDoNotCompileQueries(t *testing.T) {
	st := newRFC822IDBackfillBackendStore(t)
	if !st.IsPostgreSQL() {
		t.Skip("requires PostgreSQL")
	}
	var jit string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), "SHOW jit").Scan(&jit))
	assert.Equal(t, "off", jit)
}

func TestStoreCloseRunsRegisteredCleanup(t *testing.T) {
	db, err := sql.Open("sqlite3", ":memory:")
	require.NoError(t, err, "open sqlite")

	called := false
	st := &Store{
		db:      newLoggedDB(db, nil),
		dialect: &SQLiteDialect{},
		closeCleanup: func() {
			called = true
		},
	}

	require.NoError(t, st.Close(), "Close")
	assert.True(t, called, "Close did not run registered cleanup")
}
