//go:build fts5 && sqlite_vec

package evalcmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/evalcmd/evaltest"
)

func rerankCommand(t *testing.T, dir, shapes string, topicCount int, flags ...string) (*cobra.Command, *evaltest.Recorder) {
	t.Helper()
	t.Setenv("TYPESAFE_API_KEY", "test-key")
	var topics, qrels strings.Builder
	for i := range topicCount {
		qid := fmt.Sprintf("q%d", i+1)
		fmt.Fprintf(&topics, "%s\trenewal\n", qid)
		fmt.Fprintf(&qrels, "%s 0 <m1@example.com> 1\n", qid)
	}

	return newEvalCommand(t, dir, qrels.String(), topics.String(), append([]string{
		"--json", "--rerank-jev", shapes, "--rerank-top", "2",
		"--rerank-input-usd-per-million", "1", "--rerank-output-usd-per-million", "1",
	}, flags...)...)
}

func TestRunEvalReranksFTSCandidates(t *testing.T) {
	assert := assert.New(t)
	dir := t.TempDir()
	evaltest.RankingArchive(t, dir)
	cmd, recorder := rerankCommand(t, dir, "batched,per-candidate", 2)
	var out bytes.Buffer
	cmd.SetOut(&out)
	require.NoError(t, cmd.ExecuteContext(t.Context()))
	for _, shape := range []string{"batched", "per-candidate"} {
		require.Len(t, recorder.Requests[shape], 2)
		for _, request := range recorder.Requests[shape] {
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
	dir := t.TempDir()
	evaltest.RankingArchive(t, dir)
	cmd, recorder := rerankCommand(t, dir, "batched,per-candidate", 3)
	recorder.FailAt = map[string]int{"batched": 2}
	var out bytes.Buffer
	cmd.SetOut(&out)
	err := cmd.ExecuteContext(t.Context())
	require.ErrorContains(t, err, "provider request failed")
	require.Len(t, recorder.Requests["batched"], 2, "provider work stops after the failed request")
	require.Len(t, recorder.Requests["per-candidate"], 1)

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

func TestRunEvalPreflightsJevRequestEstimateBeforeOpeningArchive(t *testing.T) {
	dir := t.TempDir()
	cmd, recorder := rerankCommand(t, dir, "per-candidate,batched", 11, "--modes", "fts,vector,hybrid", "-n", "100", "--rerank-top", "30")
	err := cmd.ExecuteContext(t.Context())
	require.ErrorContains(t, err, "conservative request estimate")
	assert.Zero(t, recorder.FactoryCalls)
	_, statErr := os.Stat(filepath.Join(dir, "msgvault.db"))
	assert.True(t, os.IsNotExist(statErr), "the rejected estimate must not open the archive")
}

// Production search admits include:cold only lexically, so a semantic eval
// mode must reject such a topic instead of silently dropping the operator.
func TestRunEvalRejectsIncludeColdForSemanticModes(t *testing.T) {
	for _, modes := range []string{"vector", "fts,hybrid"} {
		t.Run(modes, func(t *testing.T) {
			dir := t.TempDir()
			cmd, _ := newEvalCommand(t, dir, "q1 0 <m1@example.com> 1\n", "q1\trenewal include:cold\n", "--modes", modes, "-n", "100", "--json")
			err := cmd.ExecuteContext(t.Context())
			require.ErrorContains(t, err, "include:cold requires --modes fts without reranking")
			_, statErr := os.Stat(filepath.Join(dir, "msgvault.db"))
			assert.True(t, os.IsNotExist(statErr), "the rejected topic must not open the archive")
		})
	}
}

func TestRunEvalRejectsHostedColdTopics(t *testing.T) {
	for _, query := range []string{"renewal include:cold", "renewal | notice include:cold"} {
		t.Run(query, func(t *testing.T) {
			dir := t.TempDir()
			evaltest.RankingArchive(t, dir)
			cmd, recorder := rerankCommand(t, dir, "batched", 1)
			require.NoError(t, os.WriteFile(filepath.Join(dir, "topics.tsv"), []byte("q1\t"+query+"\n"), 0600))
			err := cmd.ExecuteContext(t.Context())
			require.ErrorContains(t, err, "include:cold")
			assert.Zero(t, recorder.FactoryCalls, "cold topics must be rejected before hosted scorer creation")
			assert.Empty(t, recorder.Requests)
		})
	}
}
