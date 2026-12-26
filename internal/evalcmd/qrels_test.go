//go:build fts5 && sqlite_vec

package evalcmd

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/evalcmd/evaltest"
	"go.kenn.io/msgvault/internal/store"
)

// evalTestMode is the single search mode these end-to-end runs score. It is
// named once so the flag the run is configured with and the report key its
// assertions read can never drift apart.
const evalTestMode = "fts"

func newEvalCommand(t *testing.T, dir, qrels, topics string, flags ...string) (*cobra.Command, *evaltest.Recorder) {
	t.Helper()
	cfg := config.NewDefaultConfig()
	cfg.HomeDir, cfg.Data.DataDir = dir, dir
	recorder := &evaltest.Recorder{}
	var o Options
	cmd := o.Command(func(cmd *cobra.Command, _ []string) error {
		return o.Run(cmd, Runtime{
			Config:       cfg,
			MakeReranker: func(shape, _ string) (Reranker, error) { return recorder.ForShape(shape), nil },
			InitStore: func(ctx context.Context, st *store.Store) error {
				_, err := st.ConfigureConversationPolicy(ctx, cfg.ConversationPolicySettings(), time.Now())
				return err
			},
			UsageError: func(_ *cobra.Command, err error) error { return err },
			PrintJSON:  func(w io.Writer, v any) error { return json.NewEncoder(w).Encode(v) },
		})
	})
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	cmd.SetArgs(append([]string{
		"--qrels", evaltest.WriteFile(t, dir, "qrels.txt", qrels),
		"--topics", evaltest.WriteFile(t, dir, "topics.tsv", topics),
		"--modes", evalTestMode, "-n", "10",
	}, flags...))
	return cmd, recorder
}

func runFTSCommand(t *testing.T, cmd *cobra.Command) string {
	t.Helper()
	var out strings.Builder
	cmd.SetOut(&out)
	require.NoError(t, cmd.ExecuteContext(t.Context()), "eval run")
	return out.String()
}

// TestRunEval_ScoresATopicJudgedEntirelyNonRelevant is the regression for
// conflating "this topic was never judged" with "this topic was judged and
// nothing was relevant".
//
// Both produce an empty relevant set, and the command used to skip on exactly
// that. But an all-non-relevant topic is a real measurement — the run looked,
// and found nothing it should have found — and it can only ever score zero.
// Dropping it therefore removes a zero from every macro average and reports a
// better run than happened. TREC semantics are to score it; only a qid the
// qrels file never mentions has nothing to score against.
//
//   - q1 is judged relevant on the BM25 top hit: MRR 1.0, P@10 0.1.
//   - q2 is judged, every grade 0: MRR 0, P@10 0 — and must be counted.
//   - q3 appears in the topics file only, and must still be skipped.
//
// Before the fix this reported one topic at MRR 1.0; the honest answer is two
// topics at 0.5.
func TestRunEval_ScoresATopicJudgedEntirelyNonRelevant(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	dir := t.TempDir()
	evaltest.RankingArchive(t, dir)
	cmd, _ := newEvalCommand(t, dir,
		"q1 0 <m1@example.com> 1\n"+
			"q2 0 <m1@example.com> 0\n"+
			"q2 0 <m2@example.com> 0\n",
		"q1\trenewal\nq2\trenewal\nq3\trenewal\n", "--json")

	out := runFTSCommand(t, cmd)

	var report struct {
		TopicsEvaluated int `json:"topics_evaluated"`
		Results         map[string]struct {
			MRR    float64 `json:"MRR@10"`
			P      float64 `json:"P@10"`
			Topics int     `json:"topics"`
		} `json:"results"`
	}
	require.NoError(json.Unmarshal([]byte(out), &report), "parse report: %s", out)
	scored := report.Results[evalTestMode]

	assert.Equal(2, report.TopicsEvaluated,
		"the all-non-relevant topic is scored; only the unjudged q3 is skipped")
	assert.Equal(2, scored.Topics)
	assert.InDelta(0.5, scored.MRR, 1e-9,
		"q2 contributes a real zero to the macro average; skipping it reported 1.0")
	assert.InDelta(0.05, scored.P, 1e-9,
		"same for precision: (0.1 + 0) / 2, not 0.1")
}

// TestRunEval_FailsWhenNoTopicIsJudged pins the other side of the split: when
// the qrels file mentions none of the topics there is genuinely nothing to
// score, and the run must still fail with the id-mismatch guidance rather than
// report an empty run full of zeroes.
func TestRunEval_FailsWhenNoTopicIsJudged(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	dir := t.TempDir()
	evaltest.RankingArchive(t, dir)
	cmd, _ := newEvalCommand(t, dir, "other-1 0 <m1@example.com> 0\n", "q1\trenewal\n")

	err := cmd.ExecuteContext(t.Context())
	require.Error(err, "no topic was judged, so there is nothing to report")
	assert.Contains(err.Error(), "relevance judgments")
}
