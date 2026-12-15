package imessage

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestImportTapbacks(t *testing.T) {
	path, db := testutil.NewIMessageChatDB(t)
	_, err := db.ExecContext(t.Context(), `ALTER TABLE message ADD COLUMN associated_message_guid TEXT;
 ALTER TABLE message ADD COLUMN associated_message_type INTEGER;
 ALTER TABLE message ADD COLUMN associated_message_emoji TEXT;
 INSERT INTO handle (id) VALUES ('peer@example.test');
 INSERT INTO message (guid, date, text, handle_id) VALUES ('target', 700000000, 'hello', 1);
 INSERT INTO message (guid, date, handle_id, associated_message_guid, associated_message_type) VALUES
 ('add', 700000001, 1, 'p:0/target', 2000), ('remove', 700000002, 1, 'p:0/target', 3000)`)
	require.NoError(t, err)
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("apple_messages", "fixture")
	require.NoError(t, err)
	client, err := NewClient(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	assert.Equal(t, int64(1), client.CountFilteredMessages(t.Context()))
	summary, err := client.Import(t.Context(), st, src.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, summary.MessagesImported)
	var messages, reactions int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&messages))
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM reactions`).Scan(&reactions))
	assert.Equal(t, 1, messages)
	assert.Zero(t, reactions)
}

func TestImportTapbacksResumeAndOrdering(t *testing.T) {
	path, db := testutil.NewIMessageChatDB(t)
	_, err := db.ExecContext(t.Context(), `ALTER TABLE message ADD COLUMN associated_message_guid TEXT;
 ALTER TABLE message ADD COLUMN associated_message_type INTEGER;
 ALTER TABLE message ADD COLUMN associated_message_emoji TEXT;
 INSERT INTO message (guid, date, text) VALUES ('target', 700000000, 'hello')`)
	require.NoError(t, err)
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("apple_messages", "fixture")
	require.NoError(t, err)
	client, err := NewClient(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	client.pageSize = 1
	first, err := client.Import(t.Context(), st, src.ID)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `INSERT INTO message (guid, date, associated_message_guid, associated_message_type, associated_message_emoji) VALUES
 ('remove', 700000003, 'bp:target', 3000, NULL),
 ('old-add', 700000001, 'p:0/target', 2000, NULL),
 ('emoji-missing', 700000004, 'target', 2006, NULL),
 ('emoji', 700000005, 'target', 2006, '🌟')`)
	require.NoError(t, err)
	client.ResumeAfter(t.Context(), first.LastROWID, first.LastGUID)
	summary, err := client.Import(t.Context(), st, src.ID)
	require.NoError(t, err)
	assert.Zero(t, summary.MessagesImported)
	var kind, value string
	var created time.Time
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT reaction_type, reaction_value, created_at FROM reactions`).Scan(&kind, &value, &created))
	assert.Equal(t, "emoji", kind)
	assert.Equal(t, "🌟", value)
	assert.True(t, appleTimestampToTime(700000005).Equal(created))
	_, err = db.ExecContext(t.Context(), `INSERT INTO message (guid, date, associated_message_guid, associated_message_type) VALUES ('old-remove', 700000002, 'target', 3006)`)
	require.NoError(t, err)
	client.ResumeAfter(t.Context(), summary.LastROWID, summary.LastGUID)
	_, err = client.Import(t.Context(), st, src.ID)
	require.NoError(t, err)
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM reactions`).Scan(&count))
	assert.Equal(t, 1, count)
}

func TestTapbackMapping(t *testing.T) {
	emoji := "🌟"
	for _, tc := range []struct {
		code        int64
		emoji       *string
		kind, value string
		ok          bool
	}{
		{2000, nil, "tapback", "love", true}, {2001, nil, "tapback", "like", true},
		{2002, nil, "tapback", "dislike", true}, {2003, nil, "tapback", "laugh", true},
		{2004, nil, "tapback", "emphasis", true}, {2005, nil, "tapback", "question", true},
		{2006, &emoji, "emoji", "🌟", true}, {2006, nil, "emoji", "", false},
		{2007, nil, "sticker", "sticker", true}, {3000, nil, "tapback", "love", true},
	} {
		kind, value, ok := tapbackValue(tc.code, tc.emoji)
		assert.Equal(t, tc.kind, kind)
		assert.Equal(t, tc.value, value)
		assert.Equal(t, tc.ok, ok)
	}
}

func TestImportTapbacksPreservesOtherSenders(t *testing.T) {
	path, db := testutil.NewIMessageChatDB(t)
	_, err := db.ExecContext(t.Context(), `ALTER TABLE message ADD COLUMN associated_message_guid TEXT;
 ALTER TABLE message ADD COLUMN associated_message_type INTEGER;
 INSERT INTO handle (id) VALUES ('other@example.test');
 INSERT INTO message (guid, date, text) VALUES ('target', 700000000, 'hello');
 INSERT INTO message (guid, date, handle_id, associated_message_guid, associated_message_type) VALUES
 ('peer-love', 700000001, 1, 'target', 2000), ('other-like', 700000002, 2, 'target', 2001)`)
	require.NoError(t, err)
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("apple_messages", "fixture")
	require.NoError(t, err)
	client, err := NewClient(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	first, err := client.Import(t.Context(), st, src.ID)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `INSERT INTO message (guid, date, handle_id, associated_message_guid, associated_message_type) VALUES ('peer-remove', 700000003, 1, 'target', 3000)`)
	require.NoError(t, err)
	client.ResumeAfter(t.Context(), first.LastROWID, first.LastGUID)
	_, err = client.Import(t.Context(), st, src.ID)
	require.NoError(t, err)
	var count int
	var value string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*), MIN(reaction_value) FROM reactions`).Scan(&count, &value))
	assert.Equal(t, 1, count)
	assert.Equal(t, "like", value)
}

func TestImportTapbacksRemovalBeforeOlderAddAcrossPages(t *testing.T) {
	path, db := testutil.NewIMessageChatDB(t)
	_, err := db.ExecContext(t.Context(), `ALTER TABLE message ADD COLUMN associated_message_guid TEXT;
 ALTER TABLE message ADD COLUMN associated_message_type INTEGER;
 INSERT INTO message (guid, date, text) VALUES ('target', 700000000, 'hello');
 INSERT INTO message (guid, date, associated_message_guid, associated_message_type) VALUES
 ('remove', 700000003, 'target', 3000), ('older-add', 700000001, 'target', 2000)`)
	require.NoError(t, err)
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("apple_messages", "fixture")
	require.NoError(t, err)
	client, err := NewClient(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	client.pageSize = 1
	_, err = client.Import(t.Context(), st, src.ID)
	require.NoError(t, err)
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM reactions`).Scan(&count))
	assert.Zero(t, count)
}

func TestImportTapbacksOlderAddInLaterRun(t *testing.T) {
	path, db := testutil.NewIMessageChatDB(t)
	_, err := db.ExecContext(t.Context(), `ALTER TABLE message ADD COLUMN associated_message_guid TEXT;
 ALTER TABLE message ADD COLUMN associated_message_type INTEGER;
 INSERT INTO message (guid, date, text) VALUES ('target', 700000000, 'hello');
 INSERT INTO message (guid, date, associated_message_guid, associated_message_type) VALUES ('remove', 700000003, 'p:12/target', 3000)`)
	require.NoError(t, err)
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("apple_messages", "fixture")
	require.NoError(t, err)
	client, err := NewClient(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	first, err := client.Import(t.Context(), st, src.ID)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `INSERT INTO message (guid, date, associated_message_guid, associated_message_type) VALUES ('older-add', 700000001, 'bp:target', 2000)`)
	require.NoError(t, err)
	client.ResumeAfter(t.Context(), first.LastROWID, first.LastGUID)
	_, err = client.Import(t.Context(), st, src.ID)
	require.NoError(t, err)
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM reactions`).Scan(&count))
	assert.Zero(t, count)
}

func TestImportTapbacksMissingTargets(t *testing.T) {
	path, db := testutil.NewIMessageChatDB(t)
	_, err := db.ExecContext(t.Context(), `ALTER TABLE message ADD COLUMN associated_message_guid TEXT;
 ALTER TABLE message ADD COLUMN associated_message_type INTEGER;
 INSERT INTO message (guid, date, text) VALUES ('filtered', 700000000, 'hello');
 INSERT INTO message (guid, date, associated_message_guid, associated_message_type) VALUES
 ('filtered-target', 700000002, 'filtered', 2000), ('absent-target', 700000003, 'absent', 2000)`)
	require.NoError(t, err)
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("apple_messages", "fixture")
	require.NoError(t, err)
	client, err := NewClient(t.Context(), path, WithAfterDate(appleTimestampToTime(700000001)))
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	summary, err := client.Import(t.Context(), st, src.ID)
	require.NoError(t, err)
	assert.Zero(t, summary.MessagesImported)
	assert.Equal(t, 2, summary.TapbacksDropped)
	var messages, reactions int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&messages))
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM reactions`).Scan(&reactions))
	assert.Zero(t, messages)
	assert.Zero(t, reactions)
}

func TestImportTapbacksBeforePreservesNewerReaction(t *testing.T) {
	path, db := testutil.NewIMessageChatDB(t)
	_, err := db.ExecContext(t.Context(), `ALTER TABLE message ADD COLUMN associated_message_guid TEXT;
 ALTER TABLE message ADD COLUMN associated_message_type INTEGER;
 INSERT INTO message (guid,date,text) VALUES ('target',700000000,'hello');
 INSERT INTO message (guid,date,associated_message_guid,associated_message_type) VALUES
 ('old',700000001,'target',2000),('new',700000003,'target',2001)`)
	require.NoError(t, err)
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("apple_messages", "fixture")
	require.NoError(t, err)
	client, err := NewClient(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	_, err = client.Import(t.Context(), st, src.ID)
	require.NoError(t, err)
	filtered, err := NewClient(t.Context(), path, WithBeforeDate(appleTimestampToTime(700000002)))
	require.NoError(t, err)
	t.Cleanup(func() { _ = filtered.Close() })
	_, err = filtered.Import(t.Context(), st, src.ID)
	require.NoError(t, err)
	var value string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT reaction_value FROM reactions`).Scan(&value))
	assert.Equal(t, "like", value)
}

func TestImportTapbacksMalformedDoesNotBlockCursor(t *testing.T) {
	path, db := testutil.NewIMessageChatDB(t)
	_, err := db.ExecContext(t.Context(), `ALTER TABLE message ADD COLUMN associated_message_guid TEXT;
 ALTER TABLE message ADD COLUMN associated_message_type INTEGER;
 INSERT INTO message (guid,date,text) VALUES ('target',700000000,'hello');
 INSERT INTO message (guid,date,associated_message_guid,associated_message_type) VALUES
 ('missing-target',700000001,NULL,2000),('missing-emoji',700000002,'target',2006);
 INSERT INTO message (guid,date,handle_id,associated_message_guid,associated_message_type) VALUES ('missing-sender',700000003,NULL,'target',2000)`)
	require.NoError(t, err)
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("apple_messages", "fixture")
	require.NoError(t, err)
	client, err := NewClient(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	summary, err := client.Import(t.Context(), st, src.ID)
	require.NoError(t, err)
	assert.Equal(t, 3, summary.TapbacksDropped)
	assert.Zero(t, summary.Errors())
	assert.Equal(t, int64(4), summary.LastROWID)
}

func TestImportTapbacksLimitStopsReplayAtCursor(t *testing.T) {
	path, db := testutil.NewIMessageChatDB(t)
	_, err := db.ExecContext(t.Context(), `ALTER TABLE message ADD COLUMN associated_message_guid TEXT;
 ALTER TABLE message ADD COLUMN associated_message_type INTEGER;
 INSERT INTO message (guid,date,text) VALUES ('target',700000000,'hello');
 INSERT INTO message (guid,date,associated_message_guid,associated_message_type) VALUES ('add',700000001,'target',2000);
 INSERT INTO message (guid,date,text) VALUES ('other',700000002,'other');
 INSERT INTO message (guid,date,associated_message_guid,associated_message_type) VALUES ('remove',700000003,'target',3000)`)
	require.NoError(t, err)
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("apple_messages", "fixture")
	require.NoError(t, err)
	client, err := NewClient(t.Context(), path, WithLimit(2))
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	client.db.SetMaxOpenConns(1)
	summary, err := client.Import(t.Context(), st, src.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(3), summary.LastROWID)
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM reactions`).Scan(&count))
	assert.Zero(t, count)
}

func TestImportTapbacksBeforeDoesNotRestoreRemovedReaction(t *testing.T) {
	path, db := testutil.NewIMessageChatDB(t)
	_, err := db.ExecContext(t.Context(), `ALTER TABLE message ADD COLUMN associated_message_guid TEXT;
 ALTER TABLE message ADD COLUMN associated_message_type INTEGER;
 INSERT INTO message (guid,date,text) VALUES ('target',700000000,'hello');
 INSERT INTO message (guid,date,associated_message_guid,associated_message_type) VALUES
 ('add',700000001,'target',2000),('remove',700000003,'target',3000)`)
	require.NoError(t, err)
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("apple_messages", "fixture")
	require.NoError(t, err)
	client, err := NewClient(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	_, err = client.Import(t.Context(), st, src.ID)
	require.NoError(t, err)
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM reactions`).Scan(&count))
	assert.Zero(t, count)
	filtered, err := NewClient(t.Context(), path, WithBeforeDate(appleTimestampToTime(700000002)))
	require.NoError(t, err)
	t.Cleanup(func() { _ = filtered.Close() })
	_, err = filtered.Import(t.Context(), st, src.ID)
	require.NoError(t, err)
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM reactions`).Scan(&count))
	assert.Zero(t, count)
}

func TestImportTapbacksBeforeDoesNotExposeFutureReaction(t *testing.T) {
	path, db := testutil.NewIMessageChatDB(t)
	_, err := db.ExecContext(t.Context(), `ALTER TABLE message ADD COLUMN associated_message_guid TEXT;
 ALTER TABLE message ADD COLUMN associated_message_type INTEGER;
 INSERT INTO handle (id) VALUES ('other@example.test');
 INSERT INTO message (guid,date,text) VALUES ('target',700000000,'hello');
 INSERT INTO message (guid,date,handle_id,associated_message_guid,associated_message_type) VALUES
 ('old',700000001,1,'target',2000),('other',700000001,2,'target',2001),('future',700000003,1,'target',2002)`)
	require.NoError(t, err)
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("apple_messages", "fixture")
	require.NoError(t, err)
	client, err := NewClient(t.Context(), path, WithBeforeDate(appleTimestampToTime(700000002)))
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	_, err = client.Import(t.Context(), st, src.ID)
	require.NoError(t, err)
	var count int
	var value string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*), MIN(reaction_value) FROM reactions`).Scan(&count, &value))
	assert.Equal(t, 1, count)
	assert.Equal(t, "like", value)
}

func TestImportTapbacksScale(t *testing.T) {
	for _, withTapbacks := range []bool{false, true} {
		t.Run(map[bool]string{false: "baseline", true: "tapbacks"}[withTapbacks], func(t *testing.T) {
			path, db := testutil.NewIMessageChatDB(t)
			_, err := db.ExecContext(t.Context(), `ALTER TABLE message ADD COLUMN associated_message_guid TEXT;
 ALTER TABLE message ADD COLUMN associated_message_type INTEGER;
 WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<100)
 INSERT INTO message (guid,date,text) SELECT 'target-'||i,700000000,'hello' FROM n`)
			require.NoError(t, err)
			st := testutil.NewTestStore(t)
			src, err := st.GetOrCreateSource("apple_messages", "fixture")
			require.NoError(t, err)
			client, err := NewClient(t.Context(), path)
			require.NoError(t, err)
			t.Cleanup(func() { _ = client.Close() })
			first, err := client.Import(t.Context(), st, src.ID)
			require.NoError(t, err)
			if withTapbacks {
				_, err = db.ExecContext(t.Context(), `WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<10000)
 INSERT INTO message (guid,date,is_from_me,associated_message_guid,associated_message_type)
 SELECT 'event-'||i,700000000+i,1,'target-'||((i-1)%100+1),2000 FROM n`)
				require.NoError(t, err)
			}
			_, err = db.ExecContext(t.Context(), `INSERT INTO message (guid,date,text) VALUES ('update',700020000,'update')`)
			require.NoError(t, err)
			client.ResumeAfter(t.Context(), first.LastROWID, first.LastGUID)
			start := time.Now()
			summary, err := client.Import(t.Context(), st, src.ID)
			elapsed := time.Since(start)
			require.NoError(t, err)
			assert.Equal(t, 1, summary.MessagesImported)
			var count int
			require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM reactions`).Scan(&count))
			if withTapbacks {
				assert.Equal(t, 100, count)
			} else {
				assert.Zero(t, count)
			}
			t.Logf("incremental import: %s; 100 targets; %d tapbacks; %d reactions", elapsed, map[bool]int{false: 0, true: 10000}[withTapbacks], count)
		})
	}
}
