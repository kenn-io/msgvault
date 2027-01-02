package cmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/apiprotocol"
)

// Exercise provider fixtures with the same flags and request as the CLI.
func testDraftRequest(t *testing.T, args []string) apiprotocol.DraftRequest {
	t.Helper()
	root := newTestRootCmd()
	registerRootFlags(root)
	cmd := draftCommandConstructors[args[0]]()
	root.AddCommand(cmd)
	require.NoError(t, cmd.ParseFlags(args[1:]))
	return draftRequest(cmd, args[0], cmd.Flags().Args())
}

func TestDraftRequestValidation(t *testing.T) {
	t.Parallel()
	id := int64(42)
	for _, req := range []apiprotocol.DraftRequest{
		{Operation: api.DraftReply, MessageID: id},
		{Operation: api.DraftReply, Body: new("")},
		{Operation: api.DraftCompose, SourceID: new(int64(0)), To: []string{"user@example.com"}},
		{Operation: api.DraftCompose, Account: new("user@example.com"), SourceID: &id, To: []string{"recipient@example.com"}},
		{Operation: api.DraftCompose, Conversation: &id, Subject: new("")},
		{Operation: api.DraftForward, MessageID: id, To: []string{"user@example.com"}},
		{Operation: api.DraftForward, MessageID: id, SourceID: &id},
		{Operation: api.DraftGet, DraftID: "d1", Conversation: &id},
		{Operation: api.DraftEdit, DraftID: "d1", Revision: &id},
		{Operation: api.DraftDelete, DraftID: "d1", Revision: &id, ValidateOnly: true},
		{Operation: api.DraftRecover, DraftID: "d1", Revision: &id, Body: new("")},
		{Operation: api.DraftRecover, DraftID: "d1", Revision: new(int64(0))},
		{Operation: api.DraftRecover, DraftID: "d1"},
		{Operation: api.DraftSendAs},
		{Operation: "message send"},
	} {
		err := (&storeAPIAdapter{}).RunDraft(t.Context(), req, nil, nil)
		assert.EqualError(t, err, "invalid_args", req.Operation)
	}
}

func TestDraftReplyEmptyBody(t *testing.T) {
	t.Parallel()
	req := testDraftRequest(t, []string{"draft-reply", "42", "--source-id", "7", "--all", "--body=", "--strict=false", "--validate-only"})
	require.NoError(t, validateDraftRequest(req))
	assert.Equal(t, new(""), req.Body)
	assert.True(t, req.All)
	assert.True(t, req.ValidateOnly)
	assert.False(t, req.Strict)
	assert.Equal(t, new(int64(7)), req.SourceID)
}
