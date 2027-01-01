package signalandroid

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/packstore"
	"go.kenn.io/msgvault/internal/attachmentstore"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/packcatalog"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/signalfixture"
)

func TestRerunAfterPackingKeepsMediaPacked(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st, dir, storage := testutil.NewTestStore(t), t.TempDir(), t.TempDir()
	signalfixture.Write(t, dir, signalfixture.Current, 0)
	runImport(t, st, dir, storage)
	var hash, storagePath string
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT content_hash, storage_path FROM attachments`).Scan(&hash, &storagePath))
	layout, err := packstore.NewLayout(storage, packstore.LayoutOptions{Staging: packstore.StagingSameDirectory})
	require.NoError(err)
	maintainer, err := packstore.NewMaintainer(packcatalog.New(st), layout, packstore.MaintainerOptions{})
	require.NoError(err)
	t.Cleanup(func() { require.NoError(maintainer.Close()) })
	stats, err := maintainer.Pack(t.Context(), packstore.PackOptions{})
	require.NoError(err)
	require.Equal(1, stats.BlobsPacked)
	require.NoFileExists(filepath.Join(storage, storagePath))

	summary := runImport(t, st, dir, storage)
	assert.Zero(summary.Errors)
	assert.Zero(summary.AttachmentsStored)
	assert.NoFileExists(filepath.Join(storage, storagePath))
	// Metadata changes also reuse the packed bytes.
	changeFixture(t, dir, `UPDATE attachment SET file_name = 'renamed.jpg' WHERE _id = 500`)
	summary = runImport(t, st, dir, storage)
	assert.Zero(summary.Errors)
	assert.Zero(summary.AttachmentsStored)
	assert.NoFileExists(filepath.Join(storage, storagePath))
	blobs, err := attachmentstore.New(packcatalog.New(st), storage)
	require.NoError(err)
	t.Cleanup(func() { require.NoError(blobs.Close()) })
	content, _, err := blobs.ReadBounded(hash, 100)
	require.NoError(err)
	assert.Equal("photo bytes", string(content))
}

func TestRerunRestoresMissingAttachmentFile(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st, dir, storage := testutil.NewTestStore(t), t.TempDir(), t.TempDir()
	signalfixture.Write(t, dir, signalfixture.Current, 0)
	runImport(t, st, dir, storage)
	var attachmentID int64
	var storagePath string
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id, storage_path FROM attachments`).Scan(&attachmentID, &storagePath))
	path := filepath.Join(storage, storagePath)
	require.NoError(os.Remove(path))

	summary := runImport(t, st, dir, storage)
	assert.Zero(summary.Errors)
	assert.Equal(int64(1), summary.AttachmentsStored)
	content, err := os.ReadFile(path)
	require.NoError(err)
	assert.Equal("photo bytes", string(content))
	assert.Equal(1, countRows(t, st, `SELECT COUNT(*) FROM attachments`))
	assert.Equal(1, countRows(t, st, `SELECT COUNT(*) FROM attachments WHERE id = ?`, attachmentID))
	assert.Zero(runImport(t, st, dir, storage).AttachmentsStored)
}

func TestRerunCountsOnlyNewEdits(t *testing.T) {
	assert := assert.New(t)
	st, dir, storage := testutil.NewTestStore(t), t.TempDir(), t.TempDir()
	signalfixture.Write(t, dir, signalfixture.Current, 0)
	assert.Equal(int64(1), runImport(t, st, dir, storage).MessagesEdited)
	assert.Zero(runImport(t, st, dir, storage).MessagesEdited)
	changeFixture(t, dir, `UPDATE message SET date_sent = date_sent + 1000, body = 'Another draft' WHERE _id = 106`)
	assert.Equal(int64(1), runImport(t, st, dir, storage).MessagesEdited)
	assert.Equal("Another draft", importedMessages(t, st)["signal:aci:"+signalfixture.AliceACI+":self:"+ms(signalfixture.TEditOld)].body)
	assert.Zero(runImport(t, st, dir, storage).MessagesEdited)
}

func TestCheckpointWriteFailureFailsImport(t *testing.T) {
	for _, stage := range []string{"batch", "final", "stats"} {
		t.Run(stage, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			st, dir := testutil.NewSQLiteTestStore(t), t.TempDir()
			path := signalfixture.Write(t, dir, signalfixture.Current, 0)
			if stage == "final" {
				changeFixture(t, dir, `DELETE FROM reaction`, `DELETE FROM thread`)
			}
			wantError := "checkpoint failure"
			trigger := `CREATE TRIGGER fail_checkpoint BEFORE UPDATE OF cursor_before ON sync_runs WHEN NEW.messages_processed <= 1 BEGIN SELECT RAISE(ABORT, 'checkpoint failure'); END`
			if stage == "stats" {
				wantError = "stats failure"
				trigger = `CREATE TRIGGER fail_stats BEFORE UPDATE OF message_count ON conversations BEGIN SELECT RAISE(ABORT, 'stats failure'); END`
			}
			_, err := st.DB().ExecContext(t.Context(), trigger)
			require.NoError(err)
			opts := DefaultOptions()
			opts.Phone, opts.AttachmentFilesDir, opts.AttachmentsDir = signalfixture.OwnPhone, dir, t.TempDir()
			opts.BatchSize = 1

			summary, err := NewImporter(st, nil).Import(t.Context(), path, opts)
			require.ErrorContains(err, wantError)
			if stage == "batch" {
				assert.Equal(int64(1), summary.MessagesProcessed)
			}
			var status, errorMessage string
			require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT status, error_message FROM sync_runs`).Scan(&status, &errorMessage))
			assert.Equal("failed", status)
			assert.Contains(errorMessage, wantError)
		})
	}
}

func TestFailedWriteCounts(t *testing.T) {
	assert := assert.New(t)
	st, dir := testutil.NewSQLiteTestStore(t), t.TempDir()
	signalfixture.Write(t, dir, signalfixture.Current, 0)
	_, err := st.DB().ExecContext(t.Context(), `CREATE TRIGGER fail_carol BEFORE INSERT ON messages WHEN NEW.snippet = 'Carol here' BEGIN SELECT RAISE(ABORT, 'message failure'); END`)
	require.NoError(t, err)
	summary := runImport(t, st, dir, t.TempDir())
	assert.Equal(int64(1), summary.Errors)
	assert.Equal(int64(1), summary.AttachmentsFound)
	assert.Zero(summary.AttachmentsMissing)
	assert.Equal(int64(1), summary.AttachmentsStored)
}

func TestCurrentDeletedMessageIsSkipped(t *testing.T) {
	st := testutil.NewTestStore(t)
	dir := t.TempDir()
	signalfixture.Write(t, dir, signalfixture.Current, 0)
	changeFixture(t, dir, `UPDATE message SET deleted_by = from_recipient_id, remote_deleted = 0 WHERE _id = 300`)
	summary := runImport(t, st, dir, t.TempDir())
	assert.Equal(t, int64(6), summary.MessagesAdded)
	assert.Equal(t, int64(4), summary.MessagesSkipped)
	assert.Equal(t, 6, countRows(t, st, `SELECT COUNT(*) FROM messages`))
	assert.Zero(t, countRows(t, st, `SELECT COUNT(*) FROM messages WHERE snippet = 'Carol here' OR source_message_id = ?`,
		"signal:aci:"+signalfixture.CarolACI+":peer:"+ms(signalfixture.TCarol)))
}

func assertSignalMessageState(t *testing.T, st *store.Store, id int64, deleted bool, text string) {
	t.Helper()
	var marked bool
	var snippet string
	var size int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT deleted_from_source_at IS NOT NULL, COALESCE(snippet, ''), size_estimate
		FROM messages WHERE id = ?`), id).Scan(&marked, &snippet, &size))
	body, err := st.GetMessageBodyText(t.Context(), id)
	require.NoError(t, err)
	assert.Equal(t, deleted, marked)
	assert.Equal(t, text, body)
	assert.Equal(t, text, snippet)
	assert.Equal(t, len(text), size)
}

func TestReimportRemoteDeletedMessage(t *testing.T) {
	// Only the body keeps long text; the raw record holds Signal's short preview.
	const longText = "Hi @Alice Example, look archivedsuffix\n\nBeach"
	for _, tc := range []struct {
		name    string
		layout  signalfixture.Layout
		mark    string
		aciOnly bool
	}{
		{"current", signalfixture.Current, "deleted_by = from_recipient_id", false},
		{"v215", signalfixture.V215, "remote_deleted = 1", false},
		{"former member with ACI only", signalfixture.Current, "deleted_by = from_recipient_id", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			st, dir, storage := testutil.NewTestStore(t), t.TempDir(), t.TempDir()
			signalfixture.Write(t, dir, tc.layout, 0)
			changeFixture(t, dir, `DELETE FROM thread WHERE _id <> 11`,
				`UPDATE recipient SET aci = NULL, e164 = '+15555550102' WHERE _id = 3`,
				`INSERT INTO attachment (_id, message_id, content_type) VALUES (503, 200, 'text/x-signal-plain')`)
			longTextFile := filepath.Join(dir, "Attachment_503_-1.bin")
			require.NoError(os.WriteFile(longTextFile, []byte("Hi \uFFFC, look archivedsuffix"), 0o600))
			require.Equal(int64(1), runImport(t, st, dir, storage).MessagesAdded)
			var id int64
			require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages`).Scan(&id))
			_, raw, err := st.GetMessageBodyAndRawContext(t.Context(), id)
			require.NoError(err)
			require.NotEmpty(raw)
			require.NotContains(string(raw), "archivedsuffix")
			assertSignalMessageState(t, st, id, false, longText)

			// Only the unsend links the former member's phone number to their ACI.
			unsent := t.TempDir()
			signalfixture.Write(t, unsent, tc.layout, 0)
			changeFixture(t, unsent, `DELETE FROM thread WHERE _id <> 11`,
				`DELETE FROM group_membership WHERE recipient_id = 3`,
				`UPDATE recipient SET e164 = '+15555550102' WHERE _id = 3`,
				`UPDATE message SET body = NULL, `+tc.mark+` WHERE _id = 200`,
				`DELETE FROM reaction`, `DELETE FROM attachment`)
			for range 2 {
				summary := runImport(t, st, unsent, storage)
				assert.Zero(summary.Errors)
				assert.Zero(summary.MessagesAdded)
				assert.Equal(int64(1), summary.MessagesUpdated)
				assertSignalMessageState(t, st, id, true, longText)
			}
			_, retained, err := st.GetMessageBodyAndRawContext(t.Context(), id)
			require.NoError(err)
			assert.Equal(raw, retained)
			assert.Equal(1, countRows(t, st, `SELECT COUNT(*) FROM reactions WHERE message_id = ?`, id))
			assert.Equal(1, countRows(t, st, `SELECT COUNT(*) FROM attachments WHERE message_id = ?`, id))

			if tc.aciOnly {
				changeFixture(t, dir, `DELETE FROM group_membership WHERE recipient_id = 3`,
					`UPDATE recipient SET aci = '`+signalfixture.BobACI+`', e164 = NULL WHERE _id = 3`)
			}
			// Replaying an older backup must not un-delete the message or
			// overwrite the archived long text even without the long-text file.
			require.NoError(os.Remove(longTextFile))
			summary := runImport(t, st, dir, storage)
			assert.Zero(summary.Errors)
			assert.Zero(summary.MessagesAdded)
			assert.Zero(summary.MessagesUpdated)
			assert.Equal(int64(2), summary.MessagesSkipped)
			assert.Equal(1, countRows(t, st, `SELECT COUNT(*) FROM messages`))
			assertSignalMessageState(t, st, id, true, longText)
		})
	}
}

func TestRemoteDeletionMissingDeletedBy(t *testing.T) {
	require := require.New(t)
	st, dir, storage := testutil.NewTestStore(t), t.TempDir(), t.TempDir()
	path := signalfixture.Write(t, dir, signalfixture.Current, 0)
	changeFixture(t, dir, `DELETE FROM thread WHERE _id <> 12`)
	require.Equal(int64(1), runImport(t, st, dir, storage).MessagesAdded)
	var id int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages`).Scan(&id))
	changeFixture(t, dir, `UPDATE message SET deleted_by = from_recipient_id, body = NULL WHERE _id = 300`)
	require.Equal(int64(1), runImport(t, st, dir, storage).MessagesUpdated)
	assertSignalMessageState(t, st, id, true, "Carol here")

	// V331 still has remote_deleted = 0, but only deleted_by records unsends since V302.
	changeFixture(t, dir, `ALTER TABLE message DROP COLUMN deleted_by`)
	opts := DefaultOptions()
	opts.Phone, opts.AttachmentFilesDir, opts.AttachmentsDir = signalfixture.OwnPhone, dir, storage
	_, err := NewImporter(st, nil).Import(t.Context(), path, opts)
	require.ErrorIs(err, ErrUnsupportedDatabase)
	assertSignalMessageState(t, st, id, true, "Carol here")
}

// archivedGroupText is the body the fixture's group message is archived with.
const archivedGroupText = "Hi @Alice Example, look\n\nBeach"

func archivePhoneGroupMessage(t *testing.T, st *store.Store, dir, storage string) (int64, string) {
	t.Helper()
	signalfixture.Write(t, dir, signalfixture.Current, 0)
	changeFixture(t, dir, `DELETE FROM thread WHERE _id <> 11`,
		`UPDATE recipient SET aci = NULL, e164 = '+15555550102' WHERE _id = 3`)
	require.Equal(t, int64(1), runImport(t, st, dir, storage).MessagesAdded)
	key := "signal:group:" + signalfixture.GroupB64 + ":tel:+15555550102:" + ms(signalfixture.TGroup)
	var id int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT id FROM messages WHERE source_message_id = ?`), key).Scan(&id))
	return id, key
}

func TestRemoteDeletionAliasBindFailure(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st, dir, storage := testutil.NewSQLiteTestStore(t), t.TempDir(), t.TempDir()
	id, _ := archivePhoneGroupMessage(t, st, dir, storage)

	// Only the unsend identifies the former member. A later message shares its batch.
	changeFixture(t, dir, `DELETE FROM group_membership WHERE recipient_id = 3`,
		`UPDATE recipient SET aci = '`+signalfixture.BobACI+`' WHERE _id = 3`,
		`UPDATE message SET deleted_by = from_recipient_id, body = NULL WHERE _id = 200`,
		`UPDATE message SET type = `+ms(signalfixture.TypeOutgoing)+`, body = 'Later message' WHERE _id = 201`)
	_, err := st.DB().ExecContext(t.Context(), `CREATE TRIGGER fail_bind BEFORE INSERT ON participant_identifiers
		WHEN NEW.identifier_value = '`+signalfixture.BobACI+`' BEGIN SELECT RAISE(ABORT, 'alias bind failure'); END`)
	require.NoError(err)
	summary := runImport(t, st, dir, storage)
	assert.Equal(int64(1), summary.Errors)
	assertSignalMessageState(t, st, id, true, archivedGroupText)
	assert.Equal(1, countRows(t, st, `SELECT COUNT(*) FROM messages WHERE snippet = 'Later message'`))
}

func TestRemoteDeletionPNIOnlyGroupAuthor(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st, dir, storage := testutil.NewTestStore(t), t.TempDir(), t.TempDir()
	signalfixture.Write(t, dir, signalfixture.Current, 0)
	changeFixture(t, dir, `DELETE FROM thread WHERE _id <> 11`,
		`UPDATE recipient SET pni = 'PNI:`+signalfixture.DanaPNI+`' WHERE _id = 3`)
	require.Equal(int64(1), runImport(t, st, dir, storage).MessagesAdded)

	// The archived PNI belongs to this sender and maps to exactly one ACI.
	pid, _, err := st.ParticipantByIdentifierContext(t.Context(), PNIIdentifierType, signalfixture.DanaPNI)
	require.NoError(err)
	require.NotZero(pid)
	key := "signal:group:" + signalfixture.GroupB64 + ":" + signalfixture.BobACI + ":" + ms(signalfixture.TGroup)
	var id int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT id FROM messages WHERE sender_id = ? AND source_message_id = ?`), pid, key).Scan(&id))

	changeFixture(t, dir, `UPDATE recipient SET aci = NULL WHERE _id = 3`,
		`UPDATE message SET deleted_by = from_recipient_id, body = NULL WHERE _id = 200`,
		`DELETE FROM mention`, `DELETE FROM attachment`)
	assert.Equal(int64(1), runImport(t, st, dir, storage).MessagesUpdated)
	assertSignalMessageState(t, st, id, true, archivedGroupText)

	// Replaying an older backup with a live copy must keep the deletion mark
	// and archived text without inserting a duplicate.
	changeFixture(t, dir, `UPDATE message SET deleted_by = NULL, body = 'Older live copy' WHERE _id = 200`)
	summary := runImport(t, st, dir, storage)
	assert.Zero(summary.MessagesAdded)
	assert.Zero(summary.MessagesUpdated)
	assert.Equal(int64(2), summary.MessagesSkipped)
	assert.Equal(1, countRows(t, st, `SELECT COUNT(*) FROM messages`))
	assert.Equal(1, countRows(t, st, `SELECT COUNT(*) FROM messages WHERE id = ? AND source_message_id = ? AND sender_id = ?`, id, key, pid))
	assertSignalMessageState(t, st, id, true, archivedGroupText)

	// With two ACIs on the participant, a PNI no longer identifies the author
	// for a live message that gets deleted.
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET deleted_from_source_at = NULL WHERE id = ?`), id)
	require.NoError(err)
	require.NoError(st.SetParticipantIdentifierContext(t.Context(), pid, ACIIdentifierType, "0f0f0f0f-0000-4000-8000-000000000008"))
	changeFixture(t, dir, `UPDATE message SET deleted_by = from_recipient_id, body = NULL WHERE _id = 200`)
	assert.Zero(runImport(t, st, dir, storage).MessagesUpdated)
	assertSignalMessageState(t, st, id, false, archivedGroupText)
}

func TestRemoteDeletionPhoneImportPNIOnlyReplayKeepsDeletion(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st, dir, storage := testutil.NewTestStore(t), t.TempDir(), t.TempDir()
	id, phoneKey := archivePhoneGroupMessage(t, st, dir, storage)

	// Unsend links the phone-based participant to a single ACI and PNI while
	// keeping the phone-based message key.
	changeFixture(t, dir,
		`UPDATE recipient SET aci = '`+signalfixture.BobACI+`', pni = 'PNI:`+signalfixture.DanaPNI+`' WHERE _id = 3`,
		`UPDATE message SET deleted_by = from_recipient_id, body = NULL WHERE _id = 200`,
		`DELETE FROM mention`, `DELETE FROM attachment`)
	require.Equal(int64(1), runImport(t, st, dir, storage).MessagesUpdated)
	assertSignalMessageState(t, st, id, true, archivedGroupText)
	require.Equal(1, countRows(t, st, `SELECT COUNT(*) FROM messages WHERE id = ? AND source_message_id = ?`, id, phoneKey))

	// A PNI-only older backup must match the retained phone-based message ID
	// through the uniquely matched ACI rather than inserting a duplicate, and
	// must keep the message deleted.
	changeFixture(t, dir,
		`UPDATE recipient SET aci = NULL, e164 = NULL, pni = 'PNI:`+signalfixture.DanaPNI+`' WHERE _id = 3`,
		`UPDATE message SET deleted_by = NULL, body = 'Older copy via PNI' WHERE _id = 200`)
	summary := runImport(t, st, dir, storage)
	assert.Zero(summary.MessagesAdded)
	assert.Zero(summary.MessagesUpdated)
	assert.Equal(int64(2), summary.MessagesSkipped)
	assert.Equal(1, countRows(t, st, `SELECT COUNT(*) FROM messages`))
	assertSignalMessageState(t, st, id, true, archivedGroupText)
}

func TestRemoteDeletionPreferredMatchLinksPNIForFormerMember(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st, dir, storage := testutil.NewTestStore(t), t.TempDir(), t.TempDir()
	signalfixture.Write(t, dir, signalfixture.Current, 0)
	changeFixture(t, dir, `DELETE FROM thread WHERE _id <> 11`,
		`UPDATE recipient SET pni = NULL, e164 = NULL WHERE _id = 3`)
	require.Equal(int64(1), runImport(t, st, dir, storage).MessagesAdded)

	key := "signal:group:" + signalfixture.GroupB64 + ":" + signalfixture.BobACI + ":" + ms(signalfixture.TGroup)
	var id int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT id FROM messages WHERE source_message_id = ?`), key).Scan(&id))

	// Former group member appears only on the deleted message, whose key already
	// matches preferredID (the ACI key). Deletion must still bind their PNI.
	changeFixture(t, dir,
		`DELETE FROM group_membership WHERE recipient_id = 3`,
		`UPDATE recipient SET pni = 'PNI:`+signalfixture.DanaPNI+`' WHERE _id = 3`,
		`UPDATE message SET deleted_by = from_recipient_id, body = NULL WHERE _id = 200`,
		`DELETE FROM mention`, `DELETE FROM attachment`)
	assert.Equal(int64(1), runImport(t, st, dir, storage).MessagesUpdated)
	assertSignalMessageState(t, st, id, true, archivedGroupText)

	pniPID, _, err := st.ParticipantByIdentifierContext(t.Context(), PNIIdentifierType, signalfixture.DanaPNI)
	require.NoError(err)
	require.NotZero(pniPID)

	// Replaying an older PNI-only backup must match the original message
	// without inserting a duplicate and keep it deleted.
	changeFixture(t, dir,
		`UPDATE recipient SET aci = NULL, e164 = NULL, pni = 'PNI:`+signalfixture.DanaPNI+`' WHERE _id = 3`,
		`UPDATE message SET deleted_by = NULL, body = 'Older former member' WHERE _id = 200`)
	summary := runImport(t, st, dir, storage)
	assert.Zero(summary.MessagesAdded)
	assert.Zero(summary.MessagesUpdated)
	assert.Equal(int64(2), summary.MessagesSkipped)
	assert.Equal(1, countRows(t, st, `SELECT COUNT(*) FROM messages`))
	assert.Equal(1, countRows(t, st, `SELECT COUNT(*) FROM messages WHERE id = ? AND source_message_id = ?`, id, key))
	assertSignalMessageState(t, st, id, true, archivedGroupText)
}

func TestOlderBackupDoesNotRestoreSupersededEditOrPreview(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st, storage := testutil.NewTestStore(t), t.TempDir()

	// Backup 1 (older): original revision with venue link and preview attachment.
	older := t.TempDir()
	signalfixture.Write(t, older, signalfixture.Current, 0)
	changeFixture(t, older,
		`DELETE FROM thread WHERE _id <> 10`,
		`DELETE FROM message WHERE _id <> 100`,
		`ALTER TABLE message ADD COLUMN link_previews TEXT`,
		`UPDATE message SET body = 'Venue at https://example.org/hall', link_previews = '[{"attachmentId":{"rowId":599}}]' WHERE _id = 100`,
		`INSERT INTO attachment (_id, message_id, content_type, file_name) VALUES (599, 100, 'image/jpeg', 'preview.jpg')`)
	require.NoError(os.WriteFile(filepath.Join(older, "Attachment_599_-1.bin"), []byte("preview image bytes"), 0o600))
	require.Equal(int64(1), runImport(t, st, older, storage).MessagesAdded)

	// Backup 2 (newer): revision 2 edits text to "Venue cancelled" with no preview.
	newer := t.TempDir()
	signalfixture.Write(t, newer, signalfixture.Current, 0)
	changeFixture(t, newer,
		`DELETE FROM thread WHERE _id <> 10`,
		`DELETE FROM message WHERE _id <> 100`,
		`UPDATE message SET latest_revision_id = 109, body = 'Venue at https://example.org/hall' WHERE _id = 100`,
		`INSERT INTO message (_id, date_sent, date_received, thread_id, from_recipient_id, to_recipient_id, type, body, original_message_id, latest_revision_id)
		 VALUES (109, 1700000999000, 1700000999001, 10, 2, 1, `+ms(signalfixture.TypeIncoming)+`, 'Venue cancelled', 100, NULL)`)
	require.Equal(int64(1), runImport(t, st, newer, storage).MessagesUpdated)

	var id int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages`).Scan(&id))
	assertSignalMessageState(t, st, id, false, "Venue cancelled")
	assert.Zero(countRows(t, st, `SELECT COUNT(*) FROM attachments WHERE message_id = ?`, id))

	// Replaying the older backup must keep revision 2's text, FTS entry, and absent preview.
	replay := runImport(t, st, older, storage)
	assert.Zero(replay.Errors)
	assert.Zero(replay.MessagesAdded)
	assert.Zero(replay.MessagesUpdated)
	assert.Equal(int64(1), replay.MessagesSkipped)
	assertSignalMessageState(t, st, id, false, "Venue cancelled")
	assert.Zero(countRows(t, st, `SELECT COUNT(*) FROM attachments WHERE message_id = ?`, id))

	_, cancelledHits, err := st.SearchMessagesContext(t.Context(), "cancelled", 0, 10)
	require.NoError(err)
	assert.EqualValues(1, cancelledHits)
	_, hallHits, err := st.SearchMessagesContext(t.Context(), "hall", 0, 10)
	require.NoError(err)
	assert.Zero(hallHits)
}

func TestPhoneTakeoverDoesNotMergeDistinctContacts(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st, storage := testutil.NewTestStore(t), t.TempDir()

	// Bob exists in the archive from another source (e.g. SMS) with his own phone number.
	const bobPhone = "+15555550188"
	bobPID, err := st.EnsureParticipantByPhone(t.Context(), bobPhone, "Bob SMS", "sms")
	require.NoError(err)
	smsSource, err := st.GetOrCreateSourceContext(t.Context(), "sms", "+15555550100")
	require.NoError(err)
	smsConvID, err := st.EnsureConversationWithTypeContext(t.Context(), smsSource.ID, "sms:bob", "direct_chat", "Bob SMS")
	require.NoError(err)
	_, err = st.PersistMessageContext(t.Context(), &store.MessagePersistData{
		Message: &store.Message{
			SourceID:        smsSource.ID,
			ConversationID:  smsConvID,
			SourceMessageID: "sms-bob-1",
			MessageType:     "sms",
			SenderID:        sql.NullInt64{Int64: bobPID, Valid: true},
		},
		BodyText: sql.NullString{String: "Bob earlier SMS", Valid: true},
	})
	require.NoError(err)

	// Ann is imported from Signal backup 1 with her original phone number and ACI.
	first := t.TempDir()
	signalfixture.Write(t, first, signalfixture.Current, 0)
	changeFixture(t, first, `DELETE FROM thread WHERE _id <> 10`, `DELETE FROM message WHERE _id <> 100`)
	require.Equal(int64(1), runImport(t, st, first, storage).MessagesAdded)

	annPID, _, err := st.ParticipantByIdentifierContext(t.Context(), ACIIdentifierType, signalfixture.AliceACI)
	require.NoError(err)
	require.NotZero(annPID)
	require.NotEqual(bobPID, annPID)

	// Later Ann takes over Bob's old phone number and a newer Signal backup is imported.
	second := t.TempDir()
	signalfixture.Write(t, second, signalfixture.Current, 0)
	changeFixture(t, second,
		`DELETE FROM thread WHERE _id <> 10`,
		`DELETE FROM message WHERE _id <> 100`,
		`UPDATE recipient SET e164 = '`+bobPhone+`' WHERE _id = 2`,
		`INSERT INTO message (_id, date_sent, date_received, thread_id, from_recipient_id, to_recipient_id, type, body)
		 VALUES (108, 1700000800000, 1700000800001, 10, 2, 1, `+ms(signalfixture.TypeIncoming)+`, 'Ann on new phone')`)
	require.Equal(int64(1), runImport(t, st, second, storage).MessagesAdded)

	// Both contacts must remain separate with their own names and message histories.
	var bobName, annName string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT display_name FROM participants WHERE id = ?`), bobPID).Scan(&bobName))
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT display_name FROM participants WHERE id = ?`), annPID).Scan(&annName))
	assert.Equal("Bob SMS", bobName)
	assert.Equal("Alice Example", annName)

	var smsSender, annOldSender, annNewSender int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT sender_id FROM messages WHERE source_message_id = 'sms-bob-1'`).Scan(&smsSender))
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT sender_id FROM messages WHERE source_message_id = ?`), "signal:aci:"+signalfixture.AliceACI+":peer:"+ms(signalfixture.TAlice1)).Scan(&annOldSender))
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT sender_id FROM messages WHERE source_message_id = ?`), "signal:aci:"+signalfixture.AliceACI+":peer:1700000800000").Scan(&annNewSender))
	assert.Equal(bobPID, smsSender)
	assert.Equal(annPID, annOldSender)
	assert.Equal(annPID, annNewSender)

	// Re-importing the newer backup stays idempotent and keeps both contacts separate.
	replay := runImport(t, st, second, storage)
	assert.Zero(replay.MessagesAdded)
	assert.Equal(2, countRows(t, st, `SELECT COUNT(*) FROM participants WHERE id IN (?, ?)`, bobPID, annPID))
}

func TestImportPollOptions(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st, dir, storage := testutil.NewTestStore(t), t.TempDir(), t.TempDir()
	signalfixture.Write(t, dir, signalfixture.Current, 0)
	changeFixture(t, dir,
		`DELETE FROM thread WHERE _id <> 10`,
		`DELETE FROM message WHERE _id <> 100`,
		`UPDATE message SET body = 'Where shall we eat?' WHERE _id = 100`,
		`CREATE TABLE poll (_id INTEGER PRIMARY KEY, message_id INTEGER NOT NULL, question TEXT)`,
		`CREATE TABLE poll_option (_id INTEGER PRIMARY KEY, poll_id INTEGER NOT NULL, option_text TEXT NOT NULL, option_order INTEGER NOT NULL)`,
		`INSERT INTO poll (_id, message_id, question) VALUES (1, 100, 'Where shall we eat?')`,
		`INSERT INTO poll_option (_id, poll_id, option_text, option_order) VALUES (11, 1, 'Sakura', 1), (10, 1, 'Luigi', 0)`)

	summary := runImport(t, st, dir, storage)
	require.Zero(summary.Errors)
	require.Equal(int64(1), summary.MessagesAdded)

	var id int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages`).Scan(&id))
	body, err := st.GetMessageBodyText(t.Context(), id)
	require.NoError(err)
	assert.Equal("Where shall we eat?\n- Luigi\n- Sakura", body)

	_, hits, err := st.SearchMessagesContext(t.Context(), "Sakura", 0, 10)
	require.NoError(err)
	assert.EqualValues(1, hits)
}

func TestRerunPreservesGroupRecipients(t *testing.T) {
	for _, stage := range []string{"participant write", "roster read", "changed membership"} {
		t.Run(stage, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			st, dir, storage := testutil.NewSQLiteTestStore(t), t.TempDir(), t.TempDir()
			path := signalfixture.Write(t, dir, signalfixture.Current, 0)
			changeFixture(t, dir, `DELETE FROM thread WHERE _id <> 11`, `DELETE FROM message WHERE thread_id = 11 AND _id <> 200`, `DELETE FROM reaction`)
			opts := DefaultOptions()
			opts.Phone, opts.AttachmentFilesDir, opts.AttachmentsDir = signalfixture.OwnPhone, dir, storage
			switch stage {
			case "participant write":
				_, err := st.DB().ExecContext(t.Context(), `CREATE TRIGGER fail_group_member BEFORE INSERT ON participants WHEN NEW.phone_number = '+15555550101' BEGIN SELECT RAISE(ABORT, 'participant failure'); END`)
				require.NoError(err)
				summary := runImport(t, st, dir, storage)
				assert.Positive(summary.Errors)
				assert.Zero(countRows(t, st, `SELECT COUNT(*) FROM messages`), "leave the message unarchived until its recipients can be written")
				_, err = st.DB().ExecContext(t.Context(), `DROP TRIGGER fail_group_member`)
				require.NoError(err)
			case "roster read":
				summary, err := NewImporter(st, onStartProgress{onStart: func() {
					changeFixture(t, dir, `ALTER TABLE group_membership RENAME TO unreadable_membership`)
				}}).Import(t.Context(), path, opts)
				require.NoError(err)
				assert.Equal(int64(1), summary.Errors)
				assert.Zero(countRows(t, st, `SELECT COUNT(*) FROM messages`), "leave the chat's messages unarchived until its roster can be read")
				_, items := testutil.LatestImportErrors(t, st, summary.SourceID)
				require.Len(items, 1)
				assert.Contains(items[0], "Example Group: query group membership:")
				changeFixture(t, dir, `ALTER TABLE unreadable_membership RENAME TO group_membership`)
			case "changed membership":
				changeFixture(t, dir,
					`INSERT INTO recipient (_id, pni) VALUES (7, '0f0f0f0f-0000-4000-8000-000000000007')`,
					`INSERT INTO recipient (_id) VALUES (8)`,
					`INSERT INTO group_membership (group_id, recipient_id) SELECT group_id, 7 FROM group_membership WHERE recipient_id = 2`,
					`INSERT INTO group_membership (group_id, recipient_id) SELECT group_id, 8 FROM group_membership WHERE recipient_id = 2`)
				runImport(t, st, dir, storage)
				changeFixture(t, dir, `UPDATE group_membership SET recipient_id = 4 WHERE recipient_id = 2`)
			}
			summary := runImport(t, st, dir, storage)
			assert.Zero(summary.Errors)
			if stage == "roster read" {
				assert.Equal(int64(1), summary.MessagesAdded)
			}
			assert.ElementsMatch([]string{signalfixture.OwnPhone, signalfixture.AlicePhone}, groupRecipientPhones(t, st))
			if stage == "changed membership" {
				pniPID, _, err := st.ParticipantByIdentifierContext(t.Context(), PNIIdentifierType, "0f0f0f0f-0000-4000-8000-000000000007")
				require.NoError(err)
				require.NotZero(pniPID)
				assert.Equal(1, countRows(t, st, `
					SELECT COUNT(*) FROM message_recipients mr
					JOIN messages m ON m.id = mr.message_id
					WHERE mr.recipient_type = 'to' AND mr.participant_id = ? AND m.source_message_id = ?`,
					pniPID, "signal:group:"+signalfixture.GroupB64+":"+signalfixture.BobACI+":"+ms(signalfixture.TGroup)))
			}
		})
	}
}

func TestPostCommitReconcileFailureStillCountsUpdate(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st, dir, storage := testutil.NewSQLiteTestStore(t), t.TempDir(), t.TempDir()
	signalfixture.Write(t, dir, signalfixture.Current, 0)
	runImport(t, st, dir, storage)

	// Removing attachment 500 causes reconcileAttachments to delete the obsolete row;
	// fail that delete after PersistMessageContext commits the body update.
	changeFixture(t, dir,
		`UPDATE message SET body = 'Updated group text' WHERE _id = 200`,
		`DELETE FROM attachment WHERE _id = 500`)
	_, err := st.DB().ExecContext(t.Context(), `CREATE TRIGGER fail_attachment_delete BEFORE DELETE ON attachments BEGIN SELECT RAISE(ABORT, 'reconcile failure'); END`)
	require.NoError(err)

	summary := runImport(t, st, dir, storage)
	assert.Equal(int64(1), summary.Errors)
	assert.Equal(int64(7), summary.MessagesUpdated, "committed update must still be counted when post-commit attachment cleanup fails")
	id := "signal:group:" + signalfixture.GroupB64 + ":" + signalfixture.BobACI + ":" + ms(signalfixture.TGroup)
	assert.Equal("Updated group text", importedMessages(t, st)[id].body)
}

func TestEmailBackedACIDoesNotAbsorbPhonePNIOwner(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st, storage := testutil.NewTestStore(t), t.TempDir()

	// Alice already exists via email and Signal ACI (no phone).
	alicePID, err := st.EnsureParticipantContext(t.Context(), "alice@example.com", "Alice Email", "")
	require.NoError(err)
	require.NoError(st.SetParticipantIdentifierContext(t.Context(), alicePID, ACIIdentifierType, signalfixture.AliceACI))

	// Bob owns the phone number and PNI, with no ACI.
	const bobPhone = "+15555550188"
	const bobPNI = "0f0f0f0f-0000-4000-8000-000000000088"
	bobPID, err := st.EnsureParticipantByPhone(t.Context(), bobPhone, "Bob Phone", "sms")
	require.NoError(err)
	require.NoError(st.SetParticipantIdentifierContext(t.Context(), bobPID, PNIIdentifierType, bobPNI))

	dir := t.TempDir()
	signalfixture.Write(t, dir, signalfixture.Current, 0)
	changeFixture(t, dir,
		`DELETE FROM thread WHERE _id <> 10`,
		`DELETE FROM message WHERE _id <> 100`,
		`UPDATE recipient SET e164 = '`+bobPhone+`', pni = '`+bobPNI+`' WHERE _id = 2`)
	summary := runImport(t, st, dir, storage)
	require.Zero(summary.Errors)
	assert.Equal(int64(1), summary.MessagesAdded)

	// Both contacts must remain separate.
	assert.Equal(2, countRows(t, st, `SELECT COUNT(*) FROM participants WHERE id IN (?, ?)`, alicePID, bobPID))
	var bobName string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT display_name FROM participants WHERE id = ?`), bobPID).Scan(&bobName))
	assert.Equal("Bob Phone", bobName)
}

func TestPhoneKeyedGroupMessageGainsACIEditDeleteNoDuplicate(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st, storage := testutil.NewTestStore(t), t.TempDir()

	// Backup 1: phone-only author (no ACI/PNI) sends a group message.
	const bobPhone = "+15555550102"
	b1 := t.TempDir()
	signalfixture.Write(t, b1, signalfixture.Current, 0)
	changeFixture(t, b1,
		`DELETE FROM thread WHERE _id <> 11`,
		`DELETE FROM message WHERE thread_id = 11 AND _id <> 200`,
		`DELETE FROM attachment`,
		`DELETE FROM reaction`,
		`UPDATE recipient SET e164 = '`+bobPhone+`', aci = NULL, pni = NULL WHERE _id = 3`,
		`UPDATE message SET body = 'Original group line' WHERE _id = 200`)
	require.Equal(int64(1), runImport(t, st, b1, storage).MessagesAdded)

	// Backup 2: author gains ACI and edits the message.
	b2 := t.TempDir()
	signalfixture.Write(t, b2, signalfixture.Current, 0)
	changeFixture(t, b2,
		`DELETE FROM thread WHERE _id <> 11`,
		`DELETE FROM message WHERE thread_id = 11 AND _id <> 200`,
		`DELETE FROM attachment`,
		`DELETE FROM reaction`,
		`UPDATE recipient SET e164 = '`+bobPhone+`' WHERE _id = 3`,
		`UPDATE message SET body = 'Edited group line', revision_number = 1, date_sent = `+ms(signalfixture.TGroup+5000)+` WHERE _id = 200`,
		`INSERT INTO message (_id, date_sent, date_received, thread_id, from_recipient_id, to_recipient_id, type, body, latest_revision_id)
		 VALUES (199, `+ms(signalfixture.TGroup)+`, `+ms(signalfixture.TGroup)+`, 11, 3, 4, `+ms(signalfixture.TypeIncoming)+`, 'Original group line', 200)`,
		`UPDATE message SET original_message_id = 199 WHERE _id = 200`)
	runImport(t, st, b2, storage)

	// Backup 3: the edited message is deleted for everyone.
	b3 := t.TempDir()
	signalfixture.Write(t, b3, signalfixture.Current, 0)
	changeFixture(t, b3,
		`DELETE FROM thread WHERE _id <> 11`,
		`DELETE FROM message WHERE thread_id = 11 AND _id <> 200`,
		`DELETE FROM attachment`,
		`DELETE FROM reaction`,
		`UPDATE recipient SET e164 = '`+bobPhone+`' WHERE _id = 3`,
		`UPDATE message SET body = NULL, deleted_by = 3, remote_deleted = 1 WHERE _id = 200`)
	runImport(t, st, b3, storage)

	// Replaying the original phone-only backup must not insert a second live copy.
	replay := runImport(t, st, b1, storage)
	assert.Zero(replay.MessagesAdded)
	assert.Equal(1, countRows(t, st, `SELECT COUNT(*) FROM messages`))

	var body string
	var deletedAt sql.NullTime
	require.NoError(st.DB().QueryRowContext(t.Context(), `
		SELECT mb.body_text, m.deleted_from_source_at
		FROM messages m
		JOIN message_bodies mb ON mb.message_id = m.id`).Scan(&body, &deletedAt))
	assert.Equal("Edited group line", body)
	assert.True(deletedAt.Valid, "replaying the old phone-only backup must keep the deletion mark")
}

func TestV185DuplicateRowAfterUnsendStaysDeleted(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st, storage := testutil.NewTestStore(t), t.TempDir()

	// Import initial V185 live backup.
	b1 := t.TempDir()
	signalfixture.Write(t, b1, signalfixture.V185, 0)
	changeFixture(t, b1,
		`DELETE FROM thread WHERE _id <> 10`,
		`DELETE FROM message WHERE _id <> 100`)
	require.Equal(int64(1), runImport(t, st, b1, storage).MessagesAdded)

	// V185 backup with an unsend row followed by a duplicate live row in the same batch.
	b2 := t.TempDir()
	signalfixture.Write(t, b2, signalfixture.V185, 0)
	changeFixture(t, b2,
		`DELETE FROM thread WHERE _id <> 10`,
		`DELETE FROM message WHERE _id <> 100`,
		`UPDATE message SET body = NULL, remote_deleted = 1 WHERE _id = 100`,
		`INSERT INTO message (_id, date_sent, date_received, thread_id, from_recipient_id, to_recipient_id, type, body, remote_deleted)
		 VALUES (101, `+ms(signalfixture.TAlice1)+`, `+ms(signalfixture.TAlice1+1)+`, 10, 2, 1, `+ms(signalfixture.TypeIncoming)+`, 'Stale duplicate body', 0)`)
	summary := runImport(t, st, b2, storage)
	require.Zero(summary.Errors)

	var body string
	var deletedAt sql.NullTime
	require.NoError(st.DB().QueryRowContext(t.Context(), `
		SELECT mb.body_text, m.deleted_from_source_at
		FROM messages m
		JOIN message_bodies mb ON mb.message_id = m.id`).Scan(&body, &deletedAt))
	assert.True(deletedAt.Valid, "duplicate live row in the same batch must not overwrite an unsend")
	assert.NotEqual("Stale duplicate body", body)
}

func TestPollOptionsPreservedWhenSchemaLacksPollTables(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st, storage := testutil.NewTestStore(t), t.TempDir()

	// Backup 1 includes poll and poll_option tables.
	withPolls := t.TempDir()
	signalfixture.Write(t, withPolls, signalfixture.Current, 0)
	changeFixture(t, withPolls,
		`DELETE FROM thread WHERE _id <> 10`,
		`DELETE FROM message WHERE _id <> 100`,
		`UPDATE message SET body = 'Where shall we eat?' WHERE _id = 100`,
		`CREATE TABLE poll (_id INTEGER PRIMARY KEY, message_id INTEGER NOT NULL, question TEXT)`,
		`CREATE TABLE poll_option (_id INTEGER PRIMARY KEY, poll_id INTEGER NOT NULL, option_text TEXT NOT NULL, option_order INTEGER NOT NULL)`,
		`INSERT INTO poll (_id, message_id, question) VALUES (1, 100, 'Where shall we eat?')`,
		`INSERT INTO poll_option (_id, poll_id, option_text, option_order) VALUES (11, 1, 'Sakura', 1), (10, 1, 'Luigi', 0)`)
	require.Equal(int64(1), runImport(t, st, withPolls, storage).MessagesAdded)

	// Backup 2 replays the same message revision without poll tables.
	noPolls := t.TempDir()
	signalfixture.Write(t, noPolls, signalfixture.Current, 0)
	changeFixture(t, noPolls,
		`DELETE FROM thread WHERE _id <> 10`,
		`DELETE FROM message WHERE _id <> 100`,
		`UPDATE message SET body = 'Where shall we eat?' WHERE _id = 100`)
	summary := runImport(t, st, noPolls, storage)
	require.Zero(summary.Errors)

	var id int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages`).Scan(&id))
	body, err := st.GetMessageBodyText(t.Context(), id)
	require.NoError(err)
	assert.Equal("Where shall we eat?\n- Luigi\n- Sakura", body)

	_, hits, err := st.SearchMessagesContext(t.Context(), "Sakura", 0, 10)
	require.NoError(err)
	assert.EqualValues(1, hits)
}

func TestPhoneKeyedGroupAuthorChangesNumberAndDeletesNoDuplicate(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st, storage := testutil.NewTestStore(t), t.TempDir()

	const oldPhone = "+15555550102"
	const newPhone = "+15555550999"

	// Backup 1: phone-only author sends group message.
	b1 := t.TempDir()
	signalfixture.Write(t, b1, signalfixture.Current, 0)
	changeFixture(t, b1,
		`DELETE FROM thread WHERE _id <> 11`,
		`DELETE FROM message WHERE thread_id = 11 AND _id <> 200`,
		`DELETE FROM attachment`,
		`DELETE FROM reaction`,
		`UPDATE recipient SET e164 = '`+oldPhone+`', aci = NULL, pni = NULL WHERE _id = 3`,
		`UPDATE message SET body = 'Original line' WHERE _id = 200`)
	require.Equal(int64(1), runImport(t, st, b1, storage).MessagesAdded)

	// Backup 2: author gains ACI while still on oldPhone (rekeys message to ACI).
	b2 := t.TempDir()
	signalfixture.Write(t, b2, signalfixture.Current, 0)
	changeFixture(t, b2,
		`DELETE FROM thread WHERE _id <> 11`,
		`DELETE FROM message WHERE thread_id = 11 AND _id <> 200`,
		`DELETE FROM attachment`,
		`DELETE FROM reaction`,
		`UPDATE recipient SET e164 = '`+oldPhone+`' WHERE _id = 3`,
		`UPDATE message SET body = 'Original line' WHERE _id = 200`)
	runImport(t, st, b2, storage)

	// Backup 3: author moves to newPhone and deletes message 200.
	b3 := t.TempDir()
	signalfixture.Write(t, b3, signalfixture.Current, 0)
	changeFixture(t, b3,
		`DELETE FROM thread WHERE _id <> 11`,
		`DELETE FROM message WHERE thread_id = 11 AND _id <> 200`,
		`DELETE FROM attachment`,
		`DELETE FROM reaction`,
		`UPDATE recipient SET e164 = '`+newPhone+`' WHERE _id = 3`,
		`UPDATE message SET body = NULL, deleted_by = 3, remote_deleted = 1 WHERE _id = 200`)
	runImport(t, st, b3, storage)

	// Replaying Backup 1 (oldPhone only) must NOT create a live duplicate even
	// after group membership recreates an empty oldPhone participant.
	replay := runImport(t, st, b1, storage)
	assert.Zero(replay.MessagesAdded)
	assert.Equal(1, countRows(t, st, `SELECT COUNT(*) FROM messages`))
	var deletedAt sql.NullTime
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT deleted_from_source_at FROM messages`).Scan(&deletedAt))
	assert.True(deletedAt.Valid)
}

func TestOlderPhoneOnlyDirectChatDoesNotDuplicateDeletedACIMessage(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st, storage := testutil.NewTestStore(t), t.TempDir()

	// Backup 1: direct chat archived under Alice's ACI.
	b1 := t.TempDir()
	signalfixture.Write(t, b1, signalfixture.Current, 0)
	changeFixture(t, b1,
		`DELETE FROM thread WHERE _id <> 10`,
		`DELETE FROM message WHERE _id <> 100`)
	require.Equal(int64(1), runImport(t, st, b1, storage).MessagesAdded)

	// Backup 2: message 100 deleted for everyone.
	b2 := t.TempDir()
	signalfixture.Write(t, b2, signalfixture.Current, 0)
	changeFixture(t, b2,
		`DELETE FROM thread WHERE _id <> 10`,
		`DELETE FROM message WHERE _id <> 100`,
		`UPDATE message SET body = NULL, deleted_by = 2, remote_deleted = 1 WHERE _id = 100`)
	runImport(t, st, b2, storage)

	// Older phone-only backup (no ACI/PNI on Alice) must reuse the ACI direct chat
	// and skip the deleted message instead of creating a second conversation/message.
	oldBackup := t.TempDir()
	signalfixture.Write(t, oldBackup, signalfixture.Current, 0)
	changeFixture(t, oldBackup,
		`DELETE FROM thread WHERE _id <> 10`,
		`DELETE FROM message WHERE _id <> 100`,
		`UPDATE recipient SET aci = NULL, pni = NULL WHERE _id = 2`)
	replay := runImport(t, st, oldBackup, storage)
	assert.Zero(replay.MessagesAdded)
	assert.Equal(1, countRows(t, st, `SELECT COUNT(*) FROM conversations`))
	assert.Equal(1, countRows(t, st, `SELECT COUNT(*) FROM messages`))
	var deletedAt sql.NullTime
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT deleted_from_source_at FROM messages`).Scan(&deletedAt))
	assert.True(deletedAt.Valid)
}

func TestV185FirstImportUnsendBeforeDuplicateLiveRowStaysSkipped(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st, storage := testutil.NewTestStore(t), t.TempDir()

	// Fresh store: V185 backup contains an unsend row followed by a duplicate live
	// row for the same message in the same batch.
	b := t.TempDir()
	signalfixture.Write(t, b, signalfixture.V185, 0)
	changeFixture(t, b,
		`DELETE FROM thread WHERE _id <> 10`,
		`DELETE FROM message WHERE _id <> 100`,
		`UPDATE message SET body = NULL, remote_deleted = 1 WHERE _id = 100`,
		`INSERT INTO message (_id, date_sent, date_received, thread_id, from_recipient_id, to_recipient_id, type, body, remote_deleted)
		 VALUES (101, `+ms(signalfixture.TAlice1)+`, `+ms(signalfixture.TAlice1+1)+`, 10, 2, 1, `+ms(signalfixture.TypeIncoming)+`, 'Stale duplicate body', 0)`)
	summary := runImport(t, st, b, storage)
	require.Zero(summary.Errors)
	assert.Zero(summary.MessagesAdded)
	assert.Equal(0, countRows(t, st, `SELECT COUNT(*) FROM messages`))

	// Also verify when the unsend and duplicate live row are split across batches.
	opts := DefaultOptions()
	opts.Phone = signalfixture.OwnPhone
	opts.AttachmentFilesDir = b
	opts.AttachmentsDir = storage
	opts.BatchSize = 1
	st2 := testutil.NewTestStore(t)
	summary2, err := NewImporter(st2, nil).Import(t.Context(), filepath.Join(b, "database.sqlite"), opts)
	require.NoError(err)
	require.Zero(summary2.Errors)
	assert.Zero(summary2.MessagesAdded)
	assert.Equal(0, countRows(t, st2, `SELECT COUNT(*) FROM messages`))
}

func TestPhoneOnlyNewcomerOnFormerNumberIsNotFiledUnderPreviousOwner(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st, storage := testutil.NewTestStore(t), t.TempDir()

	const oldPhone = "+15555550101"
	const newPhone = "+15555550991"

	// Backup 1: Dana (Alice fixture row _id=2) chats on oldPhone with her ACI.
	b1 := t.TempDir()
	signalfixture.Write(t, b1, signalfixture.Current, 0)
	changeFixture(t, b1,
		`DELETE FROM thread WHERE _id <> 10`,
		`DELETE FROM message WHERE _id <> 100`,
		`UPDATE recipient SET e164 = '`+oldPhone+`' WHERE _id = 2`)
	require.Equal(int64(1), runImport(t, st, b1, storage).MessagesAdded)

	// Backup 2: Dana changes numbers to newPhone.
	b2 := t.TempDir()
	signalfixture.Write(t, b2, signalfixture.Current, 0)
	changeFixture(t, b2,
		`DELETE FROM thread WHERE _id <> 10`,
		`DELETE FROM message WHERE _id <> 100`,
		`UPDATE recipient SET e164 = '`+newPhone+`' WHERE _id = 2`)
	runImport(t, st, b2, storage)

	danaPID, _, err := st.ParticipantByIdentifierContext(t.Context(), ACIIdentifierType, signalfixture.AliceACI)
	require.NoError(err)
	require.NotZero(danaPID)

	// Backup 3: A newcomer with no ACI texts from Dana's oldPhone at a new timestamp.
	b3 := t.TempDir()
	signalfixture.Write(t, b3, signalfixture.Current, 0)
	changeFixture(t, b3,
		`DELETE FROM thread WHERE _id <> 10`,
		`DELETE FROM message WHERE _id <> 100`,
		`UPDATE recipient SET e164 = '`+oldPhone+`', aci = NULL, pni = NULL, profile_given_name = 'Newcomer', system_joined_name = 'Newcomer' WHERE _id = 2`,
		`UPDATE message SET date_sent = 1799999999000, date_received = 1799999999001, body = 'Wrong number?' WHERE _id = 100`)
	s3 := runImport(t, st, b3, storage)
	assert.Equal(int64(1), s3.MessagesAdded)

	// Newcomer must NOT be filed in Dana's ACI conversation or attributed to Dana.
	assert.Equal(2, countRows(t, st, `SELECT COUNT(*) FROM conversations`))
	var newcomerSender int64
	var newcomerConv string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT m.sender_id, c.source_conversation_id
		FROM messages m
		JOIN conversations c ON c.id = m.conversation_id
		WHERE m.snippet LIKE '%Wrong number%'`)).Scan(&newcomerSender, &newcomerConv))
	assert.NotEqual(danaPID, newcomerSender)
	assert.Equal(directPhonePrefix+oldPhone, newcomerConv)
}

func TestCorroboratedOlderPhoneOnlyBackupPreservesACIAttribution(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st, storage := testutil.NewTestStore(t), t.TempDir()

	const oldPhone = "+15555550101"
	const newPhone = "+15555550991"

	// Backup 1: Dana archived under ACI on oldPhone, then moved to newPhone.
	b1 := t.TempDir()
	signalfixture.Write(t, b1, signalfixture.Current, 0)
	changeFixture(t, b1,
		`DELETE FROM thread WHERE _id <> 10`,
		`DELETE FROM message WHERE _id <> 100`,
		`UPDATE recipient SET e164 = '`+oldPhone+`' WHERE _id = 2`)
	require.Equal(int64(1), runImport(t, st, b1, storage).MessagesAdded)

	b2 := t.TempDir()
	signalfixture.Write(t, b2, signalfixture.Current, 0)
	changeFixture(t, b2,
		`DELETE FROM thread WHERE _id <> 10`,
		`DELETE FROM message WHERE _id <> 100`,
		`UPDATE recipient SET e164 = '`+newPhone+`' WHERE _id = 2`)
	runImport(t, st, b2, storage)

	danaPID, _, err := st.ParticipantByIdentifierContext(t.Context(), ACIIdentifierType, signalfixture.AliceACI)
	require.NoError(err)
	require.NotZero(danaPID)

	// Older phone-only backup contains both message 100 (corroborating timestamp)
	// and an earlier message 99 that was purged before Backup 1.
	oldBackup := t.TempDir()
	signalfixture.Write(t, oldBackup, signalfixture.Current, 0)
	changeFixture(t, oldBackup,
		`DELETE FROM thread WHERE _id <> 10`,
		`DELETE FROM message WHERE _id <> 100`,
		`UPDATE recipient SET e164 = '`+oldPhone+`', aci = NULL, pni = NULL WHERE _id = 2`,
		`INSERT INTO message (_id, date_sent, date_received, thread_id, from_recipient_id, to_recipient_id, type, body)
		 VALUES (99, 1699999000000, 1699999000001, 10, 2, 1, `+ms(signalfixture.TypeIncoming)+`, 'Earlier corroborated message')`)
	s := runImport(t, st, oldBackup, storage)
	assert.Equal(int64(1), s.MessagesAdded)
	assert.Equal(1, countRows(t, st, `SELECT COUNT(*) FROM conversations`))

	var earlierSender int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT sender_id FROM messages WHERE snippet LIKE '%Earlier corroborated%'`)).Scan(&earlierSender))
	assert.Equal(danaPID, earlierSender, "corroborated older-backup message must attribute to Dana's ACI participant")
	assert.GreaterOrEqual(s.Participants, int64(2))
}

func TestRecycledNumberWithNewACIDoesNotResurrectFormerOwnerDeletedMessageOrReassignGroup(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st, storage := testutil.NewTestStore(t), t.TempDir()

	const recycledPhone = "+15555550101"
	const aliceNewPhone = "+15555550991"

	// Backup 1: Alice chats on recycledPhone (both DM and group) with her ACI.
	// Bob is NOT a member of this group.
	b1 := t.TempDir()
	signalfixture.Write(t, b1, signalfixture.Current, 0)
	changeFixture(t, b1,
		`DELETE FROM message WHERE _id NOT IN (100, 200)`,
		`DELETE FROM attachment`,
		`DELETE FROM reaction WHERE message_id <> 200`,
		`DELETE FROM group_membership WHERE recipient_id = 3`,
		`UPDATE recipient SET e164 = '`+recycledPhone+`' WHERE _id = 2`,
		`UPDATE message SET from_recipient_id = 2 WHERE _id = 200`)
	require.Equal(int64(2), runImport(t, st, b1, storage).MessagesAdded)

	// Backup 2: Alice moves to aliceNewPhone and deletes DM message 100; Bob (new ACI)
	// registers recycledPhone.
	b2 := t.TempDir()
	signalfixture.Write(t, b2, signalfixture.Current, 0)
	changeFixture(t, b2,
		`DELETE FROM message WHERE _id NOT IN (100, 200)`,
		`DELETE FROM attachment`,
		`DELETE FROM reaction WHERE message_id <> 200`,
		`DELETE FROM group_membership WHERE recipient_id = 3`,
		`UPDATE recipient SET e164 = '`+aliceNewPhone+`' WHERE _id = 2`,
		`UPDATE recipient SET e164 = '`+recycledPhone+`', aci = '`+signalfixture.BobACI+`' WHERE _id = 3`,
		`UPDATE message SET body = NULL, deleted_by = 2, remote_deleted = 1 WHERE _id = 100`,
		`UPDATE message SET from_recipient_id = 2 WHERE _id = 200`,
		`DELETE FROM thread WHERE _id NOT IN (10, 11)`,
		`INSERT INTO thread (_id, recipient_id) VALUES (99, 3)`,
		`INSERT INTO message (_id, date_sent, date_received, thread_id, from_recipient_id, to_recipient_id, type, body)
		 VALUES (300, 1700009000000, 1700009000001, 99, 3, 1, `+ms(signalfixture.TypeIncoming)+`, 'Hello from Bob')`)
	runImport(t, st, b2, storage)

	alicePID, _, err := st.ParticipantByIdentifierContext(t.Context(), ACIIdentifierType, signalfixture.AliceACI)
	require.NoError(err)
	require.NotZero(alicePID)
	bobPID, _, err := st.ParticipantByIdentifierContext(t.Context(), ACIIdentifierType, signalfixture.BobACI)
	require.NoError(err)
	require.NotZero(bobPID)
	require.NotEqual(alicePID, bobPID)

	// Backup 3 (older phone-only backup of Alice on recycledPhone, with group thread
	// ordered BEFORE DM thread, plus an older group message 199 absent from b1/b2):
	// must NOT resurrect deleted DM message 100 under Bob, must attribute BOTH
	// existing group message 200 AND newly imported older group message 199 and
	// Alice's reaction to Alice, and must NOT add Bob as a group member.
	oldBackup := t.TempDir()
	signalfixture.Write(t, oldBackup, signalfixture.Current, 0)
	changeFixture(t, oldBackup,
		`DELETE FROM message WHERE _id NOT IN (100, 200)`,
		`DELETE FROM attachment`,
		`DELETE FROM reaction WHERE message_id <> 200`,
		`DELETE FROM group_membership WHERE recipient_id = 3`,
		`UPDATE recipient SET e164 = '`+recycledPhone+`', aci = NULL, pni = NULL WHERE _id = 2`,
		`UPDATE message SET from_recipient_id = 2 WHERE _id = 200`,
		`INSERT INTO message (_id, date_sent, date_received, thread_id, from_recipient_id, to_recipient_id, type, body)
		 VALUES (199, 1699998000000, 1699998000001, 11, 2, 5, `+ms(signalfixture.TypeIncoming)+`, 'Earlier group message from Alice')`,
		`UPDATE thread SET _id = 1 WHERE _id = 11`,
		`UPDATE message SET thread_id = 1 WHERE thread_id = 11`)
	replay := runImport(t, st, oldBackup, storage)
	assert.Equal(int64(1), replay.MessagesAdded, "only the absent older group message should be added")
	assert.Equal(4, countRows(t, st, `SELECT COUNT(*) FROM messages`))

	// Both group messages must be attributed to Alice (not Bob).
	var wrongGroupSenders int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COUNT(*) FROM messages
		WHERE source_message_id LIKE 'signal:group:%' AND sender_id <> ?`), alicePID).Scan(&wrongGroupSenders))
	assert.Zero(wrongGroupSenders)

	// Alice's reaction on message 200 must stay attributed to Alice (not Bob).
	var reactionPID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT r.participant_id FROM reactions r
		JOIN messages m ON m.id = r.message_id
		WHERE m.source_message_id LIKE 'signal:group:%' LIMIT 1`)).Scan(&reactionPID))
	assert.Equal(alicePID, reactionPID)

	// Bob must NOT have been added to the group conversation.
	var bobInGroup int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COUNT(*) FROM conversation_participants cp
		JOIN conversations c ON c.id = cp.conversation_id
		WHERE c.source_conversation_id LIKE 'signal:group:%' AND cp.participant_id = ?`), bobPID).Scan(&bobInGroup))
	assert.Zero(bobInGroup)
}
