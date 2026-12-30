package cmd

import (
	"bytes"
	"errors"
	"os"
	"strconv"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestBeeperMergedRepairCommand(t *testing.T) {
	cfg := lifecycleTestConfig(t.TempDir())
	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	exec := func(q string, args ...any) {
		t.Helper()
		_, err := st.DB().ExecContext(t.Context(), q, args...)
		require.NoError(t, err)
	}
	exec(`INSERT INTO sources (source_type,identifier) VALUES ('beeper','owner'),('beeper','other')`)
	exec(`INSERT INTO conversations (source_id,source_conversation_id,conversation_type) SELECT id,'room','direct_chat' FROM sources`)
	exec(`INSERT INTO participants (display_name) VALUES ('Sender')`)
	exec(`INSERT INTO participant_identifiers (participant_id,identifier_type,identifier_value) SELECT id,'beeper','@sender:example.test' FROM participants`)
	exec(`INSERT INTO messages (source_id,conversation_id,source_message_id,message_type,sender_id) SELECT source_id,id,'msg','signal',(SELECT id FROM participants LIMIT 1) FROM conversations`)
	exec(`INSERT INTO message_raw (message_id,raw_data,raw_format,compression) SELECT id,?,'beeper_json','none' FROM messages`, []byte(`{"id":"msg","accountID":"owner","chatID":"room","senderID":"@sender:example.test"}`))

	t.Cleanup(func() { assert.NoError(t, st.Close()) })
	t.Setenv(daemonCLISubprocessEnv, strconv.Itoa(os.Getppid()))
	run := func(args ...string) (string, error) {
		var out bytes.Buffer
		cmd := newSyncBeeperCmd(nil)
		cmd.SetContext(withInvocation(t.Context(), testInvocationWithConfig(cfg)))
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(append([]string{"repair-merged"}, args...))
		err := cmd.Execute()
		return out.String(), err
	}
	out, err := run()
	require.NoError(t, err)
	assert.Contains(t, out, "other: 1 hide, 0 keep")
	var live int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE deleted_at IS NULL`).Scan(&live))
	assert.Equal(t, 2, live)
	out, err = run("--yes")
	require.NoError(t, err)
	assert.Contains(t, out, "Hidden 1")
	assert.Contains(t, out, "Undo with: msgvault source beeper sync repair-merged --undo ")
	fields := bytes.Fields([]byte(out))
	var batch string
	for i, field := range fields {
		if string(field) == "--undo" && i+1 < len(fields) {
			batch = string(fields[i+1])
			break
		}
	}
	require.NotEmpty(t, batch)
	out, err = run("--undo", batch)
	require.NoError(t, err)
	assert.Contains(t, out, "Restored 1")
}

func TestBeeperMergedRepairMaintenance(t *testing.T) {
	assert.False(t, manualSyncCLICommand([]string{"sync-beeper", "repair-merged"}))
	assert.True(t, manualSyncCLICommand([]string{"sync-beeper", "repair-merged", "--yes"}))
	assert.True(t, manualSyncCLICommand([]string{"sync-beeper", "repair-merged", "--yes=1"}))
	assert.False(t, manualSyncCLICommand([]string{"sync-beeper", "repair-merged", "--yes=false"}))
	assert.False(t, manualSyncCLICommand([]string{"sync-beeper", "repair-merged", "--yes", "--yes=0"}))
	assert.True(t, manualSyncCLICommand([]string{"sync-beeper", "repair-merged", "--undo=batch"}))
	assert.False(t, attachmentProducingCommand([]string{"sync-beeper", "repair-merged", "--yes"}))
}

func TestBeeperMergedRepairUsesDaemonRunner(t *testing.T) {
	server, requests := newDaemonCLIRunnerTestServer(t, func(req daemonCLIRunTestRequest) {
		assert.Equal(t, []string{"sync-beeper", "repair-merged", "--yes"}, req.Args)
	}, `{"type":"stdout","data":"done\n"}`, `{"type":"complete"}`)
	root := &cobra.Command{Use: "msgvault"}
	root.AddCommand(newSyncBeeperCmd(nil))
	root.SetContext(configureRemoteDaemonForTest(t, server.URL))
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs([]string{"sync-beeper", "repair-merged", "--yes"})
	require.NoError(t, root.Execute())
	assert.EqualValues(t, 1, requests.Load())
	assert.Contains(t, out.String(), "done")
}

func TestBeeperMergedPreviewReasonCounts(t *testing.T) {
	var report store.BeeperMergedCopies
	for i := range 25 {
		report.Keep = append(report.Keep, store.BeeperMergedCopy{MessageID: int64(i + 1), Account: "other", Reason: "owner_missing"})
	}
	report.Keep = append(report.Keep, store.BeeperMergedCopy{MessageID: 26, Account: "other", Reason: "payload_mismatch"})
	var out bytes.Buffer
	require.NoError(t, writeBeeperMergedPreview(&out, report))
	assert.Contains(t, out.String(), "owner_missing: 25 kept")
	assert.Contains(t, out.String(), "payload_mismatch: 1 kept")
	assert.Contains(t, out.String(), "... 6 more kept messages")
	assert.NotContains(t, out.String(), "message 21,")
}

// failBeeperPreviewWrite fails a selected write to exercise each output path.
type failBeeperPreviewWrite struct {
	remaining int
	err       error
}

func (w *failBeeperPreviewWrite) Write(p []byte) (int, error) {
	if w.remaining == 0 {
		return 0, w.err
	}
	w.remaining--
	return len(p), nil
}

func TestBeeperMergedPreviewWriteErrors(t *testing.T) {
	var report store.BeeperMergedCopies
	for i := range 21 {
		report.Keep = append(report.Keep, store.BeeperMergedCopy{MessageID: int64(i + 1), Account: "other", Reason: "owner_missing"})
	}
	writeErr := errors.New("write failed")
	// Header, account, reason, 20 details, truncation, and footer.
	for i := range 25 {
		w := &failBeeperPreviewWrite{remaining: i, err: writeErr}
		err := writeBeeperMergedPreview(w, report)
		require.ErrorIs(t, err, writeErr)
		assert.Contains(t, err.Error(), "write repair preview")
	}
}
