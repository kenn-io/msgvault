package mcp_test

import (
	"encoding/json/v2"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	internalmcp "go.kenn.io/msgvault/internal/mcp"
	"go.kenn.io/msgvault/internal/mcp/messages"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestGetMessageReportsSenderOwnershipAfterAliasConfirmation(t *testing.T) {
	f := storetest.New(t)
	id := f.PersistEmail(storetest.EmailSpec{From: "desk@example.org", To: []string{storetest.OwnerAddress}, Subject: "Request", Body: "Please review"})

	reader := internalmcp.NewEmbeddedReader(f.Store, "")
	t.Cleanup(reader.Close)
	readOwnership := func(t *testing.T) any {
		t.Helper()
		result, structured, err := reader.Call(t.Context(), []int64{f.Source.ID}, &sdkmcp.CallToolRequest{Params: &sdkmcp.CallToolParamsRaw{Name: messages.ToolGetMessage}}, map[string]any{"id": float64(id)})
		require.NoError(t, err)
		require.False(t, result.IsError, result.Content)
		fields := embeddedPayload[map[string]any](t, structured)
		require.Contains(t, fields, "is_from_me")
		return fields["is_from_me"]
	}

	assert.Equal(t, false, readOwnership(t))

	require.NoError(t, f.Store.AddAccountIdentityAndRefreshMessageAttributionContext(t.Context(), f.Source.ID, "desk@example.org", "manual", ""))
	assert.Equal(t, true, readOwnership(t))
}

func TestEmbeddedMessageMarks(t *testing.T) {
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	source, first, err := testutil.CreateIndexedSourceMessage(ctx, st, "reader@example.test", "first", "meeting", "Friday?")
	require.NoError(t, err)
	_, second, err := testutil.CreateIndexedSourceMessage(ctx, st, "reader@example.test", "second", "meeting", "Monday?")
	require.NoError(t, err)
	_, no, err := testutil.CreateIndexedSourceMessage(ctx, st, "reader@example.test", "no", "meeting", "meeting no")
	require.NoError(t, err)
	_, yes, err := testutil.CreateIndexedSourceMessage(ctx, st, "reader@example.test", "yes", "meeting", "meeting yes")
	require.NoError(t, err)
	_, err = st.DB().ExecContext(ctx, st.Rebind("UPDATE sources SET source_type='beeper' WHERE id=?"), source.ID)
	require.NoError(t, err)
	require.NoError(t, st.SetConversationPolicyOverride(ctx, source.ID, "thread", conversationpolicy.Full))
	for _, id := range []int64{first, second} {
		_, err = st.DB().ExecContext(ctx, st.Rebind("UPDATE messages SET message_type='beeper' WHERE id=?"), id)
		require.NoError(t, err)
	}
	for id, parent := range map[int64]int64{no: first, yes: second} {
		_, err = st.DB().ExecContext(ctx, st.Rebind("UPDATE messages SET message_type='beeper',reply_to_message_id=?,is_edited=TRUE WHERE id=?"), parent, id)
		require.NoError(t, err)
	}
	actor, err := st.EnsureParticipantContext(ctx, "ann@example.test", "Ann", "example.test")
	require.NoError(t, err)
	require.NoError(t, st.ReplaceReactionsContext(ctx, yes, []store.ReactionRef{{ParticipantID: actor, Type: "emoji", Value: "👍"}}))
	require.NoError(t, st.UpsertAttachment(ctx, yes, "meeting.pdf", "application/pdf", "aa/meeting", "aa-meeting", 10))
	reader := internalmcp.NewEmbeddedReader(st, "")
	t.Cleanup(reader.Close)
	for tool, args := range map[string]map[string]any{
		messages.ToolGetMessage: {"id": float64(yes)}, internalmcp.ToolListThread: {"id": float64(yes)}, messages.ToolListMessages: {}, messages.ToolSearchMetadata: {"query": "meeting"}, messages.ToolSearchMessageBodies: {"query": "meeting"},
	} {
		t.Run(tool, func(t *testing.T) {
			result, structured, err := reader.Call(t.Context(), []int64{source.ID}, &sdkmcp.CallToolRequest{Params: &sdkmcp.CallToolParamsRaw{Name: tool}}, args)
			require.NoError(t, err)
			require.False(t, result.IsError, result.Content)
			if tool == messages.ToolGetMessage {
				msg := embeddedPayload[query.MessageSummary](t, structured)
				assert.Equal(t, &second, msg.ReplyToMessageID)
				assert.True(t, msg.IsEdited)
				require.Len(t, msg.Reactions, 1)
				assert.Equal(t, "👍", msg.Reactions[0].Value)
				return
			}
			page := embeddedPayload[struct {
				Data     []query.MessageSummary `json:"data"`
				Messages []query.MessageSummary `json:"messages"`
			}](t, structured)
			parents := map[int64]int64{}
			for _, row := range append(page.Data, page.Messages...) {
				if row.ReplyToMessageID != nil {
					parents[row.ID] = *row.ReplyToMessageID
				}
				if row.ID == yes {
					assert.True(t, row.IsEdited)
					assert.Equal(t, []string{"meeting.pdf"}, row.AttachmentNames)
					require.Len(t, row.Reactions, 1)
				}
			}
			assert.Equal(t, map[int64]int64{no: first, yes: second}, parents, "%v", structured)
		})
	}
}

func embeddedPayload[T any](t *testing.T, structured any) T {
	t.Helper()
	data, err := json.Marshal(structured)
	require.NoError(t, err)
	var value T
	require.NoError(t, json.Unmarshal(data, &value))
	return value
}
