package whatsapp

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil"
)

// From createGroupParticipantsImportFixture(t, nil), using wa-crypt-tools 0.1.0:
// waencrypt --type 15 $(printf 'abcd%.0s' {1..16}) msgstore.db testdata/msgstore.db.crypt15
const crypt15Fixture = "testdata/msgstore.db.crypt15"

func TestCrypt15Import(t *testing.T) {
	plain := createGroupParticipantsImportFixture(t, nil)
	decrypted := filepath.Join(t.TempDir(), "msgstore.db")
	require.NoError(t, DecryptCrypt15(crypt15Fixture, strings.Repeat("ABCD ", 16)+"\n", decrypted))
	messages := func(path string) [][4]string {
		st := testutil.NewTestStore(t)
		opts := DefaultOptions()
		opts.Phone = "+12025550123"
		summary, err := NewImporter(st, &NullProgress{}).Import(t.Context(), path, opts)
		require.NoError(t, err)
		require.EqualValues(t, 2, summary.MessagesAdded)
		rows, err := st.DB().QueryContext(t.Context(), st.Rebind(`SELECT m.source_message_id,m.snippet,p.phone_number,c.source_conversation_id
 FROM messages m JOIN participants p ON p.id=m.sender_id
 JOIN conversations c ON c.id=m.conversation_id WHERE m.source_id=? ORDER BY m.source_message_id`), summary.SourceID)
		require.NoError(t, err)
		defer rows.Close()
		var result [][4]string
		for rows.Next() {
			var row [4]string
			require.NoError(t, rows.Scan(&row[0], &row[1], &row[2], &row[3]))
			result = append(result, row)
		}
		require.NoError(t, rows.Err())
		require.Len(t, result, 2)
		return result
	}
	assert.Equal(t, messages(plain), messages(decrypted))
}

func TestCrypt15Files(t *testing.T) {
	data, err := os.ReadFile(crypt15Fixture)
	require.NoError(t, err)
	key := strings.Repeat("abcd", 16)
	dir := t.TempDir()
	out := filepath.Join(dir, "db")
	require.ErrorContains(t, DecryptCrypt15(createGroupParticipantsImportFixture(t, nil), key, out), "not a crypt15 backup")
	require.ErrorContains(t, DecryptCrypt15(crypt15Fixture, "invalid", out), "64-digit key")
	require.ErrorContains(t, DecryptCrypt15(crypt15Fixture, strings.Repeat("0", 64), out), "wrong key")
	path := filepath.Join(dir, "backup")
	// Insert an invalid tag after the IV, inside or outside its enclosing field.
	for _, nested := range []bool{false, true} {
		broken := append([]byte(nil), data[:24]...)
		broken[0]++ // BackupPrefix length
		if nested {
			broken[5]++ // c15_iv length
		}
		broken = append(broken, 0)
		broken = append(broken, data[24:]...)
		require.NoError(t, os.WriteFile(path, broken, 0600))
		require.ErrorIs(t, DecryptCrypt15(path, key, out), errCrypt15Header)
	}
	data[len(data)/2] ^= 1
	require.NoError(t, os.WriteFile(path, data, 0600))
	require.ErrorContains(t, DecryptCrypt15(path, key, out), "damaged")
	data[len(data)/2] ^= 1
	require.NoError(t, os.WriteFile(path, data[:len(data)-32], 0600))
	require.ErrorContains(t, DecryptCrypt15(path, key, out), "damaged")
	require.NoFileExists(t, out)
	require.NoError(t, os.WriteFile(path, data[:len(data)-16], 0600))
	require.NoError(t, DecryptCrypt15(path, key, out))
}
