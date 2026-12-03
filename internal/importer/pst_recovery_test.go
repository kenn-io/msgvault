package importer

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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
