package cmd

import (
	"bytes"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestMergeAccountRequiresExplicitConfirmation(t *testing.T) {
	command := newMergeAccountCmd()
	command.SetArgs([]string{
		"--from", "source@example.test",
		"--into", "destination@example.test",
	})

	err := command.ExecuteContext(t.Context())
	require.ErrorContains(t, err, "merge retires the historical source")
	require.ErrorContains(t, err, "--yes")
}

func TestMergeAccountNoticeAfterMove(t *testing.T) {
	st := testutil.NewTestStore(t)
	from, err := st.GetOrCreateSource("beeper", "history-synthetic")
	require.NoError(t, err)
	into, err := st.GetOrCreateSource("beeper", "live-synthetic")
	require.NoError(t, err)
	conv, err := st.EnsureConversationWithTypeContext(t.Context(), from.ID, "room", "direct_chat", "synthetic")
	require.NoError(t, err)
	_, err = st.UpsertMessage(&store.Message{SourceID: from.ID, ConversationID: conv, SourceMessageID: "message", MessageType: "beeper"})
	require.NoError(t, err)
	cfg := testConfigValue()
	srv := api.NewServer(cfg, &storeAPIAdapter{store: st, config: cfg, logger: testLoggerValue()}, nil, testLoggerValue())
	server := httptest.NewServer(srv.Router())
	t.Cleanup(server.Close)
	cmd := newMergeAccountCmd()
	cmd.SetContext(configureRemoteDaemonForTest(t, server.URL))
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetArgs([]string{"--from", from.Identifier, "--into", into.Identifier, "--yes"})
	require.NoError(t, cmd.Execute())
	assert.Contains(t, out.String(), "deduplicate --account live-synthetic --across-conversations --dry-run")
}
