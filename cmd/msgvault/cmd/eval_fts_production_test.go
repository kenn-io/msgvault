//go:build fts5 && sqlite_vec

package cmd

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/evalcmd/evaltest"
	"go.kenn.io/msgvault/internal/store"
)

// TestRunEval_EndToEnd_RanksByRelevanceAndSkipsAMalformedTopic drives the whole
// command against a real archive, so the two fixes are pinned where they
// actually have to hold: at the call sites, not just in the helpers.
//
//   - q1 is scored through the production relevance-ranked FTS path. Its one
//     judged message is the subject hit, which BM25 puts at rank 1 (MRR 1.0)
//     and the old chronological path put at rank 3 (MRR 0.333).
//   - q2 carries a malformed date filter. search.Parse drops it and leaves the
//     broader query `renewal` behind, which would have scored exactly like q1
//     under a question nobody asked. It must be skipped and reported instead.
func TestRunEval_EndToEnd_RanksByRelevanceAndSkipsAMalformedTopic(t *testing.T) {
	registered, rest, err := rootCmd.Find([]string{"eval"})
	require.NoError(t, err)
	require.Empty(t, rest)
	require.NotNil(t, registered.RunE)
	dir := t.TempDir()
	evaltest.RankingArchive(t, dir)
	cfg := config.NewDefaultConfig()
	cfg.HomeDir, cfg.Data.DataDir = dir, dir
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})

	preserveEvalOptions(t)
	qrels := evaltest.WriteFile(t, dir, "qrels.txt",
		"q1 0 <m1@example.com> 1\nq2 0 <m1@example.com> 1\n")
	topics := evaltest.WriteFile(t, dir, "topics.tsv",
		"q1\trenewal\nq2\tbefore:invalid renewal\n")
	// Keep the registered value bindings but isolate the parser's Changed state.
	flags := pflag.NewFlagSet("eval", pflag.ContinueOnError)
	registered.Flags().VisitAll(func(f *pflag.Flag) {
		flag := *f
		flags.AddFlag(&flag)
	})
	require.NoError(t, flags.Parse([]string{
		"--qrels", qrels, "--topics", topics, "--modes", "fts",
		"--doc-key", "message", "-n", "10", "--json",
	}))

	var out bytes.Buffer
	oldCtx := registered.Context()
	t.Cleanup(func() {
		registered.SetContext(oldCtx)
		registered.SetOut(nil)
	})
	registered.SetContext(testCtx)
	registered.SetOut(&out)
	require.NoError(t, registered.RunE(registered, flags.Args()), "eval run")

	var report struct {
		TopicsEvaluated int `json:"topics_evaluated"`
		Results         map[string]struct {
			MRR    float64 `json:"MRR@10"`
			Topics int     `json:"topics"`
		} `json:"results"`
		Diagnostics struct {
			SkippedCells []string `json:"skipped_cells"`
		} `json:"diagnostics"`
	}
	require.NoError(t, json.Unmarshal(out.Bytes(), &report), "parse report: %s", out.String())

	assert.Equal(t, 1, report.TopicsEvaluated, "only the well-formed topic is scored")
	assert.Equal(t, 1, report.Results["fts"].Topics)
	assert.InDelta(t, 1.0, report.Results["fts"].MRR, 1e-9,
		"the relevance-ranked path puts the subject hit first; the chronological one scored 0.333 here")

	require.Len(t, report.Diagnostics.SkippedCells, 1, "the malformed topic must be reported, not dropped")
	assert.Contains(t, report.Diagnostics.SkippedCells[0], "topic q2")
	assert.Contains(t, report.Diagnostics.SkippedCells[0], "before:invalid renewal")
}

func TestRunEvalInitializesConversationPolicyBeforeScoring(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "msgvault.db"))
	require.NoError(t, err)
	require.NoError(t, st.InitSchema())
	source, err := st.GetOrCreateSource("slack", "synthetic-workspace")
	require.NoError(t, err)
	conversation, err := st.EnsureConversation(t.Context(), source.ID, "synthetic-room", "Synthetic room")
	require.NoError(t, err)
	require.NoError(t, st.SetConversationMemberCountContext(t.Context(), conversation, 3))
	message, err := st.UpsertMessage(&store.Message{
		SourceID: source.ID, ConversationID: conversation, SourceMessageID: "synthetic-chat-message",
		MessageType: "slack", Subject: sql.NullString{String: "Synthetic needle", Valid: true},
	})
	require.NoError(t, err)
	require.NoError(t, st.UpsertFTS(message, "Synthetic needle", "", "", "", ""))
	// Model an archive written before room policy: without a policy row the
	// chat room is hidden, so only eval's own initialization can score it.
	_, err = st.DB().ExecContext(t.Context(), `DELETE FROM conversation_policy`)
	require.NoError(t, err)
	require.NoError(t, st.Close())

	testCfg := config.NewDefaultConfig()
	testCfg.Data.DataDir = dir
	testCtx := testInvocationContext(t.Context(), testCfg, invocationOptions{})
	preserveEvalOptions(t)
	evalOptions.Qrels = evaltest.WriteFile(t, dir, "qrels.txt", "q1 0 synthetic-chat-message 1\n")
	evalOptions.Topics = evaltest.WriteFile(t, dir, "topics.tsv", "q1\tsynthetic needle\n")
	evalOptions.Modes = "fts"
	evalOptions.DocKey = "message"
	evalOptions.Limit = 10
	evalOptions.JSON = true
	cmd := &cobra.Command{}
	cmd.SetContext(testCtx)

	done := captureStdout(t)
	err = runEval(cmd, nil)
	out := done()
	require.NoError(t, err, "eval run")
	var report struct {
		Results map[string]struct {
			MRR float64 `json:"MRR@10"`
		} `json:"results"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &report), "parse report: %s", out)
	assert.InDelta(t, 1.0, report.Results["fts"].MRR, 1e-9, "known-small chat must be classified Full before eval scores it")
}
