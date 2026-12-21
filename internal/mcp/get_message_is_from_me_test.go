package mcp

import (
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestGetMessageReportsSenderOwnershipAfterAliasConfirmation(t *testing.T) {
	st := testutil.NewTestStore(t)
	source, id, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "owner@example.org", "request-1", "Request", "Please review")
	require.NoError(t, err)
	sender, err := st.EnsureParticipantContext(t.Context(), "desk@example.org", "Desk", "example.org")
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO message_recipients (message_id, participant_id, recipient_type, email_address) VALUES (?, ?, 'from', ?)`), id, sender, "desk@example.org")
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET sender_id = ? WHERE id = ?`), sender, id)
	require.NoError(t, err)

	reader := NewEmbeddedReader(st, "")
	t.Cleanup(reader.Close)
	readOwnership := func(t *testing.T) any {
		t.Helper()
		result, structured, err := reader.Call(t.Context(), []int64{source.ID}, &sdkmcp.CallToolRequest{Params: &sdkmcp.CallToolParamsRaw{Name: ToolGetMessage}}, map[string]any{"id": float64(id)})
		require.NoError(t, err)
		result.StructuredContent = structured
		require.False(t, result.IsError, task5SDKResultText(result))
		fields := task5StructuredAs[map[string]any](t, result)
		require.Contains(t, fields, "is_from_me")
		return fields["is_from_me"]
	}

	assert.Equal(t, false, readOwnership(t))

	require.NoError(t, st.AddAccountIdentityAndRefreshMessageAttributionContext(t.Context(), source.ID, "desk@example.org", "manual", ""))
	assert.Equal(t, true, readOwnership(t))
}
