package meetingcontent

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHexDecodeFutureVersionUnavailable(t *testing.T) {
	content := Decode("hex_json", []byte(`{"version":3}`), nil)
	assert.Equal(t, StateUnavailable, content.Transcript.State)
	assert.Equal(t, "unsupported_version", content.Transcript.Reason)
	assert.Equal(t, "unsupported_version", content.ActionReason)
}

func TestHexDecodeTypedEnvelope(t *testing.T) {
	must, check := require.New(t), assert.New(t)
	content := Decode("hex_json", []byte(`{"version":1,"meeting":{"manifest":{"schema_version":1,"id":"synthetic","title":"Example call","status":"complete","created_at_ms":1790000000000},"transcript_state":"final","entries":[{"source":"system","start_ms":0,"end_ms":1000,"text":"Synthetic decoded words"}]}}`), nil)
	must.Equal(StateAvailable, content.Transcript.State)
	must.Len(content.Transcript.Segments, 1)
	check.Equal("Synthetic decoded words", content.Transcript.Segments[0].Text)
	check.Equal("Them", content.Transcript.Segments[0].Speaker)
	check.Empty(content.Transcript.Reason)
}

func TestHexDecodeNotesFileStandsInForChapters(t *testing.T) {
	check := assert.New(t)
	manifest := `"manifest":{"schema_version":1,"id":"synthetic","title":"Example call","status":"complete","created_at_ms":1790000000000,"calendar":{"title":"Planning"},"chapters":[{"title":"Opening","start_ms":0}]}`
	content := Decode("hex_json", []byte(`{"version":1,"meeting":{`+manifest+`,"transcript_state":"missing","notes_file":"# Example call\n\nEdited by hand."}}`), nil)
	check.Equal(StateAvailable, content.Notes.State)
	check.Contains(content.Notes.Text, "Calendar: Planning")
	check.Contains(content.Notes.Text, "Edited by hand.")
	check.NotContains(content.Notes.Text, "Opening")

	content = Decode("hex_json", []byte(`{"version":1,"meeting":{`+manifest+`,"transcript_state":"missing"}}`), nil)
	check.Contains(content.Notes.Text, "Opening")
}

func TestRenderPrintsEachTranscriptUtteranceOnce(t *testing.T) {
	tests := []struct {
		name, rawFormat, raw string
		utterances           []string
	}{
		{
			name: "hex", rawFormat: "hex_json",
			raw:        `{"version":1,"meeting":{"manifest":{"schema_version":1,"id":"synthetic","title":"Example call","status":"complete","created_at_ms":1790000000000},"transcript_state":"final","entries":[{"source":"microphone","start_ms":0,"end_ms":1000,"text":"First utterance"},{"source":"system","start_ms":1000,"end_ms":2000,"text":"Second utterance"}]}}`,
			utterances: []string{"You: First utterance", "Them: Second utterance"},
		},
		{
			name: "circleback segments", rawFormat: "circleback_json",
			raw:        `{"meeting":{"summary":"Summary"},"transcript":{"transcript":[{"speaker":"Morgan Example","text":"First utterance","start":0},{"speaker":"Riley Example","text":"Second utterance","start":1}]}}`,
			utterances: []string{"Morgan Example: First utterance", "Riley Example: Second utterance"},
		},
		{
			name: "whole text only", rawFormat: "circleback_json",
			raw:        `{"meeting":{"summary":"Summary"},"transcript":{"text":"First utterance\nSecond utterance"}}`,
			utterances: []string{"First utterance\nSecond utterance"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			entry := renderEntry(71, "Example call", Decode(tc.rawFormat, []byte(tc.raw), nil))
			result, err := Render("archive", []Entry{entry}, PacketOptions{Format: FormatMarkdown, IncludeTranscript: true, MaxBytes: 8192})
			require.NoError(t, err)
			for _, utterance := range tc.utterances {
				assert.Equal(t, 1, strings.Count(result.Content, utterance), "%q in:\n%s", utterance, result.Content)
			}
		})
	}
}

// Bland can join an untimed call transcript with a timed transfer transcript,
// so its whole text can hold speech that no segment has.
func TestRenderKeepsTranscriptTextMissingFromSegments(t *testing.T) {
	content := Decode("bland_call_json", []byte(`{"version":1,"content":{"summary":{"state":"empty"},"notes":{"state":"unsupported"},"transcript":{"state":"available","text":"Speech before the transfer\nagent: Speech after the transfer","segments":[{"speaker":"agent","text":"Speech after the transfer","offset_seconds":12}]},"actions":[],"action_coverage":"unsupported"}}`), nil)
	result, err := Render("archive", []Entry{renderEntry(72, "Example call", content)}, PacketOptions{Format: FormatMarkdown, IncludeTranscript: true, MaxBytes: 8192})
	require.NoError(t, err)
	assert.Contains(t, result.Content, "Speech before the transfer")
	assert.Contains(t, result.Content, "[offset 12s] agent: Speech after the transfer")
}
