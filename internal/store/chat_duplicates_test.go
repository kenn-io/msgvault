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
	require.NoError(t, st.UpsertMessageRawWithFormat(loser, []byte("synthetic raw"), "beeper_json"))
	extra, _ := mergeFixtureMessage(t, st, old.ID, "old", "extra-message", "archive only", 1)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE conversations SET conversation_type='direct_chat' WHERE id=?`), oldConv)
	require.NoError(t, err)
	merged, err := st.MergeSourcesContext(t.Context(), store.MergeSourcesRequest{FromSourceID: old.ID, IntoSourceID: live.ID})
	require.NoError(t, err)
	assert.Zero(t, merged.DuplicatesHidden)
	survivor, liveConv := mergeFixtureMessage(t, st, live.ID, "new", "new-message", "synthetic body", 0)
	require.NoError(t, st.UpsertMessageRawWithFormat(survivor, []byte("synthetic raw"), "beeper_json"))
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE conversations SET conversation_type='direct_chat' WHERE id=?`), liveConv)
	require.NoError(t, err)
	plan, err := st.PlanChatDuplicates(t.Context(), live.ID)
	require.NoError(t, err)
	require.Len(t, plan.Pairs, 1)
	pair := plan.Pairs[0]
	assert.Equal(t, 1, pair.Matched)
	assert.Equal(t, 1, pair.ArchiveUnmatched)
	assert.Equal(t, 0, pair.LiveUnmatched)
	// A changed body invalidates the original review token.
	require.NoError(t, st.UpsertMessageBody(survivor, sql.NullString{String: "changed", Valid: true}, sql.NullString{}))
	_, err = st.HideChatDuplicates(t.Context(), live.ID, "test-batch", []store.ChatPairSelection{pair.ChatPairSelection})
	require.ErrorContains(t, err, "plan changed")
	require.NoError(t, st.UpsertMessageBody(survivor, sql.NullString{String: "synthetic body", Valid: true}, sql.NullString{}))
	// Stale plans do not apply even if another selected pair is valid.
	bad := pair.ChatPairSelection
	bad.Fingerprint = "stale"
	_, err = st.HideChatDuplicates(t.Context(), live.ID, "test-batch", []store.ChatPairSelection{pair.ChatPairSelection, bad})
	require.ErrorContains(t, err, "plan changed")
	var hidden int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM messages WHERE delete_batch_id=?`), "test-batch").Scan(&hidden))
	assert.Zero(t, hidden)
	n, err := st.HideChatDuplicates(t.Context(), live.ID, "test-batch", []store.ChatPairSelection{pair.ChatPairSelection})
	require.NoError(t, err)
	assert.Equal(t, 1, n)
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
}

func TestChatDuplicatesSafety(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*testing.T, *store.Store, int64, int64, int64)
		want   bool
	}{
		{"exact", nil, true},
		{"different direction", func(t *testing.T, s *store.Store, a, b, source int64) {
			_, e := s.DB().ExecContext(t.Context(), s.Rebind(`UPDATE messages SET is_from_me=TRUE WHERE id=?`), b)
			require.NoError(t, e)
		}, false},
		{"different body", func(t *testing.T, s *store.Store, a, b, source int64) {
			require.NoError(t, s.UpsertMessageBody(b, sql.NullString{String: "different", Valid: true}, sql.NullString{}))
		}, false},
		{"third copy", func(t *testing.T, s *store.Store, a, b, source int64) {
			id, c := mergeFixtureMessage(t, s, source, "third", "third", "synthetic body", 0)
			require.NoError(t, s.UpsertMessageRawWithFormat(id, []byte("raw"), "beeper_json"))
			_, e := s.DB().ExecContext(t.Context(), s.Rebind(`UPDATE conversations SET conversation_type='direct_chat' WHERE id=?`), c)
			require.NoError(t, e)
		}, false},
		{"equal instant with different zone", func(t *testing.T, s *store.Store, a, b, source int64) {
			instant := time.Date(2025, 12, 31, 16, 0, 0, 0, time.FixedZone("offset", -8*60*60))
			_, e := s.DB().ExecContext(t.Context(), s.Rebind(`UPDATE messages SET sent_at=? WHERE id=?`), instant, b)
			require.NoError(t, e)
		}, true},
		{"group different senders", func(t *testing.T, s *store.Store, a, b, source int64) {
			_, e := s.DB().ExecContext(t.Context(), s.Rebind(`UPDATE conversations SET conversation_type='group_chat' WHERE id IN (SELECT conversation_id FROM messages WHERE id IN (?,?))`), a, b)
			require.NoError(t, e)
			p, e := s.EnsureParticipant("other@example.test", "Other", "example.test")
			require.NoError(t, e)
			_, e = s.DB().ExecContext(t.Context(), s.Rebind(`UPDATE messages SET sender_id=? WHERE id=?`), p, b)
			require.NoError(t, e)
		}, false},
		{"both live", func(t *testing.T, s *store.Store, a, b, source int64) {
			_, e := s.DB().ExecContext(t.Context(), s.Rebind(`DELETE FROM source_merge_archive_only_messages WHERE message_id=?`), a)
			require.NoError(t, e)
		}, false},
		{"both archive", func(t *testing.T, s *store.Store, a, b, source int64) {
			_, e := s.DB().ExecContext(t.Context(), s.Rebind(`INSERT INTO source_merge_archive_only_messages(message_id) VALUES (?)`), b)
			require.NoError(t, e)
		}, false},
		{"different attachment hash", func(t *testing.T, s *store.Store, a, b, source int64) {
			for i, id := range []int64{a, b} {
				_, e := s.DB().ExecContext(t.Context(), s.Rebind(`INSERT INTO attachments(message_id,storage_path,content_hash,filename,mime_type) VALUES (?, '', ?, 'file', 'image/png')`), id, fmt.Sprintf("hash-%d", i))
				require.NoError(t, e)
			}
		}, false},
		{"different attachment filename", func(t *testing.T, s *store.Store, a, b, source int64) {
			for i, id := range []int64{a, b} {
				_, e := s.DB().ExecContext(t.Context(), s.Rebind(`INSERT INTO attachments(message_id,storage_path,content_hash,filename,mime_type) VALUES (?, '', 'same', ?, 'image/png')`), id, fmt.Sprintf("file-%d", i))
				require.NoError(t, e)
			}
		}, false},
		{"unique reaction", func(t *testing.T, s *store.Store, a, b, source int64) {
			p, e := s.EnsureParticipant("reaction@example.test", "Example", "example.test")
			require.NoError(t, e)
			_, e = s.DB().ExecContext(t.Context(), s.Rebind(`INSERT INTO reactions(message_id,participant_id,reaction_type,reaction_value) VALUES (?,?,'emoji','heart')`), a, p)
			require.NoError(t, e)
		}, false},
		{"unique mention", func(t *testing.T, s *store.Store, a, b, source int64) {
			p, e := s.EnsureParticipant("mention@example.test", "Example", "example.test")
			require.NoError(t, e)
			_, e = s.DB().ExecContext(t.Context(), s.Rebind(`INSERT INTO message_recipients(message_id,participant_id,recipient_type) VALUES (?,?,'mention')`), a, p)
			require.NoError(t, e)
		}, false},
		{"third attachment without stored bytes", func(t *testing.T, s *store.Store, a, b, source int64) {
			third, c := mergeFixtureMessage(t, s, source, "third-media", "third-media", "synthetic body", 0)
			require.NoError(t, s.UpsertMessageRawWithFormat(third, []byte("raw"), "beeper_json"))
			_, e := s.DB().ExecContext(t.Context(), s.Rebind(`UPDATE conversations SET conversation_type='direct_chat' WHERE id=?`), c)
			require.NoError(t, e)
			for i, id := range []int64{a, b, third} {
				path := "ab/example"
				if i == 2 {
					path = ""
				}
				_, e = s.DB().ExecContext(t.Context(), s.Rebind(`INSERT INTO attachments(message_id,storage_path,content_hash) VALUES (?,?, 'same')`), id, path)
				require.NoError(t, e)
			}
		}, false},
		{"incoming reply", func(t *testing.T, s *store.Store, a, b, source int64) {
			_, e := s.DB().ExecContext(t.Context(), s.Rebind(`UPDATE messages SET reply_to_message_id=? WHERE id=?`), a, b)
			require.NoError(t, e)
		}, false},
		{"unique loop decision", func(t *testing.T, s *store.Store, a, b, source int64) {
			_, e := s.DB().ExecContext(t.Context(), s.Rebind(`INSERT INTO loop_decisions(message_id,state) VALUES (?, 'done')`), a)
			require.NoError(t, e)
		}, false},
		{"same loop decision", func(t *testing.T, s *store.Store, a, b, source int64) {
			for _, id := range []int64{a, b} {
				_, e := s.DB().ExecContext(t.Context(), s.Rebind(`INSERT INTO loop_decisions(message_id,state) VALUES (?, 'done')`), id)
				require.NoError(t, e)
			}
		}, true},
		{"hashless attachment", func(t *testing.T, s *store.Store, a, b, source int64) {
			_, e := s.DB().ExecContext(t.Context(), s.Rebind(`INSERT INTO attachments(message_id,storage_path) VALUES (?, '')`), a)
			require.NoError(t, e)
		}, false},
		{"mime only history", func(t *testing.T, s *store.Store, a, b, source int64) {
			require.NoError(t, s.UpsertMessageRawWithFormat(a, []byte("From: a@example.test\r\n\r\nbody"), "mime"))
		}, false},
		{"deleted at source", func(t *testing.T, s *store.Store, a, b, source int64) {
			_, e := s.DB().ExecContext(t.Context(), s.Rebind(`UPDATE messages SET deleted_from_source_at=CURRENT_TIMESTAMP WHERE id=?`), a)
			require.NoError(t, e)
		}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			st := testutil.NewTestStore(t)
			src, err := st.GetOrCreateSource("beeper", "synthetic")
			require.NoError(t, err)
			loser, c1 := mergeFixtureMessage(t, st, src.ID, "old", "old", "synthetic body", 0)
			survivor, c2 := mergeFixtureMessage(t, st, src.ID, "new", "new", "synthetic body", 0)
			for _, id := range []int64{loser, survivor} {
				require.NoError(t, st.UpsertMessageRawWithFormat(id, []byte("raw"), "beeper_json"))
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
			if tc.want {
				require.Len(t, plan.Pairs, 1)
			} else {
				assert.Empty(t, plan.Pairs)
			}
		})
	}
}
