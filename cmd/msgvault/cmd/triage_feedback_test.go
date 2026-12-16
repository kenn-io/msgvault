package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"os"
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
	var runBinary func(...string) string
	if binary := os.Getenv("MSGVAULT_E2E_BINARY"); binary != "" {
		_, runBinary = remoteCLIForTest(t, binary, daemon.URL)
	}
	run := func(args ...string) string {
		t.Helper()
		if runBinary != nil {
			return runBinary(append([]string{"triage-feedback"}, args...)...)
		}
		command := newTriageFeedbackCommand()
		var out bytes.Buffer
		command.SetOut(&out)
		command.SetErr(&out)
		command.SetArgs(args)
		require.NoError(t, command.ExecuteContext(ctx), out.String())
		return out.String()
	}
	var first, tenth store.TriageFeedback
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
			tenth = row
			assert.Equal(t, "sweep", row.Outcome)
			assert.Contains(t, row.RolledBackIDs, first.ID)
		}
	}
	args := []string{"list", "--category", "updates", "--identifier-type", "email", "--identifier", "user0@example.com"}
	history := run(args...)
	assert.Contains(t, history, "rolled_back")
	assert.Contains(t, history, "by 10 at")
	assert.NotContains(t, history, "user1@example.com")
	assert.Contains(t, run("list", "--category", "updates"), tenth.Identifier)
	assert.Contains(t, run("add", "--identifier-type", "email", "--identifier", "batch@example.com", "--category", "updates", "--batch"), "sweep")
	assert.Regexp(t, `rolled_back\s+true\s+updates\s+email:batch@example.com`, run("list", "--category", "updates"))
	assert.Contains(t, run("reconfirm", strconv.FormatInt(tenth.ID, 10)), "excluded")
	var restored store.TriageFeedback
	require.NoError(t, json.Unmarshal([]byte(run("reconfirm", strconv.FormatInt(first.ID, 10), "--json")), &restored))
	assert.Equal(t, &first.ID, restored.ReconfirmsID)
	assert.Contains(t, run(args...), "active")
	assert.Contains(t, run("remove", strconv.FormatInt(restored.ID, 10)), "Removed exclusion")
	assert.NotContains(t, run(args...), "active")
	assert.Contains(t, run("add", "--identifier-type", "telegram", "--identifier", "test-user", "--category", "other", "--batch"), "batch")
}

func TestTriageFeedbackInvalidArguments(t *testing.T) {
	for _, args := range [][]string{
		{"remove", "0"}, {"reconfirm", "invalid"},
		{"list", "--category", ""},
		{"list", "--identifier-type", "", "--identifier", "", "--category", "newsletters"},
		{"list", "--identifier-type", "email", "--identifier", " "},
	} {
		cmd := newTriageFeedbackCommand()
		cmd.SetArgs(args)
		cmd.SilenceUsage, cmd.SilenceErrors = true, true
		err := cmd.ExecuteContext(t.Context())
		require.Error(t, err)
		assert.Equal(t, 2, ExitCode(err))
	}
}
