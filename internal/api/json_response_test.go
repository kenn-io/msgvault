package api

import (
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/api/apiwire"
)

const truncatedEmojiSnippet = "Calendar: lunch \xf0\x9f" // an emoji cut after two bytes

func TestWriteJSONReplacesInvalidUTF8(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	rec := httptest.NewRecorder()

	apiwire.WriteJSON(rec, http.StatusOK, cliMessageResponse{ID: 7, Subject: "ok", Snippet: truncatedEmojiSnippet, BodyText: "tail"})

	assert.Equal(http.StatusOK, rec.Code)
	assert.Equal("nosniff", rec.Header().Get("X-Content-Type-Options"))
	assert.True(jsontext.Value(rec.Body.Bytes()).IsValid(), "body: %q", rec.Body.String())
	var got cliMessageResponse
	require.NoError(jsonv2.Unmarshal(rec.Body.Bytes(), &got))
	assert.Equal(int64(7), got.ID)
	assert.Equal("Calendar: lunch ��", got.Snippet)
	assert.Equal("tail", got.BodyText, "fields after the bad one must be present")
}

type ndjsonTestEvent struct {
	Line string `json:"line"`
}

func TestCLINDJSONEventWriterReplacesInvalidUTF8(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	rec := httptest.NewRecorder()
	write := newCLINDJSONEventWriter[ndjsonTestEvent](rec)

	require.NoError(write(ndjsonTestEvent{Line: truncatedEmojiSnippet}))
	require.NoError(write(ndjsonTestEvent{Line: "next"}))

	lines := strings.Split(strings.TrimSpace(rec.Body.String()), "\n")
	require.Len(lines, 2)
	for _, line := range lines {
		assert.True(jsontext.Value(line).IsValid(), "line: %q", line)
	}
	var first ndjsonTestEvent
	require.NoError(jsonv2.Unmarshal([]byte(lines[0]), &first))
	assert.Equal("Calendar: lunch ��", first.Line)
	assert.Contains(lines[1], `"next"`)
}
