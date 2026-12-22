package mcp

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/agentgrant"
	"go.kenn.io/msgvault/internal/query/querytest"
	"go.kenn.io/msgvault/internal/timeline"
)

type stubTimelineBackend struct {
	gotReq   timeline.Request
	result   *timeline.Timeline
	markdown string
	err      error
}

func (s *stubTimelineBackend) Timeline(_ context.Context, req timeline.Request) (*timeline.Timeline, string, error) {
	s.gotReq = req
	return s.result, s.markdown, s.err
}

func TestMCPTimelineTool(t *testing.T) {
	t.Parallel()

	t.Run("markdown default returns typed markdown response", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		backend := &stubTimelineBackend{markdown: "# Timeline 2026-10-22\n"}
		peer := newTask5RawStdioPeer(t, ServeOptions{
			Engine:   &querytest.MockEngine{},
			Timeline: backend,
		})
		require.Nil(peer.call(t, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"tl-test","version":"1"}}}`).Error)
		peer.writeLiteralLine(t, `{"jsonrpc":"2.0","method":"notifications/initialized","params":{}}`)

		listed := peer.call(t, `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`)
		require.Nil(listed.Error)
		assert.Contains(task3ToolNames(t, listed), ToolTimeline)
		assert.Contains(task3ToolNames(t, listed), ToolGetReplyContext)

		resp := peer.call(t, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"timeline","arguments":{"around":"msg:42","before":0,"after":3}}}`)
		require.Nil(resp.Error)
		assert.Nil(resp.Result["isError"])
		structured, ok := resp.Result["structuredContent"].(map[string]any)
		require.True(ok)
		assert.Equal("markdown", structured["format"])
		assert.Equal("# Timeline 2026-10-22\n", structured["markdown"])
		assert.Equal("msg:42", backend.gotReq.Around)
		assert.True(backend.gotReq.BeforeSet)
		assert.Zero(backend.gotReq.Before)
		assert.True(backend.gotReq.AfterSet)
		assert.Equal(3, backend.gotReq.After)
	})

	t.Run("json format returns timeline object", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		backend := &stubTimelineBackend{
			result: &timeline.Timeline{Mode: timeline.ModeDay},
		}
		peer := newTask5RawStdioPeer(t, ServeOptions{
			Engine:   &querytest.MockEngine{},
			Timeline: backend,
		})
		require.Nil(peer.call(t, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"tl-test","version":"1"}}}`).Error)
		peer.writeLiteralLine(t, `{"jsonrpc":"2.0","method":"notifications/initialized","params":{}}`)

		resp := peer.call(t, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"timeline","arguments":{"date":"2026-10-22","format":"json"}}}`)
		require.Nil(resp.Error)
		structured, ok := resp.Result["structuredContent"].(map[string]any)
		require.True(ok)
		assert.Equal("json", structured["format"])
		tl, ok := structured["timeline"].(map[string]any)
		require.True(ok)
		assert.Equal("day", tl["mode"])
	})

	t.Run("ambiguous reference returns structured tool error", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		backend := &stubTimelineBackend{
			err: &timeline.ErrAmbiguousReference{
				Candidates: []timeline.Candidate{{PersonID: 7, DisplayName: "Alice North"}},
			},
		}
		peer := newTask5RawStdioPeer(t, ServeOptions{
			Engine:   &querytest.MockEngine{},
			Timeline: backend,
		})
		require.Nil(peer.call(t, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"tl-test","version":"1"}}}`).Error)
		peer.writeLiteralLine(t, `{"jsonrpc":"2.0","method":"notifications/initialized","params":{}}`)

		resp := peer.call(t, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"timeline","arguments":{"with":"Alice"}}}`)
		require.Nil(resp.Error)
		assert.Equal(true, resp.Result["isError"])
		content, ok := resp.Result["content"].([]any)
		require.True(ok)
		require.Len(content, 1)
		first, ok := content[0].(map[string]any)
		require.True(ok)
		assert.Contains(first["text"], `"ambiguous_reference"`)
		assert.Contains(first["text"], `"Alice North"`)
	})

	t.Run("delegated visibility requires message.read", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		allowed := newTask5RawStdioPeer(t, ServeOptions{
			Engine:           &querytest.MockEngine{},
			Timeline:         &stubTimelineBackend{},
			DelegatedOnly:    true,
			GrantPermissions: []string{string(agentgrant.PermissionMessageRead)},
		})
		require.Nil(allowed.call(t, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"tl-test","version":"1"}}}`).Error)
		allowed.writeLiteralLine(t, `{"jsonrpc":"2.0","method":"notifications/initialized","params":{}}`)
		names := task3ToolNames(t, allowed.call(t, `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`))
		assert.Contains(names, ToolTimeline)
		assert.NotContains(names, ToolGetReplyContext)

		denied := newTask5RawStdioPeer(t, ServeOptions{
			Engine:           &querytest.MockEngine{},
			Timeline:         &stubTimelineBackend{},
			DelegatedOnly:    true,
			GrantPermissions: []string{string(agentgrant.PermissionCalendarEventRead)},
		})
		require.Nil(denied.call(t, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"tl-test","version":"1"}}}`).Error)
		denied.writeLiteralLine(t, `{"jsonrpc":"2.0","method":"notifications/initialized","params":{}}`)
		assert.NotContains(task3ToolNames(t, denied.call(t, `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`)), ToolTimeline)
	})
}
