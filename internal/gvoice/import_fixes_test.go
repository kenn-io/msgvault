package gvoice

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

const (
	testOwnerGV   = "+15550100001"
	testOwnerCell = "+15550100002"
)

func makeGVoiceExport(t *testing.T, files map[string][]byte) string {
	t.Helper()
	root := t.TempDir()
	calls := filepath.Join(root, "Calls")
	require.NoError(t, os.MkdirAll(calls, 0o755))
	vcf := "BEGIN:VCARD\nVERSION:3.0\n" +
		"TEL;TYPE=CELL:" + testOwnerCell + "\n" +
		"item1.TEL:" + testOwnerGV + "\n" +
		"item1.X-ABLabel:Google Voice\nEND:VCARD\n"
	require.NoError(t, os.WriteFile(filepath.Join(root, "Phones.vcf"), []byte(vcf), 0o600))
	for name, content := range files {
		require.NoError(t, os.WriteFile(filepath.Join(calls, name), content, 0o600))
	}
	return root
}

func TestImportTruncatedNumberedAndSkippedFiles(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	textHTML := []byte(`<html><body><div class="hChatLog hfeed">
		<div class="message"><abbr class="dt" title="2026-01-02T10:00:00Z">Jan 2</abbr>:
		<cite class="sender vcard"><a class="tel" href="tel:+15550101111"><span class="fn">Geordi</span></a></cite>:
		<q>Warp core nominal</q></div></div></body></html>`)
	numberedHTML := []byte(`<html><body><div class="hChatLog hfeed">
		<div class="message"><abbr class="dt" title="2026-01-02T11:00:00Z">Jan 2</abbr>:
		<cite class="sender vcard"><a class="tel" href="tel:+15550102222"><span class="fn">Alex</span></a></cite>:
		<q>Duplicate filename message</q></div></div></body></html>`)
	unknownHTML := []byte(`<html><head><title>Unrelated</title></head><body><p>Nothing here</p></body></html>`)
	unreadableTextHTML := []byte(`<html><body><div class="hChatLog hfeed">
		<div class="message"><abbr class="dt" title="not-a-timestamp">bad</abbr>:
		<cite class="sender vcard"><a class="tel" href="tel:+15550102222"><span class="fn">Alex</span></a></cite>:
		<q>Unreadable time</q></div></div></body></html>`)

	voice := makeGVoiceExport(t, map[string][]byte{
		"Lieutenant Commander Geordi La Forge, Chief Engineer - Tex.html": textHTML,
		"Alex - Text - 2026-01-02T11_00_00Z (1).html":                     numberedHTML,
		"MysteryExport.html":                            unknownHTML,
		"MysteryUpper.HTML":                             unknownHTML,
		"Unreadable - Text - 2026-01-02T12_00_00Z.html": unreadableTextHTML,
	})

	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("google_voice", testOwnerGV)
	require.NoError(err)
	c, err := NewClient(voice)
	require.NoError(err)
	sum, err := c.Import(t.Context(), st, src.ID)
	require.NoError(err)

	assert.Equal(2, sum.MessagesImported)
	assert.Equal(3, sum.Skipped)
	assert.Equal([]string{
		"MysteryExport.html",
		"MysteryUpper.HTML",
		"Unreadable - Text - 2026-01-02T12_00_00Z.html",
	}, sum.SkippedFiles)
}

func TestImportMMSPhotosVCardsAndMissingMedia(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	pngBytes := []byte("\x89PNG\r\n\x1a\nfake-png-content")
	vcardBytes := []byte("BEGIN:VCARD\nVERSION:3.0\nFN:Dana Kim\nTEL:+15550109999\nEND:VCARD\n")
	mp4Bytes := []byte("\x00\x00\x00\x18ftypmp42synthetic-video")
	textHTML := []byte(`<html><body><div class="hChatLog hfeed">
		<div class="message"><abbr class="dt" title="2026-01-02T10:00:00Z">Jan 2</abbr>:
		<cite class="sender vcard"><a class="tel" href="tel:+15550101111"><span class="fn">Alex</span></a></cite>:
		<q>Plain text only</q></div>
		<div class="message"><abbr class="dt" title="2026-01-02T10:01:00Z">Jan 2</abbr>:
		<cite class="sender vcard"><a class="tel" href="tel:+15550101111"><span class="fn">Alex</span></a></cite>:
		<q>Here is the plan</q>
		<div><img src="plan.png" alt="plan"/></div></div>
		<div class="message"><abbr class="dt" title="2026-01-02T10:02:00Z">Jan 2</abbr>:
		<cite class="sender vcard"><a class="tel" href="tel:+15550101111"><span class="fn">Alex</span></a></cite>:
		<q>Contact attached</q>
		<div><a class="vcard" href="Alex - Text - 2026-01-02T10_00_00Z-3-1">Contact card attachment</a></div></div>
		<div class="message"><abbr class="dt" title="2026-01-02T10:03:00Z">Jan 2</abbr>:
		<cite class="sender vcard"><a class="tel" href="tel:+15550101111"><span class="fn">Alex</span></a></cite>:
		<q>Missing photo</q>
		<div><img src="missing.jpg" alt="missing"/></div></div>
		<div class="message"><abbr class="dt" title="2026-01-02T10:04:00Z">Jan 2</abbr>:
		<cite class="sender vcard"><a class="tel" href="tel:+15550101111"><span class="fn">Dr. A</span></a></cite>:
		<q>Dotted stem video</q>
		<div><a class="video" href="Dr. A - Text - 2026-01-02T10_00_00Z-5-1">MMS video</a></div></div>
		</div></body></html>`)

	voice := makeGVoiceExport(t, map[string][]byte{
		"Alex - Text - 2026-01-02T10_00_00Z.html": textHTML,
		"plan.png": pngBytes,
		"Alex - Text - 2026-01-02T10_00_00Z-3-1.vcf":  vcardBytes,
		"Dr. A - Text - 2026-01-02T10_00_00Z-5-1.mp4": mp4Bytes,
	})

	st := testutil.NewTestStore(t)
	attDir := t.TempDir()
	src, err := st.GetOrCreateSource("google_voice", testOwnerGV)
	require.NoError(err)
	c, err := NewClient(voice, WithAttachmentsDir(attDir))
	require.NoError(err)
	sum, err := c.Import(t.Context(), st, src.ID)
	require.NoError(err)
	assert.Equal(5, sum.MessagesImported)

	type attRow struct {
		snippet     string
		hasAtt      bool
		attCount    int
		filename    string
		mimeType    string
		mediaType   string
		storagePath string
		state       string
		skipReason  string
	}
	readRows := func() []attRow {
		t.Helper()
		rows, err := st.DB().QueryContext(t.Context(), `
			SELECT COALESCE(m.snippet, ''), m.has_attachments, m.attachment_count,
			       COALESCE(a.filename, ''), COALESCE(a.mime_type, ''),
			       COALESCE(a.media_type, ''), COALESCE(a.storage_path, ''),
			       COALESCE(a.attachment_state, ''), COALESCE(a.attachment_skip_reason, '')
			FROM messages m
			LEFT JOIN attachments a ON a.message_id = m.id
			ORDER BY m.sent_at`)
		require.NoError(err)
		defer func() { _ = rows.Close() }()

		var got []attRow
		for rows.Next() {
			var r attRow
			require.NoError(rows.Scan(&r.snippet, &r.hasAtt, &r.attCount, &r.filename, &r.mimeType, &r.mediaType, &r.storagePath, &r.state, &r.skipReason))
			got = append(got, r)
		}
		require.NoError(rows.Err())
		return got
	}

	got := readRows()
	require.Len(got, 5)

	assert.False(got[0].hasAtt)

	assert.True(got[1].hasAtt)
	assert.Equal(1, got[1].attCount)
	assert.Equal("plan.png", got[1].filename)
	assert.Equal("image/png", got[1].mimeType)
	assert.Equal("image", got[1].mediaType)
	assert.Equal(string(attachmentpolicy.StateStored), got[1].state)
	storedPNG, err := os.ReadFile(filepath.Join(attDir, filepath.FromSlash(got[1].storagePath)))
	require.NoError(err)
	assert.Equal(pngBytes, storedPNG)

	assert.True(got[2].hasAtt)
	assert.Equal("Alex - Text - 2026-01-02T10_00_00Z-3-1.vcf", got[2].filename)
	assert.Equal("text/vcard", got[2].mimeType)
	assert.Equal("contact", got[2].mediaType)
	assert.Equal(string(attachmentpolicy.StateStored), got[2].state)
	storedVCF, err := os.ReadFile(filepath.Join(attDir, filepath.FromSlash(got[2].storagePath)))
	require.NoError(err)
	assert.Equal(vcardBytes, storedVCF)

	assert.True(got[3].hasAtt)
	assert.Equal("missing.jpg", got[3].filename)
	assert.Equal(string(attachmentpolicy.StateFailed), got[3].state)
	assert.Equal(string(attachmentpolicy.SkipFetchFailure), got[3].skipReason)

	assert.True(got[4].hasAtt)
	assert.Equal("Dr. A - Text - 2026-01-02T10_00_00Z-5-1.mp4", got[4].filename)
	assert.Equal("video", got[4].mediaType)
	assert.Equal(string(attachmentpolicy.StateStored), got[4].state)

	// Re-importing without an attachments dir must preserve stored attachment counts.
	cNoAtt, err := NewClient(voice)
	require.NoError(err)
	_, err = cNoAtt.Import(t.Context(), st, src.ID)
	require.NoError(err)
	afterNoAtt := readRows()
	require.Len(afterNoAtt, 5)
	assert.Equal(1, afterNoAtt[1].attCount)
	assert.Equal(1, afterNoAtt[4].attCount)
}

func TestImportSimultaneousPhotoOnlyMMSDoNotOverwrite(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	photo1 := []byte("\x89PNG\r\n\x1a\nphoto-one")
	photo2 := []byte("\x89PNG\r\n\x1a\nphoto-two")
	makePhotoChat := func(img string) []byte {
		return []byte(`<html><body><div class="hChatLog hfeed">
			<div class="message"><abbr class="dt" title="2026-01-02T10:00:00Z">Jan 2</abbr>:
			<cite class="sender vcard"><a class="tel" href="tel:` + testOwnerGV + `"><span class="fn">Me</span></a></cite>:
			<q></q><div><img src="` + img + `" alt="photo"/></div></div></div></body></html>`)
	}
	voice := makeGVoiceExport(t, map[string][]byte{
		"+15550101111 - Text - 2026-01-02T10_00_00Z.html": makePhotoChat("one.png"),
		"+15550102222 - Text - 2026-01-02T10_00_00Z.html": makePhotoChat("two.png"),
		"one.png": photo1,
		"two.png": photo2,
	})

	st := testutil.NewTestStore(t)
	attDir := t.TempDir()
	src, err := st.GetOrCreateSource("google_voice", testOwnerGV)
	require.NoError(err)
	c, err := NewClient(voice, WithAttachmentsDir(attDir))
	require.NoError(err)
	sum, err := c.Import(t.Context(), st, src.ID)
	require.NoError(err)
	assert.Equal(2, sum.MessagesImported)

	var msgCount, attCount int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&msgCount))
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM attachments WHERE attachment_state = 'stored'`).Scan(&attCount))
	assert.Equal(2, msgCount, "simultaneous MMS messages to different chats must not collide")
	assert.Equal(2, attCount, "both MMS photos must be stored")
}

func TestImportPlainTextAndMMSWithSameSenderTimeBodyDoNotCollapse(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	photo := []byte("\x89PNG\r\n\x1a\nplain-and-mms")
	chatHTML := []byte(`<html><body><div class="hChatLog hfeed">
		<div class="message"><abbr class="dt" title="2026-01-02T10:00:00Z">Jan 2</abbr>:
		<cite class="sender vcard"><a class="tel" href="tel:+15550101111"><span class="fn">Alex</span></a></cite>:
		<q>See attached</q></div>
		<div class="message"><abbr class="dt" title="2026-01-02T10:00:00Z">Jan 2</abbr>:
		<cite class="sender vcard"><a class="tel" href="tel:+15550101111"><span class="fn">Alex</span></a></cite>:
		<q>See attached</q><div><img src="same-ts.png" alt="photo"/></div></div>
		</div></body></html>`)
	voice := makeGVoiceExport(t, map[string][]byte{
		"Alex - Text - 2026-01-02T10_00_00Z.html": chatHTML,
		"same-ts.png": photo,
	})

	st := testutil.NewTestStore(t)
	attDir := t.TempDir()
	src, err := st.GetOrCreateSource("google_voice", testOwnerGV)
	require.NoError(err)

	c1, err := NewClient(voice, WithAttachmentsDir(attDir))
	require.NoError(err)
	sum, err := c1.Import(t.Context(), st, src.ID)
	require.NoError(err)
	assert.Equal(2, sum.MessagesImported)

	var msgCount, attCount int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&msgCount))
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM attachments WHERE attachment_state = 'stored'`).Scan(&attCount))
	assert.Equal(2, msgCount, "plain text and MMS sharing sender/time/body must stay distinct on first import")
	assert.Equal(1, attCount)

	// Re-importing the same export must remain idempotent and keep both rows.
	c2, err := NewClient(voice, WithAttachmentsDir(attDir))
	require.NoError(err)
	_, err = c2.Import(t.Context(), st, src.ID)
	require.NoError(err)
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&msgCount))
	assert.Equal(2, msgCount)

	// Upgrade check 1: when an older archive stored only the shared legacy ID
	// (with has_attachments=true) for matching SMS + MMS, the first upgrade
	// import must keep both rows instead of letting MMS steal the SMS row.
	stUpgrade := testutil.NewTestStore(t)
	attUp := t.TempDir()
	srcUp, err := stUpgrade.GetOrCreateSource("google_voice", testOwnerGV)
	require.NoError(err)
	convUp, err := stUpgrade.EnsureConversationWithTypeContext(t.Context(), srcUp.ID, computeThreadID(fileTypeText, "+15550101111", nil), "direct_chat", "")
	require.NoError(err)
	ts := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	sharedLegacyID := legacyTextMessageID("+15550101111", textMessage{Timestamp: ts, Body: "See attached", idBody: "See attached"})
	oldRowID, err := stUpgrade.UpsertMessageContext(t.Context(), &store.Message{
		SourceID:        srcUp.ID,
		SourceMessageID: sharedLegacyID,
		ConversationID:  convUp,
		MessageType:     "google_voice_text",
		HasAttachments:  true,
		SizeEstimate:    int64(len("See attached")),
	})
	require.NoError(err)
	require.NoError(stUpgrade.UpsertMessageBodyContext(t.Context(), oldRowID, nullStr("See attached"), nullStr("")))
	require.NoError(stUpgrade.UpsertMessageRawWithFormatContext(t.Context(), oldRowID, chatHTML, "gvoice_html"))
	legacyMMSLabel, err := stUpgrade.EnsureLabel(t.Context(), srcUp.ID, "mms", "mms", "user")
	require.NoError(err)
	require.NoError(stUpgrade.LinkMessageLabel(t.Context(), oldRowID, legacyMMSLabel))

	cUp, err := NewClient(voice, WithAttachmentsDir(attUp))
	require.NoError(err)
	_, err = cUp.Import(t.Context(), stUpgrade, srcUp.ID)
	require.NoError(err)
	var upCount, mmsLabelCount int
	require.NoError(stUpgrade.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&upCount))
	require.NoError(stUpgrade.DB().QueryRowContext(t.Context(), `
		SELECT COUNT(*) FROM message_labels ml
		JOIN labels l ON l.id = ml.label_id
		WHERE l.name = 'mms'`).Scan(&mmsLabelCount))
	assert.Equal(2, upCount, "upgrade import must separate matching SMS and MMS on the first run")
	assert.Equal(1, mmsLabelCount, "plain SMS row must drop stale legacy mms label after upgrade")

	// Upgrade check 2: a vCard-only message archived by an older importer with
	// has_attachments=false must rekey in place instead of duplicating.
	vcardBytes := []byte("BEGIN:VCARD\nVERSION:3.0\nFN:Dana Kim\nTEL:+15550109999\nEND:VCARD\n")
	vcardHTML := []byte(`<html><body><div class="hChatLog hfeed">
		<div class="message"><abbr class="dt" title="2026-01-02T10:02:00Z">Jan 2</abbr>:
		<cite class="sender vcard"><a class="tel" href="tel:+15550101111"><span class="fn">Alex</span></a></cite>:
		<q>Contact card</q>
		<div><a class="vcard" href="Alex - Text - 2026-01-02T10_02_00Z-1-1">Contact card</a></div></div>
		</div></body></html>`)
	vcardVoice := makeGVoiceExport(t, map[string][]byte{
		"Alex - Text - 2026-01-02T10_02_00Z.html":    vcardHTML,
		"Alex - Text - 2026-01-02T10_02_00Z-1-1.vcf": vcardBytes,
	})
	stVCard := testutil.NewTestStore(t)
	attVCard := t.TempDir()
	srcVC, err := stVCard.GetOrCreateSource("google_voice", testOwnerGV)
	require.NoError(err)
	convVC, err := stVCard.EnsureConversationWithTypeContext(t.Context(), srcVC.ID, computeThreadID(fileTypeText, "+15550101111", nil), "direct_chat", "")
	require.NoError(err)
	vcTS := time.Date(2026, 1, 2, 10, 2, 0, 0, time.UTC)
	vcLegacyID := legacyTextMessageID("+15550101111", textMessage{Timestamp: vcTS, Body: "Contact card", idBody: "Contact card"})
	vcOldID, err := stVCard.UpsertMessageContext(t.Context(), &store.Message{
		SourceID:        srcVC.ID,
		SourceMessageID: vcLegacyID,
		ConversationID:  convVC,
		MessageType:     "google_voice_text",
		HasAttachments:  false,
		SizeEstimate:    int64(len("Contact card")),
	})
	require.NoError(err)
	require.NoError(stVCard.UpsertMessageBodyContext(t.Context(), vcOldID, nullStr("Contact card"), nullStr("")))
	require.NoError(stVCard.UpsertMessageRawWithFormatContext(t.Context(), vcOldID, vcardHTML, "gvoice_html"))

	cVC, err := NewClient(vcardVoice, WithAttachmentsDir(attVCard))
	require.NoError(err)
	_, err = cVC.Import(t.Context(), stVCard, srcVC.ID)
	require.NoError(err)
	var vcCount int
	var vcID int64
	var vcHasAtt bool
	require.NoError(stVCard.DB().QueryRowContext(t.Context(), `SELECT COUNT(*), MIN(id) FROM messages`).Scan(&vcCount, &vcID))
	require.NoError(stVCard.DB().QueryRowContext(t.Context(), stVCard.Rebind(`SELECT has_attachments FROM messages WHERE id = ?`), vcID).Scan(&vcHasAtt))
	assert.Equal(1, vcCount, "legacy vCard-only message must rekey in place instead of duplicating")
	assert.Equal(vcOldID, vcID)
	assert.True(vcHasAtt)
}

func TestImportHyphenatedContactNamePreservedInNameOnlyAndTruncatedFiles(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	alexHomeReply := []byte(`<html><body><div class="hChatLog hfeed">
		<div class="message"><abbr class="dt" title="2026-01-02T09:00:00Z">Jan 2</abbr>:
		<cite class="sender vcard"><a class="tel" href="tel:+15550107001"><span class="fn">Alex</span></a></cite>:
		<q>Home reply</q></div></div></body></html>`)
	alexWorkReply := []byte(`<html><body><div class="hChatLog hfeed">
		<div class="message"><abbr class="dt" title="2026-01-02T09:05:00Z">Jan 2</abbr>:
		<cite class="sender vcard"><a class="tel" href="tel:+15550107002"><span class="fn">Alex - Work</span></a></cite>:
		<q>Work reply</q></div></div></body></html>`)
	outgoingToWork := []byte(`<html><body><div class="hChatLog hfeed">
		<div class="message"><abbr class="dt" title="2026-01-02T10:00:00Z">Jan 2</abbr>:
		<cite class="sender vcard"><a class="tel" href="tel:` + testOwnerGV + `"><span class="fn">Me</span></a></cite>:
		<q>Work ping</q></div></div></body></html>`)

	voice := makeGVoiceExport(t, map[string][]byte{
		"Alex - Text - 2026-01-02T09_00_00Z.html":        alexHomeReply,
		"Alex - Work - Text - 2026-01-02T09_05_00Z.html": alexWorkReply,
		"Alex - Work - 2026-01-02T10_00_00Z.html":        outgoingToWork,
	})

	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("google_voice", testOwnerGV)
	require.NoError(err)
	c, err := NewClient(voice)
	require.NoError(err)
	_, err = c.Import(t.Context(), st, src.ID)
	require.NoError(err)

	var pingConv, workConv, homeConv int64
	var toPhone string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT conversation_id FROM messages WHERE snippet = ?`), "Work ping").Scan(&pingConv))
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT conversation_id FROM messages WHERE snippet = ?`), "Work reply").Scan(&workConv))
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT conversation_id FROM messages WHERE snippet = ?`), "Home reply").Scan(&homeConv))
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT p.phone_number FROM message_recipients mr
		JOIN participants p ON p.id = mr.participant_id
		JOIN messages m ON m.id = mr.message_id
		WHERE m.snippet = ? AND mr.recipient_type = 'to'`), "Work ping").Scan(&toPhone))
	assert.Equal(workConv, pingConv, `"Alex - Work" must join Alex - Work's thread, not Alex's`)
	assert.NotEqual(homeConv, pingConv)
	assert.Equal("+15550107002", toPhone)
}

func TestImportFirstReplyDoesNotDuplicateOutgoingMMS(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	photo := []byte("\x89PNG\r\n\x1a\nphoto-out")
	initialHTML := []byte(`<html><body><div class="hChatLog hfeed">
		<div class="message"><abbr class="dt" title="2026-01-02T10:00:00Z">Jan 2</abbr>:
		<cite class="sender vcard"><a class="tel" href="tel:` + testOwnerGV + `"><span class="fn">Me</span></a></cite>:
		<q></q><div><img src="photo.png" alt="photo"/></div></div></div></body></html>`)
	withReplyHTML := []byte(`<html><body><div class="hChatLog hfeed">
		<div class="message"><abbr class="dt" title="2026-01-02T10:00:00Z">Jan 2</abbr>:
		<cite class="sender vcard"><a class="tel" href="tel:` + testOwnerGV + `"><span class="fn">Me</span></a></cite>:
		<q></q><div><img src="photo.png" alt="photo"/></div></div>
		<div class="message"><abbr class="dt" title="2026-01-02T10:01:00Z">Jan 2</abbr>:
		<cite class="sender vcard"><a class="tel" href="tel:+15550101111"><span class="fn">Alex</span></a></cite>:
		<q>Got it!</q></div></div></body></html>`)

	voice := makeGVoiceExport(t, map[string][]byte{
		"Alex - Text - 2026-01-02T10_00_00Z.html": initialHTML,
		"photo.png": photo,
	})
	st := testutil.NewTestStore(t)
	attDir := t.TempDir()
	src, err := st.GetOrCreateSource("google_voice", testOwnerGV)
	require.NoError(err)

	c1, err := NewClient(voice, WithAttachmentsDir(attDir))
	require.NoError(err)
	_, err = c1.Import(t.Context(), st, src.ID)
	require.NoError(err)

	require.NoError(os.WriteFile(filepath.Join(voice, "Calls", "Alex - Text - 2026-01-02T10_00_00Z.html"), withReplyHTML, 0o600))
	c2, err := NewClient(voice, WithAttachmentsDir(attDir))
	require.NoError(err)
	_, err = c2.Import(t.Context(), st, src.ID)
	require.NoError(err)

	var msgCount, convCount, attCount int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*), COUNT(DISTINCT conversation_id) FROM messages`).Scan(&msgCount, &convCount))
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM attachments`).Scan(&attCount))
	assert.Equal(2, msgCount, "first reply must not duplicate the prior outgoing MMS")
	assert.Equal(1, convCount, "both messages must belong to one conversation")
	assert.Equal(1, attCount, "photo attachment must not be duplicated")
}

func TestImportDistinctCallsAtSameTimestampAndNameOnlyTextFile(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	placedHTML := []byte(`<?xml version="1.0" ?>
<html xmlns="http://www.w3.org/1999/xhtml"><head><title>Placed call to Sam</title></head>
<body><div class="haudio">
<div class="contributor vcard"><a class="tel" href="tel:+15550109001"><span class="fn">Sam</span></a></div>
<abbr class="published" title="2026-01-02T14:00:00.000Z">Jan 2</abbr>
<abbr class="duration" title="PT0S">(00:00:00)</abbr>
</div></body></html>`)
	missedHTML := []byte(`<?xml version="1.0" ?>
<html xmlns="http://www.w3.org/1999/xhtml"><head><title>Missed call from Sam</title></head>
<body><div class="haudio">
<div class="contributor vcard"><a class="tel" href="tel:+15550109001"><span class="fn">Sam</span></a></div>
<abbr class="published" title="2026-01-02T14:00:00.000Z">Jan 2</abbr>
<abbr class="duration" title="PT0S">(00:00:00)</abbr>
</div></body></html>`)
	nameOnlyTextHTML := []byte(`<html><body><div class="hChatLog hfeed">
		<div class="message"><abbr class="dt" title="2026-01-02T14:05:00Z">Jan 2</abbr>:
		<cite class="sender vcard"><a class="tel" href="tel:+15550109002"><span class="fn">Alex</span></a></cite>:
		<q>Text without type keyword in filename</q></div></div></body></html>`)

	voice := makeGVoiceExport(t, map[string][]byte{
		"Sam - Placed - 2026-01-02T14_00_00Z.html": placedHTML,
		"Sam - Missed - 2026-01-02T14_00_00Z.html": missedHTML,
		"Alex - 2026-01-02T14_05_00Z.html":         nameOnlyTextHTML,
	})
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("google_voice", testOwnerGV)
	require.NoError(err)

	c, err := NewClient(voice)
	require.NoError(err)
	sum, err := c.Import(t.Context(), st, src.ID)
	require.NoError(err)
	assert.Equal(3, sum.MessagesImported)
	assert.Empty(sum.SkippedFiles)

	var count int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&count))
	assert.Equal(3, count, "distinct placed and missed calls at same timestamp and name-only text file must all be stored")

	// Upgrade check: a .000Z voicemail archived earlier under a zero-timestamp ID
	// must rekey in place instead of duplicating the message or audio record.
	vmAudio := []byte("legacy zero-ts voicemail audio")
	vmHTML := []byte(`<?xml version="1.0" ?>
<html xmlns="http://www.w3.org/1999/xhtml"><head><title>Voicemail from Dana</title></head>
<body><div class="haudio">
<div class="contributor vcard"><a class="tel" href="tel:+15550109003"><span class="fn">Dana</span></a></div>
<abbr class="published" title="2026-01-02T15:00:00.000Z">Jan 2</abbr>
<abbr class="duration" title="PT10S">(00:00:10)</abbr>
<audio src="dana-vm.mp3"></audio>
</div></body></html>`)
	vmVoice := makeGVoiceExport(t, map[string][]byte{
		"Dana - Voicemail - 2026-01-02T15_00_00Z.html": vmHTML,
		"dana-vm.mp3": vmAudio,
	})
	stUpgrade := testutil.NewTestStore(t)
	attDir := t.TempDir()
	srcUp, err := stUpgrade.GetOrCreateSource("google_voice", testOwnerGV)
	require.NoError(err)
	convID, err := stUpgrade.EnsureConversationWithTypeContext(t.Context(), srcUp.ID, computeThreadID(fileTypeVoicemail, "+15550109003", nil), "direct_chat", "")
	require.NoError(err)
	zeroID := computeMessageID("voicemail", "+15550109003", (time.Time{}).Format(time.RFC3339Nano))
	legacyID, err := stUpgrade.UpsertMessageContext(t.Context(), &store.Message{
		SourceID:        srcUp.ID,
		SourceMessageID: zeroID,
		ConversationID:  convID,
		MessageType:     "google_voice_voicemail",
	})
	require.NoError(err)
	require.NoError(stUpgrade.UpsertMessageRawWithFormatContext(t.Context(), legacyID, vmHTML, "gvoice_html"))

	cUp, err := NewClient(vmVoice, WithAttachmentsDir(attDir))
	require.NoError(err)
	_, err = cUp.Import(t.Context(), stUpgrade, srcUp.ID)
	require.NoError(err)

	var upMsgs, upAtts int
	var upID int64
	require.NoError(stUpgrade.DB().QueryRowContext(t.Context(), `SELECT COUNT(*), MIN(id) FROM messages`).Scan(&upMsgs, &upID))
	require.NoError(stUpgrade.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM attachments`).Scan(&upAtts))
	assert.Equal(1, upMsgs, "legacy zero-timestamp .000Z voicemail must rekey in place")
	assert.Equal(legacyID, upID)
	assert.Equal(1, upAtts)
}

func TestImportOutgoingOnlyChatsLocalizedOwnerAndPeerResolution(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	outgoingHTML := func(ts, senderPhone, selfLabel, body string) []byte {
		return []byte(`<html><body><div class="hChatLog hfeed">
			<div class="message"><abbr class="dt" title="` + ts + `">Jan 2</abbr>:
			<cite class="sender vcard"><a class="tel" href="tel:` + senderPhone + `"><span class="fn">` + selfLabel + `</span></a></cite>:
			<q>` + body + `</q></div></div></body></html>`)
	}
	localizedTwoWay := []byte(`<html><body><div class="hChatLog hfeed">
		<div class="message"><abbr class="dt" title="2026-01-02T09:00:00Z">Jan 2</abbr>:
		<cite class="sender vcard"><a class="tel" href="tel:` + testOwnerGV + `"><span class="fn">Yo</span></a></cite>:
		<q>Hola Maria</q></div>
		<div class="message"><abbr class="dt" title="2026-01-02T09:01:00Z">Jan 2</abbr>:
		<cite class="sender vcard"><a class="tel" href="tel:+15550103333"><span class="fn">Maria</span></a></cite>:
		<q>Hola!</q></div></div></body></html>`)
	localizedCellTwoWay := []byte(`<html><body><div class="hChatLog hfeed">
		<div class="message"><abbr class="dt" title="2026-01-02T09:10:00Z">Jan 2</abbr>:
		<cite class="sender vcard"><a class="tel" href="tel:` + testOwnerCell + `"><span class="fn">Yo</span></a></cite>:
		<q>Desde mi celular</q></div>
		<div class="message"><abbr class="dt" title="2026-01-02T09:11:00Z">Jan 2</abbr>:
		<cite class="sender vcard"><a class="tel" href="tel:+15550103334"><span class="fn">Elena</span></a></cite>:
		<q>Recibido</q></div></div></body></html>`)
	emptyGroupOutgoing := []byte(`<html><body><div class="hChatLog hfeed">
		<div class="participants"></div>
		<div class="message"><abbr class="dt" title="2026-01-02T13:00:00Z">Jan 2</abbr>:
		<cite class="sender vcard"><a class="tel" href="tel:` + testOwnerGV + `"><span class="fn">Me</span></a></cite>:
		<q>Group without participants</q></div></div></body></html>`)
	taylorReply := []byte(`<html><body><div class="hChatLog hfeed">
		<div class="message"><abbr class="dt" title="2026-01-02T12:05:00Z">Jan 2</abbr>:
		<cite class="sender vcard"><a class="tel" href="tel:+15550104444"><span class="fn">Taylor</span></a></cite>:
		<q>On my way</q></div></div></body></html>`)

	voice := makeGVoiceExport(t, map[string][]byte{
		// Two unrelated unresolved outgoing-only chats.
		"Alex - Text - 2026-01-02T10_00_00Z.html":  outgoingHTML("2026-01-02T10:00:00Z", testOwnerGV, "Me", "Ready, Alex?"),
		"Robin - Text - 2026-01-02T10_05_00Z.html": outgoingHTML("2026-01-02T10:05:00Z", testOwnerGV, "Me", "Ready, Robin?"),
		// Outgoing-only chat whose filename is a phone number.
		"+15550105555 - Text - 2026-01-02T11_00_00Z.html": outgoingHTML("2026-01-02T11:00:00Z", testOwnerGV, "Me", "Ping by number"),
		// Outgoing-only chat whose filename matches a unique contact in another file.
		"Taylor - Text - 2026-01-02T12_00_00Z.html": outgoingHTML("2026-01-02T12:00:00Z", testOwnerGV, "Me", "See you soon, Taylor"),
		"Taylor - Text - 2026-01-02T12_05_00Z.html": taylorReply,
		// Localized owner label ("Yo") via Google Voice number and linked cell number.
		"Maria - Text - 2026-01-02T09_00_00Z.html": localizedTwoWay,
		"Elena - Text - 2026-01-02T09_10_00Z.html": localizedCellTwoWay,
		// Outgoing group chat with no parsed participants.
		"Group Conversation - 2026-01-02T13_00_00Z.html": emptyGroupOutgoing,
	})

	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("google_voice", testOwnerGV)
	require.NoError(err)
	c, err := NewClient(voice)
	require.NoError(err)
	sum, err := c.Import(t.Context(), st, src.ID)
	require.NoError(err)

	assert.Equal(10, sum.MessagesImported)
	assert.Equal(3, sum.SentWithoutRecipient)

	convFor := func(snippet string) (int64, bool, []string) {
		t.Helper()
		var msgID, convID int64
		var isFromMe bool
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
			SELECT id, conversation_id, is_from_me FROM messages WHERE snippet = ?`), snippet).Scan(&msgID, &convID, &isFromMe))
		rows, err := st.DB().QueryContext(t.Context(), st.Rebind(`
			SELECT p.phone_number FROM message_recipients mr
			JOIN participants p ON p.id = mr.participant_id
			WHERE mr.message_id = ? AND mr.recipient_type = 'to'`), msgID)
		require.NoError(err)
		defer func() { _ = rows.Close() }()
		var tos []string
		for rows.Next() {
			var phone string
			require.NoError(rows.Scan(&phone))
			tos = append(tos, phone)
		}
		require.NoError(rows.Err())
		return convID, isFromMe, tos
	}

	alexConv, alexFromMe, alexTo := convFor("Ready, Alex?")
	robinConv, robinFromMe, robinTo := convFor("Ready, Robin?")
	assert.True(alexFromMe)
	assert.True(robinFromMe)
	assert.NotEqual(alexConv, robinConv, "unrelated outgoing-only chats must not merge")
	assert.Empty(alexTo)
	assert.Empty(robinTo)

	_, numFromMe, numTo := convFor("Ping by number")
	assert.True(numFromMe)
	assert.Equal([]string{"+15550105555"}, numTo)

	taylorOutConv, taylorOutFromMe, taylorOutTo := convFor("See you soon, Taylor")
	taylorInConv, taylorInFromMe, _ := convFor("On my way")
	assert.True(taylorOutFromMe)
	assert.False(taylorInFromMe)
	assert.Equal(taylorOutConv, taylorInConv, "outgoing-only file should join the uniquely matched contact's thread")
	assert.Equal([]string{"+15550104444"}, taylorOutTo)

	mariaOutConv, mariaOutFromMe, mariaOutTo := convFor("Hola Maria")
	mariaInConv, mariaInFromMe, _ := convFor("Hola!")
	assert.True(mariaOutFromMe, "localized owner label must still be recognized via owner phone")
	assert.False(mariaInFromMe)
	assert.Equal(mariaOutConv, mariaInConv, "localized owner label must not split the conversation")
	assert.Equal([]string{"+15550103333"}, mariaOutTo)

	elenaOutConv, elenaOutFromMe, elenaOutTo := convFor("Desde mi celular")
	elenaInConv, elenaInFromMe, _ := convFor("Recibido")
	assert.True(elenaOutFromMe, "localized owner label must also recognize linked cell number")
	assert.False(elenaInFromMe)
	assert.Equal(elenaOutConv, elenaInConv)
	assert.Equal([]string{"+15550103334"}, elenaOutTo)

	_, groupFromMe, groupTo := convFor("Group without participants")
	assert.True(groupFromMe)
	assert.Empty(groupTo, "outgoing group with no participants must not address the owner")
}

func TestImportRecordedCallAndCallTypeClassification(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	recordedAudio := []byte("synthetic recorded call mp3 bytes")
	voicemailAudio := []byte("synthetic voicemail mp3 bytes")
	recordedHTML := []byte(`<?xml version="1.0" ?>
<html xmlns="http://www.w3.org/1999/xhtml"><head><title>Recorded call with Ann</title></head>
<body><div class="haudio">
<div class="contributor vcard"><a class="tel" href="tel:+15550106666"><span class="fn">Ann</span></a></div>
<abbr class="published" title="2026-01-02T13:00:00.000-05:00">Jan 2</abbr>
<abbr class="duration" title="PT12S">(00:00:12)</abbr>
<audio src="ann-recorded.mp3"></audio>
</div></body></html>`)
	spanishPlacedHTML := []byte(`<?xml version="1.0" ?>
<html xmlns="http://www.w3.org/1999/xhtml"><head><title>Llamada realizada a Clinic</title></head>
<body><div class="haudio">
<div class="contributor vcard"><a class="tel" href="tel:+15550107777"><span class="fn">Clinic</span></a></div>
<abbr class="published" title="2026-01-02T13:14:15.000-05:00">Jan 2</abbr>
<abbr class="duration" title="PT2M">(00:02:00)</abbr>
</div></body></html>`)
	replacedVoicemailHTML := []byte(`<?xml version="1.0" ?>
<html xmlns="http://www.w3.org/1999/xhtml"><head><title>Voicemail from Replaced Phone</title></head>
<body><div class="haudio">
<div class="contributor vcard"><a class="tel" href="tel:+15550108888"><span class="fn">Replaced Phone</span></a></div>
<abbr class="published" title="2026-01-02T14:00:00.000-05:00">Jan 2</abbr>
<abbr class="duration" title="PT15S">(00:00:15)</abbr>
</div></body></html>`)
	truncatedLocalizedVoicemailHTML := []byte(`<?xml version="1.0" ?>
<html xmlns="http://www.w3.org/1999/xhtml"><head><title>Buzón de voz de Oficina</title></head>
<body><div class="haudio">
<div class="contributor vcard"><a class="tel" href="tel:+15550108899"><span class="fn">Oficina</span></a></div>
<abbr class="published" title="2026-01-02T15:00:00.000-05:00">Jan 2</abbr>
<abbr class="duration" title="PT20S">(00:00:20)</abbr>
<audio src="oficina-vm.mp3"></audio>
</div></body></html>`)

	voice := makeGVoiceExport(t, map[string][]byte{
		"Ann - Recorded - 2026-01-02T18_00_00Z.html":              recordedHTML,
		"ann-recorded.mp3":                                        recordedAudio,
		"Clinic - Placed - 2026-01-02T13_14_15Z.html":             spanishPlacedHTML,
		"Replaced Phone - 2026-01-02T19_00_00Z.html":              replacedVoicemailHTML,
		"Very Long Localized Office Name - Voicemail - 2026.html": truncatedLocalizedVoicemailHTML,
		"oficina-vm.mp3":                                          voicemailAudio,
	})

	st := testutil.NewTestStore(t)
	attDir := t.TempDir()
	src, err := st.GetOrCreateSource("google_voice", testOwnerGV)
	require.NoError(err)

	// Seed a previously misclassified row for Replaced Phone (archived as "placed"
	// by an older importer) and verify re-import rekeys it instead of duplicating.
	oldConvID, err := st.EnsureConversationWithTypeContext(t.Context(), src.ID, computeThreadID(fileTypePlaced, "+15550108888", nil), "direct_chat", "")
	require.NoError(err)
	oldCallID := computeMessageID("placed", "+15550108888", "2026-01-02T19:00:00Z")
	oldMsgID, err := st.UpsertMessageContext(t.Context(), &store.Message{
		SourceID:        src.ID,
		SourceMessageID: oldCallID,
		ConversationID:  oldConvID,
		MessageType:     store.MessageTypeGoogleVoiceCall,
		IsFromMe:        true,
	})
	require.NoError(err)
	require.NoError(st.UpsertMessageRawWithFormatContext(t.Context(), oldMsgID, replacedVoicemailHTML, "gvoice_html"))
	placedLabel, err := st.EnsureLabel(t.Context(), src.ID, "placed", "placed", "user")
	require.NoError(err)
	require.NoError(st.LinkMessageLabel(t.Context(), oldMsgID, placedLabel))

	c, err := NewClient(voice, WithAttachmentsDir(attDir))
	require.NoError(err)
	sum, err := c.Import(t.Context(), st, src.ID)
	require.NoError(err)
	assert.Equal(4, sum.MessagesImported)

	var totalCount int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&totalCount))
	assert.Equal(4, totalCount, "re-importing a previously misclassified voicemail must rekey, not duplicate")

	// 1. Recorded call: incoming, audio archived, connected duration recorded, readable text.
	var recID int64
	var recType, recBody, recMeta string
	var recFromMe, recHasAtt bool
	require.NoError(st.DB().QueryRowContext(t.Context(), `
		SELECT m.id, m.message_type, m.is_from_me, m.has_attachments, COALESCE(mb.body_text, ''), COALESCE(CAST(m.metadata AS TEXT), '')
		FROM messages m
		JOIN message_bodies mb ON mb.message_id = m.id
		WHERE mb.body_text LIKE 'Recorded call%'`).Scan(&recID, &recType, &recFromMe, &recHasAtt, &recBody, &recMeta))
	assert.Equal(store.MessageTypeGoogleVoiceCall, recType)
	assert.False(recFromMe)
	assert.True(recHasAtt)
	assert.Equal("Recorded call with Ann (12s)", recBody)
	assert.JSONEq(`{"call_connected_seconds":12}`, recMeta)

	var storagePath, state string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT storage_path, attachment_state FROM attachments WHERE message_id = ?`), recID).Scan(&storagePath, &state))
	assert.Equal(string(attachmentpolicy.StateStored), state)
	storedMP3, err := os.ReadFile(filepath.Join(attDir, filepath.FromSlash(storagePath)))
	require.NoError(err)
	assert.Equal(recordedAudio, storedMP3)

	// 2. Spanish-titled placed call: outgoing, connected 120s, searchable "Placed call".
	var placedBody, placedMeta string
	var placedFromMe bool
	require.NoError(st.DB().QueryRowContext(t.Context(), `
		SELECT m.is_from_me, COALESCE(mb.body_text, ''), COALESCE(CAST(m.metadata AS TEXT), '')
		FROM messages m
		JOIN message_bodies mb ON mb.message_id = m.id
		WHERE mb.body_text LIKE '%Clinic%'`).Scan(&placedFromMe, &placedBody, &placedMeta))
	assert.True(placedFromMe)
	assert.Equal("Placed call to Clinic (2m)", placedBody)
	assert.JSONEq(`{"call_connected_seconds":120}`, placedMeta)

	// 3. Voicemail from "Replaced Phone": rekeyed in place (not duplicated), label updated to voicemail.
	var vmID int64
	var vmType, vmBody string
	var vmFromMe bool
	require.NoError(st.DB().QueryRowContext(t.Context(), `
		SELECT m.id, m.message_type, m.is_from_me, COALESCE(mb.body_text, '')
		FROM messages m
		JOIN message_bodies mb ON mb.message_id = m.id
		WHERE mb.body_text LIKE '%Replaced Phone%'`).Scan(&vmID, &vmType, &vmFromMe, &vmBody))
	assert.Equal(oldMsgID, vmID)
	assert.Equal("google_voice_voicemail", vmType)
	assert.False(vmFromMe)
	assert.Equal("Voicemail from Replaced Phone (15s)", vmBody)
	var vmLabels []string
	lrows, err := st.DB().QueryContext(t.Context(), st.Rebind(`
		SELECT l.name FROM message_labels ml JOIN labels l ON l.id = ml.label_id
		WHERE ml.message_id = ? ORDER BY l.name`), vmID)
	require.NoError(err)
	defer func() { _ = lrows.Close() }()
	for lrows.Next() {
		var name string
		require.NoError(lrows.Scan(&name))
		vmLabels = append(vmLabels, name)
	}
	require.NoError(lrows.Err())
	assert.Equal([]string{"voicemail"}, vmLabels)

	// 4. Truncated localized voicemail keeps explicit "- Voicemail -" type and archives its audio.
	var truncID int64
	var truncType, truncBody string
	var truncFromMe, truncHasAtt bool
	require.NoError(st.DB().QueryRowContext(t.Context(), `
		SELECT m.id, m.message_type, m.is_from_me, m.has_attachments, COALESCE(mb.body_text, '')
		FROM messages m
		JOIN message_bodies mb ON mb.message_id = m.id
		WHERE mb.body_text LIKE '%Oficina%'`).Scan(&truncID, &truncType, &truncFromMe, &truncHasAtt, &truncBody))
	assert.Equal("google_voice_voicemail", truncType)
	assert.False(truncFromMe)
	assert.True(truncHasAtt)
	assert.Equal("Voicemail from Oficina (20s)", truncBody)
	var vmStorage, vmState string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT storage_path, attachment_state FROM attachments WHERE message_id = ?`), truncID).Scan(&vmStorage, &vmState))
	assert.Equal(string(attachmentpolicy.StateStored), vmState)
	storedVM, err := os.ReadFile(filepath.Join(attDir, filepath.FromSlash(vmStorage)))
	require.NoError(err)
	assert.Equal(voicemailAudio, storedVM)
}
