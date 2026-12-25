//go:build fts5 && sqlite_vec

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/evalcmd"
	"go.kenn.io/msgvault/internal/evalcmd/evaltest"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/rerank"
	"go.kenn.io/msgvault/internal/vector/sqlitevec"
)

type evalRerankRecorder struct {
	requests     map[string][]rerank.Request
	failAt       map[string]int
	promoteText  string
	factoryCalls int
}

type recordingReranker struct {
	shape    string
	recorder *evalRerankRecorder
}

func (r *evalRerankRecorder) makeReranker(shape, _ string) (evalcmd.Reranker, error) {
	r.factoryCalls++
	if r.requests == nil {
		r.requests = make(map[string][]rerank.Request)
	}
	return &recordingReranker{shape: shape, recorder: r}, nil
}

func (r *recordingReranker) Rerank(ctx context.Context, request rerank.Request) (rerank.Result, error) {
	request.Candidates = append([]string(nil), request.Candidates...)
	r.recorder.requests[r.shape] = append(r.recorder.requests[r.shape], request)
	if r.recorder.failAt[r.shape] == len(r.recorder.requests[r.shape]) {
		return rerank.Result{}, errors.New("fake provider failure")
	}
	scores := make([]float64, len(request.Candidates))
	for i := range scores {
		if r.recorder.promoteText != "" {
			if strings.Contains(strings.ToLower(request.Candidates[i]), r.recorder.promoteText) {
				scores[i] = 1
			}
			continue
		}
		scores[i] = float64(len(scores)-i) / float64(len(scores))
	}
	input, output := int64(5), int64(2)
	requests := 1
	if r.shape == "per-candidate" {
		requests = len(request.Candidates)
	}
	return rerank.Result{Scores: scores, Usage: rerank.Usage{
		Requests: requests, InputTokens: &input, OutputTokens: &output, Complete: true,
	}}, nil
}

func preserveEvalOptions(t *testing.T) {
	t.Helper()
	saved := evalOptions
	t.Cleanup(func() { evalOptions = saved })
}

func newEvalRerankTestCommand(t *testing.T, out *bytes.Buffer, inputPrice, outputPrice bool) *cobra.Command {
	t.Helper()
	cmd := &cobra.Command{}
	cmd.Flags().Float64("rerank-input-usd-per-million", 0, "")
	cmd.Flags().Float64("rerank-output-usd-per-million", 0, "")
	if inputPrice {
		require.NoError(t, cmd.Flags().Set("rerank-input-usd-per-million", "1"))
	}
	if outputPrice {
		require.NoError(t, cmd.Flags().Set("rerank-output-usd-per-million", "1"))
	}
	cmd.SetContext(t.Context())
	cmd.SetOut(out)
	cmd.SetErr(&bytes.Buffer{})
	return cmd
}

func prepareEvalRerankRun(t *testing.T, shapes string, topicCount int) (*cobra.Command, *bytes.Buffer) {
	t.Helper()
	preserveEvalOptions(t)
	dir := t.TempDir()
	evaltest.RankingArchive(t, dir)
	cfg := config.NewDefaultConfig()
	cfg.Data.DataDir = dir
	evalOptions.Modes, evalOptions.DocKey, evalOptions.Limit, evalOptions.JSON = "fts", "message", 10, true
	evalOptions.RerankJev, evalOptions.RerankTop, evalOptions.RerankMaxRequests = shapes, 2, 1000
	evalOptions.RerankInputUSDPerM, evalOptions.RerankOutputUSDPerM = 1, 1
	t.Setenv("TYPESAFE_API_KEY", "test-key")
	var topics, qrels strings.Builder
	for i := range topicCount {
		qid := fmt.Sprintf("q%d", i+1)
		fmt.Fprintf(&topics, "%s\trenewal\n", qid)
		fmt.Fprintf(&qrels, "%s 0 <m1@example.com> 1\n", qid)
	}
	evalOptions.Qrels = writeEvalFile(t, dir, "qrels.txt", qrels.String())
	evalOptions.Topics = writeEvalFile(t, dir, "topics.tsv", topics.String())
	out := &bytes.Buffer{}
	cmd := newEvalRerankTestCommand(t, out, true, true)
	cmd.SetContext(testInvocationContext(cmd.Context(), cfg, invocationOptions{}))
	return cmd, out
}

func TestRunEvalReranksFTSCandidates(t *testing.T) {
	assert := assert.New(t)
	cmd, out := prepareEvalRerankRun(t, "batched,per-candidate", 2)
	recorder := &evalRerankRecorder{}
	require.NoError(t, runEvalWithRerankerFactory(cmd, nil, recorder.makeReranker))
	for _, shape := range []string{"batched", "per-candidate"} {
		require.Len(t, recorder.requests[shape], 2)
		for _, request := range recorder.requests[shape] {
			assert.Equal("renewal", request.Query)
			require.Len(t, request.Candidates, 2)
			candidateText := strings.ToLower(strings.Join(request.Candidates, "\n"))
			assert.Contains(candidateText, "lease renewal terms")
			assert.Contains(candidateText, "signed and returned")
			assert.NotContains(candidateText, "<m1@example.com>")
			assert.NotContains(candidateText, "me@example.com")
		}
	}
	var report struct {
		Rerank struct {
			Complete            bool    `json:"complete"`
			MaxRequests         int     `json:"max_requests"`
			InputUSDPerMillion  float64 `json:"input_usd_per_million"`
			OutputUSDPerMillion float64 `json:"output_usd_per_million"`
			Results             map[string]map[string]struct {
				Status               string  `json:"status"`
				Requests             int     `json:"requests"`
				Topics               int     `json:"topics"`
				RequestsPerQuery     float64 `json:"requests_per_query"`
				InputTokensPerQuery  float64 `json:"input_tokens_per_query"`
				OutputTokensPerQuery float64 `json:"output_tokens_per_query"`
				CostPerQueryUSD      float64 `json:"cost_per_query_usd"`
				Latency              struct {
					P95MS *float64 `json:"p95_ms"`
				} `json:"latency"`
			} `json:"results"`
		} `json:"rerank_results"`
	}
	require.NoError(t, json.Unmarshal(out.Bytes(), &report))
	assert.True(report.Rerank.Complete)
	assert.Equal(1000, report.Rerank.MaxRequests)
	assert.InDelta(1.0, report.Rerank.InputUSDPerMillion, 1e-9)
	assert.InDelta(1.0, report.Rerank.OutputUSDPerMillion, 1e-9)
	for shape, requests := range map[string]int{"batched": 2, "per-candidate": 4} {
		arm := report.Rerank.Results["fts"][shape]
		assert.Equal("complete", arm.Status)
		assert.Equal(2, arm.Topics)
		assert.Equal(requests, arm.Requests)
		assert.InDelta(float64(requests)/2, arm.RequestsPerQuery, 1e-9)
		assert.InDelta(5.0, arm.InputTokensPerQuery, 1e-9)
		assert.InDelta(2.0, arm.OutputTokensPerQuery, 1e-9)
		assert.InDelta(0.000007, arm.CostPerQueryUSD, 1e-12)
		assert.NotNil(arm.Latency.P95MS)
	}
}

func TestRunEvalRerankFailureKeepsCompleteBaseline(t *testing.T) {
	cmd, out := prepareEvalRerankRun(t, "batched,per-candidate", 3)
	recorder := &evalRerankRecorder{failAt: map[string]int{"batched": 2}}
	err := runEvalWithRerankerFactory(cmd, nil, recorder.makeReranker)
	require.ErrorContains(t, err, "provider request failed")
	require.Len(t, recorder.requests["batched"], 2, "provider work stops after the failed request")
	require.Len(t, recorder.requests["per-candidate"], 1)

	var report struct {
		TopicsEvaluated int `json:"topics_evaluated"`
		Results         map[string]struct {
			Topics int `json:"topics"`
		} `json:"results"`
		Rerank struct {
			Complete bool                                             `json:"complete"`
			Results  map[string]map[string]map[string]json.RawMessage `json:"results"`
		} `json:"rerank_results"`
	}
	require.NoError(t, json.Unmarshal(out.Bytes(), &report))
	assert.Equal(t, 3, report.TopicsEvaluated)
	assert.Equal(t, 3, report.Results["fts"].Topics)
	assert.False(t, report.Rerank.Complete)
	arm := report.Rerank.Results["fts"]["batched"]
	var status string
	require.NoError(t, json.Unmarshal(arm["status"], &status))
	assert.Equal(t, "failed", status)
	assert.NotContains(t, arm, "Hit@1")
	var requests int
	require.NoError(t, json.Unmarshal(arm["requests"], &requests))
	assert.Equal(t, 1, requests)
	var inputTokens int64
	require.NoError(t, json.Unmarshal(arm["input_tokens"], &inputTokens))
	assert.Equal(t, int64(5), inputTokens)
	var outputTokens int64
	require.NoError(t, json.Unmarshal(arm["output_tokens"], &outputTokens))
	assert.Equal(t, int64(2), outputTokens)
	assert.Contains(t, string(arm["cost_usd"]), "null")
	var incompleteStatus string
	var incompleteTopics int
	incomplete := report.Rerank.Results["fts"]["per-candidate"]
	require.NoError(t, json.Unmarshal(incomplete["status"], &incompleteStatus))
	require.NoError(t, json.Unmarshal(incomplete["topics"], &incompleteTopics))
	assert.Equal(t, "incomplete", incompleteStatus)
	assert.Equal(t, 1, incompleteTopics)
	assert.NotContains(t, incomplete, "Hit@1")
	assert.NotContains(t, incomplete, "latency")
}

func TestRunEvalRerankQualityMetricsFollowProviderScoresAcrossModes(t *testing.T) {
	cmd, out := prepareEvalRerankRun(t, "batched", 1)
	cfg := invocationFromContext(cmd.Context()).cfg
	dataDir := cfg.Data.DataDir
	evalOptions.Qrels = writeEvalFile(t, dataDir, "quality-qrels.txt", "q1 0 <m2@example.com> 1\n")
	evalOptions.Modes = "fts,vector,hybrid"
	c := evalVectorConfig(t, vector.APIFormatOpenAI, "test-model")
	c.Data.DataDir = dataDir
	c.Vector.Embeddings.Dimension = 3
	_, endpoint := embedTestServer(t, `{"data":[{"index":0,"embedding":[1,0,0]}]}`)
	c.Vector.Embeddings.Endpoint = endpoint
	invocationFromContext(cmd.Context()).cfg = c
	cfg = c
	cmd.SetContext(testInvocationContext(cmd.Context(), cfg, invocationOptions{}))
	s, err := store.Open(c.DatabaseDSN())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	require.NoError(t, s.InitSchema())
	seedEmbeddedGeneration(t, dataDir, c.DatabaseDSN(), s, c.Vector, 1, 2)
	require.NoError(t, sqlitevec.RegisterExtension())
	backend, err := sqlitevec.Open(t.Context(), sqlitevec.Options{
		Path: filepath.Join(dataDir, "vectors.db"), MainPath: c.DatabaseDSN(),
		Dimension: 3, MainDB: s.DB(),
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, backend.Close()) })
	generation, err := backend.ActiveGeneration(t.Context())
	require.NoError(t, err)
	require.NoError(t, backend.Upsert(t.Context(), generation.ID, []vector.Chunk{
		{MessageID: 1, Vector: []float32{1, 0, 0}, SourceCharLen: 32},
		{MessageID: 2, Vector: []float32{0, 1, 0}, SourceCharLen: 32},
	}))

	recorder := &evalRerankRecorder{promoteText: "weekly digest"}
	require.NoError(t, runEvalWithRerankerFactory(cmd, nil, recorder.makeReranker))
	var report struct {
		Results      map[string]json.RawMessage `json:"results"`
		RerankResult struct {
			Results map[string]map[string]map[string]json.RawMessage `json:"results"`
		} `json:"rerank_results"`
	}
	require.NoError(t, json.Unmarshal(out.Bytes(), &report))
	for _, mode := range []string{"fts", "vector", "hybrid"} {
		var baseline struct {
			Hit1 float64 `json:"Hit@1"`
		}
		require.NoError(t, json.Unmarshal(report.Results[mode], &baseline))
		var reranked struct {
			Hit1   float64 `json:"Hit@1"`
			Status string  `json:"status"`
		}
		require.NoError(t, json.Unmarshal(report.RerankResult.Results[mode]["batched"]["Hit@1"], &reranked.Hit1))
		require.NoError(t, json.Unmarshal(report.RerankResult.Results[mode]["batched"]["status"], &reranked.Status))
		assert.InDelta(t, 0, baseline.Hit1, 1e-9, mode)
		assert.InDelta(t, 1, reranked.Hit1, 1e-9, mode)
		assert.Equal(t, "complete", reranked.Status, mode)
	}
	assert.Len(t, recorder.requests["batched"], 3)
}

func TestRunEvalPreflightsJevRequestEstimateBeforeOpeningArchive(t *testing.T) {
	preserveEvalOptions(t)
	dir := t.TempDir()
	cfg := config.NewDefaultConfig()
	cfg.Data.DataDir = dir
	evalOptions.Modes, evalOptions.DocKey, evalOptions.Limit, evalOptions.JSON = "fts,vector,hybrid", "message", 100, true
	evalOptions.RerankJev, evalOptions.RerankTop, evalOptions.RerankMaxRequests = "per-candidate,batched", 30, 1000
	evalOptions.RerankInputUSDPerM, evalOptions.RerankOutputUSDPerM = 1, 1
	t.Setenv("TYPESAFE_API_KEY", "test-key")
	var topics, qrels strings.Builder
	for i := range 11 {
		qid := fmt.Sprintf("q%d", i+1)
		fmt.Fprintf(&topics, "%s\trenewal\n", qid)
		fmt.Fprintf(&qrels, "%s 0 <m1@example.com> 1\n", qid)
	}
	evalOptions.Qrels = writeEvalFile(t, dir, "qrels.txt", qrels.String())
	evalOptions.Topics = writeEvalFile(t, dir, "topics.tsv", topics.String())
	cmd := newEvalRerankTestCommand(t, &bytes.Buffer{}, true, true)
	cmd.SetContext(testInvocationContext(cmd.Context(), cfg, invocationOptions{}))
	recorder := &evalRerankRecorder{}
	err := runEvalWithRerankerFactory(cmd, nil, recorder.makeReranker)
	require.ErrorContains(t, err, "conservative request estimate")
	assert.Zero(t, recorder.factoryCalls)
	_, statErr := os.Stat(filepath.Join(dir, "msgvault.db"))
	assert.True(t, os.IsNotExist(statErr), "the rejected estimate must not open the archive")
}

// Production search admits include:cold only lexically, so a semantic eval
// mode must reject such a topic instead of silently dropping the operator.
func TestRunEvalRejectsIncludeColdForSemanticModes(t *testing.T) {
	for _, modes := range []string{"vector", "fts,hybrid"} {
		t.Run(modes, func(t *testing.T) {
			preserveEvalOptions(t)
			dir := t.TempDir()
			cfg := config.NewDefaultConfig()
			cfg.Data.DataDir = dir
			evalOptions.Modes, evalOptions.DocKey, evalOptions.Limit, evalOptions.JSON = modes, "message", 100, true
			evalOptions.RerankJev = ""
			evalOptions.Qrels = writeEvalFile(t, dir, "qrels.txt", "q1 0 <m1@example.com> 1\n")
			evalOptions.Topics = writeEvalFile(t, dir, "topics.tsv", "q1\trenewal include:cold\n")
			cmd := newEvalRerankTestCommand(t, &bytes.Buffer{}, true, true)
			cmd.SetContext(testInvocationContext(cmd.Context(), cfg, invocationOptions{}))
			err := runEvalWithRerankerFactory(cmd, nil, (&evalRerankRecorder{}).makeReranker)
			require.ErrorContains(t, err, "include:cold requires --modes fts without reranking")
			_, statErr := os.Stat(filepath.Join(dir, "msgvault.db"))
			assert.True(t, os.IsNotExist(statErr), "the rejected topic must not open the archive")
		})
	}
}

func TestRunEvalRejectsHostedColdTopics(t *testing.T) {
	for _, query := range []string{"renewal include:cold", "renewal | notice include:cold"} {
		t.Run(query, func(t *testing.T) {
			cmd, _ := prepareEvalRerankRun(t, "batched", 1)
			require.NoError(t, os.WriteFile(evalOptions.Topics, []byte("q1\t"+query+"\n"), 0600))
			recorder := &evalRerankRecorder{}
			err := runEvalWithRerankerFactory(cmd, nil, recorder.makeReranker)
			require.ErrorContains(t, err, "include:cold")
			assert.Zero(t, recorder.factoryCalls, "cold topics must be rejected before hosted scorer creation")
			assert.Empty(t, recorder.requests)
		})
	}
}
