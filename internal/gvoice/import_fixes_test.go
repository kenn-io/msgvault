package gvoice

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func makeGVoiceExport(t *testing.T, ownerPhone string, files map[string][]byte) string {
	t.Helper()
	root := t.TempDir()
	calls := filepath.Join(root, "Calls")
	require.NoError(t, os.MkdirAll(calls, 0o755))
	vcf := "BEGIN:VCARD\nVERSION:3.0\nitem1.TEL:" + ownerPhone + "\nitem1.X-ABLabel:Google Voice\nEND:VCARD\n"
	require.NoError(t, os.WriteFile(filepath.Join(root, "Phones.vcf"), []byte(vcf), 0o600))
	for name, content := range files {
		require.NoError(t, os.WriteFile(filepath.Join(calls, name), content, 0o600))
	}
	return root
}

func TestImportTruncatedNumberedAndSkippedFiles(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	const owner = "+17026083638"
	textHTML := []byte(`<html><body><div class="hChatLog hfeed">
		<div class="message"><abbr class="dt" title="2026-01-02T10:00:00Z">Jan 2</abbr>:
		<cite class="sender vcard"><a class="tel" href="tel:+15550001111"><span class="fn">Geordi</span></a></cite>:
		<q>Warp core nominal</q></div></div></body></html>`)
	numberedHTML := []byte(`<html><body><div class="hChatLog hfeed">
		<div class="message"><abbr class="dt" title="2026-01-02T11:00:00Z">Jan 2</abbr>:
		<cite class="sender vcard"><a class="tel" href="tel:+15550002222"><span class="fn">Alex</span></a></cite>:
		<q>Duplicate filename message</q></div></div></body></html>`)
	unknownHTML := []byte(`<html><head><title>Unrelated</title></head><body><p>Nothing here</p></body></html>`)

	voice := makeGVoiceExport(t, owner, map[string][]byte{
		"Lieutenant Commander Geordi La Forge, Chief Engineer - Tex.html": textHTML,
		"Alex - Text - 2026-01-02T11_00_00Z (1).html":                     numberedHTML,
		"MysteryExport.html": unknownHTML,
	})

	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("google_voice", owner)
	require.NoError(err)
	c, err := NewClient(voice)
	require.NoError(err)
	sum, err := c.Import(t.Context(), st, src.ID)
	require.NoError(err)

	assert.Equal(2, sum.MessagesImported)
	assert.Equal(1, sum.Skipped)
	assert.Equal([]string{"MysteryExport.html"}, sum.SkippedFiles)
}

func TestImportMMSPhotosVCardsAndMissingMedia(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	const owner = "+17026083638"
	pngBytes := []byte("\x89PNG\r\n\x1a\nfake-png-content")
	vcardBytes := []byte("BEGIN:VCARD\nVERSION:3.0\nFN:Dana Kim\nTEL:+15550009999\nEND:VCARD\n")
	textHTML := []byte(`<html><body><div class="hChatLog hfeed">
		<div class="message"><abbr class="dt" title="2026-01-02T10:00:00Z">Jan 2</abbr>:
		<cite class="sender vcard"><a class="tel" href="tel:+15550001111"><span class="fn">Alex</span></a></cite>:
		<q>Plain text only</q></div>
		<div class="message"><abbr class="dt" title="2026-01-02T10:01:00Z">Jan 2</abbr>:
		<cite class="sender vcard"><a class="tel" href="tel:+15550001111"><span class="fn">Alex</span></a></cite>:
		<q>Here is the plan</q>
		<div><img src="plan.png" alt="plan"/></div></div>
		<div class="message"><abbr class="dt" title="2026-01-02T10:02:00Z">Jan 2</abbr>:
		<cite class="sender vcard"><a class="tel" href="tel:+15550001111"><span class="fn">Alex</span></a></cite>:
		<q>Contact attached</q>
		<div><a class="vcard" href="Alex - Text - 2026-01-02T10_00_00Z-3-1">Contact card attachment</a></div></div>
		<div class="message"><abbr class="dt" title="2026-01-02T10:03:00Z">Jan 2</abbr>:
		<cite class="sender vcard"><a class="tel" href="tel:+15550001111"><span class="fn">Alex</span></a></cite>:
		<q>Missing photo</q>
		<div><img src="missing.jpg" alt="missing"/></div></div>
		</div></body></html>`)

	voice := makeGVoiceExport(t, owner, map[string][]byte{
		"Alex - Text - 2026-01-02T10_00_00Z.html": textHTML,
		"plan.png": pngBytes,
		"Alex - Text - 2026-01-02T10_00_00Z-3-1.vcf": vcardBytes,
	})

	st := testutil.NewTestStore(t)
	attDir := t.TempDir()
	src, err := st.GetOrCreateSource("google_voice", owner)
	require.NoError(err)
	c, err := NewClient(voice, WithAttachmentsDir(attDir))
	require.NoError(err)
	sum, err := c.Import(t.Context(), st, src.ID)
	require.NoError(err)
	assert.Equal(4, sum.MessagesImported)

	type attRow struct {
		snippet     string
		hasAtt      bool
		filename    string
		mimeType    string
		mediaType   string
		storagePath string
		state       string
		skipReason  string
	}
	rows, err := st.DB().QueryContext(t.Context(), `
		SELECT COALESCE(m.snippet, ''), m.has_attachments,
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
		require.NoError(rows.Scan(&r.snippet, &r.hasAtt, &r.filename, &r.mimeType, &r.mediaType, &r.storagePath, &r.state, &r.skipReason))
		got = append(got, r)
	}
	require.NoError(rows.Err())
	require.Len(got, 4)

	assert.False(got[0].hasAtt)

	assert.True(got[1].hasAtt)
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
}

func TestImportOutgoingOnlyChatsLocalizedOwnerAndPeerResolution(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	const owner = "+17026083638"
	outgoingHTML := func(ts, selfLabel, body string) []byte {
		return []byte(`<html><body><div class="hChatLog hfeed">
			<div class="message"><abbr class="dt" title="` + ts + `">Jan 2</abbr>:
			<cite class="sender vcard"><a class="tel" href="tel:` + owner + `"><span class="fn">` + selfLabel + `</span></a></cite>:
			<q>` + body + `</q></div></div></body></html>`)
	}
	localizedTwoWay := []byte(`<html><body><div class="hChatLog hfeed">
		<div class="message"><abbr class="dt" title="2026-01-02T09:00:00Z">Jan 2</abbr>:
		<cite class="sender vcard"><a class="tel" href="tel:` + owner + `"><span class="fn">Yo</span></a></cite>:
		<q>Hola Maria</q></div>
		<div class="message"><abbr class="dt" title="2026-01-02T09:01:00Z">Jan 2</abbr>:
		<cite class="sender vcard"><a class="tel" href="tel:+15550003333"><span class="fn">Maria</span></a></cite>:
		<q>Hola!</q></div></div></body></html>`)
	taylorReply := []byte(`<html><body><div class="hChatLog hfeed">
		<div class="message"><abbr class="dt" title="2026-01-02T12:05:00Z">Jan 2</abbr>:
		<cite class="sender vcard"><a class="tel" href="tel:+15550004444"><span class="fn">Taylor</span></a></cite>:
		<q>On my way</q></div></div></body></html>`)

	voice := makeGVoiceExport(t, owner, map[string][]byte{
		// Two unrelated unresolved outgoing-only chats.
		"Alex - Text - 2026-01-02T10_00_00Z.html":  outgoingHTML("2026-01-02T10:00:00Z", "Me", "Ready, Alex?"),
		"Robin - Text - 2026-01-02T10_05_00Z.html": outgoingHTML("2026-01-02T10:05:00Z", "Me", "Ready, Robin?"),
		// Outgoing-only chat whose filename is a phone number.
		"+15550005555 - Text - 2026-01-02T11_00_00Z.html": outgoingHTML("2026-01-02T11:00:00Z", "Me", "Ping by number"),
		// Outgoing-only chat whose filename matches a unique contact in another file.
		"Taylor - Text - 2026-01-02T12_00_00Z.html": outgoingHTML("2026-01-02T12:00:00Z", "Me", "See you soon, Taylor"),
		"Taylor - Text - 2026-01-02T12_05_00Z.html": taylorReply,
		// Localized owner label ("Yo") in a two-way chat.
		"Maria - Text - 2026-01-02T09_00_00Z.html": localizedTwoWay,
	})

	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("google_voice", owner)
	require.NoError(err)
	c, err := NewClient(voice)
	require.NoError(err)
	sum, err := c.Import(t.Context(), st, src.ID)
	require.NoError(err)

	assert.Equal(7, sum.MessagesImported)
	assert.Equal(2, sum.SentWithoutRecipient)

	convFor := func(snippet string) (int64, bool, []string) {
		t.Helper()
		var msgID, convID int64
		var isFromMe bool
		require.NoError(st.DB().QueryRowContext(t.Context(), `
			SELECT id, conversation_id, is_from_me FROM messages WHERE snippet = ?`, snippet).Scan(&msgID, &convID, &isFromMe))
		rows, err := st.DB().QueryContext(t.Context(), `
			SELECT p.phone_number FROM message_recipients mr
			JOIN participants p ON p.id = mr.participant_id
			WHERE mr.message_id = ? AND mr.recipient_type = 'to'`, msgID)
		require.NoError(err)
		defer func() { _ = rows.Close() }()
		var tos []string
		for rows.Next() {
			var phone string
			require.NoError(rows.Scan(&phone))
			tos = append(tos, phone)
		}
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
	assert.Equal([]string{"+15550005555"}, numTo)

	taylorOutConv, taylorOutFromMe, taylorOutTo := convFor("See you soon, Taylor")
	taylorInConv, taylorInFromMe, _ := convFor("On my way")
	assert.True(taylorOutFromMe)
	assert.False(taylorInFromMe)
	assert.Equal(taylorOutConv, taylorInConv, "outgoing-only file should join the uniquely matched contact's thread")
	assert.Equal([]string{"+15550004444"}, taylorOutTo)

	mariaOutConv, mariaOutFromMe, mariaOutTo := convFor("Hola Maria")
	mariaInConv, mariaInFromMe, _ := convFor("Hola!")
	assert.True(mariaOutFromMe, "localized owner label must still be recognized via owner phone")
	assert.False(mariaInFromMe)
	assert.Equal(mariaOutConv, mariaInConv, "localized owner label must not split the conversation")
	assert.Equal([]string{"+15550003333"}, mariaOutTo)
}

func TestImportRecordedCallAndCallTypeClassification(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	const owner = "+17026083638"
	recordedAudio := []byte("synthetic recorded call mp3 bytes")
	recordedHTML := []byte(`<?xml version="1.0" ?>
<html xmlns="http://www.w3.org/1999/xhtml"><head><title>Recorded call with Ann</title></head>
<body><div class="haudio">
<div class="contributor vcard"><a class="tel" href="tel:+15550006666"><span class="fn">Ann</span></a></div>
<abbr class="published" title="2026-01-02T13:00:00.000-05:00">Jan 2</abbr>
<abbr class="duration" title="PT12S">(00:00:12)</abbr>
<audio src="ann-recorded.mp3"></audio>
</div></body></html>`)
	spanishPlacedHTML := []byte(`<?xml version="1.0" ?>
<html xmlns="http://www.w3.org/1999/xhtml"><head><title>Llamada realizada a Clinic</title></head>
<body><div class="haudio">
<div class="contributor vcard"><a class="tel" href="tel:+15550007777"><span class="fn">Clinic</span></a></div>
<abbr class="published" title="2026-01-02T13:14:15.000-05:00">Jan 2</abbr>
<abbr class="duration" title="PT2M">(00:02:00)</abbr>
</div></body></html>`)
	replacedVoicemailHTML := []byte(`<?xml version="1.0" ?>
<html xmlns="http://www.w3.org/1999/xhtml"><head><title>Voicemail from Replaced Phone</title></head>
<body><div class="haudio">
<div class="contributor vcard"><a class="tel" href="tel:+15550008888"><span class="fn">Replaced Phone</span></a></div>
<abbr class="published" title="2026-01-02T14:00:00.000-05:00">Jan 2</abbr>
<abbr class="duration" title="PT15S">(00:00:15)</abbr>
</div></body></html>`)

	voice := makeGVoiceExport(t, owner, map[string][]byte{
		"Ann - Recorded - 2026-01-02T18_00_00Z.html":  recordedHTML,
		"ann-recorded.mp3":                            recordedAudio,
		"Clinic - Placed - 2026-01-02T13_14_15Z.html": spanishPlacedHTML,
		"Replaced Phone - 2026-01-02T19_00_00Z.html":  replacedVoicemailHTML,
	})

	st := testutil.NewTestStore(t)
	attDir := t.TempDir()
	src, err := st.GetOrCreateSource("google_voice", owner)
	require.NoError(err)
	c, err := NewClient(voice, WithAttachmentsDir(attDir))
	require.NoError(err)
	sum, err := c.Import(t.Context(), st, src.ID)
	require.NoError(err)
	assert.Equal(3, sum.MessagesImported)

	// 1. Recorded call: incoming, audio archived, connected duration recorded, readable text.
	var recID int64
	var recType, recBody, recMeta string
	var recFromMe, recHasAtt bool
	require.NoError(st.DB().QueryRowContext(t.Context(), `
		SELECT m.id, m.message_type, m.is_from_me, m.has_attachments, COALESCE(mb.body_text, ''), COALESCE(m.metadata, '')
		FROM messages m
		JOIN message_bodies mb ON mb.message_id = m.id
		WHERE mb.body_text LIKE 'Recorded call%'`).Scan(&recID, &recType, &recFromMe, &recHasAtt, &recBody, &recMeta))
	assert.Equal(store.MessageTypeGoogleVoiceCall, recType)
	assert.False(recFromMe)
	assert.True(recHasAtt)
	assert.Equal("Recorded call with Ann (12s)", recBody)
	assert.JSONEq(`{"call_connected_seconds":12}`, recMeta)

	var storagePath, state string
	require.NoError(st.DB().QueryRowContext(t.Context(), `
		SELECT storage_path, attachment_state FROM attachments WHERE message_id = ?`, recID).Scan(&storagePath, &state))
	assert.Equal(string(attachmentpolicy.StateStored), state)
	storedMP3, err := os.ReadFile(filepath.Join(attDir, filepath.FromSlash(storagePath)))
	require.NoError(err)
	assert.Equal(recordedAudio, storedMP3)

	// 2. Spanish-titled placed call: outgoing, connected 120s, searchable "Placed call".
	var placedBody, placedMeta string
	var placedFromMe bool
	require.NoError(st.DB().QueryRowContext(t.Context(), `
		SELECT m.is_from_me, COALESCE(mb.body_text, ''), COALESCE(m.metadata, '')
		FROM messages m
		JOIN message_bodies mb ON mb.message_id = m.id
		WHERE mb.body_text LIKE '%Clinic%'`).Scan(&placedFromMe, &placedBody, &placedMeta))
	assert.True(placedFromMe)
	assert.Equal("Placed call to Clinic (2m)", placedBody)
	assert.JSONEq(`{"call_connected_seconds":120}`, placedMeta)

	// 3. Voicemail from "Replaced Phone": stays voicemail, not placed call.
	var vmType, vmBody string
	var vmFromMe bool
	require.NoError(st.DB().QueryRowContext(t.Context(), `
		SELECT m.message_type, m.is_from_me, COALESCE(mb.body_text, '')
		FROM messages m
		JOIN message_bodies mb ON mb.message_id = m.id
		WHERE mb.body_text LIKE '%Replaced Phone%'`).Scan(&vmType, &vmFromMe, &vmBody))
	assert.Equal("google_voice_voicemail", vmType)
	assert.False(vmFromMe)
	assert.Equal("Voicemail from Replaced Phone (15s)", vmBody)
}
