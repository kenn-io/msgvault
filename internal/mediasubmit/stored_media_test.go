package mediasubmit

import (
	"context"
	"database/sql"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/attachmentstore"
	"go.kenn.io/msgvault/internal/beeper"
	"go.kenn.io/msgvault/internal/beeper/desktop"
	"go.kenn.io/msgvault/internal/docbankmedia"
	"go.kenn.io/msgvault/internal/export"
	"go.kenn.io/msgvault/internal/mediadelivery"
	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/sqliteutil"
	"go.kenn.io/msgvault/internal/store"
	docbankstore "go.kenn.io/msgvault/internal/store/docbank"
	"go.kenn.io/msgvault/internal/store/packcatalog"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/beepertest"
	"go.kenn.io/msgvault/internal/whatsapp"
)

func TestStoredMediaNonAudioProbe(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"missing", "no-blob-store", "unread-tail"} {
		t.Run(mode, func(t *testing.T) {
			require, assert := require.New(t), assert.New(t)
			world := importVoiceChat(t)
			data := []byte("%PDF-1.7\n" + strings.Repeat("x", 1024))
			hash := addStoredMediaSource(t.Context(), t, world, "gmail", "test@example.com", "document", data,
				"report.pdf", "application/pdf", "", store.AttachmentRoleStandalone, "", nil, "part", "part")
			path := filepath.Join(world.dir, hash[:2], hash)
			switch mode {
			case "missing":
				require.NoError(os.Remove(path))
			case "unread-tail":
				// A changed tail would fail CAS verification if discovery drained the PDF.
				data[len(data)-1] = 'y'
				require.NoError(os.WriteFile(path, data, 0o600))
			}
			worker := NewMediaSubmitter(world.st, world.blobs, nil, "non-audio", world.dir).WithASRProfile("asr")
			if mode == "no-blob-store" {
				worker.blobs = nil
			}
			for range 2 {
				runPasses(t, worker, 1)
				assert.Empty(occurrenceRows(t, world.st, "non-audio"))
				assert.Empty(deliveryRows(t, world.st, "non-audio"))
				_, ready, err := docbankstore.New(world.st).NextBeeperMediaOperation(t.Context(), "non-audio", time.Now().Add(time.Hour))
				require.NoError(err)
				assert.False(ready)
				require.NoError(world.st.UnregisterAttachmentChangeConsumer(t.Context(), docbankstore.BeeperMediaAttachmentConsumerKey))
			}
		})
	}
}

func TestStoredMediaUnhintedAudioHeaderRecovery(t *testing.T) {
	t.Parallel()
	require, assert := require.New(t), assert.New(t)
	world := importVoiceChat(t)
	wav := syntheticWAV(800, 71)
	hash := addStoredMediaSource(t.Context(), t, world, "gmail", "test@example.com", "unhinted-audio", wav,
		"attachment.bin", "application/octet-stream", "", store.AttachmentRoleStandalone, "", nil, "part", "part")
	path := filepath.Join(world.dir, hash[:2], hash)
	corrupt := append([]byte(nil), wav...)
	corrupt[0] ^= 1
	require.NoError(os.WriteFile(path, corrupt, 0o600))
	docbank := newFakeDocbank(t)
	server := newTestDocbankServer(t, docbank)
	defer server.Close()
	destination := "unhinted-header"
	worker := world.submitter(t, server, destination).WithASRProfile("asr")
	runPasses(t, worker, 1)
	assert.Empty(occurrenceRows(t, world.st, destination))
	assert.Empty(deliveryRows(t, world.st, destination))

	require.NoError(os.WriteFile(path, wav, 0o600))
	scan, err := docbankstore.New(world.st).LoadBeeperMediaScan(t.Context(), destination)
	require.NoError(err)
	due := scan
	due.NextFullScanAt = time.Now().UTC().Add(-time.Hour)
	changed, err := docbankstore.New(world.st).AdvanceBeeperMediaScan(t.Context(), destination, scan, due)
	require.NoError(err)
	require.True(changed)
	runPasses(t, worker, 4)
	docbank.mu.Lock()
	assert.Equal([][]byte{wav}, docbank.uploads)
	docbank.mu.Unlock()
	deliveries := deliveryRows(t, world.st, destination)
	require.Len(deliveries, 1)
	assert.Equal("done", deliveries[0].Phase)
}

func TestStoredMediaUsesMessageTimestampWithoutRawRead(t *testing.T) {
	t.Parallel()
	require, assert := require.New(t), assert.New(t)
	testutil.SkipIfPostgres(t, "SQLite authorizer detects unnecessary MIME reads")
	world := importVoiceChat(t)
	for _, provider := range []string{"gmail", "imap", "mbox"} {
		addStoredMediaSource(t.Context(), t, world, provider, "test@example.com", provider, syntheticWAV(800, 77),
			"voice.wav", "audio/wav", "", store.AttachmentRoleStandalone, "",
			[]byte("Date: Tue, 10 Feb 2026 11:12:13 +0000\r\n\r\nmessage"), "part", "part")
	}
	_, err := world.st.DB().ExecContext(t.Context(), world.st.Rebind(`UPDATE messages SET sent_at = ?`),
		time.Date(2026, 2, 10, 11, 12, 13, 0, time.UTC))
	require.NoError(err)
	world.st.DB().SetMaxOpenConns(1)
	conn, err := world.st.DB().Conn(t.Context())
	require.NoError(err)
	require.NoError(conn.Raw(func(driverConn any) error {
		sqliteConn, ok := sqliteutil.SQLiteConnection(driverConn)
		require.True(ok)
		sqliteConn.RegisterAuthorizer(func(action int, table, _, _ string) int {
			if action == sqlite3.SQLITE_READ && table == "message_raw" {
				return sqlite3.SQLITE_DENY
			}
			return sqlite3.SQLITE_OK
		})
		return nil
	}))
	require.NoError(conn.Close())
	docbank := newFakeDocbank(t)
	server := newTestDocbankServer(t, docbank)
	defer server.Close()
	runPasses(t, world.submitter(t, server, "timestamps").WithASRProfile("asr"), 10)
	docbank.mu.Lock()
	defer docbank.mu.Unlock()
	require.Len(docbank.occurrences, 3)
	for _, occurrence := range docbank.occurrences {
		assert.Equal("2026-02-10T11:12:13Z", occurrence.Message.Normalized)
	}
	require.Len(deliveryRows(t, world.st, "timestamps"), 1)
	assert.Equal("done", deliveryRows(t, world.st, "timestamps")[0].Phase)
}

func TestBeeperMediaMissingPartStaysVisible(t *testing.T) {
	t.Parallel()
	require, assert := require.New(t), assert.New(t)
	world := importVoiceChat(t, voiceSpec{id: "missing-part", asset: "mxc://beeper.local/part",
		mime: "audio/wav", fileName: "voice.wav", data: syntheticWAV(800, 78)})
	_, err := world.st.DB().ExecContext(t.Context(), `UPDATE attachments SET source_part_key = NULL, source_attachment_id = NULL`)
	require.NoError(err)
	runPasses(t, NewMediaSubmitter(world.st, world.blobs, nil, "missing-part", world.dir), 1)
	rows := occurrenceRows(t, world.st, "missing-part")
	require.Len(rows, 1)
	assert.Equal("blocked", rows[0].State)
	assert.Equal("source_part_missing", rows[0].ErrorCode)
}

// addStoredMediaSource adds an importer-owned row around bytes already present
// in the test CAS. It intentionally leaves raw evidence optional.
func addStoredMediaSource(
	ctx context.Context,
	t *testing.T, world *mediaWorld, sourceType, identifier, messageID string,
	data []byte, filename, mimeType, mediaType string, role store.AttachmentRole,
	state attachmentpolicy.DownloadState, raw []byte, sourceAttachmentID, sourcePartKey string,
) string {
	t.Helper()
	source, err := world.st.GetOrCreateSourceContext(ctx, sourceType, identifier)
	require.NoError(t, err)
	conversation, err := world.st.EnsureConversation(t.Context(), source.ID, sourceType+"-thread", "Thread")
	require.NoError(t, err)
	message, err := world.st.UpsertMessageContext(ctx, &store.Message{ConversationID: conversation, SourceID: source.ID,
		SourceMessageID: messageID, MessageType: sourceType, SizeEstimate: int64(len(data))})
	require.NoError(t, err)
	if raw != nil {
		require.NoError(t, world.st.UpsertMessageRawWithFormatContext(ctx, message, raw, sourceType+"_raw"))
	}
	stored := &mime.Attachment{Filename: filename, ContentType: mimeType, Content: data}
	storagePath, err := export.StoreAttachmentFileIncludingEmpty(world.dir, stored)
	require.NoError(t, err)
	require.NoError(t, world.st.UpsertAttachmentRecord(t.Context(), message, store.AttachmentWrite{
		Filename: filename, MIMEType: mimeType, StoragePath: storagePath,
		ContentHash: stored.ContentHash, Size: int64(len(data)), SourceAttachmentID: sourceAttachmentID,
		SourcePartKey: sourcePartKey, MediaType: mediaType,
		State: state, Role: role, RoleSource: store.AttachmentRoleSourceImporterSemantics,
	}))
	return stored.ContentHash
}

func TestStoredMediaProviderMatrix(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	wav := syntheticWAV(800, 61)
	mp3 := syntheticMP3(4)
	world := importVoiceChat(t,
		voiceSpec{id: "beeper-supplied", asset: "mxc://beeper.local/supplied", mime: "audio/wav",
			fileName: "supplied.wav", transcript: "provider words", data: wav},
		voiceSpec{id: "beeper-asr", asset: "mxc://beeper.local/asr", mime: "audio/mp3",
			fileName: "asr.mp3", data: mp3})
	addStoredMediaSource(t.Context(), t, world, "whatsapp", "+15555550101", "3EB0-message-1", wav,
		"voice.bin", "application/octet-stream", "", store.AttachmentRoleStandalone, "", nil, "", "whatsapp:media")
	addStoredMediaSource(t.Context(), t, world, "facebook_messenger", "test.user@facebook.messenger", "message:fb-1", wav,
		"voice.wav", "audio/wav", "", store.AttachmentRoleUnknown, "", []byte("not json"),
		"attachments/audio-1.mp3", "fbmessenger:attachment:a602fedf39561086320b2483a3dfac563bc7453ea3e224bd5aea06e7c4d3f79e")
	addStoredMediaSource(t.Context(), t, world, "synctech_sms", "+15555550102", "mms:1", wav,
		"voice.wav", "", "", store.AttachmentRoleStandalone, "", nil, "", "synctech:mms:1")
	addStoredMediaSource(t.Context(), t, world, "slack", "T01:U01", "1712345678.000001", wav,
		"voice.wav", "audio/wav", "", store.AttachmentRoleStandalone, attachmentpolicy.StateStored, nil,
		"slack:F_FILE1", "slack:F_FILE1")
	addStoredMediaSource(t.Context(), t, world, "discord", "200", "401", wav,
		"voice.wav", "audio/wav", "", store.AttachmentRoleStandalone, attachmentpolicy.StateStored, nil,
		"discord:401", "discord:401")
	addStoredMediaSource(t.Context(), t, world, "google_voice", "+15555550103", "voicemail-1", mp3,
		"voicemail.mp3", "application/octet-stream", "", store.AttachmentRoleStandalone, attachmentpolicy.StateStored, nil,
		"gvoice:voicemail:audio", "gvoice:voicemail:audio")
	addStoredMediaSource(t.Context(), t, world, "future_provider", "future-account", "future-message", wav,
		"recording", "", "", store.AttachmentRoleStandalone, "", nil, "future:media:1", "future:media:1")

	docbank := newFakeDocbank(t)
	server := newTestDocbankServer(t, docbank)
	defer server.Close()
	runPasses(t, world.submitter(t, server, "stored-provider-matrix").WithASRProfile("configured-asr"), 40)

	rows := occurrenceRows(t, world.st, "stored-provider-matrix")
	require.Len(rows, 9)
	providers := make(map[string]string, len(rows))
	for _, row := range rows {
		assert.Equal("retained", row.State, row.MessageID)
		providers[row.MessageID] = row.SourceType
	}
	assert.Equal(map[string]string{
		"beeper-supplied": "beeper", "beeper-asr": "beeper", "3EB0-message-1": "whatsapp",
		"message:fb-1": "facebook_messenger", "mms:1": "synctech_sms", "1712345678.000001": "slack",
		"401": "discord", "voicemail-1": "google_voice", "future-message": "future_provider",
	}, providers)
	docbank.mu.Lock()
	assert.Len(docbank.uploads, 9)
	assert.Len(docbank.artifactOps, 1)
	assert.Equal([]string{"provider words"}, docbank.transcripts)
	profiles := make([]string, 0, len(docbank.processRequests))
	for _, request := range docbank.processRequests {
		profiles = append(profiles, request.Profile)
	}
	docbank.mu.Unlock()
	assert.GreaterOrEqual(len(profiles), 4)
	assert.Contains(profiles, "supplied-transcript")
	assert.Contains(profiles, "configured-asr")
}

func TestBeeperMediaProcessesStoredAudioAfterSourceMerge(t *testing.T) {
	t.Parallel()
	require, assert := require.New(t), assert.New(t)
	wav := syntheticWAV(800, 93)
	world := importVoiceChat(t, voiceSpec{
		id: "merged-voice", asset: "mxc://beeper.local/merged-voice", mime: "audio/wav",
		fileName: "voice.wav", transcript: "merged provider words", data: wav,
	})

	from, err := world.st.GetSourceByTypeAndIdentifier(t.Context(), "beeper", "signal")
	require.NoError(err)
	into, err := world.st.GetOrCreateSource("beeper", "signal-main")
	require.NoError(err)
	_, err = world.st.MergeSourcesContext(t.Context(), store.MergeSourcesRequest{
		FromSourceID: from.ID, IntoSourceID: into.ID,
	})
	require.NoError(err)

	var archivedMessageID string
	require.NoError(world.st.DB().QueryRowContext(t.Context(), world.st.Rebind(`
		SELECT source_message_id FROM messages WHERE source_id = ? AND message_type = 'beeper'
	`), into.ID).Scan(&archivedMessageID))
	assert.Contains(archivedMessageID, "msgvault-archive:")
	candidates, err := docbankstore.New(world.st).ListBeeperMediaCandidates(t.Context(), 0, 10)
	require.NoError(err)
	require.Len(candidates, 1)
	assert.Equal("merged-voice", candidates[0].OriginalSourceMessageID)

	docbank := newFakeDocbank(t)
	server := newTestDocbankServer(t, docbank)
	defer server.Close()
	runPasses(t, world.submitter(t, server, "merged-beeper-audio"), 12)

	rows := occurrenceRows(t, world.st, "merged-beeper-audio")
	require.Len(rows, 1)
	assert.Equal("retained", rows[0].State)
	assert.Empty(rows[0].ErrorCode)
	assert.Equal(archivedMessageID, rows[0].MessageID)
	docbank.mu.Lock()
	assert.Equal([][]byte{wav}, docbank.uploads)
	docbank.mu.Unlock()
}

func TestBeeperMediaPreservesOriginalMessageIDAcrossChainedSourceMerges(t *testing.T) {
	t.Parallel()
	require, assert := require.New(t), assert.New(t)
	wav := syntheticWAV(800, 94)
	world := importVoiceChat(t, voiceSpec{
		id: "chained-merged-voice", asset: "mxc://beeper.local/chained-merged-voice", mime: "audio/wav",
		fileName: "voice.wav", transcript: "chained provider words", data: wav,
	})

	from, err := world.st.GetSourceByTypeAndIdentifier(t.Context(), "beeper", "signal")
	require.NoError(err)
	middle, err := world.st.GetOrCreateSource("beeper", "signal-intermediate")
	require.NoError(err)
	into, err := world.st.GetOrCreateSource("beeper", "signal-main")
	require.NoError(err)
	_, err = world.st.MergeSourcesContext(t.Context(), store.MergeSourcesRequest{
		FromSourceID: from.ID, IntoSourceID: middle.ID,
	})
	require.NoError(err)
	_, err = world.st.MergeSourcesContext(t.Context(), store.MergeSourcesRequest{
		FromSourceID: middle.ID, IntoSourceID: into.ID,
	})
	require.NoError(err)

	candidates, err := docbankstore.New(world.st).ListBeeperMediaCandidates(t.Context(), 0, 10)
	require.NoError(err)
	require.Len(candidates, 1)
	assert.Equal("chained-merged-voice", candidates[0].OriginalSourceMessageID)

	docbank := newFakeDocbank(t)
	server := newTestDocbankServer(t, docbank)
	defer server.Close()
	worker := world.submitter(t, server, "chained-merged-beeper-audio")
	runPasses(t, worker, 12)

	rows := occurrenceRows(t, world.st, "chained-merged-beeper-audio")
	require.Len(rows, 1)
	assert.Equal("retained", rows[0].State)
	assert.Empty(rows[0].ErrorCode)
	docbank.mu.Lock()
	assert.Equal([][]byte{wav}, docbank.uploads)
	docbank.mu.Unlock()
}

func TestBeeperMediaProcessesMergedAudioAfterSubsetExport(t *testing.T) {
	t.Parallel()
	testutil.SkipIfPostgres(t, "subset export uses SQLite database attachment")
	require, assert := require.New(t), assert.New(t)
	wav := syntheticWAV(800, 95)
	world := importVoiceChat(t, voiceSpec{
		id: "subset-merged-voice", asset: "mxc://beeper.local/subset-merged-voice", mime: "audio/wav",
		fileName: "voice.wav", transcript: "subset provider words", data: wav,
	})

	from, err := world.st.GetSourceByTypeAndIdentifier(t.Context(), "beeper", "signal")
	require.NoError(err)
	into, err := world.st.GetOrCreateSource("beeper", "signal-main")
	require.NoError(err)
	_, err = world.st.MergeSourcesContext(t.Context(), store.MergeSourcesRequest{
		FromSourceID: from.ID, IntoSourceID: into.ID,
	})
	require.NoError(err)

	var sequence int
	var databaseName, sourcePath string
	require.NoError(world.st.DB().QueryRowContext(t.Context(), "PRAGMA database_list").Scan(&sequence, &databaseName, &sourcePath))
	assert.Equal("main", databaseName)
	require.NotEmpty(sourcePath)
	subsetDir := filepath.Join(t.TempDir(), "subset")
	_, err = store.CopySubset(t.Context(), sourcePath, subsetDir, 1, false)
	require.NoError(err)
	subset, err := store.Open(filepath.Join(subsetDir, "msgvault.db"))
	require.NoError(err)
	t.Cleanup(func() { assert.NoError(subset.Close()) })

	candidates, err := docbankstore.New(subset).ListBeeperMediaCandidates(t.Context(), 0, 10)
	require.NoError(err)
	require.Len(candidates, 1)
	assert.Equal("subset-merged-voice", candidates[0].OriginalSourceMessageID)

	docbank := newFakeDocbank(t)
	server := newTestDocbankServer(t, docbank)
	defer server.Close()
	worker := world.submitter(t, server, "subset-merged-beeper-audio")
	worker.store = subset
	worker.repo = docbankstore.New(subset)
	runPasses(t, worker, 12)

	rows := occurrenceRows(t, subset, "subset-merged-beeper-audio")
	require.Len(rows, 1)
	assert.Equal("retained", rows[0].State)
	assert.Empty(rows[0].ErrorCode)
	assert.Equal(candidates[0].SourceMessageID, rows[0].MessageID)
	docbank.mu.Lock()
	assert.Equal([][]byte{wav}, docbank.uploads)
	docbank.mu.Unlock()
}

func TestBeeperMediaJournalReconcilesSourceMergeOwnershipChange(t *testing.T) {
	t.Parallel()
	require, assert := require.New(t), assert.New(t)
	world := importVoiceChat(t, voiceSpec{
		id: "journal-merged-voice", asset: "mxc://beeper.local/journal-merged-voice", mime: "audio/wav",
		fileName: "voice.wav", transcript: "journal provider words", data: syntheticWAV(800, 96),
	})
	worker := NewMediaSubmitter(world.st, world.blobs, nil, "merge-journal", world.dir)
	initial, err := worker.RunBatch(t.Context())
	require.NoError(err)
	assert.Equal(1, initial.Examined)
	consumer, err := world.st.GetAttachmentChangeConsumer(t.Context(), docbankstore.BeeperMediaAttachmentConsumerKey)
	require.NoError(err)
	assert.True(consumer.ReconciliationComplete)

	from, err := world.st.GetSourceByTypeAndIdentifier(t.Context(), "beeper", "signal")
	require.NoError(err)
	into, err := world.st.GetOrCreateSource("beeper", "signal-main")
	require.NoError(err)
	_, err = world.st.MergeSourcesContext(t.Context(), store.MergeSourcesRequest{
		FromSourceID: from.ID, IntoSourceID: into.ID,
	})
	require.NoError(err)

	changes, err := world.st.ListAttachmentChanges(t.Context(), docbankstore.BeeperMediaAttachmentConsumerKey, 10)
	require.NoError(err)
	require.Len(changes, 1, "merge ownership must be journaled after the completed scan baseline")
	assert.Equal("attachment_update", changes[0].EventKind)
	result, err := worker.RunBatch(t.Context())
	require.NoError(err)
	assert.Equal(1, result.Journaled)
	changes, err = world.st.ListAttachmentChanges(t.Context(), docbankstore.BeeperMediaAttachmentConsumerKey, 10)
	require.NoError(err)
	assert.Empty(changes, "the media worker must acknowledge the ownership event after reconciling it")

	var currentMappings, staleMappings int
	require.NoError(world.st.DB().QueryRowContext(t.Context(), world.st.Rebind(`
		SELECT COUNT(*) FROM beeper_media_occurrences
		WHERE destination_key = ? AND source_identifier = 'signal-main' AND retention_state = 'pending'
	`), worker.destination).Scan(&currentMappings))
	require.NoError(world.st.DB().QueryRowContext(t.Context(), world.st.Rebind(`
		SELECT COUNT(*) FROM beeper_media_occurrences
		WHERE destination_key = ? AND source_identifier = 'signal' AND retention_state = 'revoked'
	`), worker.destination).Scan(&staleMappings))
	assert.Equal(1, currentMappings)
	assert.Equal(1, staleMappings)
}

func TestStoredMediaEmptySlackExportDoesNotBlockLaterAudio(t *testing.T) {
	t.Parallel()
	require, assert := require.New(t), assert.New(t)
	world := importVoiceChat(t)
	source, err := world.st.GetOrCreateSource("slack", "T01:EMPTY")
	require.NoError(err)
	conversation, err := world.st.EnsureConversation(t.Context(), source.ID, "slack-thread", "Thread")
	require.NoError(err)
	message, err := world.st.UpsertMessage(&store.Message{
		ConversationID: conversation, SourceID: source.ID, SourceMessageID: "empty-first", MessageType: "slack",
	})
	require.NoError(err)
	empty := &mime.Attachment{Filename: "empty.wav", ContentType: "audio/wav", Content: []byte{}}
	storagePath, err := export.StoreAttachmentFileIncludingEmpty(world.dir, empty)
	require.NoError(err)
	require.NotEmpty(storagePath)
	require.NoError(world.st.UpsertAttachmentRecord(t.Context(), message, store.AttachmentWrite{
		Filename: empty.Filename, MIMEType: empty.ContentType, StoragePath: storagePath,
		ContentHash: empty.ContentHash, SourceAttachmentID: "slack:empty", SourcePartKey: "slack:empty",
		MediaType: "audio", Role: store.AttachmentRoleStandalone,
		RoleSource: store.AttachmentRoleSourceProviderExplicit, State: attachmentpolicy.StateStored,
	}))
	addStoredMediaSource(t.Context(), t, world, "slack", "T01:EMPTY", "valid-after-empty", syntheticWAV(800, 71),
		"voice.wav", "audio/wav", "audio", store.AttachmentRoleStandalone, attachmentpolicy.StateStored, nil,
		"slack:valid", "slack:valid")
	docbank := newFakeDocbank(t)
	server := newTestDocbankServer(t, docbank)
	defer server.Close()
	worker := world.submitter(t, server, "stored-empty-slack").WithASRProfile("configured-asr")
	result, err := worker.RunBatch(t.Context())
	require.NoError(err)
	assert.Equal(1, result.Examined)
	rows := occurrenceRows(t, world.st, "stored-empty-slack")
	require.Len(rows, 1)
	assert.Equal("valid-after-empty", rows[0].MessageID)
}

func TestStoredMediaEmailFallback(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	world := importVoiceChat(t)
	wav := syntheticWAV(800, 70)
	addStoredMediaSource(t.Context(), t, world, "gmail", "rod@example.com", "mail-audio-1", wav,
		"meeting.wav", "application/octet-stream", "", store.AttachmentRoleStandalone, "", nil,
		"mail:attachment:audio", "mime:1.2")
	addStoredMediaSource(t.Context(), t, world, "gmail", "rod@example.com", "mail-document-1", []byte("%PDF-1.7\narchive"),
		"report.pdf", "application/pdf", "", store.AttachmentRoleStandalone, "", nil,
		"mail:attachment:document", "mime:1.3")
	destination := "stored-email-fallback"
	local := NewMediaSubmitter(world.st, world.blobs, nil, destination, world.dir).WithASRProfile("email-asr")
	runPasses(t, local, 1)
	rows := occurrenceRows(t, world.st, destination)
	require.Len(rows, 1)
	states := make(map[string]string, len(rows))
	for _, row := range rows {
		states[row.MessageID] = row.State + ":" + row.ErrorCode
		assert.Equal("gmail", row.SourceType)
	}
	assert.Equal(map[string]string{
		"mail-audio-1": "pending:",
	}, states)

	docbank := newFakeDocbank(t)
	server := newTestDocbankServer(t, docbank)
	defer server.Close()
	worker := world.submitter(t, server, destination).WithASRProfile("email-asr")
	runPasses(t, worker, 5)
	rows = occurrenceRows(t, world.st, destination)
	states = make(map[string]string, len(rows))
	for _, row := range rows {
		states[row.MessageID] = row.State + ":" + row.ErrorCode
	}
	assert.Equal(map[string]string{
		"mail-audio-1": "retained:",
	}, states)
	docbank.mu.Lock()
	assert.Equal([][]byte{wav}, docbank.uploads)
	assert.Empty(docbank.artifactOps)
	assert.Equal([]string{"email-asr"}, []string{docbank.processRequests[0].Profile})
	docbank.mu.Unlock()
}

func TestStoredMediaRealWhatsAppImportWithoutRemoteRoute(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	world := importVoiceChat(t)
	mediaDir := t.TempDir()
	wav := syntheticWAV(800, 72)
	require.NoError(os.WriteFile(filepath.Join(mediaDir, "voice.wav"), wav, 0o600))
	waDBPath := filepath.Join(t.TempDir(), "msgstore.db")
	waDB, err := sql.Open("sqlite3", waDBPath)
	require.NoError(err)
	_, err = waDB.ExecContext(t.Context(), `
		PRAGMA journal_mode=WAL;
		CREATE TABLE jid (_id INTEGER PRIMARY KEY, user TEXT, server TEXT, raw_string TEXT);
		CREATE TABLE chat (_id INTEGER PRIMARY KEY, jid_row_id INTEGER UNIQUE, hidden INTEGER,
			subject TEXT, sort_timestamp INTEGER);
		CREATE TABLE message (_id INTEGER PRIMARY KEY, chat_row_id INTEGER, from_me INTEGER,
			key_id TEXT, sender_jid_row_id INTEGER, timestamp INTEGER, message_type INTEGER,
			text_data TEXT, status INTEGER, starred INTEGER);
		CREATE TABLE message_media (message_row_id INTEGER PRIMARY KEY, mime_type TEXT,
			file_size INTEGER, file_path TEXT, width INTEGER, height INTEGER, media_duration INTEGER);
		INSERT INTO jid VALUES (1, '15555550101', 's.whatsapp.net', '15555550101@s.whatsapp.net');
		INSERT INTO chat VALUES (10, 1, 0, NULL, 2000);
		INSERT INTO message VALUES (100, 10, 1, 'voice-message', NULL, 1000, 13,
			'caption text', 0, 0);
		INSERT INTO message_media VALUES (100, 'audio/wav', 0, 'voice.wav', NULL, NULL, NULL);
	`)
	require.NoError(err)
	require.NoError(waDB.Close())
	summary, err := whatsapp.NewImporter(world.st, nil).Import(t.Context(), waDBPath, whatsapp.ImportOptions{
		Phone: "+15555550100", MediaDir: mediaDir, AttachmentsDir: world.dir,
	})
	require.NoError(err)
	assert.Equal(int64(1), summary.MediaCopied)
	candidates, err := docbankstore.New(world.st).ListBeeperMediaCandidates(t.Context(), 0, 10)
	require.NoError(err)
	require.Len(candidates, 1)
	assert.Equal("whatsapp", candidates[0].SourceType)
	assert.Empty(candidates[0].AttachmentState)
	destination := "stored-real-whatsapp"
	worker := NewMediaSubmitter(world.st, world.blobs, nil, destination, world.dir).WithASRProfile("import-asr")
	result, err := worker.RunBatch(t.Context())
	require.NoError(err)
	assert.Equal(1, result.Examined)
	assert.Equal(1, result.Pending)
	assert.Zero(result.Blocked)
	rows := occurrenceRows(t, world.st, destination)
	require.Len(rows, 1)
	assert.Equal("whatsapp", rows[0].SourceType)
	assert.Equal("pending", rows[0].State)
	var partKey string
	require.NoError(world.st.DB().QueryRowContext(t.Context(), world.st.Rebind(`SELECT source_part_key FROM attachments
		WHERE content_hash = ?`), sha256Hex(wav)).Scan(&partKey))
	assert.Equal("whatsapp:media", partKey)

	docbank := newFakeDocbank(t)
	server := newTestDocbankServer(t, docbank)
	defer server.Close()
	runPasses(t, world.submitter(t, server, destination).WithASRProfile("import-asr"), 4)
	rows = occurrenceRows(t, world.st, destination)
	require.Len(rows, 1)
	assert.Equal("retained", rows[0].State)
	docbank.mu.Lock()
	assert.Equal([][]byte{wav}, docbank.uploads)
	assert.Empty(docbank.artifactOps)
	assert.Equal("import-asr", docbank.processRequests[0].Profile)
	docbank.mu.Unlock()
}

func TestStoredMediaUnavailableCASTries(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"missing", "corrupt", "corrupt-header"} {
		t.Run(mode, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			world := importVoiceChat(t)
			wav := syntheticWAV(800, 71)
			hash := addStoredMediaSource(t.Context(), t, world, "gmail", "rod@example.com", "mail-"+mode, wav,
				"voice.wav", "audio/wav", "", store.AttachmentRoleStandalone, "", nil,
				"mail:attachment:"+mode, "mime:1.2")
			path := filepath.Join(world.dir, hash[:2], hash)
			if mode == "missing" {
				require.NoError(os.Remove(path))
			} else {
				corrupt := append([]byte(nil), wav...)
				if mode == "corrupt-header" {
					corrupt[0] ^= 1
				} else {
					corrupt[len(corrupt)-1] ^= 1
				}
				require.NoError(os.WriteFile(path, corrupt, 0o600))
			}
			docbank := newFakeDocbank(t)
			server := newTestDocbankServer(t, docbank)
			defer server.Close()
			runPasses(t, world.submitter(t, server, "stored-email-cas-"+mode), 1)
			rows := occurrenceRows(t, world.st, "stored-email-cas-"+mode)
			require.Len(rows, 1)
			assert.Equal("source_unavailable", rows[0].State)
			assert.Equal("source_unavailable", rows[0].ErrorCode)
			assert.NotEmpty(rows[0].OperationID)
			docbank.mu.Lock()
			assert.Empty(docbank.uploads)
			docbank.mu.Unlock()
		})
	}
}

func newTestDocbankServer(t *testing.T, docbank *fakeDocbank) *httptest.Server {
	t.Helper()
	return httptest.NewServer(docbank)
}

func TestStoredMediaProcessingChoice(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	descriptor := MediaDescriptor{SourceType: "whatsapp", SourceSHA256: strings.Repeat("a", 64),
		TranscriptSHA256: hashBytes([]byte("source words")), Language: "en"}
	supplied := configureMediaProcessing(descriptor, "source words", "configured-asr")
	assert.Equal("supplied-transcript", supplied.ProcessingProfile)
	assert.Equal("whatsapp", supplied.ProcessingProvider)
	assert.NotEmpty(supplied.ProcessingKey)
	asr := configureMediaProcessing(MediaDescriptor{SourceType: "whatsapp", SourceSHA256: descriptor.SourceSHA256}, "", "configured-asr")
	assert.Equal("configured-asr", asr.ProcessingProfile)
	assert.Equal("whatsapp", asr.ProcessingProvider)
	assert.Equal(mediaASRProcessingKey(asr, "configured-asr"), asr.ProcessingKey)
	empty := configureMediaProcessing(asr, "", "")
	assert.Empty(empty.ProcessingProfile)
	assert.Empty(empty.ProcessingKey)
	assert.NotEqual(supplied.ProcessingKey, asr.ProcessingKey)
}

func TestStoredMediaProfileReplay(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	world := importVoiceChat(t, voiceSpec{id: "asr-replay", asset: "mxc://beeper.local/asr-replay",
		mime: "audio/wav", fileName: "voice.wav", data: syntheticWAV(800, 62)})
	docbank := newFakeDocbank(t)
	docbank.coverage = "pending"
	server := newTestDocbankServer(t, docbank)
	defer server.Close()
	worker := world.submitter(t, server, "stored-profile-replay").WithASRProfile("configured-asr")
	runPasses(t, worker, 6)
	deliveries := deliveryRows(t, world.st, "stored-profile-replay")
	require.Len(deliveries, 1)
	assert.Equal("observing", deliveries[0].Phase)
	assert.NotEmpty(deliveries[0].Donor)
	rows := occurrenceRows(t, world.st, "stored-profile-replay")
	require.Len(rows, 1)
	assert.NotEqual(rows[0].Ref, deliveries[0].Donor)
	var profile string
	require.NoError(world.st.DB().QueryRowContext(t.Context(), world.st.Rebind(`SELECT profile FROM beeper_media_deliveries WHERE destination_key = ?`),
		"stored-profile-replay").Scan(&profile))
	assert.Equal("configured-asr", profile)

	docbank.mu.Lock()
	docbank.sourceOperationID = "other-operation"
	docbank.coverage = "transcribed"
	firstRequests := len(docbank.processRequests)
	docbank.mu.Unlock()
	_, err := world.st.DB().ExecContext(t.Context(), `UPDATE beeper_media_deliveries SET next_action_at = '2000-01-01 00:00:00.000'`)
	require.NoError(err)
	runPasses(t, worker, 1)
	deliveries = deliveryRows(t, world.st, "stored-profile-replay")
	require.Len(deliveries, 1)
	assert.Equal("done", deliveries[0].Phase)
	docbank.mu.Lock()
	assert.Len(docbank.processRequests, firstRequests+1)
	assert.Equal("configured-asr", docbank.processRequests[len(docbank.processRequests)-1].Profile)
	docbank.mu.Unlock()
}

func TestStoredMediaProfileChangeStartedJob(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	world := importVoiceChat(t, voiceSpec{id: "profile-change", asset: "mxc://beeper.local/profile-change",
		mime: "audio/wav", fileName: "voice.wav", data: syntheticWAV(800, 63)})
	docbank := newFakeDocbank(t)
	docbank.coverage = "pending"
	server := newTestDocbankServer(t, docbank)
	defer server.Close()
	destination := "stored-profile-change"
	worker := world.submitter(t, server, destination).WithASRProfile("old-asr")
	runPasses(t, worker, 6)
	oldDeliveries := deliveryRows(t, world.st, destination)
	require.Len(oldDeliveries, 1)
	require.Equal("observing", oldDeliveries[0].Phase)
	oldKey := processingKeyForDestination(t, world.st, destination, "old-asr")
	archiveUID, err := world.st.ArchiveUIDContext(t.Context())
	require.NoError(err)
	candidates, err := docbankstore.New(world.st).ListBeeperMediaCandidates(t.Context(), 0, 10)
	require.NoError(err)
	var current mediadelivery.Candidate
	for _, candidate := range candidates {
		if candidate.SourceMessageID == "profile-change" {
			current = candidate
			break
		}
	}
	require.NotZero(current.AttachmentID)
	updated := world.submitter(t, server, destination).WithASRProfile("new-asr")
	_, err = updated.reconcileCandidate(t.Context(), archiveUID, current)
	require.NoError(err)
	newKey := processingKeyForDestination(t, world.st, destination, "new-asr")
	assert.NotEqual(oldKey, newKey)
	_, err = world.st.DB().ExecContext(t.Context(), world.st.Rebind(`UPDATE beeper_media_deliveries SET next_action_at = '2000-01-01 00:00:00.000'
		WHERE destination_key = ? AND processing_key = ?`), destination, oldKey)
	require.NoError(err)
	docbank.mu.Lock()
	docbank.coverage = "transcribed"
	docbank.mu.Unlock()
	operation, ok, err := docbankstore.New(world.st).NextBeeperMediaOperation(t.Context(), destination, time.Now().UTC())
	require.NoError(err)
	require.True(ok)
	assert.Equal(mediadelivery.OperationStatus, operation.Kind)
	assert.Equal(oldKey, operation.ProcessingKey)
	require.NoError(updated.status(t.Context(), t.Context(), operation))
	deliveries := processDeliveryIdentities(t, world.st, destination)
	assert.Equal("done", findProcessDelivery(t, deliveries, oldKey).phase)
	assert.Equal("pending-process", findProcessDelivery(t, deliveries, newKey).phase)
	oldMappings, err := docbankstore.New(world.st).ListLiveBeeperMediaMappings(t.Context(), destination, oldKey, 10)
	require.NoError(err)
	assert.Empty(oldMappings)
	newMappings, err := docbankstore.New(world.st).ListLiveBeeperMediaMappings(t.Context(), destination, newKey, 10)
	require.NoError(err)
	require.Len(newMappings, 1)
	assert.Equal(newKey, newMappings[0].ProcessingKey)
	assert.Equal("pending-process", newMappings[0].ProcessingPhase)
	assert.Equal("new-asr", newMappings[0].ProcessingProfile)
	assert.Empty(newMappings[0].ProcessingCoverage)
}

func TestStoredMediaNewerSourceVersionUsesOwnReceipt(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	world := importVoiceChat(t, voiceSpec{id: "identity-mismatch", asset: "mxc://beeper.local/identity-mismatch",
		mime: "audio/wav", fileName: "voice.wav", data: syntheticWAV(800, 64)})
	docbank := newFakeDocbank(t)
	docbank.coverage = "pending"
	server := newTestDocbankServer(t, docbank)
	defer server.Close()
	destination := "stored-identity-mismatch"
	worker := world.submitter(t, server, destination).WithASRProfile("configured-asr")
	runPasses(t, worker, 6)
	started := deliveryRows(t, world.st, destination)
	require.Len(started, 1)
	require.Equal("observing", started[0].Phase)
	for _, mismatch := range []struct {
		column string
		value  string
	}{
		{column: "source_id", value: "wrong-source"},
		{column: "source_version_id", value: "wrong-source-version"},
		{column: "content_version_id", value: "wrong-content-version"},
	} {
		_, err := world.st.DB().ExecContext(t.Context(), world.st.Rebind("UPDATE beeper_media_deliveries SET "+mismatch.column+" = ?, next_action_at = '2000-01-01 00:00:00.000' WHERE destination_key = ?"),
			mismatch.value, destination)
		require.NoError(err)
		_, ready, err := docbankstore.New(world.st).NextBeeperMediaOperation(t.Context(), destination, time.Now().UTC())
		require.NoError(err)
		assert.False(ready, mismatch.column)
		_, err = world.st.DB().ExecContext(t.Context(), world.st.Rebind(`UPDATE beeper_media_deliveries
			SET source_id = ?, source_version_id = ?, content_version_id = ?, next_action_at = '2000-01-01 00:00:00.000'
			WHERE destination_key = ?`), started[0].SourceID, started[0].SourceVersionID,
			started[0].ContentVersionID, destination)
		require.NoError(err)
	}
	docbank.mu.Lock()
	docbank.sourceVersionID = "wrong-source-version"
	docbank.sourceContentVersionID = "wrong-content-version"
	docbank.coverage = "transcribed"
	processes := len(docbank.processOps)
	docbank.mu.Unlock()
	_, err := world.st.DB().ExecContext(t.Context(), world.st.Rebind(`UPDATE beeper_media_deliveries SET next_action_at = '2000-01-01 00:00:00.000'
		WHERE destination_key = ?`), destination)
	require.NoError(err)
	runPasses(t, worker, 1)
	ended := deliveryRows(t, world.st, destination)
	require.Len(ended, 1)
	assert.Equal("done", ended[0].Phase)
	assert.Empty(ended[0].ErrorCode)
	docbank.mu.Lock()
	assert.Len(docbank.processOps, processes)
	assert.Equal(1, docbank.replays)
	docbank.mu.Unlock()
}

func TestStoredMediaOmittedReceiptVersions(t *testing.T) {
	t.Parallel()
	require, assert := require.New(t), assert.New(t)
	world := importVoiceChat(t, voiceSpec{id: "optional-versions", asset: "mxc://beeper.local/optional-versions",
		mime: "audio/wav", fileName: "voice.wav", data: syntheticWAV(800, 79)})
	docbank := newFakeDocbank(t)
	docbank.coverage = "pending"
	server := newTestDocbankServer(t, docbank)
	defer server.Close()
	worker := world.submitter(t, server, "optional-versions").WithASRProfile("asr")
	runPasses(t, worker, 4)
	docbank.mu.Lock()
	for id, receipt := range docbank.processReceipts {
		receipt.SourceVersionID, receipt.ContentVersionID = "", ""
		docbank.processReceipts[id] = receipt
	}
	docbank.sourceOperationID = "other-operation"
	docbank.coverage = "transcribed"
	docbank.mu.Unlock()
	_, err := world.st.DB().ExecContext(t.Context(), `UPDATE beeper_media_deliveries SET next_action_at = '2000-01-01 00:00:00.000'`)
	require.NoError(err)
	runPasses(t, worker, 1)
	deliveries := deliveryRows(t, world.st, "optional-versions")
	require.Len(deliveries, 1)
	assert.Equal("done", deliveries[0].Phase)
	assert.Empty(deliveries[0].ErrorCode)
}

func processingKeyForDestination(t *testing.T, st *store.Store, destination, profile string) string {
	t.Helper()
	var key string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT processing_key FROM beeper_media_deliveries
		WHERE destination_key = ? AND profile = ?`), destination, profile).Scan(&key))
	return key
}

// TestMediaRevisionMatchesWorker checks that MediaRevision reproduces the
// revision the worker records, so a reader can trust a match to mean the
// provider transcript is unchanged.
func TestMediaRevisionMatchesWorker(t *testing.T) {
	t.Parallel()
	requireParent := require.New(t)
	assertParent := assert.New(t)
	wav := syntheticWAV(800, 23)
	world := importVoiceChat(t,
		voiceSpec{id: "beeper-supplied", asset: "mxc://beeper.local/revision-supplied", mime: "audio/wav",
			fileName: "supplied.wav", transcript: "provider words", data: wav},
		voiceSpec{id: "beeper-plain", asset: "mxc://beeper.local/revision-plain", mime: "audio/wav",
			fileName: "plain.wav", data: syntheticWAV(800, 24)})
	addStoredMediaSource(t.Context(), t, world, "gmail", "test@example.com", "mail-audio", syntheticWAV(800, 25),
		"meeting.wav", "audio/wav", "", store.AttachmentRoleStandalone, "", nil,
		"mail:attachment:1", "mime:1.2")
	world.beeper.AppendMsg("!audio:beeper.local", beepertest.Message{
		ID: "beeper-multipart", SortKey: 99, Timestamp: time.Now().Add(-29 * 24 * time.Hour).UTC(), Type: "VOICE", SenderID: "@signal_ann:beeper.local", SenderName: "Ann",
		Attachments: []map[string]any{
			{"id": "mxc://beeper.local/revision-supplied", "type": "audio", "isVoiceNote": true, "mimeType": "audio/wav", "fileName": "supplied.wav", "fileSize": len(wav)},
			{"id": "mxc://beeper.local/revision-plain", "type": "audio", "isVoiceNote": true, "mimeType": "audio/wav", "fileName": "plain.wav", "fileSize": len(wav)},
		},
	})
	_, err := world.imp.Import(t.Context(), beeper.ImportOptions{AccountID: "signal", AttachmentsDir: world.dir})
	requireParent.NoError(err)
	docbank := newFakeDocbank(t)
	server := httptest.NewServer(docbank)
	defer server.Close()
	runPasses(t, world.submitter(t, server, "destination-revision").WithASRProfile("revision-asr"), 3)

	rows, err := world.st.DB().QueryContext(t.Context(), world.st.Rebind(`SELECT source_type, attachment_id, revision
		FROM beeper_media_occurrences WHERE destination_key = ? ORDER BY source_message_id`),
		"destination-revision")
	requireParent.NoError(err)
	defer func() { requireParent.NoError(rows.Close()) }()
	var sourceTypes []string
	ids := []int64{}
	expected := map[int64]string{}
	var beeperID int64
	for rows.Next() {
		var sourceType, recorded string
		var attachmentID int64
		requireParent.NoError(rows.Scan(&sourceType, &attachmentID, &recorded))
		revision, err := MediaRevision(t.Context(), world.st, attachmentID)
		requireParent.NoError(err, sourceType)
		assertParent.Equal(recorded, revision, sourceType)
		ids = append(ids, attachmentID)
		expected[attachmentID] = recorded
		if sourceType == "beeper" {
			beeperID = attachmentID
		}
		sourceTypes = append(sourceTypes, sourceType)
	}
	requireParent.NoError(rows.Err())
	requireParent.NoError(rows.Close())
	revisions, err := MediaRevisions(t.Context(), world.st, ids)
	requireParent.NoError(err)
	assertParent.Equal(expected, revisions)
	assertParent.ElementsMatch([]string{"beeper", "beeper", "beeper", "beeper", "gmail"}, sourceTypes)
	candidate, err := docbankstore.New(world.st).GetBeeperMediaCandidate(t.Context(), beeperID)
	requireParent.NoError(err)
	raw, err := world.st.GetMessageRawContext(t.Context(), candidate.MessageID)
	requireParent.NoError(err)
	for _, mutation := range []string{"missing raw", "invalid raw", "corrupt raw", "missing attachment"} {
		t.Run(mutation, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			id := beeperID
			var err error
			switch mutation {
			case "missing raw":
				_, err = world.st.DB().ExecContext(t.Context(), world.st.Rebind(`DELETE FROM message_raw WHERE message_id = ?`), candidate.MessageID)
			case "invalid raw":
				err = world.st.UpsertMessageRawWithFormat(candidate.MessageID, []byte("invalid"), "beeper_json")
			case "corrupt raw":
				_, err = world.st.DB().ExecContext(t.Context(), world.st.Rebind(`UPDATE message_raw SET raw_data = ?, compression = 'gzip' WHERE message_id = ?`), []byte{0}, candidate.MessageID)
			case "missing attachment":
				id = -1
			}
			require.NoError(err)
			t.Cleanup(func() { require.NoError(world.st.UpsertMessageRawWithFormat(candidate.MessageID, raw, "beeper_json")) })
			revisions, err := MediaRevisions(t.Context(), world.st, []int64{id})
			require.NoError(err)
			assert.Empty(revisions[id])
			_, err = MediaRevision(t.Context(), world.st, id)
			require.Error(err)
			if mutation == "missing raw" || mutation == "missing attachment" {
				assert.ErrorIs(err, sql.ErrNoRows)
			}
		})
	}
}

func TestBeeperMediaSurvivesReanchorForRetainedAndUnprocessedAudio(t *testing.T) {
	t.Parallel()
	require, assert := require.New(t), assert.New(t)
	ctx := t.Context()

	wavRetained := syntheticWAV(800, 96)
	wavUnprocessed := syntheticWAV(800, 97)
	base := time.Now().Add(-8 * time.Hour).UTC().Truncate(time.Second)

	f := beepertest.New(t)
	f.SetAsset("mxc://beeper.local/voice-retained", wavRetained)
	f.SetAsset("mxc://beeper.local/voice-unprocessed", wavUnprocessed)
	f.AddChat(&beepertest.Chat{
		ID: "!voice-reanchor:beeper.local", AccountID: "signal", Network: "Signal", Title: "Voice", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_peer:beeper.local", "fullName": "Peer"},
		},
		Msgs: []beepertest.Message{
			{
				ID: "voice-1", SortKey: 1, Timestamp: base, Type: "AUDIO",
				SenderID: "@signal_peer:beeper.local", SenderName: "Peer",
				Attachments: []map[string]any{{
					"id": "mxc://beeper.local/voice-retained", "type": "audio", "mimeType": "audio/wav",
					"fileName": "voice1.wav", "fileSize": len(wavRetained), "isVoiceNote": true,
					"transcription": map[string]any{"transcription": "retained words", "language": "en"},
				}},
			},
			{
				ID: "voice-2", SortKey: 2, Timestamp: base.Add(time.Minute), Type: "AUDIO",
				SenderID: "@signal_peer:beeper.local", SenderName: "Peer",
				Attachments: []map[string]any{{
					"id": "mxc://beeper.local/voice-unprocessed", "type": "audio", "mimeType": "audio/wav",
					"fileName": "voice2.wav", "fileSize": len(wavUnprocessed), "isVoiceNote": true,
					"transcription": map[string]any{"transcription": "later words", "language": "en"},
				}},
			},
			{
				ID: "text-3", SortKey: 3, Timestamp: base.Add(2 * time.Minute), Type: "TEXT",
				Text: "anchor", SenderID: "@signal_peer:beeper.local", SenderName: "Peer",
			},
		},
		LastActivity: base.Add(2 * time.Minute),
	})

	desktopServer := f.HTTPServer()
	st := testutil.NewTestStore(t)
	imp := beeper.NewImporter(st, desktop.NewClient(desktopServer.URL, beepertest.Token, 10000))
	defer desktopServer.Close()
	attDir := t.TempDir()
	_, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", AttachmentsDir: attDir})
	require.NoError(err)

	blobs, err := attachmentstore.New(packcatalog.New(st), attDir)
	require.NoError(err)
	docbank := newFakeDocbank(t)
	server := newTestDocbankServer(t, docbank)
	defer server.Close()
	client, err := docbankmedia.NewClient(server.URL, func() (string, error) { return docbankTestKey, nil })
	require.NoError(err)

	// Retain both clips before re-anchor, then verify existing occurrences stay
	// linked without re-uploading across re-anchor and a fresh destination can
	// process both retired and rekeyed audio afterward.
	submitter := NewMediaSubmitter(st, blobs, client, "beeper-reanchor-dest", t.TempDir())
	runPasses(t, submitter, 20)
	beforeRows := occurrenceRows(t, st, "beeper-reanchor-dest")
	require.Len(beforeRows, 2)
	for _, row := range beforeRows {
		assert.Equal("retained", row.State)
	}
	docbank.mu.Lock()
	uploadsBefore := len(docbank.uploads)
	docbank.mu.Unlock()
	require.Equal(2, uploadsBefore)

	// Reassign live IDs and re-anchor with ArchivedWindowLimit=2 so voice-1 is
	// retired (msgvault-invalidated:*) while voice-2 and text-3 are rekeyed.
	ch := f.Chat("!voice-reanchor:beeper.local")
	ch.Msgs = []beepertest.Message{
		{
			ID: "live-voice-1", SortKey: 101, Timestamp: base, Type: "AUDIO",
			SenderID: "@signal_peer:beeper.local", SenderName: "Peer",
			Attachments: []map[string]any{{
				"id": "mxc://beeper.local/voice-retained", "type": "audio", "mimeType": "audio/wav",
				"fileName": "voice1.wav", "fileSize": len(wavRetained), "isVoiceNote": true,
				"transcription": map[string]any{"transcription": "retained words", "language": "en"},
			}},
		},
		{
			ID: "live-voice-2", SortKey: 102, Timestamp: base.Add(time.Minute), Type: "AUDIO",
			SenderID: "@signal_peer:beeper.local", SenderName: "Peer",
			Attachments: []map[string]any{{
				"id": "mxc://beeper.local/voice-unprocessed", "type": "audio", "mimeType": "audio/wav",
				"fileName": "voice2.wav", "fileSize": len(wavUnprocessed), "isVoiceNote": true,
				"transcription": map[string]any{"transcription": "later words", "language": "en"},
			}},
		},
		{
			ID: "live-text-3", SortKey: 103, Timestamp: base.Add(2 * time.Minute), Type: "TEXT",
			Text: "anchor", SenderID: "@signal_peer:beeper.local", SenderName: "Peer",
		},
	}
	applied, err := imp.Reanchor(ctx, beeper.ReanchorOptions{AccountID: "signal", Apply: true, ArchivedWindowLimit: 2})
	require.NoError(err)
	assert.True(applied.Applied)

	// 1. Existing retained destination stays linked and searchable with zero
	// local gaps and zero re-uploads on a fresh scan.
	gaps, err := docbankstore.New(st).MediaSearchLocalGaps(ctx, "beeper-reanchor-dest", nil)
	require.NoError(err)
	assert.Equal(0, gaps, "re-anchor must keep retained audio linked to search")

	liveOccs, err := docbankstore.New(st).ListMediaSearchOccurrences(ctx, "beeper-reanchor-dest", nil)
	require.NoError(err)
	assert.Len(liveOccs, 2, "both retired and rekeyed audio remain linked in search")

	// Force the existing destination's full rescan to be due so discover()
	// actually re-examines both retired and rekeyed attachments.
	scanBefore, err := docbankstore.New(st).LoadBeeperMediaScan(ctx, "beeper-reanchor-dest")
	require.NoError(err)
	scanDue := scanBefore
	scanDue.NextFullScanAt = time.Now().UTC().Add(-time.Minute)
	advanced, err := docbankstore.New(st).AdvanceBeeperMediaScan(ctx, "beeper-reanchor-dest", scanBefore, scanDue)
	require.NoError(err)
	require.True(advanced)

	rescanRes, err := submitter.RunBatch(ctx)
	require.NoError(err)
	assert.GreaterOrEqual(rescanRes.Examined, 2, "rescan must re-examine both retired and rekeyed attachments")
	runPasses(t, submitter, 4)
	afterRows := occurrenceRows(t, st, "beeper-reanchor-dest")
	require.Len(afterRows, 2, "must not duplicate or revoke retained occurrences")
	for _, row := range afterRows {
		assert.Equal("retained", row.State)
		assert.Empty(row.ErrorCode)
	}
	docbank.mu.Lock()
	assert.Len(docbank.uploads, uploadsBefore, "re-anchor must not trigger redundant re-uploads")
	docbank.mu.Unlock()

	// 2. A fresh destination processing the same retired + rekeyed audio AFTER
	// re-anchor must complete both retention and processing without
	// source_changed errors and deliver both provider transcripts to Docbank.
	docbank.mu.Lock()
	processOpsBeforeFresh := len(docbank.processOps)
	transcriptsBeforeFresh := len(docbank.transcripts)
	docbank.mu.Unlock()

	freshSubmitter := NewMediaSubmitter(st, blobs, client, "beeper-reanchor-fresh", t.TempDir())
	runPasses(t, freshSubmitter, 20)
	freshRows := occurrenceRows(t, st, "beeper-reanchor-fresh")
	require.Len(freshRows, 2)
	for _, row := range freshRows {
		assert.Equal("retained", row.State)
		assert.Empty(row.ErrorCode)
	}

	docbank.mu.Lock()
	uploadsAfterFresh := len(docbank.uploads)
	freshProcessOps := len(docbank.processOps) - processOpsBeforeFresh
	freshTranscripts := append([]string(nil), docbank.transcripts[transcriptsBeforeFresh:]...)
	docbank.mu.Unlock()
	assert.Equal(2, freshProcessOps, "fresh destination must complete processing for both retired and rekeyed audio")
	assert.ElementsMatch([]string{"retained words", "later words"}, freshTranscripts, "fresh destination must deliver both provider transcripts to Docbank")

	// 3. Repeated recovery after a --full sync refreshes beeper_json to ID B,
	// then a second reinstall moves IDs B -> C: retained audio must remain
	// valid and searchable without source_changed errors.
	_, err = imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", Full: true, AttachmentsDir: attDir})
	require.NoError(err)
	ch.Msgs = []beepertest.Message{
		{
			ID: "live-c-voice-1", SortKey: 201, Timestamp: base, Type: "AUDIO",
			SenderID: "@signal_peer:beeper.local", SenderName: "Peer",
			Attachments: []map[string]any{{
				"id": "mxc://beeper.local/voice-retained", "type": "audio", "mimeType": "audio/wav",
				"fileName": "voice1.wav", "fileSize": len(wavRetained), "isVoiceNote": true,
				"transcription": map[string]any{"transcription": "retained words", "language": "en"},
			}},
		},
		{
			ID: "live-c-voice-2", SortKey: 202, Timestamp: base.Add(time.Minute), Type: "AUDIO",
			SenderID: "@signal_peer:beeper.local", SenderName: "Peer",
			Attachments: []map[string]any{{
				"id": "mxc://beeper.local/voice-unprocessed", "type": "audio", "mimeType": "audio/wav",
				"fileName": "voice2.wav", "fileSize": len(wavUnprocessed), "isVoiceNote": true,
				"transcription": map[string]any{"transcription": "later words", "language": "en"},
			}},
		},
		{
			ID: "live-c-text-3", SortKey: 203, Timestamp: base.Add(2 * time.Minute), Type: "TEXT",
			Text: "anchor", SenderID: "@signal_peer:beeper.local", SenderName: "Peer",
		},
	}
	applied2, err := imp.Reanchor(ctx, beeper.ReanchorOptions{AccountID: "signal", Apply: true, ArchivedWindowLimit: 2})
	require.NoError(err)
	assert.True(applied2.Applied)

	scanBefore2, err := docbankstore.New(st).LoadBeeperMediaScan(ctx, "beeper-reanchor-dest")
	require.NoError(err)
	scanDue2 := scanBefore2
	scanDue2.NextFullScanAt = time.Now().UTC().Add(-time.Minute)
	advanced2, err := docbankstore.New(st).AdvanceBeeperMediaScan(ctx, "beeper-reanchor-dest", scanBefore2, scanDue2)
	require.NoError(err)
	require.True(advanced2)
	rescanRes2, err := submitter.RunBatch(ctx)
	require.NoError(err)
	assert.GreaterOrEqual(rescanRes2.Examined, 2)
	afterRows2 := occurrenceRows(t, st, "beeper-reanchor-dest")
	require.Len(afterRows2, 2)
	for _, row := range afterRows2 {
		assert.Equal("retained", row.State)
		assert.Empty(row.ErrorCode)
	}
	docbank.mu.Lock()
	assert.Len(docbank.uploads, uploadsAfterFresh, "repeated re-anchor after --full must not trigger re-uploads")
	docbank.mu.Unlock()

	// 4. Another recovery (C -> D) BEFORE refreshing audio via sync must keep
	// beeper_raw_source_message_id pointing at the saved JSON (B) so rescanning
	// still validates cleanly without revoking or recording a blocked gap.
	ch.Msgs = []beepertest.Message{
		{
			ID: "live-d-voice-1", SortKey: 301, Timestamp: base, Type: "AUDIO",
			SenderID: "@signal_peer:beeper.local", SenderName: "Peer",
			Attachments: []map[string]any{{
				"id": "mxc://beeper.local/voice-retained", "type": "audio", "mimeType": "audio/wav",
				"fileName": "voice1.wav", "fileSize": len(wavRetained), "isVoiceNote": true,
				"transcription": map[string]any{"transcription": "retained words", "language": "en"},
			}},
		},
		{
			ID: "live-d-voice-2", SortKey: 302, Timestamp: base.Add(time.Minute), Type: "AUDIO",
			SenderID: "@signal_peer:beeper.local", SenderName: "Peer",
			Attachments: []map[string]any{{
				"id": "mxc://beeper.local/voice-unprocessed", "type": "audio", "mimeType": "audio/wav",
				"fileName": "voice2.wav", "fileSize": len(wavUnprocessed), "isVoiceNote": true,
				"transcription": map[string]any{"transcription": "later words", "language": "en"},
			}},
		},
		{
			ID: "live-d-text-3", SortKey: 303, Timestamp: base.Add(2 * time.Minute), Type: "TEXT",
			Text: "anchor", SenderID: "@signal_peer:beeper.local", SenderName: "Peer",
		},
	}
	applied3, err := imp.Reanchor(ctx, beeper.ReanchorOptions{AccountID: "signal", Apply: true, ArchivedWindowLimit: 2})
	require.NoError(err)
	assert.True(applied3.Applied)

	scanBefore3, err := docbankstore.New(st).LoadBeeperMediaScan(ctx, "beeper-reanchor-dest")
	require.NoError(err)
	scanDue3 := scanBefore3
	scanDue3.NextFullScanAt = time.Now().UTC().Add(-time.Minute)
	advanced3, err := docbankstore.New(st).AdvanceBeeperMediaScan(ctx, "beeper-reanchor-dest", scanBefore3, scanDue3)
	require.NoError(err)
	require.True(advanced3)
	rescanRes3, err := submitter.RunBatch(ctx)
	require.NoError(err)
	assert.GreaterOrEqual(rescanRes3.Examined, 2)
	afterRows3 := occurrenceRows(t, st, "beeper-reanchor-dest")
	require.Len(afterRows3, 2)
	for _, row := range afterRows3 {
		assert.Equal("retained", row.State)
		assert.Empty(row.ErrorCode)
	}
	docbank.mu.Lock()
	assert.Len(docbank.uploads, uploadsAfterFresh, "back-to-back re-anchor before sync must not revoke or re-upload audio")
	docbank.mu.Unlock()
}

func TestBeeperMediaDiscoverRetriesWhenReanchorChangesCandidateBeforeWriteGate(t *testing.T) {
	t.Parallel()
	require, assert := require.New(t), assert.New(t)
	ctx := t.Context()

	wav := syntheticWAV(800, 97)
	world := importVoiceChat(t, voiceSpec{
		id: "orig-voice-1", asset: "mxc://beeper.local/race-voice", mime: "audio/wav",
		fileName: "race.wav", transcript: "race words", data: wav,
	})

	docbank := newFakeDocbank(t)
	server := newTestDocbankServer(t, docbank)
	defer server.Close()

	// First retain the occurrence under its original message ID.
	submitter := world.submitter(t, server, "race-dest")
	runPasses(t, submitter, 10)
	beforeRows := occurrenceRows(t, world.st, "race-dest")
	require.Len(beforeRows, 1)
	require.Equal("retained", beforeRows[0].State)
	require.Equal("orig-voice-1", beforeRows[0].MessageID)

	// Make a full scan due again.
	scanBefore, err := docbankstore.New(world.st).LoadBeeperMediaScan(ctx, "race-dest")
	require.NoError(err)
	scanDue := scanBefore
	scanDue.NextFullScanAt = time.Now().UTC().Add(-time.Minute)
	advanced, err := docbankstore.New(world.st).AdvanceBeeperMediaScan(ctx, "race-dest", scanBefore, scanDue)
	require.NoError(err)
	require.True(advanced)

	src, err := world.st.GetSourceByTypeAndIdentifier(ctx, "beeper", "signal")
	require.NoError(err)
	var msgDBID int64
	require.NoError(world.st.DB().QueryRowContext(ctx, world.st.Rebind(
		`SELECT id FROM messages WHERE source_id = ? AND source_message_id = ?`,
	), src.ID, "orig-voice-1").Scan(&msgDBID))

	// Intercept the write gate right when reconcileCandidate tries to write
	// the mapping built from the pre-reanchor candidate (the 2nd gate call in
	// discover when the consumer is already registered: 1=LoadBeeperMediaScan,
	// 2=reconcileCandidate), and run ApplyBeeperReanchor first.
	gateCalls := 0
	reanchored := false
	submitter.WithOperationGate(func(gctx context.Context) (func(), bool) {
		gateCalls++
		if gateCalls == 2 && !reanchored {
			reanchored = true
			_, rerr := world.st.ApplyBeeperReanchor(gctx, src.ID, store.BeeperReanchorApply{
				Rekeys:        []store.BeeperMessageRekey{{MessageID: msgDBID, NewSourceMessageID: "reanchored-voice-1"}},
				SyncStateJSON: `{"chats":{}}`,
			})
			require.NoError(rerr)
		}
		return func() {}, true
	})

	_, err = submitter.RunBatch(ctx)
	require.NoError(err)
	require.True(reanchored, "gate hook must have interleaved ApplyBeeperReanchor before reconcileCandidate write")
	assert.GreaterOrEqual(gateCalls, 4, "reconcileCandidate must retry under the write gate after detecting stale message ID")

	afterRows := occurrenceRows(t, world.st, "race-dest")
	require.Len(afterRows, 1)
	assert.Equal("retained", afterRows[0].State, "concurrent re-anchor before write gate must not revoke retained audio")
	assert.Equal("reanchored-voice-1", afterRows[0].MessageID, "occurrence must retain the re-anchored message ID, not stale pre-reanchor ID")
}
