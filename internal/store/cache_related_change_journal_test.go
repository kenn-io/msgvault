package store_test

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestCacheRelatedChangeJournalTracksUnlinkedLabelRename(t *testing.T) {
	require := require.New(t)
	testutil.SkipIfPostgres(t, "analytics cache journal is SQLite-only")
	f := storetest.New(t)
	_, err := f.Store.EnsureLabelsBatch(t.Context(), f.Source.ID, map[string]store.LabelInfo{
		"remote-label": {Name: "Before", Type: "user"},
	})
	require.NoError(err)
	var baseline int64
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), `SELECT COALESCE(MAX(seq), 0) FROM cache_related_change_journal`).Scan(&baseline))
	_, err = f.Store.EnsureLabelsBatch(t.Context(), f.Source.ID, map[string]store.LabelInfo{
		"remote-label": {Name: "After", Type: "user"},
	})
	require.NoError(err)
	var count int
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM cache_related_change_journal
		WHERE seq > ? AND dataset = 'labels' AND message_id = 0`, baseline).Scan(&count))
	assert.Positive(t, count)
}

func TestCacheMessageSizeTriggerUpgradesExistingArchive(t *testing.T) {
	testutil.SkipIfPostgres(t, "analytics cache journal is SQLite-only")
	for _, version := range []int{3, 4} {
		t.Run(strconv.Itoa(version), func(t *testing.T) {
			f := storetest.New(t)
			s := f.Store
			sizeColumn, sizeGuard := "", ""
			if version == 4 {
				sizeColumn = ", size_estimate"
				sizeGuard = " OR OLD.size_estimate IS NOT NEW.size_estimate"
			}
			_, err := s.DB().ExecContext(t.Context(), `DROP TRIGGER trg_cache_message_facts_update;
                CREATE TRIGGER trg_cache_message_facts_update AFTER UPDATE OF sender_id, is_from_me, source_is_from_me,
                    has_attachments, attachment_count`+sizeColumn+`, account_address, account_path, hidden_text_present ON messages
                WHEN OLD.sender_id IS NOT NEW.sender_id OR OLD.is_from_me IS NOT NEW.is_from_me
                    OR OLD.source_is_from_me IS NOT NEW.source_is_from_me
                    OR OLD.has_attachments IS NOT NEW.has_attachments OR OLD.attachment_count IS NOT NEW.attachment_count`+sizeGuard+`
                    OR OLD.account_address IS NOT NEW.account_address OR OLD.account_path IS NOT NEW.account_path
                    OR OLD.hidden_text_present IS NOT NEW.hidden_text_present
                BEGIN INSERT INTO cache_related_change_journal (dataset, message_id) VALUES ('message_facts', NEW.id); END;
                UPDATE applied_migrations SET version = ? WHERE name = 'cache_message_source_attribution';
                DELETE FROM cache_related_change_journal`, version)
			require.NoError(t, err)
			require.NoError(t, s.InitSchema())
			var repaired int
			require.NoError(t, s.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM cache_related_change_journal WHERE dataset = 'message_facts' AND message_id = 0`).Scan(&repaired))
			want := 1
			if version == 3 {
				want = 2
			}
			assert.Equal(t, want, repaired)
			require.NoError(t, s.InitSchema())
			require.NoError(t, s.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM cache_related_change_journal WHERE dataset = 'message_facts' AND message_id = 0`).Scan(&repaired))
			assert.Equal(t, want, repaired, "repairs run once")
		})
	}
}

func TestCacheRelatedChangeJournalTracksChildMutations(t *testing.T) {
	require := require.New(t)
	testutil.SkipIfPostgres(t, "analytics cache journal is SQLite-only")
	f := storetest.New(t)
	st := f.Store
	first, err := st.UpsertMessage(f.NewMessage().WithSourceMessageID("first").Build())
	require.NoError(err)
	second, err := st.UpsertMessage(f.NewMessage().WithSourceMessageID("second").Build())
	require.NoError(err)
	participant := f.EnsureParticipant("recipient@example.com", "Recipient", "example.com")
	_, err = st.DB().ExecContext(t.Context(), `INSERT INTO labels (id, name) VALUES (1, 'synthetic')`)
	require.NoError(err)

	var baseline int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COALESCE(MAX(seq), 0) FROM cache_related_change_journal`).Scan(&baseline))
	_, err = st.DB().ExecContext(t.Context(), `INSERT INTO message_recipients (message_id, participant_id, recipient_type)
		VALUES (?, ?, 'to')`, first, participant)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `UPDATE message_recipients SET message_id = ? WHERE message_id = ?`, second, first)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `DELETE FROM message_recipients WHERE message_id = ?`, second)
	require.NoError(err)

	_, err = st.DB().ExecContext(t.Context(), `INSERT INTO message_labels (message_id, label_id) VALUES (?, 1)`, first)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `UPDATE message_labels SET message_id = ? WHERE message_id = ?`, second, first)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `DELETE FROM message_labels WHERE message_id = ?`, second)
	require.NoError(err)

	_, err = st.DB().ExecContext(t.Context(), `INSERT INTO attachments (id, message_id, storage_path) VALUES (1, ?, 'synthetic')`, first)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `UPDATE attachments SET message_id = ? WHERE id = 1`, second)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `DELETE FROM attachments WHERE id = 1`)
	require.NoError(err)

	rows, err := st.DB().QueryContext(t.Context(), `SELECT dataset, message_id FROM cache_related_change_journal WHERE seq > ? ORDER BY seq`, baseline)
	require.NoError(err)
	defer func() { _ = rows.Close() }()
	type change struct {
		dataset   string
		messageID int64
	}
	var got []change
	for rows.Next() {
		var entry change
		require.NoError(rows.Scan(&entry.dataset, &entry.messageID))
		got = append(got, entry)
	}
	require.NoError(rows.Err())
	assert.Equal(t, []change{
		{"message_recipients", first}, {"message_recipients", first},
		{"message_recipients", second}, {"message_recipients", second},
		{"message_labels", first}, {"message_labels", first},
		{"message_labels", second}, {"message_labels", second},
		{"attachments", first}, {"attachments", first},
		{"attachments", second}, {"attachments", second},
	}, got)
}

func TestCacheRelatedChangeJournalRollsBackWithMutation(t *testing.T) {
	require := require.New(t)
	testutil.SkipIfPostgres(t, "analytics cache journal is SQLite-only")
	f := storetest.New(t)
	st := f.Store
	messageID, err := st.UpsertMessage(f.NewMessage().Build())
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `INSERT INTO labels (id, name) VALUES (1, 'synthetic')`)
	require.NoError(err)
	var baseline int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COALESCE(MAX(seq), 0) FROM cache_related_change_journal`).Scan(&baseline))
	tx, err := st.DB().BeginTx(t.Context(), nil)
	require.NoError(err)
	_, err = tx.ExecContext(t.Context(), `INSERT INTO message_labels (message_id, label_id) VALUES (?, 1)`, messageID)
	require.NoError(err)
	require.NoError(tx.Rollback())
	var count int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM cache_related_change_journal WHERE seq > ?`, baseline).Scan(&count))
	assert.Zero(t, count)
}

func TestCacheRelatedChangeJournalInstallsOnExistingArchive(t *testing.T) {
	require := require.New(t)
	testutil.SkipIfPostgres(t, "analytics cache journal is SQLite-only")
	f := storetest.New(t)
	st := f.Store
	for _, name := range []string{
		"trg_cache_recipients_insert", "trg_cache_recipients_update", "trg_cache_recipients_delete",
		"trg_cache_labels_insert", "trg_cache_labels_update", "trg_cache_labels_delete",
		"trg_cache_attachments_insert", "trg_cache_attachments_update", "trg_cache_attachments_delete",
	} {
		_, err := st.DB().ExecContext(t.Context(), `DROP TRIGGER IF EXISTS `+name)
		require.NoError(err)
	}
	_, err := st.DB().ExecContext(t.Context(), `DROP TABLE cache_related_change_journal`)
	require.NoError(err)
	require.NoError(st.InitSchema())
	messageID, err := st.UpsertMessage(f.NewMessage().Build())
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `INSERT INTO labels (id, name) VALUES (1, 'synthetic')`)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `INSERT INTO message_labels (message_id, label_id) VALUES (?, 1)`, messageID)
	require.NoError(err)
	var count int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM cache_related_change_journal WHERE dataset = 'message_labels' AND message_id = ?`, messageID).Scan(&count))
	assert.Equal(t, 1, count)
}

func TestCacheRelatedChangeJournalTracksHiddenTextFlag(t *testing.T) {
	require := require.New(t)
	testutil.SkipIfPostgres(t, "analytics cache journal is SQLite-only")
	f := storetest.New(t)
	st := f.Store
	messageID, err := st.UpsertMessage(f.NewMessage().Build())
	require.NoError(err)
	var baseline int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COALESCE(MAX(seq), 0) FROM cache_related_change_journal`).Scan(&baseline))
	_, err = st.DB().ExecContext(t.Context(), `UPDATE messages SET hidden_text_present = 1 WHERE id = ?`, messageID)
	require.NoError(err)
	var count int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM cache_related_change_journal
		WHERE seq > ? AND dataset = 'message_facts' AND message_id = ?`, baseline, messageID).Scan(&count))
	assert.Equal(t, 1, count)
}

func TestCacheMessageFactsJournalColumns(t *testing.T) {
	testutil.SkipIfPostgres(t, "analytics cache journal is SQLite-only")
	f := storetest.New(t)
	s := f.Store
	id, err := s.UpsertMessage(f.NewMessage().Build())
	require.NoError(t, err)
	other, err := s.GetOrCreateSource("teams", "other@example.com")
	require.NoError(t, err)
	conversation, err := s.EnsureConversation(t.Context(), f.Source.ID, "other-thread", "Other")
	require.NoError(t, err)
	sender := f.EnsureParticipant("sender@example.com", "Sender", "example.com")
	cases := []struct {
		column string
		value  any
		facts  bool
	}{
		{"source_id", other.ID, true}, {"source_message_id", "new-id", true},
		{"rfc822_message_id", "<new@example.com>", true}, {"conversation_id", conversation, true},
		{"subject", "changed subject", true}, {"snippet", "changed snippet", true},
		{"sent_at", "2020-01-01 00:00:00", true}, {"received_at", "2020-01-02 00:00:00", true},
		{"internal_date", "2020-01-03 00:00:00", true}, {"size_estimate", 42, true},
		{"has_attachments", 1, true}, {"attachment_count", 2, true},
		{"hidden_text_present", 1, true}, {"deleted_at", "2020-01-01 00:00:00", true},
		{"deleted_from_source_at", "2020-01-01 00:00:00", true}, {"sender_id", sender, true},
		{"message_type", "teams", true}, {"list_id", "list.example", true}, {"is_sent", 0, true},
		{"is_from_me", 1, true}, {"source_is_from_me", 1, true},
		{"account_address", "account@example.com", true}, {"account_path", "Inbox", true},
		{"metadata", `{"imap_content_origin":"sent"}`, true}, {"embed_gen", 42, false},
		{"last_modified", "2000-01-01 00:00:00", false}, {"indexing_version", 42, false},
	}
	for _, tc := range cases {
		t.Run(tc.column, func(t *testing.T) {
			var before int64
			require.NoError(t, s.DB().QueryRowContext(t.Context(), `SELECT COALESCE(MAX(seq), 0) FROM cache_related_change_journal`).Scan(&before))
			_, err := s.DB().ExecContext(t.Context(), `UPDATE messages SET `+tc.column+` = ? WHERE id = ?`, tc.value, id)
			require.NoError(t, err)
			_, err = s.DB().ExecContext(t.Context(), `UPDATE messages SET `+tc.column+` = ? WHERE id = ?`, tc.value, id)
			require.NoError(t, err)
			var count int
			require.NoError(t, s.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM cache_related_change_journal WHERE seq > ? AND dataset = 'message_facts' AND message_id = ?`, before, id).Scan(&count))
			if tc.facts {
				assert.Equal(t, 1, count)
			} else {
				assert.Zero(t, count)
			}
		})
	}
}

func TestCacheRelatedChangeDedupVisibility(t *testing.T) {
	testutil.SkipIfPostgres(t, "analytics cache journal is SQLite-only")
	f := storetest.New(t)
	st := f.Store
	first, err := st.UpsertMessage(f.NewMessage().WithSourceMessageID("first").Build())
	require.NoError(t, err)
	second, err := st.UpsertMessage(f.NewMessage().WithSourceMessageID("second").Build())
	require.NoError(t, err)
	var baseline int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COALESCE(MAX(seq), 0) FROM cache_related_change_journal`).Scan(&baseline))
	check := func(want int, after int64, invalid bool) int64 {
		t.Helper()
		var count int
		var latest int64
		require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*), COALESCE(MAX(seq), 0) FROM cache_related_change_journal WHERE dataset = 'message_facts' AND message_id = 0 AND seq > ?`, baseline).Scan(&count, &latest))
		assert.Equal(t, want, count)
		got, err := st.CachedMessageFactsInvalidated(t.Context(), after)
		require.NoError(t, err)
		assert.Equal(t, invalid, got)
		return latest
	}
	check(0, baseline, false)
	_, err = st.MergeDuplicates(t.Context(), first, nil, "empty")
	require.NoError(t, err)
	check(0, baseline, false)
	_, err = st.MergeDuplicates(t.Context(), first, []int64{second}, "batch")
	require.NoError(t, err)
	hideSeq := check(1, baseline, true)
	check(1, hideSeq, false)
	_, err = st.UndoDedup(t.Context(), "batch")
	require.NoError(t, err)
	undoSeq := check(2, hideSeq, true)
	_, err = st.UndoDedup(t.Context(), "batch")
	require.NoError(t, err)
	check(2, undoSeq, false)
}
