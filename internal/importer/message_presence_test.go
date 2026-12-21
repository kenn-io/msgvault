package importer

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil/email"
)

func TestPlanMissingByMessageID(t *testing.T) {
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

	const limit = 0.5
	run := func(lines ...string) PresencePlan {
		plan, err := PlanMissingByMessageID(t.Context(), st, sourceID, listing(lines...), limit)
		require.NoError(err)
		require.NoError(plan.Apply(t.Context(), st))
		return plan
	}

	// b is gone; notmuch-style and bracketed forms both match; m3 has no Message-ID.
	plan, err := PlanMissingByMessageID(t.Context(), st, sourceID, listing("id:a@example.com", "<c@example.com>"), limit)
	require.NoError(err)
	assert.Equal(t, 4, plan.Live)
	assert.Equal(t, 1, plan.Unverifiable)
	assert.Len(t, plan.Missing, 1)
	assert.Empty(t, deleted(), "a plan changes nothing")
	require.NoError(plan.Apply(t.Context(), st))
	assert.Equal(t, []string{"m1"}, deleted())

	// A truncated listing is refused.
	_, err = PlanMissingByMessageID(t.Context(), st, sourceID, listing("x@example.com"), limit)
	require.ErrorIs(err, ErrTooManyMissing)

	// b is back while c goes missing in the same run: b stays restored and only c is marked.
	plan = run("a@example.com", "b@example.com")
	assert.Len(t, plan.Restored, 1)
	assert.Len(t, plan.Missing, 1)
	assert.Equal(t, []string{"m2"}, deleted())

	// c is back too: all marks are cleared.
	run("a@example.com", "b@example.com", "c@example.com")
	assert.Empty(t, deleted())

	// Invalid --max-fraction values are rejected instead of disabling the cap.
	for _, bad := range []float64{0, -0.1, 1.5, math.NaN()} {
		_, err = PlanMissingByMessageID(t.Context(), st, sourceID, listing("a@example.com"), bad)
		require.ErrorContains(err, "--max-fraction")
	}

	// History kept only in the archive after a source merge is not counted:
	// with m0 archive-only, the same listing stays under the limit.
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(
		`INSERT INTO source_merge_archive_only_messages (message_id)
		 SELECT id FROM messages WHERE source_id = ? AND subject = 'm0'`), sourceID)
	require.NoError(err)
	plan = run("b@example.com")
	assert.Equal(t, 3, plan.Live)
	assert.Equal(t, []string{"m2"}, deleted())

	// Live accounts and one-time exports are refused: mail absent from either
	// was not necessarily deleted by the owner.
	for _, sourceType := range []string{"gmail", "pst"} {
		src, err := st.GetOrCreateSource(sourceType, "alice@example.com")
		require.NoError(err)
		_, err = PlanMissingByMessageID(t.Context(), st, src.ID, listing("a@example.com"), limit)
		require.ErrorContains(err, "supports only")
	}
}

// Each message is still at the source, but its listed form differs from the
// archived Message-ID, so marking it would hide mail the owner kept.
func TestPlanMissingKeepsMailTheListingNamesDifferently(t *testing.T) {
	longID := strings.Repeat("a", 180) + "@example.com"
	for _, tc := range []struct{ name, messageID, listed string }{
		{"byte-order mark before the first line", "<first@example.com>", "\ufeff<first@example.com>"},
		{"notmuch drops spaces inside an ID", "<abc def@example.com>", "id:abcdef@example.com"},
		{"notmuch lists a long ID as a hash", "<" + longID + ">", "id:notmuch-sha1-0123456789abcdef0123456789abcdef01234567"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, tmp := openTestStore(t)
			root := filepath.Join(tmp, "mail")
			email.Maildir(t, root)
			raw := "From: alice@example.com\r\nTo: bob@example.com\r\nSubject: kept\r\nMessage-ID: " + tc.messageID + "\r\n\r\nBody.\r\n"
			require.NoError(t, os.WriteFile(filepath.Join(root, "new", "kept"), []byte(raw), 0o600))
			_, err := ImportMaildir(t.Context(), st, root, MaildirImportOptions{Identifier: "alice@example.com"})
			require.NoError(t, err)
			src, err := st.GetOrCreateSource("maildir", "alice@example.com")
			require.NoError(t, err)
			listed, err := ReadMessageIDs(strings.NewReader(tc.listed))
			require.NoError(t, err)

			plan, err := PlanMissingByMessageID(t.Context(), st, src.ID, listed, 1)

			require.NoError(t, err)
			assert.Equal(t, 1, plan.Live)
			assert.Empty(t, plan.Missing)
		})
	}
}
