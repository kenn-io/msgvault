package taskclient

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPrivateNetworkKataConnection(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertions.Equal("kata:7777", r.Host)
		assertions.Equal("Bearer synthetic-key", r.Header.Get("Authorization"))
		assertions.Nil(r.URL.User)
		switch r.URL.Path {
		case "/api/v1/health":
			writeTestJSON(t, w, map[string]any{"api_schema_version": "0.21.0"})
		case "/api/v1/projects":
			writeTestJSON(t, w, map[string]any{"projects": []any{map[string]any{"id": 1, "uid": "project-uid", "name": "msgvault", "active": true}}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", server.Listener.Addr().String())
	}}
	t.Cleanup(transport.CloseIdleConnections)
	cfg := IntegrationConfig{Enabled: true, Endpoint: "http://kata:7777", APIKey: "synthetic-key", DefaultProject: "msgvault", HTTPClient: &http.Client{Transport: transport}}
	_, err := ConnectKata(t.Context(), cfg)
	requirements.ErrorIs(err, ErrInsecureEndpoint)
	cfg.TrustPrivateNetwork = true
	client, err := ConnectKata(t.Context(), cfg)
	requirements.NoError(err)
	assertions.Equal(EndpointPrivateHTTP, client.transport.EndpointKind())
	assertions.Equal(StateReady, EvaluateKata(t.Context(), cfg).State)
	// The shared configuration type must not opt generic tasks into this policy.
	_, _, err = Connect(t.Context(), cfg)
	requirements.ErrorIs(err, ErrInsecureEndpoint)
	cfg.APIKey = ""
	_, err = ConnectKata(t.Context(), cfg)
	requirements.ErrorIs(err, ErrAuthenticationRequired)
}

// These responses exercise compatibility and error classification at the native
// HTTP boundary. The personagenda package runs issue operations against real Kata.
func TestConnectKataChecksNativeSchemaAndProject(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name, schema, project string
		healthStatus          int
		wantErr               error
		wantState             State
	}{
		{"ready", "0.21.0", "msgvault", 200, nil, StateReady},
		{"project with slash", "0.21.0", "team/docs", 200, nil, StateReady},
		{"newer schema", "0.22.0", "msgvault", 200, nil, StateReady},
		{"old schema", "0.20.0", "msgvault", 200, ErrIncompatible, StateIncompatible},
		{"malformed schema", "not-a-version", "msgvault", 200, ErrIncompatible, StateIncompatible},
		{"missing native API", "", "msgvault", 404, ErrIncompatible, StateIncompatible},
		{"authentication", "", "msgvault", 401, ErrAuthenticationRequired, StateAuthenticationRequired},
		{"unavailable", "", "msgvault", 503, ErrUnreachable, StateUnreachable},
		{"wrong project", "0.21.0", "other", 200, ErrWrongProject, StateWrongProject},
		{"missing project", "0.21.0", "", 200, ErrWrongProject, StateWrongProject},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			t.Parallel()
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/health":
					w.WriteHeader(tt.healthStatus)
					if tt.healthStatus == 200 {
						writeTestJSON(t, w, map[string]any{"api_schema_version": tt.schema})
					}
				case "/api/v1/projects":
					writeTestJSON(t, w, map[string]any{"projects": []any{map[string]any{"id": 1, "uid": "project-uid", "name": "msgvault", "active": true}, map[string]any{"id": 2, "uid": "docs-project-uid", "name": "team/docs", "active": true}}})
				case "/api/v1/projects/2/issues/abcd":
					http.NotFound(w, r)
				default:
					assert.Fail("unexpected native request", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(server.Close)
			cfg := IntegrationConfig{Enabled: true, Endpoint: server.URL, DefaultProject: tt.project, HTTPClient: server.Client()}
			client, err := ConnectKata(t.Context(), cfg)
			if tt.wantErr == nil {
				require.NoError(err)
				require.NotNil(client)
			} else {
				require.ErrorIs(err, tt.wantErr)
				assert.Nil(client)
			}
			if tt.project == "team/docs" {
				_, err = client.GetTask(t.Context(), tt.project, "abcd")
				require.ErrorIs(err, ErrNotFound)
				_, err = client.GetTask(t.Context(), "", "abcd")
				require.ErrorIs(err, ErrWrongProject)
			}
			assert.Equal(tt.wantState, EvaluateKata(t.Context(), cfg).State)
		})
	}
}

func TestKataResolveProjectLargeList(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		assert.Equal(t, "/api/v1/projects", r.URL.Path)
		writeTestJSON(t, w, map[string]any{"projects": []any{
			map[string]any{"id": 1, "name": "other", "active": true},
			map[string]any{"id": 2, "name": "target", "active": true},
		}})
	}))
	t.Cleanup(server.Close)
	client := &KataClient{transport: newLoopbackClient(t, server.URL, "test-key", func(options *ClientOptions) {
		options.MaxResponseBytes = 64
	})}
	id, err := client.resolveProject(t.Context(), "target")
	require.NoError(t, err)
	assert.EqualValues(t, 2, id)
}

func TestKataRejectsIssueIdentifiersWithPathDelimiters(t *testing.T) {
	require := require.New(t)
	var requestCount atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestCount.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)
	client := &KataClient{transport: newLoopbackClient(t, server.URL, "rejection-test-key", nil), project: "test-project", projectID: 1}
	for _, invalid := range []string{"", ".", "..", "a/b", `a\b`, "a?b", "a#b"} {
		_, err := client.GetTask(t.Context(), "test-project", invalid)
		require.ErrorIs(err, ErrInvalidRef, "task %q", invalid)
		_, err = client.MutateMetadata(t.Context(), "test-project", invalid, "1", map[string]any{"example.key": "value"})
		require.ErrorIs(err, ErrInvalidRef, "metadata task %q", invalid)
		err = client.AddComment(t.Context(), "test-project", invalid, "comment-key", "Example comment")
		require.ErrorIs(err, ErrInvalidRef, "comment task %q", invalid)
	}
	assert.Zero(t, requestCount.Load())
}

func TestKataGetTaskResolvesMovedIssueProject(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/projects":
			writeTestJSON(t, w, map[string]any{"projects": []any{
				map[string]any{"id": 1, "uid": "proj-msgvault", "name": "msgvault", "active": true},
				map[string]any{"id": 2, "uid": "proj-clients", "name": "clients", "active": true},
			}})
		case "/api/v1/projects/1/issues/ab12":
			writeTestJSON(t, w, map[string]any{
				"issue": map[string]any{
					"uid": "01MOVED", "short_id": "ab12", "project_id": 2, "project_uid": "proj-clients",
					"title": "Moved issue", "body": "", "status": "open", "revision": 3,
				},
				"labels":   []any{},
				"comments": []any{},
			})
		case "/api/v1/projects/1/issues/unlisted":
			writeTestJSON(t, w, map[string]any{
				"issue": map[string]any{
					"uid": "01UNLISTED", "short_id": "unlisted", "project_id": 99, "project_uid": "proj-hidden",
					"title": "Hidden project issue", "body": "", "status": "open", "revision": 1,
				},
				"labels":   []any{},
				"comments": []any{},
			})
		case "/api/v1/projects/1/search":
			writeTestJSON(t, w, map[string]any{"results": []any{}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	client := &KataClient{transport: newLoopbackClient(t, server.URL, "test-key", nil), project: "msgvault", projectID: 1}

	moved, err := client.GetTask(t.Context(), "msgvault", "ab12")
	require.NoError(t, err)
	assert.Equal(t, "clients", moved.Project)
	assert.Equal(t, "clients#ab12", moved.QualifiedRef)

	unlisted, err := client.GetTask(t.Context(), "msgvault", "unlisted")
	require.NoError(t, err)
	assert.Empty(t, unlisted.Project)
	assert.Empty(t, unlisted.QualifiedRef)

	hits, truncated, err := client.SearchOpenIssues(t.Context(), "msgvault", "msgvault#ab12", 10)
	require.NoError(t, err)
	assert.False(t, truncated)
	assert.Empty(t, hits)
}

func TestKataWithoutLocalDaemon(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Setenv("KATA_HOME", t.TempDir())
		t.Setenv("KATA_DSN", "")
		t.Setenv("KATA_DB", "")
		_, err := ConnectKata(t.Context(), IntegrationConfig{Enabled: true, DefaultProject: "msgvault", DescriptorPath: "unused.json"})
		require.ErrorIs(t, err, ErrUnreachable)
	}
	assert.Equal(t, StateDisabled, EvaluateKata(t.Context(), IntegrationConfig{}).State)
}
