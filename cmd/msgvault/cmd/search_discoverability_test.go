package cmd

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/query"
)

func TestSearchSnippetColumnOptIn(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	saved := searchShowSnippet
	t.Cleanup(func() { searchShowSnippet = saved })
	rows := []query.MessageSummary{{ID: 1, Subject: "Plan", Snippet: "stored preview", MatchSnippet: "needle context"}}
	var out bytes.Buffer
	searchShowSnippet = false
	require.NoError(writeSearchResultsTableWidth(&out, rows, 0))
	assert.NotContains(out.String(), "needle context")
	out.Reset()
	searchShowSnippet = true
	require.NoError(writeSearchResultsTableWidth(&out, rows, 0))
	assert.Contains(out.String(), "SNIPPET")
	assert.Contains(out.String(), "needle context")
	out.Reset()
	require.NoError(writeHybridResultsTableWidth(&out, []daemonclient.CLIHybridSearchResult{{ID: 1, Subject: "Plan", Message: query.MessageSummary{Snippet: "needle context"}}}, false, 0))
	assert.Contains(out.String(), "needle context")
	out.Reset()
	rows = []query.MessageSummary{{ID: 1, Subject: strings.Repeat("subject ", 20), FromEmail: "sender@example.com", Snippet: strings.Repeat("界", 160)}}
	require.NoError(writeSearchResultsTableWidth(&out, rows, 100))
	for line := range strings.SplitSeq(strings.TrimSpace(out.String()), "\n") {
		assert.LessOrEqual(ansi.StringWidth(line), 100)
	}
}

func TestSearchSnippetPreservesRunes(t *testing.T) {
	text := strings.Repeat("界", 180)
	got := searchSnippetText(text)
	assert.True(t, utf8.ValidString(got))
	assert.Equal(t, strings.Repeat("界", 160)+"…", got)
}

func TestSemanticJSONIncludesSearchContext(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	count := int64(1)

	done := captureStdout(t)
	require.NoError(outputHybridResultsJSON(&daemonclient.CLIHybridSearch{Results: []daemonclient.CLIHybridSearchResult{{ID: 1, AttachmentCount: &count, Message: query.MessageSummary{ConversationID: 7, Snippet: "needle context", AttachmentCount: 1, AttachmentNames: []string{"plan.pdf"}}}}}, false))
	var got struct {
		Results []map[string]any `json:"results"`
	}
	decoder := json.NewDecoder(strings.NewReader(done()))
	decoder.UseNumber()
	require.NoError(decoder.Decode(&got))
	require.Len(got.Results, 1)
	assert.Equal(json.Number("7"), got.Results[0]["conversation_id"])
	assert.Equal(json.Number("1"), got.Results[0]["attachment_count"])
	assert.Equal("needle context", got.Results[0]["snippet"])
	assert.Equal([]any{"plan.pdf"}, got.Results[0]["attachment_names"])
}

func TestSearchHintStaysOnStderr(t *testing.T) {
	assert.Empty(t, emptySearchHint(t, false))
	assert.Contains(t, emptySearchHint(t, true), "--mode hybrid")
	assert.Contains(t, emptySearchHint(t, true, "--group-by", "conversation"), "Drop --group-by conversation and try --mode hybrid")
}

func emptySearchHint(t *testing.T, active bool, flags ...string) string {
	t.Helper()
	assert := assert.New(t)
	resetSearchFlags()
	t.Cleanup(resetSearchFlags)
	cfg := &config.Config{HomeDir: t.TempDir()}
	cfg.Data.DataDir = cfg.HomeDir
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		assert.NoError(json.NewEncoder(w).Encode(map[string]any{"results": []any{}, "conversations": []any{}, "hybrid_available": active}))
	}))
	t.Cleanup(srv.Close)
	cfg.Remote.URL = srv.URL
	cfg.Remote.AllowInsecure = true
	root := newTestRootCmd()
	root.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{}))
	root.AddCommand(searchCmd)
	var stderr bytes.Buffer
	root.SetErr(&stderr)
	root.SetArgs(append([]string{"search", "intent", "--json"}, flags...))
	done := captureStdout(t)
	err := root.Execute()
	out := done()
	require.NoError(t, err)
	assert.JSONEq("[]", out)
	return stderr.String()
}

func TestSearchJSONAttachmentMetadataAvailability(t *testing.T) {
	for _, tc := range []struct {
		name  string
		names []string
		count int64
	}{
		{name: "unavailable"},
		{name: "known empty", names: []string{}},
		{name: "partial names", names: []string{"plan.pdf", "budget.csv"}, count: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			message := query.MessageSummary{HasAttachments: true, AttachmentNames: tc.names, AttachmentCount: int(tc.count)}
			var count *int64
			if tc.names != nil {
				count = &tc.count
			}
			for _, semantic := range []bool{false, true} {
				done := captureStdout(t)
				var err error
				if semantic {
					err = outputHybridResultsJSON(&daemonclient.CLIHybridSearch{Results: []daemonclient.CLIHybridSearchResult{{Message: message, AttachmentCount: count}}}, false)
				} else {
					err = outputSearchResultsJSON([]query.MessageSummary{message})
				}
				output := done()
				require.NoError(err)
				var rows []map[string]any
				if semantic {
					var page struct {
						Results []map[string]any `json:"results"`
					}
					require.NoError(json.Unmarshal([]byte(output), &page))
					rows = page.Results
				} else {
					require.NoError(json.Unmarshal([]byte(output), &rows))
				}
				require.Len(rows, 1)
				if tc.names == nil {
					assert.NotContains(rows[0], "attachment_names")
				} else {
					names := make([]any, len(tc.names))
					for i, name := range tc.names {
						names[i] = name
					}
					assert.Equal(names, rows[0]["attachment_names"])
				}
				if semantic && count == nil {
					assert.NotContains(rows[0], "attachment_count")
				} else {
					assert.InDelta(float64(tc.count), rows[0]["attachment_count"], 0)
				}
			}
		})
	}
}

func TestMessageJSONTypeAndPrecision(t *testing.T) {
	sent := time.Date(2026, 1, 1, 12, 0, 0, 123456789, time.UTC)
	msg := query.MessageSummary{SentAt: sent, MessageType: "sms"}

	done := captureStdout(t)
	require.NoError(t, outputSearchResultsJSON([]query.MessageSummary{msg, {SentAt: sent.Truncate(time.Second)}}))
	var hits []map[string]any
	require.NoError(t, json.Unmarshal([]byte(done()), &hits))
	require.Len(t, hits, 2)
	assert.Equal(t, "2026-01-01T12:00:00Z", hits[1]["sent_at"])
	assert.NotContains(t, hits[1], "message_type")

	done = captureStdout(t)
	require.NoError(t, outputHybridResultsJSON(&daemonclient.CLIHybridSearch{
		Results: []daemonclient.CLIHybridSearchResult{{SentAt: sent, Message: msg}},
	}, false))
	var semantic struct {
		Results []map[string]any `json:"results"`
	}
	require.NoError(t, json.Unmarshal([]byte(done()), &semantic))
	require.Len(t, semantic.Results, 1)

	var out bytes.Buffer
	require.NoError(t, outputMessageJSON(&out, &query.MessageDetail{SentAt: sent, MessageType: "sms"}))
	var detail map[string]any
	require.NoError(t, json.Unmarshal(out.Bytes(), &detail))

	for name, row := range map[string]map[string]any{"search": hits[0], "semantic": semantic.Results[0], "show": detail} {
		assert.Equal(t, "2026-01-01T12:00:00.123456789Z", row["sent_at"], name)
		assert.Equal(t, "sms", row["message_type"], name)
	}
}
