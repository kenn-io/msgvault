package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/querytest"
	"go.kenn.io/msgvault/internal/store"
)

const rangeTestContent = "0123456789abcdefghij"

// rangeTestServers returns one server per kind of storage a download reads:
// a loose file, which can seek, and a packed blob, which is a stream.
func rangeTestServers(t *testing.T) map[string]struct {
	srv  *Server
	path string
	hash string
} {
	t.Helper()
	looseHash := strings.Repeat("a1", 32)
	loose, cfg := newAttachmentTestServer(t, &querytest.MockEngine{
		AttachmentsByHash: map[string][]query.AttachmentInfo{
			looseHash: {{ID: 7, Filename: "clip.mp4", MimeType: "video/mp4", Size: int64(len(rangeTestContent)), ContentHash: looseHash}},
		},
	})
	seedAttachmentFile(t, cfg, looseHash, []byte(rangeTestContent))

	packedHash := strings.Repeat("b2", 32)
	packed := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store: &fileCatalogStore{mockStore: &mockStore{}, files: map[int64]store.FileMetadata{
			7: {ID: 7, MessageID: 11, ConversationID: 21, Filename: "clip.mp4", MimeType: "video/mp4", ContentHash: packedHash},
		}},
		Engine: &querytest.MockEngine{}, BlobStore: fixedFileBlobStore{content: []byte(rangeTestContent)}, Logger: testLogger(),
	})
	return map[string]struct {
		srv  *Server
		path string
		hash string
	}{
		"loose file":          {loose, "/api/v1/attachments/" + looseHash + "/content", looseHash},
		"packed blob":         {packed, "/api/v1/files/7/content", packedHash},
		"loose file for CLI":  {loose, "/api/v1/cli/attachment?content_hash=" + looseHash, looseHash},
		"packed blob for CLI": {packed, "/api/v1/cli/attachment?content_hash=" + packedHash, packedHash},
	}
}

func download(t *testing.T, srv *Server, path string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil)
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	resp := httptest.NewRecorder()
	srv.Router().ServeHTTP(resp, req)
	return resp
}

func TestDownloadContinuesFromTheBytesAlreadyReceived(t *testing.T) {
	t.Parallel()
	for name, tc := range rangeTestServers(t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			whole := download(t, tc.srv, tc.path, nil)
			require.Equal(t, http.StatusOK, whole.Code, whole.Body.String())
			assert.Equal(t, "bytes", whole.Header().Get("Accept-Ranges"))
			assert.Equal(t, `"`+tc.hash+`"`, whole.Header().Get("ETag"))
			assert.Equal(t, "20", whole.Header().Get("Content-Length"))
			assert.Equal(t, rangeTestContent, whole.Body.String())

			// The client kept the first 12 bytes of a download that broke.
			rest := download(t, tc.srv, tc.path, map[string]string{
				"Range": "bytes=12-", "If-Range": whole.Header().Get("ETag"),
			})

			require.Equal(t, http.StatusPartialContent, rest.Code, rest.Body.String())
			assert.Equal(t, "bytes 12-19/20", rest.Header().Get("Content-Range"))
			assert.Equal(t, "8", rest.Header().Get("Content-Length"))
			assert.Equal(t, whole.Header().Get("Content-Type"), rest.Header().Get("Content-Type"))
			assert.Equal(t, "cdefghij", rest.Body.String())
		})
	}
}

func TestDownloadServesTheRangeAPlayerSeeksTo(t *testing.T) {
	t.Parallel()
	for name, tc := range rangeTestServers(t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			middle := download(t, tc.srv, tc.path, map[string]string{"Range": "bytes=4-9"})
			require.Equal(t, http.StatusPartialContent, middle.Code, middle.Body.String())
			assert.Equal(t, "bytes 4-9/20", middle.Header().Get("Content-Range"))
			assert.Equal(t, "456789", middle.Body.String())

			tail := download(t, tc.srv, tc.path, map[string]string{"Range": "bytes=-3"})
			require.Equal(t, http.StatusPartialContent, tail.Code, tail.Body.String())
			assert.Equal(t, "bytes 17-19/20", tail.Header().Get("Content-Range"))
			assert.Equal(t, "hij", tail.Body.String())
		})
	}
}

func TestDownloadSendsTheWholeContentWhenARangeCannotBeHonored(t *testing.T) {
	t.Parallel()
	for name, tc := range rangeTestServers(t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for reason, headers := range map[string]map[string]string{
				"the content changed since the client's copy": {"Range": "bytes=12-", "If-Range": `"` + strings.Repeat("0", 64) + `"`},
				"several ranges in one request":               {"Range": "bytes=0-1,5-6"},
			} {
				resp := download(t, tc.srv, tc.path, headers)
				require.Equal(t, http.StatusOK, resp.Code, reason)
				assert.Equal(t, rangeTestContent, resp.Body.String(), reason)
				assert.Empty(t, resp.Header().Get("Content-Range"), reason)
			}
		})
	}
}

func TestDownloadRejectsARangePastTheEnd(t *testing.T) {
	t.Parallel()
	for name, tc := range rangeTestServers(t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			resp := download(t, tc.srv, tc.path, map[string]string{"Range": "bytes=20-"})

			assert.Equal(t, http.StatusRequestedRangeNotSatisfiable, resp.Code)
			assert.Equal(t, "bytes */20", resp.Header().Get("Content-Range"))
		})
	}
}
