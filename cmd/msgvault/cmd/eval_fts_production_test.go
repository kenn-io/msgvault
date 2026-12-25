//go:build fts5 && sqlite_vec

package cmd

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/evalcmd/evaltest"
	"go.kenn.io/msgvault/internal/store"
)

// writeEvalFile writes one of the run's input files and returns its path.
func writeEvalFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600), "write %s", name)
	return path
}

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
	cfg := testConfigValue()

	dir := t.TempDir()
	evaltest.RankingArchive(t, dir)

	savedCfg := cfg
	t.Cleanup(func() { cfg = savedCfg })
	cfg = config.NewDefaultConfig()
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	cfg.Data.DataDir = dir

	preserveEvalOptions(t)
	evalOptions.Qrels = writeEvalFile(t, dir, "qrels.txt",
		"q1 0 <m1@example.com> 1\nq2 0 <m1@example.com> 1\n")
	evalOptions.Topics = writeEvalFile(t, dir, "topics.tsv",
		"q1\trenewal\nq2\tbefore:invalid renewal\n")
	evalOptions.Modes = "fts"
	evalOptions.DocKey = "message"
	evalOptions.Limit = 10
	evalOptions.JSON = true

	cmd := &cobra.Command{}
	cmd.SetContext(testCtx)
	cmd.SetContext(testCtx)

	done := captureStdout(t)
	err := runEval(cmd, nil)
	out := done()
	require.NoError(t, err, "eval run")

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
	require.NoError(t, json.Unmarshal([]byte(out), &report), "parse report: %s", out)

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
	evalOptions.Qrels = writeEvalFile(t, dir, "qrels.txt", "q1 0 synthetic-chat-message 1\n")
	evalOptions.Topics = writeEvalFile(t, dir, "topics.tsv", "q1\tsynthetic needle\n")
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
