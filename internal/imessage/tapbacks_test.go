package imessage

import (
	"database/sql"
	"encoding/json/v2"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestTapbackMapping(t *testing.T) {
	for _, tc := range []struct {
		code        int64
		emoji       string
		kind, value string
	}{
		{2000, "", "tapback", "love"}, {2001, "", "tapback", "like"},
		{2002, "", "tapback", "dislike"}, {2003, "", "tapback", "laugh"},
		{2004, "", "tapback", "emphasis"}, {2005, "", "tapback", "question"},
		{2006, "🌟", "emoji", "🌟"},
		{2007, "", "sticker", "sticker"}, {3000, "", "tapback", "love"},
	} {
		t.Run(strconv.FormatInt(tc.code, 10), func(t *testing.T) {
			kind, value := tapbackValue(tc.code, tc.emoji)
			assert.Equal(t, tc.kind, kind)
			assert.Equal(t, tc.value, value)
		})
	}
}

func newTapbackFixture(t *testing.T) *evidenceFixture {
	t.Helper()
	f := newChatFixture(t)
	_, err := f.chat.ExecContext(t.Context(), `ALTER TABLE message ADD COLUMN associated_message_guid TEXT;
 ALTER TABLE message ADD COLUMN associated_message_type INTEGER;
 ALTER TABLE message ADD COLUMN associated_message_emoji TEXT;
 INSERT INTO message (guid, date, text) VALUES ('target', 700000000, 'hello')`)
	require.NoError(t, err)
	return f
}

func (f *evidenceFixture) importChat(t *testing.T, c *Client) *ImportSummary {
	t.Helper()
	summary, err := f.run(t, c)
	require.NoError(t, err)
	return summary
}

type tapbackResult struct{ email, value string }

func (f *evidenceFixture) assertTapbacks(t *testing.T, want ...tapbackResult) {
	t.Helper()
	rows, err := f.st.DB().QueryContext(t.Context(), `
		SELECT COALESCE(p.email_address, p.phone_number, ''), r.reaction_value FROM reactions r
		JOIN participants p ON p.id = r.participant_id WHERE r.removed_at IS NULL`)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var got []tapbackResult
	for rows.Next() {
		var r tapbackResult
		require.NoError(t, rows.Scan(&r.email, &r.value))
		got = append(got, r)
	}
	require.NoError(t, rows.Err())
	assert.ElementsMatch(t, want, got)
}

func TestImportTapbacks(t *testing.T) {
	const insert = `INSERT INTO message (guid, date, handle_id, associated_message_guid, associated_message_type) VALUES `
	for _, tc := range []struct {
		name, initial, resumed string
		want                   []tapbackResult
	}{
		{"across pages", "('add',700000001,1,'p:0/target',2000), ('remove',700000003,1,'p:0/target',3000)", "", nil},
		{"out of order", "('remove',700000003,1,'target',3000), ('add',700000001,1,'target',2000)", "", nil},
		{"older add after removal", "('remove',700000003,1,'p:12/target',3000)", "('add',700000001,2,'bp:target',2000)", nil},
		{"other sender stays", "('add',700000001,1,'target',2000), ('other',700000002,3,'target',2001)",
			"('remove',700000003,1,'target',3000)", []tapbackResult{{"other@example.test", "like"}}},
		{"mismatched removal", "('love',700000001,1,'p:0/target',2000), ('like',700000002,1,'p:1/target',2001)",
			"('remove',700000003,1,'target',3000)", []tapbackResult{{"peer@example.test", "like"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTapbackFixture(t)
			_, err := f.chat.ExecContext(t.Context(), `INSERT INTO handle (id) VALUES ('Peer@example.test'), ('other@example.test');`+insert+tc.initial)
			require.NoError(t, err)
			c := f.client(t)
			c.pageSize = 1
			assert.Equal(t, int64(1), c.CountFilteredMessages(t.Context()))
			first := f.importChat(t, c)
			assert.Equal(t, 1, first.MessagesImported)
			assert.Zero(t, first.TapbacksDropped)
			if tc.resumed != "" {
				_, err = f.chat.ExecContext(t.Context(), insert+tc.resumed)
				require.NoError(t, err)
				c.ResumeAfter(t.Context(), first.LastROWID, first.LastGUID)
				next := f.importChat(t, c)
				assert.Zero(t, next.MessagesImported)
				assert.Zero(t, next.TapbacksDropped)
			}
			var messages int
			require.NoError(t, f.st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&messages))
			assert.Equal(t, 1, messages)
			f.assertTapbacks(t, tc.want...)
		})
	}
}

func TestImportTapbacksResumedEmojiAndOrdering(t *testing.T) {
	f := newTapbackFixture(t)
	_, err := f.chat.ExecContext(t.Context(), `INSERT INTO message (guid, date, text) VALUES ('other', 700000001, 'second')`)
	require.NoError(t, err)
	c := f.client(t)
	first := f.importChat(t, c)
	_, err = f.chat.ExecContext(t.Context(), `INSERT INTO message (guid, date, associated_message_guid, associated_message_type, associated_message_emoji)
 VALUES ('emoji', 700000005, 'target', 2006, '🌟'), ('love', 700000003, 'other', 2000, NULL)`)
	require.NoError(t, err)
	c.ResumeAfter(t.Context(), first.LastROWID, first.LastGUID)
	next := f.importChat(t, c)
	f.assertTapbacks(t, tapbackResult{"peer@example.test", "🌟"}, tapbackResult{"peer@example.test", "love"})
	_, err = f.chat.ExecContext(t.Context(), `INSERT INTO message (guid, date, associated_message_guid, associated_message_type)
 VALUES ('old-remove', 700000002, 'target', 3006), ('remove', 700000004, 'other', 3000)`)
	require.NoError(t, err)
	c.ResumeAfter(t.Context(), next.LastROWID, next.LastGUID)
	f.importChat(t, c)
	f.assertTapbacks(t, tapbackResult{"peer@example.test", "🌟"})
	var created time.Time
	require.NoError(t, f.st.DB().QueryRowContext(t.Context(), `
		SELECT r.created_at FROM reactions r JOIN messages m ON m.id = r.message_id
		WHERE m.source_message_id = '1' AND r.reaction_type = 'emoji'`).Scan(&created))
	assert.True(t, appleTimestampToTime(700000005).Equal(created))
}

func TestImportTapbacksDropped(t *testing.T) {
	for _, tc := range []struct {
		name, events      string
		opts              []ClientOption
		messages, dropped int
	}{
		{"missing targets", "('filtered',700000002,1,'target',2000), ('absent',700000003,1,'absent',2000)",
			[]ClientOption{WithAfterDate(appleTimestampToTime(700000001))}, 0, 2},
		{"malformed", "('missing-target',700000001,1,NULL,2000), ('missing-emoji',700000002,1,'target',2006), ('missing-sender',700000003,NULL,'target',2000)",
			nil, 1, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTapbackFixture(t)
			_, err := f.chat.ExecContext(t.Context(), `INSERT INTO message (guid,date,handle_id,associated_message_guid,associated_message_type) VALUES `+tc.events)
			require.NoError(t, err)
			summary := f.importChat(t, f.client(t, tc.opts...))
			assert.Equal(t, tc.messages, summary.MessagesImported)
			assert.Equal(t, tc.dropped, summary.TapbacksDropped)
			assert.Zero(t, summary.Errors())
			assert.Equal(t, int64(1+tc.dropped), summary.LastROWID)
			f.assertTapbacks(t)
		})
	}
}

func TestImportTapbacksBoundedExistingTarget(t *testing.T) {
	for _, tc := range []struct {
		name  string
		bound ClientOption
	}{
		{"date", WithBeforeDate(appleTimestampToTime(700000003))},
		{"message limit", WithLimit(2)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTapbackFixture(t)
			_, err := f.chat.ExecContext(t.Context(), `INSERT INTO message (guid,date,associated_message_guid,associated_message_type) VALUES
 ('add',700000001,'target',2000), ('other',700000002,NULL,0), ('remove',700000003,'target',3000)`)
			require.NoError(t, err)
			f.importChat(t, f.client(t, WithLimit(1)))
			var id int64
			require.NoError(t, f.st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages WHERE source_message_id = '1'`).Scan(&id))
			require.NoError(t, f.st.SetMessageMetadata(id, sql.NullString{String: `{"unrelated":true}`, Valid: true}))
			bounded := f.client(t, tc.bound)
			summary := f.importChat(t, bounded)
			assert.Equal(t, int64(3), summary.LastROWID)
			f.assertTapbacks(t, tapbackResult{"peer@example.test", "love"})
			metadata, err := f.st.GetMessageMetadataContext(t.Context(), id)
			require.NoError(t, err)
			var fields struct {
				Unrelated bool `json:"unrelated"`
			}
			require.NoError(t, json.Unmarshal([]byte(metadata.String), &fields))
			assert.True(t, fields.Unrelated)

			f.importChat(t, f.client(t))
			f.importChat(t, bounded)
			f.assertTapbacks(t)
		})
	}
}

func TestImportTapbacksReplaySafety(t *testing.T) {
	f := newTapbackFixture(t)
	_, err := f.chat.ExecContext(t.Context(), `INSERT INTO message (guid,date,associated_message_guid,associated_message_type) VALUES ('add',700000001,'target',2000)`)
	require.NoError(t, err)
	c := f.client(t)
	f.importChat(t, c)
	var id int64
	require.NoError(t, f.st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages`).Scan(&id))
	if !f.st.IsPostgreSQL() {
		_, err = f.st.DB().ExecContext(t.Context(), `CREATE TRIGGER reject_metadata BEFORE UPDATE OF metadata ON messages BEGIN SELECT RAISE(ABORT, 'unexpected metadata write'); END`)
		require.NoError(t, err)
		f.importChat(t, c)
		_, err = f.st.DB().ExecContext(t.Context(), `DROP TRIGGER reject_metadata`)
		require.NoError(t, err)
	}

	const future = `{"imessage_tapback_events":{"version":999,"events":[],"future":true}}`
	require.NoError(t, f.st.SetMessageMetadata(id, sql.NullString{String: future, Valid: true}))
	_, err = f.run(t, c)
	require.ErrorContains(t, err, "unsupported tapback evidence version")
	metadata, err := f.st.GetMessageMetadataContext(t.Context(), id)
	require.NoError(t, err)
	assert.JSONEq(t, future, metadata.String)
}

func TestImportTapbacksExplicitOwnerChanges(t *testing.T) {
	f := newTapbackFixture(t)
	// Both senders react at the same instant, including precision PostgreSQL drops.
	_, err := f.chat.ExecContext(t.Context(), `INSERT INTO message (guid,date,is_from_me,associated_message_guid,associated_message_type) VALUES
 ('owner-add',700000001123456789,1,'target',2000), ('peer-add',700000001123456789,0,'target',2000)`)
	require.NoError(t, err)
	peer := tapbackResult{"peer@example.test", "love"}
	for _, owner := range []string{"a@example.test", "b@example.test", "", "b@example.test"} {
		f.importChat(t, f.client(t, WithOwnerHandle(owner)))
		if owner == "" {
			// Without --me the confirmed first handle stays the owner.
			owner = "a@example.test"
		}
		f.assertTapbacks(t, peer, tapbackResult{owner, "love"})
	}
	_, err = f.chat.ExecContext(t.Context(), `INSERT INTO message (guid,date,is_from_me,associated_message_guid,associated_message_type) VALUES ('owner-remove',700000002,1,'target',3000)`)
	require.NoError(t, err)
	f.importChat(t, f.client(t, WithOwnerHandle("b@example.test")))
	f.importChat(t, f.client(t))
	f.assertTapbacks(t, peer)
}

func TestImportTapbacksFilteredMergedHandles(t *testing.T) {
	f := newTapbackFixture(t)
	_, err := f.chat.ExecContext(t.Context(), `INSERT INTO handle (id) VALUES ('+12025550123');
 INSERT INTO message (guid,date,handle_id,associated_message_guid,associated_message_type) VALUES
 ('add',700000001,1,'target',2000), ('remove',700000002,2,'target',3000)`)
	require.NoError(t, err)
	emailID, err := f.st.EnsureParticipant("peer@example.test", "", "example.test")
	require.NoError(t, err)
	phoneID, err := f.st.EnsureParticipantByPhone(t.Context(), "+12025550123", "", "imessage")
	require.NoError(t, err)
	require.NoError(t, f.st.MergeParticipants(phoneID, emailID))
	f.importChat(t, f.client(t))
	f.importChat(t, f.client(t, WithBeforeDate(appleTimestampToTime(700000002))))
	f.assertTapbacks(t)
}

func TestImportTapbacksRemovalAfterEmailMerge(t *testing.T) {
	for _, addHandle := range []int{1, 2} {
		t.Run("add-handle-"+strconv.Itoa(addHandle), func(t *testing.T) {
			f := newTapbackFixture(t)
			_, err := f.chat.ExecContext(t.Context(), `INSERT INTO handle (id) VALUES ('alias@example.test');
 INSERT INTO message (guid,date,handle_id,associated_message_guid,associated_message_type) VALUES ('add',700000001,?,'target',2000)`, addHandle)
			require.NoError(t, err)
			c := f.client(t)
			first := f.importChat(t, c)
			primary, err := f.st.EnsureParticipant("peer@example.test", "", "example.test")
			require.NoError(t, err)
			alias, err := f.st.EnsureParticipant("alias@example.test", "", "example.test")
			require.NoError(t, err)
			require.NoError(t, f.st.MergeParticipants(alias, primary))
			_, err = f.chat.ExecContext(t.Context(), `INSERT INTO message (guid,date,handle_id,associated_message_guid,associated_message_type) VALUES ('remove',700000002,2,'target',3000)`)
			require.NoError(t, err)
			c.ResumeAfter(t.Context(), first.LastROWID, first.LastGUID)
			f.importChat(t, c)
			f.assertTapbacks(t)
		})
	}
}

func TestImportTapbacksMergedDefaultOwner(t *testing.T) {
	f := newTapbackFixture(t)
	_, err := f.chat.ExecContext(t.Context(), `INSERT INTO message (guid,date,is_from_me,associated_message_guid,associated_message_type)
		VALUES ('add',700000001,1,'target',2000)`)
	require.NoError(t, err)
	c := f.client(t)
	f.importChat(t, c)
	me, err := f.st.EmailParticipantContext(t.Context(), "me@imessage.local")
	require.NoError(t, err)
	owner, err := f.st.EnsureParticipantContext(t.Context(), "owner@example.test", "Owner", "example.test")
	require.NoError(t, err)
	require.NoError(t, f.st.MergeParticipants(me, owner))
	first := f.importChat(t, c)
	f.assertTapbacks(t, tapbackResult{"owner@example.test", "love"})

	_, err = f.chat.ExecContext(t.Context(), `INSERT INTO message (guid,date,is_from_me,associated_message_guid,associated_message_type)
		VALUES ('remove',700000002,1,'target',3000)`)
	require.NoError(t, err)
	c.ResumeAfter(t.Context(), first.LastROWID, first.LastGUID)
	f.importChat(t, c)
	f.assertTapbacks(t)
}

func TestImportTapbacksPreservesHandleCountry(t *testing.T) {
	t.Run("national add cleared by international removal", func(t *testing.T) {
		f := newTapbackFixture(t)
		_, err := f.chat.ExecContext(t.Context(), `
			ALTER TABLE handle ADD COLUMN country TEXT;
			INSERT INTO handle (ROWID, id, country) VALUES
				(2, '07700900123', 'gb'),
				(3, '+447700900123', 'gb');
			INSERT INTO message (guid,date,handle_id,associated_message_guid,associated_message_type) VALUES
				('add-national',700000001,2,'target',2000),
				('remove-e164',700000002,3,'target',3000);
		`)
		require.NoError(t, err)
		f.importChat(t, f.client(t))
		f.assertTapbacks(t)
	})

	t.Run("national reaction resolves to E.164 participant", func(t *testing.T) {
		f := newTapbackFixture(t)
		_, err := f.chat.ExecContext(t.Context(), `
			ALTER TABLE handle ADD COLUMN country TEXT;
			INSERT INTO handle (ROWID, id, country) VALUES (2, '07700900123', 'gb');
			INSERT INTO message (guid,date,handle_id,associated_message_guid,associated_message_type) VALUES
				('add-national',700000001,2,'target',2000);
		`)
		require.NoError(t, err)
		f.importChat(t, f.client(t))
		f.assertTapbacks(t, tapbackResult{"+447700900123", "love"})
	})
}
