package store

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDirectoryIndexLimitsLongNames(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	st, err := OpenForTest(t.Context(), filepath.Join(t.TempDir(), "directory.db"))
	requirements.NoError(err)
	t.Cleanup(func() { assert.NoError(t, st.Close()) })
	requirements.NoError(st.InitSchema())
	count := func(table string, personID int64) (rows int) {
		requirements.NoError(st.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM `+table+` WHERE person_id = ?`, personID).Scan(&rows))
		return rows
	}
	create := func(name string) int64 {
		result, err := st.db.ExecContext(t.Context(), `INSERT INTO persons (vcard_uid, display_name) VALUES (?, ?)`, "uid-"+name[:4], name)
		requirements.NoError(err)
		id, err := result.LastInsertId()
		requirements.NoError(err)
		requirements.NoError(st.withTx(func(tx *loggedTx) error { return st.refreshDirectoryPersonTx(t.Context(), tx, id) }))
		return id
	}

	ordinary := create("Dana Rivers")
	assertions.Equal(2, count("directory_person_tokens", ordinary))
	assertions.Positive(count("directory_person_token_deletes", ordinary))

	long := create(strings.Repeat("ab", 10_000) + " beyond")
	assertions.Equal(1, count("directory_person_tokens", long))
	assertions.Zero(count("directory_person_token_deletes", long))
	var token, order sql.NullString
	requirements.NoError(st.db.QueryRowContext(t.Context(), `SELECT t.token_key, p.order_key FROM directory_people p
		JOIN directory_person_tokens t ON t.person_id = p.person_id WHERE p.person_id = ?`, long).Scan(&token, &order))
	want := directoryKey(strings.Repeat("ab", maxDirectoryQueryRunes/2))
	assertions.Equal(want, token.String)
	assertions.Len(order.String, 2048)
	korean := create(strings.Repeat("김", 1000))
	assertions.Equal(1, count("directory_person_tokens", korean))
	requirements.NoError(st.db.QueryRowContext(t.Context(), `SELECT order_key FROM directory_people WHERE person_id=?`, korean).Scan(&order))
	assertions.Len(order.String, 2048)
}
