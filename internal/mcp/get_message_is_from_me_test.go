package mcp

import (
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/mcp/messages"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestGetMessageReportsSenderOwnershipAfterAliasConfirmation(t *testing.T) {
	f := storetest.New(t)
	id := f.PersistEmail(storetest.EmailSpec{From: "desk@example.org", To: []string{storetest.OwnerAddress}, Subject: "Request", Body: "Please review"})

	reader := NewEmbeddedReader(f.Store, "")
	t.Cleanup(reader.Close)
	readOwnership := func(t *testing.T) any {
		t.Helper()
		result, structured, err := reader.Call(t.Context(), []int64{f.Source.ID}, &sdkmcp.CallToolRequest{Params: &sdkmcp.CallToolParamsRaw{Name: messages.ToolGetMessage}}, map[string]any{"id": float64(id)})
		require.NoError(t, err)
		result.StructuredContent = structured
		require.False(t, result.IsError, task5SDKResultText(result))
		fields := task5StructuredAs[map[string]any](t, result)
		require.Contains(t, fields, "is_from_me")
		return fields["is_from_me"]
	}

	assert.Equal(t, false, readOwnership(t))

	require.NoError(t, f.Store.AddAccountIdentityAndRefreshMessageAttributionContext(t.Context(), f.Source.ID, "desk@example.org", "manual", ""))
	assert.Equal(t, true, readOwnership(t))
}
