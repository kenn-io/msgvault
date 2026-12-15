package imessage

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestImportTapbacks(t *testing.T) {
	path, db := testutil.NewIMessageChatDB(t)
	_, err := db.ExecContext(t.Context(), `ALTER TABLE message ADD COLUMN associated_message_guid TEXT;
 ALTER TABLE message ADD COLUMN associated_message_type INTEGER;
 ALTER TABLE message ADD COLUMN associated_message_emoji TEXT;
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
	assert.Zero(t, summary.TapbacksDropped)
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
		t.Run(fmt.Sprintf("%d/%t", tc.code, tc.emoji != nil), func(t *testing.T) {
			kind, value, ok := tapbackValue(tc.code, tc.emoji)
			assert.Equal(t, tc.kind, kind)
			assert.Equal(t, tc.value, value)
			assert.Equal(t, tc.ok, ok)
		})
	}
}

func TestImportTapbacksPreservesOtherSenders(t *testing.T) {
	path, db := testutil.NewIMessageChatDB(t)
	_, err := db.ExecContext(t.Context(), `ALTER TABLE message ADD COLUMN associated_message_guid TEXT;
 ALTER TABLE message ADD COLUMN associated_message_type INTEGER;
 INSERT INTO handle (id) VALUES ('other@example.test');
 INSERT INTO message (guid, date, text) VALUES ('target', 700000000, 'hello');
 INSERT INTO message (guid, date, handle_id, associated_message_guid, associated_message_type) VALUES
 ('peer-love', 700000001, 1, 'target', 2000), ('other-like', 700000002, 2, 'target', 2001);
 INSERT INTO message (guid, date, text) VALUES ('cursor', 700000003, 'cursor')`)
	require.NoError(t, err)
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("apple_messages", "fixture")
	require.NoError(t, err)
	client, err := NewClient(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	first, err := client.Import(t.Context(), st, src.ID)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `INSERT INTO message (guid, date, handle_id, associated_message_guid, associated_message_type) VALUES ('peer-remove', 700000004, 1, 'target', 3000)`)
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
	summary, err := client.Import(t.Context(), st, src.ID)
	require.NoError(t, err)
	assert.Zero(t, summary.TapbacksDropped)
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
	summary, err := client.Import(t.Context(), st, src.ID)
	require.NoError(t, err)
	assert.Zero(t, summary.TapbacksDropped)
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

func TestImportTapbacksBoundedExistingTarget(t *testing.T) {
	for _, bound := range []string{"date", "limit"} {
		t.Run(bound, func(t *testing.T) {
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
			first, err := NewClient(t.Context(), path, WithLimit(1))
			require.NoError(t, err)
			t.Cleanup(func() { _ = first.Close() })
			_, err = first.Import(t.Context(), st, src.ID)
			require.NoError(t, err)
			var bounded *Client
			if bound == "date" {
				bounded, err = NewClient(t.Context(), path, WithBeforeDate(appleTimestampToTime(700000003)))
			} else {
				bounded, err = NewClient(t.Context(), path, WithLimit(2))
			}
			require.NoError(t, err)
			t.Cleanup(func() { _ = bounded.Close() })
			var targetID int64
			require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages WHERE source_message_id = '1'`).Scan(&targetID))
			require.NoError(t, st.SetMessageMetadata(targetID, sql.NullString{String: `{"unrelated":true}`, Valid: true}))
			summary, err := bounded.Import(t.Context(), st, src.ID)
			require.NoError(t, err)
			if bound == "limit" {
				assert.Equal(t, int64(3), summary.LastROWID)
			}
			metadata, err := st.GetMessageMetadataContext(t.Context(), targetID)
			require.NoError(t, err)
			var fields map[string]json.RawMessage
			require.NoError(t, json.Unmarshal([]byte(metadata.String), &fields))
			assert.JSONEq(t, `true`, string(fields["unrelated"]))
			assert.Contains(t, fields, tapbackMetadataKey)
			active, err := st.MessageReactionsBatchContext(t.Context(), []int64{targetID})
			require.NoError(t, err)
			require.Len(t, active[targetID], 1)
			assert.Equal(t, "love", active[targetID][0].Value)
			var count int
			require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM reactions`).Scan(&count))
			assert.Equal(t, 1, count)
			full, err := NewClient(t.Context(), path)
			require.NoError(t, err)
			t.Cleanup(func() { _ = full.Close() })
			_, err = full.Import(t.Context(), st, src.ID)
			require.NoError(t, err)
			_, err = bounded.Import(t.Context(), st, src.ID)
			require.NoError(t, err)
			require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM reactions`).Scan(&count))
			assert.Zero(t, count)
		})
	}
}

func TestImportTapbacksReplaySafety(t *testing.T) {
	setup := func(t *testing.T) (*Client, *store.Store, *sql.DB, int64, int64) {
		t.Helper()
		path, db := testutil.NewIMessageChatDB(t)
		_, err := db.ExecContext(t.Context(), `ALTER TABLE message ADD COLUMN associated_message_guid TEXT;
 ALTER TABLE message ADD COLUMN associated_message_type INTEGER;
 INSERT INTO message (guid,date,text) VALUES ('target',700000000,'hello');
 INSERT INTO message (guid,date,is_from_me,associated_message_guid,associated_message_type) VALUES
 ('owner-love',700000001,1,'p:0/target',2000), ('owner-like',700000002,1,'p:1/target',2001)`)
		require.NoError(t, err)
		st := testutil.NewTestStore(t)
		src, err := st.GetOrCreateSource("apple_messages", "fixture")
		require.NoError(t, err)
		client, err := NewClient(t.Context(), path)
		require.NoError(t, err)
		t.Cleanup(func() { _ = client.Close() })
		_, err = client.Import(t.Context(), st, src.ID)
		require.NoError(t, err)

		var id int64
		require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages WHERE source_message_id = '1'`).Scan(&id))
		return client, st, db, src.ID, id
	}
	t.Run("replay and mismatched removal", func(t *testing.T) {
		client, st, db, sourceID, _ := setup(t)
		var value string
		require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT reaction_value FROM reactions`).Scan(&value))
		assert.Equal(t, "like", value)
		_, err := st.DB().ExecContext(t.Context(), `CREATE TRIGGER reject_metadata BEFORE UPDATE OF metadata ON messages BEGIN SELECT RAISE(ABORT, 'unexpected metadata write'); END`)
		require.NoError(t, err)
		_, err = client.Import(t.Context(), st, sourceID)
		require.NoError(t, err)
		_, err = st.DB().ExecContext(t.Context(), `DROP TRIGGER reject_metadata;
 CREATE TRIGGER reject_reaction_insert BEFORE INSERT ON reactions BEGIN SELECT RAISE(ABORT, 'unexpected reaction write'); END;
 CREATE TRIGGER reject_reaction_update BEFORE UPDATE ON reactions BEGIN SELECT RAISE(ABORT, 'unexpected reaction write'); END;
 CREATE TRIGGER reject_reaction_delete BEFORE DELETE ON reactions BEGIN SELECT RAISE(ABORT, 'unexpected reaction write'); END`)
		require.NoError(t, err)
		_, err = db.ExecContext(t.Context(), `INSERT INTO message (guid,date,is_from_me,associated_message_guid,associated_message_type) VALUES ('mismatched-remove',700000003,1,'target',3000)`)
		require.NoError(t, err)
		_, err = client.Import(t.Context(), st, sourceID)
		require.NoError(t, err)
	})
	t.Run("evidence validation", func(t *testing.T) {
		client, st, _, sourceID, id := setup(t)
		require.NoError(t, st.SetMessageMetadata(id, sql.NullString{String: `{"imessage_tapback_events":{"version":999,"events":[],"future":true}}`, Valid: true}))
		_, err := client.Import(t.Context(), st, sourceID)
		require.ErrorContains(t, err, "unsupported tapback evidence version")
		metadata, err := st.GetMessageMetadataContext(t.Context(), id)
		require.NoError(t, err)
		assert.JSONEq(t, `{"imessage_tapback_events":{"version":999,"events":[],"future":true}}`, metadata.String)
		require.NoError(t, st.SetMessageMetadata(id, sql.NullString{String: `{"imessage_tapback_events":{"version":1,"events":[{"guid":"bad","rowid":1,"date":1,"code":2000}]}}`, Valid: true}))
		_, err = client.Import(t.Context(), st, sourceID)
		require.ErrorContains(t, err, "invalid tapback evidence event")
	})
}

func TestImportTapbacksAliasHandles(t *testing.T) {
	path, db := testutil.NewIMessageChatDB(t)
	_, err := db.ExecContext(t.Context(), `ALTER TABLE message ADD COLUMN associated_message_guid TEXT;
 ALTER TABLE message ADD COLUMN associated_message_type INTEGER;
 INSERT INTO handle (id) VALUES ('Peer@example.test');
 INSERT INTO message (guid,date,text) VALUES ('target',700000000,'hello');
 INSERT INTO message (guid,date,handle_id,associated_message_guid,associated_message_type) VALUES ('remove',700000002,1,'target',3000)`)
	require.NoError(t, err)
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("apple_messages", "fixture")
	require.NoError(t, err)
	client, err := NewClient(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	first, err := client.Import(t.Context(), st, src.ID)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `INSERT INTO message (guid,date,handle_id,associated_message_guid,associated_message_type) VALUES ('add',700000001,2,'target',2000)`)
	require.NoError(t, err)
	client.ResumeAfter(t.Context(), first.LastROWID, first.LastGUID)
	summary, err := client.Import(t.Context(), st, src.ID)
	require.NoError(t, err)
	assert.Zero(t, summary.TapbacksDropped)
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM reactions`).Scan(&count))
	assert.Zero(t, count)
}

func TestSameReactionsStoredPrecision(t *testing.T) {
	created := time.Unix(1700000000, 123456789)
	original := []store.ReactionRef{{ParticipantID: 1, Type: "tapback", Value: "love", CreatedAt: created}}
	stored := []store.ReactionRef{{ParticipantID: 1, Type: "tapback", Value: "love", CreatedAt: created.Truncate(time.Microsecond)}}
	assert.True(t, sameReactions(stored, original, true))
	assert.False(t, sameReactions(stored, original, false))
}

func TestImportTapbacksOwnerReattribution(t *testing.T) {
	path, db := testutil.NewIMessageChatDB(t)
	_, err := db.ExecContext(t.Context(), `ALTER TABLE message ADD COLUMN associated_message_guid TEXT;
 ALTER TABLE message ADD COLUMN associated_message_type INTEGER;
 INSERT INTO message (guid,date,text) VALUES ('target',700000000,'hello');
 INSERT INTO message (guid,date,is_from_me,associated_message_guid,associated_message_type) VALUES ('owner-add',700000001,1,'target',2000);
 INSERT INTO message (guid,date,handle_id,associated_message_guid,associated_message_type) VALUES ('peer-add',700000002,1,'target',2001)`)
	require.NoError(t, err)
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("apple_messages", "fixture")
	require.NoError(t, err)
	first, err := NewClient(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = first.Close() })
	_, err = first.Import(t.Context(), st, src.ID)
	require.NoError(t, err)
	second, err := NewClient(t.Context(), path, WithOwnerHandle("owner@example.test"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = second.Close() })
	_, err = second.Import(t.Context(), st, src.ID)
	require.NoError(t, err)
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT count(*) FROM reactions`).Scan(&count))
	assert.Equal(t, 2, count)
	_, err = db.ExecContext(t.Context(), `INSERT INTO message (guid,date,is_from_me,associated_message_guid,associated_message_type) VALUES ('owner-remove',700000003,1,'target',3000)`)
	require.NoError(t, err)
	_, err = second.Import(t.Context(), st, src.ID)
	require.NoError(t, err)
	var value string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT count(*), min(reaction_value) FROM reactions`).Scan(&count, &value))
	assert.Equal(t, 1, count)
	assert.Equal(t, "like", value)
}

func TestImportTapbacksExplicitOwnerChanges(t *testing.T) {
	path, db := testutil.NewIMessageChatDB(t)
	_, err := db.ExecContext(t.Context(), `ALTER TABLE message ADD COLUMN associated_message_guid TEXT;
 ALTER TABLE message ADD COLUMN associated_message_type INTEGER;
 INSERT INTO message (guid,date,text) VALUES ('target',700000000,'hello');
 INSERT INTO message (guid,date,is_from_me,associated_message_guid,associated_message_type) VALUES ('owner-add',700000001,1,'target',2000);
 INSERT INTO message (guid,date,handle_id,associated_message_guid,associated_message_type) VALUES ('peer-add',700000001,1,'target',2000)`)
	require.NoError(t, err)
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("apple_messages", "fixture")
	require.NoError(t, err)
	importAs := func(handle string) {
		t.Helper()
		client, err := NewClient(t.Context(), path, WithOwnerHandle(handle))
		require.NoError(t, err)
		defer func() { _ = client.Close() }()
		_, err = client.Import(t.Context(), st, src.ID)
		require.NoError(t, err)
	}
	importAs("a@example.test")
	importAs("b@example.test")
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT count(*) FROM reactions`).Scan(&count))
	assert.Equal(t, 2, count)
	importAs("")
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT count(*) FROM reactions`).Scan(&count))
	assert.Equal(t, 2, count)
	importAs("b@example.test")
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT count(*) FROM reactions`).Scan(&count))
	assert.Equal(t, 2, count)
	var owner string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT p.email_address FROM reactions r JOIN participants p ON p.id = r.participant_id WHERE p.email_address = 'b@example.test'`).Scan(&owner))
	assert.Equal(t, "b@example.test", owner)
	_, err = db.ExecContext(t.Context(), `INSERT INTO message (guid,date,is_from_me,associated_message_guid,associated_message_type) VALUES ('owner-remove',700000002,1,'target',3000)`)
	require.NoError(t, err)
	importAs("b@example.test")
	importAs("")
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT count(*) FROM reactions`).Scan(&count))
	assert.Equal(t, 1, count)
	var peer string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT p.email_address FROM reactions r JOIN participants p ON p.id = r.participant_id`).Scan(&peer))
	assert.Equal(t, "peer@example.test", peer)
}

func TestImportTapbacksFilteredMergedHandles(t *testing.T) {
	path, db := testutil.NewIMessageChatDB(t)
	_, err := db.ExecContext(t.Context(), `ALTER TABLE message ADD COLUMN associated_message_guid TEXT;
 ALTER TABLE message ADD COLUMN associated_message_type INTEGER;
 INSERT INTO handle (id) VALUES ('+12025550123');
 INSERT INTO message (guid,date,text) VALUES ('target',700000000,'hello');
 INSERT INTO message (guid,date,handle_id,associated_message_guid,associated_message_type) VALUES ('add',700000001,1,'target',2000), ('remove',700000002,2,'target',3000)`)
	require.NoError(t, err)
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("apple_messages", "fixture")
	require.NoError(t, err)
	full, err := NewClient(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = full.Close() })
	// Resolve both handles, then merge as the archive's participant curation does.
	summary := &ImportSummary{}
	emailID, err := full.resolveParticipant(t.Context(), st, "peer@example.test", map[string]int64{}, map[string]int64{}, summary)
	require.NoError(t, err)
	phoneID, err := full.resolveParticipant(t.Context(), st, "+12025550123", map[string]int64{}, map[string]int64{}, summary)
	require.NoError(t, err)
	require.NoError(t, st.MergeParticipants(phoneID, emailID))
	_, err = full.Import(t.Context(), st, src.ID)
	require.NoError(t, err)
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT count(*) FROM reactions`).Scan(&count))
	require.Zero(t, count)
	filtered, err := NewClient(t.Context(), path, WithBeforeDate(appleTimestampToTime(700000002)))
	require.NoError(t, err)
	t.Cleanup(func() { _ = filtered.Close() })
	_, err = filtered.Import(t.Context(), st, src.ID)
	require.NoError(t, err)
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT count(*) FROM reactions`).Scan(&count))
	assert.Zero(t, count)
}
