package whatsapp

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func createAndroidBaseDB(t *testing.T, extraDDL string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "msgstore.db")
	db, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()

	_, err = db.ExecContext(t.Context(), `
		PRAGMA journal_mode=WAL;
		CREATE TABLE jid (
			_id INTEGER PRIMARY KEY, user TEXT, server TEXT, raw_string TEXT
		);
		CREATE TABLE chat (
			_id INTEGER PRIMARY KEY, jid_row_id INTEGER UNIQUE, hidden INTEGER,
			subject TEXT, group_type INTEGER DEFAULT 0, sort_timestamp INTEGER
		);
		CREATE TABLE message (
			_id INTEGER PRIMARY KEY, chat_row_id INTEGER, from_me INTEGER,
			key_id TEXT, sender_jid_row_id INTEGER, timestamp INTEGER,
			message_type INTEGER, text_data TEXT, status INTEGER, starred INTEGER
		);
		CREATE TABLE message_media (
			message_row_id INTEGER PRIMARY KEY, mime_type TEXT, file_size INTEGER,
			file_path TEXT, width INTEGER, height INTEGER, media_duration INTEGER,
			media_caption TEXT, raw_transcription_text TEXT, media_name TEXT
		);
		INSERT INTO jid VALUES
			(1, '15555550101', 's.whatsapp.net', '15555550101@s.whatsapp.net');
		INSERT INTO chat VALUES (10, 1, 0, NULL, 0, 1700000000000);
	`+extraDDL)
	require.NoError(t, err)
	return path
}

func messageIDByKey(t *testing.T, st interface {
	DB() *sql.DB
	Rebind(query string) string
}, sourceID int64, keyID string) int64 {
	t.Helper()
	var id int64
	err := st.DB().QueryRowContext(
		t.Context(),
		st.Rebind(`SELECT id FROM messages WHERE source_id = ? AND source_message_id = ?`),
		sourceID, keyID,
	).Scan(&id)
	require.NoError(t, err)
	return id
}

func TestImportAndroidTemplatesUIElementsAndEmptySummary(t *testing.T) {
	ctx := t.Context()
	waDBPath := createAndroidBaseDB(t, `
		CREATE TABLE message_template (
			message_row_id INTEGER PRIMARY KEY,
			content_text_data TEXT,
			footer_text_data TEXT
		);
		CREATE TABLE message_template_button (
			_id INTEGER PRIMARY KEY,
			message_row_id INTEGER,
			text_data TEXT
		);
		CREATE TABLE message_ui_elements (
			_id INTEGER PRIMARY KEY,
			message_row_id INTEGER,
			element_content TEXT
		);
		INSERT INTO message VALUES
			(1, 10, 0, 'tpl-27', 1, 1700000001000, 27, NULL, 0, 0),
			(2, 10, 0, 'tpl-62-keep', 1, 1700000002000, 62, 'Keep existing type 62 text', 0, 0),
			(3, 10, 0, 'ui-45', 1, 1700000003000, 45, NULL, 0, 0),
			(4, 10, 0, 'truly-empty', 1, 1700000004000, 77, NULL, 0, 0);
		INSERT INTO message_template VALUES
			(1, 'Your parcel arrives today', 'Carrier Co'),
			(2, 'Should not override text_data', 'Ignored footer');
		INSERT INTO message_template_button VALUES
			(10, 1, 'Track package'),
			(11, 1, 'Reschedule');
		INSERT INTO message_ui_elements VALUES
			(20, 3, '{"title":"Support Bot","sub_title":"Shipment #42","description":"Choose a delivery slot","buttons":[{"display_text":"Morning"},{"display_text":"Evening"}]}');
	`)

	st := testutil.NewSQLiteTestStore(t)
	imp := NewImporter(st, nil)
	opts := DefaultOptions()
	opts.Phone = "+15555550100"

	summary, err := imp.Import(ctx, waDBPath, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(4), summary.MessagesAdded)
	assert.Equal(t, int64(1), summary.EmptyMessages)

	tplBody, err := st.GetMessageBodyText(ctx, messageIDByKey(t, st, summary.SourceID, "tpl-27"))
	require.NoError(t, err)
	assert.Contains(t, tplBody, "Your parcel arrives today")
	assert.Contains(t, tplBody, "Carrier Co")
	assert.Contains(t, tplBody, "Track package")
	assert.Contains(t, tplBody, "Reschedule")

	type62Body, err := st.GetMessageBodyText(ctx, messageIDByKey(t, st, summary.SourceID, "tpl-62-keep"))
	require.NoError(t, err)
	assert.Equal(t, "Keep existing type 62 text", type62Body)

	uiBody, err := st.GetMessageBodyText(ctx, messageIDByKey(t, st, summary.SourceID, "ui-45"))
	require.NoError(t, err)
	assert.Contains(t, uiBody, "Support Bot")
	assert.Contains(t, uiBody, "Shipment #42")
	assert.Contains(t, uiBody, "Choose a delivery slot")
	assert.Contains(t, uiBody, "Morning")
	assert.Contains(t, uiBody, "Evening")
	assert.NotContains(t, uiBody, "{")
	assert.NotContains(t, uiBody, "sub_title")

	engine := query.NewSQLiteEngine(st.DB())
	for _, term := range []string{"parcel", "Reschedule", "Shipment"} {
		hits, err := engine.Search(ctx, &search.Query{TextTerms: []string{term}}, 10, 0)
		require.NoError(t, err)
		assert.Len(t, hits, 1, "expected FTS hit for %q", term)
	}
}

func TestImportAndroidMissingMediaSavesMetadataWithoutClobberingStored(t *testing.T) {
	ctx := t.Context()
	waDBPath := createAndroidBaseDB(t, `
		INSERT INTO message VALUES
			(1, 10, 0, 'photo-no-file', 1, 1700000001000, 1, NULL, 0, 0),
			(2, 10, 0, 'voice-no-file', 1, 1700000002000, 2, NULL, 0, 0);
		INSERT INTO message_media VALUES
			(1, 'image/jpeg', 42000, 'Media/WhatsApp Images/IMG-01.jpg', 800, 600, NULL, NULL, NULL, NULL),
			(2, 'audio/ogg; codecs=opus', 12345, NULL, NULL, NULL, 17, NULL, NULL, 'PTT-01.opus');
	`)

	st := testutil.NewTestStore(t)
	imp := NewImporter(st, nil)
	opts := DefaultOptions()
	opts.Phone = "+15555550100"

	// First import without --media-dir: attachment metadata must still be recorded.
	first, err := imp.Import(ctx, waDBPath, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(2), first.MessagesAdded)
	assert.Equal(t, int64(2), first.AttachmentsFound)
	assert.Zero(t, first.EmptyMessages)

	photoID := messageIDByKey(t, st, first.SourceID, "photo-no-file")
	voiceID := messageIDByKey(t, st, first.SourceID, "voice-no-file")

	photoAtts, err := st.MessageAttachmentsByPartKeyContext(ctx, photoID, "whatsapp:media")
	require.NoError(t, err)
	require.Len(t, photoAtts, 1)
	assert.Equal(t, "IMG-01.jpg", photoAtts[0].Filename)
	assert.Equal(t, "image/jpeg", photoAtts[0].MimeType)
	assert.Equal(t, "image", photoAtts[0].MediaType)
	assert.Equal(t, 42000, photoAtts[0].Size)
	assert.Equal(t, int64(800), photoAtts[0].Width)
	assert.Equal(t, int64(600), photoAtts[0].Height)
	assert.Empty(t, photoAtts[0].StoragePath)
	assert.Empty(t, photoAtts[0].ContentHash)

	voiceAtts, err := st.MessageAttachmentsByPartKeyContext(ctx, voiceID, "whatsapp:media")
	require.NoError(t, err)
	require.Len(t, voiceAtts, 1)
	assert.Equal(t, "PTT-01.opus", voiceAtts[0].Filename)
	assert.Equal(t, "audio/ogg; codecs=opus", voiceAtts[0].MimeType)
	assert.Equal(t, "audio", voiceAtts[0].MediaType)
	assert.Equal(t, 12345, voiceAtts[0].Size)
	assert.Equal(t, int64(17000), voiceAtts[0].DurationMS)

	// Second import WITH --media-dir containing IMG-01.jpg upgrades photo in place.
	mediaDir := filepath.Join(t.TempDir(), "Media")
	require.NoError(t, os.MkdirAll(filepath.Join(mediaDir, "WhatsApp Images"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(mediaDir, "WhatsApp Images", "IMG-01.jpg"), []byte("jpeg-bytes"), 0o600))
	withMedia := opts
	withMedia.MediaDir = mediaDir
	withMedia.AttachmentsDir = t.TempDir()

	second, err := imp.Import(ctx, waDBPath, withMedia)
	require.NoError(t, err)
	assert.Zero(t, second.MessagesAdded)
	assert.Equal(t, int64(1), second.MessagesUpdated)
	assert.Equal(t, int64(1), second.MessagesSkipped)
	assert.Equal(t, int64(1), second.MediaCopied)

	upgradedAtts, err := st.MessageAttachmentsByPartKeyContext(ctx, photoID, "whatsapp:media")
	require.NoError(t, err)
	require.Len(t, upgradedAtts, 1)
	assert.NotEmpty(t, upgradedAtts[0].StoragePath)
	assert.NotEmpty(t, upgradedAtts[0].ContentHash)
	assert.Equal(t, len("jpeg-bytes"), upgradedAtts[0].Size)

	// Third import WITHOUT --media-dir must NOT clobber the stored photo bytes.
	third, err := imp.Import(ctx, waDBPath, opts)
	require.NoError(t, err)
	assert.Zero(t, third.MessagesAdded)
	assert.Zero(t, third.MessagesUpdated)
	assert.Equal(t, int64(2), third.MessagesSkipped)

	preservedAtts, err := st.MessageAttachmentsByPartKeyContext(ctx, photoID, "whatsapp:media")
	require.NoError(t, err)
	require.Len(t, preservedAtts, 1)
	assert.Equal(t, upgradedAtts[0].StoragePath, preservedAtts[0].StoragePath)
	assert.Equal(t, upgradedAtts[0].ContentHash, preservedAtts[0].ContentHash)
}

func TestImportAndroidVCardAndLocation(t *testing.T) {
	ctx := t.Context()
	waDBPath := createAndroidBaseDB(t, `
		CREATE TABLE message_vcard (
			_id INTEGER PRIMARY KEY,
			message_row_id INTEGER,
			vcard TEXT
		);
		CREATE TABLE message_location (
			message_row_id INTEGER PRIMARY KEY,
			latitude REAL,
			longitude REAL,
			place_name TEXT,
			place_address TEXT,
			url TEXT,
			live_location_final_latitude REAL,
			live_location_final_longitude REAL
		);
		INSERT INTO message VALUES
			(1, 10, 0, 'contact-card', 1, 1700000001000, 4, NULL, 0, 0),
			(2, 10, 0, 'multi-contact', 1, 1700000002000, 14, NULL, 0, 0),
			(3, 10, 0, 'shared-place', 1, 1700000003000, 5, NULL, 0, 0),
			(4, 10, 0, 'live-place', 1, 1700000004000, 16, 'On my way', 0, 0);
		INSERT INTO message_vcard VALUES
			(10, 1, 'BEGIN:VCARD' || char(10) || 'VERSION:3.0' || char(10) || 'FN:Zed Quill' || char(10) || 'TEL;type=CELL:+1 555-0199' || char(10) || 'EMAIL:zed@example.com' || char(10) || 'END:VCARD'),
			(11, 2, 'BEGIN:VCARD' || char(10) || 'FN:Alice One' || char(10) || 'TEL:+1 555-0101' || char(10) || 'END:VCARD'),
			(12, 2, 'BEGIN:VCARD' || char(10) || 'FN:Bob Two' || char(10) || 'TEL:+1 555-0102' || char(10) || 'END:VCARD');
		INSERT INTO message_location VALUES
			(3, 37.7749, -122.4194, 'Cafe Zed', '10 Main St', 'https://maps.example.com/zed', NULL, NULL),
			(4, 0, 0, NULL, NULL, NULL, 40.7128, -74.0060);
	`)

	st := testutil.NewSQLiteTestStore(t)
	opts := DefaultOptions()
	opts.Phone = "+15555550100"
	summary, err := NewImporter(st, nil).Import(ctx, waDBPath, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(4), summary.MessagesAdded)
	assert.Zero(t, summary.EmptyMessages)

	cardBody, err := st.GetMessageBodyText(ctx, messageIDByKey(t, st, summary.SourceID, "contact-card"))
	require.NoError(t, err)
	assert.Contains(t, cardBody, "Zed Quill")
	assert.Contains(t, cardBody, "+1 555-0199")
	assert.Contains(t, cardBody, "zed@example.com")

	multiBody, err := st.GetMessageBodyText(ctx, messageIDByKey(t, st, summary.SourceID, "multi-contact"))
	require.NoError(t, err)
	assert.Contains(t, multiBody, "Alice One")
	assert.Contains(t, multiBody, "Bob Two")

	locBody, err := st.GetMessageBodyText(ctx, messageIDByKey(t, st, summary.SourceID, "shared-place"))
	require.NoError(t, err)
	assert.Contains(t, locBody, "Cafe Zed")
	assert.Contains(t, locBody, "10 Main St")
	assert.Contains(t, locBody, "37.774900, -122.419400")

	liveBody, err := st.GetMessageBodyText(ctx, messageIDByKey(t, st, summary.SourceID, "live-place"))
	require.NoError(t, err)
	assert.Contains(t, liveBody, "On my way")
	assert.Contains(t, liveBody, "40.712800, -74.006000")

	engine := query.NewSQLiteEngine(st.DB())
	for _, term := range []string{"Zed", "Cafe"} {
		hits, err := engine.Search(ctx, &search.Query{TextTerms: []string{term}}, 10, 0)
		require.NoError(t, err)
		assert.NotEmpty(t, hits, "expected FTS hit for %q", term)
	}
}

func TestImportAndroidVoiceTranscript(t *testing.T) {
	ctx := t.Context()
	waDBPath := createAndroidBaseDB(t, `
		INSERT INTO message VALUES
			(1, 10, 0, 'voice-transcript', 1, 1700000001000, 2, NULL, 0, 0);
		INSERT INTO message_media VALUES
			(1, 'audio/ogg; codecs=opus', 8192, 'Media/WhatsApp Voice Notes/PTT-99.opus', NULL, NULL, 9, NULL, 'bring the violin at nine', NULL);
	`)

	st := testutil.NewSQLiteTestStore(t)
	opts := DefaultOptions()
	opts.Phone = "+15555550100"
	summary, err := NewImporter(st, nil).Import(ctx, waDBPath, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(1), summary.MessagesAdded)
	assert.Zero(t, summary.EmptyMessages)

	body, err := st.GetMessageBodyText(ctx, messageIDByKey(t, st, summary.SourceID, "voice-transcript"))
	require.NoError(t, err)
	assert.Equal(t, "bring the violin at nine", body)

	hits, err := query.NewSQLiteEngine(st.DB()).Search(ctx, &search.Query{TextTerms: []string{"violin"}}, 10, 0)
	require.NoError(t, err)
	require.Len(t, hits, 1)
	assert.Equal(t, "voice-transcript", hits[0].SourceMessageID)
}

func TestImportAndroidClearedDocumentCaptionUpdatesBodyAndFTS(t *testing.T) {
	ctx := t.Context()
	waDBPath := createAndroidBaseDB(t, `
		INSERT INTO message VALUES
			(1, 10, 1, 'doc-1', NULL, 1700000001000, 9, NULL, 0, 0);
		INSERT INTO message_media VALUES
			(1, 'application/pdf', 1024, 'Media/WhatsApp Documents/est.pdf', NULL, NULL, NULL, 'Estimate pending', NULL, NULL);
	`)

	st := testutil.NewSQLiteTestStore(t)
	imp := NewImporter(st, nil)
	opts := DefaultOptions()
	opts.Phone = "+15555550100"
	engine := query.NewSQLiteEngine(st.DB())

	first, err := imp.Import(ctx, waDBPath, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(1), first.MessagesAdded)
	msgID := messageIDByKey(t, st, first.SourceID, "doc-1")

	hits, err := engine.Search(ctx, &search.Query{TextTerms: []string{"pending"}}, 10, 0)
	require.NoError(t, err)
	require.Len(t, hits, 1)

	// Step 2: update caption to a shorter non-empty value — storage and FTS must update.
	waDB, err := sql.Open("sqlite3", waDBPath)
	require.NoError(t, err)
	_, err = waDB.ExecContext(ctx, `UPDATE message_media SET media_caption = 'Approved' WHERE message_row_id = 1`)
	require.NoError(t, err)
	require.NoError(t, waDB.Close())

	second, err := imp.Import(ctx, waDBPath, opts)
	require.NoError(t, err)
	assert.Zero(t, second.MessagesAdded)
	assert.Equal(t, int64(1), second.MessagesUpdated)

	hits, err = engine.Search(ctx, &search.Query{TextTerms: []string{"Approved"}}, 10, 0)
	require.NoError(t, err)
	require.Len(t, hits, 1)
	hits, err = engine.Search(ctx, &search.Query{TextTerms: []string{"pending"}}, 10, 0)
	require.NoError(t, err)
	assert.Empty(t, hits)

	// Step 3: empty caption keeps the saved caption, snippet, and FTS entry.
	waDB, err = sql.Open("sqlite3", waDBPath)
	require.NoError(t, err)
	_, err = waDB.ExecContext(ctx, `UPDATE message_media SET media_caption = '' WHERE message_row_id = 1`)
	require.NoError(t, err)
	require.NoError(t, waDB.Close())

	third, err := imp.Import(ctx, waDBPath, opts)
	require.NoError(t, err)
	assert.Zero(t, third.MessagesAdded)
	assert.Zero(t, third.MessagesUpdated)
	assert.Equal(t, int64(1), third.MessagesSkipped)

	body, err := st.GetMessageBodyText(ctx, msgID)
	require.NoError(t, err)
	assert.Equal(t, "Approved", body)

	var snippet sql.NullString
	require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind(`SELECT snippet FROM messages WHERE id = ?`), msgID).Scan(&snippet))
	assert.True(t, snippet.Valid)
	assert.Equal(t, "Approved", snippet.String)

	hits, err = engine.Search(ctx, &search.Query{TextTerms: []string{"Approved"}}, 10, 0)
	require.NoError(t, err)
	require.Len(t, hits, 1)

	// Step 4: re-importing the empty caption again stays unchanged (skipped).
	fourth, err := imp.Import(ctx, waDBPath, opts)
	require.NoError(t, err)
	assert.Zero(t, fourth.MessagesAdded)
	assert.Zero(t, fourth.MessagesUpdated)
	assert.Equal(t, int64(1), fourth.MessagesSkipped)
}

func TestImportAndroidRepeatedImportCountsAddedUpdatedSkipped(t *testing.T) {
	ctx := t.Context()
	waDBPath := createAndroidBaseDB(t, `
		CREATE TABLE message_add_on (
			_id INTEGER PRIMARY KEY, parent_message_row_id INTEGER,
			sender_jid_row_id INTEGER, from_me INTEGER
		);
		CREATE TABLE message_add_on_reaction (
			message_add_on_row_id INTEGER PRIMARY KEY, reaction TEXT, sender_timestamp INTEGER
		);
		CREATE TABLE message_quoted (
			message_row_id INTEGER PRIMARY KEY, key_id TEXT
		);
		INSERT INTO message VALUES
			(1, 10, 0, 'msg-1', 1, 1700000001000, 0, 'Hello', 0, 1),
			(2, 10, 1, 'msg-2', NULL, 1700000002000, 0, 'Hi back', 0, 0);
		INSERT INTO message_quoted VALUES (2, 'msg-1');
		INSERT INTO message_add_on VALUES (10, 1, NULL, 1);
		INSERT INTO message_add_on_reaction VALUES (10, '👍', 1700000003000);
	`)

	st := testutil.NewTestStore(t)
	imp := NewImporter(st, nil)
	opts := DefaultOptions()
	opts.Phone = "+15555550100"

	first, err := imp.Import(ctx, waDBPath, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(2), first.MessagesAdded)
	assert.Zero(t, first.MessagesUpdated)
	assert.Zero(t, first.MessagesSkipped)
	assert.Equal(t, int64(1), first.ReactionsAdded)

	// Second import of identical DB: 0 added, 0 updated, 2 skipped, 0 reactions added.
	second, err := imp.Import(ctx, waDBPath, opts)
	require.NoError(t, err)
	assert.Zero(t, second.MessagesAdded)
	assert.Zero(t, second.MessagesUpdated)
	assert.Equal(t, int64(2), second.MessagesSkipped)
	assert.Zero(t, second.ReactionsAdded)

	run, err := st.GetLatestSync(second.SourceID)
	require.NoError(t, err)
	require.NotNil(t, run)
	assert.Zero(t, run.MessagesAdded)
	assert.Zero(t, run.MessagesUpdated)

	// Edit one message and add a new one.
	waDB, err := sql.Open("sqlite3", waDBPath)
	require.NoError(t, err)
	_, err = waDB.ExecContext(ctx, `
		UPDATE message SET text_data = 'Hi back (edited)' WHERE _id = 2;
		INSERT INTO message VALUES (3, 10, 0, 'msg-3', 1, 1700000004000, 0, 'Brand new', 0, 0);
	`)
	require.NoError(t, err)
	require.NoError(t, waDB.Close())

	third, err := imp.Import(ctx, waDBPath, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(1), third.MessagesAdded)
	assert.Equal(t, int64(1), third.MessagesUpdated)
	assert.Equal(t, int64(1), third.MessagesSkipped)

	run, err = st.GetLatestSync(third.SourceID)
	require.NoError(t, err)
	require.NotNil(t, run)
	assert.Equal(t, int64(1), run.MessagesAdded)
	assert.Equal(t, int64(1), run.MessagesUpdated)
}

func TestImportAndroidSkippedCallTimerAndProtocolTypes(t *testing.T) {
	ctx := t.Context()
	waDBPath := createAndroidBaseDB(t, `
		INSERT INTO message VALUES
			(1, 10, 0, 'real-text', 1, 1700000001000, 0, 'Real hello', 0, 0),
			(2, 10, 0, 'timer-36', 1, 1700000002000, 36, NULL, 0, 0),
			(3, 10, 0, 'timer-56', 1, 1700000003000, 56, NULL, 0, 0),
			(4, 10, 0, 'hidden-87', 1, 1700000004000, 87, NULL, 0, 0),
			(5, 10, 0, 'call-90', 1, 1700000005000, 90, NULL, 0, 0),
			(6, 10, 0, 'privacy-112', 1, 1700000006000, 112, NULL, 0, 0),
			(7, 10, 0, 'hidden-116', 1, 1700000007000, 116, NULL, 0, 0);
	`)

	st := testutil.NewTestStore(t)
	opts := DefaultOptions()
	opts.Phone = "+15555550100"
	summary, err := NewImporter(st, nil).Import(ctx, waDBPath, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(1), summary.MessagesAdded)
	assert.Equal(t, int64(6), summary.MessagesSkipped)
	assert.Zero(t, summary.EmptyMessages)

	var count int
	require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind(`SELECT COUNT(*) FROM messages WHERE source_id = ?`), summary.SourceID).Scan(&count))
	assert.Equal(t, 1, count)
}

func TestImportAppleCaptionedMediaAndSkippedMediaCount(t *testing.T) {
	ctx := t.Context()
	path := createAppleMarkerFixture(t)
	execAppleFixture(t, path, `
		DELETE FROM ZWAMESSAGE;
		ALTER TABLE ZWAMESSAGE ADD COLUMN ZMEDIAITEM INTEGER;
		CREATE TABLE ZWAMEDIAITEM (
			Z_PK INTEGER PRIMARY KEY,
			Z_OPT INTEGER DEFAULT 1,
			ZMETADATA BLOB,
			ZTITLE TEXT,
			ZMEDIALOCALPATH TEXT,
			ZFILESIZE INTEGER,
			ZMOVIEDURATION INTEGER
		);
		INSERT INTO ZWAMEDIAITEM VALUES
			(1, 1, NULL, 'the key is under the pelican', 'Media/IMG_001.jpg', 51200, 0),
			(2, 1, NULL, 'walkthrough clip', 'Media/VID_002.mp4', 900000, 12),
			(3, 1, NULL, 'signed contract', 'Media/contract.pdf', 88000, 0),
			(4, 1, NULL, 'celebration gif', 'Media/party.gif', 12000, 0),
			(5, 1, NULL, NULL, 'Media/IMG_005.jpg', 20000, 0),
			(6, 1, NULL, NULL, 'Media/PTT_006.opus', 6000, 5),
			(7, 1, NULL, NULL, 'Media/STK_007.webp', 3000, 0);
		INSERT INTO ZWAMESSAGE VALUES
			(1, 1, NULL, 'plain-text', 0, 700000001, 'hello', 0, '15555550101@s.whatsapp.net', 1, NULL),
			(2, 1, NULL, 'cap-img', 0, 700000002, NULL, 1, '15555550101@s.whatsapp.net', 1, 1),
			(3, 1, NULL, 'cap-vid', 0, 700000003, NULL, 2, '15555550101@s.whatsapp.net', 1, 2),
			(4, 1, NULL, 'cap-doc', 0, 700000004, NULL, 8, '15555550101@s.whatsapp.net', 1, 3),
			(5, 1, NULL, 'cap-gif', 0, 700000005, NULL, 11, '15555550101@s.whatsapp.net', 1, 4),
			(6, 1, NULL, 'no-cap-img', 0, 700000006, NULL, 1, '15555550101@s.whatsapp.net', 1, 5),
			(7, 1, NULL, 'voice-note', 0, 700000007, NULL, 3, '15555550101@s.whatsapp.net', 1, 6),
			(8, 1, NULL, 'sticker-msg', 0, 700000008, NULL, 15, '15555550101@s.whatsapp.net', 1, 7);
	`)

	st := testutil.NewSQLiteTestStore(t)
	imp := NewImporter(st, nil)
	opts := appleTestOptions()

	first, err := imp.Import(ctx, path, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(5), first.MessagesAdded)
	assert.Equal(t, int64(3), first.MessagesSkipped)
	assert.Equal(t, int64(3), first.MediaMessagesSkipped)
	assert.Equal(t, int64(4), first.AttachmentsFound)
	assert.Equal(t, int64(4), first.MediaMissing)

	engine := query.NewSQLiteEngine(st.DB())
	hits, err := engine.Search(ctx, &search.Query{TextTerms: []string{"pelican"}}, 10, 0)
	require.NoError(t, err)
	require.Len(t, hits, 1)
	assert.Equal(t, "cap-img", hits[0].SourceMessageID)

	imgAtts, err := st.MessageAttachmentsByPartKeyContext(ctx, messageIDByKey(t, st, first.SourceID, "cap-img"), "whatsapp:media")
	require.NoError(t, err)
	require.Len(t, imgAtts, 1)
	assert.Equal(t, "IMG_001.jpg", imgAtts[0].Filename)
	assert.Equal(t, "image", imgAtts[0].MediaType)
	assert.Equal(t, 51200, imgAtts[0].Size)
	assert.Empty(t, imgAtts[0].StoragePath)

	vidAtts, err := st.MessageAttachmentsByPartKeyContext(ctx, messageIDByKey(t, st, first.SourceID, "cap-vid"), "whatsapp:media")
	require.NoError(t, err)
	require.Len(t, vidAtts, 1)
	assert.Equal(t, "video", vidAtts[0].MediaType)
	assert.Equal(t, int64(12000), vidAtts[0].DurationMS)

	// Re-importing unchanged DB skips via chat marker.
	second, err := imp.Import(ctx, path, opts)
	require.NoError(t, err)
	assert.Zero(t, second.MessagesProcessed)
	assert.Zero(t, second.MessagesAdded)
	assert.Zero(t, second.MessagesUpdated)

	// Editing ZWAMEDIAITEM.ZTITLE + Z_OPT invalidates the marker and updates caption & FTS.
	execAppleFixture(t, path, `
		UPDATE ZWAMEDIAITEM SET ZTITLE = 'the key is under the heron', Z_OPT = Z_OPT + 1 WHERE Z_PK = 1;
	`)
	third, err := imp.Import(ctx, path, opts)
	require.NoError(t, err)
	assert.Zero(t, third.MessagesAdded)
	assert.Equal(t, int64(1), third.MessagesUpdated)

	hits, err = engine.Search(ctx, &search.Query{TextTerms: []string{"heron"}}, 10, 0)
	require.NoError(t, err)
	require.Len(t, hits, 1)
	hits, err = engine.Search(ctx, &search.Query{TextTerms: []string{"pelican"}}, 10, 0)
	require.NoError(t, err)
	assert.Empty(t, hits)

	// An uncaptioned copy of the same stanza in another chat must not erase
	// the captioned copy or oscillate on --full reruns.
	execAppleFixture(t, path, `
		INSERT INTO ZWAMEDIAITEM VALUES (99, 1, NULL, NULL, 'Media/IMG_001.jpg', 51200, 0);
		INSERT INTO ZWAMESSAGE VALUES (99, 2, 10, 'cap-img', 0, 700000002, NULL, 1, '120363000000000000@g.us', 1, 99);
	`)
	fullOpts := opts
	fullOpts.Full = true
	fourth, err := imp.Import(ctx, path, fullOpts)
	require.NoError(t, err)
	assert.Zero(t, fourth.MessagesAdded)
	assert.Zero(t, fourth.MessagesUpdated)
	keptBody, err := st.GetMessageBodyText(ctx, messageIDByKey(t, st, first.SourceID, "cap-img"))
	require.NoError(t, err)
	assert.Equal(t, "the key is under the heron", keptBody)
}

func TestImportAndroidPreservesBodyOnMediaQueryErrorAndOlderSchema(t *testing.T) {
	ctx := t.Context()
	waDBPath := createAndroidBaseDB(t, `
		INSERT INTO message VALUES
			(1, 10, 0, 'cap-msg', 1, 1700000001000, 1, NULL, 0, 0),
			(2, 10, 0, 'text-and-cap', 1, 1700000002000, 1, 'Hello', 0, 0),
			(3, 10, 0, 'voice-msg', 1, 1700000003000, 2, NULL, 0, 0);
		INSERT INTO message_media VALUES
			(1, 'image/jpeg', 100, 'img1.jpg', NULL, NULL, NULL, 'Keep this caption', NULL, NULL),
			(2, 'image/jpeg', 100, 'img2.jpg', NULL, NULL, NULL, 'Keep extra caption', NULL, NULL),
			(3, 'audio/ogg', 200, 'ptt.opus', NULL, NULL, 5, NULL, 'Keep voice transcript', NULL);
	`)
	st := testutil.NewSQLiteTestStore(t)
	imp := NewImporter(st, nil)
	opts := DefaultOptions()
	opts.Phone = "+15555550100"

	first, err := imp.Import(ctx, waDBPath, opts)
	require.NoError(t, err)
	require.Equal(t, int64(3), first.MessagesAdded)

	// Corrupt another row's media_duration so fetchMedia fails for the batch.
	waDB, err := sql.Open("sqlite3", waDBPath)
	require.NoError(t, err)
	_, err = waDB.ExecContext(ctx, `UPDATE message_media SET media_duration = 'unknown' WHERE message_row_id = 3`)
	require.NoError(t, err)
	require.NoError(t, waDB.Close())

	second, err := imp.Import(ctx, waDBPath, opts)
	require.NoError(t, err)
	assert.Positive(t, second.Errors)
	capBody, err := st.GetMessageBodyText(ctx, messageIDByKey(t, st, first.SourceID, "cap-msg"))
	require.NoError(t, err)
	assert.Equal(t, "Keep this caption", capBody)
	bothBody, err := st.GetMessageBodyText(ctx, messageIDByKey(t, st, first.SourceID, "text-and-cap"))
	require.NoError(t, err)
	assert.Equal(t, "Hello\n\nKeep extra caption", bothBody)

	// Older backup schema lacking raw_transcription_text must preserve archived transcript.
	oldDBPath := filepath.Join(t.TempDir(), "old_msgstore.db")
	oldDB, err := sql.Open("sqlite3", oldDBPath)
	require.NoError(t, err)
	_, err = oldDB.ExecContext(ctx, `
		CREATE TABLE jid (_id INTEGER PRIMARY KEY, user TEXT, server TEXT, raw_string TEXT);
		CREATE TABLE chat (_id INTEGER PRIMARY KEY, jid_row_id INTEGER UNIQUE, hidden INTEGER, subject TEXT, group_type INTEGER DEFAULT 0, sort_timestamp INTEGER);
		CREATE TABLE message (_id INTEGER PRIMARY KEY, chat_row_id INTEGER, from_me INTEGER, key_id TEXT, sender_jid_row_id INTEGER, timestamp INTEGER, message_type INTEGER, text_data TEXT, status INTEGER, starred INTEGER);
		CREATE TABLE message_media (message_row_id INTEGER PRIMARY KEY, mime_type TEXT, file_size INTEGER, file_path TEXT, width INTEGER, height INTEGER, media_duration INTEGER, media_caption TEXT);
		INSERT INTO jid VALUES (1, '15555550101', 's.whatsapp.net', '15555550101@s.whatsapp.net');
		INSERT INTO chat VALUES (10, 1, 0, NULL, 0, 1700000000000);
		INSERT INTO message VALUES (3, 10, 0, 'voice-msg', 1, 1700000003000, 2, NULL, 0, 0);
		INSERT INTO message_media VALUES (3, 'audio/ogg', 200, 'ptt.opus', NULL, NULL, 5, NULL);
	`)
	require.NoError(t, err)
	require.NoError(t, oldDB.Close())

	third, err := imp.Import(ctx, oldDBPath, opts)
	require.NoError(t, err)
	assert.Zero(t, third.Errors)
	voiceBody, err := st.GetMessageBodyText(ctx, messageIDByKey(t, st, first.SourceID, "voice-msg"))
	require.NoError(t, err)
	assert.Equal(t, "Keep voice transcript", voiceBody)
}

func TestImportAndroidSharedChatReactionTimestampBodyErrorAndRepair(t *testing.T) {
	ctx := t.Context()
	waDBPath := createAndroidBaseDB(t, `
		CREATE TABLE message_add_on (_id INTEGER PRIMARY KEY, parent_message_row_id INTEGER, sender_jid_row_id INTEGER, from_me INTEGER);
		CREATE TABLE message_add_on_reaction (message_add_on_row_id INTEGER PRIMARY KEY, reaction TEXT, sender_timestamp INTEGER);
		INSERT INTO jid VALUES (2, '15555550202', 's.whatsapp.net', '15555550202@s.whatsapp.net');
		INSERT INTO chat VALUES (20, 2, 0, NULL, 0, 1699999999000);
		INSERT INTO message VALUES
			(1, 10, 1, 'shared-key', NULL, 1700000001000, 0, 'Shared hello', 0, 0),
			(2, 20, 1, 'shared-key', NULL, 1700000001000, 0, 'Shared hello', 0, 0);
		INSERT INTO message_add_on VALUES (50, 1, NULL, 1);
		INSERT INTO message_add_on_reaction VALUES (50, '👍', 1700000005000);
	`)

	st := testutil.NewSQLiteTestStore(t)
	imp := NewImporter(st, nil)
	opts := DefaultOptions()
	opts.Phone = "+15555550100"

	first, err := imp.Import(ctx, waDBPath, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(1), first.MessagesAdded)
	assert.Equal(t, int64(1), first.MessagesSkipped)

	// Replaying shared message across two chats must be a no-op (not oscillating).
	second, err := imp.Import(ctx, waDBPath, opts)
	require.NoError(t, err)
	assert.Zero(t, second.MessagesAdded)
	assert.Zero(t, second.MessagesUpdated)
	assert.Equal(t, int64(2), second.MessagesSkipped)

	// Changing only reaction timestamp must not report a new reaction or update.
	waDB, err := sql.Open("sqlite3", waDBPath)
	require.NoError(t, err)
	_, err = waDB.ExecContext(ctx, `UPDATE message_add_on_reaction SET sender_timestamp = 1700000099000 WHERE message_add_on_row_id = 50`)
	require.NoError(t, err)
	require.NoError(t, waDB.Close())

	third, err := imp.Import(ctx, waDBPath, opts)
	require.NoError(t, err)
	assert.Zero(t, third.ReactionsAdded)
	assert.Zero(t, third.MessagesUpdated)

	// Drifted attachment_count repair reports 1 updated in summary and sync run.
	_, err = st.DB().ExecContext(ctx, `UPDATE messages SET has_attachments = TRUE, attachment_count = 1 WHERE source_message_id = 'shared-key'`)
	require.NoError(t, err)
	fourth, err := imp.Import(ctx, waDBPath, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(1), fourth.MessagesUpdated)
	run, err := st.GetLatestSync(fourth.SourceID)
	require.NoError(t, err)
	assert.Equal(t, int64(1), run.MessagesUpdated)

	// Rejected body write reports an error and does not report an update.
	_, err = st.DB().ExecContext(ctx, `
		CREATE TRIGGER reject_body_write BEFORE UPDATE ON message_bodies
		BEGIN SELECT RAISE(ABORT, 'body write rejected'); END;`)
	require.NoError(t, err)
	waDB, err = sql.Open("sqlite3", waDBPath)
	require.NoError(t, err)
	_, err = waDB.ExecContext(ctx, `UPDATE message SET text_data = 'Changed' WHERE _id = 1`)
	require.NoError(t, err)
	require.NoError(t, waDB.Close())

	fifth, err := imp.Import(ctx, waDBPath, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(1), fifth.Errors)
	assert.Zero(t, fifth.MessagesUpdated)
}

func TestImportAppleAfterAndroidPreservesRicherMissingMetadata(t *testing.T) {
	ctx := t.Context()
	waDBPath := createAndroidBaseDB(t, `
		INSERT INTO message VALUES (1, 10, 0, 'shared-photo', 1, 1678307200000, 1, NULL, 0, 0);
		INSERT INTO message_media VALUES (1, 'image/jpeg', 42000, 'Media/WhatsApp Images/img.jpg', 800, 600, NULL, 'Pelican', NULL, NULL);
	`)
	st := testutil.NewTestStore(t)
	imp := NewImporter(st, nil)
	opts := DefaultOptions()
	opts.Phone = "+15555550100"

	first, err := imp.Import(ctx, waDBPath, opts)
	require.NoError(t, err)

	applePath := createAppleChatFixture(t)
	execAppleFixture(t, applePath, `
		DELETE FROM ZWAMESSAGE;
		ALTER TABLE ZWAMESSAGE ADD COLUMN ZMEDIAITEM INTEGER;
		CREATE TABLE ZWAMEDIAITEM (Z_PK INTEGER PRIMARY KEY, Z_OPT INTEGER DEFAULT 1, ZTITLE TEXT);
		INSERT INTO ZWAMEDIAITEM VALUES (1, 1, 'Pelican');
		INSERT INTO ZWAMESSAGE VALUES (1, 1, NULL, 'shared-photo', 0, 700000000, NULL, 1, '15555550101@s.whatsapp.net', 1);
	`)
	_, err = imp.Import(ctx, applePath, opts)
	require.NoError(t, err)

	atts, err := st.MessageAttachmentsByPartKeyContext(ctx, messageIDByKey(t, st, first.SourceID, "shared-photo"), "whatsapp:media")
	require.NoError(t, err)
	require.Len(t, atts, 1)
	assert.Equal(t, "img.jpg", atts[0].Filename)
	assert.Equal(t, "image/jpeg", atts[0].MimeType)
	assert.Equal(t, 42000, atts[0].Size)
	assert.Equal(t, int64(800), atts[0].Width)
	assert.Equal(t, int64(600), atts[0].Height)
}

func TestParseUIElementContentAndQuotedPrintableVCard(t *testing.T) {
	assert.Equal(t, "[Order] ready", parseUIElementContent("[Order] ready"))
	assert.Equal(t, "Support\nOK", parseUIElementContent(`{"title":"Support","buttons":["OK"]}`))
	assert.Empty(t, parseUIElementContent(`{"broken":`))

	qpCard := "BEGIN:VCARD\r\nVERSION:2.1\r\nFN;ENCODING=QUOTED-PRINTABLE:Alice=20=\r\nQuill\r\nTEL;CELL:+15550109\r\nEND:VCARD\r\n"
	got := formatVCardContacts(qpCard)
	assert.Contains(t, got, "Contact: Alice Quill")
	assert.Contains(t, got, "Phone: +15550109")
}

func TestImportAndroidOlderSchemaTextPlusMediaAndMissingTemplateTable(t *testing.T) {
	ctx := t.Context()
	waDBPath := createAndroidBaseDB(t, `
		CREATE TABLE message_template (message_row_id INTEGER PRIMARY KEY, content_text_data TEXT, footer_text_data TEXT);
		CREATE TABLE message_template_button (_id INTEGER PRIMARY KEY, message_row_id INTEGER, text_data TEXT);
		INSERT INTO message VALUES
			(1, 10, 0, 'text-plus-cap', 1, 1700000001000, 1, 'Intro', 0, 0),
			(2, 10, 0, 'tpl-msg', 1, 1700000002000, 27, NULL, 0, 0),
			(3, 10, 0, 'unrelated-edit', 1, 1700000003000, 0, 'Original text', 0, 0);
		INSERT INTO message_media VALUES
			(1, 'image/jpeg', 100, 'img.jpg', NULL, NULL, NULL, 'Caption survives', NULL, NULL);
		INSERT INTO message_template VALUES
			(2, 'Template body survives', 'Carrier');
		INSERT INTO message_template_button VALUES
			(10, 2, 'Track button');
	`)
	st := testutil.NewSQLiteTestStore(t)
	imp := NewImporter(st, nil)
	opts := DefaultOptions()
	opts.Phone = "+15555550100"

	first, err := imp.Import(ctx, waDBPath, opts)
	require.NoError(t, err)
	require.Equal(t, int64(3), first.MessagesAdded)

	// Replay a clean older schema lacking media_caption and message_template_button (no query errors).
	oldDBPath := filepath.Join(t.TempDir(), "older.db")
	oldDB, err := sql.Open("sqlite3", oldDBPath)
	require.NoError(t, err)
	_, err = oldDB.ExecContext(ctx, `
		CREATE TABLE jid (_id INTEGER PRIMARY KEY, user TEXT, server TEXT, raw_string TEXT);
		CREATE TABLE chat (_id INTEGER PRIMARY KEY, jid_row_id INTEGER UNIQUE, hidden INTEGER, subject TEXT, group_type INTEGER DEFAULT 0, sort_timestamp INTEGER);
		CREATE TABLE message (_id INTEGER PRIMARY KEY, chat_row_id INTEGER, from_me INTEGER, key_id TEXT, sender_jid_row_id INTEGER, timestamp INTEGER, message_type INTEGER, text_data TEXT, status INTEGER, starred INTEGER);
		CREATE TABLE message_media (message_row_id INTEGER PRIMARY KEY, mime_type TEXT, file_size INTEGER, file_path TEXT, width INTEGER, height INTEGER, media_duration INTEGER);
		CREATE TABLE message_template (message_row_id INTEGER PRIMARY KEY, content_text_data TEXT, footer_text_data TEXT);
		INSERT INTO jid VALUES (1, '15555550101', 's.whatsapp.net', '15555550101@s.whatsapp.net');
		INSERT INTO chat VALUES (10, 1, 0, NULL, 0, 1700000000000);
		INSERT INTO message VALUES
			(1, 10, 0, 'text-plus-cap', 1, 1700000001000, 1, 'Intro', 0, 0),
			(2, 10, 0, 'tpl-msg', 1, 1700000002000, 27, NULL, 0, 0),
			(3, 10, 0, 'unrelated-edit', 1, 1700000003000, 0, 'Updated text', 0, 0);
		INSERT INTO message_media VALUES (1, 'image/jpeg', 100, 'img.jpg', NULL, NULL, 0);
		INSERT INTO message_template VALUES (2, 'Template body survives', 'Carrier');
	`)
	require.NoError(t, err)
	require.NoError(t, oldDB.Close())

	second, err := imp.Import(ctx, oldDBPath, opts)
	require.NoError(t, err)
	assert.Zero(t, second.Errors)

	body1, err := st.GetMessageBodyText(ctx, messageIDByKey(t, st, first.SourceID, "text-plus-cap"))
	require.NoError(t, err)
	assert.Equal(t, "Intro\n\nCaption survives", body1)

	body2, err := st.GetMessageBodyText(ctx, messageIDByKey(t, st, first.SourceID, "tpl-msg"))
	require.NoError(t, err)
	assert.Equal(t, "Template body survives\nCarrier\nTrack button", body2)

	body3, err := st.GetMessageBodyText(ctx, messageIDByKey(t, st, first.SourceID, "unrelated-edit"))
	require.NoError(t, err)
	assert.Equal(t, "Updated text", body3)
}

func TestImportAndroidMediaFetchErrorDoesNotFreezeUnrelatedEdit(t *testing.T) {
	ctx := t.Context()
	waDBPath := createAndroidBaseDB(t, `
		INSERT INTO message VALUES
			(1, 10, 0, 'media-msg', 1, 1700000001000, 1, 'Intro', 0, 0),
			(2, 10, 0, 'plain-edit', 1, 1700000002000, 0, 'Before', 0, 0);
		INSERT INTO message_media VALUES
			(1, 'image/jpeg', 100, 'img.jpg', NULL, NULL, 5, 'Caption kept', NULL, NULL);
	`)
	st := testutil.NewSQLiteTestStore(t)
	imp := NewImporter(st, nil)
	opts := DefaultOptions()
	opts.Phone = "+15555550100"

	first, err := imp.Import(ctx, waDBPath, opts)
	require.NoError(t, err)

	waDB, err := sql.Open("sqlite3", waDBPath)
	require.NoError(t, err)
	_, err = waDB.ExecContext(ctx, `
		UPDATE message_media SET media_duration = 'bad-duration' WHERE message_row_id = 1;
		UPDATE message SET text_data = 'After' WHERE _id = 2;
	`)
	require.NoError(t, err)
	require.NoError(t, waDB.Close())

	second, err := imp.Import(ctx, waDBPath, opts)
	require.NoError(t, err)
	assert.Positive(t, second.Errors)

	body1, err := st.GetMessageBodyText(ctx, messageIDByKey(t, st, first.SourceID, "media-msg"))
	require.NoError(t, err)
	assert.Equal(t, "Intro\n\nCaption kept", body1)

	body2, err := st.GetMessageBodyText(ctx, messageIDByKey(t, st, first.SourceID, "plain-edit"))
	require.NoError(t, err)
	assert.Equal(t, "After", body2)
}

func TestImportAndroidSecondaryCopyArchivesMediaWhenOnlySecondCopyHasMedia(t *testing.T) {
	ctx := t.Context()
	mediaDir := filepath.Join(t.TempDir(), "Media")
	require.NoError(t, os.MkdirAll(mediaDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(mediaDir, "second-only.jpg"), []byte("photo-bytes"), 0o600))

	waDBPath := createAndroidBaseDB(t, `
		INSERT INTO jid VALUES (2, '15555550202', 's.whatsapp.net', '15555550202@s.whatsapp.net');
		INSERT INTO chat VALUES (20, 2, 0, NULL, 0, 1699999999000);
		INSERT INTO message VALUES
			(1, 10, 1, 'shared-media-key', NULL, 1700000001000, 1, NULL, 0, 0),
			(2, 20, 1, 'shared-media-key', NULL, 1700000001000, 1, NULL, 0, 0);
		INSERT INTO message_media VALUES
			(2, 'image/jpeg', 11, 'second-only.jpg', 100, 100, NULL, NULL, NULL, NULL);
	`)

	st := testutil.NewSQLiteTestStore(t)
	imp := NewImporter(st, nil)
	opts := DefaultOptions()
	opts.Phone = "+15555550100"
	opts.MediaDir = mediaDir
	opts.AttachmentsDir = t.TempDir()

	first, err := imp.Import(ctx, waDBPath, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(1), first.MessagesAdded)
	assert.Equal(t, int64(1), first.MessagesUpdated)
	assert.Equal(t, int64(1), first.MediaCopied)

	msgID := messageIDByKey(t, st, first.SourceID, "shared-media-key")
	atts, err := st.MessageAttachmentsByPartKeyContext(ctx, msgID, "whatsapp:media")
	require.NoError(t, err)
	require.Len(t, atts, 1)
	assert.Equal(t, "second-only.jpg", atts[0].Filename)
	assert.NotEmpty(t, atts[0].ContentHash)

	// Replay is a no-op.
	second, err := imp.Import(ctx, waDBPath, opts)
	require.NoError(t, err)
	assert.Zero(t, second.MessagesAdded)
	assert.Zero(t, second.MessagesUpdated)
	assert.Equal(t, int64(2), second.MessagesSkipped)

	// Same-conversation alias copy (phone + @lid) merges a secondary caption without oscillating.
	aliasPath := createAndroidBaseDB(t, `
		CREATE TABLE jid_map (lid_row_id INTEGER PRIMARY KEY, jid_row_id INTEGER);
		INSERT INTO jid VALUES (2, '999999999', 'lid', '999999999@lid');
		INSERT INTO jid_map VALUES (2, 1);
		INSERT INTO chat VALUES (20, 2, 0, NULL, 0, 1699999999000);
		INSERT INTO message VALUES
			(1, 10, 1, 'alias-cap-key', NULL, 1700000001000, 1, NULL, 0, 0),
			(2, 20, 1, 'alias-cap-key', NULL, 1700000001000, 1, NULL, 0, 0);
		INSERT INTO message_media VALUES
			(1, 'image/jpeg', 11, 'first.jpg', 100, 100, NULL, NULL, NULL, NULL),
			(2, 'image/jpeg', 11, 'second.jpg', 100, 100, NULL, 'Alias caption', NULL, NULL);
	`)
	stAlias := testutil.NewSQLiteTestStore(t)
	impAlias := NewImporter(stAlias, nil)
	noMediaOpts := DefaultOptions()
	noMediaOpts.Phone = "+15555550100"
	a1, err := impAlias.Import(ctx, aliasPath, noMediaOpts)
	require.NoError(t, err)
	assert.Equal(t, int64(1), a1.MessagesAdded)
	assert.Zero(t, a1.MessagesUpdated)
	aliasBody, err := stAlias.GetMessageBodyText(ctx, messageIDByKey(t, stAlias, a1.SourceID, "alias-cap-key"))
	require.NoError(t, err)
	assert.Equal(t, "Alias caption", aliasBody)
	a2, err := impAlias.Import(ctx, aliasPath, noMediaOpts)
	require.NoError(t, err)
	assert.Zero(t, a2.MessagesAdded)
	assert.Zero(t, a2.MessagesUpdated)
	assert.Equal(t, int64(2), a2.MessagesSkipped)

	// Same-conversation alias copy where both copies share text_data and only
	// the alias copy has media_caption folds both fields into one write.
	aliasHasPrimaryPath := createAndroidBaseDB(t, `
		CREATE TABLE jid_map (lid_row_id INTEGER PRIMARY KEY, jid_row_id INTEGER);
		INSERT INTO jid VALUES (2, '999999999', 'lid', '999999999@lid');
		INSERT INTO jid_map VALUES (2, 1);
		INSERT INTO chat VALUES (20, 2, 0, NULL, 0, 1699999999000);
		INSERT INTO message VALUES
			(1, 10, 1, 'alias-primary-text', NULL, 1700000001000, 1, 'Base text', 0, 0),
			(2, 20, 1, 'alias-primary-text', NULL, 1700000001000, 1, 'Base text', 0, 0);
		INSERT INTO message_media VALUES
			(1, 'image/jpeg', 11, 'first.jpg', 100, 100, NULL, NULL, NULL, NULL),
			(2, 'image/jpeg', 11, 'second.jpg', 100, 100, NULL, 'Extra caption', NULL, NULL);
	`)
	stPrimary := testutil.NewTestStore(t)
	impPrimary := NewImporter(stPrimary, nil)
	e1, err := impPrimary.Import(ctx, aliasHasPrimaryPath, noMediaOpts)
	require.NoError(t, err)
	assert.Equal(t, int64(1), e1.MessagesAdded)
	assert.Zero(t, e1.MessagesUpdated)
	primaryID := messageIDByKey(t, stPrimary, e1.SourceID, "alias-primary-text")
	primaryBody, err := stPrimary.GetMessageBodyText(ctx, primaryID)
	require.NoError(t, err)
	assert.Equal(t, "Base text\n\nExtra caption", primaryBody)

	e2, err := impPrimary.Import(ctx, aliasHasPrimaryPath, noMediaOpts)
	require.NoError(t, err)
	assert.Zero(t, e2.MessagesAdded)
	assert.Zero(t, e2.MessagesUpdated)
	assert.Equal(t, int64(2), e2.MessagesSkipped)

	// Two copies with different filenames and no --media-dir do not oscillate on replay.
	diffPath := createAndroidBaseDB(t, `
		INSERT INTO jid VALUES (2, '15555550202', 's.whatsapp.net', '15555550202@s.whatsapp.net');
		INSERT INTO chat VALUES (20, 2, 0, NULL, 0, 1699999999000);
		INSERT INTO message VALUES
			(1, 10, 1, 'diff-name-key', NULL, 1700000001000, 1, NULL, 0, 0),
			(2, 20, 1, 'diff-name-key', NULL, 1700000001000, 1, NULL, 0, 0);
		INSERT INTO message_media VALUES
			(1, 'image/jpeg', 11, 'first.jpg', 100, 100, NULL, NULL, NULL, NULL),
			(2, 'image/jpeg', 11, 'second.jpg', 100, 100, NULL, NULL, NULL, NULL);
	`)
	stDiff := testutil.NewTestStore(t)
	impDiff := NewImporter(stDiff, nil)
	d1, err := impDiff.Import(ctx, diffPath, noMediaOpts)
	require.NoError(t, err)
	assert.Equal(t, int64(1), d1.MessagesAdded)
	assert.Zero(t, d1.MessagesUpdated)
	d2, err := impDiff.Import(ctx, diffPath, noMediaOpts)
	require.NoError(t, err)
	assert.Zero(t, d2.MessagesAdded)
	assert.Zero(t, d2.MessagesUpdated)
	assert.Equal(t, int64(2), d2.MessagesSkipped)
}

func TestImportAndroidLIDAliasNoOscillationSecondaryStarWhitespaceAndInvalidUTF8(t *testing.T) {
	ctx := t.Context()
	waDBPath := createAndroidBaseDB(t, `
		CREATE TABLE jid_map (lid_row_id INTEGER PRIMARY KEY, jid_row_id INTEGER);
		INSERT INTO jid VALUES (2, '999999999', 'lid', '999999999@lid');
		INSERT INTO jid_map VALUES (2, 1);
		INSERT INTO chat VALUES (20, 2, 0, NULL, 0, 1699999999000);
		INSERT INTO message VALUES
			(1, 10, 1, 'lid-shared', NULL, 1700000001000, 0, '  indented line' || char(10), 0, 0),
			(2, 20, 1, 'lid-shared', NULL, 1700000001000, 0, '  indented line' || char(10), 0, 1),
			(3, 10, 1, 'bad-utf8', NULL, 1700000002000, 0, CAST(X'6869FF' AS TEXT), 0, 0);
	`)

	st := testutil.NewTestStore(t)
	imp := NewImporter(st, nil)
	opts := DefaultOptions()
	opts.Phone = "+15555550100"

	first, err := imp.Import(ctx, waDBPath, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(2), first.MessagesAdded)
	assert.Zero(t, first.MessagesUpdated) // alias star folded into single insert

	// Indentation and trailing newline preserved verbatim.
	body, err := st.GetMessageBodyText(ctx, messageIDByKey(t, st, first.SourceID, "lid-shared"))
	require.NoError(t, err)
	assert.Equal(t, "  indented line\n", body)

	// Replaying is a complete no-op (no oscillation on LID alias or invalid UTF-8).
	second, err := imp.Import(ctx, waDBPath, opts)
	require.NoError(t, err)
	assert.Zero(t, second.MessagesAdded)
	assert.Zero(t, second.MessagesUpdated)
	assert.Equal(t, int64(3), second.MessagesSkipped)
}

func TestImportAppleUncaptionedDoesNotClearAndroidOrMissingMediaItemAndFractionalDuration(t *testing.T) {
	ctx := t.Context()
	waDBPath := createAndroidBaseDB(t, `
		INSERT INTO message VALUES (1, 10, 0, 'android-photo', 1, 1678307200000, 1, NULL, 0, 0);
		INSERT INTO message_media VALUES (1, 'image/jpeg', 1000, 'img.jpg', 100, 100, NULL, 'Android caption', NULL, NULL);
	`)
	st := testutil.NewSQLiteTestStore(t)
	imp := NewImporter(st, nil)
	opts := DefaultOptions()
	opts.Phone = "+15555550100"

	first, err := imp.Import(ctx, waDBPath, opts)
	require.NoError(t, err)

	applePath := createAppleChatFixture(t)
	execAppleFixture(t, applePath, `
		DELETE FROM ZWAMESSAGE;
		ALTER TABLE ZWAMESSAGE ADD COLUMN ZMEDIAITEM INTEGER;
		CREATE TABLE ZWAMEDIAITEM (
			Z_PK INTEGER PRIMARY KEY, Z_OPT INTEGER DEFAULT 1,
			ZTITLE TEXT, ZMEDIALOCALPATH TEXT, ZFILESIZE INTEGER, ZMOVIEDURATION REAL
		);
		INSERT INTO ZWAMEDIAITEM VALUES
			(1, 1, NULL, 'Media/img.jpg', 1000, 0),
			(2, 1, 'Fractional video', 'Media/vid.mp4', 5000, 12.5);
		INSERT INTO ZWAMESSAGE VALUES
			(1, 1, NULL, 'android-photo', 0, 700000000, NULL, 1, '15555550101@s.whatsapp.net', 1),
			(2, 1, NULL, 'frac-vid', 0, 700000001, NULL, 2, '15555550101@s.whatsapp.net', 2);
	`)

	second, err := imp.Import(ctx, applePath, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(1), second.MessagesAdded)
	assert.Zero(t, second.MessagesUpdated)

	// Android caption was NOT cleared by the uncaptioned Apple row.
	androidBody, err := st.GetMessageBodyText(ctx, messageIDByKey(t, st, first.SourceID, "android-photo"))
	require.NoError(t, err)
	assert.Equal(t, "Android caption", androidBody)

	// Missing ZWAMEDIAITEM row (ZMEDIAITEM = NULL) must NOT clear an archived Apple caption.
	execAppleFixture(t, applePath, `UPDATE ZWAMESSAGE SET ZMEDIAITEM = NULL WHERE Z_PK = 2`)
	third, err := imp.Import(ctx, applePath, opts)
	require.NoError(t, err)
	assert.Zero(t, third.MessagesUpdated)
	vidBody, err := st.GetMessageBodyText(ctx, messageIDByKey(t, st, first.SourceID, "frac-vid"))
	require.NoError(t, err)
	assert.Equal(t, "Fractional video", vidBody)
	vidAtts, err := st.MessageAttachmentsByPartKeyContext(ctx, messageIDByKey(t, st, first.SourceID, "frac-vid"), "whatsapp:media")
	require.NoError(t, err)
	require.Len(t, vidAtts, 1)
	assert.Equal(t, int64(12500), vidAtts[0].DurationMS)
}

func createAndroidFullAndIncompleteDBs(t *testing.T) (string, string) {
	t.Helper()
	fullDB := createAndroidBaseDB(t, `
		CREATE TABLE message_template (
			message_row_id INTEGER PRIMARY KEY,
			content_text_data TEXT,
			footer_text_data TEXT
		);
		CREATE TABLE message_template_button (
			_id INTEGER PRIMARY KEY,
			message_row_id INTEGER,
			text_data TEXT
		);
		CREATE TABLE message_location (
			message_row_id INTEGER PRIMARY KEY,
			latitude REAL,
			longitude REAL,
			place_name TEXT,
			place_address TEXT,
			url TEXT,
			live_location_final_latitude REAL,
			live_location_final_longitude REAL
		);
		INSERT INTO message VALUES
			(1, 10, 0, 'tpl-1', 1, 1700000001000, 27, NULL, 0, 0),
			(2, 10, 0, 'loc-1', 1, 1700000002000, 5, NULL, 0, 0),
			(3, 10, 0, 'img-1', 1, 1700000003000, 1, NULL, 0, 0),
			(4, 10, 0, 'doc-pre', 1, 1700000004000, 9, NULL, 0, 0),
			(5, 10, 0, 'voice-1', 1, 1700000005000, 2, NULL, 0, 0),
			(6, 10, 0, 'img-missing-row', 1, 1700000006000, 1, NULL, 0, 0),
			(7, 10, 0, 'loc-missing-row', 1, 1700000007000, 5, NULL, 0, 0);
		INSERT INTO message_template VALUES (1, 'Parcel arriving', 'Carrier Footer');
		INSERT INTO message_template_button VALUES (10, 1, 'Track now');
		INSERT INTO message_location VALUES
			(2, 37.7749, -122.4194, 'Cafe Atlas', '99 Harbor Way', 'https://maps.example.com/atlas', NULL, NULL),
			(7, 42.3601, -71.0589, 'Old Mill', '42 River Lane', 'https://maps.example.com/mill', NULL, NULL);
		INSERT INTO message_media VALUES
			(3, 'image/jpeg', 4096, 'Media/WhatsApp Images/pier.jpg', 800, 600, NULL, 'Sunset pier caption', NULL, NULL),
			(4, 'application/pdf', 2048, 'Media/WhatsApp Documents/contract.pdf', NULL, NULL, NULL, 'Preupgrade contract caption', NULL, NULL),
			(5, 'audio/ogg; codecs=opus', 1024, 'Media/WhatsApp Voice Notes/note.opus', NULL, NULL, 8, NULL, 'bring the cello tonight', NULL),
			(6, 'image/jpeg', 3072, 'Media/WhatsApp Images/lantern.jpg', 640, 480, NULL, 'Lantern gallery caption', NULL, NULL);
	`)

	incompletePath := filepath.Join(t.TempDir(), "incomplete.db")
	db, err := sql.Open("sqlite3", incompletePath)
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()

	_, err = db.ExecContext(t.Context(), `
		PRAGMA journal_mode=WAL;
		CREATE TABLE jid (_id INTEGER PRIMARY KEY, user TEXT, server TEXT, raw_string TEXT);
		CREATE TABLE chat (_id INTEGER PRIMARY KEY, jid_row_id INTEGER UNIQUE, hidden INTEGER, subject TEXT, group_type INTEGER DEFAULT 0, sort_timestamp INTEGER);
		CREATE TABLE message (_id INTEGER PRIMARY KEY, chat_row_id INTEGER, from_me INTEGER, key_id TEXT, sender_jid_row_id INTEGER, timestamp INTEGER, message_type INTEGER, text_data TEXT, status INTEGER, starred INTEGER);
		CREATE TABLE message_media (message_row_id INTEGER PRIMARY KEY, mime_type TEXT, file_size INTEGER, file_path TEXT, width INTEGER, height INTEGER, media_duration INTEGER, media_caption TEXT);
		CREATE TABLE message_template (message_row_id INTEGER PRIMARY KEY, content_text_data TEXT);
		CREATE TABLE message_template_button (_id INTEGER PRIMARY KEY, message_row_id INTEGER, text_data TEXT);
		CREATE TABLE message_location (message_row_id INTEGER PRIMARY KEY, latitude REAL, longitude REAL, place_name TEXT);
		INSERT INTO jid VALUES (1, '15555550101', 's.whatsapp.net', '15555550101@s.whatsapp.net');
		INSERT INTO chat VALUES (10, 1, 0, NULL, 0, 1700000000000);
		INSERT INTO message VALUES
			(1, 10, 0, 'tpl-1', 1, 1700000001000, 27, NULL, 0, 0),
			(2, 10, 0, 'loc-1', 1, 1700000002000, 5, NULL, 0, 0),
			(3, 10, 0, 'img-1', 1, 1700000003000, 1, NULL, 0, 0),
			(4, 10, 0, 'doc-pre', 1, 1700000004000, 9, NULL, 0, 0),
			(5, 10, 0, 'voice-1', 1, 1700000005000, 2, NULL, 0, 0),
			(6, 10, 0, 'img-missing-row', 1, 1700000006000, 1, NULL, 0, 0),
			(7, 10, 0, 'loc-missing-row', 1, 1700000007000, 5, NULL, 0, 0);
		INSERT INTO message_template VALUES (1, 'Parcel arriving');
		INSERT INTO message_template_button VALUES (10, 1, 'Track now');
		INSERT INTO message_location VALUES (2, 37.7749, -122.4194, 'Cafe Atlas');
		INSERT INTO message_media VALUES
			(3, 'image/jpeg', 4096, 'Media/WhatsApp Images/pier.jpg', 800, 600, NULL, NULL),
			(5, 'audio/ogg; codecs=opus', 1024, 'Media/WhatsApp Voice Notes/note.opus', NULL, NULL, 8, NULL);
	`)
	require.NoError(t, err)
	return fullDB, incompletePath
}

func TestImportAndroidFullAndIncompleteRoundTrip(t *testing.T) {
	ctx := t.Context()
	searchTerms := []string{"Footer", "Harbor", "pier", "Preupgrade", "cello", "Lantern", "River"}
	wantContains := map[string][]string{
		"tpl-1":           {"Parcel arriving", "Carrier Footer", "Track now"},
		"loc-1":           {"Cafe Atlas", "99 Harbor Way", "https://maps.example.com/atlas"},
		"img-1":           {"Sunset pier caption"},
		"doc-pre":         {"Preupgrade contract caption"},
		"voice-1":         {"bring the cello tonight"},
		"img-missing-row": {"Lantern gallery caption"},
		"loc-missing-row": {"Old Mill", "42 River Lane", "https://maps.example.com/mill"},
	}

	t.Run("full then incomplete preserves storage and search", func(t *testing.T) {
		fullDB, incompleteDB := createAndroidFullAndIncompleteDBs(t)
		st := testutil.NewTestStore(t)
		imp := NewImporter(st, nil)
		opts := DefaultOptions()
		opts.Phone = "+15555550100"
		engine := query.NewEngine(st.DB(), st.IsPostgreSQL())

		first, err := imp.Import(ctx, fullDB, opts)
		require.NoError(t, err)
		assert.Equal(t, int64(7), first.MessagesAdded)

		// Simulate a caption archived before the upgrade (no attachment or raw row).
		docID := messageIDByKey(t, st, first.SourceID, "doc-pre")
		_, err = st.DB().ExecContext(ctx, st.Rebind(`DELETE FROM attachments WHERE message_id = ?`), docID)
		require.NoError(t, err)
		_, err = st.DB().ExecContext(ctx, st.Rebind(`DELETE FROM message_raw WHERE message_id = ?`), docID)
		require.NoError(t, err)

		second, err := imp.Import(ctx, incompleteDB, opts)
		require.NoError(t, err)
		assert.Zero(t, second.Errors)
		assert.Zero(t, second.MessagesAdded)
		// Only doc-pre updates (backfilling its deleted raw row and attachment stats);
		// the other 6 messages are unchanged.
		assert.Equal(t, int64(1), second.MessagesUpdated)
		assert.Equal(t, int64(6), second.MessagesSkipped)

		for key, fragments := range wantContains {
			body, err := st.GetMessageBodyText(ctx, messageIDByKey(t, st, first.SourceID, key))
			require.NoError(t, err)
			for _, fragment := range fragments {
				assert.Contains(t, body, fragment, "key %s lost %q", key, fragment)
			}
		}
		for _, term := range searchTerms {
			hits, err := engine.Search(ctx, &search.Query{TextTerms: []string{term}}, 10, 0)
			require.NoError(t, err)
			assert.Len(t, hits, 1, "expected search hit for %q after incomplete re-import", term)
		}

		// Replaying the incomplete DB a second time is a complete no-op.
		replayIncomplete, err := imp.Import(ctx, incompleteDB, opts)
		require.NoError(t, err)
		assert.Zero(t, replayIncomplete.MessagesAdded)
		assert.Zero(t, replayIncomplete.MessagesUpdated)
		assert.Equal(t, int64(7), replayIncomplete.MessagesSkipped)

		// Re-importing the full DB restores the deleted pre-upgrade attachment/raw row
		// while leaving all 7 bodies intact.
		third, err := imp.Import(ctx, fullDB, opts)
		require.NoError(t, err)
		assert.Zero(t, third.Errors)
		assert.Zero(t, third.MessagesAdded)
		for key, fragments := range wantContains {
			body, err := st.GetMessageBodyText(ctx, messageIDByKey(t, st, first.SourceID, key))
			require.NoError(t, err)
			for _, fragment := range fragments {
				assert.Contains(t, body, fragment, "key %s missing %q after full re-import", key, fragment)
			}
		}
	})

	t.Run("incomplete then full restores storage and search", func(t *testing.T) {
		fullDB, incompleteDB := createAndroidFullAndIncompleteDBs(t)
		st := testutil.NewTestStore(t)
		imp := NewImporter(st, nil)
		opts := DefaultOptions()
		opts.Phone = "+15555550100"
		engine := query.NewEngine(st.DB(), st.IsPostgreSQL())

		first, err := imp.Import(ctx, incompleteDB, opts)
		require.NoError(t, err)
		assert.Equal(t, int64(7), first.MessagesAdded)
		for _, term := range searchTerms {
			hits, err := engine.Search(ctx, &search.Query{TextTerms: []string{term}}, 10, 0)
			require.NoError(t, err)
			assert.Empty(t, hits, "term %q should not be present before full import", term)
		}

		second, err := imp.Import(ctx, fullDB, opts)
		require.NoError(t, err)
		assert.Zero(t, second.Errors)
		assert.Zero(t, second.MessagesAdded)
		assert.Equal(t, int64(7), second.MessagesUpdated)

		for key, fragments := range wantContains {
			body, err := st.GetMessageBodyText(ctx, messageIDByKey(t, st, first.SourceID, key))
			require.NoError(t, err)
			for _, fragment := range fragments {
				assert.Contains(t, body, fragment, "key %s missing restored %q", key, fragment)
			}
		}
		for _, term := range searchTerms {
			hits, err := engine.Search(ctx, &search.Query{TextTerms: []string{term}}, 10, 0)
			require.NoError(t, err)
			assert.Len(t, hits, 1, "expected search hit for %q after full import", term)
		}

		third, err := imp.Import(ctx, fullDB, opts)
		require.NoError(t, err)
		assert.Zero(t, third.MessagesAdded)
		assert.Zero(t, third.MessagesUpdated)
		assert.Equal(t, int64(7), third.MessagesSkipped)
	})
}

func TestImportAndroidReusedIDRepliesInChatOnly(t *testing.T) {
	ctx := t.Context()
	waDBPath := createAndroidBaseDB(t, `
		CREATE TABLE message_quoted (message_row_id INTEGER PRIMARY KEY, key_id TEXT);
		INSERT INTO jid VALUES
			(2, '15555550202', 's.whatsapp.net', '15555550202@s.whatsapp.net'),
			(3, '15555550303', 's.whatsapp.net', '15555550303@s.whatsapp.net');
		INSERT INTO chat VALUES
			(20, 2, 0, NULL, 0, 1700000000000),
			(30, 3, 0, NULL, 0, 1700000000000);
		INSERT INTO message VALUES
			(1, 10, 0, 'dup-key', 1, 1700000001000, 0, 'Chat 10 original', 0, 0),
			(2, 20, 0, 'reply-early', 2, 1700000002000, 0, 'Reply before target', 0, 0),
			(5, 10, 0, 'ambig-key', 1, 1700000000500, 0, 'Chat 10 ambig', 0, 0),
			(6, 30, 0, 'ambig-key', 3, 1700000005000, 0, 'Chat 30 first', 0, 0),
			(7, 30, 0, 'ambig-key', 3, 1700000006000, 0, 'Chat 30 second', 0, 0),
			(8, 30, 0, 'reply-ambig', 3, 1700000007000, 0, 'Ambiguous reply', 0, 0);
		INSERT INTO message_quoted VALUES
			(2, 'dup-key'),
			(8, 'ambig-key');
	`)

	st := testutil.NewTestStore(t)
	imp := NewImporter(st, nil)
	opts := DefaultOptions()
	opts.Phone = "+15555550100"

	// Step 1: Chat 20 does not yet have its reused 'dup-key' and Chat 30 has two
	// 'ambig-key' messages; neither reply may link across chats or guess.
	_, err := imp.Import(ctx, waDBPath, opts)
	require.NoError(t, err)
	assert.Empty(t, archivedReplies(t, st))

	// Step 2: Add Chat 20's reused 'dup-key' and a second reply after it, then re-import.
	waDB, err := sql.Open("sqlite3", waDBPath)
	require.NoError(t, err)
	_, err = waDB.ExecContext(ctx, `
		INSERT INTO message VALUES
			(3, 20, 0, 'dup-key', 2, 1700000003000, 0, 'Chat 20 reused', 0, 0),
			(4, 20, 0, 'reply-late', 2, 1700000004000, 0, 'Reply after target', 0, 0);
		INSERT INTO message_quoted VALUES (4, 'dup-key');
	`)
	require.NoError(t, err)
	require.NoError(t, waDB.Close())

	second, err := imp.Import(ctx, waDBPath, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(2), second.MessagesAdded)
	assert.Equal(t, int64(1), second.MessagesUpdated) // reply-early linked to Chat 20's dup-key

	assert.Equal(t, map[string]string{
		"reply-early": "dup-key@1700000003",
		"reply-late":  "dup-key@1700000003",
	}, archivedReplies(t, st))

	// Step 3: Replay is a complete no-op.
	third, err := imp.Import(ctx, waDBPath, opts)
	require.NoError(t, err)
	assert.Zero(t, third.MessagesAdded)
	assert.Zero(t, third.MessagesUpdated)
}

func TestImportAndroidAliasRepliesEditedCaptionEmptyCountAndAttachments(t *testing.T) {
	ctx := t.Context()
	waDBPath := createAndroidBaseDB(t, `
		CREATE TABLE jid_map (lid_row_id INTEGER PRIMARY KEY, jid_row_id INTEGER);
		CREATE TABLE message_quoted (message_row_id INTEGER PRIMARY KEY, key_id TEXT);
		INSERT INTO jid VALUES (2, '999999999', 'lid', '999999999@lid');
		INSERT INTO jid_map VALUES (2, 1);
		INSERT INTO chat VALUES (20, 2, 0, NULL, 0, 1699999999000);
		INSERT INTO message VALUES
			(1, 10, 0, 'target-msg', 1, 1700000001000, 0, 'Original note', 0, 0),
			(2, 20, 0, 'target-msg', 2, 1700000001000, 0, 'Original note', 0, 0),
			(3, 10, 1, 'alias-reply', NULL, 1700000002000, 0, 'Replying via alias', 0, 0),
			(4, 20, 1, 'alias-reply', NULL, 1700000002000, 0, 'Replying via alias', 0, 0),
			(5, 10, 1, 'alias-cap', NULL, 1700000003000, 1, NULL, 0, 0),
			(6, 20, 1, 'alias-cap', NULL, 1700000003000, 1, NULL, 0, 0),
			(7, 10, 1, 'alias-media-only', NULL, 1700000004000, 1, NULL, 0, 0),
			(8, 20, 1, 'alias-media-only', NULL, 1700000004000, 1, NULL, 0, 0),
			(9, 10, 1, 'alias-att', NULL, 1700000005000, 1, NULL, 0, 0),
			(10, 20, 1, 'alias-att', NULL, 1700000005000, 1, NULL, 0, 0);
		INSERT INTO message_quoted VALUES (4, 'target-msg');
		INSERT INTO message_media VALUES
			(5, 'image/jpeg', 1000, 'cap-primary.jpg', 640, 480, NULL, NULL, NULL, NULL),
			(6, 'image/jpeg', 1000, 'cap-alias.jpg', NULL, NULL, NULL, 'Draft caption v2', NULL, NULL),
			(8, 'image/jpeg', 2000, 'only-alias.jpg', 320, 240, NULL, NULL, NULL, NULL),
			(9, 'image/jpeg', 5000, 'IMG-PRIMARY.jpg', 1200, 900, NULL, NULL, NULL, NULL),
			(10, 'image/jpeg', 5000, 'IMG-ALIAS.jpg', NULL, NULL, NULL, NULL, NULL, NULL);
	`)

	st := testutil.NewTestStore(t)
	imp := NewImporter(st, nil)
	opts := DefaultOptions()
	opts.Phone = "+15555550100"
	engine := query.NewEngine(st.DB(), st.IsPostgreSQL())

	first, err := imp.Import(ctx, waDBPath, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(5), first.MessagesAdded)
	assert.Zero(t, first.EmptyMessages)

	assert.Equal(t, map[string]string{"alias-reply": "target-msg"}, archivedReplies(t, st))

	capID := messageIDByKey(t, st, first.SourceID, "alias-cap")
	capBody, err := st.GetMessageBodyText(ctx, capID)
	require.NoError(t, err)
	assert.Equal(t, "Draft caption v2", capBody)

	attID := messageIDByKey(t, st, first.SourceID, "alias-att")
	atts, err := st.MessageAttachmentsByPartKeyContext(ctx, attID, "whatsapp:media")
	require.NoError(t, err)
	require.Len(t, atts, 1)
	assert.Equal(t, "IMG-PRIMARY.jpg", atts[0].Filename)
	assert.Equal(t, int64(1200), atts[0].Width)
	assert.Equal(t, int64(900), atts[0].Height)

	// Replaying identical alias DB must not rewrite attachment details or count updates.
	second, err := imp.Import(ctx, waDBPath, opts)
	require.NoError(t, err)
	assert.Zero(t, second.MessagesAdded)
	assert.Zero(t, second.MessagesUpdated)
	assert.Zero(t, second.EmptyMessages)

	attsAfter, err := st.MessageAttachmentsByPartKeyContext(ctx, attID, "whatsapp:media")
	require.NoError(t, err)
	require.Len(t, attsAfter, 1)
	assert.Equal(t, "IMG-PRIMARY.jpg", attsAfter[0].Filename)
	assert.Equal(t, int64(1200), attsAfter[0].Width)
	assert.Equal(t, int64(900), attsAfter[0].Height)

	// Alias copies only fill missing text and never replace or clear saved text.
	for _, edited := range []string{"Alias replacement", ""} {
		waDB, err := sql.Open("sqlite3", waDBPath)
		require.NoError(t, err)
		_, err = waDB.ExecContext(ctx, `UPDATE message_media SET media_caption = ? WHERE message_row_id = 6`, edited)
		require.NoError(t, err)
		require.NoError(t, waDB.Close())

		upd, err := imp.Import(ctx, waDBPath, opts)
		require.NoError(t, err)
		assert.Zero(t, upd.MessagesUpdated)
		body, err := st.GetMessageBodyText(ctx, capID)
		require.NoError(t, err)
		assert.Equal(t, "Draft caption v2", body)
	}

	hits, err := engine.Search(ctx, &search.Query{TextTerms: []string{"Draft"}}, 10, 0)
	require.NoError(t, err)
	assert.Len(t, hits, 1)

	// A non-empty caption on the primary copy still replaces the saved caption, even when shorter.
	waDB, err := sql.Open("sqlite3", waDBPath)
	require.NoError(t, err)
	_, err = waDB.ExecContext(ctx, `UPDATE message_media SET media_caption = 'Final' WHERE message_row_id = 5`)
	require.NoError(t, err)
	require.NoError(t, waDB.Close())

	primUpd, err := imp.Import(ctx, waDBPath, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(1), primUpd.MessagesUpdated)
	body, err := st.GetMessageBodyText(ctx, capID)
	require.NoError(t, err)
	assert.Equal(t, "Final", body)

	hits, err = engine.Search(ctx, &search.Query{TextTerms: []string{"Final"}}, 10, 0)
	require.NoError(t, err)
	assert.Len(t, hits, 1)
	hits, err = engine.Search(ctx, &search.Query{TextTerms: []string{"Draft"}}, 10, 0)
	require.NoError(t, err)
	assert.Empty(t, hits)

	replay, err := imp.Import(ctx, waDBPath, opts)
	require.NoError(t, err)
	assert.Zero(t, replay.MessagesUpdated)
}

func TestImportAndroidPrimaryMissingMediaAndEmptyAliasCaptionPreservesSaved(t *testing.T) {
	ctx := t.Context()
	waDBPath := createAndroidBaseDB(t, `
		CREATE TABLE jid_map (lid_row_id INTEGER PRIMARY KEY, jid_row_id INTEGER);
		INSERT INTO jid VALUES (2, '999999999', 'lid', '999999999@lid');
		INSERT INTO jid_map VALUES (2, 1);
		INSERT INTO chat VALUES (20, 2, 0, NULL, 0, 1699999999000);
		INSERT INTO message VALUES
			(1, 10, 1, 'alias-missing-primary', NULL, 1700000001000, 1, NULL, 0, 0),
			(2, 20, 1, 'alias-missing-primary', NULL, 1700000001000, 1, NULL, 0, 0);
		INSERT INTO message_media VALUES
			(1, 'image/jpeg', 1000, 'photo.jpg', 640, 480, NULL, 'Harbor sunset photo', NULL, NULL),
			(2, 'image/jpeg', 1000, 'photo.jpg', 640, 480, NULL, 'Harbor sunset photo', NULL, NULL);
	`)

	st := testutil.NewTestStore(t)
	imp := NewImporter(st, nil)
	opts := DefaultOptions()
	opts.Phone = "+15555550100"
	engine := query.NewEngine(st.DB(), st.IsPostgreSQL())

	first, err := imp.Import(ctx, waDBPath, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(1), first.MessagesAdded)
	msgID := messageIDByKey(t, st, first.SourceID, "alias-missing-primary")

	// Drop the primary copy's message_media row and clear the alias copy's caption.
	waDB, err := sql.Open("sqlite3", waDBPath)
	require.NoError(t, err)
	_, err = waDB.ExecContext(ctx, `
		DELETE FROM message_media WHERE message_row_id = 1;
		UPDATE message_media SET media_caption = '' WHERE message_row_id = 2;
	`)
	require.NoError(t, err)
	require.NoError(t, waDB.Close())

	second, err := imp.Import(ctx, waDBPath, opts)
	require.NoError(t, err)
	assert.Zero(t, second.MessagesAdded)
	assert.Zero(t, second.MessagesUpdated)

	body, err := st.GetMessageBodyText(ctx, msgID)
	require.NoError(t, err)
	assert.Equal(t, "Harbor sunset photo", body)

	hits, err := engine.Search(ctx, &search.Query{TextTerms: []string{"Harbor"}}, 10, 0)
	require.NoError(t, err)
	assert.Len(t, hits, 1)
}

func TestImportAndroidShorterCorrectedAddressAndTranscriptUpdate(t *testing.T) {
	ctx := t.Context()
	for _, preUpgrade := range []bool{false, true} {
		name := "post-upgrade"
		if preUpgrade {
			name = "pre-upgrade"
		}
		t.Run(name, func(t *testing.T) {
			waDBPath := createAndroidBaseDB(t, `
				CREATE TABLE message_location (
					message_row_id INTEGER PRIMARY KEY,
					latitude REAL, longitude REAL,
					place_name TEXT, place_address TEXT, url TEXT,
					live_location_final_latitude REAL, live_location_final_longitude REAL
				);
				INSERT INTO message VALUES
					(1, 10, 0, 'loc-fix', 1, 1700000001000, 5, NULL, 0, 0),
					(2, 10, 0, 'voice-fix', 1, 1700000002000, 2, NULL, 0, 0);
				INSERT INTO message_location VALUES
					(1, 37.7749, -122.4194, 'Cafe Atlas', '9999 Very Long Harbor Boulevard Suite 400', 'https://maps.example.com/atlas', NULL, NULL);
				INSERT INTO message_media VALUES
					(2, 'audio/ogg; codecs=opus', 1024, 'note.opus', NULL, NULL, 8, NULL, 'please bring the acoustic guitar to rehearsal tomorrow evening', NULL);
			`)

			st := testutil.NewTestStore(t)
			imp := NewImporter(st, nil)
			opts := DefaultOptions()
			opts.Phone = "+15555550100"
			engine := query.NewEngine(st.DB(), st.IsPostgreSQL())

			first, err := imp.Import(ctx, waDBPath, opts)
			require.NoError(t, err)
			assert.Equal(t, int64(2), first.MessagesAdded)

			locID := messageIDByKey(t, st, first.SourceID, "loc-fix")
			voiceID := messageIDByKey(t, st, first.SourceID, "voice-fix")
			if preUpgrade {
				// Simulate pre-upgrade message_raw without body_parts.
				_, err = st.DB().ExecContext(ctx, st.Rebind(`DELETE FROM message_raw WHERE message_id IN (?, ?)`), locID, voiceID)
				require.NoError(t, err)
			}

			waDB, err := sql.Open("sqlite3", waDBPath)
			require.NoError(t, err)
			_, err = waDB.ExecContext(ctx, `
				UPDATE message_location SET place_address = '9 Oak' WHERE message_row_id = 1;
				UPDATE message_media SET raw_transcription_text = 'bring guitar' WHERE message_row_id = 2;
			`)
			require.NoError(t, err)
			require.NoError(t, waDB.Close())

			second, err := imp.Import(ctx, waDBPath, opts)
			require.NoError(t, err)
			assert.Zero(t, second.MessagesAdded)
			assert.Equal(t, int64(2), second.MessagesUpdated)

			locBody, err := st.GetMessageBodyText(ctx, locID)
			require.NoError(t, err)
			assert.Contains(t, locBody, "9 Oak")
			assert.NotContains(t, locBody, "Harbor Boulevard")

			voiceBody, err := st.GetMessageBodyText(ctx, voiceID)
			require.NoError(t, err)
			assert.Equal(t, "bring guitar", voiceBody)

			hits, err := engine.Search(ctx, &search.Query{TextTerms: []string{"Oak"}}, 10, 0)
			require.NoError(t, err)
			assert.Len(t, hits, 1)
			hits, err = engine.Search(ctx, &search.Query{TextTerms: []string{"Harbor"}}, 10, 0)
			require.NoError(t, err)
			assert.Empty(t, hits)
			hits, err = engine.Search(ctx, &search.Query{TextTerms: []string{"guitar"}}, 10, 0)
			require.NoError(t, err)
			assert.Len(t, hits, 1)
			hits, err = engine.Search(ctx, &search.Query{TextTerms: []string{"acoustic"}}, 10, 0)
			require.NoError(t, err)
			assert.Empty(t, hits)
		})
	}
}

func TestImportAndroidAliasFailedCopyAfterHashingRetriesOnNextImport(t *testing.T) {
	ctx := t.Context()
	mediaDir := filepath.Join(t.TempDir(), "Media")
	require.NoError(t, os.MkdirAll(filepath.Join(mediaDir, "WhatsApp Images"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(mediaDir, "WhatsApp Images", "IMG-ALIAS-RETRY.jpg"), []byte("alias-retry-photo-bytes"), 0o600))

	waDBPath := createAndroidBaseDB(t, `
		CREATE TABLE jid_map (lid_row_id INTEGER PRIMARY KEY, jid_row_id INTEGER);
		INSERT INTO jid VALUES (2, '999999999', 'lid', '999999999@lid');
		INSERT INTO jid_map VALUES (2, 1);
		INSERT INTO chat VALUES (20, 2, 0, NULL, 0, 1699999999000);
		INSERT INTO message VALUES
			(1, 10, 0, 'alias-retry', 1, 1700000001000, 1, NULL, 0, 0),
			(2, 20, 0, 'alias-retry', 2, 1700000001000, 1, NULL, 0, 0);
		INSERT INTO message_media VALUES
			(2, 'image/jpeg', 23, 'Media/WhatsApp Images/IMG-ALIAS-RETRY.jpg', 400, 300, NULL, NULL, NULL, NULL);
	`)

	st := testutil.NewTestStore(t)
	imp := NewImporter(st, nil)

	// First import: AttachmentsDir exists, but the two-hex-char shard path is a
	// regular file so StoreAttachmentFromFile hashes the media and then fails copying.
	sum := sha256.Sum256([]byte("alias-retry-photo-bytes"))
	shardPrefix := hex.EncodeToString(sum[:1])
	blockedAttDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(blockedAttDir, shardPrefix), []byte("block"), 0o600))
	badOpts := DefaultOptions()
	badOpts.Phone = "+15555550100"
	badOpts.MediaDir = mediaDir
	badOpts.AttachmentsDir = blockedAttDir

	first, err := imp.Import(ctx, waDBPath, badOpts)
	require.NoError(t, err)
	assert.Positive(t, first.Errors)

	msgID := messageIDByKey(t, st, first.SourceID, "alias-retry")
	beforeAtts, err := st.MessageAttachmentsByPartKeyContext(ctx, msgID, "whatsapp:media")
	require.NoError(t, err)
	require.Len(t, beforeAtts, 1)
	assert.NotEmpty(t, beforeAtts[0].ContentHash)
	assert.Empty(t, beforeAtts[0].StoragePath)

	// Second import: AttachmentsDir is now writable; storage_path must be populated.
	goodOpts := badOpts
	goodOpts.AttachmentsDir = t.TempDir()

	second, err := imp.Import(ctx, waDBPath, goodOpts)
	require.NoError(t, err)
	assert.Zero(t, second.Errors)
	assert.Equal(t, int64(1), second.MediaCopied)
	assert.Equal(t, int64(1), second.MessagesUpdated)

	afterAtts, err := st.MessageAttachmentsByPartKeyContext(ctx, msgID, "whatsapp:media")
	require.NoError(t, err)
	require.Len(t, afterAtts, 1)
	assert.NotEmpty(t, afterAtts[0].StoragePath)
	assert.Equal(t, beforeAtts[0].ContentHash, afterAtts[0].ContentHash)

	// Replay does not re-copy or mark updated.
	third, err := imp.Import(ctx, waDBPath, goodOpts)
	require.NoError(t, err)
	assert.Zero(t, third.MessagesUpdated)
	assert.Zero(t, third.MediaCopied)
}

func TestImportAndroidPreUpgradeCaptionOnlyPreservedOnEmptyCaption(t *testing.T) {
	ctx := t.Context()
	waDBPath := createAndroidBaseDB(t, `
		INSERT INTO message VALUES
			(1, 10, 1, 'pre-cap-only', NULL, 1700000001000, 1, NULL, 0, 0);
		INSERT INTO message_media VALUES
			(1, 'image/jpeg', 1024, 'Media/WhatsApp Images/bridge.jpg', 800, 600, NULL, 'Golden bridge at dusk', NULL, NULL);
	`)

	st := testutil.NewTestStore(t)
	imp := NewImporter(st, nil)
	opts := DefaultOptions()
	opts.Phone = "+15555550100"
	engine := query.NewEngine(st.DB(), st.IsPostgreSQL())

	first, err := imp.Import(ctx, waDBPath, opts)
	require.NoError(t, err)
	msgID := messageIDByKey(t, st, first.SourceID, "pre-cap-only")

	// Simulate an archive written before body_parts existed in message_raw.
	legacyRaw := []byte(`{"row_id":1,"chat_row_id":10,"from_me":1,"key_id":"pre-cap-only","sender_jid_row_id":{"Int64":0,"Valid":false},"sender_raw_string":{"String":"","Valid":false},"sender_user":{"String":"","Valid":false},"sender_server":{"String":"","Valid":false},"timestamp":1700000001000,"message_type":1,"text_data":{"String":"","Valid":false},"status":0,"starred":0}`)
	require.NoError(t, st.UpsertMessageRawWithFormatContext(ctx, msgID, legacyRaw, "whatsapp_json"))

	// Re-import with an empty caption.
	waDB, err := sql.Open("sqlite3", waDBPath)
	require.NoError(t, err)
	_, err = waDB.ExecContext(ctx, `UPDATE message_media SET media_caption = '' WHERE message_row_id = 1`)
	require.NoError(t, err)
	require.NoError(t, waDB.Close())

	second, err := imp.Import(ctx, waDBPath, opts)
	require.NoError(t, err)
	assert.Zero(t, second.MessagesAdded)
	assert.Zero(t, second.MessagesUpdated)

	body, err := st.GetMessageBodyText(ctx, msgID)
	require.NoError(t, err)
	assert.Equal(t, "Golden bridge at dusk", body)

	hits, err := engine.Search(ctx, &search.Query{TextTerms: []string{"bridge"}}, 10, 0)
	require.NoError(t, err)
	assert.Len(t, hits, 1)
}

func TestImportAndroidFailedCopyAfterHashingPreservesStoredFile(t *testing.T) {
	ctx := t.Context()
	mediaDir := filepath.Join(t.TempDir(), "Media")
	require.NoError(t, os.MkdirAll(filepath.Join(mediaDir, "WhatsApp Images"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(mediaDir, "WhatsApp Images", "IMG-KEEP.jpg"), []byte("stored-photo-bytes"), 0o600))

	waDBPath := createAndroidBaseDB(t, `
		INSERT INTO message VALUES (1, 10, 0, 'keep-file', 1, 1700000001000, 1, NULL, 0, 0);
		INSERT INTO message_media VALUES
			(1, 'image/jpeg', 18, 'Media/WhatsApp Images/IMG-KEEP.jpg', 400, 300, NULL, NULL, NULL, NULL);
	`)

	st := testutil.NewTestStore(t)
	imp := NewImporter(st, nil)
	opts := DefaultOptions()
	opts.Phone = "+15555550100"
	opts.MediaDir = mediaDir
	opts.AttachmentsDir = t.TempDir()

	first, err := imp.Import(ctx, waDBPath, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(1), first.MediaCopied)

	msgID := messageIDByKey(t, st, first.SourceID, "keep-file")
	beforeAtts, err := st.MessageAttachmentsByPartKeyContext(ctx, msgID, "whatsapp:media")
	require.NoError(t, err)
	require.Len(t, beforeAtts, 1)
	require.NotEmpty(t, beforeAtts[0].StoragePath)
	require.NotEmpty(t, beforeAtts[0].ContentHash)

	// Block the two-hex-char shard path with a regular file so
	// StoreAttachmentFromFile hashes the media and then fails during copy.
	sum := sha256.Sum256([]byte("stored-photo-bytes"))
	shardPrefix := hex.EncodeToString(sum[:1])
	blockedAttDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(blockedAttDir, shardPrefix), []byte("block"), 0o600))
	badOpts := opts
	badOpts.AttachmentsDir = blockedAttDir

	second, err := imp.Import(ctx, waDBPath, badOpts)
	require.NoError(t, err)
	assert.Positive(t, second.Errors)

	afterAtts, err := st.MessageAttachmentsByPartKeyContext(ctx, msgID, "whatsapp:media")
	require.NoError(t, err)
	require.Len(t, afterAtts, 1)
	assert.Equal(t, beforeAtts[0].StoragePath, afterAtts[0].StoragePath)
	assert.Equal(t, beforeAtts[0].ContentHash, afterAtts[0].ContentHash)
}

// downgradeArchiveToLegacy converts stored WhatsApp rows into the shape
// produced before per-field body_parts existed: main (combined text, no
// body_parts) or v0.29.0 (also without unstored attachment metadata rows).
func downgradeArchiveToLegacy(t *testing.T, st *store.Store, sourceID int64, v029 bool) {
	t.Helper()
	ctx := t.Context()

	var keys []string
	func() {
		rows, err := st.DB().QueryContext(
			ctx,
			st.Rebind(`SELECT source_message_id FROM messages WHERE source_id = ?`),
			sourceID,
		)
		require.NoError(t, err)
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var k string
			require.NoError(t, rows.Scan(&k))
			keys = append(keys, k)
		}
		require.NoError(t, rows.Err())
	}()

	stored, err := st.StoredMessagesContext(ctx, sourceID, "whatsapp_json", keys)
	require.NoError(t, err)
	for _, msg := range stored {
		if len(msg.Raw) == 0 {
			continue
		}
		var waMsg waMessage
		require.NoError(t, json.Unmarshal(msg.Raw, &waMsg))
		waMsg.BodyParts = nil
		stripped, err := marshalWhatsAppRaw(waMsg)
		require.NoError(t, err)
		require.NoError(t, st.UpsertMessageRawWithFormatContext(ctx, msg.ID, stripped, "whatsapp_json"))
	}

	if v029 {
		_, err = st.DB().ExecContext(
			ctx,
			st.Rebind(`
				DELETE FROM attachments
				WHERE message_id IN (SELECT id FROM messages WHERE source_id = ?)
				  AND COALESCE(storage_path, '') = ''
			`),
			sourceID,
		)
		require.NoError(t, err)
	}
}

func TestImportAndroidSavedReplyPreservedWhenPhoneMappingAppears(t *testing.T) {
	ctx := t.Context()

	// DB 1: @lid chat only (no jid_map) containing both original and reply.
	lidOnlyDDL := `
		INSERT INTO jid VALUES (2, '999999999', 'lid', '999999999@lid');
		INSERT INTO chat VALUES (20, 2, 0, NULL, 0, 1700000005000);
		CREATE TABLE message_quoted (message_row_id INTEGER PRIMARY KEY, key_id TEXT);
		INSERT INTO message VALUES
			(1, 20, 0, 'orig-lid', 2, 1700000001000, 0, 'Original note', 0, 0),
			(2, 20, 1, 'reply-lid', NULL, 1700000002000, 0, 'Replying to original', 0, 0);
		INSERT INTO message_quoted VALUES (2, 'orig-lid');
	`
	// DB 2: jid_map now maps @lid to the phone chat, and backup lacks orig-lid.
	mappedNoOrigDDL := `
		CREATE TABLE jid_map (lid_row_id INTEGER PRIMARY KEY, jid_row_id INTEGER);
		CREATE TABLE message_quoted (message_row_id INTEGER PRIMARY KEY, key_id TEXT);
		INSERT INTO jid VALUES (2, '999999999', 'lid', '999999999@lid');
		INSERT INTO jid_map VALUES (2, 1);
		INSERT INTO chat VALUES (20, 2, 0, NULL, 0, 1700000005000);
		INSERT INTO message VALUES
			(2, 20, 1, 'reply-lid', NULL, 1700000002000, 0, 'Replying to original', 0, 0);
		INSERT INTO message_quoted VALUES (2, 'orig-lid');
	`
	// DB 3: mapped chat with both original and reply present.
	mappedWithOrigDDL := `
		CREATE TABLE jid_map (lid_row_id INTEGER PRIMARY KEY, jid_row_id INTEGER);
		CREATE TABLE message_quoted (message_row_id INTEGER PRIMARY KEY, key_id TEXT);
		INSERT INTO jid VALUES (2, '999999999', 'lid', '999999999@lid');
		INSERT INTO jid_map VALUES (2, 1);
		INSERT INTO chat VALUES (20, 2, 0, NULL, 0, 1700000005000);
		INSERT INTO message VALUES
			(1, 20, 0, 'orig-lid', 2, 1700000001000, 0, 'Original note', 0, 0),
			(2, 20, 1, 'reply-lid', NULL, 1700000002000, 0, 'Replying to original', 0, 0);
		INSERT INTO message_quoted VALUES (2, 'orig-lid');
	`

	for _, archiveShape := range []struct {
		name string
		v029 bool
	}{
		{name: "v0.29.0", v029: true},
		{name: "main", v029: false},
	} {
		t.Run(archiveShape.name+"/lid then mapped-without-original keeps saved reply", func(t *testing.T) {
			lidDB := createAndroidBaseDB(t, lidOnlyDDL)
			mappedNoOrigDB := createAndroidBaseDB(t, mappedNoOrigDDL)

			st := testutil.NewTestStore(t)
			imp := NewImporter(st, nil)
			opts := DefaultOptions()
			opts.Phone = "+15555550100"

			first, err := imp.Import(ctx, lidDB, opts)
			require.NoError(t, err)
			assert.Equal(t, map[string]string{"reply-lid": "orig-lid"}, archivedReplies(t, st))

			downgradeArchiveToLegacy(t, st, first.SourceID, archiveShape.v029)

			// Phone mapping appears and backup lacks orig-lid: saved link MUST stay.
			_, err = imp.Import(ctx, mappedNoOrigDB, opts)
			require.NoError(t, err)
			assert.Equal(t, map[string]string{"reply-lid": "orig-lid"}, archivedReplies(t, st))

			// Replaying mapped-without-original is a no-op and keeps the link.
			replay, err := imp.Import(ctx, mappedNoOrigDB, opts)
			require.NoError(t, err)
			assert.Zero(t, replay.MessagesUpdated)
			assert.Equal(t, map[string]string{"reply-lid": "orig-lid"}, archivedReplies(t, st))
		})

		t.Run(archiveShape.name+"/mapped-without-original then mapped-with-original links and keeps", func(t *testing.T) {
			mappedNoOrigDB := createAndroidBaseDB(t, mappedNoOrigDDL)
			mappedWithOrigDB := createAndroidBaseDB(t, mappedWithOrigDDL)

			st := testutil.NewTestStore(t)
			imp := NewImporter(st, nil)
			opts := DefaultOptions()
			opts.Phone = "+15555550100"

			first, err := imp.Import(ctx, mappedNoOrigDB, opts)
			require.NoError(t, err)
			assert.Empty(t, archivedReplies(t, st))

			downgradeArchiveToLegacy(t, st, first.SourceID, archiveShape.v029)

			// Unlinked reply links once the original arrives in the same conversation.
			_, err = imp.Import(ctx, mappedWithOrigDB, opts)
			require.NoError(t, err)
			assert.Equal(t, map[string]string{"reply-lid": "orig-lid"}, archivedReplies(t, st))

			// Re-importing the backup lacking orig-lid keeps the saved link.
			_, err = imp.Import(ctx, mappedNoOrigDB, opts)
			require.NoError(t, err)
			assert.Equal(t, map[string]string{"reply-lid": "orig-lid"}, archivedReplies(t, st))
		})
	}
}

func TestImportAndroidLegacyCombinedBodyMainFieldUpdatesAndPreserves(t *testing.T) {
	ctx := t.Context()

	baseDDL := `
		CREATE TABLE message_location (
			message_row_id INTEGER PRIMARY KEY,
			latitude REAL, longitude REAL,
			place_name TEXT, place_address TEXT, url TEXT,
			live_location_final_latitude REAL, live_location_final_longitude REAL
		);
		CREATE TABLE message_template (
			message_row_id INTEGER PRIMARY KEY,
			content_text_data TEXT, footer_text_data TEXT
		);
		CREATE TABLE message_template_button (
			_id INTEGER PRIMARY KEY, message_row_id INTEGER, text_data TEXT
		);
		INSERT INTO message VALUES
			(1, 10, 0, 'img-cap', 1, 1700000001000, 1, NULL, 0, 0),
			(2, 10, 0, 'img-text', 1, 1700000002000, 1, 'Long original photo text', 0, 0),
			(3, 10, 0, 'loc-nourl', 1, 1700000003000, 5, NULL, 0, 0),
			(4, 10, 0, 'tpl-opt', 1, 1700000004000, 27, NULL, 0, 0);
		INSERT INTO message_media VALUES
			(1, 'image/jpeg', 2048, 'Media/WhatsApp Images/cap.jpg', 800, 600, NULL, 'Long original sunset caption', NULL, NULL),
			(2, 'image/jpeg', 2048, 'Media/WhatsApp Images/txt.jpg', 800, 600, NULL, NULL, NULL, NULL);
		INSERT INTO message_location VALUES
			(3, 37.7749, -122.4194, 'Cafe Atlas', '9999 Long Harbor Boulevard', NULL, NULL, NULL);
		INSERT INTO message_template VALUES
			(4, 'Parcel arriving', 'Old Carrier Footer');
		INSERT INTO message_template_button VALUES
			(10, 4, 'Track now');
	`
	editedDDL := `
		CREATE TABLE message_location (
			message_row_id INTEGER PRIMARY KEY,
			latitude REAL, longitude REAL,
			place_name TEXT, place_address TEXT, url TEXT,
			live_location_final_latitude REAL, live_location_final_longitude REAL
		);
		CREATE TABLE message_template (
			message_row_id INTEGER PRIMARY KEY,
			content_text_data TEXT, footer_text_data TEXT
		);
		CREATE TABLE message_template_button (
			_id INTEGER PRIMARY KEY, message_row_id INTEGER, text_data TEXT
		);
		INSERT INTO message VALUES
			(1, 10, 0, 'img-cap', 1, 1700000001000, 1, NULL, 0, 0),
			(2, 10, 0, 'img-text', 1, 1700000002000, 1, 'Photo', 0, 0),
			(3, 10, 0, 'loc-nourl', 1, 1700000003000, 5, NULL, 0, 0),
			(4, 10, 0, 'tpl-opt', 1, 1700000004000, 27, NULL, 0, 0);
		INSERT INTO message_media VALUES
			(1, 'image/jpeg', 2048, 'Media/WhatsApp Images/cap.jpg', 800, 600, NULL, 'Sunset', NULL, NULL),
			(2, 'image/jpeg', 2048, 'Media/WhatsApp Images/txt.jpg', 800, 600, NULL, NULL, NULL, NULL);
		INSERT INTO message_location VALUES
			(3, 37.7749, -122.4194, 'Cafe Atlas', '9 Oak', NULL, NULL, NULL);
		INSERT INTO message_template VALUES
			(4, 'Parcel delivered', NULL);
		INSERT INTO message_template_button VALUES
			(10, 4, 'Track now');
	`
	missingMainDDL := `
		CREATE TABLE message_location (
			message_row_id INTEGER PRIMARY KEY,
			latitude REAL, longitude REAL,
			place_name TEXT, place_address TEXT, url TEXT,
			live_location_final_latitude REAL, live_location_final_longitude REAL
		);
		CREATE TABLE message_template (
			message_row_id INTEGER PRIMARY KEY,
			content_text_data TEXT, footer_text_data TEXT
		);
		INSERT INTO message VALUES
			(1, 10, 0, 'img-cap', 1, 1700000001000, 1, NULL, 0, 0),
			(2, 10, 0, 'img-text', 1, 1700000002000, 1, '', 0, 0),
			(3, 10, 0, 'loc-nourl', 1, 1700000003000, 5, NULL, 0, 0),
			(4, 10, 0, 'tpl-opt', 1, 1700000004000, 27, NULL, 0, 0);
		INSERT INTO message_media VALUES
			(1, 'image/jpeg', 2048, 'Media/WhatsApp Images/cap.jpg', 800, 600, NULL, '', NULL, NULL),
			(2, 'image/jpeg', 2048, 'Media/WhatsApp Images/txt.jpg', 800, 600, NULL, NULL, NULL, NULL);
		INSERT INTO message_location VALUES
			(3, 37.7749, -122.4194, 'Cafe Atlas', NULL, NULL, NULL, NULL);
		INSERT INTO message_template VALUES
			(4, NULL, 'Only footer');
	`

	seedLegacy := func(t *testing.T, st *store.Store, imp *Importer, opts ImportOptions, baseDB string, v029 bool) int64 {
		t.Helper()
		first, err := imp.Import(ctx, baseDB, opts)
		require.NoError(t, err)
		downgradeArchiveToLegacy(t, st, first.SourceID, v029)
		if v029 {
			// v0.29.0 archived text_data and media_caption only (no location or template bodies).
			for _, key := range []string{"loc-nourl", "tpl-opt"} {
				id := messageIDByKey(t, st, first.SourceID, key)
				require.NoError(t, st.UpsertMessageBodyContext(ctx, id, sql.NullString{}, sql.NullString{}))
				require.NoError(t, st.IndexStoredMessageContext(ctx, id))
			}
		}
		return first.SourceID
	}

	assertEditedState := func(t *testing.T, st *store.Store, engine query.Engine, sourceID int64) {
		t.Helper()
		imgCapBody, err := st.GetMessageBodyText(ctx, messageIDByKey(t, st, sourceID, "img-cap"))
		require.NoError(t, err)
		assert.Equal(t, "Sunset", imgCapBody)

		imgTextBody, err := st.GetMessageBodyText(ctx, messageIDByKey(t, st, sourceID, "img-text"))
		require.NoError(t, err)
		assert.Equal(t, "Photo", imgTextBody)

		locBody, err := st.GetMessageBodyText(ctx, messageIDByKey(t, st, sourceID, "loc-nourl"))
		require.NoError(t, err)
		assert.Contains(t, locBody, "9 Oak")
		assert.NotContains(t, locBody, "Harbor Boulevard")

		tplBody, err := st.GetMessageBodyText(ctx, messageIDByKey(t, st, sourceID, "tpl-opt"))
		require.NoError(t, err)
		assert.Contains(t, tplBody, "Parcel delivered")
		assert.Contains(t, tplBody, "Track now")

		for _, term := range []string{"Sunset", "Photo", "Oak", "delivered"} {
			hits, err := engine.Search(ctx, &search.Query{TextTerms: []string{term}}, 10, 0)
			require.NoError(t, err)
			assert.Len(t, hits, 1, "expected search hit for %q", term)
		}
		for _, gone := range []string{"original", "Harbor"} {
			hits, err := engine.Search(ctx, &search.Query{TextTerms: []string{gone}}, 10, 0)
			require.NoError(t, err)
			assert.Empty(t, hits, "stale term %q should not match", gone)
		}
	}

	for _, archiveShape := range []struct {
		name string
		v029 bool
	}{
		{name: "v0.29.0", v029: true},
		{name: "main", v029: false},
	} {
		t.Run(archiveShape.name+"/edited then missing-main", func(t *testing.T) {
			baseDB := createAndroidBaseDB(t, baseDDL)
			editedDB := createAndroidBaseDB(t, editedDDL)
			missingMainDB := createAndroidBaseDB(t, missingMainDDL)

			st := testutil.NewTestStore(t)
			imp := NewImporter(st, nil)
			opts := DefaultOptions()
			opts.Phone = "+15555550100"
			engine := query.NewEngine(st.DB(), st.IsPostgreSQL())

			sourceID := seedLegacy(t, st, imp, opts, baseDB, archiveShape.v029)

			// Step 1: edited main fields update even without URL/footer and save body_parts.
			_, err := imp.Import(ctx, editedDB, opts)
			require.NoError(t, err)
			assertEditedState(t, st, engine, sourceID)

			// Step 2: missing/empty main fields keep the saved parts intact.
			_, err = imp.Import(ctx, missingMainDB, opts)
			require.NoError(t, err)
			imgCapBody, err := st.GetMessageBodyText(ctx, messageIDByKey(t, st, sourceID, "img-cap"))
			require.NoError(t, err)
			assert.Equal(t, "Sunset", imgCapBody)
			imgTextBody, err := st.GetMessageBodyText(ctx, messageIDByKey(t, st, sourceID, "img-text"))
			require.NoError(t, err)
			assert.Equal(t, "Photo", imgTextBody)
			locBody, err := st.GetMessageBodyText(ctx, messageIDByKey(t, st, sourceID, "loc-nourl"))
			require.NoError(t, err)
			assert.Contains(t, locBody, "9 Oak")
			tplBody, err := st.GetMessageBodyText(ctx, messageIDByKey(t, st, sourceID, "tpl-opt"))
			require.NoError(t, err)
			assert.Contains(t, tplBody, "Parcel delivered")
		})

		t.Run(archiveShape.name+"/missing-main then edited", func(t *testing.T) {
			baseDB := createAndroidBaseDB(t, baseDDL)
			editedDB := createAndroidBaseDB(t, editedDDL)
			missingMainDB := createAndroidBaseDB(t, missingMainDDL)

			st := testutil.NewTestStore(t)
			imp := NewImporter(st, nil)
			opts := DefaultOptions()
			opts.Phone = "+15555550100"
			engine := query.NewEngine(st.DB(), st.IsPostgreSQL())

			sourceID := seedLegacy(t, st, imp, opts, baseDB, archiveShape.v029)

			// Step 1: missing/empty main fields keep legacy combined text whole.
			_, err := imp.Import(ctx, missingMainDB, opts)
			require.NoError(t, err)

			imgCapBody, err := st.GetMessageBodyText(ctx, messageIDByKey(t, st, sourceID, "img-cap"))
			require.NoError(t, err)
			assert.Equal(t, "Long original sunset caption", imgCapBody)
			imgTextBody, err := st.GetMessageBodyText(ctx, messageIDByKey(t, st, sourceID, "img-text"))
			require.NoError(t, err)
			assert.Equal(t, "Long original photo text", imgTextBody)
			if !archiveShape.v029 {
				locBody, err := st.GetMessageBodyText(ctx, messageIDByKey(t, st, sourceID, "loc-nourl"))
				require.NoError(t, err)
				assert.Contains(t, locBody, "9999 Long Harbor Boulevard")
				tplBody, err := st.GetMessageBodyText(ctx, messageIDByKey(t, st, sourceID, "tpl-opt"))
				require.NoError(t, err)
				assert.Contains(t, tplBody, "Parcel arriving")
				assert.Contains(t, tplBody, "Old Carrier Footer")
				assert.Contains(t, tplBody, "Track now")
			}

			// Step 2: edited main fields update storage & FTS and save body_parts.
			_, err = imp.Import(ctx, editedDB, opts)
			require.NoError(t, err)
			assertEditedState(t, st, engine, sourceID)

			// Replay of editedDB is a no-op.
			replay, err := imp.Import(ctx, editedDB, opts)
			require.NoError(t, err)
			assert.Zero(t, replay.MessagesUpdated)
		})
	}
}

func TestImportAndroidAliasTextDoesNotHideTemplateAndOnlyFillsEmpty(t *testing.T) {
	ctx := t.Context()

	primaryOnlyDDL := `
		CREATE TABLE message_template (
			message_row_id INTEGER PRIMARY KEY,
			content_text_data TEXT, footer_text_data TEXT
		);
		CREATE TABLE message_template_button (
			_id INTEGER PRIMARY KEY, message_row_id INTEGER, text_data TEXT
		);
		INSERT INTO message VALUES
			(1, 10, 0, 'tpl-alias', 1, 1700000001000, 27, NULL, 0, 0),
			(2, 10, 0, 'empty-both', 1, 1700000002000, 1, NULL, 0, 0),
			(3, 10, 0, 'archived-text', 1, 1700000003000, 1, NULL, 0, 0);
		INSERT INTO message_template VALUES (1, 'Parcel arriving', 'Carrier Footer');
		INSERT INTO message_template_button VALUES (10, 1, 'Track now');
		INSERT INTO message_media VALUES
			(2, 'image/jpeg', 1000, 'empty.jpg', 400, 300, NULL, NULL, NULL, NULL),
			(3, 'image/jpeg', 1000, 'arch.jpg', 400, 300, NULL, 'Saved archive caption', NULL, NULL);
	`
	primaryWithAliasDDL := `
		CREATE TABLE jid_map (lid_row_id INTEGER PRIMARY KEY, jid_row_id INTEGER);
		CREATE TABLE message_template (
			message_row_id INTEGER PRIMARY KEY,
			content_text_data TEXT, footer_text_data TEXT
		);
		CREATE TABLE message_template_button (
			_id INTEGER PRIMARY KEY, message_row_id INTEGER, text_data TEXT
		);
		INSERT INTO jid VALUES (2, '999999999', 'lid', '999999999@lid');
		INSERT INTO jid_map VALUES (2, 1);
		INSERT INTO chat VALUES (20, 2, 0, NULL, 0, 1699999999000);
		INSERT INTO message VALUES
			(1, 10, 0, 'tpl-alias', 1, 1700000001000, 27, NULL, 0, 0),
			(11, 20, 0, 'tpl-alias', 2, 1700000001000, 27, 'Alias fallback', 0, 0),
			(2, 10, 0, 'empty-both', 1, 1700000002000, 1, NULL, 0, 0),
			(12, 20, 0, 'empty-both', 2, 1700000002000, 1, 'Alias fills empty', 0, 0),
			(3, 10, 0, 'archived-text', 1, 1700000003000, 1, NULL, 0, 0),
			(13, 20, 0, 'archived-text', 2, 1700000003000, 1, 'Alias should not replace', 0, 0);
		INSERT INTO message_template VALUES (1, 'Parcel arriving', 'Carrier Footer');
		INSERT INTO message_template_button VALUES (10, 1, 'Track now');
		INSERT INTO message_media VALUES
			(2, 'image/jpeg', 1000, 'empty.jpg', 400, 300, NULL, NULL, NULL, NULL),
			(3, 'image/jpeg', 1000, 'arch.jpg', 400, 300, NULL, NULL, NULL, NULL);
	`

	assertBodies := func(t *testing.T, st *store.Store, engine query.Engine, sourceID int64, wantArchived string) {
		t.Helper()
		tplBody, err := st.GetMessageBodyText(ctx, messageIDByKey(t, st, sourceID, "tpl-alias"))
		require.NoError(t, err)
		assert.Equal(t, "Parcel arriving\nCarrier Footer\nTrack now", tplBody)

		emptyBody, err := st.GetMessageBodyText(ctx, messageIDByKey(t, st, sourceID, "empty-both"))
		require.NoError(t, err)
		assert.Equal(t, "Alias fills empty", emptyBody)

		archBody, err := st.GetMessageBodyText(ctx, messageIDByKey(t, st, sourceID, "archived-text"))
		require.NoError(t, err)
		assert.Equal(t, wantArchived, archBody)

		for _, term := range []string{"Footer", "Track", "fills"} {
			hits, err := engine.Search(ctx, &search.Query{TextTerms: []string{term}}, 10, 0)
			require.NoError(t, err)
			assert.Len(t, hits, 1, "expected search hit for %q", term)
		}
		hits, err := engine.Search(ctx, &search.Query{TextTerms: []string{"fallback"}}, 10, 0)
		require.NoError(t, err)
		assert.Empty(t, hits)
	}

	for _, archiveShape := range []struct {
		name string
		v029 bool
	}{
		{name: "v0.29.0", v029: true},
		{name: "main", v029: false},
	} {
		t.Run(archiveShape.name+"/primary-only then primary-with-alias", func(t *testing.T) {
			primaryOnlyDB := createAndroidBaseDB(t, primaryOnlyDDL)
			primaryWithAliasDB := createAndroidBaseDB(t, primaryWithAliasDDL)

			st := testutil.NewTestStore(t)
			imp := NewImporter(st, nil)
			opts := DefaultOptions()
			opts.Phone = "+15555550100"
			engine := query.NewEngine(st.DB(), st.IsPostgreSQL())

			first, err := imp.Import(ctx, primaryOnlyDB, opts)
			require.NoError(t, err)
			downgradeArchiveToLegacy(t, st, first.SourceID, archiveShape.v029)
			if archiveShape.v029 {
				// v0.29.0 did not import message_template.
				tplID := messageIDByKey(t, st, first.SourceID, "tpl-alias")
				require.NoError(t, st.UpsertMessageBodyContext(ctx, tplID, sql.NullString{}, sql.NullString{}))
				require.NoError(t, st.IndexStoredMessageContext(ctx, tplID))
			}

			_, err = imp.Import(ctx, primaryWithAliasDB, opts)
			require.NoError(t, err)
			assertBodies(t, st, engine, first.SourceID, "Saved archive caption")

			replay, err := imp.Import(ctx, primaryWithAliasDB, opts)
			require.NoError(t, err)
			assert.Zero(t, replay.MessagesUpdated)
		})

		t.Run(archiveShape.name+"/primary-with-alias then primary-only", func(t *testing.T) {
			primaryOnlyDB := createAndroidBaseDB(t, primaryOnlyDDL)
			primaryWithAliasDB := createAndroidBaseDB(t, primaryWithAliasDDL)

			st := testutil.NewTestStore(t)
			imp := NewImporter(st, nil)
			opts := DefaultOptions()
			opts.Phone = "+15555550100"
			engine := query.NewEngine(st.DB(), st.IsPostgreSQL())

			first, err := imp.Import(ctx, primaryWithAliasDB, opts)
			require.NoError(t, err)
			downgradeArchiveToLegacy(t, st, first.SourceID, archiveShape.v029)
			if archiveShape.v029 {
				// In v0.29.0, the alias row's text_data overwrote the template body and raw JSON.
				tplID := messageIDByKey(t, st, first.SourceID, "tpl-alias")
				storedTpl, err := st.StoredMessagesContext(ctx, first.SourceID, "whatsapp_json", []string{"tpl-alias"})
				require.NoError(t, err)
				var rawTpl waMessage
				require.NoError(t, json.Unmarshal(storedTpl["tpl-alias"].Raw, &rawTpl))
				rawTpl.TextData = sql.NullString{String: "Alias fallback", Valid: true}
				rawTpl.BodyParts = nil
				rawBytes, err := marshalWhatsAppRaw(rawTpl)
				require.NoError(t, err)
				require.NoError(t, st.UpsertMessageRawWithFormatContext(ctx, tplID, rawBytes, "whatsapp_json"))
				require.NoError(t, st.UpsertMessageBodyContext(ctx, tplID, sql.NullString{String: "Alias fallback", Valid: true}, sql.NullString{}))
				require.NoError(t, st.IndexStoredMessageContext(ctx, tplID))
			}

			// Re-importing primaryWithAliasDB restores/keeps template footer & buttons.
			_, err = imp.Import(ctx, primaryWithAliasDB, opts)
			require.NoError(t, err)
			assertBodies(t, st, engine, first.SourceID, "Alias should not replace")

			// Importing primaryOnlyDB updates archived-text to its non-empty primary caption,
			// keeps empty-both's alias-filled text, and keeps tpl-alias's template intact.
			_, err = imp.Import(ctx, primaryOnlyDB, opts)
			require.NoError(t, err)
			assertBodies(t, st, engine, first.SourceID, "Saved archive caption")

			replay, err := imp.Import(ctx, primaryOnlyDB, opts)
			require.NoError(t, err)
			assert.Zero(t, replay.MessagesUpdated)
		})
	}
}

func TestImportAndroidSharedTextWithAliasCaptionPreserved(t *testing.T) {
	ctx := t.Context()

	phoneOnlyDDL := `
		INSERT INTO message VALUES
			(1, 10, 0, 'shared-txt-cap', 1, 1700000001000, 1, 'Base text', 0, 0);
		INSERT INTO message_media VALUES
			(1, 'image/jpeg', 1024, 'Media/WhatsApp Images/first.jpg', 800, 600, NULL, NULL, NULL, NULL);
	`
	phoneAndAliasDDL := func(lidSortTS int64) string {
		return fmt.Sprintf(`
			CREATE TABLE jid_map (lid_row_id INTEGER PRIMARY KEY, jid_row_id INTEGER);
			INSERT INTO jid VALUES (2, '999999999', 'lid', '999999999@lid');
			INSERT INTO jid_map VALUES (2, 1);
			INSERT INTO chat VALUES (20, 2, 0, NULL, 0, %d);
			INSERT INTO message VALUES
				(1, 10, 0, 'shared-txt-cap', 1, 1700000001000, 1, 'Base text', 0, 0),
				(2, 20, 0, 'shared-txt-cap', 2, 1700000001000, 1, 'Base text', 0, 0);
			INSERT INTO message_media VALUES
				(1, 'image/jpeg', 1024, 'Media/WhatsApp Images/first.jpg', 800, 600, NULL, NULL, NULL, NULL),
				(2, 'image/jpeg', 1024, 'Media/WhatsApp Images/second.jpg', 800, 600, NULL, 'Extra caption', NULL, NULL);
		`, lidSortTS)
	}

	assertCombined := func(t *testing.T, st *store.Store, engine query.Engine, sourceID int64) {
		t.Helper()
		body, err := st.GetMessageBodyText(ctx, messageIDByKey(t, st, sourceID, "shared-txt-cap"))
		require.NoError(t, err)
		assert.Equal(t, "Base text\n\nExtra caption", body)
		for _, term := range []string{"Base", "Extra"} {
			hits, err := engine.Search(ctx, &search.Query{TextTerms: []string{term}}, 10, 0)
			require.NoError(t, err)
			assert.Len(t, hits, 1, "expected search hit for %q", term)
		}
	}

	for _, archiveShape := range []struct {
		name string
		v029 bool
	}{
		{name: "v0.29.0", v029: true},
		{name: "main", v029: false},
	} {
		t.Run(archiveShape.name+"/phone-and-alias then phone-only", func(t *testing.T) {
			phoneOnlyDB := createAndroidBaseDB(t, phoneOnlyDDL)
			bothDB := createAndroidBaseDB(t, phoneAndAliasDDL(1699999999000))

			st := testutil.NewTestStore(t)
			imp := NewImporter(st, nil)
			opts := DefaultOptions()
			opts.Phone = "+15555550100"
			engine := query.NewEngine(st.DB(), st.IsPostgreSQL())

			first, err := imp.Import(ctx, bothDB, opts)
			require.NoError(t, err)
			assert.Equal(t, int64(1), first.MessagesAdded)
			assert.Zero(t, first.MessagesUpdated)
			downgradeArchiveToLegacy(t, st, first.SourceID, archiveShape.v029)

			// Re-importing the database with both copies keeps the saved caption
			// and records body_parts.
			_, err = imp.Import(ctx, bothDB, opts)
			require.NoError(t, err)
			assertCombined(t, st, engine, first.SourceID)

			// Subsequent phone-only import keeps the alias-sourced caption intact.
			_, err = imp.Import(ctx, phoneOnlyDB, opts)
			require.NoError(t, err)
			assertCombined(t, st, engine, first.SourceID)

			replay, err := imp.Import(ctx, bothDB, opts)
			require.NoError(t, err)
			assert.Zero(t, replay.MessagesUpdated)
		})

		t.Run(archiveShape.name+"/phone-only then phone-and-alias", func(t *testing.T) {
			phoneOnlyDB := createAndroidBaseDB(t, phoneOnlyDDL)
			bothDB := createAndroidBaseDB(t, phoneAndAliasDDL(1700000099000)) // @lid chat newer than phone chat

			st := testutil.NewTestStore(t)
			imp := NewImporter(st, nil)
			opts := DefaultOptions()
			opts.Phone = "+15555550100"
			engine := query.NewEngine(st.DB(), st.IsPostgreSQL())

			first, err := imp.Import(ctx, phoneOnlyDB, opts)
			require.NoError(t, err)
			downgradeArchiveToLegacy(t, st, first.SourceID, archiveShape.v029)

			// Importing both copies folds the alias caption onto the shared text_data
			// even when the @lid chat has a higher sort_timestamp than the phone chat.
			_, err = imp.Import(ctx, bothDB, opts)
			require.NoError(t, err)
			assertCombined(t, st, engine, first.SourceID)

			replay, err := imp.Import(ctx, bothDB, opts)
			require.NoError(t, err)
			assert.Zero(t, replay.MessagesUpdated)
		})
	}
}

func TestImportAndroidV029EmptyLidAliasUpgradesWhenPhoneMappingAppears(t *testing.T) {
	ctx := t.Context()

	// Pre-mapping backup: phone chat 10 and unmapped @lid chat 20 are separate
	// conversations; chat 20 holds empty messages before captions/mapping arrive.
	unmappedEmptyDDL := `
		INSERT INTO jid VALUES (2, '999999999', 'lid', '999999999@lid');
		INSERT INTO chat VALUES (20, 2, 0, NULL, 0, 1700000050000);
		INSERT INTO message VALUES
			(1, 10, 0, 'phone-seed', 1, 1700000000000, 0, 'Existing direct chat seed', 0, 0),
			(2, 20, 0, 'empty-lid-alias-cap', 2, 1700000001000, 1, NULL, 0, 0),
			(3, 20, 0, 'empty-lid-phone-cap', 2, 1700000002000, 1, NULL, 0, 0);
	`
	// Later backup adds jid_map and has both phone and @lid copies of each message,
	// with one caption on the @lid copy and one caption on the phone copy.
	mappedBothDDL := `
		CREATE TABLE jid_map (lid_row_id INTEGER PRIMARY KEY, jid_row_id INTEGER);
		INSERT INTO jid VALUES (2, '999999999', 'lid', '999999999@lid');
		INSERT INTO jid_map VALUES (2, 1);
		INSERT INTO chat VALUES (20, 2, 0, NULL, 0, 1700000050000);
		INSERT INTO message VALUES
			(1, 10, 0, 'phone-seed', 1, 1700000000000, 0, 'Existing direct chat seed', 0, 0),
			(10, 10, 0, 'empty-lid-alias-cap', 1, 1700000001000, 1, NULL, 0, 0),
			(20, 20, 0, 'empty-lid-alias-cap', 2, 1700000001000, 1, NULL, 0, 0),
			(11, 10, 0, 'empty-lid-phone-cap', 1, 1700000002000, 1, NULL, 0, 0),
			(21, 20, 0, 'empty-lid-phone-cap', 2, 1700000002000, 1, NULL, 0, 0);
		INSERT INTO message_media VALUES
			(20, 'image/jpeg', 1024, 'Media/WhatsApp Images/alias.jpg', 800, 600, NULL, 'Alias restored caption', NULL, NULL),
			(11, 'image/jpeg', 1024, 'Media/WhatsApp Images/phone.jpg', 800, 600, NULL, 'Phone restored caption', NULL, NULL);
	`

	assertUpgraded := func(t *testing.T, st *store.Store, engine query.Engine, sourceID int64) {
		t.Helper()
		phoneConvID, ok, err := st.LookupConversationIDContext(ctx, sourceID, "15555550101@s.whatsapp.net")
		require.NoError(t, err)
		require.True(t, ok)

		stored, err := st.StoredMessagesContext(ctx, sourceID, "whatsapp_json", []string{"empty-lid-alias-cap", "empty-lid-phone-cap"})
		require.NoError(t, err)
		require.Contains(t, stored, "empty-lid-alias-cap")
		require.Contains(t, stored, "empty-lid-phone-cap")
		assert.Equal(t, phoneConvID, stored["empty-lid-alias-cap"].ConversationID)
		assert.Equal(t, phoneConvID, stored["empty-lid-phone-cap"].ConversationID)

		aliasBody, err := st.GetMessageBodyText(ctx, stored["empty-lid-alias-cap"].ID)
		require.NoError(t, err)
		assert.Equal(t, "Alias restored caption", aliasBody)

		phoneBody, err := st.GetMessageBodyText(ctx, stored["empty-lid-phone-cap"].ID)
		require.NoError(t, err)
		assert.Equal(t, "Phone restored caption", phoneBody)

		for _, term := range []string{"Alias", "Phone"} {
			hits, err := engine.Search(ctx, &search.Query{TextTerms: []string{term}}, 10, 0)
			require.NoError(t, err)
			assert.Len(t, hits, 1, "expected search hit for %q", term)
		}
	}

	for _, archiveShape := range []struct {
		name string
		v029 bool
	}{
		{name: "v0.29.0", v029: true},
		{name: "main", v029: false},
	} {
		t.Run(archiveShape.name+"/empty-lid then mapped-both", func(t *testing.T) {
			unmappedDB := createAndroidBaseDB(t, unmappedEmptyDDL)
			mappedDB := createAndroidBaseDB(t, mappedBothDDL)

			st := testutil.NewTestStore(t)
			imp := NewImporter(st, nil)
			opts := DefaultOptions()
			opts.Phone = "+15555550100"
			engine := query.NewEngine(st.DB(), st.IsPostgreSQL())

			first, err := imp.Import(ctx, unmappedDB, opts)
			require.NoError(t, err)
			downgradeArchiveToLegacy(t, st, first.SourceID, archiveShape.v029)

			// Both previously empty @lid messages must upgrade onto the phone
			// conversation with their restored captions rather than being skipped
			// (phone-seed also records body_parts after legacy downgrade).
			second, err := imp.Import(ctx, mappedDB, opts)
			require.NoError(t, err)
			assert.Equal(t, int64(3), second.MessagesUpdated)
			assertUpgraded(t, st, engine, first.SourceID)

			replay, err := imp.Import(ctx, mappedDB, opts)
			require.NoError(t, err)
			assert.Zero(t, replay.MessagesUpdated)
		})

		t.Run(archiveShape.name+"/mapped-both then empty-lid", func(t *testing.T) {
			unmappedDB := createAndroidBaseDB(t, unmappedEmptyDDL)
			mappedDB := createAndroidBaseDB(t, mappedBothDDL)

			st := testutil.NewTestStore(t)
			imp := NewImporter(st, nil)
			opts := DefaultOptions()
			opts.Phone = "+15555550100"
			engine := query.NewEngine(st.DB(), st.IsPostgreSQL())

			first, err := imp.Import(ctx, mappedDB, opts)
			require.NoError(t, err)
			downgradeArchiveToLegacy(t, st, first.SourceID, archiveShape.v029)

			// Re-importing an older unmapped empty backup preserves the captions.
			_, err = imp.Import(ctx, unmappedDB, opts)
			require.NoError(t, err)

			// Re-importing the mapped backup keeps everything on the phone
			// conversation with zero oscillation on replay.
			_, err = imp.Import(ctx, mappedDB, opts)
			require.NoError(t, err)
			assertUpgraded(t, st, engine, first.SourceID)

			replay, err := imp.Import(ctx, mappedDB, opts)
			require.NoError(t, err)
			assert.Zero(t, replay.MessagesUpdated)
		})
	}
}
