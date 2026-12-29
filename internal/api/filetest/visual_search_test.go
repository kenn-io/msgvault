package filetest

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
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/query/querytest"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/vector/visual"
)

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
	cfg := config.NewDefaultConfig()
	cfg.HomeDir = t.TempDir()
	cfg.Data.DataDir = cfg.HomeDir
	server := api.NewServerWithOptions(api.ServerOptions{Config: cfg, Store: testutil.NewTestStore(t), Engine: &fileSearchEngine{MockEngine: &querytest.MockEngine{}}, Logger: testLogger()})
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

func TestVisualCoverageScanGuardsCrossOriginAndRateLimit(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	st := testutil.NewSQLiteTestStore(t)
	srv := api.NewServerWithOptions(api.ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  st, Engine: &querytest.MockEngine{}, Logger: testLogger(),
	})
	srv.SetVisualOperations(nil, nil, nil,
		func(context.Context, bool) (visual.Status, error) { return visual.Status{}, nil }, nil)
	router := srv.Router()
	get := func(origin string) *httptest.ResponseRecorder {
		request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/multimodal/status?coverage=1", nil)
		if origin != "" {
			request.Header.Set("Origin", origin)
		}
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		return response
	}

	// An ambient cross-origin GET on a keyless loopback daemon must not be
	// able to trigger an archive-wide coverage scan.
	response := get("https://evil.example")
	require.Equal(http.StatusForbidden, response.Code, response.Body.String())
	require.Contains(response.Body.String(), "cross_origin_loopback")

	// Same-origin requests scan, and the dedicated limiter (burst 1) rejects
	// an immediate repeat even though the scan mutex is free again.
	response = get("")
	require.Equal(http.StatusOK, response.Code, response.Body.String())
	response = get("")
	require.Equal(http.StatusTooManyRequests, response.Code, response.Body.String())

	// The light status path stays unmetered.
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/multimodal/status", nil)
	light := httptest.NewRecorder()
	router.ServeHTTP(light, request)
	require.Equal(http.StatusOK, light.Code, light.Body.String())
}
