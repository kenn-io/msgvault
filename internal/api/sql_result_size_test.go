package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/query"
)

func TestSQLQueryReportsResultThatIsTooLarge(t *testing.T) {
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Logger: testLogger(),
		SQLQueryRunner: func(context.Context, string, bool) (*query.QueryResult, *CacheBuildAccepted, error) {
			return nil, nil, fmt.Errorf("run query: %w", query.ErrSQLResultTooLarge)
		},
	})
	t.Cleanup(func() { require.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context()))) })
	response := httptest.NewRecorder()
	srv.Router().ServeHTTP(response, loopbackRequest(t.Context(), queryEndpointPath, []byte(`{"sql":"SELECT 1"}`)))
	assert.Equal(t, http.StatusBadRequest, response.Code)
	assert.Contains(t, response.Body.String(), `"result_too_large"`)
	assert.Contains(t, response.Body.String(), "add a LIMIT")
}
