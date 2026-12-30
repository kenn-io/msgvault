package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/pkg/client/generated"
)

func TestMediaSearchCLIDaemonRoundTrip(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name             string
		args             []string
		status           int
		want             []string
		absent           []string
		recordingsError  string
		attachmentsError string
		terminal         bool
	}{
		{name: "table", args: []string{"search", "quarterly", "numbers", "--person", "7", "--direction", "from_person"}, status: 200, want: []string{"Recordings mode lexical; coverage complete", "generated", "quarterly numbers", "report.pdf", "More may match"}},
		{name: "recordings unavailable", args: []string{"search", "quartz"}, status: 200, recordingsError: "media_search_unavailable", want: []string{"partial true", "Docbank transcript search is unavailable", "Attachments mode lexical; coverage unknown; partial false; truncated true", "report.pdf", "More may match"}, absent: []string{"quarterly numbers", "generated"}},
		{name: "attachments unavailable", args: []string{"search", "quarterly numbers"}, status: 200, attachmentsError: "transport", want: []string{"Recordings mode lexical; coverage complete", "generated", "quarterly numbers", "Attachments mode unavailable; coverage unknown; partial false; truncated false", "Attachment search is unavailable."}, absent: []string{"report.pdf", "More may match"}},
		{name: "terminal", args: []string{"search", "quarterly numbers"}, status: 200, terminal: true},
		{name: "json", args: []string{"search", "quarterly numbers", "--json"}, status: 200, want: []string{`"message_id":11`, "generated", "quarterly numbers", "report.pdf"}},
		{name: "semantic", args: []string{"search", "words", "--mode", "semantic"}, status: 200, want: []string{"Recordings mode semantic; coverage complete", "quarterly numbers", "Attachments mode semantic; coverage complete", "report.pdf"}},
		{name: "fallback", args: []string{"search", "words", "--mode", "hybrid"}, status: 200, want: []string{"Recordings mode lexical; coverage complete; pending 0; unavailable 0; attribution unavailable 0; partial true", "Attachments mode lexical; coverage unknown; partial true", "Semantic search is not configured."}, absent: []string{"semantic_unconfigured"}},
		{name: "fallback json", args: []string{"search", "words", "--mode", "hybrid", "--json"}, status: 200, want: []string{"semantic_unconfigured"}, absent: []string{"Semantic search is not configured."}},
		{name: "upper limit delegated", args: []string{"search", "words", "--limit", "101"}, status: 400, want: []string{"invalid_limit"}},
		{name: "person relation delegated", args: []string{"search", "words", "--direction", "from_person"}, status: 400, want: []string{"invalid_person"}},
		{name: "direction delegated", args: []string{"search", "words", "--person", "7", "--direction", "invalid"}, status: 400, want: []string{"invalid_direction"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)

			daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal("/api/v1/media/search", r.URL.Path)
				switch test.name {
				case "table":
					assert.Equal("quarterly numbers", r.URL.Query().Get("q"))
					assert.Equal("7", r.URL.Query().Get("person_id"))
					assert.Equal("from_person", r.URL.Query().Get("direction"))
				case "semantic":
					assert.Equal("semantic", r.URL.Query().Get("mode"))
				case "fallback", "fallback json":
					assert.Equal("hybrid", r.URL.Query().Get("mode"))
				case "upper limit delegated":
					assert.Equal("101", r.URL.Query().Get("limit"))
				case "person relation delegated":
					assert.Empty(r.URL.Query().Get("person_id"))
					assert.Equal("from_person", r.URL.Query().Get("direction"))
				case "direction delegated":
					assert.Equal("invalid", r.URL.Query().Get("direction"))
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(test.status)
				if test.status != 200 {
					assert.NoError(json.NewEncoder(w).Encode(map[string]string{"error": test.want[0], "message": test.want[0]}))
					return
				}
				state, excerpt := "complete", "quarterly numbers"
				if test.terminal {
					state, excerpt = "\x1b[31mcomplete\x1b[0m\a", "quarterly\x1b[31m numbers\x1b[0m\a"
				}
				response := generated.MediaSearchResponse{
					ActualMode:   "lexical",
					Degradations: []string{},
					Coverage:     generated.SearchCoverage{State: state},
					Results:      []generated.MediaSearchResult{{MessageID: 11, ConversationID: 22, AttachmentID: 33, Origin: generated.MediaSearchResultOriginGenerated, Excerpt: excerpt}},
					Attachments:  &generated.MediaAttachmentSearch{RequestedMode: "lexical", ActualMode: "lexical", Coverage: generated.SearchCoverage{State: "unknown"}, Degradations: []string{}, Results: []generated.MediaAttachmentResult{{MessageID: 44, ConversationID: 22, AttachmentID: 55, Filename: "report.pdf", Excerpt: "quartz"}}, Truncated: true},
				}
				if test.name == "semantic" {
					response.ActualMode = "semantic"
					response.Attachments.RequestedMode, response.Attachments.ActualMode = "semantic", "semantic"
					response.Attachments.Coverage = generated.SearchCoverage{State: "complete", BindingRequired: true, ScopedDocuments: 1, CompleteDocuments: 1}
					response.Attachments.Results[0].Excerpt = ""
				}
				if test.name == "fallback" || test.name == "fallback json" {
					response.Partial, response.Degradations = true, []string{"semantic_unconfigured"}
					response.Attachments.RequestedMode = "hybrid"
					response.Attachments.Partial = true
					response.Attachments.Degradations = []string{"semantic_unconfigured"}
				}
				if test.terminal {
					response.Attachments.Results[0].Filename = "report\x1b[31m.pdf\x1b[0m\a"
					response.Attachments.Results[0].Excerpt = "quartz\x1b[31m match\x1b[0m\a"
					response.Attachments.ErrorData = &generated.ErrorResponse{ErrorData: "transport", Message: new("Attachment\x1b[31m search unavailable\x1b[0m\a")}
					response.RecordingsError = &generated.ErrorResponse{ErrorData: "transport", Message: new("Recording\x1b[31m search unavailable\x1b[0m\a")}
				}
				if test.recordingsError != "" {
					response.Coverage.State = "unknown"
					response.Results = []generated.MediaSearchResult{}
					response.Partial = true
					response.RecordingsError = &generated.ErrorResponse{ErrorData: test.recordingsError, Message: new("Docbank transcript search is unavailable")}
				}
				if test.attachmentsError != "" {
					response.Attachments = &generated.MediaAttachmentSearch{RequestedMode: "lexical", ActualMode: "unavailable", Coverage: generated.SearchCoverage{State: "unknown"}, Partial: false, Degradations: []string{}, Results: []generated.MediaAttachmentResult{}, ErrorData: &generated.ErrorResponse{ErrorData: test.attachmentsError, Message: new("Attachment search is unavailable.")}}
				}
				assert.NoError(json.NewEncoder(w).Encode(response))
			}))
			t.Cleanup(daemon.Close)
			command := newMediaCmd(func(context.Context) (*daemonclient.Client, func(), error) {
				client, err := daemonclient.New(daemonclient.Config{URL: daemon.URL, AllowInsecure: true, HTTPClient: daemon.Client()})
				return client, func() {
					if client != nil {
						_ = client.Close()
					}
				}, err
			})
			var output bytes.Buffer
			command.SetOut(&output)
			command.SetArgs(test.args)
			err := command.ExecuteContext(t.Context())
			if test.status != 200 {
				require.ErrorContains(err, test.want[0])
				return
			}
			require.NoError(err)
			for _, want := range test.want {
				assert.Contains(output.String(), want)
			}
			for _, absent := range test.absent {
				assert.NotContains(output.String(), absent)
			}
			if test.terminal {
				assert.NotContains(output.String(), "\x1b")
				assert.NotContains(output.String(), "\a")
			}
		})
	}
}

func TestMediaSearchCLIAlignsWideFilenames(t *testing.T) {
	t.Parallel()
	daemon := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		assert.NoError(t, json.NewEncoder(w).Encode(generated.MediaSearchResponse{
			ActualMode: "lexical", Degradations: []string{}, Coverage: generated.SearchCoverage{State: "complete"}, Results: []generated.MediaSearchResult{},
			Attachments: &generated.MediaAttachmentSearch{RequestedMode: "lexical", ActualMode: "lexical", Coverage: generated.SearchCoverage{State: "complete"}, Degradations: []string{}, Results: []generated.MediaAttachmentResult{
				{MessageID: 1, ConversationID: 2, AttachmentID: 3, Filename: "四半期報告書.pdf", Excerpt: "first"},
				{MessageID: 4, ConversationID: 5, AttachmentID: 6, Filename: "a.pdf", Excerpt: "second"},
			}},
		}))
	}))
	t.Cleanup(daemon.Close)
	command := newMediaCmd(func(context.Context) (*daemonclient.Client, func(), error) {
		client, err := daemonclient.New(daemonclient.Config{URL: daemon.URL, AllowInsecure: true, HTTPClient: daemon.Client()})
		return client, func() {
			if client != nil {
				_ = client.Close()
			}
		}, err
	})
	var output bytes.Buffer
	command.SetOut(&output)
	command.SetArgs([]string{"search", "report"})
	require.NoError(t, command.ExecuteContext(t.Context()))

	assert.Contains(t, output.String(), "MESSAGE  CONVERSATION  ATTACHMENT  FILENAME          EXCERPT\n"+
		"1        2             3           四半期報告書.pdf  first\n"+
		"4        5             6           a.pdf             second\n")
}

func TestMediaSearchCLINumericGuards(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{"search", "words", "--person", "-1"}, {"search", "words", "--limit", "0"}} {
		command := newMediaCmd(func(context.Context) (*daemonclient.Client, func(), error) {
			require.FailNow(t, "numeric validation must precede opening the daemon")
			return nil, nil, nil
		})
		command.SetArgs(args)
		require.Error(t, command.ExecuteContext(t.Context()))
	}
}

func TestMediaSearchCLIBusyCeilingReportsHolder(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		httpClient := &http.Client{
			Transport: mediaBusyRoundTripper(func(_ *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusServiceUnavailable,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(strings.NewReader(`{"error":"operation_in_progress","message":"msgvault activity has been running for 9m26s"}`)),
				}, nil
			}),
		}
		command := newMediaCmd(func(context.Context) (*daemonclient.Client, func(), error) {
			client, err := daemonclient.New(daemonclient.Config{
				URL:           "http://127.0.0.1:8080",
				AllowInsecure: true,
				HTTPClient:    httpClient,
				BusyWaitLimit: 5 * time.Second,
			})
			return client, func() {
				if client != nil {
					_ = client.Close()
				}
			}, err
		})
		command.SetArgs([]string{"search", "quartz"})
		err := command.ExecuteContext(t.Context())
		require.ErrorContains(t, err, "msgvault activity has been running for 9m26s")
	})
}

type mediaBusyRoundTripper func(*http.Request) (*http.Response, error)

func (f mediaBusyRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
