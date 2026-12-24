package store_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/beeperidentity"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestBeeperMergedCopiesRepair(t *testing.T) {
	f := storetest.New(t)
	db := f.Store.DB()
	exec := func(q string, args ...any) {
		t.Helper()
		_, err := db.ExecContext(t.Context(), f.Store.Rebind(q), args...)
		require.NoError(t, err)
	}
	exec(`UPDATE sources SET source_type='beeper', identifier='owner' WHERE id=?`, f.Source.ID)
	exec(`UPDATE conversations SET source_conversation_id='container' WHERE id=?`, f.ConvID)
	id := f.CreateMessage("message")
	sender := f.EnsureParticipant("sender@example.test", "Sender", "example.test")
	exec(`UPDATE messages SET sender_id=? WHERE id=?`, sender, id)
	exec(`INSERT INTO participant_identifiers (participant_id,identifier_type,identifier_value) VALUES (?, 'beeper', '@sender:example.test')`, sender)
	exec(`INSERT INTO sources (source_type,identifier) VALUES ('beeper','other')`)
	exec(`INSERT INTO conversations (source_id,source_conversation_id,conversation_type) SELECT id,'container','direct_chat' FROM sources WHERE identifier='other'`)
	exec(`INSERT INTO messages (source_id,conversation_id,source_message_id,message_type,sent_at,sender_id) SELECT s.id,c.id,'message','signal', m.sent_at,m.sender_id FROM sources s JOIN conversations c ON c.source_id=s.id CROSS JOIN messages m WHERE s.identifier='other' AND m.id=?`, id)
	exec(`INSERT INTO message_raw (message_id,raw_data,raw_format,compression) SELECT id,?,'beeper_json','none' FROM messages WHERE source_message_id='message'`, []byte(`{"id":"message","accountID":"owner","chatID":"member","senderID":"@sender:example.test"}`))
	preview, err := f.Store.PreviewBeeperMergedCopies(t.Context())
	require.NoError(t, err)
	require.Len(t, preview.Hide, 1)
	assert.Empty(t, preview.Keep)
	copyID := preview.Hide[0].MessageID
	copyConv := preview.Hide[0].ConversationID
	var live int
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE deleted_at IS NULL`).Scan(&live))
	assert.Equal(t, 2, live)

	// Apply recomputes evidence after a preview.
	exec(`UPDATE message_raw SET raw_data=? WHERE message_id=?`, []byte(`{"id":"message","accountID":"owner","chatID":"different","senderID":"@sender:example.test"}`), copyID)
	changed, err := f.Store.PreviewBeeperMergedCopies(t.Context())
	require.NoError(t, err)
	assert.Empty(t, changed.Hide)
	assert.Equal(t, "payload_mismatch", changed.Keep[0].Reason)
	_, n, err := f.Store.ApplyBeeperMergedCopies(t.Context())
	require.NoError(t, err)
	assert.Zero(t, n)
	exec(`UPDATE message_raw SET raw_data=? WHERE message_id=?`, []byte(`{"id":"message","accountID":"owner","chatID":"member","senderID":"@sender:example.test"}`), copyID)
	exec(`INSERT INTO attachments (message_id,storage_path) VALUES (?, '')`, copyID)
	exec(`INSERT INTO attachments (message_id,storage_path) VALUES (?, '')`, id)
	changed, err = f.Store.PreviewBeeperMergedCopies(t.Context())
	require.NoError(t, err)
	assert.Empty(t, changed.Hide)
	require.Len(t, changed.Keep, 1)
	assert.Equal(t, copyID, changed.Keep[0].MessageID)
	assert.Equal(t, "attachment_hash_missing", changed.Keep[0].Reason)
	exec(`DELETE FROM attachments WHERE message_id IN (?, ?)`, id, copyID)
	exec(`INSERT INTO attachments (message_id,storage_path,content_hash,filename) VALUES (?, 'a/path', 'hash-a', 'file')`, id)
	exec(`INSERT INTO attachments (message_id,storage_path,content_hash,filename) VALUES (?, 'a/path', 'hash-b', 'file')`, copyID)
	changed, err = f.Store.PreviewBeeperMergedCopies(t.Context())
	require.NoError(t, err)
	assert.Empty(t, changed.Hide)
	assert.Equal(t, "attachments_mismatch", changed.Keep[0].Reason)
	exec(`UPDATE attachments SET content_hash='hash-a' WHERE message_id=?`, copyID)
	changed, err = f.Store.PreviewBeeperMergedCopies(t.Context())
	require.NoError(t, err)
	require.Len(t, changed.Hide, 1)
	exec(`DELETE FROM attachments WHERE message_id IN (?, ?)`, id, copyID)
	exec(`UPDATE message_raw SET raw_data=? WHERE message_id=?`, []byte(`{"id":"message","accountID":"absent","chatID":"member","senderID":"@sender:example.test"}`), copyID)
	changed, err = f.Store.PreviewBeeperMergedCopies(t.Context())
	require.NoError(t, err)
	assert.Empty(t, changed.Hide)
	assert.Equal(t, "owner_missing", changed.Keep[0].Reason)
	exec(`UPDATE message_raw SET raw_data=? WHERE message_id=?`, []byte(`{"id":"message","accountID":"","chatID":"member","senderID":"@sender:example.test"}`), copyID)
	changed, err = f.Store.PreviewBeeperMergedCopies(t.Context())
	require.NoError(t, err)
	assert.Empty(t, changed.Hide)
	assert.Equal(t, "account_missing", changed.Keep[0].Reason)
	exec(`UPDATE message_raw SET raw_data=? WHERE message_id=?`, []byte(`{"id":"message","accountID":"owner","chatID":"","senderID":"@sender:example.test"}`), copyID)
	changed, err = f.Store.PreviewBeeperMergedCopies(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "raw_identity_missing", changed.Keep[0].Reason)
	exec(`UPDATE message_raw SET raw_data=? WHERE message_id=?`, []byte(`{"id":"message","accountID":"owner","chatID":"member","senderID":"@sender:example.test"}`), copyID)
	exec(`INSERT INTO message_bodies (message_id,body_text) VALUES (?, 'changed')`, copyID)
	changed, err = f.Store.PreviewBeeperMergedCopies(t.Context())
	require.NoError(t, err)
	assert.Empty(t, changed.Hide)
	assert.Equal(t, "content_mismatch", changed.Keep[0].Reason)
	exec(`DELETE FROM message_bodies WHERE message_id=?`, copyID)
	exec(`UPDATE messages SET sent_at='2020-01-01 00:00:00' WHERE id=?`, copyID)
	changed, err = f.Store.PreviewBeeperMergedCopies(t.Context())
	require.NoError(t, err)
	assert.Empty(t, changed.Hide)
	assert.Equal(t, "content_mismatch", changed.Keep[0].Reason)
	exec(`UPDATE messages SET sent_at=(SELECT sent_at FROM messages WHERE id=?) WHERE id=?`, id, copyID)
	exec(`DELETE FROM message_raw WHERE message_id=?`, copyID)
	changed, err = f.Store.PreviewBeeperMergedCopies(t.Context())
	require.NoError(t, err)
	assert.Empty(t, changed.Hide)
	assert.Equal(t, "raw_missing", changed.Keep[0].Reason)
	exec(`INSERT INTO message_raw (message_id,raw_data,raw_format,compression) VALUES (?,?,'beeper_json','none')`, copyID, []byte(`{"id":"message","accountID":"owner","chatID":"member","senderID":"@sender:example.test"}`))
	checkKeep := func(reason string) {
		t.Helper()
		report, err := f.Store.PreviewBeeperMergedCopies(t.Context())
		require.NoError(t, err)
		assert.Empty(t, report.Hide)
		assert.Equal(t, reason, report.Keep[0].Reason)
	}
	for _, update := range []string{
		`raw_format='other'`, `compression='future'`, `encryption_version=1`,
	} {
		exec(`UPDATE message_raw SET `+update+` WHERE message_id=?`, copyID)
		checkKeep("raw_unsupported")
		exec(`UPDATE message_raw SET raw_format='beeper_json',compression='none',encryption_version=0 WHERE message_id=?`, copyID)
	}
	exec(`INSERT INTO attachments (message_id,storage_path,content_hash,attachment_metadata,thumbnail_hash,thumbnail_path) VALUES (?, 'path', 'hash', '{"key":"value"}', NULL, NULL)`, copyID)
	exec(`INSERT INTO attachments (message_id,storage_path,content_hash) VALUES (?, 'path', 'hash')`, id)
	checkKeep("attachments_mismatch")
	exec(`UPDATE attachments SET attachment_metadata=NULL,thumbnail_hash='thumb',thumbnail_path='thumb/path' WHERE message_id=?`, copyID)
	checkKeep("attachments_mismatch")
	exec(`UPDATE attachments SET thumbnail_hash=NULL,thumbnail_path=NULL WHERE message_id=?`, copyID)
	report, err := f.Store.PreviewBeeperMergedCopies(t.Context())
	require.NoError(t, err)
	require.Len(t, report.Hide, 1)
	exec(`DELETE FROM attachments WHERE message_id IN (?,?)`, id, copyID)
	exec(`INSERT INTO loop_decisions(message_id,state) VALUES (?, 'done')`, copyID)
	checkKeep("loop_decision")
	exec(`DELETE FROM loop_decisions WHERE message_id=?`, copyID)
	exec(`INSERT INTO messages (source_id,conversation_id,source_message_id,message_type,reply_to_message_id) SELECT source_id,conversation_id,'retained','signal',id FROM messages WHERE id=?`, copyID)
	checkKeep("reply_target")
	_, n, err = f.Store.ApplyBeeperMergedCopies(t.Context())
	require.NoError(t, err)
	assert.Zero(t, n)
	exec(`UPDATE messages SET deleted_from_source_at=CURRENT_TIMESTAMP WHERE source_message_id='retained'`)
	checkKeep("reply_target")
	exec(`DELETE FROM messages WHERE source_message_id='retained'`)
	// A copy with a resolved parent that the owner lacks must stay visible.
	parentID := f.CreateMessage("parent")
	exec(`UPDATE messages SET reply_to_message_id=? WHERE id=?`, parentID, copyID)
	checkKeep("reply_mismatch")
	exec(`UPDATE messages SET reply_to_message_id=? WHERE id=?`, parentID, id)
	report, err = f.Store.PreviewBeeperMergedCopies(t.Context())
	require.NoError(t, err)
	require.Len(t, report.Hide, 1)
	exec(`UPDATE messages SET reply_to_message_id=NULL WHERE id IN (?,?)`, id, copyID)
	exec(`DELETE FROM messages WHERE id=?`, parentID)

	exec(`INSERT INTO labels (source_id,name) SELECT id,'important' FROM sources WHERE identifier='other'`)
	exec(`INSERT INTO message_labels (message_id,label_id) SELECT ?,id FROM labels WHERE name='important'`, copyID)
	checkKeep("labels_differ")
	exec(`INSERT INTO labels (source_id,name) VALUES (?, 'important')`, f.Source.ID)
	exec(`INSERT INTO message_labels (message_id,label_id) SELECT ?,id FROM labels WHERE name='important' AND source_id=?`, id, f.Source.ID)
	exec(`UPDATE messages SET is_from_me=TRUE WHERE id=?`, copyID)
	checkKeep("content_mismatch")
	exec(`UPDATE messages SET is_from_me=FALSE WHERE id=?`, copyID)
	exec(`INSERT INTO reactions (message_id,participant_id,reaction_type,reaction_value) VALUES (?,?,'emoji','heart')`, copyID, sender)
	checkKeep("reactions_mismatch")
	exec(`INSERT INTO reactions (message_id,participant_id,reaction_type,reaction_value) VALUES (?,?,'emoji','heart')`, id, sender)
	exec(`INSERT INTO message_recipients (message_id,participant_id,recipient_type) VALUES (?,?,'mention')`, copyID, sender)
	checkKeep("mentions_mismatch")
	other := f.EnsureParticipant("other@example.test", "Other", "example.test")
	exec(`INSERT INTO message_recipients (message_id,participant_id,recipient_type) VALUES (?,?,'mention')`, id, other)
	checkKeep("mentions_mismatch")
	exec(`UPDATE message_recipients SET participant_id=? WHERE message_id=?`, sender, id)
	// Scoped fallback identities cannot prove that two opaque IDs name the same actor.
	exec(`UPDATE reactions SET participant_id=? WHERE message_id=?`, other, copyID)
	checkKeep("reactions_mismatch")
	exec(`UPDATE reactions SET participant_id=? WHERE message_id=?`, sender, copyID)
	exec(`UPDATE message_recipients SET participant_id=? WHERE message_id=?`, other, copyID)
	checkKeep("mentions_mismatch")
	exec(`UPDATE message_recipients SET participant_id=? WHERE message_id=?`, sender, copyID)
	exec(`INSERT INTO reactions (message_id,participant_id,reaction_type,reaction_value) VALUES (?,?,'emoji','extra')`, id, other)
	exec(`INSERT INTO message_recipients (message_id,participant_id,recipient_type) VALUES (?,?,'mention')`, id, other)
	report, err = f.Store.PreviewBeeperMergedCopies(t.Context())
	require.NoError(t, err)
	require.Len(t, report.Hide, 1)
	_, err = f.Store.UndoBeeperMergedCopies(t.Context(), "beeper-merged-unknown")
	require.Error(t, err)
	if !f.Store.IsPostgreSQL() {
		exec(`UPDATE conversations SET message_count=1 WHERE id=?`, copyConv)
		exec(`CREATE TRIGGER repair_stats_failure BEFORE UPDATE OF message_count ON conversations BEGIN SELECT RAISE(ABORT, 'injected failure'); END`)
		_, _, err = f.Store.ApplyBeeperMergedCopies(t.Context())
		require.Error(t, err)
		require.NoError(t, db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE deleted_at IS NULL`).Scan(&live))
		assert.Equal(t, 2, live)
		exec(`DROP TRIGGER repair_stats_failure`)
	}
	batch, n, err := f.Store.ApplyBeeperMergedCopies(t.Context())
	require.NoError(t, err)
	assert.NotEmpty(t, batch)
	assert.Equal(t, 1, n)
	var stats int64
	require.NoError(t, db.QueryRowContext(t.Context(), f.Store.Rebind(`SELECT message_count FROM conversations WHERE id=?`), copyConv).Scan(&stats))
	assert.Zero(t, stats)
	_, n, err = f.Store.ApplyBeeperMergedCopies(t.Context())
	require.NoError(t, err)
	assert.Zero(t, n)
	if !f.Store.IsPostgreSQL() {
		exec(`CREATE TRIGGER repair_undo_failure BEFORE UPDATE OF message_count ON conversations BEGIN SELECT RAISE(ABORT, 'injected failure'); END`)
		_, err = f.Store.UndoBeeperMergedCopies(t.Context(), batch)
		require.Error(t, err)
		require.NoError(t, db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE deleted_at IS NULL`).Scan(&live))
		assert.Equal(t, 1, live)
		exec(`DROP TRIGGER repair_undo_failure`)
	}
	n, err = f.Store.UndoBeeperMergedCopies(t.Context(), batch)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	require.NoError(t, db.QueryRowContext(t.Context(), f.Store.Rebind(`SELECT message_count FROM conversations WHERE id=?`), copyConv).Scan(&stats))
	assert.EqualValues(t, 1, stats)
	batch, n, err = f.Store.ApplyBeeperMergedCopies(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	_, err = f.Store.UndoBeeperMergedCopies(t.Context(), batch)
	require.NoError(t, err)
	exec(`INSERT INTO source_merge_archive_only_messages (message_id,original_source_message_id) VALUES (?, 'message')`, copyID)
	changed, err = f.Store.PreviewBeeperMergedCopies(t.Context())
	require.NoError(t, err)
	assert.Empty(t, changed.Hide)
	assert.Empty(t, changed.Keep)
	exec(`DELETE FROM source_merge_archive_only_messages WHERE message_id=?`, copyID)
	exec(`INSERT INTO source_settings (source_id,merged_into_source_id) SELECT id,? FROM sources WHERE identifier='other'`, f.Source.ID)
	changed, err = f.Store.PreviewBeeperMergedCopies(t.Context())
	require.NoError(t, err)
	assert.Empty(t, changed.Hide)
	assert.Empty(t, changed.Keep)
}

func TestBeeperMergedCopiesPaging(t *testing.T) {
	f := storetest.New(t)
	db := f.Store.DB()
	exec := func(q string, args ...any) {
		t.Helper()
		_, err := db.ExecContext(t.Context(), f.Store.Rebind(q), args...)
		require.NoError(t, err)
	}
	exec(`UPDATE sources SET source_type='beeper',identifier='owner' WHERE id=?`, f.Source.ID)
	exec(`UPDATE conversations SET source_conversation_id='container' WHERE id=?`, f.ConvID)
	sender := f.EnsureParticipant("paging@example.test", "Sender", "example.test")
	exec(`INSERT INTO participant_identifiers (participant_id,identifier_type,identifier_value) VALUES (?, 'beeper', '@sender:example.test')`, sender)
	exec(`INSERT INTO sources (source_type,identifier) VALUES ('beeper','other')`)
	exec(`INSERT INTO conversations (source_id,source_conversation_id,conversation_type) SELECT id,'container','direct_chat' FROM sources WHERE identifier='other'`)
	// Two rows per message cross several small page boundaries.
	for i := range 5 {
		msg := fmt.Sprintf("message-%03d", i)
		exec(`INSERT INTO messages (source_id,conversation_id,source_message_id,message_type,sender_id) SELECT s.id,c.id,?,'signal',? FROM sources s JOIN conversations c ON c.source_id=s.id WHERE s.source_type='beeper'`, msg, sender)
		raw := fmt.Sprintf(`{"id":%q,"accountID":"owner","chatID":"member","senderID":"@sender:example.test"}`, msg)
		exec(`INSERT INTO message_raw (message_id,raw_data,raw_format,compression) SELECT id,?,'beeper_json','none' FROM messages WHERE source_message_id=?`, []byte(raw), msg)
	}
	report, err := f.Store.PreviewBeeperMergedCopiesPageForTest(t.Context(), 3)
	require.NoError(t, err)
	require.Len(t, report.Hide, 5)
	assert.Empty(t, report.Keep)
	// A retained descendant keeps every candidate ancestor in the chain.
	for i := 1; i < 4; i++ {
		child := fmt.Sprintf("message-%03d", i)
		parent := fmt.Sprintf("message-%03d", i-1)
		exec(`UPDATE messages SET reply_to_message_id=(SELECT m.id FROM messages m JOIN sources s ON s.id=m.source_id WHERE s.identifier='other' AND m.source_message_id=?) WHERE source_message_id=?`, parent, child)
	}
	exec(`INSERT INTO messages (source_id,conversation_id,source_message_id,message_type,reply_to_message_id,deleted_from_source_at) SELECT m.source_id,m.conversation_id,'upstream-deleted','signal',m.id,CURRENT_TIMESTAMP FROM messages m JOIN sources s ON s.id=m.source_id WHERE s.identifier='other' AND m.source_message_id='message-003'`)
	report, err = f.Store.PreviewBeeperMergedCopiesPageForTest(t.Context(), 3)
	require.NoError(t, err)
	require.Len(t, report.Hide, 1)
	require.Len(t, report.Keep, 4)
	reasons := map[string]int{}
	for _, row := range report.Keep {
		reasons[row.Reason]++
	}
	assert.Equal(t, map[string]int{"reply_target": 4}, reasons)
	batch, count, err := f.Store.ApplyBeeperMergedCopies(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, count)
	purged, err := f.Store.DeleteDedupedBatchContext(t.Context(), batch)
	require.NoError(t, err)
	assert.EqualValues(t, 1, purged)
	var retained int
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE source_message_id='upstream-deleted' AND reply_to_message_id IS NOT NULL`).Scan(&retained))
	assert.Equal(t, 1, retained)
}

func TestBeeperMergedCopiesPolicyPersonAndTranscriptGuards(t *testing.T) {
	f := storetest.New(t)
	db := f.Store.DB()
	exec := func(q string, args ...any) {
		t.Helper()
		_, err := db.ExecContext(t.Context(), f.Store.Rebind(q), args...)
		require.NoError(t, err)
	}
	exec(`UPDATE sources SET source_type='beeper', identifier='owner' WHERE id=?`, f.Source.ID)
	exec(`UPDATE conversations SET source_conversation_id='container' WHERE id=?`, f.ConvID)
	ownerID := f.CreateMessage("message")
	ownerSender := f.EnsureParticipant("owner-peer@example.test", "Peer", "example.test")
	copySender := f.EnsureParticipant("other-peer@example.test", "Peer", "example.test")
	exec(`INSERT INTO participant_identifiers (participant_id,identifier_type,identifier_value) VALUES (?,'beeper',?)`, ownerSender, beeperidentity.Fallback("owner", "@peer:example.test"))
	exec(`INSERT INTO participant_identifiers (participant_id,identifier_type,identifier_value) VALUES (?,'beeper',?)`, copySender, beeperidentity.Fallback("other", "@peer:example.test"))
	exec(`UPDATE messages SET sender_id=? WHERE id=?`, ownerSender, ownerID)
	exec(`INSERT INTO sources (source_type,identifier) VALUES ('beeper','other')`)
	exec(`INSERT INTO conversations (source_id,source_conversation_id,conversation_type) SELECT id,'container','direct_chat' FROM sources WHERE identifier='other'`)
	var copyConv int64
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT c.id FROM conversations c JOIN sources s ON s.id=c.source_id WHERE s.identifier='other'`).Scan(&copyConv))
	exec(`INSERT INTO messages (source_id,conversation_id,source_message_id,message_type,sent_at,sender_id) SELECT s.id,?,'message','beeper',m.sent_at,? FROM sources s CROSS JOIN messages m WHERE s.identifier='other' AND m.id=?`, copyConv, copySender, ownerID)
	exec(`INSERT INTO message_raw (message_id,raw_data,raw_format,compression) SELECT id,?,'beeper_json','none' FROM messages WHERE source_message_id='message'`, []byte(`{"id":"message","accountID":"owner","chatID":"member","senderID":"@peer:example.test"}`))
	var copyID int64
	require.NoError(t, db.QueryRowContext(t.Context(), f.Store.Rebind(`SELECT id FROM messages WHERE conversation_id=?`), copyConv).Scan(&copyID))

	expectKeep := func(reason string) {
		t.Helper()
		report, err := f.Store.PreviewBeeperMergedCopies(t.Context())
		require.NoError(t, err)
		assert.Empty(t, report.Hide)
		require.Len(t, report.Keep, 1)
		assert.Equal(t, copyID, report.Keep[0].MessageID)
		assert.Equal(t, reason, report.Keep[0].Reason)
		_, n, err := f.Store.ApplyBeeperMergedCopies(t.Context())
		require.NoError(t, err)
		assert.Zero(t, n)
	}
	expectHide := func() {
		t.Helper()
		report, err := f.Store.PreviewBeeperMergedCopies(t.Context())
		require.NoError(t, err)
		require.Len(t, report.Hide, 1)
		assert.Equal(t, copyID, report.Hide[0].MessageID)
		assert.Empty(t, report.Keep)
	}

	// Distinct scoped sender participants with no person binding remain hideable.
	expectHide()

	// Matching current payloads can conceal earlier versions unique to the copy.
	const addHistory = `INSERT INTO message_raw_history (message_id,raw_data,raw_format,compression) VALUES (?,?,'beeper_json','none')`
	previous := []byte(`{"id":"message","text":"earlier"}`)
	exec(addHistory, copyID, previous)
	expectKeep("raw_history_mismatch")
	exec(addHistory, ownerID, previous)
	expectHide()

	// Conversation policy: hiding a copy must not downgrade visibility.
	exec(`INSERT INTO conversation_policy (conversation_id,effective_tier) VALUES (?,'full')`, copyConv)
	expectKeep("policy_tier_mismatch")
	exec(`INSERT INTO conversation_policy (conversation_id,effective_tier) VALUES (?,'cold')`, f.ConvID)
	expectKeep("policy_tier_mismatch")
	exec(`UPDATE conversation_policy SET effective_tier='stub' WHERE conversation_id=?`, f.ConvID)
	exec(`UPDATE conversation_policy SET effective_tier='cold' WHERE conversation_id=?`, copyConv)
	expectKeep("policy_tier_mismatch")
	exec(`UPDATE conversation_policy SET effective_tier='full' WHERE conversation_id=?`, f.ConvID)
	expectHide()
	exec(`UPDATE conversation_policy SET effective_tier='full' WHERE conversation_id=?`, copyConv)
	expectHide()

	// Person bindings: hiding a copy must not drop messages from a curated person.
	exec(`INSERT INTO persons (vcard_uid,display_name) VALUES ('uid-person-a','Person A'),('uid-person-b','Person B')`)
	var personA, personB int64
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT id FROM persons WHERE vcard_uid='uid-person-a'`).Scan(&personA))
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT id FROM persons WHERE vcard_uid='uid-person-b'`).Scan(&personB))
	exec(`INSERT INTO person_participants (person_id,participant_id) VALUES (?,?)`, personA, copySender)
	expectKeep("sender_person_mismatch")
	exec(`INSERT INTO person_participants (person_id,participant_id) VALUES (?,?)`, personB, ownerSender)
	expectKeep("sender_person_mismatch")
	exec(`UPDATE person_participants SET person_id=? WHERE participant_id=?`, personA, ownerSender)
	expectHide()
	exec(`DELETE FROM person_participants WHERE participant_id=?`, copySender)
	expectHide()

	// Voice transcripts: hiding a copy must not drop saved speech text.
	exec(`INSERT INTO voice_transcripts (message_id,attachment_id,vault_uid,source_id,source_version_id,content_version_id,transcript_text) VALUES (?,1,'v1','s1','sv1','cv1','dinner Thursday')`, copyID)
	expectKeep("transcripts_mismatch")
	exec(`INSERT INTO voice_transcripts (message_id,attachment_id,vault_uid,source_id,source_version_id,content_version_id,transcript_text) VALUES (?,2,'v1','s2','sv1','cv1','dinner Thursday')`, ownerID)
	expectHide()
	exec(`INSERT INTO voice_transcripts (message_id,attachment_id,vault_uid,source_id,source_version_id,content_version_id,transcript_text) VALUES (?,3,'v1','s1','sv2','cv2','dinner Thursday')`, copyID)
	expectKeep("transcripts_mismatch")
}
