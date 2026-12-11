package cmd

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/pkg/client/generated"
)

func TestRenderWhoKnowsOutput(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	sentAt := time.Date(2026, 7, 15, 10, 0, 0, 0, time.UTC)
	var buf bytes.Buffer
	err := writeWhoKnows(&buf, generated.WhoKnowsResponse{
		Topic:  "kubernetes networking",
		Limits: []generated.WhoKnowsResponseLimits{generated.PoolFull},
		People: []generated.WhoKnowsEntry{{
			Rank: 1, PersonID: new(int64(7)), DisplayName: new("Alice Example"),
			Score: 0.94, MessageScore: 0.69, DeclaredBoost: 0.25, AuthoredMessages: 1,
			AskMeAbout: []string{"kubernetes"},
			Citations: []generated.WhoKnowsCitation{{
				MessageID: 42, SentAt: &sentAt, MessageType: "email",
				Subject: new("Pod networking"), SenderAuthenticated: false,
			}},
		}},
		UnsavedContacts: []generated.WhoKnowsEntry{{
			Rank: 1, ParticipantID: new(int64(99)), DisplayName: new("Bob"), EmailAddress: new("bob@example.test"),
			Score: 0.69, MessageScore: 0.69, AuthoredMessages: 1,
			Citations: []generated.WhoKnowsCitation{{
				MessageID: 55, SentAt: &sentAt, MessageType: "slack",
				Subject: new("CNI notes"), SenderAuthenticated: true,
			}},
		}},
	})
	require.NoError(err)
	out := buf.String()
	assert.Contains(out, "#1  Alice Example (person 7)  score 0.94 (messages 0.69, declared 0.25)  1 authored  declared: kubernetes")
	assert.Contains(out, "2026-07-15  email  Pod networking  (message 42)  unverified sender")
	assert.Contains(out, "Unsaved contacts")
	assert.Contains(out, "#1  Bob <bob@example.test>  score 0.69  1 authored  (participant 99)")
	assert.Contains(out, "2026-07-15  slack  CNI notes  (message 55)\n")
	assert.Contains(out, "The search hit its result limit")
}

func TestPersonWhoKnowsCommandSendsQueryAndPrintsJSON(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	var gotPath, gotTopic, gotLimit, gotEvidence, gotAfter string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/health" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"ok","api_schema_version":"` + api.APISchemaVersion + `"}`))
			return
		}
		gotPath = r.URL.Path
		q := r.URL.Query()
		gotTopic, gotLimit, gotEvidence, gotAfter = q.Get("topic"), q.Get("limit"), q.Get("evidence"), q.Get("after")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"topic":"kubernetes networking","limits":[],"people":[],"unsaved_contacts":[]}`))
	}))
	t.Cleanup(srv.Close)

	ctx := withStoreResolverConfig(t, &config.Config{Remote: config.RemoteConfig{URL: srv.URL, AllowInsecure: true}})
	cmd := newPersonWhoKnowsCommand()
	var stdout bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetArgs([]string{"kubernetes", "networking", "--limit", "5", "--evidence", "2", "--after", "2026-01-01", "--json"})
	require.NoError(cmd.ExecuteContext(ctx))

	assert.Equal("/api/v1/people/who-knows", gotPath)
	assert.Equal("kubernetes networking", gotTopic)
	assert.Equal("5", gotLimit)
	assert.Equal("2", gotEvidence)
	assert.Equal("2026-01-01T00:00:00Z", gotAfter)

	var decoded api.WhoKnowsResponse
	require.NoError(json.Unmarshal(stdout.Bytes(), &decoded))
	assert.Equal("kubernetes networking", decoded.Topic)
}
