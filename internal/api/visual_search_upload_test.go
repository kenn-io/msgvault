package api_test

import (
	"bytes"
	"context"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/vector/visual"
)

func TestVisualSearchRemovesUploadedImage(t *testing.T) {
	uploads := t.TempDir()
	t.Setenv("TMPDIR", uploads)
	t.Setenv("TMP", uploads)
	server := api.NewServerWithOptions(api.ServerOptions{
		Config: &config.Config{}, Logger: slog.New(slog.DiscardHandler),
	})
	t.Cleanup(func() { assert.NoError(t, server.Shutdown(context.WithoutCancel(t.Context()))) })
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

	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
		httpServer.URL+"/api/v1/search/attachments/visual", &upload)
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
