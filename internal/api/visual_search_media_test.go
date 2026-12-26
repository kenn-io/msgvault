package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"image/png"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/query/querytest"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/vector/visual"
)

func TestVisualSearchRequestMediaTypes(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	var upload bytes.Buffer
	form := multipart.NewWriter(&upload)
	file, err := form.CreateFormFile("image", "query.png")
	require.NoError(err)
	require.NoError(png.Encode(file, image.NewRGBA(image.Rect(0, 0, 2, 2))))
	// An invalid filter proves the upload reached image decoding and form
	// parsing without requiring an embedding provider or a populated index.
	require.NoError(form.WriteField("limit", "invalid"))
	require.NoError(form.Close())

	for _, tc := range []struct {
		name        string
		contentType string
		body        string
		status      int
		code        string
	}{
		{"multipart image", form.FormDataContentType(), upload.String(), http.StatusBadRequest, "invalid_limit"},
		{"JSON text", "application/json; charset=utf-8", `{"text":"a tree","source_id":-1}`, http.StatusBadRequest, "invalid_visual_filter"},
		{"undeclared type", "text/plain", `{"text":"a tree"}`, http.StatusUnsupportedMediaType, "unsupported_media_type"},
		{"missing type", "", `{"text":"a tree"}`, http.StatusUnsupportedMediaType, "unsupported_media_type"},
		{"malformed type", "multipart/form-data; boundary", upload.String(), http.StatusUnsupportedMediaType, "unsupported_media_type"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, _ := newTestServerWithMockStore(t)
			server.SetVisualSearch(&visual.SearchService{})
			request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/search/attachments/visual", strings.NewReader(tc.body))
			request.Header.Set("Content-Type", tc.contentType)
			response := httptest.NewRecorder()
			server.Router().ServeHTTP(response, request)

			assert.Equal(t, tc.status, response.Code, response.Body.String())
			assert.Contains(t, response.Body.String(), `"error":"`+tc.code+`"`)
		})
	}
}

type imageQueryTestBackend struct{}

func (imageQueryTestBackend) PutUnpublished(context.Context, visual.VectorToken, []float32) error {
	return nil
}
func (imageQueryTestBackend) DeleteTokens(context.Context, []visual.VectorToken) error { return nil }
func (imageQueryTestBackend) Search(context.Context, visual.SearchRequest) ([]visual.Hit, error) {
	return nil, nil
}
func (imageQueryTestBackend) LoadOwnerVector(context.Context, visual.GenerationID, visual.Owner) ([]float32, error) {
	return nil, nil
}

func TestLargeVisualQueryUsesActiveProviderPolicy(t *testing.T) {
	var imageBytes bytes.Buffer
	require.NoError(t, png.Encode(&imageBytes, image.NewRGBA(image.Rect(0, 0, 4001, 4000))))
	provider, err := visual.NewKitProvider("kit", "https://embed.example.com/v1", "model", 2, "", nil, "generation")
	require.NoError(t, err)
	kit, err := visual.NewSearchService(&store.Store{}, provider, imageQueryTestBackend{}, true)
	require.NoError(t, err)
	server := NewServerWithOptions(ServerOptions{Config: config.NewDefaultConfig(), Store: &mockStore{}, Engine: &fileSearchEngine{MockEngine: &querytest.MockEngine{}}, Logger: testLogger()})
	reached := 0
	kit.SetScopeCheck(func(context.Context) error { reached++; return errors.New("test scope reached") })
	server.SetVisualSearch(kit)
	var upload bytes.Buffer
	form := multipart.NewWriter(&upload)
	file, err := form.CreateFormFile("image", "query.png")
	require.NoError(t, err)
	_, err = file.Write(imageBytes.Bytes())
	require.NoError(t, err)
	require.NoError(t, form.WriteField("limit", "10"))
	require.NoError(t, form.Close())
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/search/attachments/visual", &upload)
	request.Header.Set("Content-Type", form.FormDataContentType())
	response := httptest.NewRecorder()
	server.Router().ServeHTTP(response, request)
	assert.Equal(t, 1, reached, response.Body.String())
	body := fmt.Sprintf(`{"predicate":{},"visual_image_base64":%q,"limit":10}`, base64.StdEncoding.EncodeToString(imageBytes.Bytes()))
	request = httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/files/search", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	response = httptest.NewRecorder()
	server.Router().ServeHTTP(response, request)
	assert.Equal(t, 2, reached, response.Body.String())
}

func TestFileSearchInvalidImageWithoutVisualService(t *testing.T) {
	server, _ := newTestServerWithMockStore(t)
	body := fmt.Sprintf(`{"predicate":{},"visual_image_base64":%q}`, base64.StdEncoding.EncodeToString([]byte("not an image")))
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/files/search", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	server.Router().ServeHTTP(response, request)
	assert.Equal(t, http.StatusUnsupportedMediaType, response.Code, response.Body.String())
	assert.Contains(t, response.Body.String(), "unsupported_image_query")
}

func TestVisualSearchRemovesUploadedImage(t *testing.T) {
	uploads := t.TempDir()
	t.Setenv("TMPDIR", uploads)
	t.Setenv("TMP", uploads)
	server, _ := newTestServerWithMockStore(t)
	server.SetVisualSearch(&visual.SearchService{})
	var upload bytes.Buffer
	form := multipart.NewWriter(&upload)
	file, err := form.CreateFormFile("image", "query.png")
	require.NoError(t, err)
	// One byte more than the handler keeps in memory.
	_, err = file.Write(make([]byte, 1<<20+1))
	require.NoError(t, err)
	require.NoError(t, form.Close())
	httpServer := httptest.NewServer(server.Router())
	t.Cleanup(httpServer.Close)

	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, httpServer.URL+"/api/v1/search/attachments/visual", &upload)
	require.NoError(t, err)
	request.Header.Set("Content-Type", form.FormDataContentType())
	response, err := httpServer.Client().Do(request)
	require.NoError(t, err)
	require.NoError(t, response.Body.Close())
	httpServer.Close()

	assert.Equal(t, http.StatusUnsupportedMediaType, response.StatusCode)
	left, err := os.ReadDir(uploads)
	require.NoError(t, err)
	assert.Empty(t, left)
}
