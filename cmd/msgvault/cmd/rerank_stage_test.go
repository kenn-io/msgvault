//go:build sqlite_vec || pgvector

package cmd

import (
	"database/sql"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/embed"
	"go.kenn.io/msgvault/internal/vector/rerank"
)

func TestNewRerankStageRequiresKeyOnDefaultEndpoint(t *testing.T) {
	st := testutil.NewTestStore(t)
	cfg := vector.Config{Enabled: true, Rerank: vector.RerankConfig{Enabled: true}}
	cfg.ApplyDefaults()

	_, err := newRerankStage(cfg, st, "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "OPENROUTER_API_KEY")

	stage, err := newRerankStage(cfg, st, "sk-test")
	require.NoError(t, err)
	assert.Equal(t, vector.DefaultRerankModel, stage.Model)
	assert.Equal(t, vector.DefaultRerankCandidates, stage.Candidates)

	// Custom endpoints are allowed without an API key (e.g. local vLLM/Jina).
	cfg.Rerank.Endpoint = "http://127.0.0.1:8000/v1"
	cfg.Rerank.APIKeyEnv = ""
	localStage, err := newRerankStage(cfg, st, "")
	require.NoError(t, err)
	assert.NotNil(t, localStage)
}

func TestRerankCandidateTextsBatchLoadsAndPreprocesses(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	ctx := t.Context()

	src, err := st.GetOrCreateSource("gmail", "owner@example.test")
	require.NoError(err)
	convID, err := st.EnsureConversation(ctx, src.ID, "conv-1", "Budget")
	require.NoError(err)
	id1, err := st.UpsertMessage(&store.Message{
		SourceID: src.ID, SourceMessageID: "m1", ConversationID: convID,
		MessageType: "email", Subject: sql.NullString{String: "Q4 Budget", Valid: true},
	})
	require.NoError(err)
	require.NoError(st.UpsertMessageBody(id1, sql.NullString{String: "Line one\n> quoted reply\n--\nSignature", Valid: true}, sql.NullString{}))

	id2, err := st.UpsertMessage(&store.Message{
		SourceID: src.ID, SourceMessageID: "m2", ConversationID: convID,
		MessageType: "email", Subject: sql.NullString{String: "HTML Only", Valid: true},
	})
	require.NoError(err)
	require.NoError(st.UpsertMessageBody(id2, sql.NullString{}, sql.NullString{String: "<p>Invoice 42</p>", Valid: true}))

	cfg := vector.Config{}
	cfg.ApplyDefaults()
	loader := rerankCandidateTexts(st, embed.PreprocessConfigFor(cfg), 200)
	texts, err := loader(ctx, []int64{id2, 999999, id1})
	require.NoError(err)
	require.Len(texts, 3)
	assert.Contains(texts[0], "Invoice 42")
	assert.Empty(texts[1], "missing message ID returns empty text")
	assert.Contains(texts[2], "Q4 Budget")
	assert.Contains(texts[2], "Line one")
	assert.NotContains(texts[2], "quoted reply")
}

func TestRerankStageRespectsConversationPolicy(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	ctx := t.Context()

	src, err := st.GetOrCreateSource("slack", "workspace")
	require.NoError(err)
	fullConvID, err := st.EnsureConversationWithType(src.ID, "full-room", "channel", "Full")
	require.NoError(err)
	coldConvID, err := st.EnsureConversationWithType(src.ID, "cold-room", "channel", "Cold")
	require.NoError(err)
	require.NoError(st.SetConversationPolicyOverride(ctx, src.ID, "full-room", conversationpolicy.Full))
	require.NoError(st.SetConversationPolicyOverride(ctx, src.ID, "cold-room", conversationpolicy.Cold))

	fullMsgID, err := st.UpsertMessage(&store.Message{
		SourceID: src.ID, SourceMessageID: "m-full", ConversationID: fullConvID,
		MessageType: "slack", Subject: sql.NullString{String: "Full msg", Valid: true},
	})
	require.NoError(err)
	require.NoError(st.UpsertMessageBody(fullMsgID, sql.NullString{String: "Full body", Valid: true}, sql.NullString{}))

	coldMsgID, err := st.UpsertMessage(&store.Message{
		SourceID: src.ID, SourceMessageID: "m-cold", ConversationID: coldConvID,
		MessageType: "slack", Subject: sql.NullString{String: "Cold secret", Valid: true},
	})
	require.NoError(err)
	require.NoError(st.UpsertMessageBody(coldMsgID, sql.NullString{String: "Must not upload", Valid: true}, sql.NullString{}))

	var providerCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		providerCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"results":[{"index":0,"relevance_score":0.9}]}`)
	}))
	t.Cleanup(srv.Close)

	cfg := vector.Config{
		Enabled: true,
		Rerank:  vector.RerankConfig{Enabled: true, Endpoint: srv.URL, Model: "test/rerank"},
	}
	cfg.ApplyDefaults()
	stage, err := newRerankStage(cfg, st, "")
	require.NoError(err)

	// Cold room text is never loaded by GetMessageRerankTextsContext.
	texts, err := stage.Texts(ctx, []int64{fullMsgID, coldMsgID})
	require.NoError(err)
	require.Len(texts, 2)
	assert.Contains(texts[0], "Full body")
	assert.Empty(texts[1], "cold conversation text must not be hydrated for rerank")

	// Flipping a full room to cold after PreparePolicy blocks the HTTP upload in Admit.
	policyCtx, err := stage.PreparePolicy(ctx)
	require.NoError(err)
	policyCtx, admit := stage.AdmitPolicy(policyCtx, []int64{fullMsgID})
	require.NoError(st.SetConversationPolicyOverride(ctx, src.ID, "full-room", conversationpolicy.Cold))
	_, err = stage.Reranker.Rerank(policyCtx, rerank.Request{
		Query:      "Full",
		Candidates: []string{texts[0]},
		Admit:      admit,
	})
	require.ErrorIs(err, store.ErrConversationPolicyStale)
	assert.Zero(providerCalls.Load(), "provider must not receive text after policy exclusion")
}
