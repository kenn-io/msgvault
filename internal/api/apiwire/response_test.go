package apiwire

import (
	"bytes"
	jsonv2 "encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type unencodableResponse struct {
	ID  int64    `json:"id"`
	Bad chan int `json:"bad"`
}

func TestMarshalAPIJSONWritesNothingOnError(t *testing.T) {
	var buf bytes.Buffer
	err := MarshalJSON(&buf, unencodableResponse{ID: 1, Bad: make(chan int)})
	require.Error(t, err)
	assert.Empty(t, buf.String(), "a failed marshal must not leave a partial body")
}

func TestWriteJSONMarshalFailureReturns500WithBody(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	rec := httptest.NewRecorder()

	WriteJSON(rec, http.StatusOK, unencodableResponse{ID: 1, Bad: make(chan int)})

	assert.Equal(http.StatusInternalServerError, rec.Code)
	var got ErrorResponse
	require.NoError(jsonv2.Unmarshal(rec.Body.Bytes(), &got), "body: %q", rec.Body.String())
	assert.Equal("internal_error", got.Error)
	assert.Equal("Failed to encode response", got.Message)
}
