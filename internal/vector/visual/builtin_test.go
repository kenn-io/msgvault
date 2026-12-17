package visual

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuiltinProvider(t *testing.T) {
	var requests []struct {
		Inputs []struct {
			Role      string `json:"role"`
			Text      string `json:"text"`
			MediaType string `json:"media_type"`
			Data      string `json:"data"`
		} `json:"inputs"`
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Inputs []struct {
				Role      string `json:"role"`
				Text      string `json:"text"`
				MediaType string `json:"media_type"`
				Data      string `json:"data"`
			} `json:"inputs"`
		}
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&request)) {
			return
		}
		requests = append(requests, request)
		values := make([]float32, 768)
		values[0] = 1
		assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"index": 0, "embedding": values}}}))
	}))
	t.Cleanup(server.Close)
	p := NewBuiltinProvider(func(_ context.Context) (string, error) { return server.URL + "/v1", nil }, server.Client(), "test")
	var data bytes.Buffer
	require.NoError(t, png.Encode(&data, image.NewRGBA(image.Rect(0, 0, 1200, 2000))))
	media := &MediaInput{Bytes: data.Bytes(), MIMEType: "image/png"}
	docs, err := p.EmbedDocuments(t.Context(), []DocumentInput{{Parts: []InputPart{{Media: media}}}})
	require.NoError(t, err)
	require.Len(t, docs[0].Vector, 1024)
	query, _, err := p.EmbedQuery(t.Context(), QueryInput{Text: "a beach"})
	require.NoError(t, err)
	require.Len(t, query, 1024)
	query, _, err = p.EmbedQuery(t.Context(), QueryInput{Image: media})
	require.NoError(t, err)
	require.Len(t, query, 1024)
	require.Len(t, requests, 3)
	assert.Equal(t, "search_query: a beach", requests[1].Inputs[0].Text)
	for _, i := range []int{0, 2} {
		input := requests[i].Inputs[0]
		assert.Equal(t, "document", input.Role)
		assert.Equal(t, "image/jpeg", input.MediaType)
		raw, err := base64.StdEncoding.DecodeString(input.Data)
		require.NoError(t, err)
		cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
		require.NoError(t, err)
		assert.Equal(t, "jpeg", format)
		assert.LessOrEqual(t, max(cfg.Width, cfg.Height), 1024)
	}
	assert.True(t, strings.HasPrefix(requests[1].Inputs[0].Text, "search_query: "))
}
