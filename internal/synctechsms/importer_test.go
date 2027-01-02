package synctechsms

import (
	"bytes"
	"database/sql"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/packstore"
	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/attachmentstore"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/activityrecord"
	"go.kenn.io/msgvault/internal/store/packcatalog"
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
	assert.Equal(t, activityrecord.DirectionInbound, testutil.MessageDirection(t, f.Store, "hello from sms"))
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
	var title string
	require.NoError(t, f.Store.DB().QueryRowContext(t.Context(), "SELECT c.title FROM conversations c JOIN messages m ON m.conversation_id=c.id").Scan(&title))
	assert.Equal(t, "(Unknown)", title)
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
		IncludeMMS:         true,
		IncludeAttachments: true,
	})
	summary, err := imp.ImportPath(t.Context(), dir)
	require.Error(err, "ImportPath")
	assert.Contains(err.Error(), "attachments directory is required", "ImportPath error")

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
		{name: "cc only", to: []string{"Me <+15550000001>"}, recipient: `<addr address="+15550000003" type="130" />`, cc: []string{"+15550000003"}},
		{name: "bcc only", to: []string{"Me <+15550000001>"}, recipient: `<addr address="+15550000003" type="129" />`, bcc: []string{"+15550000003"}},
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
	t.Run("missing video keeps size warning", func(t *testing.T) {
		f := storetest.New(t)
		dir := t.TempDir()
		path := filepath.Join(dir, "messages.xml")
		const backup = `<smses><mms date="1717214460000" msg_box="2" m_id="one"><parts><part ct="image/png" data="YQ==" /><part ct="video/mp4" data="aGVsbG8=" /></parts><addrs><addr address="+15551234567" type="151" /></addrs></mms></smses>`
		imp := NewImporter(f.Store, ImportOptions{OwnerPhone: "+15550000001", AttachmentsDir: filepath.Join(dir, "attachments"), IncludeMMS: true, IncludeAttachments: true, MaxAttachmentBytes: 1})
		writeFile(t, path, backup)
		summary, err := imp.ImportPath(t.Context(), dir)
		require.NoError(t, err)
		require.Equal(t, 1, summary.AttachmentsTooLarge)
		src, err := f.Store.GetSourceByTypeAndIdentifier(t.Context(), SourceType, imp.opts.OwnerPhone)
		require.NoError(t, err)

		imp.opts.MaxAttachmentBytes = 0
		writeFile(t, path, strings.Replace(backup, "aGVsbG8=", "null", 1))
		for range 2 { // Import the changed backup, then repeat it unchanged.
			_, err = imp.ImportPath(t.Context(), dir)
			require.NoError(t, err)
			items, err := f.Store.ListUnresolvedSyncItemErrors(t.Context(), src.ID)
			require.NoError(t, err)
			require.Len(t, items, 1)
			assert.Equal(t, store.SynctechAttachmentsTooLarge, items[0].ErrorKind)
		}
	})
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
		summary, err := imp.ImportPath(t.Context(), dir)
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
		maintainer, err := packstore.NewMaintainer(packcatalog.New(f.Store), layout, packstore.MaintainerOptions{})
		require.NoError(t, err)
		t.Cleanup(func() { assert.NoError(t, maintainer.Close()) })
		_, err = maintainer.Pack(t.Context(), packstore.PackOptions{})
		require.NoError(t, err)
		summary, err := imp.ImportPath(t.Context(), dir)
		require.NoError(t, err)
		assert.Empty(t, summary.MessageIDs)
		assert.Zero(t, summary.AttachmentsImported)
		entry, err := packcatalog.New(f.Store).GetAttachmentPackEntry(t.Context(), hash)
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
		blobs, err := attachmentstore.New(packcatalog.New(f.Store), attachmentsDir)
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

func TestImporterKeepsSenderNameApartFromPhoneNumber(t *testing.T) {
	f := storetest.New(t)
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "messages.xml"), `<smses count="2">
  <sms address="+15551234567" date="1717214400000" type="1" body="from the contact" contact_name="Alice" />
  <sms address="X5551234567" date="1717214500000" type="1" body="from a name" contact_name="null" />
</smses>`)
	imp := NewImporter(f.Store, ImportOptions{OwnerPhone: "+15550000001", IncludeSMS: true})
	_, err := imp.ImportPath(t.Context(), dir)
	require.NoError(t, err)
	assertMessageCount(t, f.Store, 2)
	assertConversationCount(t, f.Store, 2)
	sender, _, err := f.Store.ParticipantByIdentifierContext(t.Context(), ParticipantIdentifierType, "X5551234567")
	require.NoError(t, err)
	var got int64
	require.NoError(t, f.Store.DB().QueryRowContext(t.Context(), `SELECT sender_id FROM messages WHERE snippet = 'from a name'`).Scan(&got))
	assert.Equal(t, sender, got)
}

func TestImporterKeepsMessagesBeforeDamagedRecord(t *testing.T) {
	f := storetest.New(t)
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "messages.xml"), `<smses><sms address="+15551234567" date="1717214400000" type="1" body="saved" /><sms address="`)
	imp := NewImporter(f.Store, ImportOptions{OwnerPhone: "+15550000001", IncludeSMS: true})
	summary, err := imp.ImportPath(t.Context(), dir)
	require.Error(t, err)
	assert.Zero(t, summary.FilesImported)
	assert.Equal(t, 1, summary.SMSImported)
	assertMessageCount(t, f.Store, 1)
}

const mmsWithoutID = `<mms date="1717214460000" msg_box="2"><parts><part ct="text/plain" text="body" /></parts><addrs><addr address="+15551234567" type="151" /></addrs></mms>`

func TestImporterContinuesPastDamagedRecord(t *testing.T) {
	const before = `<sms address="+15551234567" date="1717214400000" type="1" body="before" />`
	const after = `<sms address="+15551234567" date="1717214500000" type="1" body="after" />`
	for _, tc := range []struct{ name, record string }{
		{"control character", `<sms address="+15551234567" date="1717214450000" type="1" body="a&#1;b" />`},
		{"date after year 9999", `<sms address="+15551234567" date="99999999999999999" type="1" body="odd" />`},
		{"draft without a number", `<sms address="" date="1717214450000" type="3" body="draft" />`},
		{"received without a number", `<sms date="1717214450000" type="1" body="received" contact_name="Alice" />`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := storetest.New(t)
			dir := t.TempDir()
			writeFile(t, filepath.Join(dir, "messages.xml"), "<smses>"+before+tc.record+after+"</smses>")
			imp := NewImporter(f.Store, ImportOptions{OwnerPhone: "+15550000001", IncludeSMS: true})
			for _, want := range []int{3, 0} { // Repeat the import unchanged.
				summary, err := imp.ImportPath(t.Context(), dir)
				require.NoError(t, err)
				assert.Equal(t, want, summary.SMSImported)
				assertMessageCount(t, f.Store, 3)
			}
		})
	}
}

func TestImporterSMSWithoutNumberHasNoOtherPerson(t *testing.T) {
	const owner = "+15550000001"
	for _, tc := range []struct {
		name, address string
		sender        string // of the received text
		members       int
	}{
		{"blank", "", "", 1},
		{"null", "null", "", 1},
		{"placeholder", "insert-address-token", "", 1},
		{"short code", "12345", "12345", 2},
		{"name", "MyBank", "MyBank", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := storetest.New(t)
			dir := t.TempDir()
			writeFile(t, filepath.Join(dir, "messages.xml"), `<smses><sms address="`+tc.address+`" date="1717214450000" type="1" body="received" /><sms address="`+tc.address+`" date="1717214460000" type="3" body="draft" /></smses>`)
			_, err := NewImporter(f.Store, ImportOptions{OwnerPhone: owner, IncludeSMS: true}).ImportPath(t.Context(), dir)
			require.NoError(t, err)
			rows, err := f.Store.DB().QueryContext(t.Context(), `SELECT COALESCE(p.phone_number,
				(SELECT MIN(pi.identifier_value) FROM participant_identifiers pi WHERE pi.participant_id = p.id), '')
				FROM messages m LEFT JOIN participants p ON p.id = m.sender_id ORDER BY m.sent_at`)
			require.NoError(t, err)
			defer func() { require.NoError(t, rows.Close()) }()
			var senders []string
			for rows.Next() {
				var sender string
				require.NoError(t, rows.Scan(&sender))
				senders = append(senders, sender)
			}
			require.NoError(t, rows.Err())
			assert.Equal(t, []string{tc.sender, owner}, senders)
			assertConversationCount(t, f.Store, 1)
			var members int
			require.NoError(t, f.Store.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM conversation_participants`).Scan(&members))
			assert.Equal(t, tc.members, members)
		})
	}
}

func TestImporterKeepsMMSWithDamagedAttachment(t *testing.T) {
	f := storetest.New(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "messages.xml")
	const backup = `<smses><mms date="1717214460000" msg_box="1" m_id="one"><parts><part ct="image/png" cl="broken.png" data="%%%" /><part ct="image/png" cl="good.png" data="YQ==" /><part ct="text/plain" text="hello" /></parts><addrs><addr address="+15551234567" type="137" /></addrs></mms></smses>`
	writeFile(t, path, backup)
	imp := NewImporter(f.Store, ImportOptions{OwnerPhone: "+15550000001", AttachmentsDir: filepath.Join(dir, "attachments"), IncludeMMS: true, IncludeAttachments: true})
	summary, err := imp.ImportPath(t.Context(), path)
	require.NoError(t, err)
	assert.Equal(t, 1, summary.MMSImported)
	assert.Equal(t, 1, summary.AttachmentsImported)
	require.Len(t, summary.MessageIDs, 1)
	refs, err := f.Store.MessageMIMEAttachmentsContext(t.Context(), summary.MessageIDs[0])
	require.NoError(t, err)
	states := make(map[string]attachmentpolicy.DownloadState)
	for _, ref := range refs {
		states[ref.Filename] = ref.State
	}
	assert.Len(t, refs, 2)
	assert.Equal(t, attachmentpolicy.StateUnavailable, states["broken.png"])
	src, err := f.Store.GetMessageSourceContext(t.Context(), summary.MessageIDs[0])
	require.NoError(t, err)
	pending, err := f.Store.SummarizeUnresolved(t.Context(), src.ID)
	require.NoError(t, err)
	assert.Equal(t, []store.UnresolvedItemGroup{{Cause: store.UnresolvedCauseAttachments, Count: 1, Examples: []string{"+15551234567 · 2024-06-01"}}}, pending.Groups)

	summary, err = imp.ImportPath(t.Context(), path)
	require.NoError(t, err)
	assert.Empty(t, summary.MessageIDs, "an unchanged backup writes nothing")
}

func TestImporterKeepsRecordsWithDifferentInvalidDatesApart(t *testing.T) {
	for _, tc := range []struct{ name, record string }{
		{"sms", `<sms address="+15551234567" date="%s" type="1" body="same" />`},
		{"mms with ID", `<mms m_id="same" date="%s" msg_box="1"><parts><part ct="text/plain" text="same" /></parts><addrs><addr address="+15551234567" type="137" /></addrs></mms>`},
		{"mms without ID", `<mms date="%s" msg_box="1"><parts><part ct="text/plain" text="same" /></parts><addrs><addr address="+15551234567" type="137" /></addrs></mms>`},
		{"call", `<call number="+15551234567" date="%s" type="3" duration="0" />`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := storetest.New(t)
			path := filepath.Join(t.TempDir(), "backup.xml")
			root := "smses"
			if tc.name == "call" {
				root = "calls"
			}
			body := strings.ReplaceAll(tc.record, "%s", "99999999999999990") + strings.ReplaceAll(tc.record, "%s", "99999999999999991")
			writeFile(t, path, "<"+root+">"+body+"</"+root+">")
			imp := NewImporter(f.Store, ImportOptions{OwnerPhone: "+15550000001", IncludeSMS: true, IncludeMMS: true, IncludeCalls: true})
			for range 2 {
				_, err := imp.ImportPath(t.Context(), path)
				require.NoError(t, err)
				assertMessageCount(t, f.Store, 2)
			}
		})
	}
}

func TestImporterKeepsDamageWarningUntilTheFileIsSaved(t *testing.T) {
	const backup = `<smses><mms date="1717214460000" msg_box="1" m_id="one"><parts><part ct="image/png" cl="good.png" data="YQ==" /><part ct="image/png" cl="broken.png" data="DATA" /></parts><addrs><addr address="+15551234567" type="137" /></addrs></mms></smses>`
	f := storetest.New(t)
	dir := t.TempDir()
	path, attachments := filepath.Join(dir, "messages.xml"), filepath.Join(dir, "attachments")
	imp := NewImporter(f.Store, ImportOptions{OwnerPhone: "+15550000001", AttachmentsDir: attachments, IncludeMMS: true, IncludeAttachments: true})
	src, err := f.Store.GetOrCreateSource(SourceType, imp.opts.OwnerPhone)
	require.NoError(t, err)
	run := func(data string) error {
		writeFile(t, path, strings.Replace(backup, "DATA", data, 1))
		_, err := imp.ImportPath(t.Context(), path)
		return err
	}
	warnings := func() int {
		items, err := f.Store.ListUnresolvedSyncItemErrors(t.Context(), src.ID)
		require.NoError(t, err)
		return len(items)
	}

	// A file in place of the folder makes each save fail.
	writeFile(t, attachments, "")
	require.Error(t, run("%%%"))
	assert.Equal(t, 1, warnings())
	require.Error(t, run("Yg=="))
	assert.Equal(t, 1, warnings(), "a failed save recovers nothing")

	require.NoError(t, os.Remove(attachments))
	require.NoError(t, run("null"))
	assert.Equal(t, 1, warnings(), "a backup without the file recovers nothing")
	require.NoError(t, run("Yg=="))
	assert.Zero(t, warnings())
}

func TestImporterDamagedAttachmentAndLaterBackups(t *testing.T) {
	const backup = `<smses><mms date="1717214460000" msg_box="1" m_id="one"><parts><part ct="image/png" cl="photo.png" data="DATA" /></parts><addrs><addr address="+15551234567" type="137" /></addrs></mms></smses>`
	damaged, intact := strings.Replace(backup, "DATA", "%%%", 1), strings.Replace(backup, "DATA", "YQ==", 1)
	for _, tc := range []struct {
		name    string
		backups []string
	}{
		{"a later backup has the file", []string{damaged, intact}},
		{"a later backup damaged the file", []string{intact, damaged}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := storetest.New(t)
			dir := t.TempDir()
			path := filepath.Join(dir, "messages.xml")
			imp := NewImporter(f.Store, ImportOptions{OwnerPhone: "+15550000001", AttachmentsDir: filepath.Join(dir, "attachments"), IncludeMMS: true, IncludeAttachments: true})
			var messageID int64
			for _, content := range tc.backups {
				writeFile(t, path, content)
				summary, err := imp.ImportPath(t.Context(), path)
				require.NoError(t, err)
				require.Len(t, summary.MessageIDs, 1)
				messageID = summary.MessageIDs[0]
			}
			refs, err := f.Store.MessageMIMEAttachmentsContext(t.Context(), messageID)
			require.NoError(t, err)
			require.Len(t, refs, 1)
			assert.NotEmpty(t, refs[0].ContentHash)
			assert.NotEqual(t, attachmentpolicy.StateUnavailable, refs[0].State)
			src, err := f.Store.GetMessageSourceContext(t.Context(), messageID)
			require.NoError(t, err)
			pending, err := f.Store.SummarizeUnresolved(t.Context(), src.ID)
			require.NoError(t, err)
			assert.Empty(t, pending.Groups)

			summary, err := imp.ImportPath(t.Context(), path)
			require.NoError(t, err)
			assert.Empty(t, summary.MessageIDs, "an unchanged backup writes nothing")
		})
	}
}

func TestImporterRepeatedMMSWithoutID(t *testing.T) {
	f := storetest.New(t)
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "messages.xml"), "<smses>"+mmsWithoutID+mmsWithoutID+"</smses>")
	imp := NewImporter(f.Store, ImportOptions{OwnerPhone: "+15550000001", IncludeMMS: true})
	summary, err := imp.ImportPath(t.Context(), dir)
	require.NoError(t, err)
	assert.Equal(t, 2, summary.RecordsProcessed)
	assert.Equal(t, 1, summary.MMSImported)
	assert.Len(t, summary.MessageIDs, 1)
	assertMessageCount(t, f.Store, 1)
}

func TestImporterMMSWithoutIDMatchesPendingLegacyKey(t *testing.T) {
	f := storetest.New(t)
	dir := t.TempDir()
	withID := strings.Replace(mmsWithoutID, "<mms ", `<mms m_id="body" `, 1)
	writeFile(t, filepath.Join(dir, "messages.xml"), "<smses>"+withID+mmsWithoutID+"</smses>")
	imp := NewImporter(f.Store, ImportOptions{OwnerPhone: "+15550000001", IncludeMMS: true})
	for range 2 {
		_, err := imp.ImportPath(t.Context(), dir)
		require.NoError(t, err)
		assertMessageCount(t, f.Store, 1)
	}
}

func TestImporterDoesNotRetryFailedBatch(t *testing.T) {
	f := storetest.New(t)
	if f.Store.IsPostgreSQL() {
		t.Skip("SQLite trigger injection")
	}
	_, err := f.Store.DB().ExecContext(t.Context(), `CREATE TRIGGER reject_message BEFORE INSERT ON messages BEGIN SELECT RAISE(ABORT, 'synthetic insert failure'); END`)
	require.NoError(t, err)
	dir := t.TempDir()
	const sms = `<sms address="+15551234567" date="1717214400000" type="1" body="text" />`
	writeFile(t, filepath.Join(dir, "messages.xml"), "<smses>"+sms+sms+"</smses>")
	imp := NewImporter(f.Store, ImportOptions{OwnerPhone: "+15550000001", IncludeSMS: true})
	_, err = imp.ImportPath(t.Context(), dir)
	require.Error(t, err)
	assert.Equal(t, 1, strings.Count(err.Error(), "synthetic insert failure"))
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

func TestImportKeepsOtherEmojiBesideRepairedRow(t *testing.T) {
	f := storetest.New(t)
	dir := t.TempDir()
	imp := NewImporter(f.Store, ImportOptions{OwnerPhone: "+15550000001", IncludeSMS: true, IncludeMMS: true})
	run := func(body string) []int64 {
		writeFile(t, filepath.Join(dir, "messages.xml"), `<smses>
<sms address="+15551234567" date="1717214400000" type="1" body="`+body+`"/>
<sms address="+15551234567" date="1717214401000" type="2" body="`+body+`"/>
<mms date="1717214460000" msg_box="1"><parts><part ct="text/plain" text="`+body+`"/></parts><addrs><addr address="+15551234567" type="137"/></addrs></mms>
</smses>`)
		summary, err := imp.ImportPath(t.Context(), dir)
		require.NoError(t, err)
		return summary.MessageIDs
	}
	bodies := func(ids []int64) []string {
		out := make([]string, len(ids))
		for n, id := range ids {
			require.NoError(t, f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`SELECT body_text FROM message_bodies WHERE message_id = ?`), id).Scan(&out[n]))
		}
		return out
	}
	first := run("hi ��")
	require.Len(t, first, 3)
	assert.Equal(t, first, run("hi 😀"))
	assert.Empty(t, run("hi 😀"))
	other := run("hi 🎉")
	require.Len(t, other, 3)
	for _, id := range other {
		assert.NotContains(t, first, id)
	}
	assert.Equal(t, []string{"hi 😀", "hi 😀", "hi 😀"}, bodies(first))
	assert.Equal(t, []string{"hi 🎉", "hi 🎉", "hi 🎉"}, bodies(other))
}

func TestImportRepairsPendingSurrogateRow(t *testing.T) {
	f := storetest.New(t)
	dir := t.TempDir()
	const sms = `<sms address="+15551234567" date="1717214400000" type="1" body="`
	writeFile(t, filepath.Join(dir, "messages.xml"), "<smses>"+sms+`hi ��"/>`+sms+`hi 😀"/></smses>`)
	imp := NewImporter(f.Store, ImportOptions{OwnerPhone: "+15550000001", IncludeSMS: true})
	_, err := imp.ImportPath(t.Context(), dir)
	require.NoError(t, err)
	assertMessageCount(t, f.Store, 1)
}

func TestUnknownContactName(t *testing.T) {
	for _, tc := range []struct{ label, next string }{
		{"fresh", "Ann Lee"},
		{"legacy unchanged", "(Unknown)"},
		{"legacy self", "(Unknown)"},
		{"legacy renamed", "Ann Lee"},
	} {
		t.Run(tc.label, func(t *testing.T) {
			f := storetest.New(t)
			dir := t.TempDir()
			ctx := t.Context()
			owner, initialName := "+15550000001", ""
			if tc.label == "legacy self" {
				owner, initialName = "+15551234567", "Me"
			}
			imp := NewImporter(f.Store, ImportOptions{OwnerPhone: owner, IncludeSMS: true})
			importName := func(name string) {
				t.Helper()
				writeFile(t, filepath.Join(dir, "messages.xml"), `<smses count="1"><sms address="+15551234567" date="1717214400000" type="1" body="hello" read="1" contact_name="`+name+`" /></smses>`)
				_, err := imp.ImportPath(ctx, dir)
				require.NoError(t, err)
			}
			check := func(wantName, wantTitle string) {
				t.Helper()
				var name, title string
				require.NoError(t, f.Store.DB().QueryRowContext(ctx, `SELECT COALESCE(p.display_name, ''), c.title FROM messages m JOIN participants p ON p.id=m.sender_id JOIN conversations c ON c.id=m.conversation_id`).Scan(&name, &title))
				assert.Equal(t, wantName, name)
				assert.Equal(t, wantTitle, title)
			}
			importName("(Unknown)")
			check(initialName, "+15551234567")
			var count int
			require.NoError(t, f.Store.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM participant_contact_observations WHERE address_kind='display_name' AND original_value='(Unknown)'`).Scan(&count))
			assert.Zero(t, count)
			if strings.HasPrefix(tc.label, "legacy") {
				var sourceID, conversationID, senderID int64
				require.NoError(t, f.Store.DB().QueryRowContext(ctx, `SELECT source_id, conversation_id, sender_id FROM messages`).Scan(&sourceID, &conversationID, &senderID))
				require.NoError(t, imp.recordNativeContactName(ctx, sourceID, conversationID, senderID, "(Unknown)"))
				_, err := f.Store.DB().ExecContext(ctx, `UPDATE participants SET display_name='(Unknown)' WHERE phone_number='+15551234567'`)
				require.NoError(t, err)
				_, err = f.Store.DB().ExecContext(ctx, `UPDATE conversations SET title='(Unknown)' WHERE id IN (SELECT conversation_id FROM messages)`)
				require.NoError(t, err)
			}
			importName(tc.next)
			if strings.HasPrefix(tc.label, "legacy") {
				require.NoError(t, f.Store.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM participant_contact_observations WHERE address_kind='display_name' AND original_value='(Unknown)' AND superseded_at IS NOT NULL`).Scan(&count))
				assert.Equal(t, 1, count)
				page, err := f.Store.SearchChatsContext(ctx, store.ChatDiscoveryQuery{Query: "unknown", Limit: 10, LiveMembership: true})
				require.NoError(t, err)
				assert.Empty(t, page.Results)
			}
			if tc.next == "(Unknown)" {
				check(initialName, "+15551234567")
				return
			}
			check("Ann Lee", "Ann Lee")
			importName("(Unknown)")
			check("Ann Lee", "Ann Lee")
		})
	}
}

func TestUnknownConversationTitle(t *testing.T) {
	for _, tc := range []struct{ label, xml, title string }{
		{"call", `<calls count="1"><call number="+15551234567" duration="42" date="1717218000000" type="1" presentation="1" contact_name="(Unknown)" /></calls>`, "+15551234567"},
		{"mms", `<smses count="1"><mms date="1717214460000" msg_box="2" m_id="mms-1" contact_name="(Unknown)">
			<parts><part seq="0" ct="text/plain" text="hello" /></parts>
			<addrs><addr address="+15550000001" type="137" /><addr address="+15551234567" type="151" /></addrs>
		</mms></smses>`, "+15551234567"},
		{"unsaved group", `<smses count="1"><mms date="1717214460000" msg_box="1" m_id="mms-1" contact_name="(Unknown), (Unknown)">
			<parts><part seq="0" ct="text/plain" text="hello" /></parts>
			<addrs><addr address="+15551234567" type="137" /><addr address="+15550000001" type="151" /><addr address="+15551234568" type="151" /></addrs>
		</mms></smses>`, "+15551234567, +15551234568"},
	} {
		t.Run(tc.label, func(t *testing.T) {
			f := storetest.New(t)
			dir := t.TempDir()
			writeFile(t, filepath.Join(dir, "backup.xml"), tc.xml)
			imp := NewImporter(f.Store, ImportOptions{OwnerPhone: "+15550000001", IncludeSMS: true, IncludeCalls: true, IncludeMMS: true})
			_, err := imp.ImportPath(t.Context(), dir)
			require.NoError(t, err)
			var title string
			require.NoError(t, f.Store.DB().QueryRowContext(t.Context(), "SELECT c.title FROM conversations c JOIN messages m ON m.conversation_id=c.id").Scan(&title))
			assert.Equal(t, tc.title, title)
		})
	}
}

func TestUnknownOtherPhoneOwner(t *testing.T) {
	f := storetest.New(t)
	dir := t.TempDir()
	for _, phone := range []struct{ owner, name string }{
		{"+15550000002", "Ann Lee"},
		{"+15550000001", "(Unknown)"},
	} {
		writeFile(t, filepath.Join(dir, "backup.xml"), `<smses><sms address="+15551234567" date="1717214400000" type="1" body="hello" contact_name="`+phone.name+`" /></smses>`)
		imp := NewImporter(f.Store, ImportOptions{OwnerPhone: phone.owner, IncludeSMS: true})
		_, err := imp.ImportPath(t.Context(), dir)
		require.NoError(t, err)
	}
	var title string
	require.NoError(t, f.Store.DB().QueryRowContext(t.Context(), `SELECT c.title FROM conversations c JOIN messages m ON m.conversation_id=c.id JOIN participants p ON p.id=m.sender_id JOIN sources s ON s.id=c.source_id WHERE p.phone_number='+15551234567' AND s.identifier='+15550000001'`).Scan(&title))
	assert.Equal(t, "+15551234567", title)
}

func TestUnknownTitlesStayNumbers(t *testing.T) {
	f := storetest.New(t)
	ctx := t.Context()
	imp := NewImporter(f.Store, ImportOptions{OwnerPhone: "+15550000001", IncludeSMS: true, IncludeMMS: true, IncludeCalls: true})
	importXML := func(xml string) {
		t.Helper()
		dir := t.TempDir()
		writeFile(t, filepath.Join(dir, "backup.xml"), xml)
		_, err := imp.ImportPath(ctx, dir)
		require.NoError(t, err)
	}
	titles := func() []string {
		t.Helper()
		rows, err := f.Store.DB().QueryContext(ctx, "SELECT title FROM conversations WHERE source_conversation_id LIKE 'text:%' ORDER BY title")
		require.NoError(t, err)
		defer func() { _ = rows.Close() }()
		var got []string
		for rows.Next() {
			var title string
			require.NoError(t, rows.Scan(&title))
			got = append(got, title)
		}
		require.NoError(t, rows.Err())
		return got
	}
	importXML(`<smses><sms address="+15551234567" date="1717214400000" type="1" body="hello" contact_name="(Unknown)" />
		<mms date="1717214460000" msg_box="1" m_id="mms-1" contact_name="(Unknown)"><parts><part seq="0" ct="text/plain" text="hello" /></parts>
		<addrs><addr address="+15551234567" type="137" /><addr address="+15550000001" type="151" /><addr address="+15551234568" type="151" /></addrs></mms></smses>`)
	numbers := []string{"+15551234567", "+15551234567, +15551234568"}
	assert.Equal(t, numbers, titles())

	importXML(`<calls><call number="+15551234567" duration="42" date="1717218000000" type="1" presentation="1" contact_name="Ann" /></calls>`)
	importXML(`<calls><call number="+15551234567" duration="42" date="1717218001000" type="1" presentation="1" contact_name="Ann Lee" /></calls>`)
	// A title built from the old name would now be stale.
	assert.Equal(t, numbers, titles())
}

func TestUnknownPaddedName(t *testing.T) {
	f := storetest.New(t)
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "backup.xml"), `<smses><sms address="+15551234567" date="1717214400000" type="1" body="hello" contact_name=" (Unknown) " /></smses>`)
	imp := NewImporter(f.Store, ImportOptions{OwnerPhone: "+15550000001", IncludeSMS: true})
	for range 2 {
		_, err := imp.ImportPath(t.Context(), dir)
		require.NoError(t, err)
		var title, name string
		require.NoError(t, f.Store.DB().QueryRowContext(t.Context(), "SELECT c.title, COALESCE(p.display_name,'') FROM conversations c JOIN messages m ON m.conversation_id=c.id JOIN participants p ON p.id=m.sender_id").Scan(&title, &name))
		assert.Equal(t, " (Unknown) ", title)
		assert.Equal(t, " (Unknown) ", name)
	}
}

func TestUnknownReplay(t *testing.T) {
	const mms = `<mms date="1717214460000" msg_box="1" m_id="mms-1" contact_name="Ann Lee"><parts><part seq="0" ct="text/plain" text="hello" /></parts><addrs><addr address="+15551234567" type="137" /><addr address="+15550000001" type="151" /></addrs></mms>`
	for _, tc := range []struct{ label, records, name, storedTitle, replayTitle string }{
		{"direct MMS", mms, "Ann Lee", "(Unknown)", "+15551234567"},
		{"group MMS", strings.Replace(mms, "</addrs>", `<addr address="+15551234568" type="151" /></addrs>`, 1), "", "(Unknown), (Unknown)", "+15551234567, +15551234568"},
	} {
		t.Run(tc.label, func(t *testing.T) {
			f := storetest.New(t)
			ctx := t.Context()
			dir := t.TempDir()
			writeFile(t, filepath.Join(dir, "backup.xml"), "<smses>"+tc.records+"</smses>")
			imp := NewImporter(f.Store, ImportOptions{OwnerPhone: "+15550000001", IncludeSMS: true, IncludeMMS: true})
			var ids []int64
			for replay := range 2 {
				if replay == 1 {
					// Earlier imports left the sender out of the search entry.
					for _, id := range ids {
						require.NoError(t, f.Store.UpsertFTSContext(ctx, id, "", "hello", "", "", ""))
					}
					_, err := f.Store.DB().ExecContext(ctx, f.Store.Rebind("UPDATE conversations SET title=? WHERE id IN (SELECT conversation_id FROM messages)"), tc.storedTitle)
					require.NoError(t, err)
					_, err = f.Store.DB().ExecContext(ctx, "UPDATE participants SET display_name='(Unknown)' WHERE phone_number <> '+15550000001'")
					require.NoError(t, err)
				}
				summary, err := imp.ImportPath(ctx, dir)
				require.NoError(t, err)
				ids = summary.MessageIDs
				var title, name string
				require.NoError(t, f.Store.DB().QueryRowContext(ctx, "SELECT c.title, COALESCE(p.display_name,'') FROM conversations c JOIN messages m ON m.conversation_id=c.id JOIN participants p ON p.id=m.sender_id LIMIT 1").Scan(&title, &name))
				assert.Equal(t, tc.name, name)
				if replay == 1 {
					assert.Equal(t, tc.replayTitle, title)
				} else if tc.name != "" {
					assert.Equal(t, tc.name, title)
				}
				var count int
				require.NoError(t, f.Store.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM participant_contact_observations WHERE address_kind='display_name' AND original_value='Ann Lee' AND superseded_at IS NULL").Scan(&count))
				if tc.name == "" {
					assert.Zero(t, count)
				} else {
					assert.Positive(t, count)
				}
			}
		})
	}
}

func TestUnknownPartialImport(t *testing.T) {
	f := storetest.New(t)
	ctx := t.Context()
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "backup.xml"), `<smses><sms address="72345" date="1717214400000" type="1" body="hello" contact_name="(Unknown)" /><sms`)
	imp := NewImporter(f.Store, ImportOptions{OwnerPhone: "+15550000001", IncludeSMS: true})
	_, err := imp.ImportPath(ctx, dir)
	require.Error(t, err)
	var title string
	require.NoError(t, f.Store.DB().QueryRowContext(ctx, "SELECT c.title FROM conversations c JOIN messages m ON m.conversation_id=c.id").Scan(&title))
	assert.Equal(t, "72345", title)
}

func TestImporterMMSChatTypes(t *testing.T) {
	st := storetest.New(t).Store
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "messages.xml"), `<smses>
 <mms date="1717214460000" msg_box="2" m_id="direct"><addrs><addr address="+15550000002" type="151"/></addrs></mms>
 <mms date="1717214460000" msg_box="2" m_id="group"><addrs><addr address="+15550000002" type="151"/><addr address="+15550000003" type="151"/></addrs></mms>
 </smses>`)
	imp := NewImporter(st, ImportOptions{OwnerPhone: "+15550000001", IncludeMMS: true})
	for pass := range 3 {
		_, err := imp.ImportPath(t.Context(), dir)
		require.NoError(t, err)
		assertMessageCount(t, st, 2)
		var groups int
		require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT count(*) FROM conversations WHERE conversation_type='group_chat'`).Scan(&groups))
		assert.Equal(t, 1, groups)
		assertConversationCount(t, st, 2)
		if pass == 0 {
			_, err = st.DB().ExecContext(t.Context(), `UPDATE conversations SET conversation_type='direct_chat' WHERE conversation_type='group_chat'`)
			require.NoError(t, err)
		}
	}
}

func TestImporterMMSMissingFrom(t *testing.T) {
	const owner = "+15550000001"
	ctx := t.Context()
	st := storetest.New(t).Store
	path := filepath.Join(t.TempDir(), "messages.xml")
	writeFile(t, path, `<smses><mms date="1717214460000" msg_box="1" address="+15550000002"><addrs><addr address="+15550000001" type="151"/></addrs></mms></smses>`)
	imp := NewImporter(st, ImportOptions{OwnerPhone: owner, IncludeMMS: true})
	for pass := range 3 {
		summary, err := imp.ImportPath(ctx, path)
		require.NoError(t, err)
		assertMessageCount(t, st, 1)
		var noSender, mine bool
		var senders int
		require.NoError(t, st.DB().QueryRowContext(ctx, `SELECT sender_id IS NULL, is_from_me,
(SELECT COUNT(*) FROM message_recipients WHERE recipient_type='from') FROM messages`).Scan(&noSender, &mine, &senders))
		assert.True(t, noSender)
		assert.False(t, mine)
		assert.Zero(t, senders)
		if pass == 0 {
			require.Len(t, summary.MessageIDs, 1)
			me, err := imp.participantID(ctx, owner, "Me")
			require.NoError(t, err)
			// Older imports keyed a senderless MMS under the owner.
			meKey := strconv.FormatInt(me, 10)
			oldKey := stableID("mms", "", time.UnixMilli(1717214460000).UTC().String(), meKey, meKey)
			_, err = st.DB().ExecContext(ctx, st.Rebind("UPDATE messages SET sender_id=?, source_message_id=?"), me, oldKey)
			require.NoError(t, err)
			require.NoError(t, st.ReplaceMessageRecipientSetContext(ctx, summary.MessageIDs[0], store.RecipientSet{Type: "from", ParticipantIDs: []int64{me}}))
		}
	}
}

func TestImporterLargeMMSLabels(t *testing.T) {
	for _, tc := range []struct{ name, date, box, addresses, label string }{
		{"received", "1717214460000", "1", `<addr address="12345" type="137"/>`, "12345 · 2024-06-01"},
		{"sent", "1717214460000", "2", `<addr address="insert-address-token" type="137"/><addr address="+15550000001" type="151"/><addr address="+15551234567" type="151"/><addr address="+15551234568" type="130"/>`, "+15551234567, +15551234568 · 2024-06-01"},
		{"repeated recipient", "1717214460000", "2", `<addr address="+15551234567" type="151"/><addr address="+1 (555) 123-4567" type="151"/>`, "+15551234567 · 2024-06-01"},
		{"unknown", "1717214460000", "1", `<addr address="+15550000001" type="151"/>`, "2024-06-01"},
		{"email", "1717214460000", "1", `<addr address="person@example.com" type="137"/>`, "2024-06-01"},
		{"no date", "null", "1", `<addr address="12345" type="137"/>`, "12345"},
		{"no date or number", "0", "1", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := storetest.New(t).Store
			path := filepath.Join(t.TempDir(), "messages.xml")
			writeFile(t, path, `<smses><mms date="`+tc.date+`" msg_box="`+tc.box+`" m_id="mixed"><parts><part ct="video/mp4" data="aGVsbG8="/><part ct="image/png" data="YQ=="/></parts><addrs>`+tc.addresses+`</addrs></mms></smses>`)
			imp := NewImporter(st, ImportOptions{OwnerPhone: "+15550000001", AttachmentsDir: t.TempDir(), MaxAttachmentBytes: 1, IncludeMMS: true, IncludeAttachments: true})
			summary, err := imp.ImportPath(t.Context(), path)
			require.NoError(t, err)
			assert.Equal(t, 1, summary.AttachmentsImported)
			require.Len(t, summary.MessageIDs, 1)
			src, err := st.GetMessageSourceContext(t.Context(), summary.MessageIDs[0])
			require.NoError(t, err)
			pending, err := st.SummarizeUnresolved(t.Context(), src.ID)
			require.NoError(t, err)
			require.Len(t, pending.Groups, 1)
			if tc.label == "" {
				assert.Empty(t, pending.Groups[0].Examples)
			} else {
				assert.Equal(t, []string{tc.label}, pending.Groups[0].Examples)
			}
		})
	}
}

func TestImporterOversizedDraftReplacement(t *testing.T) {
	st := storetest.New(t).Store
	path := filepath.Join(t.TempDir(), "draft.xml")
	const draft = `<smses><mms date="1717214460000" msg_box="3" m_id="draft"><parts><part ct="image/png" data="YQ=="/></parts><addrs><addr address="+15551234567" type="151"/></addrs></mms></smses>`
	imp := NewImporter(st, ImportOptions{OwnerPhone: "+15550000001", AttachmentsDir: t.TempDir(), MaxAttachmentBytes: 1, IncludeMMS: true, IncludeAttachments: true})
	writeFile(t, path, draft)
	first, err := imp.ImportPath(t.Context(), path)
	require.NoError(t, err)
	require.Len(t, first.MessageIDs, 1)
	saved, err := st.MessageMIMEAttachmentsContext(t.Context(), first.MessageIDs[0])
	require.NoError(t, err)
	require.Len(t, saved, 1)
	require.NotEmpty(t, saved[0].ContentHash)

	writeFile(t, path, strings.Replace(draft, `image/png" data="YQ==`, `video/mp4" data="aGVsbG8=`, 1))
	for range 2 {
		summary, err := imp.ImportPath(t.Context(), path)
		require.NoError(t, err)
		require.Equal(t, 1, summary.AttachmentsTooLarge)
		refs, err := st.MessageMIMEAttachmentsContext(t.Context(), first.MessageIDs[0])
		require.NoError(t, err)
		require.Len(t, refs, 2)
		assert.Equal(t, saved[0], refs[0])
		assert.Equal(t, "video/mp4", refs[1].MimeType)
		assert.Equal(t, "size_cap", string(refs[1].SkipReason))
	}
}

func TestImporterInterruptedSizeWarning(t *testing.T) {
	st := storetest.New(t).Store
	if st.IsPostgreSQL() {
		t.Skip("SQLite trigger injection")
	}
	_, err := st.DB().ExecContext(t.Context(), `CREATE TRIGGER reject_skip BEFORE INSERT ON attachments WHEN NEW.attachment_skip_reason = 'size_cap' BEGIN SELECT RAISE(ABORT, 'interrupted skip'); END`)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "messages.xml")
	const backup = `<smses><mms date="1717214460000" msg_box="2" m_id="one"><parts><part ct="image/png" data="YQ==" /><part ct="video/mp4" data="aGVsbG8=" /></parts><addrs><addr address="+15551234567" type="151" /></addrs></mms></smses>`
	imp := NewImporter(st, ImportOptions{OwnerPhone: "+15550000001", AttachmentsDir: t.TempDir(), MaxAttachmentBytes: 1, IncludeMMS: true, IncludeAttachments: true})
	writeFile(t, path, backup)
	_, err = imp.ImportPath(t.Context(), path)
	require.ErrorContains(t, err, "interrupted skip")
	src, err := st.GetSourceByTypeAndIdentifier(t.Context(), SourceType, imp.opts.OwnerPhone)
	require.NoError(t, err)
	items, err := st.ListUnresolvedSyncItemErrors(t.Context(), src.ID)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, store.SynctechAttachmentsTooLarge, items[0].ErrorKind)

	_, err = st.DB().ExecContext(t.Context(), "DROP TRIGGER reject_skip")
	require.NoError(t, err)
	summary, err := imp.ImportPath(t.Context(), path)
	require.NoError(t, err)
	require.Len(t, summary.MessageIDs, 1)
	refs, err := st.MessageMIMEAttachmentsContext(t.Context(), summary.MessageIDs[0])
	require.NoError(t, err)
	assert.Len(t, refs, 2)
}

func TestImporterPhoneSearchMatchesFTSRebuild(t *testing.T) {
	st := testutil.NewTestStore(t)
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "messages.xml"), `<smses count="2">
  <sms address="+15551234567" date="1717214400000" type="1" body="hello" read="1" status="-1" contact_name="Native Contact" />
  <sms address="+15551234567" date="1717214460000" type="2" body="hi back" read="1" status="-1" contact_name="Native Contact" />
</smses>`)
	writeFile(t, filepath.Join(dir, "calls.xml"), `<calls count="1">
  <call number="+15557654321" duration="42" date="1717218000000" type="1" presentation="1" contact_name="Call Contact" />
</calls>`)
	imp := NewImporter(st, ImportOptions{OwnerPhone: "+15550000001", IncludeSMS: true, IncludeCalls: true})
	_, err := imp.ImportPath(t.Context(), dir)
	require.NoError(t, err)
	before, after := testutil.SearchAroundFTSRebuild(t, st, "+15551234567", "+15557654321", "+15550000001")
	assert.Len(t, before["+15551234567"], 2, "both directions of the text conversation")
	assert.Len(t, before["+15557654321"], 1, "the caller")
	assert.Len(t, before["+15550000001"], 3, "the owner")
	assert.Equal(t, before, after)
}

func TestImportLegacyAllSMSRootFile(t *testing.T) {
	st := testutil.NewTestStore(t)
	path := filepath.Join(t.TempDir(), "sms-2015.xml")
	writeFile(t, path, `<allsms count="2">
  <sms address="+15551234567" date="1433116800000" type="1" body="hello from 2015" read="1" status="-1" contact_name="Alice" />
  <mms date="1433116860000" msg_box="2" m_id="legacy-mms">
    <parts><part seq="0" ct="text/plain" text="legacy mms" /></parts>
    <addrs><addr address="+15551234567" type="151" /></addrs>
  </mms>
</allsms>`)

	imp := NewImporter(st, ImportOptions{OwnerPhone: "+15550000001", IncludeSMS: true, IncludeMMS: true})
	summary, err := imp.ImportPath(t.Context(), path)
	require.NoError(t, err)
	assert.Equal(t, 1, summary.FilesImported)
	assert.Equal(t, 1, summary.SMSImported)
	assert.Equal(t, 1, summary.MMSImported)
	assertMessageCount(t, st, 2)
}

func TestImportMMSNationalOwnerPhoneMatchesOwnerCallingCode(t *testing.T) {
	st := testutil.NewTestStore(t)
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "messages.xml"), `<smses count="2">
  <sms address="+447700900456" date="1717214400000" type="1" body="hello" read="1" status="-1" contact_name="Peer" />
  <mms date="1717214460000" msg_box="1" m_id="uk-mms-1" contact_name="Peer">
    <parts><part seq="0" ct="text/plain" text="picture note" /></parts>
    <addrs>
      <addr address="+447700900456" type="137" />
      <addr address="07700900123" type="151" />
    </addrs>
  </mms>
</smses>`)

	imp := NewImporter(st, ImportOptions{OwnerPhone: "+447700900123", IncludeSMS: true, IncludeMMS: true})
	summary, err := imp.ImportPath(t.Context(), dir)
	require.NoError(t, err)
	assert.Equal(t, 1, summary.SMSImported)
	assert.Equal(t, 1, summary.MMSImported)

	var convCount int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM conversations`).Scan(&convCount))
	assert.Equal(t, 1, convCount, "SMS and MMS with national owner phone must stay in one conversation")

	var memberCount int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM conversation_participants`).Scan(&memberCount))
	assert.Equal(t, 2, memberCount, "conversation must have only owner and peer, not a bogus +07700900123 member")

	var bogusCount int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM participants WHERE phone_number LIKE '+0%'`).Scan(&bogusCount))
	assert.Zero(t, bogusCount)
}
