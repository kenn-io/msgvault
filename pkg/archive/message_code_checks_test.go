package archive

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/apiprotocol"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestEmbeddedServerLetsAgentsSearchOrdinaryMessages(t *testing.T) {
	st := testutil.NewTestStore(t)
	source, _, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "reader@example.com", "message", "glacier", "body")
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), `UPDATE messages SET content_changed_at = '1999-01-01 00:00:00.000'`)
	require.NoError(t, err)
	synctest.Test(t, func(t *testing.T) {
		server := NewServer(ServerOptions{
			Config: &Config{HomeDir: t.TempDir(), Server: config.ServerConfig{APIKey: "owner", AgentAccess: true}}, Store: st,
		})
		time.Sleep(time.Minute) // virtual time
		require.NoError(t, server.Shutdown(context.WithoutCancel(t.Context())))
	})
	server := NewServer(ServerOptions{
		Config: &Config{HomeDir: t.TempDir(), Server: config.ServerConfig{APIKey: "owner", AgentAccess: true}}, Store: st,
	})
	t.Cleanup(func() { assert.NoError(t, server.Shutdown(context.WithoutCancel(t.Context()))) })
	listener := httptest.NewServer(server.Router())
	t.Cleanup(listener.Close)
	owner, err := daemonclient.New(daemonclient.Config{URL: listener.URL, APIKey: "owner", AllowInsecure: true})
	require.NoError(t, err)
	t.Cleanup(func() { _ = owner.Close() })
	grant, err := owner.IssueAgentToken(t.Context(), "reader", []string{"search.read"}, []int64{source.ID}, nil, nil, time.Time{})
	require.NoError(t, err)
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/search?q=glacier", nil)
	request.Header.Set(apiprotocol.AgentTokenHeader, grant.Secret)
	response := httptest.NewRecorder()
	server.Router().ServeHTTP(response, request)
	assert.Equal(t, http.StatusOK, response.Code, response.Body.String())
	assert.Contains(t, response.Body.String(), `"subject":"glacier"`)
}
