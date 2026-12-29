// Package mediatest supplies an archive and a Docbank test server for media routes.
package mediatest

import (
	"cmp"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api/mediasearch"
	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/docbankmedia"
	"go.kenn.io/msgvault/internal/mediadelivery"
	"go.kenn.io/msgvault/internal/mediasubmit"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

const (
	APIKey      = "recordings-test-key"
	destination = "reader"
)

// fakeDocbank answers the transcript route with Docbank's field names, keyed
// by the requested content version.
type fakeDocbank struct {
	mu        sync.Mutex
	responses map[string]func(http.ResponseWriter)
	requests  int
	server    *httptest.Server
}

func newFakeDocbank(t *testing.T) *fakeDocbank {
	t.Helper()
	fake := &fakeDocbank{responses: map[string]func(http.ResponseWriter){}}
	fake.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fake.mu.Lock()
		fake.requests++
		respond := fake.responses[r.URL.Query().Get("content_version_id")]
		fake.mu.Unlock()
		if !strings.HasSuffix(r.URL.Path, "/transcript") || respond == nil {
			http.NotFound(w, r)
			return
		}
		respond(w)
	}))
	t.Cleanup(fake.server.Close)
	return fake
}

func (fake *fakeDocbank) set(contentVersionID string, respond func(http.ResponseWriter)) {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	fake.responses[contentVersionID] = respond
}

func (fake *fakeDocbank) requestCount() int {
	fake.mu.Lock()
	defer fake.mu.Unlock()
	return fake.requests
}

// evidence answers with one exact version's transcript evidence.
func (fake *fakeDocbank) evidence(
	t *testing.T, r Seed, vault, evidenceState, operationState string, transcript map[string]any,
) {
	t.Helper()
	fake.set(r.ContentVersionID, evidenceResponse(t, r, vault, evidenceState, operationState, transcript))
}

func evidenceResponse(
	t *testing.T, r Seed, vault, evidenceState, operationState string, transcript map[string]any,
) func(http.ResponseWriter) {
	t.Helper()
	if transcript != nil && transcript["origin"] == "supplied" {
		if _, ok := transcript["supplied_input_id"]; !ok {
			transcript["supplied_input_id"] = r.suppliedInputID
		}
	}
	return func(w http.ResponseWriter) {
		body := map[string]any{
			"vault_uid": vault, "source_id": r.sourceID, "source_version_id": "version",
			"content_version_id": r.ContentVersionID, "evidence_state": evidenceState,
			"coverage_state": "complete", "operation_state": operationState,
		}
		if transcript != nil {
			body["transcript"] = transcript
		}
		w.Header().Set("Content-Type", "application/json")
		assert.NoError(t, json.MarshalWrite(w, body))
	}
}

type Seed struct {
	MessageID        int64
	attachmentID     int64
	sourceID         string
	ContentVersionID string
	suppliedInputID  string
}

type recordingFixture struct {
	Archive *storetest.Fixture
	docbank *fakeDocbank
	client  *docbankmedia.Client
	parts   map[string][]string
	// transcripts holds each message's provider transcript text.
	transcripts map[string]string
	// finished counts finished deliveries so each one finishes after the last.
	finished int
	// sameAudio maps a message to another whose audio bytes it shares.
	sameAudio map[string]string
}

// audioHash is the content hash of a message part's audio bytes.
func (rf *recordingFixture) audioHash(sourceMessageID, part string) string {
	digest := sha256.Sum256([]byte(cmp.Or(rf.sameAudio[sourceMessageID], sourceMessageID) + part))
	return hex.EncodeToString(digest[:])
}

func newRecordingFixture(t *testing.T) *recordingFixture {
	t.Helper()
	f := storetest.New(t)
	_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(
		`UPDATE sources SET source_type = 'beeper', identifier = ? WHERE id = ?`), "signal", f.Source.ID)
	require.NoError(t, err)
	require.NoError(t, f.Store.SetConversationPolicyOverride(t.Context(), f.Source.ID, "default-thread", conversationpolicy.Full))
	docbank := newFakeDocbank(t)
	client, err := docbankmedia.NewClient(docbank.server.URL, func() (string, error) { return "docbank-key", nil })
	require.NoError(t, err)
	return &recordingFixture{Archive: f, docbank: docbank, client: client, parts: map[string][]string{},
		transcripts: map[string]string{}, sameAudio: map[string]string{}}
}

// message writes a Beeper message with an authored body.
func (rf *recordingFixture) message(t *testing.T, sourceMessageID string) int64 {
	t.Helper()
	st := rf.Archive.Store
	messageID, err := st.UpsertMessage(&store.Message{ConversationID: rf.Archive.ConvID, SourceID: rf.Archive.Source.ID,
		SourceMessageID: sourceMessageID, MessageType: "beeper", SizeEstimate: 100})
	require.NoError(t, err)
	require.NoError(t, st.UpsertMessageBody(messageID,
		sql.NullString{String: "authored body " + sourceMessageID, Valid: true}, sql.NullString{}))
	rf.parts[sourceMessageID] = []string{""}
	rf.writeRaw(t, messageID, sourceMessageID)
	return messageID
}

// writeRaw saves the Beeper message JSON with one voice note per known part,
// each carrying the message's provider transcript when one is set.
func (rf *recordingFixture) writeRaw(t *testing.T, messageID int64, sourceMessageID string) []byte {
	t.Helper()
	transcript := rf.transcripts[sourceMessageID]
	attachments := make([]map[string]any, 0, len(rf.parts[sourceMessageID]))
	for _, part := range rf.parts[sourceMessageID] {
		attachment := map[string]any{"id": "mxc://audio/" + sourceMessageID + part, "isVoiceNote": true}
		if transcript != "" {
			attachment["transcription"] = map[string]any{"transcription": transcript}
		}
		attachments = append(attachments, attachment)
	}
	raw, err := json.Marshal(map[string]any{"id": sourceMessageID, "attachments": attachments})
	require.NoError(t, err)
	require.NoError(t, rf.Archive.Store.UpsertMessageRawWithFormat(messageID, raw, "beeper_json"))
	return raw
}

// storedAudio adds a stored voice note to the message without recording an
// occurrence, as before the media worker's discovery reaches it. It returns
// the attachment ID and the message's rewritten raw JSON.
func (rf *recordingFixture) storedAudio(
	t *testing.T, messageID int64, sourceMessageID, part string,
) (int64, []byte) {
	t.Helper()
	st := rf.Archive.Store
	hash := rf.audioHash(sourceMessageID, part)
	partKey := "beeper:mxc://audio/" + sourceMessageID + part
	require.NoError(t, st.UpsertAttachmentRecord(t.Context(), messageID, store.AttachmentWrite{
		Filename: "voice" + part + ".wav", MIMEType: "audio/wav", StoragePath: hash[:2] + "/" + hash,
		ContentHash: hash, Size: 44, SourceAttachmentID: partKey, SourcePartKey: partKey,
		MediaType: "voice_note", State: attachmentpolicy.StateStored, Role: store.AttachmentRoleStandalone,
		RoleSource: store.AttachmentRoleSourceImporterSemantics,
	}))
	var attachmentID int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT id FROM attachments WHERE message_id = ? AND content_hash = ?`), messageID, hash).Scan(&attachmentID))
	if !slices.Contains(rf.parts[sourceMessageID], part) {
		rf.parts[sourceMessageID] = append(rf.parts[sourceMessageID], part)
	}
	return attachmentID, rf.writeRaw(t, messageID, sourceMessageID)
}

// audio adds a stored voice note to the message and records its occurrence.
// A nil result leaves the occurrence pending; otherwise it finishes the
// retain operation with result.
func (rf *recordingFixture) audio(
	t *testing.T, messageID int64, sourceMessageID, part, processingKey string, result *mediadelivery.Result,
) Seed {
	t.Helper()
	st := rf.Archive.Store
	attachmentID, raw := rf.storedAudio(t, messageID, sourceMessageID, part)
	hash := rf.audioHash(sourceMessageID, part)
	partKey := "beeper:mxc://audio/" + sourceMessageID + part
	rawDigest := sha256.Sum256(raw)
	revision, err := mediasubmit.MediaRevision(t.Context(), st, attachmentID)
	require.NoError(t, err)
	transcriptHash := ""
	if processingKey != "" {
		transcriptHash = strings.Repeat("b", 64)
	}
	ref := "msgvault:" + sourceMessageID + part
	mapping := mediadelivery.Mapping{
		DestinationKey: destination, OccurrenceRef: ref, Revision: revision,
		SourceType: "beeper", SourceIdentifier: "signal", SourceConversationID: "default-thread",
		SourceMessageID: sourceMessageID, SourceAttachmentID: partKey, SourcePartKey: partKey,
		MessageID: messageID, AttachmentID: attachmentID, SourceSHA256: hash, ByteLength: 44,
		RawHash: hex.EncodeToString(rawDigest[:]), TranscriptSHA256: transcriptHash,
		OccurrenceJSON: `{"ref":"` + ref + `","revision":"` + revision + `"}`, Filename: "voice.wav", MIMEType: "audio/wav",
		ProcessingKey: processingKey, ProcessingProvider: "beeper", ProcessingProfile: "supplied-transcript",
	}
	require.NoError(t, st.ReconcileBeeperMediaMapping(t.Context(), mapping))
	seed := Seed{MessageID: messageID, attachmentID: attachmentID}
	if processingKey != "" {
		inputDigest := sha256.Sum256([]byte("input-" + processingKey))
		seed.suppliedInputID = hex.EncodeToString(inputDigest[:])
		_, err := st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE beeper_media_deliveries SET supplied_input_id = ?
			WHERE destination_key = ? AND processing_key = ?`), seed.suppliedInputID, destination, processingKey)
		require.NoError(t, err)
	}
	if result == nil {
		return seed
	}
	prepared, err := st.PrepareBeeperMediaOperation(t.Context(), mediadelivery.Operation{
		Kind: mediadelivery.OperationRetain, DestinationKey: destination,
		OccurrenceRef: ref, Revision: revision,
	})
	require.NoError(t, err)
	// Preset Docbank IDs stand for Docbank reusing them for the same audio bytes.
	finished := *result
	if finished.ErrorCode == "" {
		finished.DocbankSourceID = cmp.Or(finished.DocbankSourceID, "source-"+hash[:8])
		finished.SourceVersionID = "version"
		finished.ContentVersionID = cmp.Or(finished.ContentVersionID, uuid.NewString())
		finished.DocbankOccurrenceID = "occurrence-" + hash[:8]
		finished.CoverageState = "unprocessed"
		seed.sourceID, seed.ContentVersionID = finished.DocbankSourceID, finished.ContentVersionID
	}
	applied, err := st.FinishBeeperMediaOperation(t.Context(), prepared, finished)
	require.NoError(t, err)
	require.True(t, applied)
	return seed
}

// retained adds a retained voice note whose provider transcript delivery succeeded.
func (rf *recordingFixture) retained(t *testing.T, sourceMessageID string) Seed {
	t.Helper()
	messageID := rf.message(t, sourceMessageID)
	processingKey := "delivery-" + sourceMessageID
	seed := rf.audio(t, messageID, sourceMessageID, "", processingKey, &mediadelivery.Result{VaultUID: "vault"})
	rf.deliver(t, processingKey, "succeeded")
	return seed
}

// deliver finishes the delivery for processingKey with operationState, later
// than every delivery finished before it.
func (rf *recordingFixture) deliver(t *testing.T, processingKey, operationState string) {
	t.Helper()
	st := rf.Archive.Store
	rf.finished++
	finishedAt := fmt.Sprintf("2026-01-01 00:%02d:%02d", rf.finished/60, rf.finished%60)
	result, err := st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE beeper_media_deliveries
		SET phase = 'done', operation_state = ?, updated_at = ?
		WHERE destination_key = ? AND processing_key = ?`),
		operationState, finishedAt, destination, processingKey)
	require.NoError(t, err)
	updated, err := result.RowsAffected()
	require.NoError(t, err)
	require.Equal(t, int64(1), updated, processingKey)
}

// Reader uses the fixture's archive and transcript service.
func (rf *recordingFixture) Reader(consent bool) *mediasearch.MessageRecordingReader {
	return &mediasearch.MessageRecordingReader{
		Store: rf.Archive.Store, Client: rf.client, Destination: destination, UploadConsent: consent,
	}
}
