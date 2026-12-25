//go:build fts5 && sqlite_vec

package evalcmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/eval"
	"go.kenn.io/msgvault/internal/evalcmd/evaltest"
	"go.kenn.io/msgvault/internal/vector/embed"
	"go.kenn.io/msgvault/internal/vector/rerank"
)

type fakeReranker struct{}

func (fakeReranker) Rerank(_ context.Context, _ rerank.Request) (rerank.Result, error) {
	return rerank.Result{Scores: []float64{0.1, 0.9}, Usage: rerank.Usage{Complete: true}}, nil
}

func TestEvalRerankShortlist(t *testing.T) {
	assert := assert.New(t)
	keys, result, err := rerankEvalKeys(t.Context(), fakeReranker{}, "query",
		[]string{"first", "second", "tail"}, []string{"one", "two"}, nil)
	require.NoError(t, err)
	assert.Equal([]string{"second", "first", "tail"}, keys)
	assert.Equal([]float64{0.1, 0.9}, result.Scores)
	for _, shortlist := range [][]string{nil, {"only"}} {
		keys, result, err := rerankEvalKeys(t.Context(), nil, "query", shortlist, shortlist, nil)
		require.NoError(t, err)
		assert.Equal(shortlist, keys)
		assert.Equal(rerank.Usage{InputTokens: new(int64(0)), OutputTokens: new(int64(0)), Complete: true}, result.Usage)
	}
}

func TestValidateJevRequestEstimate(t *testing.T) {
	shapes := []string{"per-candidate", "batched"}
	require.NoError(t, validateJevRequestEstimate(10, 3, shapes, 30, 1000))
	require.ErrorContains(t, validateJevRequestEstimate(11, 3, shapes, 30, 1000), "conservative request estimate")
}

func TestEvalRerankOptIn(t *testing.T) {
	assert := assert.New(t)
	var o Options
	options, err := o.readEvalRerankOptions(nil, nil)
	require.NoError(t, err)
	assert.Empty(options.Shapes)
}

func TestReadEvalRerankOptionsRejectsInvalidInputs(t *testing.T) {
	var o Options
	cases := []struct {
		name        string
		inputPrice  bool
		outputPrice bool
		key         string
		wantError   string
		mutate      func()
	}{
		{name: "conversation key", inputPrice: true, outputPrice: true, key: "test-key", wantError: "--rerank-jev requires --doc-key=message", mutate: func() { o.DocKey = "conversation" }},
		{name: "top outside provider bound", inputPrice: true, outputPrice: true, key: "test-key", wantError: "--rerank-top must be between", mutate: func() { o.RerankTop = rerank.MaxCandidates + 1 }},
		{name: "top cannot rerank", inputPrice: true, outputPrice: true, key: "test-key", wantError: "--rerank-top must be between", mutate: func() { o.RerankTop = 1 }},
		{name: "top exceeds retrieval depth", inputPrice: true, outputPrice: true, key: "test-key", wantError: "cannot exceed --limit", mutate: func() { o.RerankTop = o.Limit + 1 }},
		{name: "nonpositive request limit", inputPrice: true, outputPrice: true, key: "test-key", wantError: "--rerank-max-requests must be positive", mutate: func() { o.RerankMaxRequests = 0 }},
		{name: "missing input price", outputPrice: true, key: "test-key", wantError: "--rerank-input-usd-per-million is required"},
		{name: "missing output price", inputPrice: true, key: "test-key", wantError: "--rerank-output-usd-per-million is required"},
		{name: "negative input price", inputPrice: true, outputPrice: true, key: "test-key", wantError: "must be a finite nonnegative number", mutate: func() { o.RerankInputUSDPerM = -1 }},
		{name: "nonfinite output price", inputPrice: true, outputPrice: true, key: "test-key", wantError: "must be a finite nonnegative number", mutate: func() { o.RerankOutputUSDPerM = math.Inf(1) }},
		{name: "unknown shape", inputPrice: true, outputPrice: true, key: "test-key", wantError: "invalid --rerank-jev value", mutate: func() { o.RerankJev = "unknown" }},
		{name: "empty shapes", inputPrice: true, outputPrice: true, key: "test-key", wantError: "must name per-candidate or batched", mutate: func() { o.RerankJev = ",," }},
		{name: "missing API key", inputPrice: true, outputPrice: true, key: " ", wantError: "TYPESAFE_API_KEY is required"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			o = Options{}
			cmd := o.Command(nil)
			cfg := config.NewDefaultConfig()
			o.DocKey, o.Limit = "message", 10
			o.RerankJev, o.RerankTop, o.RerankMaxRequests = "batched", 2, 100
			o.RerankInputUSDPerM, o.RerankOutputUSDPerM = 1, 1
			t.Setenv("TYPESAFE_API_KEY", tc.key)
			if tc.inputPrice {
				require.NoError(t, cmd.Flags().Set("rerank-input-usd-per-million", "1"))
			}
			if tc.outputPrice {
				require.NoError(t, cmd.Flags().Set("rerank-output-usd-per-million", "1"))
			}

			if tc.mutate != nil {
				tc.mutate()
			}
			_, err := o.readEvalRerankOptions(cmd, cfg)
			require.ErrorContains(t, err, tc.wantError)
		})
	}
}

func TestPrepareEvalCandidatesRequiresMessageIdentity(t *testing.T) {
	_, err := prepareEvalCandidates(t.Context(), nil, []string{"<message@example.com>"}, nil, embed.PreprocessConfig{}, 1)
	require.ErrorContains(t, err, "has no message identity")
}

func TestHitDepthLabel(t *testing.T) {
	assert := assert.New(t)
	report := evalReport{cutoffs: eval.CutoffsForDepth(5), diag: &runDiagnostics{}}
	var output bytes.Buffer
	require.NoError(t, report.table(&output))
	assert.Contains(output.String(), "Hit@5")
}

type evalRerankFailingWriter struct{ err error }

func (w evalRerankFailingWriter) Write([]byte) (int, error) { return 0, w.err }

func TestEvalReportTablesReturnWriterErrors(t *testing.T) {
	writeErr := errors.New("write failed")
	writer := evalRerankFailingWriter{err: writeErr}

	require.ErrorIs(t, (evalReport{}).table(writer), writeErr)
	require.ErrorIs(t, newEvalRerankReport(evalRerankOptions{}).table(writer, eval.StandardCutoffs), writeErr)
}

func TestEvalRerankReport(t *testing.T) {
	assert := assert.New(t)
	inputPrice, outputPrice := 1.0, 2.0
	report := newEvalRerankReport(evalRerankOptions{
		Shapes: []string{"batched"}, Top: 30, MaxRequests: 1000, InputUSDPerM: inputPrice, OutputUSDPerM: outputPrice,
	})
	arm := report.arm("hybrid", "batched")
	arm.addUsage(rerank.Usage{Requests: 1}, inputPrice, outputPrice)
	arm.addQuality([]string{"relevant", "other"}, map[string]struct{}{"relevant": {}}, eval.CutoffsForDepth(5), time.Millisecond)
	var output bytes.Buffer
	err := evalReport{modes: []string{"hybrid"}, aggs: map[string]*eval.Aggregate{"hybrid": {}},
		lats:    map[string]*eval.LatencyTracker{"hybrid": &eval.LatencyTracker{}},
		catAggs: map[string]map[string]*eval.Aggregate{}, cutoffs: eval.CutoffsForDepth(5),
		diag: &runDiagnostics{}, rerank: report}.json(&output)
	require.NoError(t, err)
	assert.Contains(output.String(), `"usage_complete": false`)
	assert.Contains(output.String(), `"input_tokens": 0`)
	assert.Contains(output.String(), `"output_tokens": 0`)
	assert.Contains(output.String(), `"cost_usd": null`)
	assert.Contains(output.String(), `"input_tokens_per_query": 0`)
	assert.Contains(output.String(), `"output_tokens_per_query": 0`)
	assert.Contains(output.String(), `"cost_per_query_usd": null`)
	assert.Contains(output.String(), `"Hit@5"`)
}

func TestEvalRerankFailure(t *testing.T) {
	report := newEvalRerankReport(evalRerankOptions{
		Shapes: []string{"batched"}, Top: 30, InputUSDPerM: 1, OutputUSDPerM: 2,
	})
	arm := report.arm("hybrid", "batched")
	input, outputTokens := int64(5), int64(2)
	arm.addUsage(rerank.Usage{Requests: 1, InputTokens: &input, OutputTokens: &outputTokens}, 1, 2)
	arm.addQuality([]string{"relevant", "other"}, map[string]struct{}{"relevant": {}}, eval.CutoffsForDepth(5), time.Millisecond)
	arm.Status = "failed"
	arm.Complete = false
	arm.Error = "provider request failed"
	report.Complete = false
	report.Failure = "provider request failed"

	base := &eval.Aggregate{}
	base.Add(eval.Evaluate([]string{"relevant"}, map[string]struct{}{"relevant": {}}, eval.CutoffsForDepth(5)))
	var output bytes.Buffer
	err := (evalReport{
		modes: []string{"hybrid"}, aggs: map[string]*eval.Aggregate{"hybrid": base},
		lats:    map[string]*eval.LatencyTracker{"hybrid": &eval.LatencyTracker{}},
		catAggs: map[string]map[string]*eval.Aggregate{}, cutoffs: eval.CutoffsForDepth(5),
		diag: &runDiagnostics{}, rerank: report,
	}).json(&output)
	require.NoError(t, err)
	assert.Contains(t, output.String(), `"Hit@5"`)
	assert.Contains(t, output.String(), `"status": "failed"`)
	assert.Contains(t, output.String(), `"failure": "provider request failed"`)
	assert.Contains(t, output.String(), `"usage_complete": false`)
	assert.Contains(t, output.String(), `"input_tokens": 5`)
	assert.Contains(t, output.String(), `"output_tokens": 2`)
	assert.Contains(t, output.String(), `"cost_usd": null`)
	var document map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(output.Bytes(), &document))
	var rerankJSON struct {
		Results map[string]map[string]map[string]json.RawMessage `json:"results"`
	}
	require.NoError(t, json.Unmarshal(document["rerank_results"], &rerankJSON))
	assert.NotContains(t, rerankJSON.Results["hybrid"]["batched"], "Hit@1")
	assert.NotContains(t, rerankJSON.Results["hybrid"]["batched"], "Hit@5")

	var table bytes.Buffer
	require.NoError(t, report.table(&table, eval.CutoffsForDepth(5)))
	var failedRow string
	for line := range strings.SplitSeq(table.String(), "\n") {
		if strings.Contains(line, "hybrid") && strings.Contains(line, "batched") && strings.Contains(line, "failed") {
			failedRow = line
			break
		}
	}
	fields := strings.Fields(failedRow)
	require.GreaterOrEqual(t, len(fields), 16)
	assert.Equal(t, []string{"hybrid", "batched", "failed", "false", "1", "-", "-", "-", "-"}, fields[:9])
	assert.Equal(t, []string{"1", "-", "5", "-", "2", "-", "unknown"}, fields[9:16])
}

type evalRerankFunc func(context.Context, rerank.Request) (rerank.Result, error)

func (f evalRerankFunc) Rerank(ctx context.Context, request rerank.Request) (rerank.Result, error) {
	return f(ctx, request)
}

func TestEvalRerankRevalidatesCandidatesBeforeEachDispatch(t *testing.T) {
	for _, initiallyCold := range []bool{true, false} {
		t.Run(fmt.Sprintf("initiallyCold=%t", initiallyCold), func(t *testing.T) {
			s := evaltest.RankingArchive(t, t.TempDir())
			if initiallyCold {
				require.NoError(t, s.SetConversationPolicyOverride(t.Context(), 1, "thread-1", conversationpolicy.Cold))
			}
			calls := 0
			scorer := evalRerankFunc(func(_ context.Context, _ rerank.Request) (rerank.Result, error) {
				calls++
				require.NoError(t, s.SetConversationPolicyOverride(t.Context(), 1, "thread-1", conversationpolicy.Cold))
				return rerank.Result{Scores: []float64{1, 0}, Usage: rerank.Usage{Complete: true}}, nil
			})
			report := newEvalRerankReport(evalRerankOptions{Shapes: []string{"batched", "per-candidate"}, Top: 2})
			report.scorers = map[string]Reranker{"batched": scorer, "per-candidate": scorer}
			err := report.scoreRanking(t.Context(), s, map[string]evalHit{"one": {MessageID: 1}, "two": {MessageID: 2}},
				"fts", eval.Topic{ID: "q1", Query: "renewal"}, []string{"one", "two"}, map[string]struct{}{"one": {}}, eval.Cutoffs{}, 0)
			require.Error(t, err, "a cold candidate must prevent the next hosted dispatch")
			wantCalls := 1
			if initiallyCold {
				wantCalls = 0
			}
			assert.Equal(t, wantCalls, calls)
			assert.False(t, report.Complete)
		})
	}
}

// A per-candidate ranking sends its candidates in waves. A room that turns
// Cold after the first wave must stop the later waves, not just the next
// ranking.
func TestEvalRerankRevalidatesCandidatesBetweenWaves(t *testing.T) {
	s := evaltest.RankingArchive(t, t.TempDir())
	waves := 0
	scorer := evalRerankFunc(func(ctx context.Context, request rerank.Request) (rerank.Result, error) {
		for waves < 2 {
			if err := request.Admit(ctx); err != nil {
				return rerank.Result{Usage: rerank.Usage{Requests: waves, Complete: true}}, err
			}
			waves++
			require.NoError(t, s.SetConversationPolicyOverride(t.Context(), 1, "thread-1", conversationpolicy.Cold))
		}
		return rerank.Result{Scores: []float64{1, 0}, Usage: rerank.Usage{Complete: true}}, nil
	})
	report := newEvalRerankReport(evalRerankOptions{Shapes: []string{"per-candidate"}, Top: 2})
	report.scorers = map[string]Reranker{"per-candidate": scorer}
	err := report.scoreRanking(t.Context(), s, map[string]evalHit{"one": {MessageID: 1}, "two": {MessageID: 2}},
		"fts", eval.Topic{ID: "q1", Query: "renewal"}, []string{"one", "two"}, map[string]struct{}{"one": {}}, eval.Cutoffs{}, 0)
	require.ErrorContains(t, err, "candidate policy changed or is ineligible")
	assert.Equal(t, 1, waves, "only the wave admitted before the room turned Cold is sent")
	arm := report.arm("fts", "per-candidate")
	assert.Equal(t, "candidate policy changed or is ineligible", arm.Error)
	assert.False(t, report.Complete)
}
