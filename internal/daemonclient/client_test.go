package daemonclient

import (
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/propagation"

	"go.kenn.io/msgvault/internal/apiprotocol"
	"go.kenn.io/msgvault/internal/identityops"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/pkg/client/generated"
)

func TestMCPDaemonAPIErrorPreservesMachineCodeAndVectorSemantics(t *testing.T) {
	tests := []struct {
		code     string
		status   int
		sentinel error
	}{
		{code: "vector_not_enabled", status: http.StatusServiceUnavailable, sentinel: vector.ErrNotEnabled},
		{code: "index_stale", status: http.StatusServiceUnavailable, sentinel: vector.ErrIndexStale},
		{code: "index_building", status: http.StatusServiceUnavailable, sentinel: vector.ErrIndexBuilding},
		{code: "embedding_timeout", status: http.StatusServiceUnavailable, sentinel: vector.ErrEmbeddingTimeout},
		{code: "index_scope_mismatch", status: http.StatusBadRequest, sentinel: vector.ErrIndexScopeMismatch},
	}

	for _, test := range tests {
		t.Run(test.code, func(t *testing.T) {
			checks := assert.New(t)
			must := require.New(t)
			message := "daemon message for " + test.code
			body, err := json.Marshal(map[string]string{"error": test.code, "message": message})
			must.NoError(err)
			response := &http.Response{StatusCode: test.status, Body: io.NopCloser(strings.NewReader(string(body)))}

			err = HandleErrorResponse(response)
			must.EqualError(err, fmt.Sprintf("API error (%d): %s", test.status, message))
			var coded interface{ APIErrorCode() string }
			must.ErrorAs(err, &coded)
			checks.Equal(test.code, coded.APIErrorCode())
			checks.ErrorIs(err, test.sentinel)
		})
	}

	t.Run("unknown code stays typed but is not a vector sentinel", func(t *testing.T) {
		checks := assert.New(t)
		must := require.New(t)
		response := &http.Response{
			StatusCode: http.StatusInternalServerError,
			Body: io.NopCloser(strings.NewReader(
				`{"error":"private_backend_failure","message":"sanitized daemon message"}`,
			)),
		}

		err := HandleErrorResponse(response)
		must.EqualError(err, "API error (500): sanitized daemon message")
		var coded interface{ APIErrorCode() string }
		must.ErrorAs(err, &coded)
		checks.Equal("private_backend_failure", coded.APIErrorCode())
		must.NotErrorIs(err, vector.ErrNotEnabled)
		must.NotErrorIs(err, vector.ErrIndexStale)
		must.NotErrorIs(err, vector.ErrIndexBuilding)
		must.NotErrorIs(err, vector.ErrEmbeddingTimeout)
		must.NotErrorIs(err, vector.ErrIndexScopeMismatch)
	})
}

func TestMCPTracePropagationDaemonClientInjectsW3CHeaders(t *testing.T) {
	checks := assert.New(t)
	must := require.New(t)
	const (
		traceParent = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
		traceState  = "vendor=value"
		baggage     = "tenant=test"
	)

	headers := make(chan http.Header, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers <- r.Header.Clone()
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)
	client, err := New(Config{
		URL:           server.URL,
		AllowInsecure: true,
		HTTPClient:    server.Client(),
	})
	must.NoError(err)

	carrier := propagation.HeaderCarrier(http.Header{
		"Traceparent": []string{traceParent},
		"Tracestate":  []string{traceState},
		"Baggage":     []string{baggage},
	})
	ctx := propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	).Extract(t.Context(), carrier)
	response, err := client.DoGeneratedRequestWithContext(
		ctx,
		http.MethodGet,
		"/trace",
		&generated.RunCLIRequestOptions{},
	)
	must.NoError(err)
	must.NotNil(response)
	must.NoError(response.Body.Close())

	got := <-headers
	checks.Equal(traceParent, got.Get("Traceparent"))
	checks.Equal(traceState, got.Get("Tracestate"))
	checks.Equal(baggage, got.Get("Baggage"))
}

func TestCLIIdentityDiscoverProviderStreamsConvertedEventsAndRequest(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertions.Equal(http.MethodPost, r.Method)
		assertions.Equal("/api/v1/cli/identities/discover", r.URL.Path)
		var req identityops.DiscoverRequest
		if !assertions.NoError(json.NewDecoder(r.Body).Decode(&req), "decode discovery request") {
			http.Error(w, "bad discovery request", http.StatusBadRequest)
			return
		}
		assertions.Equal(identityops.SourceSelector{SourceID: 14}, req.SourceSelector)
		assertions.True(req.Apply)
		assertions.True(req.Provider)
		assertions.Equal([]string{"weak@example.test"}, req.Confirm)
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, err := w.Write([]byte(
			`{"type":"progress","progress":{"done":2,"total":2,"candidates":1}}` + "\n" +
				`{"type":"result","result":{"account":"primary@example.test","source_id":14,"source_type":"imap","scanned_messages":2,"candidates":[{"identifier":"alias@example.test","normalized_identifier":"alias@example.test","classification":"strong","already_confirmed":false,"signals":["provider-alias"],"provider_states":["disabled","enabled"],"sent_message_count":0,"received_message_count":0,"first_seen_at":"0001-01-01T00:00:00Z","last_seen_at":"0001-01-01T00:00:00Z"}],"rejected":[],"applied":[]}}` + "\n",
		))
		assertions.NoError(err)
	}))
	t.Cleanup(srv.Close)

	client, err := New(Config{URL: srv.URL, AllowInsecure: true})
	requirements.NoError(err)
	var events []identityops.DiscoverEvent
	err = client.DiscoverCLIIdentities(t.Context(), identityops.DiscoverRequest{
		SourceID: 14,
		Apply:    true,
		Provider: true,
		Confirm:  []string{"weak@example.test"},
	}, func(event identityops.DiscoverEvent) error {
		events = append(events, event)
		return nil
	})

	requirements.NoError(err)
	requirements.Len(events, 2)
	assertions.Equal("progress", events[0].Type)
	requirements.NotNil(events[0].Progress)
	assertions.Equal(int64(2), events[0].Progress.Done)
	assertions.Equal("result", events[1].Type)
	requirements.NotNil(events[1].Result)
	assertions.Equal(int64(14), events[1].Result.SourceID)
	encoded, err := json.Marshal(events[1].Result.Candidates[0])
	requirements.NoError(err)
	var reported struct {
		ProviderStates []string `json:"provider_states"`
	}
	requirements.NoError(json.Unmarshal(encoded, &reported))
	assertions.Equal([]string{"disabled", "enabled"}, reported.ProviderStates,
		"generated-client conversion must retain provider state metadata")
}

func TestCLIIdentityDiscoverRejectsStreamWithoutResult(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, err := w.Write([]byte(
			`{"type":"progress","progress":{"done":1,"total":2,"candidates":1}}` + "\n",
		))
		assert.NoError(t, err)
	}))
	t.Cleanup(srv.Close)
	client, err := New(Config{URL: srv.URL, AllowInsecure: true})
	require.NoError(t, err)

	err = client.DiscoverCLIIdentities(t.Context(), identityops.DiscoverRequest{
		SourceID: 14,
	}, nil)

	require.Error(t, err)
	assert.ErrorContains(t, err, "without result")
}

func TestCLIIdentityDiscoverConsumesSanitizedTerminalError(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	const secret = "provider-token-private-value"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, err := w.Write([]byte(
			`{"type":"progress","progress":{"done":1,"total":2,"candidates":1}}` + "\n" +
				`{"type":"error","error":{"code":"internal_error","message":"Failed to discover identities"}}` + "\n",
		))
		assertions.NoError(err)
	}))
	t.Cleanup(srv.Close)
	client, err := New(Config{URL: srv.URL, AllowInsecure: true})
	requirements.NoError(err)

	var events []identityops.DiscoverEvent
	err = client.DiscoverCLIIdentities(t.Context(), identityops.DiscoverRequest{
		SourceID: 14,
	}, func(event identityops.DiscoverEvent) error {
		events = append(events, event)
		return nil
	})

	requirements.Error(err)
	requirements.ErrorContains(err, "Failed to discover identities")
	assertions.NotContains(err.Error(), secret)
	var discoverErr *identityops.DiscoverError
	requirements.ErrorAs(err, &discoverErr)
	assertions.Equal("internal_error", discoverErr.Code)
	assertions.Equal("Failed to discover identities", discoverErr.Message)
	requirements.Len(events, 1)
	assertions.Equal("progress", events[0].Type)
}

func TestCLIIdentityImportSendsParsedEntriesAndConvertsResult(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assertions.Equal(http.MethodPost, r.Method)
		assertions.Equal("/api/v1/cli/identities/import", r.URL.Path)
		var raw map[string]jsontext.Value
		if !assertions.NoError(json.NewDecoder(r.Body).Decode(&raw), "decode import request") {
			http.Error(w, "bad import request", http.StatusBadRequest)
			return
		}
		assertions.NotContains(raw, "file")
		assertions.NotContains(raw, "data")
		encoded, err := json.Marshal(raw)
		if !assertions.NoError(err) {
			http.Error(w, "encode import request", http.StatusInternalServerError)
			return
		}
		var req identityops.ImportRequest
		if !assertions.NoError(json.Unmarshal(encoded, &req)) {
			http.Error(w, "decode import request", http.StatusBadRequest)
			return
		}
		assertions.Empty(req.Account)
		assertions.Equal(int64(14), req.SourceID)
		assertions.Equal("bulk-import", req.Signal)
		assertions.True(req.Apply)
		assertions.Equal([]identityops.ImportEntry{{
			Identifier: "alias@example.test", State: "disabled",
		}}, req.Entries)

		w.Header().Set("Content-Type", "application/json")
		assertions.NoError(json.NewEncoder(w).Encode(identityops.ImportResult{
			Account:  "primary@example.test",
			SourceID: 14,
			Signal:   "bulk-import",
			Candidates: []identityops.Candidate{{
				Identifier:           "alias@example.test",
				NormalizedIdentifier: "alias@example.test",
				Classification:       "strong",
				Signals:              []string{"bulk-import"},
				ProviderStates:       []string{"disabled"},
			}},
			Applied: []store.IdentityConfirmationOutcome{{
				Identifier: "alias@example.test", Added: true, Signals: []string{"bulk-import"},
			}},
		}))
	}))
	t.Cleanup(srv.Close)

	client, err := New(Config{URL: srv.URL, AllowInsecure: true})
	requirements.NoError(err)
	result, err := client.ImportCLIIdentities(t.Context(), identityops.ImportRequest{
		SourceID: 14,
		Entries: []identityops.ImportEntry{{
			Identifier: "alias@example.test", State: "disabled",
		}},
		Signal: "bulk-import",
		Apply:  true,
	})

	requirements.NoError(err)
	requirements.NotNil(result)
	assertions.Equal("primary@example.test", result.Account)
	assertions.Equal([]string{"disabled"}, result.Candidates[0].ProviderStates)
	assertions.Equal([]store.IdentityConfirmationOutcome{{
		Identifier: "alias@example.test", Added: true, Signals: []string{"bulk-import"},
	}}, result.Applied)
}

func TestNewRejectsHTTPWithoutAllowInsecure(t *testing.T) {
	_, err := New(Config{URL: "http://nas:8080", APIKey: "key"})
	require.Error(t, err, "New should reject http without AllowInsecure")
}

func TestNewRejectsHTTPAgentTokenWithoutAllowInsecure(t *testing.T) {
	_, err := New(Config{URL: "http://nas:8080", AgentToken: "mva1_token"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "HTTPS required for agent token", "error must name agent token as the reason")
}

func TestNewAgentTokenClientRejectsRedirects(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(target.Close)

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/health", http.StatusFound)
	}))
	t.Cleanup(redirector.Close)

	c, err := New(Config{URL: redirector.URL, AgentToken: "mva1_token", AllowInsecure: true})
	require.NoError(t, err)

	resp, err := c.DoGeneratedRequestWithContext(t.Context(), http.MethodGet, "/health", &generated.RunCLIRequestOptions{})
	if resp != nil {
		_ = resp.Body.Close()
	}
	require.Error(t, err, "agent token client must not follow redirects")
	assert.Contains(t, err.Error(), "does not follow redirects")
}

func TestNewRejectsEmptyURL(t *testing.T) {
	_, err := New(Config{APIKey: "key"})
	require.Error(t, err, "New should reject empty URL")
}

func TestNewRejectsInvalidScheme(t *testing.T) {
	_, err := New(Config{URL: "ftp://nas:8080", APIKey: "key"})
	require.Error(t, err, "New should reject ftp")
	assert.ErrorContains(t, err, "http or https")
}

func TestNewRejectsEmptyHost(t *testing.T) {
	_, err := New(Config{URL: "http://", APIKey: "key", AllowInsecure: true})
	require.Error(t, err, "New should reject empty host")
	assert.ErrorContains(t, err, "must include a host")
}

func TestNewTrimsTrailingSlash(t *testing.T) {
	c, err := New(Config{URL: "http://nas:8080/", APIKey: "key", AllowInsecure: true})
	require.NoError(t, err, "New")
	assert.Equal(t, "http://nas:8080", c.BaseURL(), "base URL")
}

func TestNewDefaultTimeout(t *testing.T) {
	c, err := New(Config{URL: "https://nas:8080", APIKey: "key"})
	require.NoError(t, err, "New")
	assert.Equal(t, 30*time.Second, c.Timeout(), "timeout")
}

func TestNewCLIModeDisablesWholeRequestTimeoutAndPreservesTransport(t *testing.T) {
	assert := assert.New(t)
	transport := &http.Transport{
		DialContext:         (&net.Dialer{Timeout: 7 * time.Second}).DialContext,
		TLSHandshakeTimeout: 11 * time.Second,
	}
	base := &http.Client{Transport: transport, Timeout: 45 * time.Second}

	c, err := New(Config{
		URL:         "https://nas.example:8443",
		HTTPClient:  base,
		RequestMode: RequestModeCLI,
	})
	require.NoError(t, err, "New")

	assert.Zero(c.Timeout(), "CLI operations are governed by their context")
	assert.Same(transport, c.httpClient.Transport, "transport-level bounds are retained")
	assert.Equal(11*time.Second, transport.TLSHandshakeTimeout)
	assert.Equal(45*time.Second, base.Timeout, "caller-owned client is not mutated")
}

func TestCLIModeGeneratedRequestCarriesClassAndAPIKey(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, apiprotocol.ClientClassCLI, r.Header.Get(apiprotocol.ClientClassHeader))
		assert.Equal(t, "secret-key", r.Header.Get("X-Api-Key"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"columns":["n"],"rows":[[1]],"row_count":1}`))
	}))
	t.Cleanup(srv.Close)

	c, err := New(Config{
		URL: srv.URL, APIKey: "secret-key", AllowInsecure: true,
		RequestMode: RequestModeCLI,
	})
	require.NoError(t, err, "New")
	_, err = c.RunSQLQuery(t.Context(), "SELECT 1")
	require.NoError(t, err, "RunSQLQuery")
}

func TestGeneratedClientUsesTransportAndAuth(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(http.MethodPost, r.Method, "method")
		assert.Equal("/api/v1/query", r.URL.Path, "path")
		assert.Equal("secret-key", r.Header.Get("X-Api-Key"), "api key")
		assert.Equal("application/json", r.Header.Get("Accept"), "accept")
		w.Header().Set("Content-Type", "application/json")
		assert.NoError(json.NewEncoder(w).Encode(generated.QueryResult{
			Columns: []string{"n"},
			Rows:    [][]any{{float64(1)}},
		}), "encode response")
	}))
	t.Cleanup(srv.Close)

	c, err := New(Config{URL: srv.URL, APIKey: "secret-key", AllowInsecure: true})
	require.NoError(err, "New")
	apiClient, err := c.GeneratedClient()
	require.NoError(err, "generated client")

	got, err := apiClient.RunQuery(t.Context(), &generated.RunQueryRequestOptions{
		Body: &generated.RunQueryBody{SQL: "SELECT 1"},
	})

	require.NoError(err, "RunQuery")
	assert.Equal([]string{"n"}, got.Columns, "columns")
	require.Len(got.Rows, 1, "rows")
	assert.InDelta(float64(1), got.Rows[0][0], 0, "scalar cell")
}

func TestRunSQLQueryPreservesIntegerPrecision(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal("/api/v1/query", r.URL.Path, "path")
		w.Header().Set("Content-Type", "application/json")
		_, err := w.Write([]byte(`{
			"columns": ["name", "message_count", "id"],
			"rows": [["UNREAD", 1662130, 9007199254740993]],
			"row_count": 1
		}`))
		assert.NoError(err, "write response")
	}))
	t.Cleanup(srv.Close)

	c, err := New(Config{URL: srv.URL, APIKey: "key", AllowInsecure: true})
	require.NoError(err, "New")

	got, err := c.RunSQLQuery(t.Context(), "SELECT name, message_count, id FROM v_labels")
	require.NoError(err, "RunSQLQuery")

	assert.Equal([]string{"name", "message_count", "id"}, got.Columns, "columns")
	assert.Equal(1, got.RowCount, "row count")
	require.Len(got.Rows, 1, "rows")
	assert.Equal(
		[]any{"UNREAD", jsontext.Value("1662130"), jsontext.Value("9007199254740993")},
		got.Rows[0],
		"row cells keep exact integer values",
	)
}

func TestRunArchiveSQLQueryPreservesRowsAndAcceptedBuild(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal("/api/v1/query/archive", r.URL.Path)
		var request struct {
			SQL   string `json:"sql"`
			Fresh bool   `json:"fresh"`
		}
		if !assert.NoError(json.NewDecoder(r.Body).Decode(&request)) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		assert.Equal("SELECT id FROM messages", request.SQL)
		w.Header().Set("Content-Type", "application/json")
		if request.Fresh {
			w.WriteHeader(http.StatusAccepted)
			_, err := w.Write([]byte(`{"status":"queued","job_id":"archive-build"}`))
			assert.NoError(err)
			return
		}
		_, err := w.Write([]byte(`{"columns":["id"],"rows":[[9007199254740993]],"row_count":1}`))
		assert.NoError(err)
	}))
	t.Cleanup(server.Close)
	client, err := New(Config{URL: server.URL, APIKey: "synthetic-owner-key", AllowInsecure: true})
	require.NoError(err)
	t.Cleanup(func() { require.NoError(client.Close()) })
	result, accepted, err := client.RunArchiveSQLQueryWithFresh(t.Context(), "SELECT id FROM messages", false)
	require.NoError(err)
	assert.Nil(accepted)
	assert.Equal([][]any{{jsontext.Value("9007199254740993")}}, result.Rows)
	result, accepted, err = client.RunArchiveSQLQueryWithFresh(t.Context(), "SELECT id FROM messages", true)
	require.NoError(err)
	assert.Nil(result)
	require.NotNil(accepted)
	assert.Equal("archive-build", accepted.JobID)
	assert.Equal("queued", accepted.Status)
}

func TestGeneratedClientUsesConfiguredHTTPClient(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/query", r.URL.Path, "path")
		w.Header().Set("Content-Type", "application/json")
		assert.NoError(t, json.NewEncoder(w).Encode(generated.QueryResult{
			Columns: []string{"n"},
			Rows:    [][]any{{float64(1)}},
		}), "encode response")
	}))
	t.Cleanup(srv.Close)

	c, err := New(Config{URL: srv.URL, APIKey: "secret-key", HTTPClient: srv.Client()})
	require.NoError(t, err, "New")
	apiClient, err := c.GeneratedClient()
	require.NoError(t, err, "generated client")

	_, err = apiClient.RunQuery(t.Context(), &generated.RunQueryRequestOptions{
		Body: &generated.RunQueryBody{SQL: "SELECT 1"},
	})

	require.NoError(t, err, "RunQuery")
}

func TestGeneratedResponseErrorReturnsDecodeErrorForOKDecodeFailure(t *testing.T) {
	decodeErr := errors.New("decode response: unexpected EOF")
	err := APIResponseError(&generated.GetStatsResp{
		StatusCode: http.StatusOK,
		Body:       []byte("{"),
	}, decodeErr)

	require.ErrorIs(t, err, decodeErr, "decode error")
	assert.NotContains(t, err.Error(), "API error (200)", "decode failures are not API error bodies")
}

func TestGeneratedResponseMetadataExtractsStatusBodyAndJSON200State(t *testing.T) {
	assert := assert.
		New(t)
	require :=
		require.
			New(t)

	body := []byte(`{"total_messages": 7}`)
	meta, ok := responseMetadata(&generated.GetStatsResp{
		StatusCode: http.StatusOK,
		Body:       body,
		JSON200:    &generated.StatsResponse{TotalMessages: 7},
	})
	require.True(ok, "metadata")
	assert.Equal(http.StatusOK, meta.Status, "status")
	assert.Equal(body, meta.Body, "body")
	assert.True(meta.HasJSON200, "has JSON200")
	assert.False(meta.MissingJSON200, "missing JSON200")

	meta, ok = responseMetadata(&generated.GetCLIStatsResp{
		StatusCode: http.StatusOK,
		Body:       []byte(`{}`),
	})
	require.True(ok, "CLI metadata")
	assert.True(meta.HasJSON200, "nil JSON200 field is still present")
	assert.True(meta.MissingJSON200, "nil JSON200 pointer is missing payload")
}

func TestGeneratedResponseErrorRejectsMissingJSON200Payload(t *testing.T) {
	err := APIResponseError(&generated.GetCLIStatsResp{StatusCode: http.StatusOK}, nil)

	require.Error(t, err, "missing JSON body must fail")
	assert.ErrorContains(t, err, "200 JSON response body")
}

func TestGeneratedCLIResponseErrorReturnsBareServerMessage(t *testing.T) {
	err := CLIResponseError(&generated.CreateCLICollectionResp{
		StatusCode: http.StatusBadRequest,
		Body:       []byte(`{"error":"invalid_collection","message":"bad account"}`),
	}, nil)

	require.EqualError(t, err, "bad account", "CLI error")
}

func TestRunCLICommandTypesDaemonReportedFailures(t *testing.T) {
	for _, tc := range []struct {
		name             string
		status           int
		body, want       string
		typed, truncated bool
	}{
		{name: "daemon refusal", status: 400, body: `{"error":"command_not_allowed","message":"command is not allowed through the daemon CLI runner"}`, want: "command is not allowed through the daemon CLI runner", typed: true},
		{name: "stream event", status: 200, body: "{\"type\":\"error\",\"error\":\"not_permitted\"}\n", want: "not_permitted", typed: true},
		{name: "empty stream error", status: 200, body: "{\"type\":\"error\"}\n", want: "run failed", typed: true},
		{name: "malformed HTML", status: 400, body: "<html>private-body</html>", want: "API error (400): <html>private-body</html>"},
		{name: "truncated body", status: 400, body: `{"message":"private-body"}`, want: "API error (400): could not read response body: unexpected EOF", truncated: true},
		{name: "truncated stream", status: 200, body: `{"type":`, want: "decode CLI run stream:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.truncated {
					w.Header().Set("Content-Length", "1000")
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			t.Cleanup(server.Close)
			client, err := New(Config{URL: server.URL, AllowInsecure: true})
			require.NoError(err)
			t.Cleanup(func() { _ = client.Close() })
			err = client.RunCLICommand(t.Context(), CLIRunRequest{Args: []string{"draft-get", "d1"}}, nil)
			require.Error(err)
			_, typed := errors.AsType[*CLIRunError](err)
			assert.Equal(tc.typed, typed)
			if tc.name == "truncated stream" {
				assert.Contains(err.Error(), tc.want)
			} else {
				assert.EqualError(err, tc.want)
			}
		})
	}
	t.Run("transport", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		server := httptest.NewServer(http.NotFoundHandler())
		server.Close()
		client, err := New(Config{URL: server.URL, AllowInsecure: true})
		require.NoError(err)
		t.Cleanup(func() { _ = client.Close() })
		err = client.RunCLICommand(t.Context(), CLIRunRequest{}, nil)
		require.Error(err)
		_, typed := errors.AsType[*CLIRunError](err)
		assert.False(typed)
	})
	t.Run("cancellation", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		server := httptest.NewServer(http.NotFoundHandler())
		t.Cleanup(server.Close)
		client, err := New(Config{URL: server.URL, AllowInsecure: true})
		require.NoError(err)
		t.Cleanup(func() { _ = client.Close() })
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		err = client.RunCLICommand(ctx, CLIRunRequest{}, nil)
		require.ErrorIs(err, context.Canceled)
		_, typed := errors.AsType[*CLIRunError](err)
		assert.False(typed)
	})
}

func TestRunCLICommandRetriesWhileOperationInProgress(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	oldDelay := operationBusyRetryDelay
	operationBusyRetryDelay = time.Millisecond
	t.Cleanup(func() { operationBusyRetryDelay = oldDelay })

	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal("/api/v1/cli/run", r.URL.Path, "path")
		if hits.Add(1) <= 2 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, err := w.Write([]byte(`{"error":"operation_in_progress","message":"msgvault embeddings build has been running for 42m"}`))
			assert.NoError(err, "write busy response")
			return
		}
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, err := w.Write([]byte(`{"type":"stdout","data":"done\n"}` + "\n" + `{"type":"complete"}` + "\n"))
		assert.NoError(err, "write stream")
	}))
	t.Cleanup(srv.Close)

	c, err := New(Config{URL: srv.URL, APIKey: "key", AllowInsecure: true})
	require.NoError(err, "New")
	var notified []string
	c.SetBusyNotifier(func(message string) { notified = append(notified, message) })

	var stdout strings.Builder
	err = c.RunCLICommand(t.Context(), CLIRunRequest{Args: []string{"embeddings", "list"}}, func(stream, data string) error {
		if stream == "stdout" {
			stdout.WriteString(data)
		}
		return nil
	})
	require.NoError(err, "RunCLICommand")

	assert.Equal("done\n", stdout.String(), "stdout streamed after retries")
	assert.Equal(int64(3), hits.Load(), "two busy responses then success")
	require.NotEmpty(notified, "busy notifier called")
	assert.Contains(notified[0], "embeddings build", "notifier names the holder")
}

func TestRebuildCLIFTSRetriesWhileOperationInProgress(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	oldDelay := operationBusyRetryDelay
	operationBusyRetryDelay = time.Millisecond
	t.Cleanup(func() { operationBusyRetryDelay = oldDelay })

	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal("/api/v1/cli/rebuild-fts", r.URL.Path, "path")
		if hits.Add(1) <= 2 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, err := w.Write([]byte(`{"error":"operation_in_progress","message":"msgvault embeddings build has been running for 42m"}`))
			assert.NoError(err, "write busy response")
			return
		}
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, err := w.Write([]byte(`{"type":"progress","done":5,"total":10}` + "\n" + `{"type":"complete","indexed":10}` + "\n"))
		assert.NoError(err, "write stream")
	}))
	t.Cleanup(srv.Close)

	c, err := New(Config{URL: srv.URL, APIKey: "key", AllowInsecure: true})
	require.NoError(err, "New")

	var progressCalls int
	indexed, err := c.RebuildCLIFTS(t.Context(), func(_, _ int64) { progressCalls++ })
	require.NoError(err, "RebuildCLIFTS")

	assert.Equal(int64(10), indexed, "indexed count after retries")
	assert.Equal(1, progressCalls, "progress streamed")
	assert.Equal(int64(3), hits.Load(), "two busy responses then success")
}

func TestGeneratedNonStreamingBusyRetryReturnsRootContextCancellation(t *testing.T) {
	require := require.New(t)
	oldDelay := operationBusyRetryDelay
	operationBusyRetryDelay = time.Second
	t.Cleanup(func() { operationBusyRetryDelay = oldDelay })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/stats", r.URL.Path, "path")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, err := w.Write([]byte(
			`{"error":"operation_in_progress","message":"a scheduled sync has been running for 5m"}`,
		))
		assert.NoError(t, err, "write busy response")
	}))
	t.Cleanup(srv.Close)

	rootCtx, cancel := context.WithCancel(t.Context())
	c, err := New(Config{
		URL:           srv.URL,
		APIKey:        "key",
		AllowInsecure: true,
		Context:       rootCtx,
	})
	require.NoError(err, "New")

	waiting := make(chan struct{})
	c.SetBusyNotifier(func(string) { close(waiting) })
	done := make(chan error, 1)
	go func() {
		_, err := c.GetStats()
		done <- err
	}()

	select {
	case <-waiting:
	case <-time.After(time.Second):
		require.FailNow("generated response did not enter busy retry wait")
	}
	cancel()

	select {
	case err := <-done:
		require.ErrorIs(err, context.Canceled)
	case <-time.After(time.Second):
		require.FailNow("generated response did not return after root context cancellation")
	}
}

func TestRawAndStreamingRequestsUseClientRootContext(t *testing.T) {
	tests := []struct {
		name    string
		request func(*Client) (*http.Response, error)
	}{
		{
			name: "raw",
			request: func(c *Client) (*http.Response, error) {
				return c.DoGeneratedRequestWithContext(
					t.Context(),
					http.MethodGet,
					"/api/v1/stats",
					&generated.RunCLIRequestOptions{},
				)
			},
		},
		{
			name: "streaming",
			request: func(c *Client) (*http.Response, error) {
				return c.DoGeneratedStreamingRequestWithContext(
					t.Context(),
					http.MethodPost,
					"/api/v1/cli/run",
					&generated.RunCLIRequestOptions{},
				)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			requestStarted := make(chan struct{})
			release := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
				close(requestStarted)
				<-release
			}))
			t.Cleanup(srv.Close)
			t.Cleanup(func() {
				select {
				case <-release:
				default:
					close(release)
				}
			})

			rootCtx, cancelRoot := context.WithCancel(t.Context())
			t.Cleanup(cancelRoot)
			c, err := New(Config{
				URL:           srv.URL,
				AllowInsecure: true,
				HTTPClient:    srv.Client(),
				Context:       rootCtx,
				RequestMode:   RequestModeCLI,
			})
			require.NoError(err, "New")

			done := make(chan error, 1)
			go func() {
				resp, err := tt.request(c)
				if resp != nil {
					_ = resp.Body.Close()
				}
				done <- err
			}()

			select {
			case <-requestStarted:
			case <-time.After(time.Second):
				require.FailNow("request did not start")
			}
			cancelRoot()

			select {
			case err = <-done:
			case <-time.After(time.Second):
				close(release)
				err = <-done
			}
			require.ErrorIs(err, context.Canceled)
		})
	}
}

func TestRunCLICommandStopsRetryingWhenContextCancelled(t *testing.T) {
	require := require.New(t)

	oldDelay := operationBusyRetryDelay
	operationBusyRetryDelay = time.Second
	t.Cleanup(func() { operationBusyRetryDelay = oldDelay })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":"operation_in_progress","message":"a scheduled sync has been running for 5m"}`))
	}))
	t.Cleanup(srv.Close)

	c, err := New(Config{URL: srv.URL, APIKey: "key", AllowInsecure: true})
	require.NoError(err, "New")

	ctx, cancel := context.WithCancel(t.Context())
	waiting := make(chan struct{})
	c.SetBusyNotifier(func(string) { close(waiting) })
	done := make(chan error, 1)
	go func() {
		done <- c.RunCLICommand(ctx, CLIRunRequest{Args: []string{"sync"}}, nil)
	}()

	select {
	case <-waiting:
	case <-time.After(time.Second):
		require.FailNow("streaming request did not enter busy retry wait")
	}
	cancel()

	select {
	case err = <-done:
		require.ErrorIs(err, context.Canceled)
	case <-time.After(time.Second):
		require.FailNow("streaming busy retry did not return after context cancellation")
	}
}

// TestRequestEditorDelegatedMode tests proof matrix row 19.
// In delegated mode the client attaches exactly X-Msgvault-Agent-Token and
// never X-Api-Key or the daemon runtime token. APIKey and AgentToken are
// mutually exclusive at construction time.
func TestRequestEditorDelegatedMode(t *testing.T) {
	t.Run("agent token without api key is accepted", func(t *testing.T) {
		c, err := New(Config{URL: "http://daemon:8080", AgentToken: "mva1_token", AllowInsecure: true})
		require.NoError(t, err)
		require.NotNil(t, c)
	})

	t.Run("both agent token and api key is rejected", func(t *testing.T) {
		_, err := New(Config{URL: "http://daemon:8080", AgentToken: "mva1_token", APIKey: "key", AllowInsecure: true})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "mutually exclusive")
	})

	t.Run("delegated mode sets agent header not api key", func(t *testing.T) {
		var gotAgentToken, gotAPIKey string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotAgentToken = r.Header.Get(apiprotocol.AgentTokenHeader)
			gotAPIKey = r.Header.Get("X-Api-Key")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		}))
		t.Cleanup(srv.Close)

		const token = "mva1_delegatedtesttoken"
		c, err := New(Config{URL: srv.URL, AgentToken: token, AllowInsecure: true})
		require.NoError(t, err)

		// Make a request via the generated client to trigger requestEditor.
		resp, _ := c.DoGeneratedRequestWithContext(t.Context(), http.MethodGet, "/health", &generated.RunCLIRequestOptions{})
		if resp != nil {
			_ = resp.Body.Close()
		}

		assert.Equal(t, token, gotAgentToken, "agent token header must be set in delegated mode")
		assert.Empty(t, gotAPIKey, "X-Api-Key must not be set in delegated mode")
	})
}

func TestErrorResponseBodiesAreBounded(t *testing.T) {
	for _, size := range []int{maxErrorBodyBytes - 1, maxErrorBodyBytes, maxErrorBodyBytes + 1} {
		for _, eofWithData := range []bool{false, true} {
			t.Run(fmt.Sprintf("size-%d-eof-with-data-%t", size, eofWithData), func(t *testing.T) {
				must := require.New(t)
				resp := boundErrorBody(&http.Response{StatusCode: http.StatusBadRequest, Body: &boundaryErrorReader{
					Reader: strings.NewReader(strings.Repeat("x", size)), eofWithData: eofWithData,
				}}, maxErrorBodyBytes)
				t.Cleanup(func() { must.NoError(resp.Body.Close()) })
				body := resp.Body
				p := make([]byte, maxErrorBodyBytes+1)
				n, err := body.Read(p)
				assert.Equal(t, size, n)
				if size > maxErrorBodyBytes {
					must.ErrorContains(err, "exceeds 64 KiB")
				} else {
					if eofWithData {
						must.ErrorIs(err, io.EOF)
					} else {
						must.NoError(err)
					}
					_, err = body.Read(p)
					must.ErrorIs(err, io.EOF)
				}
			})
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, strings.Repeat("x", 80<<10))
	}))
	t.Cleanup(srv.Close)
	client, err := New(Config{URL: srv.URL, AllowInsecure: true})
	require.NoError(t, err)

	_, err = client.GetCLIAccounts(t.Context())
	require.ErrorContains(t, err, "exceeds 64 KiB")
}

func TestAttributeWriteErrorResponseIsBounded(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, strings.Repeat("x", (1<<20)+1))
	}))
	t.Cleanup(srv.Close)
	client, err := New(Config{URL: srv.URL, AllowInsecure: true})
	require.NoError(t, err)
	options := &generated.ClearPersonAttributeRequestOptions{PathParams: &generated.ClearPersonAttributePath{ID: 1, Slug: "example"}}
	resp, err := client.DoGeneratedAttributeWriteWithContext(t.Context(), http.MethodDelete, "/api/v1/people/{id}/attributes/{slug}", options)
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })
	_, err = io.ReadAll(resp.Body)
	require.ErrorContains(t, err, "error response exceeds 1024 KiB")
}

func TestGeneratedNonStreamingBusyRetryHonorsCeiling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)

		var hits atomic.Int64
		httpClient := &http.Client{
			Transport: roundTripFunc(func(_ *http.Request) (*http.Response, error) {
				hits.Add(1)
				return &http.Response{
					StatusCode: http.StatusServiceUnavailable,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":"operation_in_progress","message":"msgvault activity has been running for 9m26s"}`)),
				}, nil
			}),
		}

		c, err := New(Config{
			URL:           "http://127.0.0.1:8080",
			APIKey:        "key",
			AllowInsecure: true,
			HTTPClient:    httpClient,
			BusyWaitLimit: 5 * time.Second,
		})
		require.NoError(err)

		var notified []string
		c.SetBusyNotifier(func(message string) { notified = append(notified, message) })

		_, err = c.GetStats()
		require.Error(err)
		busy, ok := errors.AsType[*OperationInProgressError](err)
		require.True(ok, "expected OperationInProgressError, got %T: %v", err, err)
		assert.Equal("operation_in_progress", busy.APIErrorCode())
		assert.Equal("msgvault activity has been running for 9m26s", busy.Message)
		assert.Contains(err.Error(), "msgvault activity has been running for 9m26s")
		assert.GreaterOrEqual(hits.Load(), int64(2), "retried before hitting ceiling")
		assert.NotEmpty(notified)
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestGeneratedNonStreamingBusyRetryDisabledWithNegativeLimit(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"error":"operation_in_progress","message":"msgvault activity has been running for 9m26s"}`))
	}))
	t.Cleanup(srv.Close)

	c, err := New(Config{
		URL:           srv.URL,
		APIKey:        "key",
		AllowInsecure: true,
		BusyWaitLimit: -1,
	})
	require.NoError(err)

	_, err = c.GetStats()
	require.Error(err)
	busy, ok := errors.AsType[*OperationInProgressError](err)
	require.True(ok, "expected OperationInProgressError, got %T: %v", err, err)
	assert.Equal("msgvault activity has been running for 9m26s", busy.Message)
	assert.Equal(int64(1), hits.Load(), "fails immediately without retrying")
	assert.Equal("daemon request failed (503, operation_in_progress)", SafeMCPError(err).Error())
}

type boundaryErrorReader struct {
	*strings.Reader

	eofWithData bool
}

func (r *boundaryErrorReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if r.eofWithData && r.Len() == 0 {
		err = io.EOF
	}
	return n, err
}

func (r *boundaryErrorReader) Close() error { return nil }

func TestRunCLICommandBoundsStalledCancelRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodPost {
				cancel()
			}
			select {
			case <-r.Context().Done():
				return nil, r.Context().Err()
			case <-time.After(6 * time.Minute):
				return nil, errors.New("daemon stalled")
			}
		})
		c, err := New(Config{URL: "http://127.0.0.1:8080", APIKey: "key", AllowInsecure: true, Timeout: 10 * time.Minute, HTTPClient: &http.Client{Transport: transport}})
		require.NoError(t, err)
		start := time.Now()
		err = c.RunCLICommand(ctx, CLIRunRequest{Args: []string{"import-mbox"}, DrainOnCancel: true}, nil)
		require.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, 5*time.Minute, time.Since(start))
	})
}

func TestRunCLICommandDrainsAfterCancelNotFound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodDelete {
				return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody}, nil
			}
			cancel()
			select {
			case <-r.Context().Done():
				return nil, r.Context().Err()
			case <-time.After(100 * time.Millisecond):
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/x-ndjson"}}, Body: io.NopCloser(strings.NewReader("{\"type\":\"stdout\",\"data\":\"Import complete.\"}\n{\"type\":\"complete\"}\n"))}, nil
			}
		})
		c, err := New(Config{URL: "http://127.0.0.1:8080", APIKey: "key", AllowInsecure: true, HTTPClient: &http.Client{Transport: transport}})
		require.NoError(t, err)
		var summary string
		err = c.RunCLICommand(ctx, CLIRunRequest{Args: []string{"import-mbox"}, DrainOnCancel: true}, func(_, data string) error {
			summary += data
			return nil
		})
		require.NoError(t, err)
		assert.Equal(t, "Import complete.", summary)
	})
}
