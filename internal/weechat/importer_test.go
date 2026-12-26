package weechat

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

const channelLog = "2024-01-02 03:04:05\t-->\talex (alex@host.example) has joined #chat\n" +
	"2024-01-02 03:04:06\t@Alex\thello\n" +
	"2024-01-02 03:04:07\t+blake\thi alex\n" +
	"2024-01-02 03:04:08\t *\talex_ waves\n" +
	"2024-01-02 03:04:09\tblake\tsame\n" +
	"2024-01-02 03:04:09\tblake\tsame\n" +
	"2024-01-02 03:04:10\t<--\tblake (blake@host.example) has quit (Quit: bye)\n"

const queryLog = "2024-01-02 04:00:00\talex\tare you there?\n" +
	"2024-01-02 04:00:05\tCasey\tyes\n"

func writeLogs(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	testutil.WriteFile(t, dir, "irc.example.#chat.weechatlog", []byte(channelLog))
	testutil.WriteFile(t, dir, "irc.example.casey.weechatlog", []byte(queryLog))
	testutil.WriteFile(t, dir, "irc.other.#chat.weechatlog", []byte("2024-01-02 03:04:06\tdana\thello\n"))
	testutil.WriteFile(t, dir, "irc.server.example.weechatlog", []byte("2024-01-02 03:04:00\t--\tWelcome\n"))
	testutil.WriteFile(t, dir, "core.weechat.weechatlog", []byte("2024-01-02 03:04:00\t\tnot IRC\n"))
	return dir
}

func count(t *testing.T, st *store.Store, query string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(query), args...).Scan(&n))
	return n
}

func TestImportNetworksChannelsAndQueries(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	opts := ImportOptions{LogDir: writeLogs(t), Me: []string{"Alex"}, Location: time.UTC, Settled: true}

	summary, err := Import(t.Context(), st, opts)
	require.NoError(err)
	assert.Equal(ImportSummary{Networks: 2, Files: 3, MessagesAdded: 8, EventsSkipped: 2}, *summary)

	sources, err := st.ListSourcesContext(t.Context(), SourceType)
	require.NoError(err)
	require.Len(sources, 2)
	assert.ElementsMatch([]string{"example", "other"}, []string{sources[0].Identifier, sources[1].Identifier})
	assert.Equal(8, count(t, st, "SELECT count(*) FROM messages WHERE message_type = 'irc'"))
	assert.Equal(2, count(t, st, "SELECT count(*) FROM sync_runs WHERE status = 'completed'"))

	var kind, title string
	require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT conversation_type, title FROM conversations WHERE source_conversation_id = 'irc:example/#chat'").Scan(&kind, &title))
	assert.Equal("channel", kind)
	assert.Equal("#chat", title)
	require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT conversation_type, title FROM conversations WHERE source_conversation_id = 'irc:example/casey'").Scan(&kind, &title))
	assert.Equal("direct_chat", kind)
	assert.Equal("casey", title)
	// The same channel name on another network is another conversation.
	assert.Equal(3, count(t, st, "SELECT count(*) FROM conversations"))

	// Identical lines in one second are both kept.
	assert.Equal(2, count(t, st, "SELECT count(*) FROM messages WHERE snippet = 'same'"))
	// Only the nick named by --me is the owner; alex_ is not yet.
	assert.Equal(2, count(t, st, "SELECT count(*) FROM messages WHERE is_from_me"))

	// Nicks are scoped to their network, whatever their case or mode prefix.
	var slug, scopeKind, scopeValue, name string
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT cs.slug, pi.scope_kind, pi.scope_value, p.display_name
		FROM participant_identifiers pi
		JOIN communication_services cs ON cs.id = pi.service_id
		JOIN participants p ON p.id = pi.participant_id
		WHERE pi.identifier_type = 'irc' AND pi.identifier_value = 'example:alex'`).Scan(&slug, &scopeKind, &scopeValue, &name))
	assert.Equal("irc", slug)
	assert.Equal("network", scopeKind)
	assert.Equal("example", scopeValue)
	assert.Equal("Alex", name)
	// The owner is also a participant on the network where alex never spoke.
	assert.Equal(6, count(t, st, "SELECT count(*) FROM participant_identifiers WHERE identifier_type = 'irc'"))

	// A private message the owner sent is addressed to the query's nick.
	assert.Equal(1, count(t, st, `SELECT count(*) FROM message_recipients mr
		JOIN participant_identifiers pi ON pi.participant_id = mr.participant_id
		WHERE mr.recipient_type = 'to' AND pi.identifier_value = 'example:casey'`))
	assert.Equal(2, count(t, st, `SELECT count(*) FROM conversation_participants cp
		JOIN conversations c ON c.id = cp.conversation_id WHERE c.source_conversation_id = 'irc:example/casey'`))

	results, total, err := st.SearchMessages("waves", 0, 10)
	require.NoError(err)
	assert.EqualValues(1, total)
	require.Len(results, 1)
	// No message body has this nick.
	before, after := testutil.SearchAroundFTSRebuild(t, st, "blake")
	assert.Len(before["blake"], 3)
	assert.Equal(before, after)

	// A second run finds nothing new.
	summary, err = Import(t.Context(), st, opts)
	require.NoError(err)
	assert.Equal(ImportSummary{Networks: 2, Files: 3, MessagesSkipped: 8, EventsSkipped: 2}, *summary)
	assert.Equal(8, count(t, st, "SELECT count(*) FROM messages"))

	// Lines appended to a log are the only ones added, and a nick named
	// later also claims the messages archived before it was named.
	f, err := os.OpenFile(filepath.Join(opts.LogDir, "irc.example.#chat.weechatlog"), os.O_APPEND|os.O_WRONLY, 0)
	require.NoError(err)
	_, err = f.WriteString("2024-01-03 09:00:00\tblake\tsame\n2024-01-03 09:00:01\talex_\tback\n")
	require.NoError(err)
	require.NoError(f.Close())
	opts.Me = []string{"alex", "alex_"}
	summary, err = Import(t.Context(), st, opts)
	require.NoError(err)
	assert.EqualValues(2, summary.MessagesAdded)
	assert.EqualValues(8, summary.MessagesSkipped)
	assert.Equal(10, count(t, st, "SELECT count(*) FROM messages"))
	assert.Equal(4, count(t, st, "SELECT count(*) FROM messages WHERE is_from_me"))
}

// queryMembers lists the identifiers of the casey query's members, sorted.
func queryMembers(t *testing.T, st *store.Store) []string {
	t.Helper()
	rows, err := st.DB().QueryContext(t.Context(), st.Rebind(`SELECT pi.identifier_value FROM conversation_participants cp
		JOIN conversations c ON c.id = cp.conversation_id
		JOIN participant_identifiers pi ON pi.participant_id = cp.participant_id
		WHERE c.source_conversation_id = 'irc:example/casey' ORDER BY pi.identifier_value`))
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	var out []string
	for rows.Next() {
		var value string
		require.NoError(t, rows.Scan(&value))
		out = append(out, value)
	}
	require.NoError(t, rows.Err())
	return out
}

func TestImportIncomingOnlyQueryIncludesTheOwner(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	dir := t.TempDir()
	testutil.WriteFile(t, dir, "irc.example.casey.weechatlog", []byte("2024-01-02 04:00:05\tCasey\tping\n"))
	opts := ImportOptions{LogDir: dir, Me: []string{"Alex", "alex_"}, Location: time.UTC, Settled: true}

	_, err := Import(t.Context(), st, opts)
	require.NoError(err)
	assert.Equal([]string{"example:alex", "example:casey"}, queryMembers(t, st))
	// The log does not say which of the owner's nicks received it.
	assert.Equal(0, count(t, st, "SELECT count(*) FROM message_recipients WHERE recipient_type = 'to'"))
	assert.Equal(0, count(t, st, "SELECT count(*) FROM messages WHERE is_from_me"))

	// The owner drops a nick and names another: the members follow, though
	// every message is already archived.
	sources, err := st.ListSourcesContext(t.Context(), SourceType)
	require.NoError(err)
	require.Len(sources, 1)
	_, err = st.RemoveAccountIdentityContext(t.Context(), sources[0].ID, "example:alex")
	require.NoError(err)
	opts.Me = []string{"alex_"}
	summary, err := Import(t.Context(), st, opts)
	require.NoError(err)
	assert.EqualValues(0, summary.MessagesAdded)
	assert.Equal([]string{"example:alex_", "example:casey"}, queryMembers(t, st))
}

func TestImportAddressesAPeersLinesToTheOwnersLastNick(t *testing.T) {
	st := testutil.NewTestStore(t)
	dir := t.TempDir()
	testutil.WriteFile(t, dir, "irc.example.casey.weechatlog", []byte(
		"2024-01-02 04:00:00\tcasey\tearly\n"+
			"2024-01-02 04:00:01\talex\thi\n"+
			"2024-01-02 04:00:02\tcasey\thello\n"+
			"2024-01-02 04:00:03\talex_\tback\n"+
			"2024-01-02 04:00:04\tcasey\tagain\n"))

	_, err := Import(t.Context(), st, ImportOptions{LogDir: dir, Me: []string{"alex"}, Location: time.UTC, Settled: true})
	require.NoError(t, err)
	to := func(snippet string) string {
		var value string
		err := st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COALESCE(max(pi.identifier_value), '') FROM messages m
			LEFT JOIN message_recipients mr ON mr.message_id = m.id AND mr.recipient_type = 'to'
			LEFT JOIN participant_identifiers pi ON pi.participant_id = mr.participant_id
			WHERE m.snippet = ?`), snippet).Scan(&value)
		require.NoError(t, err)
		return value
	}
	assert.Empty(t, to("early"))
	assert.Equal(t, "example:casey", to("hi"))
	assert.Equal(t, "example:alex", to("hello"))
	assert.Equal(t, "example:casey", to("back"))
	assert.Equal(t, "example:alex_", to("again"))
}

func TestImportAddressesTheOwnersQueryLinesBeforeTheNickIsNamed(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	dir := t.TempDir()
	testutil.WriteFile(t, dir, "irc.example.casey.weechatlog", []byte("2024-01-02 04:00:00\talex_\tare you there?\n"))
	toCasey := `SELECT count(*) FROM message_recipients mr
		JOIN participant_identifiers pi ON pi.participant_id = mr.participant_id
		WHERE mr.recipient_type = 'to' AND pi.identifier_value = 'example:casey'`
	opts := ImportOptions{LogDir: dir, Me: []string{"alex"}, Location: time.UTC, Settled: true}

	_, err := Import(t.Context(), st, opts)
	require.NoError(err)
	assert.Equal(1, count(t, st, toCasey))
	// alex_ is not named yet, so the owner is also there under alex.
	assert.Equal([]string{"example:alex", "example:alex_", "example:casey"}, queryMembers(t, st))
	assert.Equal(0, count(t, st, "SELECT count(*) FROM messages WHERE is_from_me"))

	// Naming the nick later claims the message; it was already addressed.
	opts.Me = []string{"alex", "alex_"}
	_, err = Import(t.Context(), st, opts)
	require.NoError(err)
	assert.Equal(1, count(t, st, "SELECT count(*) FROM messages WHERE is_from_me"))
	assert.Equal(1, count(t, st, toCasey))
	assert.Equal(1, count(t, st, "SELECT count(*) FROM message_recipients WHERE recipient_type = 'to'"))
	assert.Equal([]string{"example:alex_", "example:casey"}, queryMembers(t, st))
}

func TestImportOwnershipFollowsConfirmedNicks(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	dir := t.TempDir()
	testutil.WriteFile(t, dir, "irc.example.#chat.weechatlog", []byte("2024-01-02 03:04:06\talex\thello\n"))

	_, err := Import(t.Context(), st, ImportOptions{LogDir: dir, Me: []string{"alex"}, Location: time.UTC, Settled: true})
	require.NoError(err)
	require.Equal(1, count(t, st, "SELECT count(*) FROM messages WHERE is_from_me"))

	// The log never said the message was the owner's: --me did, so
	// removing the nick takes the attribution with it.
	sources, err := st.ListSourcesContext(t.Context(), SourceType)
	require.NoError(err)
	require.Len(sources, 1)
	_, err = st.RemoveAccountIdentityContext(t.Context(), sources[0].ID, "example:alex")
	require.NoError(err)
	assert.Equal(0, count(t, st, "SELECT count(*) FROM messages WHERE is_from_me"))
}

func TestImportWaitsForAnUnfinishedLine(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	dir := t.TempDir()
	opts := ImportOptions{LogDir: dir, Me: []string{"alex"}, Location: time.UTC, Settled: true}

	testutil.WriteFile(t, dir, "irc.example.#chat.weechatlog", []byte("2024-01-02 03:04:06\talex\thello\n2024-01-02 03:04:07\tblake\thi al"))
	summary, err := Import(t.Context(), st, opts)
	require.NoError(err)
	assert.EqualValues(1, summary.MessagesAdded)
	assert.EqualValues(1, summary.MessagesDeferred)

	testutil.WriteFile(t, dir, "irc.example.#chat.weechatlog", []byte("2024-01-02 03:04:06\talex\thello\n2024-01-02 03:04:07\tblake\thi alex\n"))
	summary, err = Import(t.Context(), st, opts)
	require.NoError(err)
	assert.EqualValues(1, summary.MessagesAdded)
	assert.Zero(summary.MessagesDeferred)
	assert.Equal(2, count(t, st, "SELECT count(*) FROM messages"))
	assert.Equal(1, count(t, st, "SELECT count(*) FROM messages WHERE snippet = 'hi alex'"))
}

func TestImportReadsNetworkNamesWithDots(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	dir := t.TempDir()
	testutil.WriteFile(t, dir, "irc.server.irc.example.org.weechatlog", []byte("2024-01-02 03:04:00\t--\tWelcome\n"))
	testutil.WriteFile(t, dir, "irc.irc.example.org.#chat.weechatlog", []byte("2024-01-02 03:04:06\talex\thello\n"))
	testutil.WriteFile(t, dir, "irc.irc.example.org.casey.weechatlog", []byte("2024-01-02 04:00:05\tCasey\tping\n"))

	summary, err := Import(t.Context(), st, ImportOptions{LogDir: dir, Me: []string{"alex"}, Location: time.UTC, Settled: true})
	require.NoError(err)
	assert.Equal(1, summary.Networks)
	sources, err := st.ListSourcesContext(t.Context(), SourceType)
	require.NoError(err)
	require.Len(sources, 1)
	assert.Equal("irc.example.org", sources[0].Identifier)
	assert.Equal(1, count(t, st, "SELECT count(*) FROM conversations WHERE conversation_type = 'channel' AND title = '#chat'"))
	assert.Equal(1, count(t, st, "SELECT count(*) FROM conversations WHERE conversation_type = 'direct_chat' AND title = 'casey'"))
}

func TestImportReadsNetworksNamedServer(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	dir := t.TempDir()
	testutil.WriteFile(t, dir, "irc.server.server.example.weechatlog", []byte("2024-01-02 03:04:00\t--\tWelcome\n"))
	testutil.WriteFile(t, dir, "irc.server.example.#chat.weechatlog", []byte("2024-01-02 03:04:06\talex\thello\n"))
	testutil.WriteFile(t, dir, "irc.server.example.casey.weechatlog", []byte("2024-01-02 04:00:05\tCasey\tping\n"))
	testutil.WriteFile(t, dir, "irc.server.server.weechatlog", []byte("2024-01-02 03:04:00\t--\tWelcome\n"))
	testutil.WriteFile(t, dir, "irc.server.#ops.weechatlog", []byte("2024-01-02 03:04:06\talex\tready\n"))
	testutil.WriteFile(t, dir, "irc.server.dana.weechatlog", []byte("2024-01-02 04:00:05\tdana\thi\n"))
	testutil.WriteFile(t, dir, "irc.server.libera.weechatlog", []byte("2024-01-02 03:04:00\t--\tWelcome\n"))
	testutil.WriteFile(t, dir, "irc.libera.#go.weechatlog", []byte("2024-01-02 03:04:06\talex\tgo\n"))

	summary, err := Import(t.Context(), st, ImportOptions{LogDir: dir, Me: []string{"alex"}, Location: time.UTC, Settled: true})
	require.NoError(err)
	assert.Equal(3, summary.Networks)
	assert.Equal(5, summary.Files)
	assert.EqualValues(5, summary.MessagesAdded)
	sources, err := st.ListSourcesContext(t.Context(), SourceType)
	require.NoError(err)
	var ids []string
	for _, s := range sources {
		ids = append(ids, s.Identifier)
	}
	assert.ElementsMatch([]string{"server.example", "server", "libera"}, ids)
	assert.Equal(1, count(t, st, "SELECT count(*) FROM conversations WHERE source_conversation_id = 'irc:server.example/#chat'"))
	assert.Equal(1, count(t, st, "SELECT count(*) FROM conversations WHERE source_conversation_id = 'irc:server.example/casey'"))
	assert.Equal(1, count(t, st, "SELECT count(*) FROM conversations WHERE source_conversation_id = 'irc:server/#ops'"))
	assert.Equal(1, count(t, st, "SELECT count(*) FROM conversations WHERE source_conversation_id = 'irc:server/dana'"))
	assert.Equal(1, count(t, st, "SELECT count(*) FROM conversations WHERE source_conversation_id = 'irc:libera/#go'"))
}

func TestImportNamesTheOwnerAndASilentPeer(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	dir := t.TempDir()
	testutil.WriteFile(t, dir, "irc.example.#chat.weechatlog", []byte("2024-01-02 03:04:06\tblake\thello\n"))
	testutil.WriteFile(t, dir, "irc.example.casey.weechatlog", []byte("2024-01-02 04:00:00\tAlex\tare you there?\n"))

	_, err := Import(t.Context(), st, ImportOptions{LogDir: dir, Me: []string{"Alex"}, Location: time.UTC, Settled: true})
	require.NoError(err)
	assert.Equal(0, count(t, st, "SELECT count(*) FROM participants WHERE COALESCE(display_name, '') = ''"))
	assert.Equal(1, count(t, st, "SELECT count(*) FROM participants WHERE display_name = 'Alex'"))
	assert.Equal(1, count(t, st, "SELECT count(*) FROM participants WHERE display_name = 'casey'"))
}

func TestImportKeepsBackTheLastMessageOfALogStillWritten(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "irc.example.#chat.weechatlog")
	// WeeChat has flushed the first line of a two-line message.
	testutil.WriteFile(t, dir, "irc.example.#chat.weechatlog", []byte("2024-01-02 03:04:06\talex\thello\n2024-01-02 03:04:07\tblake\tone\n"))
	opts := ImportOptions{LogDir: dir, Me: []string{"alex"}, Location: time.UTC}

	summary, err := Import(t.Context(), st, opts)
	require.NoError(err)
	assert.EqualValues(1, summary.MessagesAdded)
	assert.EqualValues(1, summary.MessagesDeferred)

	// The rest arrives and the log goes quiet.
	testutil.WriteFile(t, dir, "irc.example.#chat.weechatlog", []byte("2024-01-02 03:04:06\talex\thello\n2024-01-02 03:04:07\tblake\tone\ntwo\n"))
	old := time.Now().Add(-time.Hour)
	require.NoError(os.Chtimes(path, old, old))
	summary, err = Import(t.Context(), st, opts)
	require.NoError(err)
	assert.EqualValues(1, summary.MessagesAdded)
	assert.Zero(summary.MessagesDeferred)
	assert.Equal(2, count(t, st, "SELECT count(*) FROM messages"))
	assert.Equal(1, count(t, st, "SELECT count(*) FROM messages WHERE snippet LIKE 'one%'"))
}

func TestImportSettledThenUnsettledKeepsArchivedSenderMembership(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	dir := t.TempDir()
	testutil.WriteFile(t, dir, "irc.example.#chat.weechatlog", []byte(
		"2024-01-02 03:04:06\talex\thello\n"+
			"2024-01-02 03:04:07\tblake\tonly line\n"))

	// First run with --settled archives both alex and blake as members.
	summary, err := Import(t.Context(), st, ImportOptions{LogDir: dir, Me: []string{"alex"}, Location: time.UTC, Settled: true})
	require.NoError(err)
	assert.EqualValues(2, summary.MessagesAdded)
	assert.Equal(2, count(t, st, "SELECT participant_count FROM conversations WHERE source_conversation_id = 'irc:example/#chat'"))

	// Second run within settleTime without --settled withholds blake's trailing
	// line, but blake's archived message remains so blake stays a member.
	summary, err = Import(t.Context(), st, ImportOptions{LogDir: dir, Me: []string{"alex"}, Location: time.UTC, Settled: false})
	require.NoError(err)
	assert.EqualValues(0, summary.MessagesAdded)
	assert.EqualValues(1, summary.MessagesSkipped)
	assert.EqualValues(1, summary.MessagesDeferred)
	assert.Equal(2, count(t, st, "SELECT participant_count FROM conversations WHERE source_conversation_id = 'irc:example/#chat'"))
	assert.Equal(2, count(t, st, `SELECT count(*) FROM conversation_participants cp
		JOIN conversations c ON c.id = cp.conversation_id WHERE c.source_conversation_id = 'irc:example/#chat'`))
}

func TestImportSingleMessageDeferredReconcilesArchivedWithoutCreatingEmpty(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	dir := t.TempDir()
	testutil.WriteFile(t, dir, "irc.example.casey.weechatlog", []byte("2024-01-02 04:00:05\tCasey\tping\n"))

	// A never-imported log whose sole message is deferred must not create an empty conversation.
	summary, err := Import(t.Context(), st, ImportOptions{LogDir: dir, Me: []string{"alex"}, Location: time.UTC, Settled: false})
	require.NoError(err)
	assert.EqualValues(1, summary.MessagesDeferred)
	assert.Equal(0, count(t, st, "SELECT count(*) FROM conversations"))

	// Import with --settled archives the message with alex as fallback owner.
	summary, err = Import(t.Context(), st, ImportOptions{LogDir: dir, Me: []string{"alex"}, Location: time.UTC, Settled: true})
	require.NoError(err)
	assert.EqualValues(1, summary.MessagesAdded)
	assert.Equal([]string{"example:alex", "example:casey"}, queryMembers(t, st))

	// Rerunning within settleTime without --settled and a different first --me
	// nick defers the sole message but still updates fallback membership.
	sources, err := st.ListSourcesContext(t.Context(), SourceType)
	require.NoError(err)
	require.Len(sources, 1)
	_, err = st.RemoveAccountIdentityContext(t.Context(), sources[0].ID, "example:alex")
	require.NoError(err)
	summary, err = Import(t.Context(), st, ImportOptions{LogDir: dir, Me: []string{"alex_"}, Location: time.UTC, Settled: false})
	require.NoError(err)
	assert.EqualValues(0, summary.MessagesAdded)
	assert.EqualValues(1, summary.MessagesDeferred)
	assert.Equal([]string{"example:alex_", "example:casey"}, queryMembers(t, st))
}

func TestImportRejectsUnusableInput(t *testing.T) {
	st := testutil.NewTestStore(t)
	empty := t.TempDir()
	for _, tc := range []struct {
		name string
		opts ImportOptions
		want string
	}{
		{"no nick", ImportOptions{LogDir: empty, Location: time.UTC, Settled: true}, "--me is required"},
		{"mode prefix only", ImportOptions{LogDir: empty, Me: []string{"@"}, Location: time.UTC, Settled: true}, "--me must name one IRC nick"},
		{"two nicks in one", ImportOptions{LogDir: empty, Me: []string{"alex,alex_"}, Location: time.UTC, Settled: true}, "--me must name one IRC nick"},
		{"no time zone", ImportOptions{LogDir: empty, Me: []string{"alex"}}, "time zone is required"},
		{"no logs", ImportOptions{LogDir: empty, Me: []string{"alex"}, Location: time.UTC, Settled: true}, "no irc.<network>.<buffer>.weechatlog files"},
		{"no directory", ImportOptions{LogDir: filepath.Join(empty, "missing"), Me: []string{"alex"}, Location: time.UTC, Settled: true}, "read log directory"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Import(t.Context(), st, tc.opts)
			require.ErrorContains(t, err, tc.want)
		})
	}
	assert.Zero(t, count(t, st, "SELECT count(*) FROM sources WHERE source_type = 'weechat'"))
}

// A cancel between logs keeps the messages already committed, records the
// run as failed, and leaves the rest for the next run.
// Not parallel: it replaces the process-wide slog default and SQL log options.
func TestImportCanceledKeepsCommittedMessages(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewSQLiteTestStore(t)
	opts := ImportOptions{LogDir: writeLogs(t), Me: []string{"alex"}, Location: time.UTC, Settled: true}
	queryCtx := context.WithoutCancel(t.Context())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	canceled := testutil.CancelAfterCommit(t, cancel, func() bool {
		var saved int
		require.NoError(st.DB().QueryRowContext(queryCtx, "SELECT count(*) FROM messages").Scan(&saved))
		return saved > 0
	})

	summary, err := Import(ctx, st, opts)
	require.ErrorIs(err, context.Canceled)
	require.True(canceled())
	assert.EqualValues(5, summary.MessagesAdded)
	assert.Equal(5, count(t, st, "SELECT count(*) FROM messages"))
	assert.Equal(1, count(t, st, "SELECT count(*) FROM sync_runs WHERE status = 'failed'"))
	assert.Zero(count(t, st, "SELECT count(*) FROM sync_runs WHERE status = 'running'"))
	assert.Equal(5, count(t, st, "SELECT message_count FROM conversations WHERE source_conversation_id = 'irc:example/#chat'"))

	summary, err = Import(t.Context(), st, opts)
	require.NoError(err)
	assert.EqualValues(3, summary.MessagesAdded)
	assert.EqualValues(5, summary.MessagesSkipped)
}

func TestImportStoresTimesInUTC(t *testing.T) {
	require := require.New(t)
	st := testutil.NewTestStore(t)
	losAngeles, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(err)

	_, err = Import(t.Context(), st, ImportOptions{LogDir: writeLogs(t), Me: []string{"Alex"}, Location: losAngeles, Settled: true})
	require.NoError(err)

	// 03:04 to 04:00 in Los Angeles is 11:04 to 12:00 UTC. The archive
	// compares stored times as written, so a range in UTC must find them.
	from := time.Date(2024, 1, 2, 11, 0, 0, 0, time.UTC)
	assert.Equal(t, 8, count(t, st, "SELECT count(*) FROM messages WHERE sent_at >= ? AND sent_at < ?",
		from, from.Add(70*time.Minute)))
}
