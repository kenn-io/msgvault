package cmd

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/beeper"
	"go.kenn.io/msgvault/internal/beeperidentity"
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
	// Import a real synthetic Beeper response, then reproduce the older importer’s
	// cross-account copy in the archive without contacting a Beeper service.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/chats/search":
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{map[string]any{"id": "!room:example.test", "accountID": "owner", "network": "Signal", "title": "Peer", "type": "single", "lastActivity": "2025-01-01T00:00:00Z", "participants": map[string]any{"items": []any{map[string]any{"id": "@sender:example.test", "fullName": "Sender"}}, "hasMore": false}}}, "hasMore": false})
		case "/v1/chats/!room:example.test/messages":
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{map[string]any{"id": "msg", "chatID": "!room:example.test", "accountID": "owner", "senderID": "@sender:example.test", "timestamp": "2025-01-01T00:00:00Z", "sortKey": "1", "type": "TEXT", "text": "Synthetic message"}}, "hasMore": false})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	cfg.Beeper.URL = server.URL
	imp := beeper.NewImporter(st, beeperClient(cfg, "synthetic-token"))
	_, err := imp.Import(t.Context(), beeper.ImportOptions{AccountID: "owner", NoMedia: true})
	require.NoError(t, err)
	exec(`INSERT INTO sources (source_type,identifier) VALUES ('beeper','other')`)
	exec(`INSERT INTO conversations (source_id,source_conversation_id,conversation_type) SELECT s.id,c.source_conversation_id,c.conversation_type FROM sources s CROSS JOIN conversations c WHERE s.identifier='other'`)
	exec(`INSERT INTO messages (source_id,conversation_id,source_message_id,message_type,sent_at,sender_id) SELECT s.id,c.id,m.source_message_id,m.message_type,m.sent_at,m.sender_id FROM messages m JOIN sources owner ON owner.id=m.source_id CROSS JOIN sources s JOIN conversations c ON c.source_id=s.id WHERE owner.identifier='owner' AND s.identifier='other'`)
	exec(`INSERT INTO participants (display_name) VALUES ('Other account sender')`)
	exec(`INSERT INTO participant_identifiers (participant_id,identifier_type,identifier_value) SELECT id,'beeper',? FROM participants WHERE display_name='Other account sender'`, beeperidentity.Fallback("other", "@sender:example.test"))
	exec(`UPDATE messages SET sender_id=(SELECT id FROM participants WHERE display_name='Other account sender') WHERE source_id=(SELECT id FROM sources WHERE identifier='other')`)
	exec(`INSERT INTO message_raw (message_id,raw_data,raw_format,compression) SELECT copy.id,r.raw_data,r.raw_format,r.compression FROM messages copy JOIN sources s ON s.id=copy.source_id CROSS JOIN message_raw r WHERE s.identifier='other'`)
	exec(`INSERT INTO message_bodies (message_id,body_text,body_html) SELECT copy.id,b.body_text,b.body_html FROM messages copy JOIN sources s ON s.id=copy.source_id CROSS JOIN message_bodies b WHERE s.identifier='other'`)

	t.Cleanup(func() { assert.NoError(t, st.Close()) })
	t.Setenv(daemonCLISubprocessEnv, strconv.Itoa(os.Getppid()))
	run := func(args ...string) (string, error) {
		var out bytes.Buffer
		cmd := newSyncBeeperCmd()
		cmd.SetContext(withInvocation(t.Context(), testInvocationWithConfig(cfg)))
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(append([]string{"repair-merged"}, args...))
		err := cmd.Execute()
		return out.String(), err
	}
	out, err := run()
	require.NoError(t, err)
	assert.Contains(t, out, "other: 1")
	assert.NotContains(t, out, "owner: owner")
	assert.Contains(t, out, "purge-deduped")
	var live int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE deleted_at IS NULL`).Scan(&live))
	assert.Equal(t, 2, live)
	exec(`UPDATE message_raw SET raw_data=? WHERE message_id IN (SELECT m.id FROM messages m JOIN sources s ON s.id=m.source_id WHERE s.identifier='other')`, []byte(`{"id":"msg","accountID":"owner","chatID":"changed","senderID":"@sender:example.test"}`))
	out, err = run("--yes")
	require.NoError(t, err)
	assert.Contains(t, out, "Hidden 0")
	exec(`UPDATE message_raw SET raw_data=(SELECT r.raw_data FROM message_raw r JOIN messages m ON m.id=r.message_id JOIN sources s ON s.id=m.source_id WHERE s.identifier='owner'), compression=(SELECT r.compression FROM message_raw r JOIN messages m ON m.id=r.message_id JOIN sources s ON s.id=m.source_id WHERE s.identifier='owner') WHERE message_id IN (SELECT m.id FROM messages m JOIN sources s ON s.id=m.source_id WHERE s.identifier='other')`)
	out, err = run("--yes")
	require.NoError(t, err)
	assert.Contains(t, out, "Hidden 1")
	assert.Contains(t, out, "--undo ")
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
	assert.True(t, manualSyncCLICommand([]string{"sync-beeper", "repair-merged", "--yes=t"}))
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
	root.AddCommand(newSyncBeeperCmd())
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
