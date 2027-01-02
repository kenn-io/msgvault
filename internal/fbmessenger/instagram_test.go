package fbmessenger

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store/activityrecord"
	"go.kenn.io/msgvault/internal/testutil"
)

func instagramTestShard(t *testing.T, root, thread string, records ...map[string]any) {
	t.Helper()
	instagramTestShardAt(t, root, "inbox/"+thread, records...)
}

func instagramTestShardAt(t *testing.T, root, threadPath string, records ...map[string]any) {
	t.Helper()
	instagramShardWithParticipants(t, root, threadPath, []string{"Nova Example", "Mira Example"}, records...)
}

func instagramShardWithParticipants(t *testing.T, root, threadPath string, names []string, records ...map[string]any) {
	t.Helper()
	var participants []map[string]string
	for _, name := range names {
		participants = append(participants, map[string]string{"name": name})
	}
	dir := filepath.Join(root, "your_instagram_activity", "messages", threadPath)
	require.NoError(t, os.MkdirAll(dir, 0700))
	payload := map[string]any{
		"participants": participants,
		"title":        "Mira Example",
		"thread_path":  threadPath,
		"messages":     records,
	}
	data, err := json.Marshal(payload)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "message_1.json"), data, 0600))
}

func instagramTestRecord(content string, ts int64) map[string]any {
	return map[string]any{"sender_name": "Mira Example", "timestamp_ms": ts, "content": content}
}

func TestImportInstagramOverlappingRequests(t *testing.T) {
	st := testutil.NewTestStore(t)
	opts := InstagramImportOptions{RootDir: t.TempDir(), Account: "orbit", SelfName: "Nova Example"}
	common := instagramTestRecord("Hello", 1700000000000)
	instagramTestShardAt(t, opts.RootDir, "message_requests/mira_1", common, instagramTestRecord("Earlier", 1699999999000))
	instagramTestShardAt(t, opts.RootDir, "inbox/mira_1", common, instagramTestRecord("Later", 1700000001000))
	summary, err := ImportInstagram(t.Context(), st, opts)
	require.NoError(t, err)
	assert.EqualValues(t, 3, summary.MessagesAdded)
	assert.False(t, summary.Incomplete)
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT count(*) FROM conversations").Scan(&count))
	assert.Equal(t, 1, count)
}

func TestImportInstagramMismatchedRequestPath(t *testing.T) {
	st := testutil.NewTestStore(t)
	opts := InstagramImportOptions{RootDir: t.TempDir(), Account: "orbit", SelfName: "Nova Example"}
	instagramTestShardAt(t, opts.RootDir, "message_requests/mira_1", instagramTestRecord("Request", 1699999999000))
	requests := filepath.Join(opts.RootDir, instagramMessagesRel, "message_requests")
	require.NoError(t, os.Rename(filepath.Join(requests, "mira_1"), filepath.Join(requests, "old_1")))
	instagramTestShardAt(t, opts.RootDir, "inbox/mira_1", instagramTestRecord("Hello", 1700000000000))

	summary, err := ImportInstagram(t.Context(), st, opts)
	require.NoError(t, err)
	assert.EqualValues(t, 2, summary.MessagesAdded)
	assert.False(t, summary.Incomplete)
}

func TestImportInstagramUnreadableRequests(t *testing.T) {
	st := testutil.NewTestStore(t)
	opts := InstagramImportOptions{RootDir: t.TempDir(), Account: "orbit", SelfName: "Nova Example"}
	instagramTestShardAt(t, opts.RootDir, "inbox/mira_1", instagramTestRecord("Hello", 1700000000000))
	require.NoError(t, os.WriteFile(filepath.Join(opts.RootDir, instagramMessagesRel, "message_requests"), nil, 0600))
	_, err := ImportInstagram(t.Context(), st, opts)
	require.ErrorContains(t, err, "message_requests")
}

func TestImportInstagramMessageRequests(t *testing.T) {
	st := testutil.NewTestStore(t)
	opts := InstagramImportOptions{RootDir: t.TempDir(), Account: "orbit", SelfName: "Nova Example", AttachmentsDir: t.TempDir()}
	writeThread := func(thread string) {
		t.Helper()
		uri := "your_instagram_activity/messages/" + thread + "/photo.jpg"
		request := instagramTestRecord("Hello", 1700000000000)
		photo := instagramTestRecord("", 1700000000001)
		request["photos"] = []map[string]string{{"uri": uri}}
		photo["photos"] = []map[string]string{{"uri": uri}}
		instagramTestShardAt(t, opts.RootDir, thread, request, photo)
		require.NoError(t, os.WriteFile(filepath.Join(opts.RootDir, uri), []byte("photo"), 0600))
	}
	writeThread("message_requests/mira_1")
	first, err := ImportInstagram(t.Context(), st, opts)
	require.NoError(t, err)
	assert.EqualValues(t, 2, first.MessagesAdded)
	assert.Equal(t, 2, first.AttachmentsStored)

	// The first request was accepted and a second one arrived.
	// Extract over the previous download, leaving the old request in place.
	writeThread("inbox/mira_1")
	instagramTestShardAt(t, opts.RootDir, "message_requests/sky_2", instagramTestRecord("Hi", 1700000001000))
	next, err := ImportInstagram(t.Context(), st, opts)
	require.NoError(t, err)
	assert.Equal(t, 3, next.ThreadsProcessed)
	assert.EqualValues(t, 1, next.MessagesAdded)
	assert.EqualValues(t, 4, next.MessagesSkipped)
	assert.Zero(t, next.AttachmentsStored)
	assert.False(t, next.Incomplete)
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT count(*) FROM conversations").Scan(&count))
	assert.Equal(t, 2, count)
}

func TestImportInstagramFixtureAndReplay(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	opts := InstagramImportOptions{
		RootDir:        filepath.Join("testdata", "instagram"),
		Account:        "@Orbit.Example",
		SelfName:       "Nova Example",
		AttachmentsDir: t.TempDir(),
	}
	summary, err := ImportInstagram(t.Context(), st, opts)
	require.NoError(err)
	assert.Equal(2, summary.ThreadsProcessed)
	assert.Zero(summary.ThreadsSkipped)
	assert.EqualValues(6, summary.MessagesAdded)
	assert.EqualValues(1, summary.FromMeCount)
	assert.Equal(1, summary.AttachmentsStored)
	assert.Equal(1, summary.MediaMissing)
	assert.True(summary.Incomplete)

	var sourceType, identifier string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT source_type, identifier FROM sources WHERE id = ?`), summary.SourceID).Scan(&sourceType, &identifier))
	assert.Equal(InstagramSourceType, sourceType)
	assert.Equal("orbit.example", identifier)

	// Mojibake-decoded text, shared post owner, and conversation title are searchable via FTS.
	for _, term := range []string{"café", "telescope", "Fictional", "circle"} {
		_, total, err := st.SearchMessagesQueryContext(t.Context(), &search.Query{TextTerms: []string{term}}, 0, 10)
		require.NoError(err, term)
		assert.Equal(int64(1), total, term)
	}

	// Rebuilding FTS preserves sender and conversation-title search for Instagram messages.
	// Lumen is in no conversation title, so only the sender entry can match.
	before, after := testutil.SearchAroundFTSRebuild(t, st, "Lumen Example")
	assert.NotEmpty(before["Lumen Example"])
	assert.Equal(before, after)
	_, total, err := st.SearchMessagesQueryContext(t.Context(), &search.Query{TextTerms: []string{"circle"}}, 0, 10)
	require.NoError(err)
	assert.Equal(int64(1), total)

	// Re-importing the same export adds no duplicates and keeps stored media.
	replay, err := ImportInstagram(t.Context(), st, opts)
	require.NoError(err)
	assert.Zero(replay.MessagesAdded)
	assert.EqualValues(6, replay.MessagesSkipped)
	assert.Zero(replay.AttachmentsStored)
	assert.Equal(1, replay.MediaMissing)
}

func TestImportInstagramValidation(t *testing.T) {
	empty := t.TempDir()
	for _, tc := range []struct {
		name string
		opts InstagramImportOptions
		want string
	}{
		{"negative limit", InstagramImportOptions{RootDir: empty, Account: "example", SelfName: "Nova", Limit: -1}, "--limit"},
		{"empty account", InstagramImportOptions{RootDir: empty, Account: "@@", SelfName: "Nova"}, "--account"},
		{"empty self-name", InstagramImportOptions{RootDir: empty, Account: "example", SelfName: "  "}, "--self-name"},
		{"missing inbox", InstagramImportOptions{RootDir: empty, Account: "example", SelfName: "Nova"}, "no supported inbox"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := testutil.NewTestStore(t)
			_, err := ImportInstagram(t.Context(), st, tc.opts)
			require.ErrorContains(t, err, tc.want)
			var sources int
			require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT count(*) FROM sources`).Scan(&sources))
			assert.Zero(t, sources)
		})
	}
}

func TestImportInstagramMediaRecoveryAndContainment(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	media := "your_instagram_activity/messages/inbox/circle/photos/fiction.txt"
	record := instagramTestRecord("media", 1730500000123)
	photos := []map[string]string{{"uri": media}, {"uri": "../escape.txt"}, {"uri": "/absolute.txt"}, {"uri": "directory"}}
	require.NoError(os.Mkdir(filepath.Join(root, "directory"), 0700))
	require.NoError(os.WriteFile(filepath.Join(root, "voice.ogg"), []byte("invented audio payload"), 0600))
	rejected := 3
	if os.Symlink(filepath.Join(root, "voice.ogg"), filepath.Join(root, "linked.jpg")) == nil {
		photos = append(photos, map[string]string{"uri": "linked.jpg"})
		rejected++
	}
	outside := t.TempDir()
	require.NoError(os.WriteFile(filepath.Join(outside, "secret.jpg"), []byte("outside export"), 0600))
	if os.Symlink(outside, filepath.Join(root, "linked_dir")) == nil {
		photos = append(photos, map[string]string{"uri": "linked_dir/secret.jpg"})
		rejected++
	}
	record["photos"] = photos
	record["audio_files"] = []map[string]string{{"uri": "voice.ogg"}}
	instagramTestShard(t, root, "circle", record)

	opts := InstagramImportOptions{RootDir: root, Account: "example", SelfName: "Nova Example", AttachmentsDir: t.TempDir()}
	summary, err := ImportInstagram(t.Context(), st, opts)
	require.NoError(err)
	assert.Equal(1, summary.MediaMissing)
	assert.Equal(rejected, summary.MediaRejected)
	count, items := testutil.LatestImportErrors(t, st, summary.SourceID)
	assert.EqualValues(rejected, count)
	assert.Len(items, rejected)
	assert.Equal(1, summary.AttachmentsStored)

	// Supplying the missing media later fills the slot without modifying already-stored media.
	full := filepath.Join(root, filepath.FromSlash(media))
	require.NoError(os.MkdirAll(filepath.Dir(full), 0700))
	require.NoError(os.WriteFile(full, []byte("invented star chart"), 0600))
	replay, err := ImportInstagram(t.Context(), st, opts)
	require.NoError(err)
	assert.Zero(replay.MessagesAdded)
	assert.Equal(1, replay.AttachmentsStored)
	assert.Zero(replay.MediaMissing)
	assert.Equal(rejected, replay.MediaRejected)
}

func TestImportInstagramLimitAndGroupRetention(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	instagramTestShard(t, root, "circle",
		map[string]any{"sender_name": "Nova Example", "timestamp_ms": 1730500000123, "content": "one"},
		map[string]any{"sender_name": "Mira Example", "timestamp_ms": 1730500001123, "content": "two"},
		map[string]any{"sender_name": "Lumen Example", "timestamp_ms": 1730500002123, "content": "three"},
	)
	opts := InstagramImportOptions{RootDir: root, Account: "example", SelfName: "Nova Example", Limit: 1}
	first, err := ImportInstagram(t.Context(), st, opts)
	require.NoError(err)
	assert.True(first.LimitReached)
	assert.EqualValues(1, first.MessagesAdded)

	opts.Limit = 0
	rest, err := ImportInstagram(t.Context(), st, opts)
	require.NoError(err)
	assert.False(rest.LimitReached)
	assert.EqualValues(2, rest.MessagesAdded)

	var convType string
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT conversation_type FROM conversations`).Scan(&convType))
	assert.Equal("group_chat", convType)

	// Re-importing with only two header members retains group_chat via ConversationParticipantsContext
	// and preserves previously archived recipients (including Lumen) on replayed messages.
	instagramTestShard(t, root, "circle",
		map[string]any{"sender_name": "Nova Example", "timestamp_ms": 1730500000123, "content": "one"},
	)
	_, err = ImportInstagram(t.Context(), st, opts)
	require.NoError(err)
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT conversation_type FROM conversations`).Scan(&convType))
	assert.Equal("group_chat", convType)

	lumenEmail := instagramAddress("example", "", "Lumen Example").Email
	var savedLumenTo int
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		st.Rebind(`SELECT count(*) FROM message_recipients mr JOIN messages m ON m.id = mr.message_id WHERE m.snippet = ? AND mr.recipient_type = 'to' AND mr.email_address = ?`),
		"one", lumenEmail,
	).Scan(&savedLumenTo))
	assert.Equal(1, savedLumenTo)
	_, toLumenMatches, err := st.SearchMessagesQueryContext(t.Context(), &search.Query{ToAddrs: []string{lumenEmail}}, 0, 10)
	require.NoError(err)
	assert.Equal(int64(2), toLumenMatches)

	// Re-importing the same message without sender_name still excludes the restored sender
	// from to-recipients while retaining Lumen and Mira.
	instagramTestShard(t, root, "circle",
		map[string]any{"timestamp_ms": 1730500000123, "content": "one"},
	)
	_, err = ImportInstagram(t.Context(), st, opts)
	require.NoError(err)
	var toCountAfterSenderless int
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		st.Rebind(`SELECT count(*) FROM message_recipients mr JOIN messages m ON m.id = mr.message_id WHERE m.snippet = ? AND mr.recipient_type = 'to'`),
		"one",
	).Scan(&toCountAfterSenderless))
	assert.Equal(2, toCountAfterSenderless)
	novaEmail := instagramAddress("example", "", "Nova Example").Email
	var novaAsTo int
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		st.Rebind(`SELECT count(*) FROM message_recipients mr JOIN messages m ON m.id = mr.message_id WHERE m.snippet = ? AND mr.recipient_type = 'to' AND mr.email_address = ?`),
		"one", novaEmail,
	).Scan(&novaAsTo))
	assert.Zero(novaAsTo)
}

func TestImportInstagramFailedShardsAndSkippedBadThread(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	root := t.TempDir()

	// Bad thread whose first shard claims b_good's thread_path and second shard
	// conflicts must fail without poisoning seenKeys for b_good.
	badDir := filepath.Join(root, "your_instagram_activity", "messages", "inbox", "a_bad")
	require.NoError(os.MkdirAll(badDir, 0700))
	require.NoError(os.WriteFile(filepath.Join(badDir, "message_1.json"), []byte(`{"thread_path":"inbox/b_good","messages":[]}`), 0600))
	require.NoError(os.WriteFile(filepath.Join(badDir, "message_2.json"), []byte(`{"thread_path":"inbox/two","messages":[]}`), 0600))

	// Good thread with one valid shard, one corrupt shard, one missing-messages shard, and one unsupported sibling.
	record := instagramTestRecord("valid", 1730500000123)
	record["photos"] = []map[string]string{{"uri": ""}, {"uri": "your_instagram_activity/messages/inbox/b_good"}}
	instagramTestShard(t, root, "b_good", record)
	goodDir := filepath.Join(root, "your_instagram_activity", "messages", "inbox", "b_good")
	require.NoError(os.WriteFile(filepath.Join(goodDir, "message_2.json"), []byte(`{"messages":[`), 0600))
	require.NoError(os.WriteFile(filepath.Join(goodDir, "message_3.json"), []byte(`{"title":"No messages"}`), 0600))
	require.NoError(os.WriteFile(filepath.Join(goodDir, "message_final.json"), []byte(`{"messages":[]}`), 0600))

	summary, err := ImportInstagram(t.Context(), st, InstagramImportOptions{RootDir: root, Account: "example", SelfName: "Nova Example"})
	require.NoError(err)
	assert.Equal(2, summary.ThreadsProcessed)
	assert.EqualValues(1, summary.ThreadsSkipped)
	assert.Equal(1, summary.Errors)
	assert.EqualValues(1, summary.MessagesAdded)
	assert.True(summary.Incomplete)
	assert.EqualValues(3, summary.FilesSkipped)
	require.Len(summary.FailedFiles, 2)
	assert.Equal("your_instagram_activity/messages/inbox/b_good/message_2.json", summary.FailedFiles[0].Path)
	require.ErrorIs(summary.FailedFiles[0].Err, ErrCorruptJSON)
	assert.Equal("your_instagram_activity/messages/inbox/b_good/message_3.json", summary.FailedFiles[1].Path)
	require.ErrorContains(summary.FailedFiles[1].Err, "missing messages array")
	count, messages := testutil.LatestImportErrors(t, st, summary.SourceID)
	assert.EqualValues(6, count)
	assert.ElementsMatch([]string{
		"your_instagram_activity/messages/inbox/a_bad: conversation paths conflict between message files",
		"your_instagram_activity/messages/inbox/b_good/message_final.json: expected message_<N>.json",
		"your_instagram_activity/messages/inbox/b_good/message_1.json: attachment has no path",
		"your_instagram_activity/messages/inbox/b_good: not a regular file",
		summary.FailedFiles[0].Path + ": " + summary.FailedFiles[0].Err.Error(),
		summary.FailedFiles[1].Path + ": missing messages array",
	}, messages)
}

func TestImportInstagramReplayPreservesPriorSender(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	opts := InstagramImportOptions{RootDir: root, Account: "example", SelfName: "Nova Example"}

	instagramTestShard(t, root, "mira",
		map[string]any{"sender_name": "Nova Example", "timestamp_ms": 1730500000123, "content": "sent earlier"},
		map[string]any{"sender_name": "Mira Example", "timestamp_ms": 1730500002123, "content": "received earlier"},
	)
	first, err := ImportInstagram(t.Context(), st, opts)
	require.NoError(err)
	assert.EqualValues(1, first.FromMeCount)

	var origSenderID sql.NullInt64
	var origFromMe bool
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		st.Rebind(`SELECT sender_id, is_from_me FROM messages WHERE snippet = ?`),
		"sent earlier",
	).Scan(&origSenderID, &origFromMe))
	require.True(origSenderID.Valid)
	assert.True(origFromMe)

	var miraSenderID sql.NullInt64
	var miraEmail string
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		st.Rebind(`SELECT m.sender_id, p.email_address FROM messages m JOIN participants p ON p.id = m.sender_id WHERE m.snippet = ?`),
		"received earlier",
	).Scan(&miraSenderID, &miraEmail))
	require.True(miraSenderID.Valid)

	// Confirm an identity link marking Mira as "me" before replaying without sender_name.
	require.NoError(st.AddAccountIdentityAndRefreshMessageAttributionContext(t.Context(), first.SourceID, miraEmail, "manual", ""))
	var linkedFromMe bool
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		st.Rebind(`SELECT is_from_me FROM messages WHERE snippet = ?`),
		"received earlier",
	).Scan(&linkedFromMe))
	assert.True(linkedFromMe)

	// Re-import both messages without sender_name alongside a brand-new senderless message.
	instagramTestShard(t, root, "mira",
		map[string]any{"timestamp_ms": 1730500000123, "content": "sent earlier"},
		map[string]any{"timestamp_ms": 1730500002123, "content": "received earlier"},
		map[string]any{"timestamp_ms": 1730500005123, "content": "brand new system note"},
	)
	replay, err := ImportInstagram(t.Context(), st, opts)
	require.NoError(err)
	assert.EqualValues(1, replay.MessagesAdded)
	assert.EqualValues(2, replay.MessagesSkipped)
	assert.EqualValues(1, replay.FromMeCount)

	var preservedSenderID sql.NullInt64
	var preservedFromMe bool
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		st.Rebind(`SELECT sender_id, is_from_me FROM messages WHERE snippet = ?`),
		"sent earlier",
	).Scan(&preservedSenderID, &preservedFromMe))
	assert.Equal(origSenderID, preservedSenderID)
	assert.True(preservedFromMe)

	// Mira's message keeps its derived is_from_me while linked, without baking it into source_is_from_me.
	var miraPreservedID sql.NullInt64
	var miraFromMe, miraSourceFromMe bool
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		st.Rebind(`SELECT sender_id, is_from_me, COALESCE(source_is_from_me, FALSE) FROM messages WHERE snippet = ?`),
		"received earlier",
	).Scan(&miraPreservedID, &miraFromMe, &miraSourceFromMe))
	assert.Equal(miraSenderID, miraPreservedID)
	assert.True(miraFromMe)
	assert.False(miraSourceFromMe)

	// Removing the confirmed identity link clears derived is_from_me on Mira's message
	// while keeping explicit --self-name attribution on Nova's message.
	removed, err := st.RemoveAccountIdentityContext(t.Context(), first.SourceID, miraEmail)
	require.NoError(err)
	assert.EqualValues(1, removed)
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		st.Rebind(`SELECT is_from_me FROM messages WHERE snippet = ?`),
		"received earlier",
	).Scan(&miraFromMe))
	assert.False(miraFromMe)
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		st.Rebind(`SELECT is_from_me FROM messages WHERE snippet = ?`),
		"sent earlier",
	).Scan(&preservedFromMe))
	assert.True(preservedFromMe)

	var fromDisplay string
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		st.Rebind(`SELECT mr.display_name FROM message_recipients mr JOIN messages m ON m.id = mr.message_id WHERE m.snippet = ? AND mr.recipient_type = 'from'`),
		"sent earlier",
	).Scan(&fromDisplay))
	assert.Equal("Nova Example", fromDisplay)

	var toSelfCount int
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		st.Rebind(`SELECT count(*) FROM message_recipients mr JOIN messages m ON m.id = mr.message_id WHERE m.snippet = ? AND mr.recipient_type = 'to' AND mr.participant_id = ?`),
		"sent earlier", origSenderID.Int64,
	).Scan(&toSelfCount))
	assert.Zero(toSelfCount)

	var newSenderID sql.NullInt64
	var newFromMe bool
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		st.Rebind(`SELECT sender_id, is_from_me FROM messages WHERE snippet = ?`),
		"brand new system note",
	).Scan(&newSenderID, &newFromMe))
	assert.False(newSenderID.Valid)
	assert.False(newFromMe)
}

func TestImportInstagramRenamedConversationRefreshesRetainedFTS(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	attachmentsDir := t.TempDir()
	opts := InstagramImportOptions{RootDir: root, Account: "example", SelfName: "Nova Example", AttachmentsDir: attachmentsDir}

	media := "your_instagram_activity/messages/inbox/salon/photos/note.txt"
	mediaFull := filepath.Join(root, filepath.FromSlash(media))
	require.NoError(os.MkdirAll(filepath.Dir(mediaFull), 0700))
	require.NoError(os.WriteFile(mediaFull, []byte("retained media payload"), 0600))

	writeShard := func(file, title string, records ...map[string]any) {
		dir := filepath.Join(root, "your_instagram_activity", "messages", "inbox", "salon")
		require.NoError(os.MkdirAll(dir, 0700))
		data, err := json.Marshal(map[string]any{
			"participants": []map[string]string{{"name": "Nova Example"}, {"name": "Mira Example"}},
			"title":        title,
			"thread_path":  "inbox/salon",
			"messages":     records,
		})
		require.NoError(err)
		require.NoError(os.WriteFile(filepath.Join(dir, file), data, 0600))
	}

	writeShard("message_1.json", "Starlight Salon", instagramTestRecord("first note", 1730500000123))
	second := instagramTestRecord("second note", 1730500001123)
	second["photos"] = []map[string]string{{"uri": media}}
	writeShard("message_2.json", "Starlight Salon", second)

	firstSummary, err := ImportInstagram(t.Context(), st, opts)
	require.NoError(err)
	assert.EqualValues(2, firstSummary.MessagesAdded)
	assert.Equal(1, firstSummary.AttachmentsStored)

	_, total, err := st.SearchMessagesQueryContext(t.Context(), &search.Query{TextTerms: []string{"Starlight"}}, 0, 10)
	require.NoError(err)
	assert.Equal(int64(2), total)

	// Re-import with a renamed title while omitting the second message via a corrupt shard.
	// Cancel mid-refresh after the first archived message so the new title is saved while
	// the second message still has stale FTS, then verify retry finishes repairing it.
	writeShard("message_1.json", "Comet Lounge", instagramTestRecord("first note", 1730500000123))
	require.NoError(os.WriteFile(
		filepath.Join(root, "your_instagram_activity", "messages", "inbox", "salon", "message_2.json"),
		[]byte(`{"messages":[`), 0600,
	))

	cancelCtx, cancel := context.WithCancel(t.Context())
	defer cancel()
	seenRefreshes := 0
	prevHook := instagramBeforeFTSRefreshHook
	instagramBeforeFTSRefreshHook = func(int64) {
		seenRefreshes++
		if seenRefreshes == 2 {
			cancel()
		}
	}
	t.Cleanup(func() { instagramBeforeFTSRefreshHook = prevHook })

	_, err = ImportInstagram(cancelCtx, st, opts)
	require.ErrorIs(err, context.Canceled)
	instagramBeforeFTSRefreshHook = prevHook

	// Mid-interruption: the new title is persisted, one message was refreshed, and the
	// omitted second message still matches the old title.
	_, partialNew, err := st.SearchMessagesQueryContext(t.Context(), &search.Query{TextTerms: []string{"Comet"}}, 0, 10)
	require.NoError(err)
	assert.Equal(int64(1), partialNew)
	_, partialOld, err := st.SearchMessagesQueryContext(t.Context(), &search.Query{TextTerms: []string{"Starlight"}}, 0, 10)
	require.NoError(err)
	assert.Equal(int64(1), partialOld)

	// Retrying the same replay completes the unfinished FTS refresh for all archived messages.
	replay, err := ImportInstagram(t.Context(), st, opts)
	require.NoError(err)
	assert.Zero(replay.MessagesAdded)
	assert.True(replay.Incomplete)

	// Both messages (including the retained message omitted from replay) now match the new title
	// and no longer match the old title, without rebuilding FTS.
	_, newTotal, err := st.SearchMessagesQueryContext(t.Context(), &search.Query{TextTerms: []string{"Comet"}}, 0, 10)
	require.NoError(err)
	assert.Equal(int64(2), newTotal)
	_, oldTotal, err := st.SearchMessagesQueryContext(t.Context(), &search.Query{TextTerms: []string{"Starlight"}}, 0, 10)
	require.NoError(err)
	assert.Zero(oldTotal)

	// Pending refresh metadata is cleared once all rows are updated.
	var meta sql.NullString
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT metadata FROM conversations`).Scan(&meta))
	assert.False(instagramFTSTitlePending(meta))

	// Retained body and attachment remain intact.
	_, bodyTotal, err := st.SearchMessagesQueryContext(t.Context(), &search.Query{TextTerms: []string{"second"}}, 0, 10)
	require.NoError(err)
	assert.Equal(int64(1), bodyTotal)
	var storedMedia int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT count(*) FROM attachments WHERE storage_path <> ''`).Scan(&storedMedia))
	assert.Equal(1, storedMedia)
}

func TestImportInstagramReplayPreservesArchivedReactions(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	opts := InstagramImportOptions{RootDir: root, Account: "example", SelfName: "Nova Example"}

	withReaction := instagramTestRecord("stargazing tonight", 1730500000123)
	withReaction["reactions"] = []map[string]string{{"actor": "Nova Example", "reaction": "✨"}}
	instagramTestShard(t, root, "mira", withReaction)

	first, err := ImportInstagram(t.Context(), st, opts)
	require.NoError(err)
	assert.Equal(1, first.ReactionsAdded)

	var msgID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages`).Scan(&msgID))
	rawBefore, err := st.GetMessageRawContext(t.Context(), msgID)
	require.NoError(err)

	// Re-import the same message with reactions omitted: archived reactions, body text,
	// search text, and raw payload must all survive.
	instagramTestShard(t, root, "mira", instagramTestRecord("stargazing tonight", 1730500000123))
	replay, err := ImportInstagram(t.Context(), st, opts)
	require.NoError(err)
	assert.Zero(replay.MessagesAdded)
	assert.Zero(replay.ReactionsAdded)

	var reactionCount int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT count(*) FROM reactions`).Scan(&reactionCount))
	assert.Equal(1, reactionCount)

	var body string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT body_text FROM message_bodies WHERE message_id = ?`), msgID).Scan(&body))
	assert.Contains(body, "✨")
	assert.Contains(body, "Nova Example")

	_, ftsTotal, err := st.SearchMessagesQueryContext(t.Context(), &search.Query{TextTerms: []string{"Nova"}}, 0, 10)
	require.NoError(err)
	assert.Equal(int64(1), ftsTotal)

	rawAfter, err := st.GetMessageRawContext(t.Context(), msgID)
	require.NoError(err)
	assert.Equal(string(rawBefore), string(rawAfter))

	// Re-importing with a new reaction merges it with the archived reaction without dropping the old one.
	withNewReaction := instagramTestRecord("stargazing tonight", 1730500000123)
	withNewReaction["reactions"] = []map[string]string{{"actor": "Mira Example", "reaction": "🔭"}}
	instagramTestShard(t, root, "mira", withNewReaction)
	merged, err := ImportInstagram(t.Context(), st, opts)
	require.NoError(err)
	assert.Equal(1, merged.ReactionsAdded)

	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT count(*) FROM reactions`).Scan(&reactionCount))
	assert.Equal(2, reactionCount)
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT body_text FROM message_bodies WHERE message_id = ?`), msgID).Scan(&body))
	assert.Contains(body, "✨")
	assert.Contains(body, "🔭")
}

func TestImportInstagramAnsweredCallReplayUpdatesInPlace(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	opts := InstagramImportOptions{RootDir: root, Account: "example", SelfName: "Nova Example"}
	call := instagramTestRecord("The video call ended.", 1730500000123)
	call["type"] = "Call"
	call["reactions"] = []map[string]string{{"actor": "Nova Example", "reaction": "✨"}}

	// Earlier imports archived this answered call under the missed-call body.
	call["missed"] = true
	instagramTestShard(t, root, "mira", call)
	first, err := ImportInstagram(t.Context(), st, opts)
	require.NoError(err)
	require.EqualValues(1, first.MessagesAdded)
	var msgID int64
	var key string
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id, source_message_id FROM messages`).Scan(&msgID, &key))
	// The key earlier releases stored: the digest is the SHA-256 prefix of
	// "[call: missed, 0s]". Changing it would duplicate archived calls.
	require.Equal("inbox/mira__c1730500000123-c3bee3e03ab9-0", key)

	call["missed"] = false
	instagramTestShard(t, root, "mira", call)
	replay, err := ImportInstagram(t.Context(), st, opts)
	require.NoError(err)
	assert.Zero(replay.MessagesAdded)
	assert.Equal(1, countMessages(t, st, ""))
	body, err := st.GetMessageBodyText(t.Context(), msgID)
	require.NoError(err)
	assert.Equal("[call]\n\n[reacted: ✨ (Nova Example)]", body)
	_, total, err := st.SearchMessagesQueryContext(t.Context(), &search.Query{TextTerms: []string{"missed"}}, 0, 10)
	require.NoError(err)
	assert.Zero(total)
}

func TestImportInstagramDeletedAccounts(t *testing.T) {
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	opts := InstagramImportOptions{RootDir: t.TempDir(), Account: "example", SelfName: "Nova Example"}
	const deleted = "Instagram User"
	const mira = "Mira Example"
	threads := map[string][]string{
		"first": {opts.SelfName, deleted},
		"group": {opts.SelfName, deleted, mira},
		// The deleted account reacted before leaving the group.
		"actor": {opts.SelfName, mira, "Lumen Example"},
	}
	for thread, names := range threads {
		in := instagramTestRecord(thread, 1700000000000)
		in["sender_name"] = names[1]
		out := instagramTestRecord("reply", 1700000001000)
		out["sender_name"] = opts.SelfName
		out["reactions"] = []map[string]string{{"actor": deleted, "reaction": "✨"}}
		in["reactions"] = []map[string]string{{"actor": opts.SelfName, "reaction": "👍"}}
		instagramShardWithParticipants(t, opts.RootDir, "inbox/"+thread, names, in, out)
	}
	first, err := ImportInstagram(ctx, st, opts)
	require.NoError(t, err)
	require.EqualValues(t, 6, first.MessagesAdded)
	address := func(thread, name string) string { return instagramAddress(opts.Account, "inbox/"+thread, name).Email }
	check := func() {
		t.Helper()
		for thread, names := range threads {
			kind := "direct_chat"
			if len(names) == 3 {
				kind = "group_chat"
			}
			email := address(thread, names[1])
			_, total, err := st.SearchMessagesQueryContext(ctx, &search.Query{FromAddrs: []string{email}}, 0, 10)
			require.NoError(t, err)
			assert.EqualValues(t, 1, total, thread)
			var convID int64
			var gotKind string
			require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind(`SELECT id, conversation_type FROM conversations WHERE source_conversation_id=?`), "inbox/"+thread).Scan(&convID, &gotKind))
			assert.Equal(t, kind, gotKind)
			var members string
			require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind(`SELECT string_agg(p.email_address, ',')
				FROM conversation_participants cp JOIN participants p ON cp.participant_id=p.id
				WHERE cp.conversation_id=?`), convID).Scan(&members))
			self := address(thread, opts.SelfName)
			expected := []string{self, email}
			extra := ""
			if len(names) == 3 {
				extra = address(thread, names[2])
				expected = append(expected, extra)
			}
			assert.ElementsMatch(t, expected, strings.Split(members, ","))
			var count, correct int
			require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind(`SELECT count(*), count(CASE WHEN
				(s.email_address=? AND mr.email_address=?) OR (s.email_address=? AND mr.email_address=?) OR mr.email_address=NULLIF(?, '') THEN 1 END)
				FROM messages m JOIN participants s ON s.id=m.sender_id JOIN message_recipients mr ON mr.message_id=m.id
				WHERE m.conversation_id=? AND mr.recipient_type='to'`), email, self, self, email, extra, convID).Scan(&count, &correct))
			assert.Equal(t, 2*(len(names)-1), count)
			assert.Equal(t, count, correct)
			require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind(`SELECT count(*), count(CASE WHEN r.created_at=m.sent_at AND
				((p.email_address=? AND r.reaction_value='✨') OR (p.email_address=? AND r.reaction_value='👍')) THEN 1 END)
				FROM reactions r JOIN messages m ON m.id=r.message_id JOIN participants p ON p.id=r.participant_id WHERE m.conversation_id=?`), address(thread, deleted), self, convID).Scan(&count, &correct))
			assert.Equal(t, 2, count)
			assert.Equal(t, count, correct)
		}
	}
	check()
	// Recreate the shared participant references written by older imports.
	const old = "543a06ac113ccd29bcda4b6d5963172876e076cf12415f69abc7c54a71ec1cfc@instagram.messages"
	shared, err := st.EnsureParticipantContext(ctx, old, deleted, "instagram.messages")
	require.NoError(t, err)
	for thread := range threads {
		email := address(thread, deleted)
		id, err := st.EmailParticipantContext(ctx, email)
		require.NoError(t, err)
		require.NotZero(t, id)
		for _, query := range []string{
			"UPDATE messages SET sender_id=? WHERE sender_id=?",
			"UPDATE conversation_participants SET participant_id=? WHERE participant_id=?",
			"UPDATE reactions SET participant_id=? WHERE participant_id=?",
		} {
			_, err = st.DB().ExecContext(ctx, st.Rebind(query), shared, id)
			require.NoError(t, err)
		}
		_, err = st.DB().ExecContext(ctx, st.Rebind("UPDATE message_recipients SET participant_id=?, email_address=? WHERE participant_id=?"), shared, old, id)
		require.NoError(t, err)
		_, err = st.DB().ExecContext(ctx, st.Rebind("DELETE FROM participants WHERE id=?"), id)
		require.NoError(t, err)
	}
	instagramShardWithParticipants(t, opts.RootDir, "inbox/group", nil, []map[string]any{}...)
	replay, err := ImportInstagram(ctx, st, opts)
	require.NoError(t, err)
	assert.Zero(t, replay.MessagesAdded)
	assert.EqualValues(t, 4, replay.MessagesSkipped)
	check()

	// An older import adds the shared member, recipient, and reaction back alongside the repaired ones.
	id, err := st.EmailParticipantContext(ctx, address("first", deleted))
	require.NoError(t, err)
	_, err = st.DB().ExecContext(ctx, st.Rebind(`INSERT INTO conversation_participants (conversation_id, participant_id)
		SELECT conversation_id, ? FROM conversation_participants WHERE participant_id=?`), shared, id)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(ctx, st.Rebind(`INSERT INTO message_recipients (message_id, participant_id, recipient_type, email_address)
		SELECT message_id, ?, 'to', ? FROM message_recipients WHERE participant_id=? AND recipient_type='to'`), shared, old, id)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(ctx, st.Rebind(`INSERT INTO reactions (message_id, participant_id, reaction_type, reaction_value, created_at)
		SELECT message_id, ?, reaction_type, reaction_value, created_at FROM reactions WHERE participant_id=?`), shared, id)
	require.NoError(t, err)
	replay, err = ImportInstagram(ctx, st, opts)
	require.NoError(t, err)
	assert.Zero(t, replay.Errors)
	assert.Zero(t, replay.MessagesAdded)
	check()
}

func TestImportInstagramFailedCopyKeepsMessages(t *testing.T) {
	st, root := testutil.NewTestStore(t), t.TempDir()
	record := instagramTestRecord("photo", 1730500000123)
	record["photos"] = []map[string]string{{"uri": "photo.jpg"}}
	instagramTestShard(t, root, "circle", record, instagramTestRecord("later", 1730500001123))
	file := filepath.Join(root, "photo.jpg")
	require.NoError(t, os.WriteFile(file, []byte("photo"), 0600))
	var logs strings.Builder
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	summary, err := ImportInstagram(t.Context(), st, InstagramImportOptions{RootDir: root, Account: "example", SelfName: "Nova Example", AttachmentsDir: file, Logger: logger})
	require.NoError(t, err)
	assert.Contains(t, logs.String(), `level=WARN msg="instagram: store media failed" uri=photo.jpg err=`)
	assert.EqualValues(t, 2, summary.MessagesAdded)
	assert.Zero(t, summary.AttachmentsStored)
	count, items := testutil.LatestImportErrors(t, st, summary.SourceID)
	assert.EqualValues(t, 1, count)
	require.Len(t, items, 1)
	assert.Contains(t, items[0], "photo.jpg: ")
	assert.NotContains(t, items[0], root)
}

func TestImportInstagramRequestStrangerSeparatedFromFriend(t *testing.T) {
	require, assert := require.New(t), assert.New(t)
	st, root := testutil.NewTestStore(t), t.TempDir()

	writeThread := func(folder, dir, title, sender, content string, ts int64) {
		p := filepath.Join(root, "your_instagram_activity", "messages", folder, dir, "message_1.json")
		require.NoError(os.MkdirAll(filepath.Dir(p), 0755))
		payload := fmt.Sprintf(`{"participants":[{"name":"Nova Example"},{"name":%q}],"messages":[{"sender_name":%q,"timestamp_ms":%d,"content":%q,"type":"Generic"}],"title":%q,"thread_path":"%s/%s"}`,
			title, sender, ts, content, title, folder, dir)
		require.NoError(os.WriteFile(p, []byte(payload), 0600))
	}

	// Friend Ann Lee in inbox, stranger Ann Lee only in message_requests,
	// and accepted request Bob in both message_requests and inbox.
	writeThread("inbox", "ann_friend_1", "Ann Lee", "Ann Lee", "From real friend", 1730500000000)
	writeThread("message_requests", "ann_stranger_2", "Ann Lee", "Ann Lee", "From stranger request", 1730500060000)
	writeThread("message_requests", "bob_accepted_3", "Bob Accepted", "Bob Accepted", "Accepted request message", 1730500120000)
	writeThread("inbox", "bob_accepted_3", "Bob Accepted", "Bob Accepted", "Accepted request message", 1730500120000)

	opts := InstagramImportOptions{RootDir: root, Account: "orbit.example", SelfName: "Nova Example"}
	summary, err := ImportInstagram(t.Context(), st, opts)
	require.NoError(err)
	assert.EqualValues(3, summary.MessagesAdded)

	var friendSender, strangerSender, bobSender int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT sender_id FROM messages WHERE snippet = 'From real friend'`).Scan(&friendSender))
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT sender_id FROM messages WHERE snippet = 'From stranger request'`).Scan(&strangerSender))
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT sender_id FROM messages WHERE snippet = 'Accepted request message'`).Scan(&bobSender))
	assert.NotEqual(friendSender, strangerSender, "unaccepted message_requests stranger must stay separate from same-named inbox friend")

	// Accepted request present in both folders keeps a single contact.
	var bobContacts int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM participants WHERE display_name = 'Bob Accepted'`).Scan(&bobContacts))
	assert.Equal(1, bobContacts)
	assert.NotZero(bobSender)

	// Re-importing when a previously unaccepted request is moved to inbox keeps
	// its history (and new messages in that thread) on its saved profile instead
	// of moving them onto a friend with the same display name.
	require.NoError(os.RemoveAll(filepath.Join(root, "your_instagram_activity", "messages", "message_requests", "ann_stranger_2")))
	pAccepted := filepath.Join(root, "your_instagram_activity", "messages", "inbox", "ann_stranger_2", "message_1.json")
	require.NoError(os.MkdirAll(filepath.Dir(pAccepted), 0755))
	require.NoError(os.WriteFile(pAccepted, []byte(`{"participants":[{"name":"Nova Example"},{"name":"Ann Lee"}],"messages":[
		{"sender_name":"Ann Lee","timestamp_ms":1730500060000,"content":"From stranger request","type":"Generic"},
		{"sender_name":"Ann Lee","timestamp_ms":1730500180000,"content":"Follow-up after accept","type":"Generic"}
	],"title":"Ann Lee","thread_path":"inbox/ann_stranger_2"}`), 0600))
	_, err = ImportInstagram(t.Context(), st, opts)
	require.NoError(err)
	var afterAcceptSender, followUpSender int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT sender_id FROM messages WHERE snippet = 'From stranger request'`).Scan(&afterAcceptSender))
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT sender_id FROM messages WHERE snippet = 'Follow-up after accept'`).Scan(&followUpSender))
	assert.Equal(strangerSender, afterAcceptSender, "accepting a request must keep its history on its saved profile")
	assert.Equal(strangerSender, followUpSender, "follow-up messages in an accepted request must stay on the same saved profile")
	assert.NotEqual(friendSender, afterAcceptSender, "accepting a request must not move history to a same-named friend")
}

func TestImportInstagramDefaultIdentityCountsReceivedAsInbound(t *testing.T) {
	require, assert := require.New(t), assert.New(t)
	st, root := testutil.NewTestStore(t), t.TempDir()

	p := filepath.Join(root, "your_instagram_activity", "messages", "inbox", "friend_1", "message_1.json")
	require.NoError(os.MkdirAll(filepath.Dir(p), 0755))
	require.NoError(os.WriteFile(p, []byte(`{"participants":[{"name":"Nova Example"},{"name":"Friend Example"}],"messages":[
		{"sender_name":"Nova Example","timestamp_ms":1730500000000,"content":"Sent first","type":"Generic"},
		{"sender_name":"Friend Example","timestamp_ms":1730500540000,"content":"Friend replied nine minutes later","type":"Generic"}
	],"title":"Friend Example","thread_path":"inbox/friend_1"}`), 0600))

	opts := InstagramImportOptions{RootDir: root, Account: "orbit.example", SelfName: "Nova Example"}
	summary, err := ImportInstagram(t.Context(), st, opts)
	require.NoError(err)
	assert.EqualValues(2, summary.MessagesAdded)
	assert.Equal(activityrecord.DirectionOutbound, testutil.MessageDirection(t, st, "Sent first"))
	assert.Equal(activityrecord.DirectionInbound, testutil.MessageDirection(t, st, "Friend replied nine minutes later"))

	// Simulate an archive imported before default identity was saved, then re-import to repair.
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`DELETE FROM account_identities WHERE source_id = ?`), summary.SourceID)
	require.NoError(err)
	_, err = ImportInstagram(t.Context(), st, opts)
	require.NoError(err)
	assert.Equal(activityrecord.DirectionInbound, testutil.MessageDirection(t, st, "Friend replied nine minutes later"))
}

func TestImportInstagramRequestPromotionConsistencyAndOlderReplay(t *testing.T) {
	require, assert := require.New(t), assert.New(t)
	st := testutil.NewTestStore(t)

	writeExport := func(dir, folder string) {
		p := filepath.Join(dir, "your_instagram_activity", "messages", folder, "ann_req_1", "message_1.json")
		require.NoError(os.MkdirAll(filepath.Dir(p), 0755))
		payload := fmt.Sprintf(`{"participants":[{"name":"Nova Example"},{"name":"Ann Lee"}],"messages":[
			{"sender_name":"Ann Lee","timestamp_ms":1730500000000,"content":"Request hello","type":"Generic","reactions":[{"reaction":"\u00e2\u009d\u00a4","actor":"Reactor Only"}]}
		],"title":"Ann Lee","thread_path":"%s/ann_req_1"}`, folder)
		require.NoError(os.WriteFile(p, []byte(payload), 0600))
	}

	// Step 1: Import as unaccepted request (includes a reaction-only actor).
	reqRoot := t.TempDir()
	writeExport(reqRoot, "message_requests")
	_, err := ImportInstagram(t.Context(), st, InstagramImportOptions{RootDir: reqRoot, Account: "orbit.example", SelfName: "Nova Example"})
	require.NoError(err)

	// Step 2: Accept into inbox and import newer export.
	inboxRoot := t.TempDir()
	writeExport(inboxRoot, "inbox")
	_, err = ImportInstagram(t.Context(), st, InstagramImportOptions{RootDir: inboxRoot, Account: "orbit.example", SelfName: "Nova Example"})
	require.NoError(err)

	// Every message_recipients.email_address must match participants.email_address.
	var mismatchedRecipients int
	require.NoError(st.DB().QueryRowContext(t.Context(), `
		SELECT COUNT(*) FROM message_recipients mr
		JOIN participants p ON p.id = mr.participant_id
		WHERE mr.email_address <> p.email_address`).Scan(&mismatchedRecipients))
	assert.Zero(mismatchedRecipients, "promotion must update message_recipients.email_address alongside participant_id")

	// Reaction-only actor must NOT become a conversation member.
	var memberCount int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM conversation_participants`).Scan(&memberCount))
	assert.Equal(2, memberCount)

	var promotedSender int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT sender_id FROM messages`).Scan(&promotedSender))

	// Step 3: Replaying the older request-only export must NOT demote the already-accepted contact.
	_, err = ImportInstagram(t.Context(), st, InstagramImportOptions{RootDir: reqRoot, Account: "orbit.example", SelfName: "Nova Example"})
	require.NoError(err)
	var afterOlderReplay int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT sender_id FROM messages`).Scan(&afterOlderReplay))
	assert.Equal(promotedSender, afterOlderReplay, "replaying an older request-only export must keep accepted contact promoted")
}

func TestImportInstagramPreFixInboxArchiveNotDemotedByOlderRequestExport(t *testing.T) {
	require, assert := require.New(t), assert.New(t)
	st := testutil.NewTestStore(t)

	// Step 1: Import an inbox conversation with an owner reply (and clear
	// conversation metadata to simulate an archive created by origin/main).
	inboxRoot := t.TempDir()
	pInbox := filepath.Join(inboxRoot, "your_instagram_activity", "messages", "inbox", "ann_legacy_1", "message_1.json")
	require.NoError(os.MkdirAll(filepath.Dir(pInbox), 0755))
	require.NoError(os.WriteFile(pInbox, []byte(`{"participants":[{"name":"Nova Example"},{"name":"Ann Lee"}],"messages":[
		{"sender_name":"Ann Lee","timestamp_ms":1730500000000,"content":"Initial request","type":"Generic"},
		{"sender_name":"Nova Example","timestamp_ms":1730500060000,"content":"Inbox reply from owner","type":"Generic"}
	],"title":"Ann Lee","thread_path":"inbox/ann_legacy_1"}`), 0600))
	opts := InstagramImportOptions{RootDir: inboxRoot, Account: "orbit.example", SelfName: "Nova Example"}
	_, err := ImportInstagram(t.Context(), st, opts)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `UPDATE conversations SET metadata = NULL`)
	require.NoError(err)

	var inboxSender int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT sender_id FROM messages WHERE snippet = 'Initial request'`).Scan(&inboxSender))

	// Step 2: Replay an older request-only export containing only the initial request.
	reqRoot := t.TempDir()
	pReq := filepath.Join(reqRoot, "your_instagram_activity", "messages", "message_requests", "ann_legacy_1", "message_1.json")
	require.NoError(os.MkdirAll(filepath.Dir(pReq), 0755))
	require.NoError(os.WriteFile(pReq, []byte(`{"participants":[{"name":"Nova Example"},{"name":"Ann Lee"}],"messages":[
		{"sender_name":"Ann Lee","timestamp_ms":1730500000000,"content":"Initial request","type":"Generic"}
	],"title":"Ann Lee","thread_path":"message_requests/ann_legacy_1"}`), 0600))
	_, err = ImportInstagram(t.Context(), st, InstagramImportOptions{RootDir: reqRoot, Account: "orbit.example", SelfName: "Nova Example"})
	require.NoError(err)

	var afterSender int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT sender_id FROM messages WHERE snippet = 'Initial request'`).Scan(&afterSender))
	assert.Equal(inboxSender, afterSender, "older request-only export must not demote an existing inbox conversation")
}

func TestImportInstagramShorterRequestExportDoesNotMergeStrangerWithFriend(t *testing.T) {
	require, assert := require.New(t), assert.New(t)
	st := testutil.NewTestStore(t)

	// Step 1: Import an inbox chat with friend Ann Lee and a 2-message unaccepted
	// message request from a stranger also named Ann Lee.
	fullRoot := t.TempDir()
	pFriend := filepath.Join(fullRoot, "your_instagram_activity", "messages", "inbox", "ann_friend_1", "message_1.json")
	pStranger := filepath.Join(fullRoot, "your_instagram_activity", "messages", "message_requests", "ann_stranger_2", "message_1.json")
	require.NoError(os.MkdirAll(filepath.Dir(pFriend), 0755))
	require.NoError(os.MkdirAll(filepath.Dir(pStranger), 0755))
	require.NoError(os.WriteFile(pFriend, []byte(`{"participants":[{"name":"Nova Example"},{"name":"Ann Lee"}],"messages":[
		{"sender_name":"Ann Lee","timestamp_ms":1730600000000,"content":"Friend hello","type":"Generic"}
	],"title":"Ann Lee","thread_path":"inbox/ann_friend_1"}`), 0600))
	require.NoError(os.WriteFile(pStranger, []byte(`{"participants":[{"name":"Nova Example"},{"name":"Ann Lee"}],"messages":[
		{"sender_name":"Ann Lee","timestamp_ms":1730600010000,"content":"Stranger first","type":"Generic"},
		{"sender_name":"Ann Lee","timestamp_ms":1730600020000,"content":"Stranger follow-up","type":"Generic"}
	],"title":"Ann Lee","thread_path":"message_requests/ann_stranger_2"}`), 0600))
	_, err := ImportInstagram(t.Context(), st, InstagramImportOptions{RootDir: fullRoot, Account: "orbit.example", SelfName: "Nova Example"})
	require.NoError(err)

	var friendSender, strangerSender int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT sender_id FROM messages WHERE snippet = 'Friend hello'`).Scan(&friendSender))
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT sender_id FROM messages WHERE snippet = 'Stranger first'`).Scan(&strangerSender))
	require.NotEqual(friendSender, strangerSender)

	// Step 2: Re-import an older/shorter request-only export containing only the
	// stranger's first message. Fewer incoming messages than archived must NOT
	// falsely mark the unaccepted request as accepted or merge the stranger with
	// the friend.
	shorterRoot := t.TempDir()
	pShort := filepath.Join(shorterRoot, "your_instagram_activity", "messages", "message_requests", "ann_stranger_2", "message_1.json")
	require.NoError(os.MkdirAll(filepath.Dir(pShort), 0755))
	require.NoError(os.WriteFile(pShort, []byte(`{"participants":[{"name":"Nova Example"},{"name":"Ann Lee"}],"messages":[
		{"sender_name":"Ann Lee","timestamp_ms":1730600010000,"content":"Stranger first","type":"Generic"}
	],"title":"Ann Lee","thread_path":"message_requests/ann_stranger_2"}`), 0600))
	_, err = ImportInstagram(t.Context(), st, InstagramImportOptions{RootDir: shorterRoot, Account: "orbit.example", SelfName: "Nova Example"})
	require.NoError(err)

	var afterStrangerSender int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT sender_id FROM messages WHERE snippet = 'Stranger first'`).Scan(&afterStrangerSender))
	assert.Equal(strangerSender, afterStrangerSender, "shorter request-only export must keep stranger thread-scoped")
	assert.NotEqual(friendSender, afterStrangerSender, "shorter request-only export must never merge stranger with friend")
}

func TestImportInstagramRequestEdgeCases(t *testing.T) {
	t.Run("replaying new request with owner message does not merge stranger with friend", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		st := testutil.NewTestStore(t)

		root := t.TempDir()
		pFriend := filepath.Join(root, "your_instagram_activity", "messages", "inbox", "ann_friend", "message_1.json")
		pReq := filepath.Join(root, "your_instagram_activity", "messages", "message_requests", "ann_req", "message_1.json")
		require.NoError(os.MkdirAll(filepath.Dir(pFriend), 0755))
		require.NoError(os.MkdirAll(filepath.Dir(pReq), 0755))
		require.NoError(os.WriteFile(pFriend, []byte(`{"participants":[{"name":"Nova Example"},{"name":"Ann Lee"}],"messages":[
			{"sender_name":"Ann Lee","timestamp_ms":1730700000000,"content":"Friend msg","type":"Generic"}
		],"title":"Ann Lee","thread_path":"inbox/ann_friend"}`), 0600))
		require.NoError(os.WriteFile(pReq, []byte(`{"participants":[{"name":"Nova Example"},{"name":"Ann Lee"}],"messages":[
			{"sender_name":"Ann Lee","timestamp_ms":1730700010000,"content":"Stranger msg","type":"Generic"},
			{"sender_name":"Nova Example","timestamp_ms":1730700020000,"content":"Owner note","type":"Generic"}
		],"title":"Ann Lee","thread_path":"message_requests/ann_req"}`), 0600))
		opts := InstagramImportOptions{RootDir: root, Account: "orbit.example", SelfName: "Nova Example"}
		_, err := ImportInstagram(t.Context(), st, opts)
		require.NoError(err)
		_, err = ImportInstagram(t.Context(), st, opts)
		require.NoError(err)

		var friendSender, strangerSender int64
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT sender_id FROM messages WHERE snippet = 'Friend msg'`).Scan(&friendSender))
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT sender_id FROM messages WHERE snippet = 'Stranger msg'`).Scan(&strangerSender))
		assert.NotEqual(friendSender, strangerSender)
	})

	t.Run("matching folder basename with different thread_path keeps request isolated", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		st := testutil.NewTestStore(t)

		root := t.TempDir()
		pFriend := filepath.Join(root, "your_instagram_activity", "messages", "inbox", "shared_dir", "message_1.json")
		pReq := filepath.Join(root, "your_instagram_activity", "messages", "message_requests", "shared_dir", "message_1.json")
		require.NoError(os.MkdirAll(filepath.Dir(pFriend), 0755))
		require.NoError(os.MkdirAll(filepath.Dir(pReq), 0755))
		require.NoError(os.WriteFile(pFriend, []byte(`{"participants":[{"name":"Nova Example"},{"name":"Ann Lee"}],"messages":[
			{"sender_name":"Ann Lee","timestamp_ms":1730710000000,"content":"Inbox msg","type":"Generic"}
		],"title":"Ann Lee","thread_path":"inbox/friend_unique_1"}`), 0600))
		require.NoError(os.WriteFile(pReq, []byte(`{"participants":[{"name":"Nova Example"},{"name":"Ann Lee"}],"messages":[
			{"sender_name":"Ann Lee","timestamp_ms":1730710010000,"content":"Request msg","type":"Generic"}
		],"title":"Ann Lee","thread_path":"message_requests/stranger_unique_2"}`), 0600))
		_, err := ImportInstagram(t.Context(), st, InstagramImportOptions{RootDir: root, Account: "orbit.example", SelfName: "Nova Example"})
		require.NoError(err)

		var friendSender, strangerSender int64
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT sender_id FROM messages WHERE snippet = 'Inbox msg'`).Scan(&friendSender))
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT sender_id FROM messages WHERE snippet = 'Request msg'`).Scan(&strangerSender))
		assert.NotEqual(friendSender, strangerSender)
	})

	t.Run("empty inbox export persists acceptance so older request replay stays promoted", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		st := testutil.NewTestStore(t)

		reqRoot := t.TempDir()
		pReq := filepath.Join(reqRoot, "your_instagram_activity", "messages", "message_requests", "ann_empty_1", "message_1.json")
		require.NoError(os.MkdirAll(filepath.Dir(pReq), 0755))
		require.NoError(os.WriteFile(pReq, []byte(`{"participants":[{"name":"Nova Example"},{"name":"Ann Lee"}],"messages":[
			{"sender_name":"Ann Lee","timestamp_ms":1730720000000,"content":"Original request","type":"Generic"}
		],"title":"Ann Lee","thread_path":"message_requests/ann_empty_1"}`), 0600))
		_, err := ImportInstagram(t.Context(), st, InstagramImportOptions{RootDir: reqRoot, Account: "orbit.example", SelfName: "Nova Example"})
		require.NoError(err)

		// Empty inbox export for the same thread promotes and persists acceptance.
		emptyInbox := t.TempDir()
		pInbox := filepath.Join(emptyInbox, "your_instagram_activity", "messages", "inbox", "ann_empty_1", "message_1.json")
		require.NoError(os.MkdirAll(filepath.Dir(pInbox), 0755))
		require.NoError(os.WriteFile(pInbox, []byte(`{"participants":[],"messages":[],"title":"Ann Lee","thread_path":"inbox/ann_empty_1"}`), 0600))
		_, err = ImportInstagram(t.Context(), st, InstagramImportOptions{RootDir: emptyInbox, Account: "orbit.example", SelfName: "Nova Example"})
		require.NoError(err)

		var promotedSender int64
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT sender_id FROM messages WHERE snippet = 'Original request'`).Scan(&promotedSender))

		// Replaying the older request-only export must NOT demote it.
		_, err = ImportInstagram(t.Context(), st, InstagramImportOptions{RootDir: reqRoot, Account: "orbit.example", SelfName: "Nova Example"})
		require.NoError(err)
		var afterReplay int64
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT sender_id FROM messages WHERE snippet = 'Original request'`).Scan(&afterReplay))
		assert.Equal(promotedSender, afterReplay)
	})

	t.Run("corrupt inbox files or conflicting inbox shards do not promote unaccepted request", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		st := testutil.NewTestStore(t)

		// Establish friend Ann Lee in inbox and stranger Ann Lee in message_requests.
		root := t.TempDir()
		pFriend := filepath.Join(root, "your_instagram_activity", "messages", "inbox", "ann_friend", "message_1.json")
		pReqCorrupt := filepath.Join(root, "your_instagram_activity", "messages", "message_requests", "ann_corrupt_1", "message_1.json")
		pInboxCorrupt := filepath.Join(root, "your_instagram_activity", "messages", "inbox", "ann_corrupt_1", "message_1.json")
		pReqConflict := filepath.Join(root, "your_instagram_activity", "messages", "message_requests", "ann_conflict_2", "message_1.json")
		pInboxConf1 := filepath.Join(root, "your_instagram_activity", "messages", "inbox", "ann_conflict_2", "message_1.json")
		pInboxConf2 := filepath.Join(root, "your_instagram_activity", "messages", "inbox", "ann_conflict_2", "message_2.json")
		for _, p := range []string{pFriend, pReqCorrupt, pInboxCorrupt, pReqConflict, pInboxConf1, pInboxConf2} {
			require.NoError(os.MkdirAll(filepath.Dir(p), 0755))
		}
		require.NoError(os.WriteFile(pFriend, []byte(`{"participants":[{"name":"Nova Example"},{"name":"Ann Lee"}],"messages":[
			{"sender_name":"Ann Lee","timestamp_ms":1730730000000,"content":"Friend msg","type":"Generic"}
		],"title":"Ann Lee","thread_path":"inbox/ann_friend"}`), 0600))
		require.NoError(os.WriteFile(pReqCorrupt, []byte(`{"participants":[{"name":"Nova Example"},{"name":"Ann Lee"}],"messages":[
			{"sender_name":"Ann Lee","timestamp_ms":1730730010000,"content":"Corrupt inbox stranger","type":"Generic"}
		],"title":"Ann Lee","thread_path":"message_requests/ann_corrupt_1"}`), 0600))
		require.NoError(os.WriteFile(pInboxCorrupt, []byte(`{not valid json`), 0600))
		require.NoError(os.WriteFile(pReqConflict, []byte(`{"participants":[{"name":"Nova Example"},{"name":"Ann Lee"}],"messages":[
			{"sender_name":"Ann Lee","timestamp_ms":1730730020000,"content":"Conflicting inbox stranger","type":"Generic"}
		],"title":"Ann Lee","thread_path":"message_requests/ann_conflict_2"}`), 0600))
		require.NoError(os.WriteFile(pInboxConf1, []byte(`{"participants":[{"name":"Nova Example"},{"name":"Ann Lee"}],"messages":[
			{"sender_name":"Ann Lee","timestamp_ms":1730730030000,"content":"Shard 1","type":"Generic"}
		],"title":"Ann Lee","thread_path":"inbox/ann_conflict_2"}`), 0600))
		require.NoError(os.WriteFile(pInboxConf2, []byte(`{"participants":[{"name":"Nova Example"},{"name":"Ann Lee"}],"messages":[
			{"sender_name":"Ann Lee","timestamp_ms":1730730040000,"content":"Shard 2","type":"Generic"}
		],"title":"Ann Lee","thread_path":"inbox/other_thread"}`), 0600))

		_, err := ImportInstagram(t.Context(), st, InstagramImportOptions{RootDir: root, Account: "orbit.example", SelfName: "Nova Example"})
		require.NoError(err)

		var friendSender, corruptStranger, conflictStranger int64
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT sender_id FROM messages WHERE snippet = 'Friend msg'`).Scan(&friendSender))
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT sender_id FROM messages WHERE snippet = 'Corrupt inbox stranger'`).Scan(&corruptStranger))
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT sender_id FROM messages WHERE snippet = 'Conflicting inbox stranger'`).Scan(&conflictStranger))
		assert.NotEqual(friendSender, corruptStranger, "corrupt inbox file must not promote stranger into friend")
		assert.NotEqual(friendSender, conflictStranger, "conflicting inbox shards must not promote stranger into friend")
	})

	t.Run("two inbox folders claiming the same key do not promote unaccepted request", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		st := testutil.NewTestStore(t)

		root := t.TempDir()
		pFriend := filepath.Join(root, "your_instagram_activity", "messages", "inbox", "ann_friend", "message_1.json")
		pReq := filepath.Join(root, "your_instagram_activity", "messages", "message_requests", "ann_dup_1", "message_1.json")
		pInboxA := filepath.Join(root, "your_instagram_activity", "messages", "inbox", "ann_dup_a", "message_1.json")
		pInboxB := filepath.Join(root, "your_instagram_activity", "messages", "inbox", "ann_dup_b", "message_1.json")
		for _, p := range []string{pFriend, pReq, pInboxA, pInboxB} {
			require.NoError(os.MkdirAll(filepath.Dir(p), 0755))
		}
		require.NoError(os.WriteFile(pFriend, []byte(`{"participants":[{"name":"Nova Example"},{"name":"Ann Lee"}],"messages":[
			{"sender_name":"Ann Lee","timestamp_ms":1730740000000,"content":"Friend msg","type":"Generic"}
		],"title":"Ann Lee","thread_path":"inbox/ann_friend"}`), 0600))
		require.NoError(os.WriteFile(pReq, []byte(`{"participants":[{"name":"Nova Example"},{"name":"Ann Lee"}],"messages":[
			{"sender_name":"Ann Lee","timestamp_ms":1730740010000,"content":"Dup-key request stranger","type":"Generic"}
		],"title":"Ann Lee","thread_path":"message_requests/ann_dup_1"}`), 0600))
		for _, p := range []string{pInboxA, pInboxB} {
			require.NoError(os.WriteFile(p, []byte(`{"participants":[{"name":"Nova Example"},{"name":"Ann Lee"}],"messages":[
				{"sender_name":"Ann Lee","timestamp_ms":1730740020000,"content":"Conflicting inbox copy","type":"Generic"}
			],"title":"Ann Lee","thread_path":"inbox/ann_dup_1"}`), 0600))
		}

		_, err := ImportInstagram(t.Context(), st, InstagramImportOptions{RootDir: root, Account: "orbit.example", SelfName: "Nova Example"})
		require.NoError(err)

		var friendSender, strangerSender int64
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT sender_id FROM messages WHERE snippet = 'Friend msg'`).Scan(&friendSender))
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT sender_id FROM messages WHERE snippet = 'Dup-key request stranger'`).Scan(&strangerSender))
		assert.NotEqual(friendSender, strangerSender, "conflicting inbox directories must not promote stranger into friend")
	})
}

func TestImportInstagramOlderRequestReplayBeforeOwnerReplyKeepsSavedProfile(t *testing.T) {
	require, assert := require.New(t), assert.New(t)
	st := testutil.NewTestStore(t)

	// Step 1: Import an accepted inbox conversation before the owner has replied
	// (and clear metadata to match a pre-metadata archive).
	inboxRoot := t.TempDir()
	pInbox := filepath.Join(inboxRoot, "your_instagram_activity", "messages", "inbox", "ann_no_reply_1", "message_1.json")
	require.NoError(os.MkdirAll(filepath.Dir(pInbox), 0755))
	require.NoError(os.WriteFile(pInbox, []byte(`{"participants":[{"name":"Nova Example"},{"name":"Ann Lee"}],"messages":[
		{"sender_name":"Ann Lee","timestamp_ms":1730800000000,"content":"Accepted without owner reply","type":"Generic"}
	],"title":"Ann Lee","thread_path":"inbox/ann_no_reply_1"}`), 0600))
	opts := InstagramImportOptions{RootDir: inboxRoot, Account: "orbit.example", SelfName: "Nova Example"}
	_, err := ImportInstagram(t.Context(), st, opts)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `UPDATE conversations SET metadata = NULL`)
	require.NoError(err)

	var savedSender int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT sender_id FROM messages WHERE snippet = 'Accepted without owner reply'`).Scan(&savedSender))

	// Step 2: Replay an older message_requests export for the same thread.
	reqRoot := t.TempDir()
	pReq := filepath.Join(reqRoot, "your_instagram_activity", "messages", "message_requests", "ann_no_reply_1", "message_1.json")
	require.NoError(os.MkdirAll(filepath.Dir(pReq), 0755))
	require.NoError(os.WriteFile(pReq, []byte(`{"participants":[{"name":"Nova Example"},{"name":"Ann Lee"}],"messages":[
		{"sender_name":"Ann Lee","timestamp_ms":1730800000000,"content":"Accepted without owner reply","type":"Generic"}
	],"title":"Ann Lee","thread_path":"message_requests/ann_no_reply_1"}`), 0600))
	_, err = ImportInstagram(t.Context(), st, InstagramImportOptions{RootDir: reqRoot, Account: "orbit.example", SelfName: "Nova Example"})
	require.NoError(err)

	var afterSender int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT sender_id FROM messages WHERE snippet = 'Accepted without owner reply'`).Scan(&afterSender))
	assert.Equal(savedSender, afterSender, "replaying an older message request before the owner replied must keep the saved inbox profile")
}

func TestImportInstagramOwnerProfileRenameAndSavedIdentitySurvival(t *testing.T) {
	t.Run("owner profile rename keeps every confirmed owner identity in both import orders", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			newFirst bool
		}{
			{name: "old then new then old", newFirst: false},
			{name: "new then old then new", newFirst: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				require, assert := require.New(t), assert.New(t)
				st := testutil.NewTestStore(t)

				oldExport := t.TempDir()
				pOld := filepath.Join(oldExport, "your_instagram_activity", "messages", "inbox", "friend_1", "message_1.json")
				require.NoError(os.MkdirAll(filepath.Dir(pOld), 0755))
				require.NoError(os.WriteFile(pOld, []byte(`{"participants":[{"name":"Nova Old"},{"name":"Friend Example"}],"messages":[
					{"sender_name":"Nova Old","timestamp_ms":1730900000000,"content":"Owner before rename","type":"Generic"},
					{"sender_name":"Friend Example","timestamp_ms":1730900060000,"content":"Friend before rename","type":"Generic"}
				],"title":"Friend Example","thread_path":"inbox/friend_1"}`), 0600))

				newExport := t.TempDir()
				pNew := filepath.Join(newExport, "your_instagram_activity", "messages", "inbox", "friend_1", "message_1.json")
				require.NoError(os.MkdirAll(filepath.Dir(pNew), 0755))
				require.NoError(os.WriteFile(pNew, []byte(`{"participants":[{"name":"Nova New"},{"name":"Friend Example"}],"messages":[
					{"sender_name":"Nova New","timestamp_ms":1730900120000,"content":"Owner after rename","type":"Generic"},
					{"sender_name":"Friend Example","timestamp_ms":1730900180000,"content":"Friend after rename","type":"Generic"}
				],"title":"Friend Example","thread_path":"inbox/friend_1"}`), 0600))

				type step struct {
					root     string
					selfName string
				}
				steps := []step{
					{root: oldExport, selfName: "Nova Old"},
					{root: newExport, selfName: "Nova New"},
					{root: oldExport, selfName: "Nova Old"},
				}
				if tc.newFirst {
					steps = []step{
						{root: newExport, selfName: "Nova New"},
						{root: oldExport, selfName: "Nova Old"},
						{root: newExport, selfName: "Nova New"},
					}
				}

				var sourceID int64
				for _, s := range steps {
					sum, err := ImportInstagram(t.Context(), st, InstagramImportOptions{RootDir: s.root, Account: "orbit.example", SelfName: s.selfName})
					require.NoError(err)
					sourceID = sum.SourceID
				}

				oldEmail := instagramAddress("orbit.example", "", "Nova Old").Email
				newEmail := instagramAddress("orbit.example", "", "Nova New").Email
				ids, err := st.ListAccountIdentitiesContext(t.Context(), sourceID)
				require.NoError(err)
				var addrs []string
				for _, id := range ids {
					addrs = append(addrs, id.Address)
				}
				assert.ElementsMatch([]string{oldEmail, newEmail}, addrs)

				// Both pre-rename and post-rename received messages must remain
				// direct contact (inbound) and both sent messages outbound.
				assert.Equal(activityrecord.DirectionOutbound, testutil.MessageDirection(t, st, "Owner before rename"))
				assert.Equal(activityrecord.DirectionInbound, testutil.MessageDirection(t, st, "Friend before rename"))
				assert.Equal(activityrecord.DirectionOutbound, testutil.MessageDirection(t, st, "Owner after rename"))
				assert.Equal(activityrecord.DirectionInbound, testutil.MessageDirection(t, st, "Friend after rename"))

				// A new message sent under the earlier confirmed owner name during
				// a later-name import must still be accepted as from the owner.
				extraExport := t.TempDir()
				pExtra := filepath.Join(extraExport, "your_instagram_activity", "messages", "inbox", "friend_2", "message_1.json")
				require.NoError(os.MkdirAll(filepath.Dir(pExtra), 0755))
				require.NoError(os.WriteFile(pExtra, []byte(`{"participants":[{"name":"Nova Old"},{"name":"Friend Two"}],"messages":[
					{"sender_name":"Nova Old","timestamp_ms":1730900240000,"content":"Old owner name in new export","type":"Generic"}
				],"title":"Friend Two","thread_path":"inbox/friend_2"}`), 0600))
				_, err = ImportInstagram(t.Context(), st, InstagramImportOptions{RootDir: extraExport, Account: "orbit.example", SelfName: "Nova New"})
				require.NoError(err)
				var extraFromMe bool
				require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT is_from_me FROM messages WHERE snippet = 'Old owner name in new export'`).Scan(&extraFromMe))
				assert.True(extraFromMe)
				assert.Equal(activityrecord.DirectionOutbound, testutil.MessageDirection(t, st, "Old owner name in new export"))
			})
		}
	})

	t.Run("incoming sender check runs before confirming first identity in both import orders", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			friendFirst bool
		}{
			{name: "friend self-name then owner self-name", friendFirst: true},
			{name: "owner self-name then friend self-name", friendFirst: false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				require, assert := require.New(t), assert.New(t)
				st := testutil.NewTestStore(t)

				exportRoot := t.TempDir()
				p := filepath.Join(exportRoot, "your_instagram_activity", "messages", "inbox", "friend_1", "message_1.json")
				require.NoError(os.MkdirAll(filepath.Dir(p), 0755))
				require.NoError(os.WriteFile(p, []byte(`{"participants":[{"name":"Nova Example"},{"name":"Friend Example"}],"messages":[
					{"sender_name":"Friend Example","timestamp_ms":1730910000000,"content":"Incoming from friend","type":"Generic"}
				],"title":"Friend Example","thread_path":"inbox/friend_1"}`), 0600))

				// Seed an archive with Friend Example already recorded as a non-owner
				// incoming sender and no saved account identity yet.
				seed, err := ImportInstagram(t.Context(), st, InstagramImportOptions{RootDir: exportRoot, Account: "orbit.example", SelfName: "Nova Example"})
				require.NoError(err)
				_, err = st.DB().ExecContext(t.Context(), st.Rebind(`DELETE FROM account_identities WHERE source_id = ?`), seed.SourceID)
				require.NoError(err)
				_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE sources SET sync_config = NULL WHERE id = ?`), seed.SourceID)
				require.NoError(err)

				ownerEmail := instagramAddress("orbit.example", "", "Nova Example").Email
				order := []string{"Nova Example", "Friend Example"}
				if tc.friendFirst {
					order = []string{"Friend Example", "Nova Example"}
				}
				for idx, selfName := range order {
					_, err = ImportInstagram(t.Context(), st, InstagramImportOptions{RootDir: exportRoot, Account: "orbit.example", SelfName: selfName})
					require.NoError(err)
					ids, err := st.ListAccountIdentitiesContext(t.Context(), seed.SourceID)
					require.NoError(err)
					if tc.friendFirst && idx == 0 {
						assert.Empty(ids, "incoming sender must not be confirmed as first owner identity")
					} else {
						require.Len(ids, 1)
						assert.Equal(ownerEmail, ids[0].Address)
					}
				}
			})
		}
	})

	t.Run("unseen self-name and manually confirmed owner identity survive later imports", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		st := testutil.NewTestStore(t)

		export1 := t.TempDir()
		p1 := filepath.Join(export1, "your_instagram_activity", "messages", "inbox", "friend_1", "message_1.json")
		require.NoError(os.MkdirAll(filepath.Dir(p1), 0755))
		require.NoError(os.WriteFile(p1, []byte(`{"participants":[{"name":"Nova Saved"},{"name":"Friend Example"}],"messages":[
			{"sender_name":"Friend Example","timestamp_ms":1730950000000,"content":"Hello saved owner","type":"Generic"}
		],"title":"Friend Example","thread_path":"inbox/friend_1"}`), 0600))
		summary, err := ImportInstagram(t.Context(), st, InstagramImportOptions{RootDir: export1, Account: "orbit.example", SelfName: "Nova Saved"})
		require.NoError(err)
		savedEmail := instagramAddress("orbit.example", "", "Nova Saved").Email

		// Passing a self-name that does not appear in the export must leave the
		// saved owner identity untouched.
		_, err = ImportInstagram(t.Context(), st, InstagramImportOptions{RootDir: export1, Account: "orbit.example", SelfName: "Unseen Typo"})
		require.NoError(err)
		ids, err := st.ListAccountIdentitiesContext(t.Context(), summary.SourceID)
		require.NoError(err)
		require.Len(ids, 1)
		assert.Equal(savedEmail, ids[0].Address)

		// A manually confirmed owner identity must survive even when another
		// display name appears in a later export.
		manualEmail := "manual-owner@example.com"
		require.NoError(st.AddAccountIdentityContext(t.Context(), summary.SourceID, manualEmail, "manual"))
		_, err = st.RemoveAccountIdentityContext(t.Context(), summary.SourceID, savedEmail)
		require.NoError(err)

		export2 := t.TempDir()
		p2 := filepath.Join(export2, "your_instagram_activity", "messages", "inbox", "friend_1", "message_1.json")
		require.NoError(os.MkdirAll(filepath.Dir(p2), 0755))
		require.NoError(os.WriteFile(p2, []byte(`{"participants":[{"name":"Nova Renamed"},{"name":"Friend Example"}],"messages":[
			{"sender_name":"Friend Example","timestamp_ms":1730950060000,"content":"Second hello","type":"Generic"}
		],"title":"Friend Example","thread_path":"inbox/friend_1"}`), 0600))
		_, err = ImportInstagram(t.Context(), st, InstagramImportOptions{RootDir: export2, Account: "orbit.example", SelfName: "Nova Renamed"})
		require.NoError(err)
		ids, err = st.ListAccountIdentitiesContext(t.Context(), summary.SourceID)
		require.NoError(err)
		require.Len(ids, 1)
		assert.Equal(manualEmail, ids[0].Address)
	})
}
