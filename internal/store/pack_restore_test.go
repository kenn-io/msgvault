package store

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store/packcatalog"
	"go.kenn.io/msgvault/internal/testutil/dbtest"
)

func TestLooseMetadataClearDoesNotCreatePackSchema(t *testing.T) {
	db := dbtest.OpenHistoricalRestoreDB(t)
	st := &Store{db: newLoggedDB(db, nil), dialect: &SQLiteDialect{}}

	require.NoError(t, packcatalog.New(st).ClearPackMetadata(t.Context()))

	assert.Equal(t, []string{"attachments"}, dbtest.ListSQLiteObjects(t, db, "table"))
	assert.Empty(t, dbtest.ListSQLiteObjects(t, db, "index", "sqlite_autoindex_%"))
}
