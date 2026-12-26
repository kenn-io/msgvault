package visual

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document/media/mediatest"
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
	p := NewBuiltinProvider(func(context.Context, bool) (string, error) { return server.URL + "/v1", nil }, server.Client(), "test")
	media := &MediaInput{Bytes: mediatest.PNG(1200, 2000, color.White), MIMEType: "image/png"}
	docs, err := p.EmbedDocuments(t.Context(), []DocumentInput{{Parts: []InputPart{{Media: media}}}})
	require.NoError(t, err)
	require.Len(t, docs[0].Vector, 1024)
	query, _, err := p.EmbedQuery(t.Context(), QueryInput{Text: "a beach"})
	require.NoError(t, err)
	require.Len(t, query, 1024)
	require.Len(t, requests, 2)
	assert.Equal(t, "search_query: a beach", requests[1].Inputs[0].Text)
	input := requests[0].Inputs[0]
	assert.Equal(t, "document", input.Role)
	assert.Equal(t, "image/jpeg", input.MediaType)
	raw, err := base64.StdEncoding.DecodeString(input.Data)
	require.NoError(t, err)
	cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
	require.NoError(t, err)
	assert.Equal(t, "jpeg", format)
	assert.LessOrEqual(t, max(cfg.Width, cfg.Height), 1024)
}

func TestBuiltinProviderReconnects(t *testing.T) {
	media := &MediaInput{Bytes: mediatest.PNG(2, 2, color.White), MIMEType: "image/png"}
	for _, tc := range []struct {
		name  string
		embed func(context.Context, *BuiltinProvider) error
	}{
		{"documents", func(ctx context.Context, p *BuiltinProvider) error {
			_, err := p.EmbedDocuments(ctx, []DocumentInput{{Parts: []InputPart{{Media: media}}}})
			return err
		}},
		{"text query", func(ctx context.Context, p *BuiltinProvider) error {
			_, _, err := p.EmbedQuery(ctx, QueryInput{Text: "beach"})
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				values := make([]float32, 768)
				values[0] = 1
				assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"index": 0, "embedding": values}}}))
			})
			first := httptest.NewServer(handler)
			t.Cleanup(first.Close)
			endpoint := first.URL + "/v1"
			p := NewBuiltinProvider(func(context.Context, bool) (string, error) { return endpoint, nil }, first.Client(), "test")
			require.NoError(t, tc.embed(t.Context(), p))
			second := httptest.NewServer(handler)
			t.Cleanup(second.Close)
			first.Close()
			require.NotEqual(t, first.URL, second.URL)
			endpoint = second.URL + "/v1"
			require.ErrorIs(t, tc.embed(t.Context(), p), ErrProviderRetryable)
			require.NoError(t, tc.embed(t.Context(), p))
		})
	}
}

func TestBuiltinDocumentConnectPreservesCancellation(t *testing.T) {
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
		t.Run(cause.Error(), func(t *testing.T) {
			p := NewBuiltinProvider(func(context.Context, bool) (string, error) { return "", cause }, nil, "test")
			_, err := p.EmbedDocuments(t.Context(), nil)
			require.ErrorIs(t, err, cause)
			require.ErrorIs(t, err, ErrProviderConfiguration)
		})
	}
}

func TestBuiltinJPEGOrientationAndTransparency(t *testing.T) {
	jpeg := mediatest.JPEG(4, 2, color.White)
	// EXIF orientation 6 rotates the stored landscape image 90 degrees clockwise.
	exif := []byte{0xff, 0xe1, 0, 34, 'E', 'x', 'i', 'f', 0, 0, 'I', 'I', 42, 0, 8, 0, 0, 0, 1, 0, 0x12, 1, 3, 0, 1, 0, 0, 0, 6, 0, 0, 0, 0, 0, 0, 0}
	oriented := append(append(append([]byte{}, jpeg[:2]...), exif...), jpeg[2:]...)
	output, err := builtinJPEG(&MediaInput{Bytes: oriented})
	require.NoError(t, err)
	img, _, err := image.Decode(bytes.NewReader(output.Bytes))
	require.NoError(t, err)
	assert.Equal(t, image.Rect(0, 0, 2, 4), img.Bounds())

	output, err = builtinJPEG(&MediaInput{Bytes: mediatest.PNG(2, 2, color.Transparent)})
	require.NoError(t, err)
	img, _, err = image.Decode(bytes.NewReader(output.Bytes))
	require.NoError(t, err)
	r, g, b, _ := img.At(0, 0).RGBA()
	assert.Greater(t, r, uint32(64000))
	assert.Greater(t, g, uint32(64000))
	assert.Greater(t, b, uint32(64000))
}

func TestBuiltinConnectWaitHonorsCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		done := make(chan error, 1)
		p := NewBuiltinProvider(func(context.Context, bool) (string, error) {
			close(started)
			<-release
			return "http://example.test/v1", nil
		}, nil, "test")
		go func() { done <- p.Connect(t.Context()) }()
		<-started
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		result := make(chan error, 1)
		go func() { result <- p.Connect(ctx) }()
		synctest.Wait()
		var err error
		select {
		case err = <-result:
		default:
			assert.Fail(t, "waiting connect ignored cancellation")
		}
		close(release)
		require.NoError(t, <-done)
		require.ErrorIs(t, err, context.Canceled)
	})
}

func TestBuiltinDocumentMissingModels(t *testing.T) {
	p := NewBuiltinProvider(func(_ context.Context, download bool) (string, error) {
		assert.False(t, download)
		return "", ErrModelsMissing
	}, nil, "test")
	_, err := p.EmbedDocuments(t.Context(), nil)
	require.ErrorIs(t, err, ErrProviderConfiguration)
	assert.ErrorContains(t, err, "Run an image search or build the visual index")
}

func TestBuiltinConnectDuringDownload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		p := NewBuiltinProvider(func(_ context.Context, download bool) (string, error) {
			assert.True(t, download)
			<-release
			return "http://example.test/v1", nil
		}, nil, "test")
		done := make(chan error, 1)
		go func() { done <- p.Download(t.Context()) }()
		synctest.Wait()
		err := p.Connect(t.Context())
		close(release)
		require.ErrorIs(t, err, ErrModelsMissing)
		require.NoError(t, <-done)
		assert.NoError(t, p.Connect(t.Context()))
	})
}
