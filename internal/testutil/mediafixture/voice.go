// Package mediafixture provides synthetic voice notes for archive and scheduler tests.
package mediafixture

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/attachmentstore"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/packcatalog"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

// StoredBeeperVoiceNote writes the message, raw JSON, attachment row and
// loose CAS blob for one captured WAV voice note.
func StoredBeeperVoiceNote(t *testing.T) (*store.Store, *attachmentstore.Store) {
	t.Helper()
	f := storetest.New(t)
	_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(
		`UPDATE sources SET source_type = 'beeper', identifier = ? WHERE id = ?`), "signal", f.Source.ID)
	require.NoError(t, err)
	messageID := f.CreateMessage("voice1")
	raw, err := json.Marshal(map[string]any{
		"id": "voice1", "timestamp": "2026-09-16T10:11:12.123Z",
		"attachments": []map[string]any{{"id": "mxc://beeper.local/voice1", "type": "audio",
			"isVoiceNote": true, "mimeType": "audio/wav", "fileName": "voice.wav"}},
	})
	require.NoError(t, err)
	require.NoError(t, f.Store.UpsertMessageRawWithFormat(messageID, raw, "beeper_json"))
	wav := VoiceNoteWAV()
	digest := sha256.Sum256(wav)
	hash := hex.EncodeToString(digest[:])
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, hash[:2]), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, hash[:2], hash), wav, 0o600))
	require.NoError(t, f.Store.UpsertAttachmentRecord(t.Context(), messageID, store.AttachmentWrite{
		Filename: "voice.wav", MIMEType: "audio/wav", StoragePath: hash[:2] + "/" + hash, ContentHash: hash,
		Size: int64(len(wav)), SourceAttachmentID: "beeper:mxc://beeper.local/voice1",
		SourcePartKey: "beeper:mxc://beeper.local/voice1", MediaType: "voice_note",
		State: attachmentpolicy.StateStored, Role: store.AttachmentRoleStandalone,
		RoleSource: store.AttachmentRoleSourceImporterSemantics,
	}))
	blobs, err := attachmentstore.New(packcatalog.New(f.Store), dir)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, blobs.Close()) })
	return f.Store, blobs
}

// VoiceNoteWAV returns 100 milliseconds of silent, mono 8 kHz PCM audio.
func VoiceNoteWAV() []byte {
	const audioBytes = 1600
	data := make([]byte, 44+audioBytes)
	copy(data[0:4], "RIFF")
	binary.LittleEndian.PutUint32(data[4:8], 36+audioBytes)
	copy(data[8:16], "WAVEfmt ")
	binary.LittleEndian.PutUint32(data[16:20], 16)
	binary.LittleEndian.PutUint16(data[20:22], 1)
	binary.LittleEndian.PutUint16(data[22:24], 1)
	binary.LittleEndian.PutUint32(data[24:28], 8000)
	binary.LittleEndian.PutUint32(data[28:32], 16000)
	binary.LittleEndian.PutUint16(data[32:34], 2)
	binary.LittleEndian.PutUint16(data[34:36], 16)
	copy(data[36:40], "data")
	binary.LittleEndian.PutUint32(data[40:44], audioBytes)
	return data
}
