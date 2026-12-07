package hex

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/hex/evidence"
	"go.kenn.io/msgvault/internal/meetingcontent"
	"go.kenn.io/msgvault/internal/meetingimport"
	"go.kenn.io/msgvault/internal/store"
)

func TestHexObservedTranscriptSpanMetrics(t *testing.T) {
	must := require.New(t)

	st, imp, opts := importFixture(t)
	dir := filepath.Join(opts.MeetingsDir, "span")
	must.NoError(os.Mkdir(dir, 0700))
	manifest := Manifest{SchemaVersion: 1, ID: "span", Title: "Interrupted call", Status: "interrupted", CreatedAtMS: 1790000000000}
	data, err := json.Marshal(manifest)
	must.NoError(err)
	must.NoError(os.WriteFile(filepath.Join(dir, "manifest.json"), data, 0600))
	must.NoError(os.WriteFile(filepath.Join(dir, "transcript.rolling.ndjson"), []byte("{\"source\":\"system\",\"start_ms\":60000,\"end_ms\":61000,\"text\":\"One second of speech\"}\n"), 0600))
	_, err = imp.ImportRemote(t.Context(), RemoteRequest{Action: "register", Source: meetingimport.Source{Identifier: opts.Identifier, AccountEmail: opts.AccountEmail}})
	must.NoError(err)
	sum, err := ScanRemote(t.Context(), opts, imp.ImportRemote)
	must.NoError(err)
	id := messageID(t, st, sum.SourceID, "span")
	ids := []int64{id}
	metrics, err := st.GetMeetingMetricsContext(t.Context(), store.MeetingQueryScope{MessageIDs: &ids})
	must.NoError(err)
	assert.InDelta(t, 1.0, metrics.Totals.TotalKnownSeconds, 0.001, "transcript-span excludes the unobserved first minute")
}

// Hex #1462 writes imported audio as a system track with imported=true.
// Its public schema labels those turns Speaker, not the recorded-call Them.
func TestHexImportedAudioSpeaker(t *testing.T) {
	st, imp, opts := importFixture(t)
	_, err := imp.ImportRemote(t.Context(), RemoteRequest{Action: "register", Source: meetingimport.Source{Identifier: opts.Identifier, AccountEmail: opts.AccountEmail}})
	require.NoError(t, err)
	for _, tc := range []struct{ id, flag, source, speaker string }{
		{"imported", `,"imported":true`, "system", "Speaker"},
		{"recorded-system", "", "system", "Them"},
		{"recorded-microphone", "", "microphone", "You"},
	} {
		dir := filepath.Join(opts.MeetingsDir, tc.id)
		require.NoError(t, os.Mkdir(dir, 0700))
		manifest := `{"schema_version":1,"id":"` + tc.id + `","title":"Synthetic audio","status":"complete","created_at_ms":1790000000000` + tc.flag + `}`
		require.NoError(t, os.WriteFile(filepath.Join(dir, "manifest.json"), []byte(manifest), 0600))
		transcript := `{"source":"` + tc.source + `","start_ms":0,"end_ms":1000,"text":"Synthetic speech"}` + "\n"
		require.NoError(t, os.WriteFile(filepath.Join(dir, "transcript.ndjson"), []byte(transcript), 0600))
		sum, err := ScanRemote(t.Context(), opts, func(ctx context.Context, request RemoteRequest) (RemoteResult, error) {
			wire, marshalErr := json.Marshal(request)
			require.NoError(t, marshalErr)
			decoded, decodeErr := DecodeRemoteRequest(bytes.NewReader(wire), MaxRemoteRequestBytes)
			require.NoError(t, decodeErr)
			return imp.ImportRemote(ctx, decoded)
		})
		require.NoError(t, err)
		id := messageID(t, st, sum.SourceID, tc.id)
		body, err := st.GetMessageBodyText(t.Context(), id)
		require.NoError(t, err)
		assert.Contains(t, body, tc.speaker+": Synthetic speech")
		raw, err := st.GetMessageRaw(id)
		require.NoError(t, err)
		envelope, err := evidence.Decode(raw)
		require.NoError(t, err)
		assert.Equal(t, tc.id == "imported", envelope.Meeting.Manifest.Imported)
		assert.Equal(t, evidence.Version, envelope.Version)
		content := meetingcontent.Decode(RawFormat, raw, nil)
		require.Len(t, content.Transcript.Segments, 1)
		assert.Equal(t, tc.speaker, content.Transcript.Segments[0].Speaker)
		assert.Contains(t, content.Transcript.Text, tc.speaker+": Synthetic speech")
	}
}
