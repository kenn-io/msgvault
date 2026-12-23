//go:build fts5

package fbmessenger

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil"
)

// TestImportDYI_MojibakeFTSIndexed verifies that mojibake-repaired body
// text (e.g. "café") lands in message_bodies AND is indexed by FTS5 so a
// direct MATCH query returns a hit. Gated on the fts5 build tag so the
// FTS assertion is always active under the project's canonical
// `go test -tags fts5 ./...` invocation.
func TestImportDYI_MojibakeFTSIndexed(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	testutil.SkipIfPostgres(t, "directly MATCH-queries the SQLite FTS5 vtable; PG uses a tsvector column exercised via FTSSearchClause")
	st := testutil.NewTestStore(t)
	_ = importFixture(t, st, "testdata/json_simple")
	require.True(st.FTS5Available(), "FTS5 build tag set but FTS5 not available in this binary")

	// The body stored in message_bodies must contain literal "café".
	var body string
	err := st.DB().QueryRowContext(
		t.Context(),
		`SELECT body_text FROM message_bodies WHERE body_text LIKE '%café%'`,
	).Scan(&body)
	require.NoError(err, "body query")
	assert.Contains(body, "café")

	var count int
	err = st.DB().QueryRowContext(
		t.Context(),
		"SELECT COUNT(*) FROM messages_fts WHERE messages_fts MATCH ?", "café",
	).Scan(&count)
	require.NoError(err, "fts query")
	assert.GreaterOrEqual(count, 1, "fts match for café")
}

// TestImportDYI_ReactionsDualPath verifies that reactions land both as
// first-class rows in the reactions table and as an appended
// "[reacted: ...]" suffix in body_text that FTS5 can match. Gated on
// the fts5 build tag; the FTS MATCH assertion is unconditional.
func TestImportDYI_ReactionsDualPath(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	testutil.SkipIfPostgres(t, "directly MATCH-queries the SQLite FTS5 vtable; PG uses a tsvector column exercised via FTSSearchClause")
	st := testutil.NewTestStore(t)
	_ = importFixture(t, st, "testdata/json_simple")
	require.True(st.FTS5Available(), "FTS5 build tag set but FTS5 not available in this binary")

	// Count reactions on the message that contains café.
	var n int
	err := st.DB().QueryRowContext(t.Context(), `
		SELECT COUNT(*) FROM reactions r
		JOIN message_bodies b ON b.message_id = r.message_id
		WHERE b.body_text LIKE '%café%'
	`).Scan(&n)
	require.NoError(err)
	assert.Equal(2, n, "reactions")

	// Body text must contain the appended [reacted: ...] summary.
	var bodyCount int
	err = st.DB().QueryRowContext(
		t.Context(),
		`SELECT COUNT(*) FROM message_bodies WHERE body_text LIKE '%[reacted:%'`,
	).Scan(&bodyCount)
	require.NoError(err)
	assert.GreaterOrEqual(bodyCount, 1, "body with [reacted: suffix")

	err = st.DB().QueryRowContext(
		t.Context(),
		"SELECT COUNT(*) FROM messages_fts WHERE messages_fts MATCH ?", "reacted",
	).Scan(&n)
	require.NoError(err)
	assert.GreaterOrEqual(n, 1, "fts match reacted")
}

// TestImportDYI_ShareWithoutTypeIndexed verifies that a populated share
// object renders and indexes its link and description whether or not the
// message carries type "Share".
func TestImportDYI_ShareWithoutTypeIndexed(t *testing.T) {
	testutil.SkipIfPostgres(t, "directly MATCH-queries the SQLite FTS5 vtable; PG uses a tsvector column exercised via FTSSearchClause")
	tests := []struct {
		name     string
		typeAttr string
	}{
		{name: "type Share", typeAttr: `"type":"Share",`},
		{name: "no type", typeAttr: ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			st := testutil.NewTestStore(t)
			require.True(st.FTS5Available(), "FTS5 build tag set but FTS5 not available in this binary")
			root, dir := messengerThreadDir(t)
			writeMessengerFile(t, dir, messengerJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,`+tc.typeAttr+
				`"content":"Alice sent an attachment.","share":{"link":"https://maps.example.com/cedartrail","share_text":"Juniper Overlook trailhead"}}`))

			th, err := ParseJSONThread(root, dir)
			require.NoError(err)
			require.Len(th.Messages, 1)
			assert.Equal("[shared link] https://maps.example.com/cedartrail\nJuniper Overlook trailhead\nAlice sent an attachment.",
				th.Messages[0].Body)

			opts := ImportOptions{Me: Address("Test User").Email, RootDir: root, Format: "json", AttachmentsDir: t.TempDir()}
			_, err = ImportDYI(t.Context(), st, opts)
			require.NoError(err)
			for _, term := range []string{"cedartrail", "juniper"} {
				var n int
				err = st.DB().QueryRowContext(t.Context(),
					"SELECT COUNT(*) FROM messages_fts WHERE messages_fts MATCH ?", term,
				).Scan(&n)
				require.NoError(err)
				assert.Equal(1, n, "fts match for %q", term)
			}
		})
	}
}

// TestImportDYI_ShareWithoutTypeReimportUpdatesInPlace verifies that
// reimporting an untyped share archived under its plain-content body updates
// that message instead of adding a duplicate.
func TestImportDYI_ShareWithoutTypeReimportUpdatesInPlace(t *testing.T) {
	testutil.SkipIfPostgres(t, "directly MATCH-queries the SQLite FTS5 vtable; PG uses a tsvector column exercised via FTSSearchClause")
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	opts := ImportOptions{Me: Address("Test User").Email, RootDir: root, Format: "json", AttachmentsDir: t.TempDir()}

	// The earlier archive held only the plain content, which is what the
	// untyped share rendered to before shares without a type were rendered.
	writeMessengerFile(t, dir, messengerJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,"content":"Alice sent an attachment."}`))
	_, err := ImportDYI(t.Context(), st, opts)
	require.NoError(err)
	require.Equal(1, countMessages(t, st, ""))
	var originalID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT id FROM messages").Scan(&originalID))

	writeMessengerFile(t, dir, messengerJSON(`{"sender_name":"Alice","timestamp_ms":1600000000000,`+
		`"content":"Alice sent an attachment.","share":{"link":"https://maps.example.com/cedartrail","share_text":"Juniper Overlook trailhead"}}`))
	_, err = ImportDYI(t.Context(), st, opts)
	require.NoError(err)

	assert.Equal(1, countMessages(t, st, ""))
	for _, term := range []string{"cedartrail", "juniper"} {
		var id int64
		err = st.DB().QueryRowContext(t.Context(),
			"SELECT rowid FROM messages_fts WHERE messages_fts MATCH ?", term,
		).Scan(&id)
		require.NoError(err, "fts match for %q", term)
		assert.Equal(originalID, id, "fts match for %q", term)
	}
}

// The sender's address is a hash of the name, and the title names nobody, so
// only the indexed sender name can match the name.
func TestImportDYISenderSearchMatchesFTSRebuild(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	writeMessengerFile(t, dir, `{"title":"Weekend","participants":[{"name":"Мария"},{"name":"Bob"}],"messages":[{"sender_name":"Мария","timestamp_ms":1600000000000,"content":"hello"}]}`)
	_, err := ImportDYI(t.Context(), st, ImportOptions{Me: Address("Test User").Email, RootDir: root, Format: "json", AttachmentsDir: t.TempDir()})
	require.NoError(err)
	terms := []string{"Мария", "user.a2f6bcdf@facebook.messenger"}
	before, after := testutil.SearchAroundFTSRebuild(t, st, terms...)
	for _, term := range terms {
		assert.Len(before[term], 1, term)
	}
	assert.Equal(before, after)
}
