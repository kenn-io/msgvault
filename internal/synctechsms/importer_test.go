package synctechsms

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/packstore"
	"go.kenn.io/msgvault/internal/attachmentstore"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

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
	_, err = f.Store.DB().ExecContext(t.Context(), `UPDATE messages SET last_modified = '2000-01-01 00:00:00'`)
	require.NoError(err)
	writeFile(t, filepath.Join(dir, "messages-copy.xml"), `<smses count="1">
  <sms address="+15551234567" date="1717214400000" type="1" body="hello from sms" read="1" status="-1" contact_name="Alice" />
</smses>`)
	summary, err = imp.ImportPath(t.Context(), dir)
	require.NoError(err, "ImportPath second")
	assert.Zero(t, summary.SMSImported)
	assert.Zero(t, summary.MMSImported)
	assert.Zero(t, summary.CallsImported)
	assert.Empty(t, summary.MessageIDs)
	assertMessageCount(t, f.Store, 3)
	assertRawFormats(t, f.Store, RawFormat, 3)
	var untouched int
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE last_modified = '2000-01-01 00:00:00'`).Scan(&untouched))
	assert.Equal(t, 3, untouched)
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
	if f.Store.FTS5Available() {
		_, err := f.Store.DB().ExecContext(t.Context(), `DROP TABLE messages_fts`)
		require.NoError(t, err, "drop FTS table")
	}
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "messages.xml"), `<smses count="2">
  <sms address="+15551234567" date="1717214400000" type="1" body="hello from sms" read="1" status="-1" contact_name="Alice" />
  <sms address="+15551234567" date="1717214401000" type="1" body="hello again" />
</smses>`)

	imp := NewImporter(f.Store, ImportOptions{
		OwnerPhone: "+15550000001",
		IncludeSMS: true,
	})
	summary, err := imp.ImportPath(t.Context(), dir)
	require.NoError(t, err, "ImportPath")
	assert.Equal(t, 2, summary.SMSImported, "summary = %#v", summary)
	assertMessageCount(t, f.Store, 2)
	assertRawFormats(t, f.Store, RawFormat, 2)
	_, err = f.Store.DB().ExecContext(t.Context(), `CREATE VIRTUAL TABLE messages_fts USING fts5(message_id UNINDEXED, subject, body, from_addr, to_addr, cc_addr, tokenize='unicode61 remove_diacritics 1')`)
	require.NoError(t, err)
	summary, err = imp.ImportPath(t.Context(), dir)
	require.NoError(t, err)
	assert.Zero(t, summary.SMSImported)
	_, total, err := f.Store.SearchMessages("hello", 0, 10)
	require.NoError(t, err)
	assert.Equal(t, int64(2), total)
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
	assert.Zero(summary.MMSImported)
	imp.opts.MaxAttachmentBytes = 0
	summary, err = imp.ImportPath(t.Context(), dir)
	require.NoError(err)
	assert.Zero(summary.MMSImported)
	assert.Equal(1, summary.AttachmentsImported)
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

func TestImporterRetriesEnablingAttachments(t *testing.T) {
	f := storetest.New(t)
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "messages.xml"), `<smses><mms date="1717214460000" msg_box="2" m_id="mms-1"><parts><part ct="image/png" data="aGVsbG8=" /></parts><addrs><addr address="+15551234567" type="151" /></addrs></mms></smses>`)
	imp := NewImporter(f.Store, ImportOptions{OwnerPhone: "+15550000001", AttachmentsDir: filepath.Join(dir, "attachments"), IncludeMMS: true})
	_, err := imp.ImportPath(t.Context(), dir)
	require.NoError(t, err)
	imp.opts.IncludeAttachments = true
	imp.opts.MaxAttachmentBytes = 1
	_, err = imp.ImportPath(t.Context(), dir)
	require.ErrorContains(t, err, "exceeds maximum size")
	imp.opts.MaxAttachmentBytes = 0
	summary, err := imp.ImportPath(t.Context(), dir)
	require.NoError(t, err)
	assert.Zero(t, summary.MMSImported)
	assert.Equal(t, 1, summary.AttachmentsImported)
	assertAttachmentAtCanonicalPath(t, f.Store, filepath.Join(dir, "attachments"))
}

func TestImporterCountsChangedMMS(t *testing.T) {
	f := storetest.New(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "messages.xml")
	write := func(body string) {
		writeFile(t, path, `<smses><mms date="1717214460000" msg_box="2" m_id="mms-1"><parts><part ct="text/plain" text="`+body+`" /></parts><addrs><addr address="+15551234567" type="151" /></addrs></mms></smses>`)
	}
	write("before")
	imp := NewImporter(f.Store, ImportOptions{OwnerPhone: "+15550000001", IncludeMMS: true})
	_, err := imp.ImportPath(t.Context(), dir)
	require.NoError(t, err)
	write("after")
	summary, err := imp.ImportPath(t.Context(), dir)
	require.NoError(t, err)
	assert.Equal(t, 1, summary.MMSImported)
	var added int
	require.NoError(t, f.Store.DB().QueryRowContext(t.Context(), `SELECT messages_added FROM sync_runs ORDER BY id DESC LIMIT 1`).Scan(&added))
	assert.Equal(t, 1, added)
	summary, err = imp.ImportPath(t.Context(), dir)
	require.NoError(t, err)
	assert.Zero(t, summary.MMSImported)
}

func TestImporterRepairsIncompleteOldRawFormat(t *testing.T) {
	f := storetest.New(t)
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "messages.xml"), `<smses><sms address="+15551234567" date="1717214400000" type="1" body="hello" /></smses>`)
	imp := NewImporter(f.Store, ImportOptions{OwnerPhone: "+15550000001", IncludeSMS: true})
	_, err := imp.ImportPath(t.Context(), dir)
	require.NoError(t, err)
	_, err = f.Store.DB().ExecContext(t.Context(), `DELETE FROM message_recipients WHERE recipient_type = 'to'`)
	require.NoError(t, err)
	summary, err := imp.ImportPath(t.Context(), dir)
	require.NoError(t, err)
	assert.Zero(t, summary.SMSImported)
	assert.Len(t, summary.MessageIDs, 1)
	var recipients int
	require.NoError(t, f.Store.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM message_recipients WHERE recipient_type = 'to'`).Scan(&recipients))
	assert.Equal(t, 1, recipients)
	assertRawFormats(t, f.Store, RawFormat, 1)
}

func TestImporterPromotesOldEmptyBodyAndRebuiltSearch(t *testing.T) {
	for _, body := range []string{"", "hello"} {
		t.Run(body, func(t *testing.T) {
			f := storetest.New(t)
			dir := t.TempDir()
			writeFile(t, filepath.Join(dir, "messages.xml"), `<smses><sms address="+15551234567" date="1717214400000" type="1" body="`+body+`" /></smses>`)
			imp := NewImporter(f.Store, ImportOptions{OwnerPhone: "+15550000001", IncludeSMS: true})
			first, err := imp.ImportPath(t.Context(), dir)
			require.NoError(t, err)
			if body == "" {
				_, err = f.Store.DB().ExecContext(t.Context(), `DELETE FROM message_bodies`)
				require.NoError(t, err)
			} else {
				require.NoError(t, f.Store.IndexStoredMessageContext(t.Context(), first.MessageIDs[0]))
			}
			repeated, err := imp.ImportPath(t.Context(), dir)
			require.NoError(t, err)
			assert.Empty(t, repeated.MessageIDs)
			assertRawFormats(t, f.Store, RawFormat, 1)
		})
	}
}

func TestImporterRepairsOldMMSMissingAttachment(t *testing.T) {
	f := storetest.New(t)
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "messages.xml"), `<smses><mms date="1717214460000" msg_box="2" m_id="mms-1"><parts><part ct="image/png" data="aGVsbG8=" /></parts><addrs><addr address="+15551234567" type="151" /></addrs></mms></smses>`)
	imp := NewImporter(f.Store, ImportOptions{OwnerPhone: "+15550000001", AttachmentsDir: filepath.Join(dir, "attachments"), IncludeMMS: true, IncludeAttachments: true})
	_, err := imp.ImportPath(t.Context(), dir)
	require.NoError(t, err)
	_, err = f.Store.DB().ExecContext(t.Context(), `DELETE FROM attachments`)
	require.NoError(t, err)
	summary, err := imp.ImportPath(t.Context(), dir)
	require.NoError(t, err)
	assert.Zero(t, summary.MMSImported)
	assert.Equal(t, 1, summary.AttachmentsImported)
	assertAttachmentAtCanonicalPath(t, f.Store, filepath.Join(dir, "attachments"))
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

func TestImporterRestoresMissingMMSAttachmentFile(t *testing.T) {
	f := storetest.New(t)
	dir := t.TempDir()
	attachmentsDir := filepath.Join(dir, "attachments")
	writeFile(t, filepath.Join(dir, "messages.xml"), `<smses><mms date="1717214460000" msg_box="2" m_id="mms-1"><parts><part ct="image/png" data="aGVsbG8=" /></parts><addrs><addr address="+15551234567" type="151" /></addrs></mms></smses>`)
	imp := NewImporter(f.Store, ImportOptions{OwnerPhone: "+15550000001", AttachmentsDir: attachmentsDir, IncludeMMS: true, IncludeAttachments: true})
	_, err := imp.ImportPath(t.Context(), dir)
	require.NoError(t, err)
	var storagePath string
	require.NoError(t, f.Store.DB().QueryRowContext(t.Context(), `SELECT storage_path FROM attachments`).Scan(&storagePath))
	path := filepath.Join(attachmentsDir, filepath.FromSlash(storagePath))
	require.NoError(t, os.Remove(path))
	summary, err := imp.ImportPath(t.Context(), dir)
	require.NoError(t, err)
	assert.Zero(t, summary.MMSImported)
	assert.Equal(t, 1, summary.AttachmentsImported)
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "hello", string(content))
}

func TestImporterSkipsPackedMMSAttachment(t *testing.T) {
	f := storetest.New(t)
	dir := t.TempDir()
	attachmentsDir := filepath.Join(dir, "attachments")
	writeFile(t, filepath.Join(dir, "messages.xml"), `<smses><mms date="1717214460000" msg_box="2" m_id="mms-1"><parts><part ct="image/png" data="aGVsbG8=" /></parts><addrs><addr address="+15551234567" type="151" /></addrs></mms></smses>`)
	imp := NewImporter(f.Store, ImportOptions{OwnerPhone: "+15550000001", AttachmentsDir: attachmentsDir, IncludeMMS: true, IncludeAttachments: true})
	_, err := imp.ImportPath(t.Context(), dir)
	require.NoError(t, err)
	var storagePath string
	require.NoError(t, f.Store.DB().QueryRowContext(t.Context(), `SELECT storage_path FROM attachments`).Scan(&storagePath))
	layout, err := packstore.NewLayout(attachmentsDir, packstore.LayoutOptions{Staging: packstore.StagingSameDirectory})
	require.NoError(t, err)
	maintainer, err := packstore.NewMaintainer(store.NewPackCatalog(f.Store), layout, packstore.MaintainerOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, maintainer.Close()) })
	_, err = maintainer.Pack(t.Context(), packstore.PackOptions{})
	require.NoError(t, err)
	path := filepath.Join(attachmentsDir, filepath.FromSlash(storagePath))
	require.NoFileExists(t, path)
	summary, err := imp.ImportPath(t.Context(), dir)
	require.NoError(t, err)
	assert.Zero(t, summary.MMSImported)
	assert.Zero(t, summary.AttachmentsImported)
	assert.Empty(t, summary.MessageIDs)
	assert.NoFileExists(t, path)
}

func TestImporterRestoresMissingPackedMMSAttachment(t *testing.T) {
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
	entry, err := f.Store.GetAttachmentPackEntry(t.Context(), hash)
	require.NoError(t, err)
	require.NotNil(t, entry)
	require.NoError(t, os.Remove(filepath.Join(attachmentsDir, "packs", entry.PackID[:2], entry.PackID+packstore.PackExt)))
	summary, err := imp.ImportPath(t.Context(), dir)
	require.NoError(t, err)
	assert.Zero(t, summary.MMSImported)
	assert.Equal(t, 1, summary.AttachmentsImported)
	blobs, err := attachmentstore.New(store.NewPackCatalog(f.Store), attachmentsDir)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, blobs.Close()) })
	reader, _, err := blobs.Open(t.Context(), hash)
	require.NoError(t, err)
	defer reader.Close()
	data, err := io.ReadAll(reader)
	require.NoError(t, err)
	assert.Equal(t, "hello", string(data))
}
