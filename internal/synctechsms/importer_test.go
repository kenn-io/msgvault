package synctechsms

import (
	"bytes"
	"database/sql"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/packstore"
	"go.kenn.io/msgvault/internal/attachmentstore"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestNativeContactNameRemainsEligibleAfterColdBeeperSighting(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "messages.xml"), `<smses count="1">
  <sms address="+15551234567" date="1717214400000" type="1" body="hello" read="1" status="-1" contact_name="Native Contact" />
</smses>`)

	imp := NewImporter(f.Store, ImportOptions{
		OwnerPhone: "+15550000001",
		IncludeSMS: true,
	})
	_, err := imp.ImportPath(t.Context(), dir)
	require.NoError(err)

	var participantID int64
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`SELECT id FROM participants WHERE phone_number=?`), "+15551234567").Scan(&participantID))
	nativeSource, err := f.Store.GetOrCreateSource(SourceType, "+15550000001")
	require.NoError(err)
	var nativeNameObservations int
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`SELECT COUNT(*) FROM participant_contact_observations
		WHERE participant_id=? AND source_id=? AND address_kind='display_name' AND normalized_value=?`),
		participantID, nativeSource.ID, "Native Contact").Scan(&nativeNameObservations))
	require.Equal(1, nativeNameObservations)

	beeperSource, err := f.Store.GetOrCreateSource("beeper", "account")
	require.NoError(err)
	roomID, err := f.Store.EnsureConversation(t.Context(), beeperSource.ID, "chat-room", "Chat room")
	require.NoError(err)
	require.NoError(f.Store.SetConversationPolicyOverride(t.Context(), beeperSource.ID, "chat-room", conversationpolicy.Cold))
	messageID, err := f.Store.UpsertMessageContext(t.Context(), &store.Message{
		SourceID: beeperSource.ID, ConversationID: roomID, SourceMessageID: "chat-sighting",
		MessageType: "chat", SenderID: sql.NullInt64{Int64: participantID, Valid: true},
	})
	require.NoError(err)
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`INSERT INTO message_recipients(message_id,participant_id,recipient_type,display_name)
		VALUES(?,?,'from',?)`), messageID, participantID, "Different Chat Name")
	require.NoError(err)

	eligibleNameCount := func(value string) int {
		var count int
		err := f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`SELECT COUNT(*) FROM participants p WHERE p.id=? AND `+
			store.FullParticipantNameWhere("p.id", "?")), participantID, value, value).Scan(&count)
		require.NoError(err)
		return count
	}
	assert.Equal(1, eligibleNameCount("Native Contact"))
	assert.Zero(eligibleNameCount("Different Chat Name"))
}

func TestReimportOfUnchangedRecordsRestoresContactNameEvidence(t *testing.T) {
	require := require.New(t)
	f := storetest.New(t)
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "messages.xml"), `<smses count="2">
  <sms address="+15551234567" date="1717214400000" type="1" body="hello" read="1" status="-1" contact_name="Native Contact" />
  <sms address="+15551234567" date="1717214460000" type="2" body="hi back" read="1" status="-1" contact_name="Native Contact" />
</smses>`)
	writeFile(t, filepath.Join(dir, "calls.xml"), `<calls count="1">
  <call number="+15551234567" duration="42" date="1717218000000" type="1" presentation="1" contact_name="Native Contact" />
</calls>`)
	imp := NewImporter(f.Store, ImportOptions{OwnerPhone: "+15550000001", IncludeSMS: true, IncludeCalls: true})
	_, err := imp.ImportPath(t.Context(), dir)
	require.NoError(err)
	source, err := f.Store.GetOrCreateSource(SourceType, "+15550000001")
	require.NoError(err)
	nameConversations := func() []int64 {
		rows, err := f.Store.DB().QueryContext(t.Context(), f.Store.Rebind(`SELECT c.conversation_id
			FROM participant_contact_observations o
			JOIN participant_contact_observation_conversations c ON c.observation_id = o.id
			JOIN participants p ON p.id = o.participant_id
			WHERE p.phone_number = ? AND o.source_id = ? AND o.address_kind = 'display_name' AND o.normalized_value = ?
			ORDER BY c.conversation_id`), "+15551234567", source.ID, "Native Contact")
		require.NoError(err)
		defer func() { require.NoError(rows.Close()) }()
		var ids []int64
		for rows.Next() {
			var id int64
			require.NoError(rows.Scan(&id))
			ids = append(ids, id)
		}
		require.NoError(rows.Err())
		return ids
	}
	recorded := nameConversations()
	require.Len(recorded, 2, "the text and call conversations each attest the name")

	// An archive imported before names carried their source has the messages
	// but no name evidence. Reimporting the same backup must supply it.
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`DELETE FROM participant_contact_observations WHERE source_id = ?`), source.ID)
	require.NoError(err)
	summary, err := imp.ImportPath(t.Context(), dir)
	require.NoError(err)
	require.Empty(summary.MessageIDs, "every record was unchanged")
	require.Equal(recorded, nameConversations())
}

func TestImporterImportsSMSMMSCallsAndIsIdempotent(t *testing.T) {
	require := require.New(t)
	f := storetest.New(t)
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "messages.xml"), `<smses count="2">
  <sms address="+15551234567" date="1717214400000" type="1" body="hello from sms" read="1" status="-1" contact_name="Alice" />
  <mms date="1717214460000" msg_box="2" read="1" m_id="mms-1" sub="null">
    <parts>
      <part seq="0" ct="text/plain" text="mms text" />
      <part seq="1" ct="image/png" cl="image.png" data="aGVsbG8=" />
    </parts>
    <addrs>
      <addr address="+15550000001" type="137" charset="106" />
      <addr address="+15551234567" type="151" charset="106" />
    </addrs>
  </mms>
</smses>`)
	writeFile(t, filepath.Join(dir, "calls.xml"), `<calls count="1">
  <call number="+15551234567" duration="42" date="1717218000000" type="3" presentation="1" contact_name="Alice" />
</calls>`)

	imp := NewImporter(f.Store, ImportOptions{
		OwnerPhone:         "+15550000001",
		AttachmentsDir:     filepath.Join(dir, "attachments"),
		IncludeSMS:         true,
		IncludeMMS:         true,
		IncludeCalls:       true,
		IncludeAttachments: true,
	})
	summary, err := imp.ImportPath(t.Context(), dir)
	require.NoError(err, "ImportPath")
	require.Equal(1, summary.SMSImported, "summary = %#v", summary)
	require.Equal(1, summary.MMSImported, "summary = %#v", summary)
	require.Equal(1, summary.CallsImported, "summary = %#v", summary)
	require.Equal(1, summary.AttachmentsImported, "summary = %#v", summary)
	// SMS and MMS with the same other party share one conversation; calls
	// stay on a separate thread.
	assertConversationCount(t, f.Store, 2)
	// The MMS parent message must record attachment metadata so the UI
	// shows an attachment badge and attachment-only filters match.
	assertMMSHasAttachmentMetadata(t, f.Store, 1)
	// MMS attachments must land at the canonical content-addressed path
	// (<hash[:2]>/<hash>), not the legacy synctech-sms/ namespace, so they
	// are readable through the standard read paths.
	assertAttachmentAtCanonicalPath(t, f.Store, filepath.Join(dir, "attachments"))
	writeFile(t, filepath.Join(dir, "messages-copy.xml"), `<smses count="2">
  <sms address="+15551234567" date="1717214400000" type="1" body="hello from sms" read="1" status="-1" contact_name="Alice" />
  <sms address="+15551234567" date="1717214401000" type="1" body="new sms" />
</smses>`)
	summary, err = imp.ImportPath(t.Context(), dir)
	require.NoError(err, "ImportPath second")
	assert.Equal(t, 1, summary.SMSImported)
	assert.Zero(t, summary.MMSImported)
	assert.Zero(t, summary.CallsImported)
	assert.Len(t, summary.MessageIDs, 1)
	assertMessageCount(t, f.Store, 4)
	assertRawFormats(t, f.Store, RawFormat, 4)
	var processed, added int
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), `SELECT messages_processed, messages_added FROM sync_runs ORDER BY id DESC LIMIT 1`).Scan(&processed, &added))
	assert.Equal(t, 5, processed)
	assert.Equal(t, 1, added)
}

func TestImporterRejectsMissingOwnerPhone(t *testing.T) {
	f := storetest.New(t)
	imp := NewImporter(f.Store, ImportOptions{IncludeSMS: true})
	_, err := imp.ImportPath(t.Context(), t.TempDir())
	require.Error(t, err, "ImportPath returned nil error")
}

func TestImporterContinuesWhenFTSUpsertFails(t *testing.T) {
	testutil.SkipIfPostgres(t, "drops SQLite's messages_fts virtual table; PostgreSQL FTS is a messages.search_fts column")
	f := storetest.New(t)
	var ftsSchema string
	if f.Store.FTS5Available() {
		require.NoError(t, f.Store.DB().QueryRowContext(t.Context(), `SELECT sql FROM sqlite_master WHERE name = 'messages_fts'`).Scan(&ftsSchema))
		_, err := f.Store.DB().ExecContext(t.Context(), `DROP TABLE messages_fts`)
		require.NoError(t, err, "drop FTS table")
	}
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "messages.xml"), `<smses count="1">
  <sms address="+15551234567" date="1717214400000" type="1" body="hello from sms" read="1" status="-1" contact_name="Alice" />
</smses>`)

	imp := NewImporter(f.Store, ImportOptions{
		OwnerPhone: "+15550000001",
		IncludeSMS: true,
	})
	summary, err := imp.ImportPath(t.Context(), dir)
	require.NoError(t, err, "ImportPath")
	assert.Equal(t, 1, summary.SMSImported, "summary = %#v", summary)
	assertMessageCount(t, f.Store, 1)
	assertRawFormats(t, f.Store, RawFormat, 1)
	if f.Store.FTS5Available() {
		_, err = f.Store.DB().ExecContext(t.Context(), ftsSchema)
		require.NoError(t, err)
		summary, err = imp.ImportPath(t.Context(), dir)
		require.NoError(t, err)
		assert.Zero(t, summary.SMSImported)
		_, total, err := f.Store.SearchMessages("hello", 0, 10)
		require.NoError(t, err)
		assert.Equal(t, int64(1), total)
	}
}

func TestImporterImportsCallWithBlankNumber(t *testing.T) {
	f := storetest.New(t)
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "calls.xml"), `<calls count="1">
  <call number="" duration="0" date="1775245887101" type="5" presentation="3" contact_name="(Unknown)" />
</calls>`)

	imp := NewImporter(f.Store, ImportOptions{
		OwnerPhone:   "+15550000001",
		IncludeCalls: true,
	})
	summary, err := imp.ImportPath(t.Context(), dir)
	require.NoError(t, err, "ImportPath")
	require.Equal(t, 1, summary.CallsImported)
	assertMessageCount(t, f.Store, 1)
}

func TestImporterReturnsMMSMessageIDWhenAttachmentImportFails(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "messages.xml"), `<smses count="1">
  <mms date="1717214460000" msg_box="2" read="1" m_id="mms-attachment-fails" sub="null">
    <parts>
      <part seq="0" ct="text/plain" text="mms text" />
      <part seq="1" ct="image/png" cl="image.png" data="aGVsbG8=" />
    </parts>
    <addrs>
      <addr address="+15550000001" type="137" charset="106" />
      <addr address="+15551234567" type="151" charset="106" />
    </addrs>
  </mms>
</smses>`)

	imp := NewImporter(f.Store, ImportOptions{
		OwnerPhone:         "+15550000001",
		AttachmentsDir:     filepath.Join(dir, "attachments"),
		MaxAttachmentBytes: 1,
		IncludeMMS:         true,
		IncludeAttachments: true,
	})
	summary, err := imp.ImportPath(t.Context(), dir)
	require.Error(err, "ImportPath")
	assert.Contains(err.Error(), "exceeds maximum size", "ImportPath error")

	assertMessageCount(t, f.Store, 1)
	require.Len(summary.MessageIDs, 1, "summary message IDs")
	assert.Positive(summary.MessageIDs[0], "summary message id")
	assert.Equal(1, summary.MMSImported)
	var added int
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), `SELECT messages_added FROM sync_runs ORDER BY id DESC LIMIT 1`).Scan(&added))
	assert.Equal(1, added)
}

// TestImporterMarksDraftsAsFromMe guards against regressing the
// draft-handling fix. SMSTypeDraft and MMSBoxDraft are owner-authored
// messages; treating them as incoming hides them on the wrong side of
// the conversation in TUI/API renderings of is_from_me.
func TestImporterMarksDraftsAsFromMe(t *testing.T) {
	require := require.New(t)
	f := storetest.New(t)
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "messages.xml"), `<smses count="2">
  <sms address="+15551234567" date="1717214400000" type="3" body="draft sms reply" read="1" status="-1" contact_name="Alice" />
  <mms date="1717214460000" msg_box="3" read="1" m_id="mms-draft" sub="null">
    <parts>
      <part seq="0" ct="text/plain" text="draft mms reply" />
    </parts>
    <addrs>
      <addr address="+15550000001" type="137" charset="106" />
      <addr address="+15551234567" type="151" charset="106" />
    </addrs>
  </mms>
</smses>`)

	imp := NewImporter(f.Store, ImportOptions{
		OwnerPhone: "+15550000001",
		IncludeSMS: true,
		IncludeMMS: true,
	})
	_, err := imp.ImportPath(t.Context(), dir)
	require.NoError(err, "ImportPath")

	rows, err := f.Store.DB().QueryContext(t.Context(), `SELECT source_message_id, is_from_me FROM messages WHERE message_type IN ('sms', 'mms')`)
	require.NoError(err, "query messages")
	defer func() { _ = rows.Close() }()
	got := map[string]bool{}
	for rows.Next() {
		var srcID string
		var fromMe bool
		require.NoError(rows.Scan(&srcID, &fromMe), "scan")
		got[srcID] = fromMe
	}
	require.NoError(rows.Err(), "messages rows")
	require.Len(got, 2, "got %#v", got)
	for srcID, fromMe := range got {
		assert.True(t, fromMe, "%s is_from_me = false, want true (draft)", srcID)
	}
}

func assertMessageCount(t *testing.T, st *store.Store, want int) {
	t.Helper()
	var got int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&got), "count messages")
	require.Equal(t, want, got, "message count")
}

func assertRawFormats(t *testing.T, st *store.Store, format string, want int) {
	t.Helper()
	var got int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM message_raw WHERE raw_format = ?`), format).Scan(&got), "count raw formats")
	require.Equal(t, want, got, "raw format count")
}

func assertConversationCount(t *testing.T, st *store.Store, want int) {
	t.Helper()
	var got int
	// Filter to conversations created by this importer; the shared store
	// fixture seeds a default-thread row that is unrelated.
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM conversations WHERE source_conversation_id LIKE 'text:%' OR source_conversation_id LIKE 'calls:%'`).Scan(&got), "count conversations")
	require.Equal(t, want, got, "conversation count")
}

// assertAttachmentAtCanonicalPath asserts that the sole attachment row's
// storage_path is the canonical <hash[:2]>/<hash> form (not the legacy
// synctech-sms/ namespace) and that the file exists on disk at that path.
func assertAttachmentAtCanonicalPath(t *testing.T, st *store.Store, attachmentsDir string) {
	t.Helper()
	var storagePath, contentHash, role, roleSource, sourcePartKey string
	err := st.DB().QueryRowContext(t.Context(), `
		SELECT storage_path, content_hash, attachment_role, role_source, source_part_key
		FROM attachments ORDER BY id LIMIT 1`).
		Scan(&storagePath, &contentHash, &role, &roleSource, &sourcePartKey)
	require.NoError(t, err, "read attachment row")
	require.NotEmpty(t, contentHash, "content_hash")
	// storage_path is stored slash-separated on every platform.
	wantPath := contentHash[:2] + "/" + contentHash
	assert.Equal(t, wantPath, storagePath, "storage_path")
	assert.NotContains(t, storagePath, "synctech-sms", "storage_path must not use legacy namespace")
	assert.Equal(t, "standalone", role)
	assert.Equal(t, "importer_semantics", roleSource)
	assert.NotEmpty(t, sourcePartKey)
	_, err = os.Stat(filepath.Join(attachmentsDir, contentHash[:2], contentHash))
	assert.NoError(t, err, "attachment file at canonical path")
}

func assertMMSHasAttachmentMetadata(t *testing.T, st *store.Store, wantCount int) {
	t.Helper()
	var hasAttachments bool
	var count int
	err := st.DB().QueryRowContext(t.Context(), `SELECT has_attachments, attachment_count FROM messages WHERE message_type = 'mms'`).Scan(&hasAttachments, &count)
	require.NoError(t, err, "read mms attachment metadata")
	require.True(t, hasAttachments, "mms metadata: has_attachments=%v count=%d, want true/%d", hasAttachments, count, wantCount)
	require.Equal(t, wantCount, count, "mms metadata: has_attachments=%v count=%d, want true/%d", hasAttachments, count, wantCount)
}

func TestImporterReadStatusDoesNotCountAsNew(t *testing.T) {
	f := storetest.New(t)
	dir := t.TempDir()
	write := func(read, extra string) {
		writeFile(t, filepath.Join(dir, "messages.xml"), `<smses>
  <sms address="+15551234567" date="1717214400000" type="1" body="old" read="`+read+`" />
  <mms date="1717214460000" msg_box="1" m_id="old-mms" read="`+read+`"><parts><part ct="text/plain" text="old" /></parts><addrs><addr address="+15551234567" type="137" /></addrs></mms>`+extra+`</smses>`)
	}
	imp := NewImporter(f.Store, ImportOptions{OwnerPhone: "+15550000001", IncludeSMS: true, IncludeMMS: true})
	write("0", "")
	_, err := imp.ImportPath(t.Context(), dir)
	require.NoError(t, err)
	write("1", `<sms address="+15551234567" date="1717214401000" type="1" body="new" />`)
	summary, err := imp.ImportPath(t.Context(), dir)
	require.NoError(t, err)
	assert.Equal(t, 1, summary.SMSImported)
	assert.Zero(t, summary.MMSImported)
	var added int
	require.NoError(t, f.Store.DB().QueryRowContext(t.Context(), `SELECT messages_added FROM sync_runs ORDER BY id DESC LIMIT 1`).Scan(&added))
	assert.Equal(t, 1, added)
}

func TestImporterRepairsMMSRecipientRoles(t *testing.T) {
	st := storetest.New(t).Store
	dir := t.TempDir()
	write := func(lastRole string) {
		writeFile(t, filepath.Join(dir, "messages.xml"), `<smses><mms date="1717214460000" msg_box="2" m_id="mms-roles">
<parts><part ct="text/plain" text="meeting" /></parts><addrs>
<addr address="+15550000002" type="151" />
<addr address="+15550000002" type="130" />
<addr address="+15550000002" type="130" />
<addr address="+15550000003" type="999" />
<addr address="+15550000004" />
<addr address="+15550000005" type="`+lastRole+`" />
</addrs></mms></smses>`)
	}
	imp := NewImporter(st, ImportOptions{OwnerPhone: "+15550000001", IncludeMMS: true})
	write("129")
	first, err := imp.ImportPath(t.Context(), dir)
	require.NoError(t, err)
	require.Equal(t, 1, first.MMSImported)
	require.Len(t, first.MessageIDs, 1)
	id := first.MessageIDs[0]
	initial, err := st.GetMessageContext(t.Context(), id)
	require.NoError(t, err)
	checkRoles := func(cc, bcc []string) {
		t.Helper()
		detail, err := st.GetMessageContext(t.Context(), id)
		require.NoError(t, err)
		assert.Equal(t, initial.ConversationID, detail.ConversationID)
		assert.Equal(t, []string{"+15550000002", "+15550000003", "+15550000004"}, detail.To)
		assert.Equal(t, cc, detail.Cc)
		assert.Equal(t, bcc, detail.Bcc)
	}
	checkRoles([]string{"+15550000002"}, []string{"+15550000005"})

	// Simulate an earlier importer that put every address into To.
	var oldTo []int64
	for _, address := range []string{"+15550000002", "+15550000003", "+15550000004", "+15550000005"} {
		participantID, err := imp.participantID(t.Context(), address, "")
		require.NoError(t, err)
		oldTo = append(oldTo, participantID)
	}
	require.NoError(t, st.ReplaceMessageRecipientSetContext(t.Context(), id, store.RecipientSet{Type: "to", ParticipantIDs: oldTo}))
	require.NoError(t, st.ReplaceMessageRecipientSetContext(t.Context(), id, store.RecipientSet{Type: "cc"}))
	require.NoError(t, st.ReplaceMessageRecipientSetContext(t.Context(), id, store.RecipientSet{Type: "bcc"}))

	repaired, err := imp.ImportPath(t.Context(), dir)
	require.NoError(t, err)
	assert.Equal(t, []int64{id}, repaired.MessageIDs)
	assert.Zero(t, repaired.MMSImported)
	checkRoles([]string{"+15550000002"}, []string{"+15550000005"})

	write("130")
	changed, err := imp.ImportPath(t.Context(), dir)
	require.NoError(t, err)
	assert.Equal(t, []int64{id}, changed.MessageIDs)
	assert.Zero(t, changed.MMSImported)
	checkRoles([]string{"+15550000002", "+15550000005"}, nil)
	stable, err := imp.ImportPath(t.Context(), dir)
	require.NoError(t, err)
	assert.Empty(t, stable.MessageIDs)
	assertMessageCount(t, st, 1)
}

func TestImporterKeepsIdenticalMMSRepliesFromDifferentSenders(t *testing.T) {
	const first, second = "+15550000002", "+15550000003"
	reply := func(from, to string) string {
		return `<mms date="1717214460000" msg_box="1" m_id="">
<parts><part ct="text/plain" text="Yes" /></parts><addrs>
<addr address="` + from + `" type="137" />
<addr address="` + to + `" type="151" />
<addr address="+15550000001" type="151" />
</addrs></mms>`
	}
	write := func(dir string, replies ...string) {
		writeFile(t, filepath.Join(dir, "messages.xml"), "<smses>"+strings.Join(replies, "")+"</smses>")
	}
	opts := ImportOptions{OwnerPhone: "+15550000001", IncludeMMS: true}
	senders := func(st *store.Store, ids []int64) (phones []string, conversations []int64) {
		t.Helper()
		for _, id := range ids {
			detail, err := st.GetMessageContext(t.Context(), id)
			require.NoError(t, err)
			phones = append(phones, detail.FromPhone)
			conversations = append(conversations, detail.ConversationID)
		}
		return phones, conversations
	}

	st := storetest.New(t).Store
	dir := t.TempDir()
	write(dir, reply(first, second))
	imp := NewImporter(st, opts)
	initial, err := imp.ImportPath(t.Context(), dir)
	require.NoError(t, err)
	require.Len(t, initial.MessageIDs, 1)
	id := initial.MessageIDs[0]

	var participantIDs []int64
	for _, address := range []string{opts.OwnerPhone, first, second} {
		participantID, err := imp.participantID(t.Context(), address, "")
		require.NoError(t, err)
		participantIDs = append(participantIDs, participantID)
	}
	oldKey := stableID("mms", "Yes", time.UnixMilli(1717214460000).UTC().String(), sortedKey(participantIDs))
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET source_message_id = ? WHERE id = ?`), oldKey, id)
	require.NoError(t, err)

	write(dir, reply(second, first), reply(first, second))
	restored, err := imp.ImportPath(t.Context(), dir)
	require.NoError(t, err)
	assert.Equal(t, 1, restored.MMSImported)
	assertMessageCount(t, st, 2)
	require.Len(t, restored.MessageIDs, 1)
	phones, conversations := senders(st, []int64{id, restored.MessageIDs[0]})
	assert.Equal(t, []string{first, second}, phones)
	require.Len(t, conversations, 2)
	assert.Equal(t, conversations[0], conversations[1])

	again, err := imp.ImportPath(t.Context(), dir)
	require.NoError(t, err)
	assert.Empty(t, again.MessageIDs)
	assertMessageCount(t, st, 2)
}

func TestImporterMMSRecipientFallback(t *testing.T) {
	for _, tc := range []struct {
		name, recipient string
		to, cc, bcc     []string
	}{
		{name: "no recipient", to: []string{"Me <+15550000001>"}},
		{name: "cc only", recipient: `<addr address="+15550000003" type="130" />`, cc: []string{"+15550000003"}},
		{name: "bcc only", recipient: `<addr address="+15550000003" type="129" />`, bcc: []string{"+15550000003"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := storetest.New(t).Store
			dir := t.TempDir()
			writeFile(t, filepath.Join(dir, "messages.xml"), `<smses><mms date="1717214460000" msg_box="1" m_id="mms-fallback">
<addrs><addr address="+15550000002" type="137" /><addr address="insert-address-token" /><addr address="" />`+tc.recipient+`</addrs>
</mms></smses>`)
			imp := NewImporter(st, ImportOptions{OwnerPhone: "+15550000001", IncludeMMS: true})
			summary, err := imp.ImportPath(t.Context(), dir)
			require.NoError(t, err)
			require.Len(t, summary.MessageIDs, 1)
			detail, err := st.GetMessageContext(t.Context(), summary.MessageIDs[0])
			require.NoError(t, err)
			assert.Equal(t, "+15550000002", detail.FromPhone)
			assert.Equal(t, tc.to, detail.To)
			assert.Equal(t, tc.cc, detail.Cc)
			assert.Equal(t, tc.bcc, detail.Bcc)
		})
	}
}

func TestImporterRestoresMMSSubjectAfterPartialUpdate(t *testing.T) {
	f := storetest.New(t)
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "messages.xml"), `<smses><mms date="1717214460000" msg_box="2" m_id="mms-1" sub="original"><parts><part ct="text/plain" text="body" /></parts><addrs><addr address="+15551234567" type="151" /></addrs></mms></smses>`)
	imp := NewImporter(f.Store, ImportOptions{OwnerPhone: "+15550000001", IncludeMMS: true})
	first, err := imp.ImportPath(t.Context(), dir)
	require.NoError(t, err)
	require.Len(t, first.MessageIDs, 1)
	id := first.MessageIDs[0]
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE messages SET subject = ? WHERE id = ?`), "changed", id)
	require.NoError(t, err)

	repeated, err := imp.ImportPath(t.Context(), dir)
	require.NoError(t, err)
	assert.Zero(t, repeated.MMSImported)
	var subject sql.NullString
	require.NoError(t, f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`SELECT subject FROM messages WHERE id = ?`), id).Scan(&subject))
	assert.Equal(t, sql.NullString{String: "original", Valid: true}, subject)
}

func TestImporterClearsRemovedMMSText(t *testing.T) {
	f := storetest.New(t)
	dir := t.TempDir()
	write := func(text string) {
		writeFile(t, filepath.Join(dir, "messages.xml"), `<smses><mms date="1717214460000" msg_box="2" m_id="mms-1"><parts>`+text+`<part ct="image/png" cl="image.png" data="aGVsbG8=" /></parts><addrs><addr address="+15551234567" type="151" /></addrs></mms></smses>`)
	}
	imp := NewImporter(f.Store, ImportOptions{OwnerPhone: "+15550000001", AttachmentsDir: filepath.Join(dir, "attachments"), IncludeMMS: true, IncludeAttachments: true})
	write(`<part ct="text/plain" text="old text" />`)
	first, err := imp.ImportPath(t.Context(), dir)
	require.NoError(t, err)
	require.Len(t, first.MessageIDs, 1)
	write("")
	changed, err := imp.ImportPath(t.Context(), dir)
	require.NoError(t, err)
	assert.Zero(t, changed.MMSImported)
	var body sql.NullString
	require.NoError(t, f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`SELECT body_text FROM message_bodies WHERE message_id = ?`), first.MessageIDs[0]).Scan(&body))
	assert.Empty(t, body.String)
	repeated, err := imp.ImportPath(t.Context(), dir)
	require.NoError(t, err)
	assert.Zero(t, repeated.MMSImported)
	assert.Zero(t, repeated.AttachmentsImported)
	assert.Empty(t, repeated.MessageIDs)
}

func TestImporterExcludesSMILFromMMSBody(t *testing.T) {
	const textPart = `<part seq="0" ct="text/plain" cl="note.txt" text="Meet at noon" />`
	smil := func(ct string) string {
		return `<part seq="-1" ct="` + ct + `" cl="smil.xml" text="&lt;smil&gt;&lt;body&gt;&lt;par&gt;&lt;text src=&quot;note.txt&quot;/&gt;&lt;/par&gt;&lt;/body&gt;&lt;/smil&gt;" />`
	}
	for name, parts := range map[string]string{
		"without SMIL":         textPart,
		"application/smil":     smil("application/smil") + textPart,
		"parameterized SMIL":   smil("Application/SMIL; charset=utf-8") + textPart,
		"application/smil+xml": smil("application/smil+xml") + textPart,
	} {
		t.Run(name, func(t *testing.T) {
			f := storetest.New(t)
			dir := t.TempDir()
			writeFile(t, filepath.Join(dir, "messages.xml"), `<smses><mms date="1717214460000" msg_box="1" m_id="mms-1"><parts>`+parts+`</parts><addrs><addr address="+15551234567" type="137" /></addrs></mms></smses>`)
			imp := NewImporter(f.Store, ImportOptions{OwnerPhone: "+15550000001", IncludeMMS: true})
			summary, err := imp.ImportPath(t.Context(), dir)
			require.NoError(t, err)
			require.Len(t, summary.MessageIDs, 1)
			var body, snippet sql.NullString
			require.NoError(t, f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`SELECT body_text FROM message_bodies WHERE message_id = ?`), summary.MessageIDs[0]).Scan(&body))
			require.NoError(t, f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`SELECT snippet FROM messages WHERE id = ?`), summary.MessageIDs[0]).Scan(&snippet))
			assert.Equal(t, "Meet at noon", body.String)
			assert.Equal(t, "Meet at noon", snippet.String)
		})
	}
}

func TestImporterSkipsEquivalentRawJSON(t *testing.T) {
	f := storetest.New(t)
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "messages.xml"), `<smses><sms address="+15551234567" date="1717214400000" type="1" body="a &lt; b &amp; c" /></smses>`)
	imp := NewImporter(f.Store, ImportOptions{OwnerPhone: "+15550000001", IncludeSMS: true})
	first, err := imp.ImportPath(t.Context(), dir)
	require.NoError(t, err)
	require.Len(t, first.MessageIDs, 1)
	id := first.MessageIDs[0]
	raw, err := f.Store.GetMessageRawContext(t.Context(), id)
	require.NoError(t, err)
	raw = bytes.ReplaceAll(raw, []byte("<"), []byte(`\u003c`))
	raw = bytes.ReplaceAll(raw, []byte("&"), []byte(`\u0026`))
	require.NoError(t, f.Store.UpsertMessageRawWithFormatContext(t.Context(), id, raw, RawFormat))
	repeated, err := imp.ImportPath(t.Context(), dir)
	require.NoError(t, err)
	assert.Zero(t, repeated.SMSImported)
	assert.Empty(t, repeated.MessageIDs)
}

func TestImporterRestoresAttachments(t *testing.T) {
	t.Run("loose file corrupted", func(t *testing.T) {
		f := storetest.New(t)
		dir := t.TempDir()
		attachments := filepath.Join(dir, "attachments")
		writeFile(t, filepath.Join(dir, "messages.xml"), `<smses><mms date="1717214460000" msg_box="2" m_id="one"><parts><part ct="image/png" data="aGVsbG8=" /></parts><addrs><addr address="+15551234567" type="151" /></addrs></mms></smses>`)
		imp := NewImporter(f.Store, ImportOptions{OwnerPhone: "+15550000001", AttachmentsDir: attachments, IncludeMMS: true, IncludeAttachments: true})
		_, err := imp.ImportPath(t.Context(), dir)
		require.NoError(t, err)
		var path string
		require.NoError(t, f.Store.DB().QueryRowContext(t.Context(), `SELECT storage_path FROM attachments`).Scan(&path))
		require.NoError(t, os.WriteFile(filepath.Join(attachments, filepath.FromSlash(path)), []byte("wrong"), 0o600))
		_, err = imp.ImportPath(t.Context(), dir)
		require.ErrorIs(t, err, packstore.ErrContentMismatch)
	})
	t.Run("enabled later", func(t *testing.T) {
		f := storetest.New(t)
		dir := t.TempDir()
		writeFile(t, filepath.Join(dir, "messages.xml"), `<smses><mms date="1717214460000" msg_box="2" m_id="mms-1"><parts><part ct="image/png" data="aGVsbG8=" /></parts><addrs><addr address="+15551234567" type="151" /></addrs></mms><mms date="1717214461000" msg_box="2" m_id="mms-2"><parts><part ct="image/png" data="aGVsbG8=" /></parts><addrs><addr address="+15551234567" type="151" /></addrs></mms></smses>`)
		imp := NewImporter(f.Store, ImportOptions{OwnerPhone: "+15550000001", AttachmentsDir: filepath.Join(dir, "attachments"), IncludeMMS: true})
		_, err := imp.ImportPath(t.Context(), dir)
		require.NoError(t, err)
		imp.opts.IncludeAttachments = true
		imp.opts.MaxAttachmentBytes = 1
		summary, err := imp.ImportPath(t.Context(), dir)
		require.ErrorContains(t, err, "exceeds maximum size")
		assert.Zero(t, summary.MMSImported)
		imp.opts.MaxAttachmentBytes = 0
		summary, err = imp.ImportPath(t.Context(), dir)
		require.NoError(t, err)
		assert.Zero(t, summary.MMSImported)
		assert.Equal(t, 2, summary.AttachmentsImported)
		assertAttachmentAtCanonicalPath(t, f.Store, filepath.Join(dir, "attachments"))
		// The other message still holds the same picture, so only the row is missing.
		_, err = f.Store.DB().ExecContext(t.Context(), `DELETE FROM attachments WHERE message_id = (SELECT MAX(id) FROM messages)`)
		require.NoError(t, err)
		summary, err = imp.ImportPath(t.Context(), dir)
		require.NoError(t, err)
		assert.Equal(t, 1, summary.AttachmentsImported)
	})
	t.Run("loose file deleted", func(t *testing.T) {
		f := storetest.New(t)
		dir := t.TempDir()
		attachments := filepath.Join(dir, "attachments")
		writeFile(t, filepath.Join(dir, "messages.xml"), `<smses><mms date="1717214460000" msg_box="2" m_id="one"><parts><part ct="image/png" data="aGVsbG8=" /></parts><addrs><addr address="+15551234567" type="151" /></addrs></mms></smses>`)
		imp := NewImporter(f.Store, ImportOptions{OwnerPhone: "+15550000001", AttachmentsDir: attachments, IncludeMMS: true, IncludeAttachments: true})
		_, err := imp.ImportPath(t.Context(), dir)
		require.NoError(t, err)
		var path string
		require.NoError(t, f.Store.DB().QueryRowContext(t.Context(), `SELECT storage_path FROM attachments`).Scan(&path))
		path = filepath.Join(attachments, filepath.FromSlash(path))
		require.NoError(t, os.Remove(path))
		summary, err := imp.ImportPath(t.Context(), dir)
		require.NoError(t, err)
		assert.Zero(t, summary.MMSImported)
		require.FileExists(t, path)
	})
	t.Run("pack file deleted", func(t *testing.T) {
		f := storetest.New(t)
		dir := t.TempDir()
		attachmentsDir := filepath.Join(dir, "attachments")
		writeFile(t, filepath.Join(dir, "messages.xml"), `<smses><mms date="1717214460000" msg_box="2" m_id="mms-1"><parts><part ct="image/png" data="aGVsbG8=" /></parts><addrs><addr address="+15551234567" type="151" /></addrs></mms></smses>`)
		imp := NewImporter(f.Store, ImportOptions{OwnerPhone: "+15550000001", AttachmentsDir: attachmentsDir, IncludeMMS: true, IncludeAttachments: true})
		_, err := imp.ImportPath(t.Context(), dir)
		require.NoError(t, err)
		var hash string
		require.NoError(t, f.Store.DB().QueryRowContext(t.Context(), `SELECT content_hash FROM attachments`).Scan(&hash))
		layout, err := packstore.NewLayout(attachmentsDir, packstore.LayoutOptions{Staging: packstore.StagingSameDirectory})
		require.NoError(t, err)
		maintainer, err := packstore.NewMaintainer(store.NewPackCatalog(f.Store), layout, packstore.MaintainerOptions{})
		require.NoError(t, err)
		t.Cleanup(func() { assert.NoError(t, maintainer.Close()) })
		_, err = maintainer.Pack(t.Context(), packstore.PackOptions{})
		require.NoError(t, err)
		summary, err := imp.ImportPath(t.Context(), dir)
		require.NoError(t, err)
		assert.Empty(t, summary.MessageIDs)
		assert.Zero(t, summary.AttachmentsImported)
		entry, err := f.Store.GetAttachmentPackEntry(t.Context(), hash)
		require.NoError(t, err)
		require.NotNil(t, entry)
		require.NoError(t, os.Remove(filepath.Join(attachmentsDir, "packs", entry.PackID[:2], entry.PackID+packstore.PackExt)))
		summary, err = imp.ImportPath(t.Context(), dir)
		require.NoError(t, err)
		assert.Zero(t, summary.MMSImported)
		assert.Equal(t, 1, summary.AttachmentsImported)
		// No pack pass runs here, as with loose_attachments = true.
		summary, err = imp.ImportPath(t.Context(), dir)
		require.NoError(t, err)
		assert.Empty(t, summary.MessageIDs)
		blobs, err := attachmentstore.New(store.NewPackCatalog(f.Store), attachmentsDir)
		require.NoError(t, err)
		t.Cleanup(func() { assert.NoError(t, blobs.Close()) })
		reader, _, err := blobs.Open(t.Context(), hash)
		require.NoError(t, err)
		t.Cleanup(func() { assert.NoError(t, reader.Close()) })
		data, err := io.ReadAll(reader)
		require.NoError(t, err)
		assert.Equal(t, "hello", string(data))
	})
}

func TestImportCountsUnpairedSurrogates(t *testing.T) {
	f := storetest.New(t)
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "one.xml"), `<smses><sms address="+15551234567" date="1717214400000" type="1" body="&#55357;&#56832; &#55357;"/></smses>`)
	writeFile(t, filepath.Join(dir, "two.xml"), `<smses><sms address="+15551234567" date="1717214401000" type="1" body="&#x0000DE00; &#65533; �"/></smses>`)
	imp := NewImporter(f.Store, ImportOptions{OwnerPhone: "+15550000001", IncludeSMS: true})
	summary, err := imp.ImportPath(t.Context(), dir)
	require.NoError(t, err)
	assert.Equal(t, 2, summary.UnpairedSurrogates)
}

func TestImportRepairsSurrogateBodies(t *testing.T) {
	f := storetest.New(t)
	dir := t.TempDir()
	imp := NewImporter(f.Store, ImportOptions{OwnerPhone: "+15550000001", IncludeSMS: true, IncludeMMS: true})
	write := func(body, state string) {
		writeFile(t, filepath.Join(dir, "messages.xml"), `<smses>
<sms address="+15551234567" date="1717214400000" type="1" body="`+body+`"/>
<sms address="+15551234567" date="1717214401000" type="`+state+`" body="`+body+`"/>
<mms date="1717214460000" msg_box="1"><parts><part ct="text/plain" text="`+body+`"/></parts><addrs><addr address="+15551234567" type="137"/></addrs></mms>
</smses>`)
	}
	write("hi ��", "6")
	first, err := imp.ImportPath(t.Context(), dir)
	require.NoError(t, err)
	require.Len(t, first.MessageIDs, 3)
	write("hi &#55357;&#56832;", "2")
	repaired, err := imp.ImportPath(t.Context(), dir)
	require.NoError(t, err)
	assert.Zero(t, repaired.SMSImported)
	assert.Zero(t, repaired.MMSImported)
	for _, id := range first.MessageIDs {
		var body string
		require.NoError(t, f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`SELECT body_text FROM message_bodies WHERE message_id = ?`), id).Scan(&body))
		assert.Equal(t, "hi 😀", body)
	}
}

func importOne(t *testing.T, imp *Importer, record string) ImportSummary {
	t.Helper()
	path := filepath.Join(t.TempDir(), "messages.xml")
	writeFile(t, path, "<smses>"+record+"</smses>")
	summary, err := imp.ImportPath(t.Context(), path)
	require.NoError(t, err)
	return summary
}

func archivedBody(t *testing.T, st *store.Store, id int64) string {
	t.Helper()
	var body string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT body_text FROM message_bodies WHERE message_id = ?`), id).Scan(&body))
	return body
}

const (
	smsRecord = `<sms address="+15551234567" date="1717214400000" type="1" body="%s"/>`
	mmsRecord = `<mms date="1717214460000" msg_box="1"><parts><part ct="text/plain" text="%s"/></parts><addrs><addr address="+15551234567" type="137"/></addrs></mms>`
)

func TestImportFindsOldSurrogateRows(t *testing.T) {
	const pair, party = "&#55357;&#56832;", "&#55356;&#57225;"
	for name, record := range map[string]string{"sms": smsRecord, "mms": mmsRecord} {
		t.Run(name, func(t *testing.T) {
			setup := func(t *testing.T) (*store.Store, func(string) ImportSummary) {
				t.Helper()
				st := storetest.New(t).Store
				imp := NewImporter(st, ImportOptions{OwnerPhone: "+15550000001", IncludeSMS: true, IncludeMMS: true})
				return st, func(body string) ImportSummary { return importOne(t, imp, fmt.Sprintf(record, body)) }
			}
			t.Run("literal emoji keeps its own row", func(t *testing.T) {
				st, run := setup(t)
				broken := run("��")
				literal := run("😀")
				require.Len(t, literal.MessageIDs, 1)
				assert.NotEqual(t, broken.MessageIDs, literal.MessageIDs)
				assert.Equal(t, "��", archivedBody(t, st, broken.MessageIDs[0]))
			})
			t.Run("literal emoji beside a pair", func(t *testing.T) {
				st, run := setup(t)
				old := run("😀��")
				repaired := run("😀" + pair)
				assert.Equal(t, old.MessageIDs, repaired.MessageIDs)
				assert.Equal(t, "😀😀", archivedBody(t, st, old.MessageIDs[0]))
			})
			t.Run("repaired row is not claimed by another emoji", func(t *testing.T) {
				st, run := setup(t)
				old := run("��")
				require.Equal(t, old.MessageIDs, run(pair).MessageIDs)
				other := run(party)
				require.Len(t, other.MessageIDs, 1)
				assert.NotEqual(t, old.MessageIDs, other.MessageIDs)
				assert.Equal(t, "😀", archivedBody(t, st, old.MessageIDs[0]))
				assert.Empty(t, run(pair).MessageIDs)
				assert.Empty(t, run(party).MessageIDs)
			})
		})
	}
}

func TestImportRepairsSurrogateContactName(t *testing.T) {
	st := storetest.New(t).Store
	imp := NewImporter(st, ImportOptions{OwnerPhone: "+15550000001", IncludeSMS: true})
	const record = `<sms address="+15551234567" date="1717214400000" type="1" body="hi" contact_name="%s"/>`
	name := func() (name string) {
		require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT display_name FROM participants WHERE phone_number = '+15551234567'`).Scan(&name))
		return name
	}
	importOne(t, imp, fmt.Sprintf(record, "Alex ��"))
	before, err := st.ParticipantDisplayNameRevision()
	require.NoError(t, err)
	importOne(t, imp, fmt.Sprintf(record, "Alex &#55357;&#56832;"))
	assert.Equal(t, "Alex 😀", name())
	after, err := st.ParticipantDisplayNameRevision()
	require.NoError(t, err)
	assert.Greater(t, after, before)

	_, err = st.DB().ExecContext(t.Context(), `UPDATE participants SET display_name = 'Sam' WHERE phone_number = '+15551234567'`)
	require.NoError(t, err)
	importOne(t, imp, fmt.Sprintf(record, "Alex &#55357;&#56832;"))
	assert.Equal(t, "Sam", name())
}
