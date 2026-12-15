package store_test

import (
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestChatDuplicatesMergeBackfillAndUndo(t *testing.T) {
	st := testutil.NewTestStore(t)
	old, err := st.GetOrCreateSource("beeper", "old-synthetic")
	require.NoError(t, err)
	live, err := st.GetOrCreateSource("beeper", "live-synthetic")
	require.NoError(t, err)
	loser, oldConv := mergeFixtureMessage(t, st, old.ID, "old", "old-message", "synthetic body", 0)
	require.NoError(t, st.UpsertMessageRawWithFormat(loser, []byte(`{"id":"synthetic"}`), "beeper_json"))
	extra, _ := mergeFixtureMessage(t, st, old.ID, "old", "extra-message", "archive only", 1)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE conversations SET conversation_type='direct_chat' WHERE id=?`), oldConv)
	require.NoError(t, err)
	merged, err := st.MergeSourcesContext(t.Context(), store.MergeSourcesRequest{FromSourceID: old.ID, IntoSourceID: live.ID})
	require.NoError(t, err)
	assert.Zero(t, merged.DuplicatesHidden)
	survivor, liveConv := mergeFixtureMessage(t, st, live.ID, "new", "new-message", "synthetic body", 0)
	require.NoError(t, st.UpsertMessageRawWithFormat(survivor, []byte(`{"id":"synthetic"}`), "beeper_json"))
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE conversations SET conversation_type='direct_chat' WHERE id=?`), liveConv)
	require.NoError(t, err)
	plan, err := st.PlanChatDuplicates(t.Context(), live.ID)
	require.NoError(t, err)
	require.Len(t, plan.Pairs, 1)
	pair := plan.Pairs[0]
	assert.Equal(t, 1, pair.Matched)
	assert.Equal(t, 1, pair.ArchiveUnmatched)
	assert.Equal(t, 0, pair.LiveUnmatched)
	// An unrelated live arrival and a rename do not alter the reviewed action.
	mergeFixtureMessage(t, st, live.ID, "new", "later", "unrelated", 2)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE conversations SET title='renamed' WHERE id=?`), liveConv)
	require.NoError(t, err)
	updated, err := st.PlanChatDuplicates(t.Context(), live.ID)
	require.NoError(t, err)
	require.Len(t, updated.Pairs, 1)
	assert.Equal(t, pair.Fingerprint, updated.Pairs[0].Fingerprint)
	assert.Equal(t, 1, updated.Pairs[0].LiveUnmatched)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET snippet='latest' WHERE id=?`), loser)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET snippet='older', sent_at=? WHERE id=?`), time.Date(2025, 12, 31, 23, 59, 0, 0, time.UTC), extra)
	require.NoError(t, err)
	require.NoError(t, st.RecomputeConversationStatsForConversationContext(t.Context(), pair.ArchiveConversationID))
	// Matching timestamps changed on both copies still invalidate the token.
	for _, id := range []int64{loser, survivor} {
		_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET sent_at=? WHERE id=?`), time.Date(2026, 1, 1, 0, 3, 0, 0, time.UTC), id)
		require.NoError(t, err)
	}
	_, err = st.HideChatDuplicates(t.Context(), live.ID, "test-batch", []store.ChatPairSelection{pair.ChatPairSelection})
	require.ErrorContains(t, err, "plan changed")
	for _, id := range []int64{loser, survivor} {
		_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET sent_at=? WHERE id=?`), time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), id)
		require.NoError(t, err)
	}
	// A changed body invalidates the original review token.
	require.NoError(t, st.UpsertMessageBody(survivor, sql.NullString{String: "changed", Valid: true}, sql.NullString{}))
	_, err = st.HideChatDuplicates(t.Context(), live.ID, "test-batch", []store.ChatPairSelection{pair.ChatPairSelection})
	require.ErrorContains(t, err, "plan changed")
	require.NoError(t, st.UpsertMessageBody(survivor, sql.NullString{String: "synthetic body", Valid: true}, sql.NullString{}))
	// Duplicate selections are rejected.
	_, err = st.HideChatDuplicates(t.Context(), live.ID, "test-batch", []store.ChatPairSelection{pair.ChatPairSelection, pair.ChatPairSelection})
	require.ErrorContains(t, err, "plan changed")
	// A label added after review also invalidates the action atomically.
	var labelID int64
	err = st.DB().QueryRowContext(t.Context(), `INSERT INTO labels(name) VALUES ('synthetic') RETURNING id`).Scan(&labelID)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO message_labels(message_id,label_id) VALUES (?,?)`), loser, labelID)
	require.NoError(t, err)
	_, err = st.HideChatDuplicates(t.Context(), live.ID, "test-batch", []store.ChatPairSelection{pair.ChatPairSelection})
	require.ErrorContains(t, err, "plan changed")
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`DELETE FROM message_labels WHERE message_id=? AND label_id=?`), loser, labelID)
	require.NoError(t, err)
	var hidden int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM messages WHERE delete_batch_id=?`), "test-batch").Scan(&hidden))
	assert.Zero(t, hidden)
	n, err := st.HideChatDuplicates(t.Context(), live.ID, "test-batch", []store.ChatPairSelection{pair.ChatPairSelection})
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT message_count FROM conversations WHERE id=?`), pair.ArchiveConversationID).Scan(&count))
	assert.Equal(t, 1, count)
	var preview string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT last_message_preview FROM conversations WHERE id=?`), pair.ArchiveConversationID).Scan(&preview))
	assert.Equal(t, "older", preview)
	for _, id := range []int64{loser, survivor, extra} {
		var h bool
		require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT deleted_at IS NOT NULL FROM messages WHERE id=?`), id).Scan(&h))
		assert.Equal(t, id == loser, h)
	}
	plan, err = st.PlanChatDuplicates(t.Context(), live.ID)
	require.NoError(t, err)
	assert.Empty(t, plan.Pairs)
	n64, err := st.UndoDedup(t.Context(), "test-batch")
	require.NoError(t, err)
	assert.EqualValues(t, 1, n64)
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT message_count FROM conversations WHERE id=?`), pair.ArchiveConversationID).Scan(&count))
	assert.Equal(t, 2, count)
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT last_message_preview FROM conversations WHERE id=?`), pair.ArchiveConversationID).Scan(&preview))
	assert.Equal(t, "latest", preview)
}

func TestChatDuplicatesSafety(t *testing.T) {
	tests := []struct {
		name           string
		mutate         func(*testing.T, *store.Store, int64, int64, int64)
		want           bool
		review         bool
		skippedDeleted int
		wantUnmatched  int
	}{
		{"exact", nil, true, false, 0, 0},
		{"different subject", func(t *testing.T, s *store.Store, a, b, source int64) {
			t.Helper()
			_, e := s.DB().ExecContext(t.Context(), s.Rebind(`UPDATE messages SET subject='different' WHERE id=?`), a)
			require.NoError(t, e)
		}, false, false, 0, 0},
		{"unresolved beeper reply", func(t *testing.T, s *store.Store, a, b, source int64) {
			t.Helper()
			require.NoError(t, s.UpsertMessageRawWithFormat(a, []byte(`{"linkedMessageID":"old-parent"}`), "beeper_json"))
		}, false, true, 0, 0},
		{"unresolved discord reply", func(t *testing.T, s *store.Store, a, b, source int64) {
			t.Helper()
			for _, id := range []int64{a, b} {
				_, e := s.DB().ExecContext(t.Context(), s.Rebind(`UPDATE messages SET metadata=? WHERE id=?`), `{"referenced_message_id":"missing"}`, id)
				require.NoError(t, e)
			}
		}, false, true, 0, 0},
		{"discord everyone mention", func(t *testing.T, s *store.Store, a, b, source int64) {
			t.Helper()
			_, e := s.DB().ExecContext(t.Context(), s.Rebind(`UPDATE messages SET metadata=? WHERE id=?`), `{"mention_everyone":true}`, a)
			require.NoError(t, e)
		}, false, false, 0, 0},
		{"discord role mention", func(t *testing.T, s *store.Store, a, b, source int64) {
			t.Helper()
			_, e := s.DB().ExecContext(t.Context(), s.Rebind(`UPDATE messages SET metadata=? WHERE id=?`), `{"mentioned_role_ids":["role"]}`, a)
			require.NoError(t, e)
		}, false, false, 0, 0},
		{"discord message type", func(t *testing.T, s *store.Store, a, b, source int64) {
			t.Helper()
			_, e := s.DB().ExecContext(t.Context(), s.Rebind(`UPDATE messages SET metadata=? WHERE id=?`), `{"discord_message_type":1}`, a)
			require.NoError(t, e)
		}, false, false, 0, 0},
		{"discord message flags", func(t *testing.T, s *store.Store, a, b, source int64) {
			t.Helper()
			_, e := s.DB().ExecContext(t.Context(), s.Rebind(`UPDATE messages SET metadata=? WHERE id=?`), `{"discord_message_flags":4}`, a)
			require.NoError(t, e)
		}, false, false, 0, 0},
		{"discord channel mention", func(t *testing.T, s *store.Store, a, b, source int64) {
			t.Helper()
			_, e := s.DB().ExecContext(t.Context(), s.Rebind(`UPDATE messages SET metadata=? WHERE id=?`), `{"mentioned_channels":[{"id":"channel"}]}`, a)
			require.NoError(t, e)
		}, false, false, 0, 0},
		{"discord thread", func(t *testing.T, s *store.Store, a, b, source int64) {
			t.Helper()
			_, e := s.DB().ExecContext(t.Context(), s.Rebind(`UPDATE messages SET metadata=? WHERE id=?`), `{"thread":{"id":"thread"}}`, a)
			require.NoError(t, e)
		}, false, false, 0, 0},
		{"discord equal semantic evidence", func(t *testing.T, s *store.Store, a, b, source int64) {
			t.Helper()
			metadata := []string{
				`{"author_display_name":"name0","mention_everyone":true,"mentioned_role_ids":["role-a","role-b"],"mentioned_channels":[{"id":"channel-a","name":"name0"},{"id":"channel-b","name":"name0"}],"thread":{"id":"thread","name":"name0"},"reaction_summaries":[{"emoji":"a","count":1},{"emoji":"b","count":2}]}`,
				`{"author_display_name":"name1","mention_everyone":true,"mentioned_role_ids":["role-b","role-a"],"mentioned_channels":[{"id":"channel-b","name":"name1"},{"id":"channel-a","name":"name1"}],"thread":{"id":"thread","name":"name1"},"reaction_summaries":[{"emoji":"b","count":2},{"emoji":"a","count":1}]}`,
			}
			for i, id := range []int64{a, b} {
				_, e := s.DB().ExecContext(t.Context(), s.Rebind(`UPDATE messages SET metadata=? WHERE id=?`), metadata[i], id)
				require.NoError(t, e)
			}
		}, true, false, 0, 0},
		{"unreadable metadata", func(t *testing.T, s *store.Store, a, b, source int64) {
			t.Helper()
			_, e := s.DB().ExecContext(t.Context(), s.Rebind(`UPDATE messages SET metadata=? WHERE id=?`), `{"mention_everyone":"unknown"}`, a)
			require.NoError(t, e)
		}, false, true, 0, 0},
		{"different room mention", func(t *testing.T, s *store.Store, a, b, source int64) {
			t.Helper()
			require.NoError(t, s.UpsertMessageRawWithFormat(a, []byte(`{"mentions":["@room"]}`), "beeper_json"))
		}, false, false, 0, 0},
		{"missing reaction summary", func(t *testing.T, s *store.Store, a, b, source int64) {
			t.Helper()
			_, e := s.DB().ExecContext(t.Context(), s.Rebind(`UPDATE messages SET metadata=? WHERE id=?`), `{"reaction_summaries":[{"emoji":"thumbsup","count":12}]}`, a)
			require.NoError(t, e)
		}, false, false, 0, 0},
		{"declared missing attachment", func(t *testing.T, s *store.Store, a, b, source int64) {
			t.Helper()
			_, e := s.DB().ExecContext(t.Context(), s.Rebind(`UPDATE messages SET attachment_count=1 WHERE id=?`), a)
			require.NoError(t, e)
		}, false, true, 0, 0},
		{"beeper missing attachment", func(t *testing.T, s *store.Store, a, b, source int64) {
			t.Helper()
			require.NoError(t, s.UpsertMessageRawWithFormat(a, []byte(`{"id":"synthetic","attachments":[{}]}`), "beeper_json"))
		}, false, true, 0, 0},
		{"raw-only beeper reaction", func(t *testing.T, s *store.Store, a, b, source int64) {
			t.Helper()
			require.NoError(t, s.UpsertMessageRawWithFormat(a, []byte(`{"reactions":[{"id":"old","participantID":"@a:example.test","reactionKey":"👍","emoji":true}]}`), "beeper_json"))
		}, false, false, 0, 0},
		{"different raw beeper reactions equal counts", func(t *testing.T, s *store.Store, a, b, source int64) {
			t.Helper()
			for i, id := range []int64{a, b} {
				raw := []string{`{"reactions":[{"participantID":"@a:example.test","reactionKey":"👍","emoji":true}]}`, `{"reactions":[{"participantID":"@a:example.test","reactionKey":"🔥","emoji":true}]}`}
				require.NoError(t, s.UpsertMessageRawWithFormat(id, []byte(raw[i]), "beeper_json"))
			}
		}, false, false, 0, 0},
		{"same raw beeper reactions reordered", func(t *testing.T, s *store.Store, a, b, source int64) {
			t.Helper()
			raw := []string{`{"reactions":[{"id":"old1","participantID":"@a:example.test","reactionKey":"👍","emoji":true},{"id":"old2","participantID":"@b:example.test","reactionKey":"ok","emoji":false}]}`, `{"reactions":[{"id":"new2","participantID":"@b:example.test","reactionKey":"ok","emoji":false},{"id":"new1","participantID":"@a:example.test","reactionKey":"👍","emoji":true}]}`}
			for i, id := range []int64{a, b} {
				require.NoError(t, s.UpsertMessageRawWithFormat(id, []byte(raw[i]), "beeper_json"))
			}
		}, true, false, 0, 0},
		{"unreadable beeper details", func(t *testing.T, s *store.Store, a, b, source int64) {
			t.Helper()
			require.NoError(t, s.UpsertMessageRawWithFormat(a, []byte(`{`), "beeper_json"))
		}, false, true, 0, 0},
		{"complete beeper attachments", func(t *testing.T, s *store.Store, a, b, source int64) {
			t.Helper()
			for _, id := range []int64{a, b} {
				require.NoError(t, s.UpsertMessageRawWithFormat(id, []byte(`{"id":"synthetic","attachments":[{"id":"file"}]}`), "beeper_json"))
				_, e := s.DB().ExecContext(t.Context(), s.Rebind(`INSERT INTO attachments(message_id,storage_path,content_hash) VALUES (?, 'ab/example', 'same')`), id)
				require.NoError(t, e)
				_, e = s.DB().ExecContext(t.Context(), s.Rebind(`UPDATE messages SET attachment_count=(SELECT COUNT(*) FROM attachments WHERE attachments.message_id=messages.id) WHERE id=?`), id)
				require.NoError(t, e)
			}
		}, true, false, 0, 0},
		{"unresolved parent declaration", func(t *testing.T, s *store.Store, a, b, source int64) {
			t.Helper()
			for i, id := range []int64{a, b} {
				parent, _ := mergeFixtureMessage(t, s, source, []string{"old", "new"}[i], fmt.Sprintf("parent-%d", i), "parent body", 5)
				require.NoError(t, s.UpsertMessageRawWithFormat(parent, []byte(`{"linkedMessageID":"missing"}`), "beeper_json"))
				_, e := s.DB().ExecContext(t.Context(), s.Rebind(`UPDATE messages SET reply_to_message_id=? WHERE id=?`), parent, id)
				require.NoError(t, e)
			}
		}, false, true, 0, 1},
		{"different parent room mention", func(t *testing.T, s *store.Store, a, b, source int64) {
			t.Helper()
			for i, id := range []int64{a, b} {
				parent, _ := mergeFixtureMessage(t, s, source, []string{"old", "new"}[i], fmt.Sprintf("parent-%d", i), "parent body", 5)
				if i == 0 {
					require.NoError(t, s.UpsertMessageRawWithFormat(parent, []byte(`{"mentions":["@room"]}`), "beeper_json"))
				}
				_, e := s.DB().ExecContext(t.Context(), s.Rebind(`UPDATE messages SET reply_to_message_id=? WHERE id=?`), parent, id)
				require.NoError(t, e)
			}
		}, false, true, 0, 1},
		{"different reply parent instants", func(t *testing.T, s *store.Store, a, b, source int64) {
			t.Helper()
			for i, id := range []int64{a, b} {
				parent, _ := mergeFixtureMessage(t, s, source, []string{"old", "new"}[i], fmt.Sprintf("parent-%d", i), "parent body", 5+i)
				_, e := s.DB().ExecContext(t.Context(), s.Rebind(`UPDATE messages SET reply_to_message_id=? WHERE id=?`), parent, id)
				require.NoError(t, e)
			}
		}, false, false, 0, 1},
		{"different direction", func(t *testing.T, s *store.Store, a, b, source int64) {
			t.Helper()
			_, e := s.DB().ExecContext(t.Context(), s.Rebind(`UPDATE messages SET is_from_me=TRUE WHERE id=?`), b)
			require.NoError(t, e)
		}, false, false, 0, 0},
		{"different body", func(t *testing.T, s *store.Store, a, b, source int64) {
			t.Helper()
			require.NoError(t, s.UpsertMessageBody(b, sql.NullString{String: "different", Valid: true}, sql.NullString{}))
		}, false, false, 0, 0},
		{"third copy", func(t *testing.T, s *store.Store, a, b, source int64) {
			t.Helper()
			id, c := mergeFixtureMessage(t, s, source, "third", "third", "synthetic body", 0)
			require.NoError(t, s.UpsertMessageRawWithFormat(id, []byte(`{"id":"synthetic"}`), "beeper_json"))
			_, e := s.DB().ExecContext(t.Context(), s.Rebind(`UPDATE conversations SET conversation_type='direct_chat' WHERE id=?`), c)
			require.NoError(t, e)
		}, false, true, 0, 0},
		{"equal instant with different zone", func(t *testing.T, s *store.Store, a, b, source int64) {
			t.Helper()
			instant := time.Date(2025, 12, 31, 16, 0, 0, 0, time.FixedZone("offset", -8*60*60))
			_, e := s.DB().ExecContext(t.Context(), s.Rebind(`UPDATE messages SET sent_at=? WHERE id=?`), instant, b)
			require.NoError(t, e)
		}, true, false, 0, 0},
		{"group different senders", func(t *testing.T, s *store.Store, a, b, source int64) {
			t.Helper()
			_, e := s.DB().ExecContext(t.Context(), s.Rebind(`UPDATE conversations SET conversation_type='group_chat' WHERE id IN (SELECT conversation_id FROM messages WHERE id IN (?,?))`), a, b)
			require.NoError(t, e)
			p, e := s.EnsureParticipant("other@example.test", "Other", "example.test")
			require.NoError(t, e)
			_, e = s.DB().ExecContext(t.Context(), s.Rebind(`UPDATE messages SET sender_id=? WHERE id=?`), p, b)
			require.NoError(t, e)
		}, false, false, 0, 0},
		{"group missing sender", func(t *testing.T, s *store.Store, a, b, source int64) {
			t.Helper()
			_, e := s.DB().ExecContext(t.Context(), s.Rebind(`UPDATE conversations SET conversation_type='group_chat' WHERE id IN (SELECT conversation_id FROM messages WHERE id IN (?,?))`), a, b)
			require.NoError(t, e)
			_, e = s.DB().ExecContext(t.Context(), s.Rebind(`UPDATE messages SET sender_id=NULL WHERE id=?`), a)
			require.NoError(t, e)
		}, false, true, 0, 0},
		{"canonical chat type", func(t *testing.T, s *store.Store, a, b, source int64) {
			t.Helper()
			_, e := s.DB().ExecContext(t.Context(), s.Rebind(`UPDATE conversations SET conversation_type='chat' WHERE id IN (SELECT conversation_id FROM messages WHERE id IN (?,?))`), a, b)
			require.NoError(t, e)
		}, true, false, 0, 0},
		{"both live", func(t *testing.T, s *store.Store, a, b, source int64) {
			t.Helper()
			_, e := s.DB().ExecContext(t.Context(), s.Rebind(`DELETE FROM source_merge_archive_only_messages WHERE message_id=?`), a)
			require.NoError(t, e)
		}, false, false, 0, 0},
		{"both archive", func(t *testing.T, s *store.Store, a, b, source int64) {
			t.Helper()
			_, e := s.DB().ExecContext(t.Context(), s.Rebind(`INSERT INTO source_merge_archive_only_messages(message_id) VALUES (?)`), b)
			require.NoError(t, e)
		}, false, false, 0, 0},
		{"different attachment hash", func(t *testing.T, s *store.Store, a, b, source int64) {
			t.Helper()
			for i, id := range []int64{a, b} {
				_, e := s.DB().ExecContext(t.Context(), s.Rebind(`INSERT INTO attachments(message_id,storage_path,content_hash,filename,mime_type) VALUES (?, '', ?, 'file', 'image/png')`), id, fmt.Sprintf("hash-%d", i))
				require.NoError(t, e)
				_, e = s.DB().ExecContext(t.Context(), s.Rebind(`UPDATE messages SET attachment_count=(SELECT COUNT(*) FROM attachments WHERE attachments.message_id=messages.id) WHERE id=?`), id)
				require.NoError(t, e)
			}
		}, false, false, 0, 0},
		{"different attachment filename", func(t *testing.T, s *store.Store, a, b, source int64) {
			t.Helper()
			for i, id := range []int64{a, b} {
				_, e := s.DB().ExecContext(t.Context(), s.Rebind(`INSERT INTO attachments(message_id,storage_path,content_hash,filename,mime_type) VALUES (?, '', 'same', ?, 'image/png')`), id, fmt.Sprintf("file-%d", i))
				require.NoError(t, e)
				_, e = s.DB().ExecContext(t.Context(), s.Rebind(`UPDATE messages SET attachment_count=(SELECT COUNT(*) FROM attachments WHERE attachments.message_id=messages.id) WHERE id=?`), id)
				require.NoError(t, e)
			}
		}, false, false, 0, 0},
		{"unique reaction", func(t *testing.T, s *store.Store, a, b, source int64) {
			t.Helper()
			p, e := s.EnsureParticipant("reaction@example.test", "Example", "example.test")
			require.NoError(t, e)
			_, e = s.DB().ExecContext(t.Context(), s.Rebind(`INSERT INTO reactions(message_id,participant_id,reaction_type,reaction_value) VALUES (?,?,'emoji','heart')`), a, p)
			require.NoError(t, e)
		}, false, false, 0, 0},
		{"unique mention", func(t *testing.T, s *store.Store, a, b, source int64) {
			t.Helper()
			p, e := s.EnsureParticipant("mention@example.test", "Example", "example.test")
			require.NoError(t, e)
			_, e = s.DB().ExecContext(t.Context(), s.Rebind(`INSERT INTO message_recipients(message_id,participant_id,recipient_type) VALUES (?,?,'mention')`), a, p)
			require.NoError(t, e)
		}, false, false, 0, 0},
		{"third attachment without stored bytes", func(t *testing.T, s *store.Store, a, b, source int64) {
			t.Helper()
			third, c := mergeFixtureMessage(t, s, source, "third-media", "third-media", "synthetic body", 0)
			require.NoError(t, s.UpsertMessageRawWithFormat(third, []byte(`{"id":"synthetic"}`), "beeper_json"))
			_, e := s.DB().ExecContext(t.Context(), s.Rebind(`UPDATE conversations SET conversation_type='direct_chat' WHERE id=?`), c)
			require.NoError(t, e)
			for i, id := range []int64{a, b, third} {
				path := "ab/example"
				if i == 2 {
					path = ""
				}
				_, e = s.DB().ExecContext(t.Context(), s.Rebind(`INSERT INTO attachments(message_id,storage_path,content_hash) VALUES (?,?, 'same')`), id, path)
				require.NoError(t, e)
				_, e = s.DB().ExecContext(t.Context(), s.Rebind(`UPDATE messages SET attachment_count=(SELECT COUNT(*) FROM attachments WHERE attachments.message_id=messages.id) WHERE id=?`), id)
				require.NoError(t, e)
			}
		}, false, true, 0, 0},
		{"incoming reply", func(t *testing.T, s *store.Store, a, b, source int64) {
			t.Helper()
			reply, _ := mergeFixtureMessage(t, s, source, "reply", "reply-to-archive", "reply body", 5)
			_, e := s.DB().ExecContext(t.Context(), s.Rebind(`UPDATE messages SET reply_to_message_id=? WHERE id=?`), a, reply)
			require.NoError(t, e)
		}, false, true, 0, 0},
		{"outgoing reply missing from survivor", func(t *testing.T, s *store.Store, a, b, source int64) {
			t.Helper()
			parent, _ := mergeFixtureMessage(t, s, source, "parent", "parent", "parent body", 5)
			_, e := s.DB().ExecContext(t.Context(), s.Rebind(`UPDATE messages SET reply_to_message_id=? WHERE id=?`), parent, a)
			require.NoError(t, e)
		}, false, false, 0, 0},
		{"both copies have reply links", func(t *testing.T, s *store.Store, a, b, source int64) {
			t.Helper()
			for i, id := range []int64{a, b} {
				parent, _ := mergeFixtureMessage(t, s, source, []string{"old", "new"}[i], fmt.Sprintf("parent-%d", i), "parent body", 5)
				require.NoError(t, s.UpsertMessageRawWithFormat(id, []byte(fmt.Sprintf(`{"linkedMessageID":"parent-%d"}`, i)), "beeper_json"))
				_, e := s.DB().ExecContext(t.Context(), s.Rebind(`UPDATE messages SET reply_to_message_id=? WHERE id=?`), parent, id)
				require.NoError(t, e)
			}
		}, true, false, 0, 0},
		{"unique loop decision", func(t *testing.T, s *store.Store, a, b, source int64) {
			t.Helper()
			_, e := s.DB().ExecContext(t.Context(), s.Rebind(`INSERT INTO loop_decisions(message_id,state) VALUES (?, 'done')`), a)
			require.NoError(t, e)
		}, false, false, 0, 0},
		{"unique label", func(t *testing.T, s *store.Store, a, b, source int64) {
			t.Helper()
			var labelID int64
			e := s.DB().QueryRowContext(t.Context(), `INSERT INTO labels(name) VALUES ('synthetic') RETURNING id`).Scan(&labelID)
			require.NoError(t, e)
			_, e = s.DB().ExecContext(t.Context(), s.Rebind(`INSERT INTO message_labels(message_id,label_id) VALUES (?,?)`), a, labelID)
			require.NoError(t, e)
		}, false, false, 0, 0},
		{"shared label", func(t *testing.T, s *store.Store, a, b, source int64) {
			t.Helper()
			var labelID int64
			e := s.DB().QueryRowContext(t.Context(), `INSERT INTO labels(name) VALUES ('synthetic') RETURNING id`).Scan(&labelID)
			require.NoError(t, e)
			for _, id := range []int64{a, b} {
				_, e = s.DB().ExecContext(t.Context(), s.Rebind(`INSERT INTO message_labels(message_id,label_id) VALUES (?,?)`), id, labelID)
				require.NoError(t, e)
			}
		}, true, false, 0, 0},
		{"same loop decision", func(t *testing.T, s *store.Store, a, b, source int64) {
			t.Helper()
			for _, id := range []int64{a, b} {
				_, e := s.DB().ExecContext(t.Context(), s.Rebind(`INSERT INTO loop_decisions(message_id,state) VALUES (?, 'done')`), id)
				require.NoError(t, e)
			}
		}, true, false, 0, 0},
		{"unique stored attachment bytes", func(t *testing.T, s *store.Store, a, b, source int64) {
			t.Helper()
			for i, id := range []int64{a, b} {
				path := "ab/bytes"
				if i == 1 {
					path = ""
				}
				_, e := s.DB().ExecContext(t.Context(), s.Rebind(`INSERT INTO attachments(message_id,storage_path,content_hash) VALUES (?, ?, 'same-hash')`), id, path)
				require.NoError(t, e)
				_, e = s.DB().ExecContext(t.Context(), s.Rebind(`UPDATE messages SET attachment_count=(SELECT COUNT(*) FROM attachments WHERE attachments.message_id=messages.id) WHERE id=?`), id)
				require.NoError(t, e)
			}
		}, false, false, 0, 0},
		{"hashless attachment", func(t *testing.T, s *store.Store, a, b, source int64) {
			t.Helper()
			_, e := s.DB().ExecContext(t.Context(), s.Rebind(`INSERT INTO attachments(message_id,storage_path) VALUES (?, '')`), a)
			require.NoError(t, e)
			_, e = s.DB().ExecContext(t.Context(), s.Rebind(`UPDATE messages SET attachment_count=(SELECT COUNT(*) FROM attachments WHERE attachments.message_id=messages.id) WHERE id=?`), a)
			require.NoError(t, e)
		}, false, true, 0, 0},
		{"mime only history", func(t *testing.T, s *store.Store, a, b, source int64) {
			t.Helper()
			require.NoError(t, s.UpsertMessageRawWithFormat(a, []byte("From: a@example.test\r\n\r\nbody"), "mime"))
		}, false, false, 0, 0},
		{"deleted at source", func(t *testing.T, s *store.Store, a, b, source int64) {
			t.Helper()
			_, e := s.DB().ExecContext(t.Context(), s.Rebind(`UPDATE messages SET deleted_from_source_at=CURRENT_TIMESTAMP WHERE id=?`), a)
			require.NoError(t, e)
		}, false, false, 1, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			st := testutil.NewTestStore(t)
			src, err := st.GetOrCreateSource("beeper", "synthetic")
			require.NoError(t, err)
			loser, c1 := mergeFixtureMessage(t, st, src.ID, "old", "old", "synthetic body", 0)
			survivor, c2 := mergeFixtureMessage(t, st, src.ID, "new", "new", "synthetic body", 0)
			for _, id := range []int64{loser, survivor} {
				require.NoError(t, st.UpsertMessageRawWithFormat(id, []byte(`{"id":"synthetic"}`), "beeper_json"))
			}
			_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE conversations SET conversation_type='direct_chat' WHERE id IN (?,?)`), c1, c2)
			require.NoError(t, err)
			_, err = st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO source_merge_archive_only_messages(message_id) VALUES (?)`), loser)
			require.NoError(t, err)
			if tc.mutate != nil {
				tc.mutate(t, st, loser, survivor, src.ID)
			}
			plan, err := st.PlanChatDuplicates(t.Context(), src.ID)
			require.NoError(t, err)
			assert.Equal(t, tc.skippedDeleted, plan.SkippedDeleted)
			if tc.review {
				assert.Positive(t, plan.NeedsReview)
				require.NotEmpty(t, plan.Pairs)
				for _, p := range plan.Pairs {
					assert.Empty(t, p.Fingerprint)
				}
			}
			if tc.want {
				require.Len(t, plan.Pairs, 1)
				assert.NotEmpty(t, plan.Pairs[0].Fingerprint)
				assert.Zero(t, plan.Pairs[0].Ambiguous)
			} else {
				if tc.wantUnmatched > 0 {
					require.NotEmpty(t, plan.Pairs)
				}
				for _, p := range plan.Pairs {
					assert.Equal(t, p.Matched, p.Ambiguous)
					assert.Equal(t, tc.wantUnmatched, p.ArchiveUnmatched)
					assert.Equal(t, tc.wantUnmatched, p.LiveUnmatched)
					assert.Equal(t, 1, p.ArchiveAmbiguous)
					assert.Equal(t, 1, p.LiveAmbiguous)
				}
			}
		})
	}
}

func TestChatDuplicateAmbiguityIsPairSpecific(t *testing.T) {
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("beeper", "synthetic-pair-counts")
	require.NoError(t, err)
	liveConversations := map[string]int64{}
	for _, item := range []struct {
		room, id, body string
		minute         int
		archive        bool
	}{
		{"archive", "a1", "exact", 0, true}, {"live-b", "b1", "exact", 0, false},
		{"archive", "a2", "repeated", 1, true}, {"live-c", "c1", "repeated", 1, false}, {"live-c", "c2", "repeated", 1, false},
	} {
		id, conv := mergeFixtureMessage(t, st, src.ID, item.room, item.id, item.body, item.minute)
		require.NoError(t, st.UpsertMessageRawWithFormat(id, []byte(`{"id":"synthetic"}`), "beeper_json"))
		liveConversations[item.room] = conv
		_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE conversations SET conversation_type='direct_chat' WHERE id=?`), conv)
		require.NoError(t, err)
		if item.archive {
			_, err = st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO source_merge_archive_only_messages(message_id) VALUES (?)`), id)
			require.NoError(t, err)
		}
	}
	plan, err := st.PlanChatDuplicates(t.Context(), src.ID)
	require.NoError(t, err)
	require.Len(t, plan.Pairs, 2)
	for _, p := range plan.Pairs {
		switch p.LiveConversationID {
		case liveConversations["live-b"]:
			assert.NotEmpty(t, p.Fingerprint)
			assert.Equal(t, 1, p.ArchiveUnmatched)
			assert.Zero(t, p.ArchiveAmbiguous)
		case liveConversations["live-c"]:
			assert.Empty(t, p.Fingerprint)
			assert.Equal(t, 1, p.ArchiveUnmatched)
			assert.Equal(t, 1, p.ArchiveAmbiguous)
			assert.Equal(t, 2, p.LiveAmbiguous)
		default:
			assert.Fail(t, "unexpected live conversation", "%d", p.LiveConversationID)
		}
	}
}

func TestChatDuplicatesAnyStalePairRejectsBatch(t *testing.T) {
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("beeper", "synthetic-multiple")
	require.NoError(t, err)
	for i := range 2 {
		for j := range 2 {
			name := fmt.Sprintf("pair-%d-%d", i, j)
			id, conv := mergeFixtureMessage(t, st, src.ID, name, name, fmt.Sprintf("body-%d", i), i)
			require.NoError(t, st.UpsertMessageRawWithFormat(id, []byte(`{"id":"synthetic"}`), "beeper_json"))
			_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE conversations SET conversation_type='direct_chat' WHERE id=?`), conv)
			require.NoError(t, err)
			if j == 0 {
				_, err = st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO source_merge_archive_only_messages(message_id) VALUES (?)`), id)
				require.NoError(t, err)
			}
		}
	}
	plan, err := st.PlanChatDuplicates(t.Context(), src.ID)
	require.NoError(t, err)
	require.Len(t, plan.Pairs, 2)
	selections := []store.ChatPairSelection{plan.Pairs[0].ChatPairSelection, plan.Pairs[1].ChatPairSelection}
	stale := selections[1]
	stale.Fingerprint = "stale"
	_, err = st.HideChatDuplicates(t.Context(), src.ID, "multi", []store.ChatPairSelection{selections[0], stale})
	require.ErrorContains(t, err, "plan changed")
	var n int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM messages WHERE delete_batch_id=?`), "multi").Scan(&n))
	assert.Zero(t, n)
	// A competing copy outside both selected conversations invalidates the action.
	third, thirdConv := mergeFixtureMessage(t, st, src.ID, "third-room", "third-copy", "body-0", 0)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE conversations SET conversation_type='direct_chat' WHERE id=?`), thirdConv)
	require.NoError(t, err)
	_, err = st.HideChatDuplicates(t.Context(), src.ID, "multi", selections)
	require.ErrorContains(t, err, "plan changed")
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM messages WHERE delete_batch_id=?`), "multi").Scan(&n))
	assert.Zero(t, n)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET sent_at=? WHERE id=?`), time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC), third)
	require.NoError(t, err)
	n, err = st.HideChatDuplicates(t.Context(), src.ID, "multi", selections)
	require.NoError(t, err)
	assert.Equal(t, 2, n)
}

func TestChatDuplicateRepeatedOverlaps(t *testing.T) {
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("beeper", "synthetic-repeats")
	require.NoError(t, err)
	for _, side := range []struct {
		name    string
		count   int
		archive bool
	}{{"archive", 2, true}, {"live", 3, false}} {
		for i := range side.count {
			id, conv := mergeFixtureMessage(t, st, src.ID, side.name, fmt.Sprintf("%s-%d", side.name, i), "repeated body", 0)
			require.NoError(t, st.UpsertMessageRawWithFormat(id, []byte(`{"id":"synthetic"}`), "beeper_json"))
			_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE conversations SET conversation_type='direct_chat' WHERE id=?`), conv)
			require.NoError(t, err)
			if side.archive {
				_, err = st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO source_merge_archive_only_messages(message_id) VALUES (?)`), id)
				require.NoError(t, err)
			}
		}
	}
	plan, err := st.PlanChatDuplicates(t.Context(), src.ID)
	require.NoError(t, err)
	require.Len(t, plan.Pairs, 1)
	p := plan.Pairs[0]
	assert.Equal(t, 2, p.Matched)
	assert.Equal(t, 2, p.Ambiguous)
	assert.Equal(t, 2, p.ArchiveAmbiguous)
	assert.Equal(t, 3, p.LiveAmbiguous)
	assert.Zero(t, p.ArchiveUnmatched)
	assert.Zero(t, p.LiveUnmatched)
	assert.Empty(t, p.Fingerprint)
	_, err = st.HideChatDuplicates(t.Context(), src.ID, "synthetic-batch", []store.ChatPairSelection{p.ChatPairSelection})
	require.ErrorContains(t, err, "plan changed")
}

func TestChatDuplicateReviewBindsSubjectAndReplyParents(t *testing.T) {
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("beeper", "synthetic-parent-token")
	require.NoError(t, err)
	children := make([]int64, 2)
	parents := make([]int64, 2)
	for i, room := range []string{"old", "new"} {
		children[i], _ = mergeFixtureMessage(t, st, src.ID, room, "child-"+room, "reply", 0)
		parents[i], _ = mergeFixtureMessage(t, st, src.ID, room, "parent-"+room, "parent", 1)
		for _, id := range []int64{children[i], parents[i]} {
			require.NoError(t, st.UpsertMessageRawWithFormat(id, []byte(`{"id":"synthetic"}`), "beeper_json"))
			_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE conversations SET conversation_type='direct_chat' WHERE id=(SELECT conversation_id FROM messages WHERE id=?)`), id)
			require.NoError(t, err)
		}
		_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET reply_to_message_id=? WHERE id=?`), parents[i], children[i])
		require.NoError(t, err)
	}
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO source_merge_archive_only_messages(message_id) VALUES (?)`), children[0])
	require.NoError(t, err)
	plan, err := st.PlanChatDuplicates(t.Context(), src.ID)
	require.NoError(t, err)
	require.Len(t, plan.Pairs, 1)
	selection := plan.Pairs[0].ChatPairSelection
	require.NotEmpty(t, selection.Fingerprint)
	for _, id := range children {
		_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET subject='changed' WHERE id=?`), id)
		require.NoError(t, err)
	}
	_, err = st.HideChatDuplicates(t.Context(), src.ID, "stale-subject", []store.ChatPairSelection{selection})
	require.ErrorContains(t, err, "plan changed")
	for _, id := range children {
		_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET subject=NULL WHERE id=?`), id)
		require.NoError(t, err)
	}
	for _, id := range parents {
		require.NoError(t, st.UpsertMessageBody(id, sql.NullString{String: "changed parent", Valid: true}, sql.NullString{}))
	}
	_, err = st.HideChatDuplicates(t.Context(), src.ID, "stale-parent-body", []store.ChatPairSelection{selection})
	require.ErrorContains(t, err, "plan changed")
	for _, id := range parents {
		require.NoError(t, st.UpsertMessageBody(id, sql.NullString{String: "parent", Valid: true}, sql.NullString{}))
	}
	// Identical changes to both parents still change the reviewed evidence.
	for _, id := range parents {
		require.NoError(t, st.UpsertMessageRawWithFormat(id, []byte(`{"reactions":[{"participantID":"@a:example.test","reactionKey":"👍","emoji":true}]}`), "beeper_json"))
	}
	_, err = st.HideChatDuplicates(t.Context(), src.ID, "stale-parent-reaction", []store.ChatPairSelection{selection})
	require.ErrorContains(t, err, "plan changed")
	for _, id := range parents {
		require.NoError(t, st.UpsertMessageRawWithFormat(id, []byte(`{"id":"synthetic"}`), "beeper_json"))
	}
	replacement, _ := mergeFixtureMessage(t, st, src.ID, "new", "replacement-parent", "parent", 1)
	require.NoError(t, st.UpsertMessageRawWithFormat(replacement, []byte(`{"id":"synthetic"}`), "beeper_json"))
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET reply_to_message_id=? WHERE id=?`), replacement, children[1])
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET sent_at=? WHERE id=?`), time.Date(2026, 1, 1, 0, 2, 0, 0, time.UTC), parents[1])
	require.NoError(t, err)
	_, err = st.HideChatDuplicates(t.Context(), src.ID, "stale-parent", []store.ChatPairSelection{selection})
	require.ErrorContains(t, err, "plan changed")
}
