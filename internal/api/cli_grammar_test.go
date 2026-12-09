package api

import (
	"bytes"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/agentgrant"
	"go.kenn.io/msgvault/internal/cligrammar"
	"go.kenn.io/msgvault/internal/clirun"
)

func TestCLIGrammarAllowlistAndDispatchParity(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)

	for _, move := range cligrammar.Moves() {
		legacyArgs := append(strings.Fields(move.Legacy), "--help")
		canonicalArgs := append(strings.Fields(move.Canonical), "--help")
		assert.Equal(
			cliRunCommandAllowed(legacyArgs),
			cliRunCommandAllowed(canonicalArgs),
			"allowlist parity for %q -> %q", move.Legacy, move.Canonical,
		)
	}

	// Native source commands remain allowed alongside grouped moves.
	assert.True(cliRunCommandAllowed([]string{"source", "feeds", "sync"}))
	assert.True(cliRunCommandAllowed([]string{"source", "facebook-comments", "sync"}))
	assert.True(cliRunCommandAllowed([]string{"source", "slack", "add", "workspace"}))
	assert.True(cliRunCommandAllowed([]string{"source", "beeper", "sync", "reanchor", "--account", "signal"}))
	assert.True(cliRunCommandAllowed([]string{"import", "mbox", "user@example.com", "archive.mbox"}))
	assert.True(cliRunCommandAllowed([]string{"draft", "reply", "123"}))
	assert.False(cliRunCommandAllowed([]string{"draft", "reply"}))
}

func TestCLIGrammarDraftAndEnvParity(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	assert.True(IsCLIRunDraftReply([]string{"draft", "reply", "123"}))
	assert.True(IsCLIRunDraftCompose([]string{"draft", "compose", "--to", "a@example.com"}))
	assert.True(IsCLIRunDraftForward([]string{"draft", "forward", "123"}))
	assert.True(IsCLIRunDraftLifecycle([]string{"draft", "get", "d1"}))
	assert.True(IsCLIRunDraftLifecycle([]string{"draft", "edit", "d1"}))
	assert.True(IsCLIRunDraftLifecycle([]string{"draft", "delete", "d1"}))
	assert.True(IsCLIRunDraftLifecycle([]string{"draft", "recover", "d1"}))
	assert.True(IsCLIRunDraftSendAs([]string{"draft", "send-as", "--account", "a@example.com"}))
	assert.Equal(CLIRunDraftLifecyclePermissions("draft-edit"), CLIRunDraftLifecyclePermissions("draft edit"))

	grant := &agentgrant.Grant{
		Permissions: []agentgrant.Permission{agentgrant.PermissionDraftCreate},
	}
	assert.True(delegatedCLIRunAdmitted([]string{"draft", "reply", "123"}, grant))
	assert.False(delegatedCLIRunAdmitted([]string{"draft", "delete", "d1"}, grant))

	srv := &Server{}
	assert.True(srv.cliRunEnvAllowedForCommand([]string{"source", "inline", "add"}, clirun.EnvInlineOAuth))
	assert.True(srv.cliRunEnvAllowedForCommand([]string{"source", "telegram", "add"}, clirun.EnvTelegramLogin))
	assert.False(srv.cliRunEnvAllowedForCommand([]string{"source", "slack", "add"}, clirun.EnvTelegramLogin))

	body, err := json.Marshal(map[string]any{"args": []string{"draft", "delete", "d1"}})
	require.NoError(err)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/cli/run", bytes.NewReader(body))
	_, skip, err := cliRunGateDecision(req, requestAuthentication{Mode: AuthModeDelegated, Grant: grant})
	require.NoError(err)
	assert.True(skip, "unadmitted canonical delegated draft command must skip the operation gate")
}
