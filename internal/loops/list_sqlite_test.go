//go:build cgo

package loops_test

import (
	"testing"
	"time"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/loops"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestListCommitsEvidenceByPage(t *testing.T) {
	testutil.SkipIfPostgres(t, "uses SQLite's commit hook")
	f := storetest.New(t)
	for i := range 20 {
		f.PersistEmail(storetest.EmailSpec{Thread: "long", From: alex, To: []string{me}, Body: "Any update?", SentAt: ago(4*day + time.Duration(i)*time.Minute)})
	}
	db := f.Store.DB()
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(t.Context())
	require.NoError(t, err)
	var commits int
	require.NoError(t, conn.Raw(func(raw any) error {
		raw.(*sqlite3.SQLiteConn).RegisterCommitHook(func() int {
			commits++
			return 0
		})
		return nil
	}))
	require.NoError(t, conn.Close())

	result, err := loops.List(t.Context(), f.Store, loops.Options{}, now)
	require.NoError(t, err)
	require.Len(t, result.Loops, 1)
	assert.Equal(t, 2, commits, "one reservation and one save for the whole page")
}
