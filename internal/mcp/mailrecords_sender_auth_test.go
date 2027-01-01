package mcp

import (
	"context"
	"database/sql"
	"log/slog"
	"net/http/httptest"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/mcp/mcptest"
	"go.kenn.io/msgvault/internal/mcp/messages"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/senderauth"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestMessageRecordsSenderAuthentication(t *testing.T) {
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	source, id, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "records@example.test", "receipt", "Order", "Order B-42")
	requirements.NoError(err)
	participant, err := st.EnsureParticipantContext(t.Context(), "sender@example.test", "Sender", "example.test")
	requirements.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO message_recipients (message_id, participant_id, recipient_type, email_address) VALUES (?, ?, 'from', ?)`), id, participant, "sender@example.test")
	requirements.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET sender_id = ? WHERE id = ?`), participant, id)
	requirements.NoError(err)
	body := `<p>Order B-42</p><script type="application/ld+json">{"@context":"https://schema.org","@type":"Order","orderNumber":"B-42"}</script>`
	requirements.NoError(st.UpsertMessageBody(id, sql.NullString{String: "Order B-42", Valid: true}, sql.NullString{String: body, Valid: true}))
	cfg := &config.Config{
		Data:       config.DataConfig{DataDir: t.TempDir()},
		Server:     config.ServerConfig{APIKey: "owner", AgentAccess: true},
		SenderAuth: config.SenderAuthConfig{Sources: []config.SenderAuthSource{{SourceID: source.ID, TrustedAuthservIDs: []string{"mx.example.test"}}}},
	}
	srv := api.NewServerWithOptions(api.ServerOptions{Config: cfg, Store: st, Engine: query.NewEngine(st.DB(), st.IsPostgreSQL()), Logger: slog.New(slog.DiscardHandler)})
	// Cleanup runs after t.Context() is canceled.
	t.Cleanup(func() { requirements.NoError(srv.Shutdown(context.WithoutCancel(t.Context()))) })
	server := httptest.NewServer(srv.Router())
	t.Cleanup(server.Close)
	owner, err := daemonclient.New(daemonclient.Config{URL: server.URL, APIKey: "owner", AllowInsecure: true})
	requirements.NoError(err)
	t.Cleanup(func() { _ = owner.Close() })
	grant, err := owner.IssueAgentToken(t.Context(), "records", []string{"message.read"}, []int64{source.ID}, nil, nil, time.Time{})
	requirements.NoError(err)
	agent, err := daemonclient.New(daemonclient.Config{URL: server.URL, AgentToken: grant.Secret, AllowInsecure: true})
	requirements.NoError(err)
	t.Cleanup(func() { _ = agent.Close() })
	session := task5ConnectClient(t, agentServeOptions(t, agent), true)
	for _, tc := range []struct {
		name, header string
		want         *senderauth.Verdict
	}{
		{"verified", "mx.example.test; dmarc=pass header.from=example.test",
			&senderauth.Verdict{Verified: true, Domain: "example.test", AuthservID: "mx.example.test", DMARC: "pass"}},
		{"failed", "mx.example.test; dmarc=fail header.from=example.test",
			&senderauth.Verdict{Domain: "example.test", AuthservID: "mx.example.test", DMARC: "fail"}},
		{"unpinned receiver", "mx.other.test; dmarc=pass header.from=example.test", &senderauth.Verdict{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertions := assert.New(t)
			requirements := require.New(t)
			requirements.NoError(st.UpsertMessageRaw(id, []byte("From: sender@example.test\r\nAuthentication-Results: "+tc.header+"\r\n\r\nOrder B-42")))
			result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: ToolGetMessageRecords, Arguments: map[string]any{"message_id": float64(id)}})
			requirements.NoError(err)
			requirements.False(result.IsError, task5SDKResultText(result))
			value := task5StructuredAs[messageRecordsResponse](t, result)
			assertions.Equal(tc.want, value.SenderAuth)
			assertions.Equal("order", value.Kind)
			requirements.Len(value.Records, 1)
			if !tc.want.Verified {
				return
			}
			h := newTestHandlers(daemonclient.NewEngineAdapter(owner))
			list := mcptest.RunTool[messages.ListMessagesResponse](t, messages.ToolListMessages, h.ListMessages, map[string]any{})
			requirements.Len(list.Data, 1)
			thread := mcptest.RunTool[query.ThreadPage](t, ToolListThread, h.listThread, map[string]any{"id": float64(id)})
			requirements.Len(thread.Messages, 1)
			assertions.Equal(tc.want, list.Data[0].SenderAuth)
			assertions.Equal(tc.want, thread.Messages[0].SenderAuth)
			assertions.NotEmpty(list.Data[0].SenderClass)
			assertions.NotEmpty(list.Data[0].SenderClassBasis)
			assertions.NotEmpty(list.Data[0].SenderRelationship)
			assertions.Equal(list.Data[0].Readout, thread.Messages[0].Readout)
		})
	}
	// The embedded reader has no receiver pins, so it reports no verdict.
	embedded := NewEmbeddedReader(st, "")
	t.Cleanup(embedded.Close)
	local, structured, err := embedded.Call(t.Context(), []int64{source.ID}, &sdkmcp.CallToolRequest{Params: &sdkmcp.CallToolParamsRaw{Name: ToolGetMessageRecords}}, map[string]any{"message_id": float64(id)})
	requirements.NoError(err)
	local.StructuredContent = structured
	requirements.False(local.IsError, task5SDKResultText(local))
	assert.Nil(t, task5StructuredAs[messageRecordsResponse](t, local).SenderAuth)
}
