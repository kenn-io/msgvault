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

func TestImportTapbacksResumedEmojiAndOrdering(t *testing.T) {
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

func TestImportTapbacksRemovalAcrossPages(t *testing.T) {
	for _, tc := range []struct{ name, ordinaryType, events string }{
		{"in order", "NULL", "('add',700000001,'p:0/target',2000),('remove',700000003,'p:0/target',3000)"},
		{"removal before older add", "0", "('remove',700000003,'target',3000),('add',700000001,'target',2000)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, db := testutil.NewIMessageChatDB(t)
			_, err := db.ExecContext(t.Context(), `ALTER TABLE message ADD COLUMN associated_message_guid TEXT;
 ALTER TABLE message ADD COLUMN associated_message_type INTEGER;
 INSERT INTO message (guid, date, text, associated_message_type) VALUES ('target',700000000,'hello',`+tc.ordinaryType+`);
 INSERT INTO message (guid, date, associated_message_guid, associated_message_type) VALUES `+tc.events)
			require.NoError(t, err)
			st := testutil.NewTestStore(t)
			src, err := st.GetOrCreateSource("apple_messages", "fixture")
			require.NoError(t, err)
			client, err := NewClient(t.Context(), path)
			require.NoError(t, err)
			t.Cleanup(func() { _ = client.Close() })
			client.pageSize = 1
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
		})
	}
}

func TestImportTapbacksOlderAddInLaterRun(t *testing.T) {
	for _, tc := range []struct {
		name, removeTarget, addTarget string
		addHandle                     int
	}{
		{"prefixed targets", "p:12/target", "bp:target", 1},
		{"alias handles", "target", "target", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, db := testutil.NewIMessageChatDB(t)
			_, err := db.ExecContext(t.Context(), `ALTER TABLE message ADD COLUMN associated_message_guid TEXT;
 ALTER TABLE message ADD COLUMN associated_message_type INTEGER;
 INSERT INTO handle (id) VALUES ('Peer@example.test');
 INSERT INTO message (guid,date,text) VALUES ('target',700000000,'hello');
 INSERT INTO message (guid,date,handle_id,associated_message_guid,associated_message_type) VALUES ('remove',700000003,1,?,3000)`, tc.removeTarget)
			require.NoError(t, err)
			st := testutil.NewTestStore(t)
			src, err := st.GetOrCreateSource("apple_messages", "fixture")
			require.NoError(t, err)
			client, err := NewClient(t.Context(), path)
			require.NoError(t, err)
			t.Cleanup(func() { _ = client.Close() })
			first, err := client.Import(t.Context(), st, src.ID)
			require.NoError(t, err)
			_, err = db.ExecContext(t.Context(), `INSERT INTO message (guid,date,handle_id,associated_message_guid,associated_message_type) VALUES ('older-add',700000001,?,?,2000)`, tc.addHandle, tc.addTarget)
			require.NoError(t, err)
			client.ResumeAfter(t.Context(), first.LastROWID, first.LastGUID)
			summary, err := client.Import(t.Context(), st, src.ID)
			require.NoError(t, err)
			assert.Zero(t, summary.TapbacksDropped)
			var count int
			require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM reactions`).Scan(&count))
			assert.Zero(t, count)
		})
	}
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
	for _, tc := range []struct{ name, bound string }{{"date bound", "date"}, {"limit excludes tapbacks", "limit"}} {
		t.Run(tc.name, func(t *testing.T) {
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
			if tc.bound == "date" {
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
			if tc.bound == "limit" {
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
		testutil.SkipIfPostgres(t, "SQLite trigger injection")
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
	})
}

func TestSameReactionsStoredPrecision(t *testing.T) {
	created := time.Unix(1700000000, 123456789)
	original := []store.ReactionRef{{ParticipantID: 1, Type: "tapback", Value: "love", CreatedAt: created}}
	stored := []store.ReactionRef{{ParticipantID: 1, Type: "tapback", Value: "love", CreatedAt: created.Truncate(time.Microsecond)}}
	assert.True(t, sameReactions(stored, original, true))
	assert.False(t, sameReactions(stored, original, false))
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
	assertParticipants := func(want ...string) {
		t.Helper()
		rows, err := st.DB().QueryContext(t.Context(), `SELECT p.email_address FROM reactions r JOIN participants p ON p.id = r.participant_id`)
		require.NoError(t, err)
		defer func() { _ = rows.Close() }()
		var got []string
		for rows.Next() {
			var email string
			require.NoError(t, rows.Scan(&email))
			got = append(got, email)
		}
		require.NoError(t, rows.Err())
		assert.ElementsMatch(t, want, got)
	}
	importAs("a@example.test")
	assertParticipants("a@example.test", "peer@example.test")
	importAs("b@example.test")
	assertParticipants("b@example.test", "peer@example.test")
	importAs("")
	assertParticipants("me@imessage.local", "peer@example.test")
	importAs("b@example.test")
	assertParticipants("b@example.test", "peer@example.test")
	_, err = db.ExecContext(t.Context(), `INSERT INTO message (guid,date,is_from_me,associated_message_guid,associated_message_type) VALUES ('owner-remove',700000002,1,'target',3000)`)
	require.NoError(t, err)
	importAs("b@example.test")
	importAs("")
	assertParticipants("peer@example.test")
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

func TestImportTapbacksRemovalAfterEmailMerge(t *testing.T) {
	for _, mode := range []string{"full", "resume"} {
		for _, addHandle := range []int{1, 2} {
			t.Run(fmt.Sprintf("%s/add-handle-%d", mode, addHandle), func(t *testing.T) {
				path, db := testutil.NewIMessageChatDB(t)
				_, err := db.ExecContext(t.Context(), `ALTER TABLE message ADD COLUMN associated_message_guid TEXT;
 ALTER TABLE message ADD COLUMN associated_message_type INTEGER;
 INSERT INTO handle (id) VALUES ('alias@example.test'), ('other@example.test');
 INSERT INTO message (guid,date,text) VALUES ('target',700000000,'hello');
 INSERT INTO message (guid,date,handle_id,associated_message_guid,associated_message_type) VALUES ('add',700000001,?,'target',2000), ('other',700000001,3,'target',2001);
 INSERT INTO message (guid,date,is_from_me,associated_message_guid,associated_message_type) VALUES ('owner',700000001,1,'target',2002)`, addHandle)
				require.NoError(t, err)
				st := testutil.NewTestStore(t)
				src, err := st.GetOrCreateSource("apple_messages", "fixture")
				require.NoError(t, err)
				client, err := NewClient(t.Context(), path)
				require.NoError(t, err)
				t.Cleanup(func() { _ = client.Close() })
				first, err := client.Import(t.Context(), st, src.ID)
				require.NoError(t, err)
				primary, err := st.EnsureParticipant("peer@example.test", "", "example.test")
				require.NoError(t, err)
				alias, err := st.EnsureParticipant("alias@example.test", "", "example.test")
				require.NoError(t, err)
				require.NoError(t, st.MergeParticipants(alias, primary))
				_, err = db.ExecContext(t.Context(), `INSERT INTO message (guid,date,handle_id,associated_message_guid,associated_message_type) VALUES ('remove',700000002,2,'target',3000)`)
				require.NoError(t, err)
				if mode == "resume" {
					client.ResumeAfter(t.Context(), first.LastROWID, first.LastGUID)
				}
				_, err = client.Import(t.Context(), st, src.ID)
				require.NoError(t, err)
				var count int
				require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT count(*) FROM reactions WHERE participant_id = ?`, primary).Scan(&count))
				assert.Zero(t, count)
				require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT count(*) FROM reactions`).Scan(&count))
				assert.Equal(t, 2, count, "owner and unrelated sender remain")
				require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT count(*) FROM participants WHERE email_address = 'alias@example.test'`).Scan(&count))
				assert.Zero(t, count, "absorbed participant must not be recreated")
				observations, err := st.ListParticipantObservationsContext(t.Context(), primary, true)
				require.NoError(t, err)
				var aliasObserved bool
				for _, observation := range observations {
					if observation.OriginalValue == "alias@example.test" && observation.SourceID != nil && *observation.SourceID == src.ID {
						aliasObserved = true
					}
				}
				assert.True(t, aliasObserved, "the imported alias retains its source observation")
			})
		}
	}
}

func TestResolveImportedParticipantAmbiguousAddress(t *testing.T) {
	for _, tc := range []struct{ name, address, kind string }{
		{"email", "shared@example.test", "email"},
		{"phone", "+12025550123", "phone"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := testutil.NewTestStore(t)
			src, err := st.GetOrCreateSource("apple_messages", "fixture")
			require.NoError(t, err)
			first, err := st.EnsureParticipant("first@example.test", "", "example.test")
			require.NoError(t, err)
			second, err := st.EnsureParticipant("second@example.test", "", "example.test")
			require.NoError(t, err)
			for i, id := range []int64{first, second} {
				kind := tc.kind
				if i == 1 {
					kind = "apple_id"
				}
				_, err = st.DB().ExecContext(t.Context(), `INSERT INTO participant_identifiers (participant_id, identifier_type, identifier_value, is_primary) VALUES (?, ?, ?, FALSE)`, id, kind, tc.address)
				require.NoError(t, err)
			}
			client := &Client{}
			phones, emails := map[string]int64{}, map[string]int64{}
			for range 2 {
				id, err := client.resolveImportedParticipant(t.Context(), st, src.ID, tc.address, phones, emails, &ImportSummary{})
				require.NoError(t, err)
				assert.Zero(t, id)
			}
			var count int
			require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT count(*) FROM participants`).Scan(&count))
			assert.Equal(t, 2, count)
		})
	}
}
