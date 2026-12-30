//go:build fts5 && sqlite_vec

package cmd

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/clioutput"
	"go.kenn.io/msgvault/internal/evalcmd"
	"go.kenn.io/msgvault/internal/evalcmd/evaltest"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/sqlitevec"
)

func preserveEvalOptions(t *testing.T) {
	t.Helper()
	saved := evalOptions
	t.Cleanup(func() { evalOptions = saved })
}

func TestRunEvalRerankQualityMetricsFollowProviderScoresAcrossModes(t *testing.T) {
	preserveEvalOptions(t)
	dataDir := t.TempDir()
	evaltest.RankingArchive(t, dataDir)
	t.Setenv("TYPESAFE_API_KEY", "test-key")
	recorder := &evaltest.Recorder{PromoteText: "weekly digest"}
	cmd := evalOptions.Command(nil)
	var out bytes.Buffer
	cmd.SetOut(&out)
	require.NoError(t, cmd.ParseFlags([]string{
		"--topics", evaltest.WriteFile(t, dataDir, "topics.tsv", "q1\trenewal\n"),
		"--qrels", evaltest.WriteFile(t, dataDir, "quality-qrels.txt", "q1 0 <m2@example.com> 1\n"),
		"--modes", "fts,vector,hybrid", "-n", "10", "--json",
		"--rerank-jev", "batched", "--rerank-top", "2",
		"--rerank-input-usd-per-million", "1", "--rerank-output-usd-per-million", "1",
	}))
	c := evalVectorConfig(t, vector.APIFormatOpenAI, "test-model")
	c.Data.DataDir = dataDir
	c.Vector.Embeddings.Dimension = 3
	_, endpoint := embedTestServer(t, `{"data":[{"index":0,"embedding":[1,0,0]}]}`)
	c.Vector.Embeddings.Endpoint = endpoint
	cmd.SetContext(testInvocationContext(t.Context(), c, invocationOptions{}))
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

	require.NoError(t, runEvalWithRerankerFactory(cmd, nil, func(shape, _ string) (evalcmd.Reranker, error) {
		return recorder.ForShape(shape), nil
	}))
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
	assert.Len(t, recorder.Requests["batched"], 3)
}

func TestEvalJSONOutputIsDeterministic(t *testing.T) {
	var output bytes.Buffer
	require.NoError(t, clioutput.WriteIndentedJSON(&output, map[string]any{
		"z": 1,
		"a": map[string]int{"y": 2, "b": 1},
	}))
	text := output.String()
	assert.Less(t, strings.Index(text, `"a"`), strings.Index(text, `"z"`))
	_, inner, found := strings.Cut(text, `"a"`)
	require.True(t, found)
	assert.Less(t, strings.Index(inner, `"b"`), strings.Index(inner, `"y"`))
}
