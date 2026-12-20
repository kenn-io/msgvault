package importer

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil/email"
)

func TestMarkMissingByMessageID(t *testing.T) {
	require := require.New(t)
	st, tmp := openTestStore(t)
	root := filepath.Join(tmp, "mail")
	email.Maildir(t, root)
	for i, id := range []string{"<a@example.com>", "<b@example.com>", "<c@example.com>", ""} {
		header := ""
		if id != "" {
			header = "Message-ID: " + id + "\r\n"
		}
		raw := fmt.Sprintf("From: alice@example.com\r\nTo: bob@example.com\r\nSubject: m%d\r\n%s\r\nBody %d.\r\n", i, header, i)
		require.NoError(os.WriteFile(filepath.Join(root, "new", fmt.Sprintf("m%d", i)), []byte(raw), 0o600))
	}
	_, err := ImportMaildir(t.Context(), st, root, MaildirImportOptions{Identifier: "alice@example.com"})
	require.NoError(err)
	var sourceID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id FROM sources WHERE source_type = 'maildir'`).Scan(&sourceID))
	deleted := func() []string {
		rows, err := st.DB().QueryContext(t.Context(),
			`SELECT subject FROM messages WHERE deleted_from_source_at IS NOT NULL ORDER BY subject`)
		require.NoError(err)
		defer func() { _ = rows.Close() }()
		var out []string
		for rows.Next() {
			var s string
			require.NoError(rows.Scan(&s))
			out = append(out, s)
		}
		require.NoError(rows.Err())
		return out
	}
	listing := func(lines ...string) map[string]struct{} {
		ids, err := ReadMessageIDs(strings.NewReader(strings.Join(lines, "\n")))
		require.NoError(err)
		return ids
	}

	// b is gone; notmuch-style and bracketed forms both match; m3 has no Message-ID.
	opts := PresenceOptions{MaxFraction: 0.5}
	res, err := MarkMissingByMessageID(t.Context(), st, sourceID, listing("id:a@example.com", "<c@example.com>"), opts)
	require.NoError(err)
	assert.Equal(t, PresenceResult{Live: 4, NoMessageID: 1, Missing: 1}, res)
	assert.Equal(t, []string{"m1"}, deleted())

	// A truncated listing is refused and changes nothing.
	_, err = MarkMissingByMessageID(t.Context(), st, sourceID, listing("x@example.com"), opts)
	require.Error(err)
	assert.Equal(t, []string{"m1"}, deleted())

	// b is back: its mark is cleared.
	res, err = MarkMissingByMessageID(t.Context(), st, sourceID, listing("a@example.com", "b@example.com", "c@example.com"), opts)
	require.NoError(err)
	assert.Equal(t, 1, res.Restored)
	assert.Empty(t, deleted())
}
