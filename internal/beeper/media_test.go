package beeper

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/store"
)

func TestAttachmentMetadataPreservesSharedURLAndBoundsSourceTranscript(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	longTranscript := strings.Repeat("あ", 11_000) + "x"
	m := &Message{
		Type: typeImage, Text: "https://example.com/shared", Attachments: []Attachment{{
			IsVoiceNote: true, Transcription: &Transcription{Transcription: longTranscript},
		}},
	}
	var metadata struct {
		SharedURL        string `json:"shared_url"`
		SourceTranscript struct {
			Provider  string `json:"provider"`
			Text      string `json:"text"`
			Truncated bool   `json:"truncated"`
		} `json:"source_transcript"`
	}
	require.NoError(t, json.Unmarshal([]byte(attachmentMetadataJSON(m, &m.Attachments[0])), &metadata))
	assert.Equal("https://example.com/shared", metadata.SharedURL)
	assert.Equal(sourceTypeBeeper, metadata.SourceTranscript.Provider)
	assert.True(metadata.SourceTranscript.Truncated)
	assert.LessOrEqual(len(metadata.SourceTranscript.Text), maxSourceTranscriptMetadataBytes)
	assert.True(utf8.ValidString(metadata.SourceTranscript.Text))
	assert.Equal(0, len([]byte(metadata.SourceTranscript.Text))%3)
	assert.Contains(bodyText(m), longTranscript)

	exact := &Attachment{Transcription: &Transcription{Transcription: strings.Repeat("é", 16_384)}}
	var exactMetadata struct {
		SourceTranscript struct {
			Text      string `json:"text"`
			Truncated bool   `json:"truncated"`
		} `json:"source_transcript"`
	}
	exactMetadataJSON := attachmentMetadataJSON(&Message{Attachments: []Attachment{{}}}, exact)
	require.NoError(t, json.Unmarshal([]byte(exactMetadataJSON), &exactMetadata))
	assert.Len([]byte(exactMetadata.SourceTranscript.Text), maxSourceTranscriptMetadataBytes)
	assert.False(exactMetadata.SourceTranscript.Truncated)
	assert.NotContains(exactMetadataJSON, `"truncated":false`)
	t.Logf("metadata boundary bytes: %d", len([]byte(exactMetadata.SourceTranscript.Text)))
}

func TestAttachmentMetadataEmptyAndTranscriptAbsentStayNull(t *testing.T) {
	t.Parallel()
	assert.Empty(t, attachmentMetadataJSON(&Message{Type: typeImage, Attachments: []Attachment{{}}}, &Attachment{}))
	assert.JSONEq(t, `{"shared_url":"https://example.com"}`, attachmentMetadataJSON(
		&Message{Text: "https://example.com", Attachments: []Attachment{{}}}, &Attachment{}))
}

func TestImportAndRepairPreserveAttachmentTranscriptMetadata(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	f := newFakeBeeper(t)
	ch := mediaTranscriptChat()
	f.addChat(ch)
	f.setAsset("mxc://beeper.local/voice1", []byte("voice bytes"))
	imp, st, done := newTestImporter(t, f)
	defer done()

	opts := mediaImportOptions(t)
	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)

	var body, metadata string
	var messageID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT m.id, b.body_text, COALESCE(CAST(a.attachment_metadata AS TEXT), '')
		FROM messages m
		JOIN message_bodies b ON b.message_id = m.id
		JOIN attachments a ON a.message_id = m.id
		WHERE m.source_message_id = ? AND a.source_attachment_id = ?`),
		"voice1", "beeper:mxc://beeper.local/voice1").Scan(&messageID, &body, &metadata))
	assert.Equal("https://example.com\n🎤 transcript: source words", body)
	assert.JSONEq(`{"shared_url":"https://example.com","source_transcript":{"provider":"beeper","text":"source words"}}`, metadata)

	require.NoError(st.UpsertAttachmentRecord(t.Context(), messageID, store.AttachmentWrite{
		Filename: "stale.ogg", MIMEType: "audio/ogg", StoragePath: "stale/path",
		ContentHash: strings.Repeat("b", 64), Size: 12, SourceAttachmentID: "beeper:stale",
		MediaType: "audio", State: attachmentpolicy.StateStored,
		Role: store.AttachmentRoleStandalone, RoleSource: store.AttachmentRoleSourceImporterSemantics,
	}))
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE attachments SET attachment_metadata = ? WHERE source_attachment_id = ?`),
		`{"source_transcript":{"provider":"beeper","text":"stale"}}`, "beeper:stale")
	require.NoError(err)

	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE attachments SET attachment_metadata = NULL WHERE source_attachment_id = ?`), "beeper:mxc://beeper.local/voice1")
	require.NoError(err)
	_, err = imp.RepairSource(t.Context(), beeperSourceID(t, st), nil)
	require.NoError(err)
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COALESCE(CAST(a.attachment_metadata AS TEXT), '')
		FROM attachments a WHERE a.source_attachment_id = ?`), "beeper:mxc://beeper.local/voice1").Scan(&metadata))
	assert.JSONEq(`{"shared_url":"https://example.com","source_transcript":{"provider":"beeper","text":"source words"}}`, metadata)
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COALESCE(CAST(a.attachment_metadata AS TEXT), '')
		FROM attachments a WHERE a.source_attachment_id = ?`), "beeper:stale").Scan(&metadata))
	assert.Empty(metadata)
}

func mediaTranscriptChat() *fakeChat {
	ch := mediaChat()
	ch.ID = "!transcript:beeper.local"
	ch.Msgs[0].ID = "voice1"
	ch.Msgs[0].Type = "VOICE"
	ch.Msgs[0].Text = "https://example.com"
	ch.Msgs[0].Attachments = []map[string]any{{
		"id": "mxc://beeper.local/voice1", "type": "audio", "isVoiceNote": true,
		"mimeType": "audio/ogg", "fileName": "voice.ogg", "fileSize": 11,
		"transcription": map[string]any{"transcription": "source words"},
	}}
	return ch
}

// mediaChat builds a chat with one image message whose asset may or may not
// be present on the fake server.
func mediaChat() *fakeChat {
	base := time.Now().Add(-30 * 24 * time.Hour).UTC().Truncate(time.Second)
	return &fakeChat{
		ID: "!media:beeper.local", AccountID: "signal", Network: "Signal", Title: "Media", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "fullName": "Test User", "isSelf": true},
			{"id": "@signal_ann:beeper.local", "fullName": "Ann"},
		},
		Msgs: []fakeMsg{{
			ID: "p0", SortKey: 0, Timestamp: base, Type: "IMAGE",
			SenderID: "@signal_ann:beeper.local", SenderName: "Ann",
			Attachments: []map[string]any{{
				"id": "mxc://beeper.local/photo1", "type": "img", "mimeType": "image/png",
				"fileName": "photo.png", "fileSize": 11,
				"size": map[string]any{"width": 640, "height": 480},
			}},
		}},
		LastActivity: base,
	}
}

// addFillerMessages appends plain text messages that persist at the source,
// so verification sampling can distinguish single-message churn from a wipe.
func addFillerMessages(ch *fakeChat, n int) {
	last := ch.Msgs[len(ch.Msgs)-1]
	for i := range n {
		ch.Msgs = append(ch.Msgs, fakeMsg{
			ID: "fill" + strconv.Itoa(i), SortKey: last.SortKey + 1 + i,
			Timestamp: last.Timestamp.Add(time.Duration(i+1) * time.Minute),
			Text:      "filler", SenderID: "@signal_ann:beeper.local", SenderName: "Ann",
		})
	}
	ch.LastActivity = ch.Msgs[len(ch.Msgs)-1].Timestamp
}

func mediaImportOptions(t *testing.T) ImportOptions {
	t.Helper()
	return ImportOptions{AccountID: "signal", AttachmentsDir: t.TempDir()}
}

func TestImportDownloadsAttachment(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	f := newFakeBeeper(t)
	ch := mediaChat()
	ch.Msgs[0].Attachments[0]["transcription"] = map[string]any{"transcription": "stored words"}
	f.addChat(ch)
	f.setAsset("mxc://beeper.local/photo1", []byte("hello bytes"))
	imp, st, done := newTestImporter(t, f)
	defer done()

	opts := mediaImportOptions(t)
	sum, err := imp.Import(t.Context(), opts)
	require.NoError(err)
	assert.EqualValues(1, sum.AttachmentsDownloaded)
	assert.EqualValues(0, sum.AttachmentsPending)

	var filename, mimeType, storagePath, contentHash, mediaType, role, roleSource string
	var width, height int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT a.filename, a.mime_type, a.storage_path, a.content_hash, a.media_type,
		       a.width, a.height, a.attachment_role, a.role_source
		FROM attachments a JOIN messages m ON m.id = a.message_id
		WHERE m.source_message_id = ?`), "p0").
		Scan(&filename, &mimeType, &storagePath, &contentHash, &mediaType, &width, &height, &role, &roleSource))
	assert.Equal("photo.png", filename)
	assert.Equal("image/png", mimeType)
	assert.NotEmpty(contentHash)
	assert.Equal("image", mediaType)
	assert.EqualValues(640, width)
	assert.EqualValues(480, height)
	assert.Equal("standalone", role)
	assert.Equal("importer_semantics", roleSource)

	// Bytes are content-addressed on disk.
	data, err := os.ReadFile(filepath.Join(opts.AttachmentsDir, filepath.FromSlash(storagePath)))
	require.NoError(err)
	assert.Equal("hello bytes", string(data))

	// Re-running does not duplicate rows — and does not re-download media the
	// message already has (re-persists must reuse the stored attachment).
	f.resetRequests()
	_, err = imp.Import(t.Context(), ImportOptions{AccountID: "signal", AttachmentsDir: opts.AttachmentsDir, Full: true})
	require.NoError(err)
	var attCount int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COUNT(*) FROM attachments a JOIN messages m ON m.id = a.message_id
		WHERE m.source_message_id = ?`), "p0").Scan(&attCount))
	assert.Equal(1, attCount)
	for _, req := range f.requests() {
		assert.NotContains(req, "/v1/assets/serve", "already-stored media must not be re-fetched: %s", req)
	}

	// Metadata folded into the attachment row survives the re-persist.
	var keptMediaType, keptMetadata string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT a.media_type, COALESCE(CAST(a.attachment_metadata AS TEXT), '')
		FROM attachments a JOIN messages m ON m.id = a.message_id
		WHERE m.source_message_id = ?`), "p0").Scan(&keptMediaType, &keptMetadata))
	assert.Equal("image", keptMediaType)
	assert.JSONEq(`{"source_transcript":{"provider":"beeper","text":"stored words"}}`, keptMetadata)
}

func TestSetBeeperAttachmentRoleUsesSourceSemantics(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		attachment Attachment
		isPreview  bool
		wantRole   store.AttachmentRole
		wantSource store.AttachmentRoleSource
	}{
		{
			name: "shared media", attachment: Attachment{Type: beeperAttachmentTypeImage},
			wantRole: store.AttachmentRoleStandalone, wantSource: store.AttachmentRoleSourceImporterSemantics,
		},
		{
			name: "sticker", attachment: Attachment{Type: beeperAttachmentTypeImage, IsSticker: true},
			wantRole: store.AttachmentRoleSticker, wantSource: store.AttachmentRoleSourceProviderExplicit,
		},
		{
			name: "link preview", attachment: Attachment{Type: beeperAttachmentTypeImage}, isPreview: true,
			wantRole: store.AttachmentRolePreview, wantSource: store.AttachmentRoleSourceImporterSemantics,
		},
		{
			name: "sticker wins over preview", attachment: Attachment{Type: beeperAttachmentTypeImage, IsSticker: true}, isPreview: true,
			wantRole: store.AttachmentRoleSticker, wantSource: store.AttachmentRoleSourceProviderExplicit,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var ref store.AttachmentRef
			setBeeperAttachmentRole(&ref, &tt.attachment, tt.isPreview)
			assert.Equal(t, tt.wantRole, ref.Role)
			assert.Equal(t, tt.wantSource, ref.RoleSource)
		})
	}
}

func TestPersistAttachmentsPreservesReusedMediaFields(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := newFakeBeeper(t)
	f.addChat(mediaChat())
	f.setAsset("mxc://beeper.local/photo1", []byte("photo bytes"))
	imp, st, done := newTestImporter(t, f)
	defer done()

	opts := mediaImportOptions(t)
	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)
	var messageID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT id FROM messages WHERE source_message_id = ?`), "p0").Scan(&messageID))
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`
		UPDATE attachments
		SET filename = 'old.jpg', mime_type = 'image/jpeg', width = 32, height = 24,
			duration_ms = 400, media_type = 'sticker', attachment_metadata = ?,
			attachment_role = 'sticker', role_source = 'provider_explicit'
		WHERE source_attachment_id = ?`),
		`{"source_transcript":{"provider":"beeper","text":"old words"}}`, "beeper:mxc://beeper.local/photo1")
	// The projection refreshes metadata while preserving optional fields that
	// the current payload does not authoritatively replace.
	require.NoError(err)

	imp.persistAttachments(t.Context(), 0, messageID, "chat", &Message{
		Attachments: []Attachment{{
			ID: "mxc://beeper.local/photo1", Type: "audio", MimeType: "audio/ogg",
			FileName: "voice.ogg", FileSize: 11,
			Transcription: &Transcription{Transcription: "new words"},
		}},
	}, opts, &ImportSummary{})
	var filename, mimeType, mediaType, role, roleSource, metadata string
	var width, height, durationMS int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT filename, mime_type, width, height, duration_ms, media_type, attachment_role, role_source,
			COALESCE(CAST(attachment_metadata AS TEXT), '')
		FROM attachments WHERE source_attachment_id = ?`), "beeper:mxc://beeper.local/photo1").Scan(
		&filename, &mimeType, &width, &height, &durationMS, &mediaType, &role, &roleSource, &metadata))
	assert.Equal("old.jpg", filename)
	assert.Equal("image/jpeg", mimeType)
	assert.EqualValues(32, width)
	assert.EqualValues(24, height)
	assert.EqualValues(400, durationMS)
	assert.Equal("sticker", mediaType)
	assert.Equal("standalone", role)
	assert.Equal("importer_semantics", roleSource)
	assert.JSONEq(`{"source_transcript":{"provider":"beeper","text":"new words"}}`, metadata)
}

func TestImportMediaPolicySkipsWithoutFetching(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	f := newFakeBeeper(t)
	f.addChat(mediaChat())
	f.setAsset("mxc://beeper.local/photo1", []byte("must not be fetched"))
	imp, st, done := newTestImporter(t, f)
	defer done()

	opts := mediaImportOptions(t)
	opts.MediaPolicy = attachmentpolicy.Policy{Scope: attachmentpolicy.ScopeNone, MaxBytes: 100 << 20}
	sum, err := imp.Import(t.Context(), opts)
	require.NoError(err)
	assert.EqualValues(1, sum.AttachmentsSkipped)
	assert.EqualValues(0, sum.AttachmentsPending)
	for _, request := range f.requests() {
		assert.NotContains(request, "/v1/assets/serve")
	}

	var state, reason string
	require.NoError(st.DB().QueryRowContext(t.Context(), `
		SELECT attachment_state, attachment_skip_reason FROM attachments
		WHERE source_attachment_id = 'beeper:mxc://beeper.local/photo1'
	`).Scan(&state, &reason))
	assert.Equal(string(attachmentpolicy.StateSkipped), state)
	assert.Equal(string(attachmentpolicy.SkipPolicyScope), reason)
}

func TestImportMediaFailureLeavesMarkerAndBackfillRepairs(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	f := newFakeBeeper(t)
	ch := mediaChat()
	ch.Msgs[0].Attachments[0]["transcription"] = map[string]any{"transcription": "pending words"}
	f.addChat(ch)
	// Asset intentionally missing: download fails, message still archives.
	imp, st, done := newTestImporter(t, f)
	defer done()

	opts := mediaImportOptions(t)
	sum, err := imp.Import(t.Context(), opts)
	require.NoError(err)
	assert.EqualValues(0, sum.AttachmentsDownloaded)
	assert.EqualValues(1, sum.AttachmentsPending)
	assert.EqualValues(0, sum.AttachmentsSkipped)
	require.Len(sum.FailedChats, 1)
	cf := sum.FailedChats[ch.ID]
	require.NotNil(cf)
	assert.EqualValues(1, cf.MediaErrors)
	assert.Zero(cf.FetchErrors)
	assert.NotEmpty(cf.LastError)
	assert.EqualValues(1, sum.Errors)
	source, err := st.GetSourceByTypeAndIdentifier(t.Context(), "beeper", "signal")
	require.NoError(err)
	assert.True(source.LastSyncAt.Valid, "a stored retry marker must not hold source freshness")

	var msgCount int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), "p0").Scan(&msgCount))
	require.Equal(1, msgCount, "message archives even when its media fails")

	// Marker row: asset URL in storage_path, no hash, prefixed source id.
	var storagePath, sourceAttID string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT a.storage_path, a.source_attachment_id
		FROM attachments a JOIN messages m ON m.id = a.message_id
		WHERE m.source_message_id = ?`), "p0").Scan(&storagePath, &sourceAttID))
	assert.Equal("mxc://beeper.local/photo1", storagePath)
	assert.Equal("beeper:mxc://beeper.local/photo1", sourceAttID)
	var markerMetadata string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COALESCE(CAST(a.attachment_metadata AS TEXT), '')
		FROM attachments a WHERE a.source_attachment_id = ?`), sourceAttID).Scan(&markerMetadata))
	assert.JSONEq(`{"source_transcript":{"provider":"beeper","text":"pending words"}}`, markerMetadata)
	beforeRevision, err := st.DerivedDataRevision()
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE attachments SET attachment_metadata = ? WHERE source_attachment_id = ?`),
		`{"source_transcript":{"provider":"beeper","text":"stale"}}`, sourceAttID)
	require.NoError(err)

	// Error recorded per item.
	var itemCount int
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		`SELECT COUNT(*) FROM sync_run_items WHERE error_kind = 'beeper_media_error'`).Scan(&itemCount))
	assert.Equal(1, itemCount)

	// History-only accounts can finish downloading already archived media.
	historyOnly := true
	_, err = st.UpdateSourceSettingsContext(t.Context(), source.ID, store.SourceSettingsUpdate{HistoryOnly: &historyOnly})
	require.NoError(err)

	// The asset becomes available; backfill repairs the marker.
	f.setAsset("mxc://beeper.local/photo1", []byte("late bytes"))
	bsum, err := imp.BackfillMedia(t.Context(), ImportOptions{
		AccountID: "signal", AttachmentsDir: opts.AttachmentsDir,
	})
	require.NoError(err)
	assert.EqualValues(1, bsum.AttachmentsDownloaded)
	assert.EqualValues(0, bsum.AttachmentsPending)

	var attCount int
	var contentHash string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COUNT(*), MAX(COALESCE(a.content_hash, ''))
		FROM attachments a JOIN messages m ON m.id = a.message_id
		WHERE m.source_message_id = ?`), "p0").Scan(&attCount, &contentHash))
	assert.Equal(1, attCount, "marker replaced, not duplicated")
	assert.NotEmpty(contentHash)
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COALESCE(CAST(a.attachment_metadata AS TEXT), '')
		FROM attachments a WHERE a.source_attachment_id = ?`), sourceAttID).Scan(&markerMetadata))
	assert.JSONEq(`{"source_transcript":{"provider":"beeper","text":"pending words"}}`, markerMetadata)
	afterRevision, err := st.DerivedDataRevision()
	require.NoError(err)
	assert.Equal(beforeRevision+1, afterRevision, "backfill metadata refresh invalidates the analytics cache")

	// Nothing pending anymore: a second backfill visits no messages.
	bsum, err = imp.BackfillMedia(t.Context(), ImportOptions{
		AccountID: "signal", AttachmentsDir: opts.AttachmentsDir,
	})
	require.NoError(err)
	assert.EqualValues(0, bsum.MessagesProcessed)

	// The media run must carry the sync state forward: a following sync-beeper
	// still sees completed chats and the anchor, not an empty baseline.
	src, err := st.GetOrCreateSource("beeper", "signal")
	require.NoError(err)
	run, err := st.GetLastSuccessfulSync(src.ID)
	require.NoError(err)
	require.True(run.CursorAfter.Valid)
	state, err := LoadSyncState(run.CursorAfter.String)
	require.NoError(err)
	assert.NotEmpty(state.Chats, "backfill-beeper-media must not clobber the sync baseline")
	assert.NotEmpty(state.Anchors)
	f.resetRequests()
	_, err = imp.Import(t.Context(), ImportOptions{AccountID: "signal", AttachmentsDir: opts.AttachmentsDir})
	require.NoError(err)
	for _, req := range f.requests() {
		assert.NotContains(req, "direction=before", "sync after media backfill must stay incremental: %s", req)
	}
}

func TestImportMediaFailureDoesNotHideOtherErrors(t *testing.T) {
	t.Parallel()
	f := newFakeBeeper(t)
	f.addChat(mediaChat())
	f.addChat(budgetTestChat("!failed:beeper.local", 1, time.Now().Add(-time.Hour)))
	f.setMessageListFailure("!failed:beeper.local", true)
	imp, st, done := newTestImporter(t, f)
	defer done()

	sum, err := imp.Import(t.Context(), mediaImportOptions(t))
	var partial *PartialSyncError
	require.ErrorAs(t, err, &partial)
	assert.Positive(t, sum.FetchErrors)
	assert.Positive(t, sum.AttachmentsPending)
	src, err := st.GetSourceByTypeAndIdentifier(t.Context(), "beeper", "signal")
	require.NoError(t, err)
	assert.False(t, src.LastSyncAt.Valid)
}

func TestImportMediaFailureWithFailedMarkerWriteHoldsFreshness(t *testing.T) {
	t.Parallel()
	f := newFakeBeeper(t)
	f.addChat(mediaChat())
	imp, st, done := newTestImporter(t, f)
	defer done()
	failWrites(t, st, "attachments", "INSERT")

	sum, err := imp.Import(t.Context(), mediaImportOptions(t))
	require.NoError(t, err)
	assert.Positive(t, sum.Errors)
	src, err := st.GetSourceByTypeAndIdentifier(t.Context(), "beeper", "signal")
	require.NoError(t, err)
	assert.False(t, src.LastSyncAt.Valid)
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM attachments`).Scan(&count))
	assert.Zero(t, count)
}

func TestImportMediaSizeCap(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	f := newFakeBeeper(t)
	ch := mediaChat()
	ch.Msgs[0].Attachments[0]["id"] = "mxc://beeper.local/huge1"
	ch.Msgs[0].Attachments[0]["fileSize"] = 10 << 20
	f.addChat(ch)
	f.setAsset("mxc://beeper.local/huge1", []byte("would be huge"))
	imp, st, done := newTestImporter(t, f)
	defer done()

	opts := mediaImportOptions(t)
	opts.MaxMediaBytes = 1 << 20 // 1 MB cap; declared size is 10 MB
	sum, err := imp.Import(t.Context(), opts)
	require.NoError(err)
	assert.EqualValues(0, sum.AttachmentsDownloaded)
	assert.EqualValues(0, sum.AttachmentsPending)
	assert.EqualValues(1, sum.AttachmentsSkipped)
	assert.EqualValues(1, sum.AttachmentsOverCap)
	assert.EqualValues(10<<20, sum.AttachmentsOverCapBytes)
	assert.Zero(sum.AttachmentsOverCapUnknownSize)
	assert.EqualValues(0, sum.Errors, "over-cap is a skip, not an error")

	var itemCount int
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		`SELECT COUNT(*) FROM sync_run_items WHERE error_kind = 'beeper_media_too_large'`).Scan(&itemCount))
	assert.Equal(1, itemCount)

	repeat, err := imp.Import(t.Context(), ImportOptions{
		AccountID: "signal", AttachmentsDir: opts.AttachmentsDir,
		MaxMediaBytes: opts.MaxMediaBytes, Full: true,
	})
	require.NoError(err)
	assert.Zero(repeat.AttachmentsOverCap, "an unchanged durable size skip is not a new drop")
	assert.Zero(repeat.AttachmentsOverCapBytes)
	assert.Zero(repeat.AttachmentsPending, "a durable size skip is not retryable work")
}

func TestImportMediaSizeCapSaturatesReportedBytes(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := newFakeBeeper(t)
	chat := mediaChat()
	chat.Msgs[0].Attachments = append(chat.Msgs[0].Attachments,
		map[string]any{
			"id": "mxc://beeper.local/huge2", "type": "video", "mimeType": "video/mp4",
			"fileName": "huge2.mp4", "fileSize": float64(int64(1) << 62),
		})
	chat.Msgs[0].Attachments[0]["fileSize"] = float64(int64(1) << 62)
	f.addChat(chat)
	imp, _, done := newTestImporter(t, f)
	defer done()

	opts := mediaImportOptions(t)
	opts.MaxMediaBytes = 1
	sum, err := imp.Import(t.Context(), opts)
	require.NoError(err)
	assert.EqualValues(2, sum.AttachmentsOverCap)
	assert.Equal(int64(math.MaxInt64), sum.AttachmentsOverCapBytes)
	assert.Positive(sum.AttachmentsOverCapUnknownSize,
		"a saturated total must be presented as a lower bound")
}

func TestImportMediaSizeCapClampsExtremeDeclaredSize(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := newFakeBeeper(t)
	chat := mediaChat()
	chat.Msgs[0].Attachments[0]["fileSize"] = float64((int64(1) << 62) + (int64(1) << 50))
	f.addChat(chat)
	imp, st, done := newTestImporter(t, f)
	defer done()

	opts := mediaImportOptions(t)
	opts.MaxMediaBytes = 1 << 20
	sum, err := imp.Import(t.Context(), opts)
	require.NoError(err)
	assert.EqualValues(1, sum.AttachmentsOverCap)
	assert.Greater(sum.AttachmentsOverCapBytes, opts.MaxMediaBytes)
	assert.EqualValues(1, sum.AttachmentsOverCapUnknownSize)

	var storedSize int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `
		SELECT size FROM attachments
		WHERE source_attachment_id = 'beeper:mxc://beeper.local/photo1'
	`).Scan(&storedSize))
	assert.Greater(storedSize, opts.MaxMediaBytes)
	backfill, err := imp.BackfillMedia(t.Context(), opts)
	require.NoError(err)
	assert.Zero(backfill.MessagesProcessed, "the clamped size marker remains excluded at an unchanged cap")
}

func TestImportMediaSizeCapUndeclaredSize(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	// fileSize is untrusted metadata: with none declared, the cap must still
	// hold at download time (bounded reader), not after buffering the body.
	f := newFakeBeeper(t)
	ch := mediaChat()
	delete(ch.Msgs[0].Attachments[0], "fileSize")
	f.addChat(ch)
	f.setAsset("mxc://beeper.local/photo1", make([]byte, 2<<20)) // 2 MiB body
	imp, st, done := newTestImporter(t, f)
	defer done()

	opts := mediaImportOptions(t)
	opts.MaxMediaBytes = 1 << 20 // 1 MiB cap
	sum, err := imp.Import(t.Context(), opts)
	require.NoError(err)
	assert.EqualValues(0, sum.AttachmentsDownloaded)
	assert.EqualValues(0, sum.AttachmentsPending)
	assert.EqualValues(1, sum.AttachmentsSkipped)
	assert.EqualValues(1, sum.AttachmentsOverCap)
	assert.Greater(sum.AttachmentsOverCapBytes, int64(1<<20))
	assert.EqualValues(1, sum.AttachmentsOverCapUnknownSize)
	assert.EqualValues(0, sum.Errors, "over-cap is a skip, not an error")

	var itemCount int
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		`SELECT COUNT(*) FROM sync_run_items WHERE error_kind = 'beeper_media_too_large'`).Scan(&itemCount))
	assert.Equal(1, itemCount)
	var storedSize int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `
		SELECT size FROM attachments
		WHERE source_attachment_id = 'beeper:mxc://beeper.local/photo1'
	`).Scan(&storedSize))
	assert.Greater(storedSize, int64(1<<20))
	backfill, err := imp.BackfillMedia(t.Context(), opts)
	require.NoError(err)
	assert.Zero(backfill.MessagesProcessed, "unchanged cap must not retry streamed oversize media")

	opts.MaxMediaBytes = (3 << 20) / 2
	backfill, err = imp.BackfillMedia(t.Context(), opts)
	require.NoError(err)
	assert.EqualValues(1, backfill.MessagesProcessed, "a raised cap makes the old lower-bound marker retryable")
	assert.EqualValues(1, backfill.AttachmentsOverCap, "a still-insufficient raised cap is a new drop")
	assert.Greater(backfill.AttachmentsOverCapBytes, opts.MaxMediaBytes)
	assert.EqualValues(1, backfill.AttachmentsOverCapUnknownSize)
	assert.Zero(backfill.AttachmentsPending)
}

func TestBackfillMediaCountsExistingSizeSkipOnceInMixedMessage(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := newFakeBeeper(t)
	chat := mediaChat()
	chat.Msgs[0].Attachments = append(chat.Msgs[0].Attachments,
		map[string]any{
			"id": "mxc://beeper.local/small", "type": "img", "mimeType": "image/png",
			"fileName": "small.png", "fileSize": 5,
		})
	chat.Msgs[0].Attachments[0]["fileSize"] = 10 << 20
	f.addChat(chat)
	f.setAsset("mxc://beeper.local/small", []byte("small"))
	imp, _, done := newTestImporter(t, f)
	defer done()

	opts := mediaImportOptions(t)
	initial := opts
	initial.NoMedia = true
	_, err := imp.Import(t.Context(), initial)
	require.NoError(err)

	opts.MaxMediaBytes = 1 << 20
	sum, err := imp.BackfillMedia(t.Context(), opts)
	require.NoError(err)
	assert.EqualValues(1, sum.AttachmentsOverCap)
	assert.EqualValues(10<<20, sum.AttachmentsOverCapBytes)
	assert.EqualValues(1, sum.AttachmentsDownloaded)
	assert.Zero(sum.AttachmentsPending, "the durable size skip must not become pending again")
}

func TestImportNoMediaSkipsDownloadsEntirely(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	f := newFakeBeeper(t)
	f.addChat(mediaChat())
	f.setAsset("mxc://beeper.local/photo1", []byte("bytes"))
	imp, st, done := newTestImporter(t, f)
	defer done()

	opts := mediaImportOptions(t)
	opts.NoMedia = true
	sum, err := imp.Import(t.Context(), opts)
	require.NoError(err)
	assert.EqualValues(0, sum.AttachmentsDownloaded)
	assert.EqualValues(1, sum.AttachmentsPending)

	var attCount int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM attachments`).Scan(&attCount))
	assert.Equal(1, attCount, "one-run no-media deferral leaves a retryable marker")

	// Message metadata still reflects the attachment.
	var hasAtt bool
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT has_attachments FROM messages WHERE source_message_id = ?`), "p0").Scan(&hasAtt))
	assert.True(hasAtt)
}

func TestImportClearsAttachmentsRemovedAtSource(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	f := newFakeBeeper(t)
	f.addChat(mediaChat())
	f.setAsset("mxc://beeper.local/photo1", []byte("bytes"))
	imp, st, done := newTestImporter(t, f)
	defer done()

	opts := mediaImportOptions(t)
	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)

	var attCount int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM attachments`).Scan(&attCount))
	require.Equal(1, attCount)

	// The sender redacts the media: the re-persisted message has no
	// attachments, so the stale row must be cleared, not kept forever.
	f.chat("!media:beeper.local").Msgs[0].Attachments = nil
	_, err = imp.Import(t.Context(), ImportOptions{
		AccountID: "signal", AttachmentsDir: opts.AttachmentsDir, Full: true,
	})
	require.NoError(err)

	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM attachments`).Scan(&attCount))
	assert.Zero(attCount, "attachments removed at the source must be cleared")
	var hasAtt bool
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT has_attachments FROM messages WHERE source_message_id = ?`), "p0").Scan(&hasAtt))
	assert.False(hasAtt)
}

func TestBackfillMediaClearsMarkerWhenAttachmentGone(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	f := newFakeBeeper(t)
	f.addChat(mediaChat())
	// Asset missing: the sync leaves a pending marker.
	imp, st, done := newTestImporter(t, f)
	defer done()

	opts := mediaImportOptions(t)
	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)

	// Before the retry, the message loses its attachment at the source; the
	// marker must be cleared or BackfillMedia would revisit it forever.
	f.chat("!media:beeper.local").Msgs[0].Attachments = nil
	bsum, err := imp.BackfillMedia(t.Context(), ImportOptions{
		AccountID: "signal", AttachmentsDir: opts.AttachmentsDir,
	})
	require.NoError(err)
	require.EqualValues(1, bsum.MessagesProcessed)

	var attCount int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM attachments`).Scan(&attCount))
	assert.Zero(attCount)

	bsum, err = imp.BackfillMedia(t.Context(), ImportOptions{
		AccountID: "signal", AttachmentsDir: opts.AttachmentsDir,
	})
	require.NoError(err)
	assert.EqualValues(0, bsum.MessagesProcessed, "cleared marker must not be revisited")
}

func TestBackfillMediaTransientFetchErrorKeepsMarker(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	f := newFakeBeeper(t)
	ch := mediaChat()
	// A newer plain message so the sync anchors on it, keeping the anchor
	// distinct from the message whose fetch this test makes fail.
	ch.Msgs = append(ch.Msgs, fakeMsg{
		ID: "p1", SortKey: 1, Timestamp: ch.Msgs[0].Timestamp.Add(time.Minute),
		Text: "anchor me", SenderID: "@signal_ann:beeper.local", SenderName: "Ann",
	})
	ch.LastActivity = ch.Msgs[len(ch.Msgs)-1].Timestamp
	f.addChat(ch)
	// Asset missing: the sync leaves a pending marker.
	imp, st, done := newTestImporter(t, f)
	defer done()

	opts := mediaImportOptions(t)
	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)

	// The retry hits a transient failure fetching the message: the run must
	// surface the error (not report clean counts) and keep the marker.
	f.setMessageGetFailure("p0", true)
	bsum, err := imp.BackfillMedia(t.Context(), ImportOptions{
		AccountID: "signal", AttachmentsDir: opts.AttachmentsDir,
	})
	require.NoError(err)
	assert.Positive(bsum.Errors, "transient fetch failures must be reported")
	require.Len(bsum.FailedChats, 1)
	cf := bsum.FailedChats[ch.ID]
	require.NotNil(cf)
	assert.EqualValues(1, cf.MediaErrors)
	assert.Zero(cf.FetchErrors)
	assert.NotEmpty(cf.LastError)
	assert.EqualValues(1, bsum.Errors)
	assert.EqualValues(0, bsum.AttachmentsDownloaded)

	src, err := st.GetOrCreateSource("beeper", "signal")
	require.NoError(err)
	run, err := st.GetLastSuccessfulSync(src.ID)
	require.NoError(err)
	assert.Equal(bsum.MessagesProcessed, run.MessagesProcessed,
		"completed run must persist the returned processed count")
	assert.Equal(bsum.Errors, run.ErrorsCount,
		"completed run must persist the returned error count")

	var markers int
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		`SELECT COUNT(*) FROM attachments WHERE content_hash IS NULL OR content_hash = ''`).Scan(&markers))
	require.Equal(1, markers, "marker must survive a transient failure")

	// Healed: the asset appears and the retry succeeds.
	f.setMessageGetFailure("p0", false)
	f.setAsset("mxc://beeper.local/photo1", []byte("finally"))
	bsum, err = imp.BackfillMedia(t.Context(), ImportOptions{
		AccountID: "signal", AttachmentsDir: opts.AttachmentsDir,
	})
	require.NoError(err)
	assert.EqualValues(1, bsum.AttachmentsDownloaded)
	assert.EqualValues(0, bsum.Errors)
}

func TestBackfillMediaAppliesTightenedPolicyBeforeFetchingPendingMessage(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := newFakeBeeper(t)
	chat := mediaChat()
	chat.Msgs = append(chat.Msgs, fakeMsg{
		ID: "p1", SortKey: 1, Timestamp: chat.Msgs[0].Timestamp.Add(time.Minute),
		Text: "newer anchor", SenderID: "@signal_ann:beeper.local", SenderName: "Ann",
	})
	chat.LastActivity = chat.Msgs[1].Timestamp
	f.addChat(chat)
	imp, st, done := newTestImporter(t, f)
	defer done()
	opts := mediaImportOptions(t)
	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)

	f.resetRequests()
	opts.MediaPolicy = attachmentpolicy.Policy{MaxParticipants: 1}
	summary, err := imp.BackfillMedia(t.Context(), opts)
	require.NoError(err)
	assert.EqualValues(1, summary.AttachmentsSkipped)
	assert.Empty(f.requests(), "a fully policy-excluded backfill must remain local")
	var state, reason string
	require.NoError(st.DB().QueryRowContext(t.Context(), `
		SELECT attachment_state, attachment_skip_reason
		FROM attachments WHERE source_attachment_id = 'beeper:mxc://beeper.local/photo1'
	`).Scan(&state, &reason))
	assert.Equal(string(attachmentpolicy.StateSkipped), state)
	assert.Equal(string(attachmentpolicy.SkipParticipantThreshold), reason)

	f.resetRequests()
	summary, err = imp.BackfillMedia(t.Context(), opts)
	require.NoError(err)
	assert.Zero(summary.AttachmentsSkipped, "unchanged exclusions are not newly processed")
	assert.Empty(f.requests(), "an unchanged fully policy-excluded backfill must remain local")
}

// mediaGroupChat is a group chat whose search listing truncates the roster:
// only two of its members appear there, so the participant rows the archive
// accumulates undercount the chat until a detail fetch succeeds.
func mediaGroupChat(members int) *fakeChat {
	chat := mediaChat()
	chat.Type = "group"
	chat.Participants = chat.Participants[:1]
	for i := range members - 1 {
		chat.Participants = append(chat.Participants, map[string]any{
			"id": "@signal_member" + strconv.Itoa(i) + ":beeper.local", "fullName": "Member " + strconv.Itoa(i),
		})
	}
	chat.ParticipantsTruncated = true
	chat.ParticipantListingLimit = 2
	return chat
}

func assetRequests(f *fakeBeeper) []string {
	var served []string
	for _, req := range f.requests() {
		if strings.Contains(req, "/v1/assets/serve") {
			served = append(served, req)
		}
	}
	return served
}

// TestMediaPolicyArchivesAuthoritativeParticipantTotal covers a truncated
// listing whose detail fetch fails: sync weighs the total Beeper reports, so
// the archive has to carry that total too — otherwise the backfill sees only
// the few participant rows that were persisted and downloads exactly what the
// participant limit excluded.
func TestMediaPolicyArchivesAuthoritativeParticipantTotal(t *testing.T) {
	for _, total := range []int{4, 8} {
		t.Run(fmt.Sprintf("total=%d", total), func(t *testing.T) {
			t.Parallel()
			require := require.New(t)
			assert := assert.New(t)
			f := newFakeBeeper(t)
			chat := mediaGroupChat(total)
			f.addChat(chat)
			f.setChatGetFailure(chat.ID, true)
			f.setAsset("mxc://beeper.local/photo1", []byte("group photo"))
			imp, st, done := newTestImporter(t, f)
			defer done()
			opts := mediaImportOptions(t)
			opts.MediaPolicy = attachmentpolicy.Policy{MaxParticipants: 5}

			_, err := imp.Import(t.Context(), opts)
			var partial *PartialSyncError
			require.ErrorAs(err, &partial)
			require.Positive(partial.FetchErrors)
			var state, reason string
			require.NoError(st.DB().QueryRowContext(t.Context(), `
		SELECT attachment_state, COALESCE(attachment_skip_reason, '')
		FROM attachments WHERE source_attachment_id = 'beeper:mxc://beeper.local/photo1'
	`).Scan(&state, &reason))
			var messageID int64
			require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT message_id FROM attachments`).Scan(&messageID))
			membership, err := st.AttachmentConversationMembership(messageID)
			require.NoError(err)
			assert.Equal(total, membership.Conversation.ParticipantCount,
				"the archive carries the total sync weighed, not the truncated participant rows")
			assert.False(membership.RosterArchived, "an incomplete membership refresh remains pending")
			if total == 4 {
				assert.Len(assetRequests(f), 1)
				assert.Equal(string(attachmentpolicy.StateStored), state)
			} else {
				assert.Empty(assetRequests(f), "the reported total excludes the chat's media")
				assert.Equal(string(attachmentpolicy.StateSkipped), state)
				assert.Equal(string(attachmentpolicy.SkipParticipantThreshold), reason)

				f.resetRequests()
				summary, err := imp.BackfillMedia(t.Context(), opts)
				require.NoError(err)
				assert.Zero(summary.AttachmentsDownloaded)
				assert.Empty(assetRequests(f), "the backfill must not re-admit on the smaller stored roster")
				require.NoError(st.DB().QueryRowContext(t.Context(), `
		SELECT attachment_state FROM attachments WHERE source_attachment_id = 'beeper:mxc://beeper.local/photo1'
	`).Scan(&state))
				assert.Equal(string(attachmentpolicy.StateSkipped), state)
			}
		})
	}
}

// TestMediaPolicyFailsClosedWithoutParticipantTotal covers the same truncated
// listing when Beeper reports no total either: the roster is unresolved, so
// sync and backfill fail closed until a detail fetch reads it, and then the
// real size decides.
func TestMediaPolicyFailsClosedWithoutParticipantTotal(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := newFakeBeeper(t)
	chat := mediaGroupChat(4)
	chat.ParticipantsTotalUnknown = true
	f.addChat(chat)
	f.setChatGetFailure(chat.ID, true)
	f.setAsset("mxc://beeper.local/photo1", []byte("group photo"))
	imp, st, done := newTestImporter(t, f)
	defer done()
	opts := mediaImportOptions(t)
	opts.MediaPolicy = attachmentpolicy.Policy{MaxParticipants: 5}
	attachmentState := func() string {
		var state string
		require.NoError(st.DB().QueryRowContext(t.Context(), `
			SELECT attachment_state FROM attachments WHERE source_attachment_id = 'beeper:mxc://beeper.local/photo1'
		`).Scan(&state))
		return state
	}

	_, err := imp.Import(t.Context(), opts)
	var partial *PartialSyncError
	require.ErrorAs(err, &partial)
	require.Positive(partial.FetchErrors)
	assert.Empty(assetRequests(f), "an unresolved roster must not read as a chat under the limit")
	assert.Equal(string(attachmentpolicy.StateSkipped), attachmentState())
	var messageID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT message_id FROM attachments`).Scan(&messageID))
	membership, err := st.AttachmentConversationMembership(messageID)
	require.NoError(err)
	assert.False(membership.RosterArchived, "no total and no complete list leaves the roster unresolved")

	f.resetRequests()
	summary, err := imp.BackfillMedia(t.Context(), opts)
	require.NoError(err)
	assert.Zero(summary.AttachmentsDownloaded)
	assert.Empty(assetRequests(f), "the backfill stays closed while the roster is unresolved")

	// A detail fetch that succeeds reads the whole roster; the chat is under
	// the limit, so the run that resolves it releases the deferred download.
	f.setChatGetFailure(chat.ID, false)
	f.resetRequests()
	_, err = imp.Import(t.Context(), ImportOptions{
		AccountID: opts.AccountID, AttachmentsDir: opts.AttachmentsDir, MediaPolicy: opts.MediaPolicy, Full: true,
	})
	require.NoError(err)
	membership, err = st.AttachmentConversationMembership(messageID)
	require.NoError(err)
	assert.True(membership.RosterArchived)
	assert.Equal(4, membership.Conversation.ParticipantCount)
	assert.Len(assetRequests(f), 1)
	assert.Equal(string(attachmentpolicy.StateStored), attachmentState())
}

// TestBackfillMediaFailsClosedOnConversationWithoutArchivedRoster covers a
// chat archived before rosters were recorded: its participant rows are all
// the archive holds, and they may undercount a membership over the limit, so
// the backfill must not download on them. A sync that visits the chat archives
// the roster and the next backfill decides on it.
func TestBackfillMediaFailsClosedOnConversationWithoutArchivedRoster(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := newFakeBeeper(t)
	f.addChat(mediaChat())
	imp, st, done := newTestImporter(t, f)
	defer done()
	opts := mediaImportOptions(t)
	// Asset missing: the sync leaves a pending marker.
	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)
	var conversationID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT id FROM conversations WHERE source_conversation_id = ?`), "!media:beeper.local").Scan(&conversationID))
	require.NoError(st.SetConversationMetadata(conversationID, sql.NullString{}),
		"drop the archived roster to model a conversation synced before rosters were recorded")
	f.setAsset("mxc://beeper.local/photo1", []byte("hello bytes"))
	attachmentState := func() string {
		var state string
		require.NoError(st.DB().QueryRowContext(t.Context(), `
			SELECT attachment_state FROM attachments WHERE source_attachment_id = 'beeper:mxc://beeper.local/photo1'
		`).Scan(&state))
		return state
	}

	opts.MediaPolicy = attachmentpolicy.Policy{MaxParticipants: 5}
	f.resetRequests()
	summary, err := imp.BackfillMedia(t.Context(), opts)
	require.NoError(err)
	assert.Zero(summary.AttachmentsDownloaded)
	assert.EqualValues(1, summary.AttachmentsSkipped)
	assert.Empty(assetRequests(f), "two observed participants are not a roster the limit may admit on")
	assert.Equal(string(attachmentpolicy.StateSkipped), attachmentState())

	// A sync that visits the chat archives its roster; the chat is under the
	// limit, so the deferred download is released.
	f.resetRequests()
	_, err = imp.Import(t.Context(), ImportOptions{
		AccountID: opts.AccountID, AttachmentsDir: opts.AttachmentsDir, MediaPolicy: opts.MediaPolicy, Full: true,
	})
	require.NoError(err)
	_, err = imp.BackfillMedia(t.Context(), opts)
	require.NoError(err)
	assert.Equal(string(attachmentpolicy.StateStored), attachmentState())
	assert.NotEmpty(assetRequests(f))
}

// TestBackfillMediaRefreshesLegacyConversationTypeForDirectScope covers an
// archive typed before rooms mapped to channels: the stored group_chat would
// pass a direct-scope policy, so the backfill re-reads each chat's type from
// the source before evaluating, corrects the archive, and excludes the room's
// media. A chat it cannot re-read stays pending, and a genuine direct chat
// still downloads.
func TestBackfillMediaRefreshesLegacyConversationTypeForDirectScope(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := newFakeBeeper(t)
	room := mediaChat()
	room.Type = "room"
	f.addChat(room)
	dm := mediaChat()
	dm.ID = "!dm:beeper.local"
	dm.Msgs[0].ID = "p1"
	dm.Msgs[0].Attachments[0]["id"] = "mxc://beeper.local/photo2"
	f.addChat(dm)
	imp, st, done := newTestImporter(t, f)
	defer done()
	opts := mediaImportOptions(t)
	// Assets missing: the sync leaves pending markers.
	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)
	// Model an archive written before rooms mapped to channels.
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(
		`UPDATE conversations SET conversation_type = 'group_chat' WHERE source_conversation_id = ?`,
	), room.ID)
	require.NoError(err)
	f.setAsset("mxc://beeper.local/photo1", []byte("room bytes"))
	f.setAsset("mxc://beeper.local/photo2", []byte("dm bytes"))
	opts.MediaPolicy = attachmentpolicy.Policy{Scope: attachmentpolicy.ScopeDirect}
	attachmentOutcome := func(sourceAttachmentID string) (state, reason string) {
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
			SELECT COALESCE(attachment_state, ''), COALESCE(attachment_skip_reason, '')
			FROM attachments WHERE source_attachment_id = ?
		`), sourceAttachmentID).Scan(&state, &reason))
		return state, reason
	}
	conversationTypeOf := func(chatID string) string {
		var conversationType string
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
			`SELECT conversation_type FROM conversations WHERE source_conversation_id = ?`,
		), chatID).Scan(&conversationType))
		return conversationType
	}

	// An unreadable chat cannot resolve its type, so its media stays pending.
	f.setChatGetFailure(room.ID, true)
	summary, err := imp.BackfillMedia(t.Context(), opts)
	require.NoError(err)
	assert.Positive(summary.Errors)
	state, _ := attachmentOutcome("beeper:mxc://beeper.local/photo1")
	assert.True(attachmentpolicy.RetryEligible(attachmentpolicy.DownloadState(state)),
		"a chat whose type cannot be re-read leaves its media retryable, got %q", state)
	assert.Equal("group_chat", conversationTypeOf(room.ID))
	state, _ = attachmentOutcome("beeper:mxc://beeper.local/photo2")
	assert.Equal(string(attachmentpolicy.StateStored), state, "the direct chat still downloads")

	f.setChatGetFailure(room.ID, false)
	f.resetRequests()
	summary, err = imp.BackfillMedia(t.Context(), opts)
	require.NoError(err)
	assert.Zero(summary.AttachmentsDownloaded)
	assert.Empty(assetRequests(f),
		"the stored group_chat type must not admit a room a direct-scope policy excludes")
	state, reason := attachmentOutcome("beeper:mxc://beeper.local/photo1")
	assert.Equal(string(attachmentpolicy.StateSkipped), state)
	assert.Equal(string(attachmentpolicy.SkipPolicyScope), reason)
	assert.Equal("channel", conversationTypeOf(room.ID),
		"the backfill archives the corrected type so purge and later runs read it")
}

func TestBackfillMediaVerifiesAnchorFirst(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	f := newFakeBeeper(t)
	f.addChat(mediaChat())
	// Asset missing: the sync leaves a pending marker.
	imp, _, done := newTestImporter(t, f)
	defer done()

	opts := mediaImportOptions(t)
	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)

	// Simulate a reinstall re-assigning message IDs: the backfill trusts
	// stored IDs, so it must abort like the main sync instead of attaching
	// some other message's media to archived rows.
	ch := f.chat("!media:beeper.local")
	for i := range ch.Msgs {
		ch.Msgs[i].Timestamp = ch.Msgs[i].Timestamp.Add(time.Hour)
	}
	f.setAsset("mxc://beeper.local/photo1", []byte("wrong install"))
	f.resetRequests()

	_, err = imp.BackfillMedia(t.Context(), ImportOptions{
		AccountID: "signal", AttachmentsDir: opts.AttachmentsDir,
	})
	require.Error(err)
	assert.Contains(err.Error(), "re-assigned")
	for _, req := range f.requests() {
		assert.NotContains(req, "/v1/assets/serve", "no media may be fetched after an anchor mismatch: %s", req)
	}
}

func TestBackfillMediaGoneMessageKeepsDownloadedRows(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	f := newFakeBeeper(t)
	ch := mediaChat()
	// Two attachments on one message: one downloadable, one missing.
	ch.Msgs[0].Attachments = append(ch.Msgs[0].Attachments, map[string]any{
		"id": "mxc://beeper.local/photo2", "type": "img", "mimeType": "image/png", "fileName": "gone.png",
	})
	addFillerMessages(ch, 5)
	f.addChat(ch)
	f.setAsset("mxc://beeper.local/photo1", []byte("archived bytes"))
	imp, st, done := newTestImporter(t, f)
	defer done()

	opts := mediaImportOptions(t)
	sum, err := imp.Import(t.Context(), opts)
	require.NoError(err)
	require.EqualValues(1, sum.AttachmentsDownloaded)
	require.EqualValues(1, sum.AttachmentsPending)

	// The source message disappears before the retry (other messages
	// remain): only the pending marker may be cleared — the downloaded
	// attachment is archived media — and a gone message is expected churn,
	// not an error.
	chat := f.chat("!media:beeper.local")
	chat.Msgs = chat.Msgs[1:] // drop p0, keep fillers
	bsum, err := imp.BackfillMedia(t.Context(), ImportOptions{
		AccountID: "signal", AttachmentsDir: opts.AttachmentsDir,
	})
	require.NoError(err)
	assert.EqualValues(0, bsum.Errors)

	var downloaded, markers int
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		`SELECT COUNT(*) FROM attachments WHERE content_hash IS NOT NULL AND content_hash != ''`).Scan(&downloaded))
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		`SELECT COUNT(*) FROM attachments WHERE content_hash IS NULL OR content_hash = ''`).Scan(&markers))
	assert.Equal(1, downloaded, "downloaded media must survive the marker cleanup")
	assert.Zero(markers)

	// The cleared marker must not be revisited by later backfills.
	bsum, err = imp.BackfillMedia(t.Context(), ImportOptions{
		AccountID: "signal", AttachmentsDir: opts.AttachmentsDir,
	})
	require.NoError(err)
	assert.EqualValues(0, bsum.MessagesProcessed)
}

func TestBackfillMediaDeletedMessageKeepsDownloadedRows(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	f := newFakeBeeper(t)
	ch := mediaChat()
	// Two photos on one message: the first downloads, the second stays pending.
	ch.Msgs[0].Attachments = append(ch.Msgs[0].Attachments, map[string]any{
		"id": "mxc://beeper.local/photo2", "type": "img", "mimeType": "image/png", "fileName": "second.png",
	})
	addFillerMessages(ch, 5)
	f.addChat(ch)
	f.setAsset("mxc://beeper.local/photo1", []byte("archived bytes"))
	imp, st, done := newTestImporter(t, f)
	defer done()

	opts := mediaImportOptions(t)
	sum, err := imp.Import(t.Context(), opts)
	require.NoError(err)
	require.EqualValues(1, sum.AttachmentsDownloaded)
	require.EqualValues(1, sum.AttachmentsPending)

	// Beeper still returns a deleted message, but with an empty attachment list.
	msg := &f.chat("!media:beeper.local").Msgs[0]
	msg.IsDeleted = true
	msg.Attachments = nil
	bsum, err := imp.BackfillMedia(t.Context(), ImportOptions{
		AccountID: "signal", AttachmentsDir: opts.AttachmentsDir,
	})
	require.NoError(err)
	assert.EqualValues(0, bsum.Errors)
	assert.EqualValues(0, bsum.AttachmentsPending)

	var messageID int64
	var deletedAt sql.NullTime
	var hasAttachments bool
	var attachmentCount int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT id, deleted_from_source_at, has_attachments, attachment_count
		FROM messages WHERE source_message_id = ?`), "p0").
		Scan(&messageID, &deletedAt, &hasAttachments, &attachmentCount))
	assert.True(deletedAt.Valid, "the message must be marked deleted at the source")
	assert.True(hasAttachments)
	assert.Equal(1, attachmentCount)

	refs, err := st.MessageBeeperAttachments(t.Context(), messageID)
	require.NoError(err)
	assert.Len(refs, 1, "only the pending photo is cleared")
	assert.NotEmpty(refs["beeper:mxc://beeper.local/photo1"].ContentHash, "the downloaded photo stays archived")

	// The cleared marker must not be revisited by later backfills.
	bsum, err = imp.BackfillMedia(t.Context(), ImportOptions{
		AccountID: "signal", AttachmentsDir: opts.AttachmentsDir,
	})
	require.NoError(err)
	assert.EqualValues(0, bsum.MessagesProcessed)
}

func TestImportMediaUnavailableIsTerminal(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	f := newFakeBeeper(t)
	f.addChat(mediaChat())
	f.setAssetError("mxc://beeper.local/photo1", http.StatusInternalServerError, expiredAssetBody)
	imp, st, done := newTestImporter(t, f)
	defer done()

	opts := mediaImportOptions(t)
	sum, err := imp.Import(t.Context(), opts)
	require.NoError(err)
	assert.EqualValues(1, sum.AttachmentsUnavailable)
	assert.EqualValues(0, sum.AttachmentsPending)
	assert.EqualValues(0, sum.AttachmentsSkipped)
	assert.EqualValues(0, sum.Errors)
	assert.Len(assetRequests(f), 1, "an expired asset costs one request")

	var state, reason, itemStatus string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT a.attachment_state, a.attachment_skip_reason
		FROM attachments a JOIN messages m ON m.id = a.message_id
		WHERE m.source_message_id = ?`), "p0").Scan(&state, &reason))
	assert.Equal(string(attachmentpolicy.StateUnavailable), state)
	assert.Equal(string(attachmentpolicy.SkipSourceUnavailable), reason)
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		`SELECT status FROM sync_run_items WHERE error_kind = 'beeper_media_unavailable'`).Scan(&itemStatus))
	assert.Equal(store.SyncRunItemStatusSkipped, itemStatus)

	// Neither a backfill nor a full re-import asks for it again.
	f.resetRequests()
	bsum, err := imp.BackfillMedia(t.Context(), ImportOptions{
		AccountID: "signal", AttachmentsDir: opts.AttachmentsDir,
	})
	require.NoError(err)
	assert.EqualValues(0, bsum.MessagesProcessed)
	_, err = imp.Import(t.Context(), ImportOptions{
		AccountID: "signal", AttachmentsDir: opts.AttachmentsDir, Full: true,
	})
	require.NoError(err)
	assert.Empty(assetRequests(f), "unavailable media must never be re-requested")
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT a.attachment_state FROM attachments a JOIN messages m ON m.id = a.message_id
		WHERE m.source_message_id = ?`), "p0").Scan(&state))
	assert.Equal(string(attachmentpolicy.StateUnavailable), state, "re-import keeps the terminal marker")
}

func TestImportBoundsRepeatedAssetAttemptsAcrossIncrementalAndReconcile(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	f := newFakeBeeper(t)
	ch := mediaChat()
	f.addChat(ch)
	imp, _, done := newTestImporter(t, f)
	defer done()

	opts := mediaImportOptions(t)
	opts.NoMedia = true
	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)

	newAsset := "mxc://beeper.local/repeated"
	ch = f.chat("!media:beeper.local")
	ch.Msgs = append(ch.Msgs, fakeMsg{
		ID: "p1", SortKey: 1, Timestamp: time.Now().Add(-time.Minute).UTC(),
		Type: "IMAGE", SenderID: "@signal_ann:beeper.local", SenderName: "Ann",
		Attachments: []map[string]any{{
			"id": newAsset, "type": "img", "mimeType": "image/png", "fileName": "repeated.png", "fileSize": 11,
		}},
	})
	ch.LastActivity = ch.Msgs[len(ch.Msgs)-1].Timestamp
	f.setAssetError(newAsset, http.StatusInternalServerError, `{"message":"temporary failure"}`)
	opts.NoMedia = false

	sum, err := imp.Import(t.Context(), opts)
	require.NoError(err)
	assert.EqualValues(1, sum.AttachmentsPending)
	assert.EqualValues(1, sum.Errors)
	assert.Len(assetRequests(f), 3, "the incremental and reconcile passes share one retry budget")
}

func TestImportReconcileRetriesPendingMediaOnUnchangedMessage(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	f := newFakeBeeper(t)
	ch := mediaChat()
	ch.Msgs[0].Timestamp = time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	ch.LastActivity = ch.Msgs[0].Timestamp
	f.addChat(ch)
	f.setAssetError("mxc://beeper.local/photo1", http.StatusInternalServerError, `{"message":"temporary failure"}`)
	imp, _, done := newTestImporter(t, f)
	defer done()

	opts := mediaImportOptions(t)
	first, err := imp.Import(t.Context(), opts)
	require.NoError(err)
	assert.EqualValues(1, first.AttachmentsPending)

	// The message itself is unchanged, but its media still needs a download.
	f.setAsset("mxc://beeper.local/photo1", []byte("PNGDATA-xyz"))
	retried, err := imp.Import(t.Context(), opts)
	require.NoError(err)
	assert.EqualValues(1, retried.AttachmentsDownloaded)
	assert.EqualValues(1, retried.MessagesUpdated)

	// Once the media is stored, the unchanged message is left alone.
	f.resetRequests()
	settled, err := imp.Import(t.Context(), opts)
	require.NoError(err)
	assert.Zero(settled.MessagesUpdated)
	assert.EqualValues(1, settled.MessagesUnchanged)
	assert.Empty(assetRequests(f))
}

func TestImportNoMediaEditClearsRemovedAttachments(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	f := newFakeBeeper(t)
	ch := mediaChat()
	ch.Msgs[0].Timestamp = time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	ch.LastActivity = ch.Msgs[0].Timestamp
	f.addChat(ch)
	f.setAsset("mxc://beeper.local/photo1", []byte("PNGDATA-xyz"))
	imp, st, done := newTestImporter(t, f)
	defer done()

	opts := mediaImportOptions(t)
	first, err := imp.Import(t.Context(), opts)
	require.NoError(err)
	require.EqualValues(1, first.AttachmentsDownloaded)

	// The sender edits the photo away; a --no-media run sees the edit.
	msg := &f.chat("!media:beeper.local").Msgs[0]
	msg.Type = ""
	msg.Text = "photo removed"
	msg.Attachments = nil
	noMedia := opts
	noMedia.NoMedia = true
	_, err = imp.Import(t.Context(), noMedia)
	require.NoError(err)

	var rows int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COUNT(*) FROM attachments a
		JOIN messages m ON m.id = a.message_id
		WHERE m.source_message_id = ?`), "p0").Scan(&rows))
	assert.Zero(rows, "the removed attachment must not outlive the edit")
}

func TestImportReconcileRetriesFailedAttachmentCleanup(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	f := newFakeBeeper(t)
	ch := mediaChat()
	ch.Msgs[0].Timestamp = time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	ch.LastActivity = ch.Msgs[0].Timestamp
	f.addChat(ch)
	f.setAsset("mxc://beeper.local/photo1", []byte("PNGDATA-xyz"))
	imp, st, done := newTestImporter(t, f)
	defer done()

	opts := mediaImportOptions(t)
	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)

	// The photo is edited away, but clearing its row fails.
	msg := &f.chat("!media:beeper.local").Msgs[0]
	msg.Type = ""
	msg.Text = "photo removed"
	msg.Attachments = nil
	release := failWrites(t, st, "attachments", "DELETE")
	failed, err := imp.Import(t.Context(), opts)
	require.NoError(err)
	assert.Positive(failed.Errors)
	release()

	// The message is unchanged since then, so only its unfinished cleanup
	// brings the re-check back to it.
	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)
	var rows int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COUNT(*) FROM attachments a
		JOIN messages m ON m.id = a.message_id
		WHERE m.source_message_id = ?`), "p0").Scan(&rows))
	assert.Zero(rows)
}

func TestImportReconcileDownloadsMediaAfterSizeCapRises(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	f := newFakeBeeper(t)
	ch := mediaChat()
	ch.Msgs[0].Timestamp = time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	ch.LastActivity = ch.Msgs[0].Timestamp
	f.addChat(ch)
	f.setAsset("mxc://beeper.local/photo1", []byte("PNGDATA-xyz"))
	imp, _, done := newTestImporter(t, f)
	defer done()

	opts := mediaImportOptions(t)
	capped := opts
	capped.MaxMediaBytes = 5
	first, err := imp.Import(t.Context(), capped)
	require.NoError(err)
	require.EqualValues(1, first.AttachmentsSkipped)

	// The message is unchanged, but the raised cap now allows its media.
	raised, err := imp.Import(t.Context(), opts)
	require.NoError(err)
	assert.EqualValues(1, raised.AttachmentsDownloaded)

	settled, err := imp.Import(t.Context(), capped)
	require.NoError(err)
	assert.EqualValues(1, settled.MessagesUnchanged, "stored media stays settled under any cap")
}

func TestBackfillMediaDefinitiveLossKeepsUnavailableRow(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	f := newFakeBeeper(t)
	ch := mediaChat()
	// A recent message: definitive loss is terminal on the first miss,
	// with no age or repeat requirement.
	ch.Msgs[0].Timestamp = time.Now().Add(-24 * time.Hour).UTC().Truncate(time.Second)
	ch.Msgs[0].Attachments = append(ch.Msgs[0].Attachments, map[string]any{
		"id": "mxc://beeper.local/photo2", "type": "img", "mimeType": "image/png", "fileName": "later.png",
	})
	addFillerMessages(ch, 5)
	f.addChat(ch)
	f.setAssetError("mxc://beeper.local/photo1", http.StatusInternalServerError, expiredAssetBody)
	imp, st, done := newTestImporter(t, f)
	defer done()

	opts := mediaImportOptions(t)
	sum, err := imp.Import(t.Context(), opts)
	require.NoError(err)
	require.EqualValues(1, sum.AttachmentsUnavailable)
	require.EqualValues(1, sum.AttachmentsPending)

	chat := f.chat("!media:beeper.local")
	chat.Msgs = chat.Msgs[1:]
	_, err = imp.BackfillMedia(t.Context(), ImportOptions{
		AccountID: "signal", AttachmentsDir: opts.AttachmentsDir,
	})
	require.NoError(err)

	rows, err := st.DB().QueryContext(t.Context(), `SELECT source_attachment_id, COALESCE(attachment_state, '') FROM attachments`)
	require.NoError(err)
	defer func() { _ = rows.Close() }()
	got := map[string]string{}
	for rows.Next() {
		var id, state string
		require.NoError(rows.Scan(&id, &state))
		got[id] = state
	}
	require.NoError(rows.Err())
	assert.Equal(map[string]string{
		"beeper:mxc://beeper.local/photo1": string(attachmentpolicy.StateUnavailable),
	}, got, "the retryable marker is cleared; the terminal record stays")
}

func TestBackfillMediaRearmsLostAnchor(t *testing.T) {
	t.Parallel()
	require := require.New(t)

	f := newFakeBeeper(t)
	ch := mediaChat()
	// A newer plain message becomes the anchor, distinct from the media message.
	ch.Msgs = append(ch.Msgs, fakeMsg{
		ID: "p1", SortKey: 1, Timestamp: ch.Msgs[0].Timestamp.Add(time.Minute),
		Text: "anchor me", SenderID: "@signal_ann:beeper.local", SenderName: "Ann",
	})
	ch.LastActivity = ch.Msgs[len(ch.Msgs)-1].Timestamp
	f.addChat(ch)
	f.setAsset("mxc://beeper.local/photo1", []byte("bytes"))
	imp, st, done := newTestImporter(t, f)
	defer done()

	opts := mediaImportOptions(t)
	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)

	// The anchor message is deleted (chat alive). The media run soft-clears
	// it and — becoming the newest completed baseline — must re-arm before
	// persisting, or every later run would start unguarded.
	chat := f.chat("!media:beeper.local")
	chat.Msgs = chat.Msgs[:1] // drop p1, keep p0
	_, err = imp.BackfillMedia(t.Context(), ImportOptions{
		AccountID: "signal", AttachmentsDir: opts.AttachmentsDir,
	})
	require.NoError(err)

	src, err := st.GetOrCreateSource("beeper", "signal")
	require.NoError(err)
	run, err := st.GetLastSuccessfulSync(src.ID)
	require.NoError(err)
	state, err := LoadSyncState(run.CursorAfter.String)
	require.NoError(err)
	require.NotEmpty(state.Anchors, "media runs must not persist a disarmed reinstall guard")
	require.Equal("p0", state.Anchors[0].MessageID)
}

func TestMediaTypeOf(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	cases := []struct {
		name string
		att  Attachment
		want string
	}{
		{"image", Attachment{Type: beeperAttachmentTypeImage}, "image"},
		{"video", Attachment{Type: "video"}, "video"},
		{"audio", Attachment{Type: "audio"}, "audio"},
		{"unknown type", Attachment{Type: "something"}, "document"},
		// Flags outrank the base type: a sticker served as img is a sticker.
		{"sticker wins over img", Attachment{Type: beeperAttachmentTypeImage, IsSticker: true}, "sticker"},
		{"gif wins over video", Attachment{Type: "video", IsGif: true}, "gif"},
		{"voice note wins over audio", Attachment{Type: "audio", IsVoiceNote: true}, "voice_note"},
	}
	for _, tc := range cases {
		assert.Equal(tc.want, mediaTypeOf(&tc.att), tc.name)
	}

	assert.Equal("mxc://x/1", assetRef(&Attachment{ID: "mxc://x/1", SrcURL: "http://y"}))
	assert.Equal("http://y", assetRef(&Attachment{SrcURL: "http://y"}), "srcURL is the fallback when the asset ID is empty")
	assert.Empty(assetRef(&Attachment{}))
}

// TestAssetNotFoundBecomesTerminalOnlyOnConfirmedRepeat runs the not-found
// policy against a real store: a not-found costs one request and leaves a
// retryable marker, and it becomes terminal only for an old message whose
// not-found repeats on a separate, later run.
func TestAssetNotFoundBecomesTerminalOnlyOnConfirmedRepeat(t *testing.T) {
	t.Parallel()
	const assetURL = "mxc://beeper.local/photo1"
	oldTimestamp := func() time.Time { return time.Now().Add(-assetNotFoundMaxAge - time.Hour).UTC() }

	t.Run("old message: first miss retryable, confirming repeat on a separate call goes terminal", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		f := newFakeBeeper(t)
		ch := mediaChat()
		ch.Msgs[0].Timestamp = oldTimestamp()
		ch.LastActivity = ch.Msgs[0].Timestamp
		f.addChat(ch)
		f.setAssetError(assetURL, http.StatusBadGateway, "Media not found")
		imp, st, done := newTestImporter(t, f)
		defer done()
		opts := mediaImportOptions(t)

		sum, err := imp.Import(t.Context(), opts)
		require.NoError(err)
		assert.Len(assetRequests(f), 1, "a not-found costs one request, not maxAssetAttempts")
		var state, reason string
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT attachment_state, attachment_skip_reason FROM attachments`).Scan(&state, &reason))
		assert.Equal(string(attachmentpolicy.StateFailed), state)
		assert.Equal(string(attachmentpolicy.SkipSourceUnavailable), reason)
		assert.Zero(sum.AttachmentsUnavailable, "a first miss is not yet terminal")
		assert.EqualValues(1, sum.AttachmentsPending)

		f.resetRequests()
		opts.Full = true
		sum, err = imp.Import(t.Context(), opts)
		require.NoError(err)
		assert.Len(assetRequests(f), 1, "the confirming repeat still costs only one request")
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT attachment_state, attachment_skip_reason FROM attachments`).Scan(&state, &reason))
		assert.Equal(string(attachmentpolicy.StateUnavailable), state, "a repeat on a separate, later run goes terminal")
		assert.Equal(string(attachmentpolicy.SkipSourceUnavailable), reason)
		assert.EqualValues(1, sum.AttachmentsUnavailable)
	})

	t.Run("a single miss recovers if the asset becomes available on the next run", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		f := newFakeBeeper(t)
		ch := mediaChat()
		ch.Msgs[0].Timestamp = oldTimestamp()
		ch.LastActivity = ch.Msgs[0].Timestamp
		f.addChat(ch)
		f.setAssetError(assetURL, http.StatusBadGateway, "Media not found")
		imp, st, done := newTestImporter(t, f)
		defer done()
		opts := mediaImportOptions(t)

		sum, err := imp.Import(t.Context(), opts)
		require.NoError(err)
		assert.Zero(sum.AttachmentsUnavailable)

		f.setAsset(assetURL, []byte("recovered bytes"))
		f.resetRequests()
		bsum, err := imp.BackfillMedia(t.Context(), opts)
		require.NoError(err)
		assert.EqualValues(1, bsum.AttachmentsDownloaded)
		assert.Zero(bsum.AttachmentsUnavailable)
		var state string
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT attachment_state FROM attachments`).Scan(&state))
		assert.Equal(string(attachmentpolicy.StateStored), state)
	})

	t.Run("a different error between two not-founds resets the repeat", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		f := newFakeBeeper(t)
		ch := mediaChat()
		ch.Msgs[0].Timestamp = oldTimestamp()
		ch.LastActivity = ch.Msgs[0].Timestamp
		f.addChat(ch)
		f.setAssetError(assetURL, http.StatusBadGateway, "Media not found")
		imp, st, done := newTestImporter(t, f)
		defer done()
		imp.client.retryAfterMax = time.Millisecond
		opts := mediaImportOptions(t)

		_, err := imp.Import(t.Context(), opts)
		require.NoError(err)

		f.setAssetError(assetURL, http.StatusBadGateway, "upstream timeout")
		f.resetRequests()
		opts.Full = true
		sum, err := imp.Import(t.Context(), opts)
		require.NoError(err)
		assert.Zero(sum.AttachmentsUnavailable)
		var reason string
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT attachment_skip_reason FROM attachments`).Scan(&reason))
		assert.Equal(string(attachmentpolicy.SkipFetchFailure), reason, "the generic failure replaces the provisional not-found marker")

		f.setAssetError(assetURL, http.StatusBadGateway, "Media not found")
		f.resetRequests()
		sum, err = imp.Import(t.Context(), opts)
		require.NoError(err)
		assert.Zero(sum.AttachmentsUnavailable, "the intervening generic failure means this not-found is a first sighting again")
		var state string
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT attachment_state, attachment_skip_reason FROM attachments`).Scan(&state, &reason))
		assert.Equal(string(attachmentpolicy.StateFailed), state)
		assert.Equal(string(attachmentpolicy.SkipSourceUnavailable), reason)
	})

	t.Run("a --no-media deferral between the two misses does not reset the marker", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		f := newFakeBeeper(t)
		ch := mediaChat()
		ch.Msgs[0].Timestamp = oldTimestamp()
		ch.LastActivity = ch.Msgs[0].Timestamp
		f.addChat(ch)
		f.setAssetError(assetURL, http.StatusBadGateway, "Media not found")
		imp, st, done := newTestImporter(t, f)
		defer done()
		opts := mediaImportOptions(t)

		_, err := imp.Import(t.Context(), opts)
		require.NoError(err)
		var state, reason string
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT attachment_state, attachment_skip_reason FROM attachments`).Scan(&state, &reason))
		require.Equal(string(attachmentpolicy.StateFailed), state)
		require.Equal(string(attachmentpolicy.SkipSourceUnavailable), reason)

		noMediaOpts := opts
		noMediaOpts.Full = true
		noMediaOpts.NoMedia = true
		f.resetRequests()
		_, err = imp.Import(t.Context(), noMediaOpts)
		require.NoError(err)
		assert.Empty(assetRequests(f), "a --no-media run never fetches")
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT attachment_state, attachment_skip_reason FROM attachments`).Scan(&state, &reason))
		assert.Equal(string(attachmentpolicy.StateFailed), state, "the deferral must not reset the provisional marker to bare pending")
		assert.Equal(string(attachmentpolicy.SkipSourceUnavailable), reason)

		opts.Full = true
		sum, err := imp.Import(t.Context(), opts)
		require.NoError(err)
		assert.EqualValues(1, sum.AttachmentsUnavailable, "the marker the deferral preserved still confirms on the next real run")
	})
}

// TestIsConfirmedAssetNotFound covers the previous-marker and age checks.
func TestIsConfirmedAssetNotFound(t *testing.T) {
	t.Parallel()
	now := time.Now()
	old := now.Add(-assetNotFoundMaxAge - time.Hour)
	young := now.Add(-assetNotFoundMaxAge + time.Hour)
	provisional := store.AttachmentRef{State: attachmentpolicy.StateFailed, SkipReason: attachmentpolicy.SkipSourceUnavailable}

	tests := []struct {
		name      string
		previous  store.AttachmentRef
		timestamp time.Time
		want      bool
	}{
		{
			name:      "no previous marker at all",
			previous:  store.AttachmentRef{},
			timestamp: old,
		},
		{
			name:      "previous was never confirmed-eligible: still pending",
			previous:  store.AttachmentRef{State: attachmentpolicy.StatePending},
			timestamp: old,
		},
		{
			name:      "previous failed for an unrelated reason",
			previous:  store.AttachmentRef{State: attachmentpolicy.StateFailed, SkipReason: attachmentpolicy.SkipFetchFailure},
			timestamp: old,
		},
		{
			name:      "message timestamp is missing",
			previous:  provisional,
			timestamp: time.Time{},
		},
		{
			name:      "message is younger than the age cutoff",
			previous:  provisional,
			timestamp: young,
		},
		{
			name:      "old message, provisional previous miss: confirmed",
			previous:  provisional,
			timestamp: old,
			want:      true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isConfirmedAssetNotFound(tt.previous, tt.timestamp, now))
		})
	}
}
