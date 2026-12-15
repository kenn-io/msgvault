package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestTriageFeedbackThroughDaemonAdapter(t *testing.T) {
	f := storetest.New(t)
	cfg := &config.Config{HomeDir: t.TempDir()}
	cfg.Data.DataDir = t.TempDir()
	server := api.NewServer(cfg, &storeAPIAdapter{store: f.Store}, nil, slog.New(slog.DiscardHandler))
	t.Cleanup(func() { require.NoError(t, server.Shutdown(context.WithoutCancel(t.Context()))) })
	daemon := httptest.NewServer(server.Router())
	t.Cleanup(daemon.Close)
	ctx := configureRemoteDaemonForTest(t, daemon.URL)
	binary := os.Getenv("MSGVAULT_E2E_BINARY")
	home := t.TempDir()
	if binary != "" {
		configText := "[remote]\nurl = " + strconv.Quote(daemon.URL) + "\nallow_insecure = true\n"
		require.NoError(t, os.WriteFile(filepath.Join(home, "config.toml"), []byte(configText), 0600))
	}
	run := func(args ...string) string {
		t.Helper()
		if binary != "" {
			//nolint:gosec // The opt-in test runner supplies the built CLI.
			cmd := exec.CommandContext(ctx, binary, append([]string{"--home", home, "triage-feedback"}, args...)...)
			cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "USERPROFILE=" + home, "TMPDIR=" + home, "NO_COLOR=1"}
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			out, err := cmd.Output()
			require.NoError(t, err, stderr.String())
			return string(out)
		}
		command := newTriageFeedbackCommand()
		var out bytes.Buffer
		command.SetOut(&out)
		command.SetErr(&out)
		command.SetArgs(args)
		require.NoError(t, command.ExecuteContext(ctx), out.String())
		return out.String()
	}
	var first store.TriageFeedback
	for i := range 10 {
		output := run("add", "--identifier-type", "email", "--identifier", fmt.Sprintf("user%d@example.com", i), "--category", "Updates", "--conversation-id", strconv.FormatInt(f.ConvID, 10), "--json")
		var row store.TriageFeedback
		require.NoError(t, json.Unmarshal([]byte(output), &row))
		if i == 0 {
			first = row
			assert.Equal(t, "human", row.Source)
			assert.Equal(t, &f.ConvID, row.ConversationID)
			assert.Equal(t, "excluded", row.Outcome)
		}
		if i == 9 {
			assert.Equal(t, "sweep", row.Outcome)
			assert.Contains(t, row.RolledBackIDs, first.ID)
		}
	}
	args := []string{"list", "--category", "updates", "--identifier-type", "email", "--identifier", "user0@example.com"}
	history := run(args...)
	assert.Contains(t, history, "rolled_back")
	assert.Contains(t, history, "by 10 at")
	assert.NotContains(t, history, "user1@example.com")
	var restored store.TriageFeedback
	require.NoError(t, json.Unmarshal([]byte(run("reconfirm", strconv.FormatInt(first.ID, 10), "--json")), &restored))
	assert.Equal(t, &first.ID, restored.ReconfirmsID)
	assert.Contains(t, run(args...), "active")
	assert.Contains(t, run("remove", strconv.FormatInt(restored.ID, 10)), "Removed exclusion")
	assert.NotContains(t, run(args...), "active")
	assert.Contains(t, run("add", "--identifier-type", "telegram", "--identifier", "test-user", "--category", "updates", "--batch"), "batch")
}
