package importer

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
)

func TestImportPst_RemovedMessageWarning(t *testing.T) {
	st := openIntegrationStore(t)
	path := filepath.Join(pstTestdataDir, "support.pst")
	opts := PstImportOptions{Identifier: "removed@example.test", NoResume: true}
	first, err := ImportPst(t.Context(), st, path, opts)
	require.NoError(t, err)
	archiveID, err := pstArchiveFingerprint(path)
	require.NoError(t, err)
	run, err := st.StartSync(first.SourceID, "import-pst")
	require.NoError(t, err)
	key := fmt.Sprintf("pst-%s-deleted-entry#1", archiveID)
	require.NoError(t, st.RecordSyncRunItemContext(t.Context(), store.SyncRunItem{SyncRunID: run, SourceMessageID: key, Phase: "ingest", Status: store.SyncRunItemStatusError, ErrorKind: "pst_attachment_unreadable", ErrorMessage: "unreadable"}))
	require.NoError(t, st.FailSync(run, "interrupted"))

	skipped := opts
	skipped.SkipFolders = []string{"Drafts"}
	partial, err := ImportPst(t.Context(), st, path, skipped)
	require.NoError(t, err)
	items, err := st.ListUnresolvedSyncItemErrors(t.Context(), first.SourceID)
	require.NoError(t, err)
	assert.Len(t, items, 1)
	assert.Equal(t, int64(1), partial.Errors)

	next, err := ImportPst(t.Context(), st, path, opts)
	require.NoError(t, err)
	items, err = st.ListUnresolvedSyncItemErrors(t.Context(), first.SourceID)
	require.NoError(t, err)
	assert.Empty(t, items)
	assert.Zero(t, next.Errors)
}

func TestImportPst_FinalCheckpointFailure(t *testing.T) {
	st := openIntegrationStore(t)
	_, err := st.DB().ExecContext(t.Context(), `CREATE TRIGGER reject_final_checkpoint BEFORE UPDATE ON sync_runs WHEN NEW.messages_processed > 0 BEGIN SELECT RAISE(FAIL, 'checkpoint unavailable'); END`)
	require.NoError(t, err)
	summary, err := ImportPst(t.Context(), st, filepath.Join(pstTestdataDir, "support.pst"), PstImportOptions{Identifier: "checkpoint@example.test", NoResume: true})
	require.ErrorContains(t, err, "checkpoint unavailable")
	require.NotNil(t, summary)
	assert.True(t, summary.HardErrors)
	var status string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT status FROM sync_runs ORDER BY id DESC LIMIT 1`).Scan(&status))
	assert.Equal(t, "failed", status)
}
