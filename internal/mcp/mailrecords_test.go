package mcp

import (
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
	"go.kenn.io/msgvault/internal/mailrecords"
	"go.kenn.io/msgvault/internal/messageimport"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestMessageRecordsDaemonAndEmbeddedScope(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	source, allowed, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "reader@example.test", "allowed", "Order", "Order B-42")
	requirements.NoError(err)
	parcel, err := messageimport.NewImporter(st, messageimport.Hooks{}).Import(t.Context(), messageimport.Request{
		Source: messageimport.MessageImportSource{Identifier: "dispatch", AccountEmail: "reader@example.test"},
		Message: messageimport.ImportedMessage{
			ExternalID: "status", MessageType: "shipment", Title: "Delivery",
			Conversation: messageimport.MessageImportConversation{ExternalID: "box"},
			Sender:       messageimport.MessageImportSender{Name: "Example"}, SentAt: "2026-12-12T14:00:00Z",
			Records: []mailrecords.ImportedRecord{{Type: "ParcelDelivery", Fields: map[string]string{"tracking_number": "00123"}}},
			Related: []messageimport.MessageReference{{RFCMessageID: "dispatch@example.test"}},
		},
	})
	requirements.NoError(err)
	sources := []int64{source.ID, parcel.SourceID}
	_, outside, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "outside@example.test", "outside", "Outside", "Secret order")
	requirements.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind("UPDATE messages SET rfc822_message_id = ? WHERE id IN (?, ?)"), "<dispatch@example.test>", allowed, outside)
	requirements.NoError(err)
	_, loginFooter, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "reader@example.test", "login-footer", "Your order receipt", "Order B-43")
	requirements.NoError(err)
	body := `<p>Order B-42</p><script type="application/ld+json">{"@context":"https://schema.org","@type":"Order","orderNumber":"B-42"}</script>`
	requirements.NoError(st.UpsertMessageBody(allowed, sql.NullString{String: "Order B-42", Valid: true}, sql.NullString{String: body, Valid: true}))
	loginFooterBody := `<p>Order B-43</p><p>Sign in to view your order.</p><a href="https://shop.example.test/login?return=%2Forders">Sign in</a><script type="application/ld+json">{"@context":"https://schema.org","@type":"Order","orderNumber":"B-43"}</script>`
	requirements.NoError(st.UpsertMessageBody(loginFooter, sql.NullString{String: "Order B-43", Valid: true}, sql.NullString{String: loginFooterBody, Valid: true}))
	srv := api.NewServerWithOptions(api.ServerOptions{Config: &config.Config{Server: config.ServerConfig{APIKey: "owner", AgentAccess: true}}, Store: st, Engine: query.NewEngine(st.DB(), st.IsPostgreSQL()), Logger: slog.New(slog.DiscardHandler)})
	server := httptest.NewServer(srv.Router())
	t.Cleanup(server.Close)
	owner, err := daemonclient.New(daemonclient.Config{URL: server.URL, APIKey: "owner", AllowInsecure: true})
	requirements.NoError(err)
	t.Cleanup(func() { _ = owner.Close() })
	grant, err := owner.IssueAgentToken(t.Context(), "records", []string{"message.read"}, sources, nil, nil, time.Time{})
	requirements.NoError(err)
	agent, err := daemonclient.New(daemonclient.Config{URL: server.URL, AgentToken: grant.Secret, AllowInsecure: true})
	requirements.NoError(err)
	t.Cleanup(func() { _ = agent.Close() })
	detail, err := agent.GetMessageContext(t.Context(), parcel.MessageID)
	requirements.NoError(err)
	assertions.Equal([]int64{allowed}, detail.LinkedMessageIDs)
	reverse, err := agent.GetMessageContext(t.Context(), allowed)
	requirements.NoError(err)
	assertions.Equal([]int64{parcel.MessageID}, reverse.LinkedMessageIDs)
	session := task5ConnectClient(t, agentServeOptions(t, agent), true)
	embedded := NewEmbeddedReader(st, "")
	t.Cleanup(embedded.Close)
	for _, mode := range []string{"daemon", "embedded"} {
		t.Run(mode, func(t *testing.T) {
			assertions := assert.New(t)
			requirements := require.New(t)
			call := func(id int64) *sdkmcp.CallToolResult {
				t.Helper()
				args := map[string]any{"message_id": float64(id)}
				if mode == "daemon" {
					result, callErr := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: ToolGetMessageRecords, Arguments: args})
					requirements.NoError(callErr)
					return result
				}
				result, structured, callErr := embedded.Call(t.Context(), sources, &sdkmcp.CallToolRequest{Params: &sdkmcp.CallToolParamsRaw{Name: ToolGetMessageRecords}}, args)
				requirements.NoError(callErr)
				result.StructuredContent = structured
				return result
			}
			shipment := call(parcel.MessageID)
			requirements.False(shipment.IsError, task5SDKResultText(shipment))
			claim := task5StructuredAs[messageRecordsResponse](t, shipment)
			requirements.Len(claim.Records, 1)
			assertions.Equal("shipment", claim.Kind)
			assertions.Equal("import", claim.KindSource)
			assertions.Equal("importer", claim.Records[0].Fields["tracking_number"].Origin)
			assertions.Equal("00123", claim.Records[0].Fields["tracking_number"].Value)
			result := call(allowed)
			requirements.False(result.IsError, task5SDKResultText(result))
			value := task5StructuredAs[messageRecordsResponse](t, result)
			assertions.Equal(allowed, value.MessageID)
			assertions.Equal("order", value.Kind)
			requirements.Len(value.Records, 1)
			assertions.Equal("B-42", value.Records[0].Fields["order_number"].Value)
			assertions.Equal("unknown", value.Records[0].Fields["order_number"].Origin)
			assertions.Equal("untrusted_text", value.Records[0].Fields["order_number"].Trust)
			receipt := call(loginFooter)
			requirements.False(receipt.IsError, task5SDKResultText(receipt))
			receiptValue := task5StructuredAs[messageRecordsResponse](t, receipt)
			assertions.Equal("order", receiptValue.Kind)
			requirements.Len(receiptValue.Records, 1)
			assertions.Equal("B-43", receiptValue.Records[0].Fields["order_number"].Value)
			denied, missing := call(outside), call(outside+100000)
			assertions.True(denied.IsError)
			assertions.True(missing.IsError)
			assertions.Equal(task5SDKResultText(missing), task5SDKResultText(denied))
		})
	}
	// A record value that is a sign-in code only next to the subject is
	// withheld from the owner and from the delegated reader.
	_, err = st.DB().ExecContext(t.Context(), st.Rebind("UPDATE messages SET subject = ? WHERE id = ?"), "Your sign-in code", parcel.MessageID)
	requirements.NoError(err)
	ownerSession := task5ConnectClient(t, ServeOptions{Engine: daemonclient.NewEngineAdapter(owner)}, true)
	for reader, client := range map[string]*sdkmcp.ClientSession{"owner": ownerSession, "agent": session} {
		withheld, callErr := client.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: ToolGetMessageRecords, Arguments: map[string]any{"message_id": parcel.MessageID}})
		requirements.NoError(callErr)
		requirements.False(withheld.IsError, task5SDKResultText(withheld))
		assertions.Empty(task5StructuredAs[messageRecordsResponse](t, withheld).Records, reader)
		assertions.NotContains(task5SDKResultText(withheld), "00123", reader)
	}
	// The tool reads again rather than retaining extracted records.
	requirements.NoError(st.UpsertMessageBody(allowed, sql.NullString{}, sql.NullString{String: `<script type="application/ld+json">{broken`, Valid: true}))
	result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: ToolGetMessageRecords, Arguments: map[string]any{"message_id": allowed}})
	requirements.NoError(err)
	requirements.False(result.IsError)
	assertions.Empty(task5StructuredAs[messageRecordsResponse](t, result).Records)
	requirements.NoError(st.UpsertMessageBody(allowed, sql.NullString{String: "Your sign-in verification code is 654321", Valid: true}, sql.NullString{String: body, Valid: true}))
	result, err = session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: ToolGetMessageRecords, Arguments: map[string]any{"message_id": allowed}})
	requirements.NoError(err)
	requirements.False(result.IsError)
	value := task5StructuredAs[messageRecordsResponse](t, result)
	assertions.Equal("verification", value.Kind)
	assertions.Empty(value.Records)
	assertions.NotContains(task5SDKResultText(result), "654321")

	// A code cue in the conversation title alone also marks the message as
	// verification, for the embedded reader as well as the daemon.
	requirements.NoError(st.UpsertMessageBody(allowed, sql.NullString{String: "Order B-42", Valid: true}, sql.NullString{String: body, Valid: true}))
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE conversations SET title = ? WHERE id = (SELECT conversation_id FROM messages WHERE id = ?)`), "Your sign-in verification code is 654321", allowed)
	requirements.NoError(err)
	embeddedResult, structured, err := embedded.Call(t.Context(), []int64{source.ID}, &sdkmcp.CallToolRequest{Params: &sdkmcp.CallToolParamsRaw{Name: ToolGetMessageRecords}}, map[string]any{"message_id": float64(allowed)})
	requirements.NoError(err)
	embeddedResult.StructuredContent = structured
	for _, titled := range []*sdkmcp.CallToolResult{embeddedResult, func() *sdkmcp.CallToolResult {
		daemonResult, callErr := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: ToolGetMessageRecords, Arguments: map[string]any{"message_id": allowed}})
		requirements.NoError(callErr)
		return daemonResult
	}()} {
		requirements.False(titled.IsError, task5SDKResultText(titled))
		titledValue := task5StructuredAs[messageRecordsResponse](t, titled)
		assertions.Equal("verification", titledValue.Kind)
		assertions.Empty(titledValue.Records)
	}
}
