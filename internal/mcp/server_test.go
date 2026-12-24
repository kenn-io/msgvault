package mcp

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/deletion"
	"go.kenn.io/msgvault/internal/export"
	"go.kenn.io/msgvault/internal/mcp/contract"
	"go.kenn.io/msgvault/internal/mcp/download"
	"go.kenn.io/msgvault/internal/mcp/mcptest"
	"go.kenn.io/msgvault/internal/mcp/messages"
	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/msgsegment"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/querytest"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/senderauth"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

type attachmentReaderFunc func(context.Context, string) ([]byte, error)

func (f attachmentReaderFunc) ReadAttachment(ctx context.Context, contentHash string) ([]byte, error) {
	return f(ctx, contentHash)
}

type attachmentMeta struct {
	Filename string `json:"filename"`
	MimeType string `json:"mime_type"`
	Size     int64  `json:"size"`
}

type getMessageResp struct {
	ID             int64           `json:"id"`
	Subject        string          `json:"subject"`
	From           []query.Address `json:"from"`
	BodyText       string          `json:"body_text"`
	BodyHTML       string          `json:"body_html"`
	BodyFormat     string          `json:"body_format"`
	BodyLength     int             `json:"body_length"`
	BodyReturned   int             `json:"body_returned"`
	Offset         int             `json:"offset"`
	HasMore        bool            `json:"has_more"`
	ConversationID int64           `json:"conversation_id"`
}

// newTestHandlers creates a handlers instance with the given mock engine.
func newTestHandlers(eng query.Engine) *handlers {
	return &handlers{
		Handlers:  messages.Handlers{Engine: eng},
		downloads: &download.Cache{},
	}
}

func TestToolErrorHasNoStructuredOutput(t *testing.T) {
	checks := assert.New(t)
	must := require.New(t)
	localResult := contract.ErrorResult("test failure")
	wireResult, output, err := officialToolHandler(func(context.Context, contract.Request) (*contract.Result, error) {
		return localResult, nil
	})(t.Context(), &sdkmcp.CallToolRequest{}, map[string]any{})
	must.NoError(err)
	checks.Nil(output)
	wireJSON, err := json.Marshal(wireResult)
	must.NoError(err)

	var wire map[string]any
	must.NoError(json.Unmarshal(wireJSON, &wire))
	checks.NotContains(wire, "structuredContent")
}

func TestOfficialToolHandlerSanitizesInternalErrors(t *testing.T) {
	checks := assert.New(t)
	wireResult, output, err := officialToolHandler(func(context.Context, contract.Request) (*contract.Result, error) {
		return nil, &contract.InternalError{Operation: "load private archive", Cause: errors.New("secret filesystem path")}
	})(t.Context(), &sdkmcp.CallToolRequest{}, map[string]any{})

	checks.Nil(wireResult)
	checks.Nil(output)
	var protocolErr *jsonrpc.Error
	require.ErrorAs(t, err, &protocolErr)
	checks.Equal(int64(jsonrpc.CodeInternalError), protocolErr.Code)
	checks.Equal("internal server error", protocolErr.Message)
	checks.NotContains(err.Error(), "secret filesystem path")
}

func TestErrorIsolationMiddlewarePreservesWrappedJSONRPCErrors(t *testing.T) {
	checks := assert.New(t)
	must := require.New(t)
	protocolErr := &jsonrpc.Error{
		Code:    jsonrpc.CodeInvalidParams,
		Message: "expected invalid parameters",
		Data:    json.RawMessage(`{"field":"query"}`),
	}
	wrappedErr := fmt.Errorf("handling tool call: %w", protocolErr)
	handler := errorIsolationMiddleware(func(
		context.Context,
		string,
		sdkmcp.Request,
	) (sdkmcp.Result, error) {
		return nil, wrappedErr
	})

	result, err := handler(t.Context(), "tools/call", nil)

	checks.Nil(result)
	must.Same(wrappedErr, err)
	var gotProtocolErr *jsonrpc.Error
	must.ErrorAs(err, &gotProtocolErr)
	checks.Same(protocolErr, gotProtocolErr)
}

func TestGetMessage(t *testing.T) {
	t.Run("segment windows and limits", func(t *testing.T) {
		for _, tc := range []struct {
			name, body, messageType, html string
			args                          map[string]any
			want                          []msgsegment.Segment
			truncated                     bool
		}{
			{"first page", "New\n> Old\n", "email", "", map[string]any{"max_chars": float64(6)}, []msgsegment.Segment{{Kind: msgsegment.Authored, Start: 0, End: 4}, {Kind: msgsegment.Quoted, Start: 4, End: 10, Depth: 1}}, false},
			{"second page", "New\n> Old\n", "email", "", map[string]any{"offset": float64(6)}, []msgsegment.Segment{{Kind: msgsegment.Quoted, Start: 4, End: 10, Depth: 1}}, false},
			{"chat", "> my markdown\n", "beeper", "", nil, []msgsegment.Segment{{Kind: msgsegment.Authored, Start: 0, End: 14}}, false},
			{"HTML only", "", "email", "<p>Hello</p>", nil, []msgsegment.Segment{{Kind: msgsegment.Authored, Start: 0, End: 5}}, false},
			{"HTML only chat", "", "beeper", "<blockquote>Hi</blockquote>", nil, []msgsegment.Segment{{Kind: msgsegment.Authored, Start: 0, End: len(mime.HTMLBodyText("<blockquote>Hi</blockquote>"))}}, false},
			{"explicit HTML", "Hello", "email", "<p>Hello</p>", map[string]any{"body_format": "html"}, nil, false},
			{"empty text", "", "beeper", "", nil, nil, false},
			{"past end", "New\n> Old\n", "email", "", map[string]any{"offset": float64(10)}, nil, false},
			{"scan limit", strings.Repeat("a", msgsegment.MaxBodyBytes+1), "email", "", nil, []msgsegment.Segment{{Kind: msgsegment.Authored, Start: 0, End: msgsegment.MaxBodyBytes + 1}}, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				message := mcptest.NewMessageDetail(42).WithBodyText(tc.body).WithBodyHTML(tc.html).BuildPtr()
				message.MessageType = tc.messageType
				h := newTestHandlers(&querytest.MockEngine{Messages: map[int64]*query.MessageDetail{42: message}})
				args := map[string]any{"id": float64(42), "include_segments": true}
				maps.Copy(args, tc.args)
				got := mcptest.RunTool[messages.GetMessageResponse](t, messages.ToolGetMessage, h.GetMessage, args)
				assert.Equal(t, tc.want, got.Segments)
				assert.Equal(t, tc.truncated, got.SegmentsTruncated)
				if got.BodyFormat == messages.BodyFormatHTML {
					assert.Equal(t, "unsupported_format", got.SegmentsUnavailable)
					assert.Empty(t, got.SegmentsVersion)
				} else {
					assert.Equal(t, msgsegment.Version, got.SegmentsVersion)
					assert.Empty(t, got.SegmentsUnavailable)
				}
			})
		}
	})

	t.Run("HTML-only Outlook reply", func(t *testing.T) {
		html := `<div>Sounds good.</div><hr><div id="divRplyFwdMsg"><b>From:</b> Alice &lt;alice@example.com&gt;<br><b>Sent:</b> Monday, January 5, 2026 9:00 AM<br><b>To:</b> Bob &lt;bob@example.com&gt;<br><b>Subject:</b> Lunch</div><div>Lunch at noon?</div>`
		// Ingest stores the parser's text conversion beside the HTML.
		parsed, err := mime.Parse([]byte("From: bob@example.com\r\nTo: alice@example.com\r\nSubject: Re: Lunch\r\nMIME-Version: 1.0\r\nContent-Type: text/html; charset=utf-8\r\n\r\n" + html))
		require.NoError(t, err)
		text := parsed.GetBodyText()
		historyStart := strings.Index(text, "From:")
		require.Positive(t, historyStart, text)
		want := []msgsegment.Segment{
			{Kind: msgsegment.Authored, Start: 0, End: historyStart},
			{Kind: msgsegment.Quoted, Start: historyStart, End: len(text), Depth: 1},
		}

		t.Run("stored text", func(t *testing.T) {
			assert := assert.New(t)
			h := newTestHandlers(&querytest.MockEngine{Messages: map[int64]*query.MessageDetail{
				42: mcptest.NewMessageDetail(42).WithBodyText(text).WithBodyHTML(parsed.BodyHTML).BuildPtr(),
			}})
			got := mcptest.RunTool[messages.GetMessageResponse](t, messages.ToolGetMessage, h.GetMessage, map[string]any{"id": float64(42), "include_segments": true, "full_body": true})
			assert.Equal(messages.BodyFormatText, got.BodyFormat)
			assert.Equal(msgsegment.Version, got.SegmentsVersion)
			assert.Equal(want, got.Segments)
		})

		t.Run("no stored text", func(t *testing.T) {
			assert := assert.New(t)
			h := newTestHandlers(&querytest.MockEngine{Messages: map[int64]*query.MessageDetail{
				42: mcptest.NewMessageDetail(42).WithBodyText("").WithBodyHTML(parsed.BodyHTML).BuildPtr(),
			}})
			got := mcptest.RunTool[messages.GetMessageResponse](t, messages.ToolGetMessage, h.GetMessage, map[string]any{"id": float64(42), "include_segments": true, "full_body": true})
			assert.Equal(messages.BodyFormatHTMLText, got.BodyFormat)
			assert.Equal(text, got.BodyText)
			assert.Empty(got.BodyHTML)
			assert.Equal(len(text), got.BodyLength)
			assert.Equal(want, got.Segments)

			page := mcptest.RunTool[messages.GetMessageResponse](t, messages.ToolGetMessage, h.GetMessage, map[string]any{"id": float64(42), "include_segments": true, "offset": float64(historyStart), "max_chars": float64(5)})
			assert.Equal("From:", page.BodyText)
			assert.Equal(want[1:], page.Segments)

			raw := mcptest.RunTool[messages.GetMessageResponse](t, messages.ToolGetMessage, h.GetMessage, map[string]any{"id": float64(42), "full_body": true})
			assert.Equal(messages.BodyFormatHTML, raw.BodyFormat)
			assert.Equal(parsed.BodyHTML, raw.BodyHTML)
			assert.Empty(raw.Segments)
		})
	})

	t.Run("alternating body", func(t *testing.T) {
		assert := assert.New(t)
		body := strings.Repeat("a\n> b\n", 70000)
		h := newTestHandlers(&querytest.MockEngine{Messages: map[int64]*query.MessageDetail{
			42: mcptest.NewMessageDetail(42).WithBodyText(body).BuildPtr(),
		}})
		page := mcptest.RunTool[messages.GetMessageResponse](t, messages.ToolGetMessage, h.GetMessage, map[string]any{"id": float64(42), "include_segments": true, "max_chars": float64(4)})
		assert.Equal([]msgsegment.Segment{{Kind: msgsegment.Authored, Start: 0, End: 2}, {Kind: msgsegment.Quoted, Start: 2, End: 6, Depth: 1}}, page.Segments)
		assert.False(page.SegmentsTruncated)
		late := mcptest.RunTool[messages.GetMessageResponse](t, messages.ToolGetMessage, h.GetMessage, map[string]any{"id": float64(42), "include_segments": true, "offset": float64(419996), "max_chars": float64(4)})
		assert.Equal([]msgsegment.Segment{{Kind: msgsegment.Quoted, Start: 419996, End: 420000, Depth: 1}}, late.Segments)
		assert.False(late.SegmentsTruncated)
	})

	t.Run("segment flag off", func(t *testing.T) {
		h := newTestHandlers(&querytest.MockEngine{Messages: map[int64]*query.MessageDetail{
			42: mcptest.NewMessageDetail(42).WithBodyText("New\n> Old\n").BuildPtr(),
		}})
		for _, args := range []map[string]any{{"id": float64(42)}, {"id": float64(42), "include_segments": false}} {
			got := mcptest.RunTool[map[string]any](t, messages.ToolGetMessage, h.GetMessage, args)
			for _, key := range []string{"segments", "segments_version", "segments_truncated", "segments_unavailable"} {
				assert.NotContains(t, got, key)
			}
		}
	})

	t.Run("segments through SDK", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		eng := &querytest.MockEngine{Messages: map[int64]*query.MessageDetail{
			42: mcptest.NewMessageDetail(42).WithBodyText("New\n> Old\n").BuildPtr(),
			43: mcptest.NewMessageDetail(43).WithBodyText("New\n> Old\n>> Older\n-- \nSender\nBegin forwarded message:\nOld").BuildPtr(),
		}}
		ctx := t.Context()
		session := task5ConnectClient(t, ServeOptions{Engine: eng}, false)
		result, err := session.CallTool(ctx, &sdkmcp.CallToolParams{Name: messages.ToolGetMessage, Arguments: map[string]any{"id": 42, "include_segments": true}})
		require.NoError(err)
		require.False(result.IsError)
		got := task5StructuredAs[map[string]any](t, result)
		assert.Equal(msgsegment.Version, got["segments_version"])
		assert.Equal([]any{
			map[string]any{"kind": "authored", "start": float64(0), "end": float64(4)},
			map[string]any{"kind": "quoted", "start": float64(4), "end": float64(10), "depth": float64(1)},
		}, got["segments"])
		result, err = session.CallTool(ctx, &sdkmcp.CallToolParams{Name: messages.ToolGetMessage, Arguments: map[string]any{"id": 43, "include_segments": true}})
		require.NoError(err)
		require.False(result.IsError)
		got = task5StructuredAs[map[string]any](t, result)
		assert.Equal([]any{
			map[string]any{"kind": "authored", "start": float64(0), "end": float64(4)},
			map[string]any{"kind": "quoted", "start": float64(4), "end": float64(10), "depth": float64(1)},
			map[string]any{"kind": "quoted", "start": float64(10), "end": float64(19), "depth": float64(2)},
			map[string]any{"kind": "signature", "start": float64(19), "end": float64(30)},
			map[string]any{"kind": "forwarded", "start": float64(30), "end": float64(58)},
		}, got["segments"])
	})

	eng := &querytest.MockEngine{
		Messages: map[int64]*query.MessageDetail{
			42: mcptest.NewMessageDetail(42).WithSubject("Test Message").WithBodyText("Hello world").WithSourceConversationID("thread-xyz").BuildPtr(),
		},
	}
	h := newTestHandlers(eng)

	t.Run("found", func(t *testing.T) {
		assert := assert.New(t)
		msg := mcptest.RunTool[getMessageResp](t, "get_message", h.GetMessage, map[string]any{"id": float64(42)})
		assert.Equal("Test Message", msg.Subject, "subject")
		assert.Equal("Hello world", msg.BodyText, "body_text")
		assert.Empty(msg.BodyHTML, "body_html stripped")
		assert.Equal("text", msg.BodyFormat, "body_format")
		assert.Equal(11, msg.BodyLength, "body_length")
		assert.Equal(11, msg.BodyReturned, "body_returned")
		assert.False(msg.HasMore, "has_more")
	})

	t.Run("sender authentication", func(t *testing.T) {
		verdict := &senderauth.Verdict{Verified: true, Domain: "example.test", AuthservID: "mx.google.com", DMARC: "pass"}
		handlers := newTestHandlers(&querytest.MockEngine{Messages: map[int64]*query.MessageDetail{42: {ID: 42, BodyText: "Archived body", SenderAuth: verdict}}})
		got := mcptest.RunTool[messages.GetMessageResponse](t, "get_message", handlers.GetMessage, map[string]any{"id": float64(42)})
		assert.Equal(t, verdict, got.SenderAuth)
	})

	t.Run("stored HTML hidden text", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			html   string
			hidden bool
		}{
			{"hidden", `<p>Visible</p><div style="display:none">Hidden text</div>`, true},
			{"visible", `<p>Visible</p>`, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := storetest.New(t)
				messageID := f.CreateMessage("stored-html")
				require.NoError(t, f.Store.UpsertMessageBody(messageID,
					sql.NullString{String: "Previously archived text", Valid: true},
					sql.NullString{String: tc.html, Valid: true}))
				_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE messages SET hidden_text_present = ? WHERE id = ?`), tc.hidden, messageID)
				require.NoError(t, err)
				handlers := newTestHandlers(query.NewEngine(f.Store.DB(), f.Store.IsPostgreSQL()))
				msg := mcptest.RunTool[map[string]any](t, "get_message", handlers.GetMessage, map[string]any{"id": float64(messageID)})
				assert.Equal(t, tc.hidden, msg["hidden_text_present"])
				assert.Equal(t, "Previously archived text", msg["body_text"])
			})
		}
	})

	t.Run("sender-id-only message", func(t *testing.T) {
		f := storetest.New(t)
		senderID := f.EnsureParticipant("sender@example.com", "Test Sender", "example.com")
		messageID := f.NewMessage().
			WithSourceMessageID("beeper-sender-only").
			WithSubject("Synthetic Beeper message").
			Create(t, f.Store)
		_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(
			`UPDATE messages SET message_type = 'beeper', sender_id = ? WHERE id = ?`,
		), senderID, messageID)
		require.NoError(t, err, "set direct sender")

		realHandlers := newTestHandlers(query.NewEngine(f.Store.DB(), f.Store.IsPostgreSQL()))
		msg := mcptest.RunTool[getMessageResp](t, "get_message", realHandlers.GetMessage, map[string]any{"id": float64(messageID)})
		assert.Equal(t, []query.Address{{Email: "sender@example.com", Name: "Test Sender"}}, msg.From)
	})

	t.Run("html-only body returns html slice", func(t *testing.T) {
		assert := assert.New(t)
		htmlBody := "<p>Hello <strong>world</strong></p>"
		eng2 := &querytest.MockEngine{
			Messages: map[int64]*query.MessageDetail{
				57: mcptest.NewMessageDetail(57).WithBodyText("").WithBodyHTML(htmlBody).BuildPtr(),
			},
		}
		h2 := newTestHandlers(eng2)
		msg := mcptest.RunTool[getMessageResp](t, "get_message", h2.GetMessage, map[string]any{"id": float64(57)})
		assert.Empty(msg.BodyText, "body_text")
		assert.Equal(htmlBody, msg.BodyHTML, "body_html")
		assert.Equal("html", msg.BodyFormat, "body_format")
		assert.Equal(len(htmlBody), msg.BodyLength, "body_length")
		assert.Equal(len(htmlBody), msg.BodyReturned, "body_returned")
		assert.False(msg.HasMore, "has_more")
	})

	t.Run("html format selects html from mixed body", func(t *testing.T) {
		assert := assert.New(t)
		htmlBody := "<p>Hello <strong>HTML</strong></p>"
		eng2 := &querytest.MockEngine{
			Messages: map[int64]*query.MessageDetail{
				58: mcptest.NewMessageDetail(58).
					WithBodyText("Hello text").
					WithBodyHTML(htmlBody).
					BuildPtr(),
			},
		}
		h2 := newTestHandlers(eng2)
		msg := mcptest.RunTool[getMessageResp](t, "get_message", h2.GetMessage, map[string]any{
			"id":          float64(58),
			"body_format": "html",
		})
		assert.Empty(msg.BodyText, "body_text")
		assert.Equal(htmlBody, msg.BodyHTML, "body_html")
		assert.Equal("html", msg.BodyFormat, "body_format")
		assert.Equal(len(htmlBody), msg.BodyLength, "body_length")
		assert.Equal(len(htmlBody), msg.BodyReturned, "body_returned")
		assert.False(msg.HasMore, "has_more")
	})

	t.Run("truncates long body", func(t *testing.T) {
		assert := assert.New(t)
		longBody := strings.Repeat("x", 5000)
		eng2 := &querytest.MockEngine{
			Messages: map[int64]*query.MessageDetail{
				50: mcptest.NewMessageDetail(50).WithBodyText(longBody).BuildPtr(),
			},
		}
		h2 := newTestHandlers(eng2)
		msg := mcptest.RunTool[getMessageResp](t, "get_message", h2.GetMessage, map[string]any{"id": float64(50)})
		assert.Equal(5000, msg.BodyLength, "body_length")
		assert.Equal(2000, msg.BodyReturned, "body_returned")
		assert.Len(msg.BodyText, 2000, "truncated body_text")
		assert.True(msg.HasMore, "has_more")
	})

	t.Run("full_body returns complete selected body", func(t *testing.T) {
		assert := assert.New(t)
		longBody := strings.Repeat("x", 5000)
		eng2 := &querytest.MockEngine{
			Messages: map[int64]*query.MessageDetail{
				59: mcptest.NewMessageDetail(59).WithBodyText(longBody).BuildPtr(),
			},
		}
		h2 := newTestHandlers(eng2)
		msg := mcptest.RunTool[getMessageResp](t, "get_message", h2.GetMessage, map[string]any{
			"id":        float64(59),
			"full_body": true,
			"max_chars": float64(10),
			"offset":    float64(2000),
			"center_at": float64(3000),
		})
		assert.Equal(longBody, msg.BodyText, "body_text")
		assert.Equal("text", msg.BodyFormat, "body_format")
		assert.Equal(5000, msg.BodyLength, "body_length")
		assert.Equal(5000, msg.BodyReturned, "body_returned")
		assert.Equal(0, msg.Offset, "offset")
		assert.False(msg.HasMore, "has_more")
	})

	t.Run("offset pagination", func(t *testing.T) {
		assert := assert.New(t)
		body := strings.Repeat("a", 3000)
		eng2 := &querytest.MockEngine{
			Messages: map[int64]*query.MessageDetail{
				51: mcptest.NewMessageDetail(51).WithBodyText(body).BuildPtr(),
			},
		}
		h2 := newTestHandlers(eng2)
		msg := mcptest.RunTool[getMessageResp](t, "get_message", h2.GetMessage, map[string]any{
			"id":     float64(51),
			"offset": float64(2000),
		})
		assert.Equal(2000, msg.Offset, "offset")
		assert.Equal(1000, msg.BodyReturned, "body_returned")
		assert.Len(msg.BodyText, 1000, "second page length")
		assert.False(msg.HasMore, "has_more")
	})

	t.Run("center_at mid-body", func(t *testing.T) {
		assert := assert.New(t)
		body := strings.Repeat("a", 1000) + "KEYWORD" + strings.Repeat("z", 1000)
		matchOffset := 1000
		eng2 := &querytest.MockEngine{
			Messages: map[int64]*query.MessageDetail{
				52: mcptest.NewMessageDetail(52).WithBodyText(body).BuildPtr(),
			},
		}
		h2 := newTestHandlers(eng2)
		msg := mcptest.RunTool[getMessageResp](t, "get_message", h2.GetMessage, map[string]any{
			"id":        float64(52),
			"center_at": float64(matchOffset),
			"max_chars": float64(200),
		})
		// The window should be centered on the match: KEYWORD must appear inside it.
		assert.Contains(msg.BodyText, "KEYWORD")
		assert.LessOrEqual(msg.Offset, matchOffset, "window starts before match")
		assert.LessOrEqual(len(msg.BodyText), 200, "respects max_chars")
	})

	t.Run("center_at near start", func(t *testing.T) {
		body := "KEYWORD" + strings.Repeat("z", 1000)
		eng2 := &querytest.MockEngine{
			Messages: map[int64]*query.MessageDetail{
				53: mcptest.NewMessageDetail(53).WithBodyText(body).BuildPtr(),
			},
		}
		h2 := newTestHandlers(eng2)
		msg := mcptest.RunTool[getMessageResp](t, "get_message", h2.GetMessage, map[string]any{
			"id":        float64(53),
			"center_at": float64(0),
			"max_chars": float64(200),
		})
		assert.Contains(t, msg.BodyText, "KEYWORD")
		assert.Equal(t, 0, msg.Offset, "starts at body start")
	})

	t.Run("max_chars above cap clamps to 4000", func(t *testing.T) {
		assert := assert.New(t)
		longBody := strings.Repeat("x", 5000)
		eng2 := &querytest.MockEngine{
			Messages: map[int64]*query.MessageDetail{
				54: mcptest.NewMessageDetail(54).WithBodyText(longBody).BuildPtr(),
			},
		}
		h2 := newTestHandlers(eng2)
		msg := mcptest.RunTool[getMessageResp](t, "get_message", h2.GetMessage, map[string]any{
			"id":        float64(54),
			"max_chars": float64(5000),
		})
		assert.Equal(4000, msg.BodyReturned, "body_returned")
		assert.Len(msg.BodyText, 4000, "clamped body_text")
		assert.True(msg.HasMore, "has_more")
	})

	t.Run("max_chars zero uses default", func(t *testing.T) {
		assert := assert.New(t)
		longBody := strings.Repeat("x", 5000)
		eng2 := &querytest.MockEngine{
			Messages: map[int64]*query.MessageDetail{
				55: mcptest.NewMessageDetail(55).WithBodyText(longBody).BuildPtr(),
			},
		}
		h2 := newTestHandlers(eng2)
		msg := mcptest.RunTool[getMessageResp](t, "get_message", h2.GetMessage, map[string]any{
			"id":        float64(55),
			"max_chars": float64(0),
		})
		assert.Equal(2000, msg.BodyReturned, "body_returned")
		assert.Len(msg.BodyText, 2000, "default body_text")
		assert.True(msg.HasMore, "has_more")
	})

	t.Run("nil message without error", func(t *testing.T) {
		h2 := newTestHandlers(&querytest.MockEngine{})
		r := mcptest.RunToolExpectError(t, "get_message", h2.GetMessage, map[string]any{"id": float64(42)})
		assert.Equal(t, "message not found", mcptest.ResultText(t, r))
	})

	t.Run("utf8 sequential paging", func(t *testing.T) {
		assert := assert.New(t)
		body := strings.Repeat("a", 10) + "😀" + strings.Repeat("b", 10)
		eng2 := &querytest.MockEngine{
			Messages: map[int64]*query.MessageDetail{
				56: mcptest.NewMessageDetail(56).WithBodyText(body).BuildPtr(),
			},
		}
		h2 := newTestHandlers(eng2)

		var parts []string
		offset := 0
		for {
			msg := mcptest.RunTool[getMessageResp](t, "get_message", h2.GetMessage, map[string]any{
				"id":        float64(56),
				"offset":    float64(offset),
				"max_chars": float64(5),
			})
			parts = append(parts, msg.BodyText)
			if !msg.HasMore {
				break
			}
			offset += msg.BodyReturned
		}
		assert.Equal(body, strings.Join(parts, ""), "rejoined pages")
	})

	errorCases := []struct {
		name string
		args map[string]any
	}{
		{"not found", map[string]any{"id": float64(999)}},
		{"missing id", map[string]any{}},
		{"non-integer id", map[string]any{"id": float64(1.9)}},
		{"negative id", map[string]any{"id": float64(-1)}},
		{"overflow id", map[string]any{"id": float64(1e19)}},
	}
	for _, tt := range errorCases {
		t.Run(tt.name, func(t *testing.T) {
			mcptest.RunToolExpectError(t, "get_message", h.GetMessage, tt.args)
		})
	}
}

func toolInputSchema(t *testing.T, tool *sdkmcp.Tool) *jsonschema.Schema {
	t.Helper()
	schema, ok := tool.InputSchema.(*jsonschema.Schema)
	require.True(t, ok, "input schema type: %T", tool.InputSchema)
	return schema
}

// createAttachmentFixture creates a content-addressed file under dir using the given hash.
func createAttachmentFixture(t *testing.T, dir string, hash string, content []byte) {
	t.Helper()
	hashDir := filepath.Join(dir, hash[:2])
	require.NoError(t, os.MkdirAll(hashDir, 0o755), "MkdirAll")
	require.NoError(t, os.WriteFile(filepath.Join(hashDir, hash), content, 0o644), "WriteFile")
}

func TestGetAttachment(t *testing.T) {
	tmpDir := t.TempDir()
	hash := "abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890"
	content := []byte("hello world PDF content")
	createAttachmentFixture(t, tmpDir, hash, content)

	eng := &querytest.MockEngine{
		Attachments: map[int64]*query.AttachmentInfo{
			10: {ID: 10, Filename: "report.pdf", MimeType: "application/pdf", Size: int64(len(content)), ContentHash: hash},
			11: {ID: 11, Filename: "no-hash.pdf", MimeType: "application/pdf", Size: 100, ContentHash: ""},
		},
	}
	h := &handlers{
		Handlers:       messages.Handlers{Engine: eng},
		attachmentsDir: tmpDir,
	}

	t.Run("valid", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		r := mcptest.CallToolDirect(t, "get_attachment", h.getAttachment, map[string]any{"attachment_id": float64(10)})
		require.False(r.IsError, "unexpected error: %s", mcptest.ResultText(t, r))

		var meta attachmentMeta
		require.NoError(json.Unmarshal([]byte(mcptest.ResultText(t, r)), &meta), "unmarshal metadata")
		assert.Equal("report.pdf", meta.Filename, "filename")
		assert.Equal("application/pdf", meta.MimeType, "mime_type")
		assert.Equal(int64(len(content)), meta.Size, "size")

		resource := r.EmbeddedResource
		require.NotNil(resource, "embedded resource")
		assert.Equal("application/pdf", resource.MIMEType, "blob MIME type")
		decoded, err := base64.StdEncoding.DecodeString(resource.Blob)
		require.NoError(err, "base64 decode")
		assert.Equal(string(content), string(decoded), "content")
	})

	t.Run("empty mime type defaults to octet-stream", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		noMimeHash := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		noMimeContent := []byte("binary data")
		createAttachmentFixture(t, tmpDir, noMimeHash, noMimeContent)

		h2 := &handlers{
			Handlers: messages.Handlers{
				Engine: &querytest.MockEngine{
					Attachments: map[int64]*query.AttachmentInfo{
						50: {ID: 50, Filename: "data.bin", MimeType: "", Size: int64(len(noMimeContent)), ContentHash: noMimeHash},
					},
				},
			},
			attachmentsDir: tmpDir,
		}
		r := mcptest.CallToolDirect(t, "get_attachment", h2.getAttachment, map[string]any{"attachment_id": float64(50)})
		require.False(r.IsError, "unexpected error: %s", mcptest.ResultText(t, r))

		var meta attachmentMeta
		require.NoError(json.Unmarshal([]byte(mcptest.ResultText(t, r)), &meta), "unmarshal metadata")
		assert.Equal("application/octet-stream", meta.MimeType, "default mime_type")

		require.NotNil(r.EmbeddedResource, "embedded resource")
		assert.Equal("application/octet-stream", r.EmbeddedResource.MIMEType, "default blob MIME type")
	})

	t.Run("attachment reader supplies bytes without local directory", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		var gotHash string
		h2 := &handlers{
			Handlers: messages.Handlers{
				Engine: &querytest.MockEngine{
					Attachments: map[int64]*query.AttachmentInfo{
						52: {ID: 52, Filename: "remote.pdf", MimeType: "application/pdf", Size: 12, ContentHash: hash},
					},
				},
			},
			attachmentReader: attachmentReaderFunc(func(_ context.Context, contentHash string) ([]byte, error) {
				gotHash = contentHash
				return []byte("remote bytes"), nil
			}),
		}
		r := mcptest.CallToolDirect(t, "get_attachment", h2.getAttachment, map[string]any{"attachment_id": float64(52)})
		require.False(r.IsError, "unexpected error: %s", mcptest.ResultText(t, r))

		assert.Equal(hash, gotHash, "content hash")
		require.NotNil(r.EmbeddedResource, "embedded resource")
		decoded, err := base64.StdEncoding.DecodeString(r.EmbeddedResource.Blob)
		require.NoError(err, "base64 decode")
		assert.Equal("remote bytes", string(decoded), "content")
	})

	t.Run("filename with spaces and unicode", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		unicodeHash := "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
		unicodeContent := []byte("unicode file")
		createAttachmentFixture(t, tmpDir, unicodeHash, unicodeContent)

		h2 := &handlers{
			Handlers: messages.Handlers{
				Engine: &querytest.MockEngine{
					Attachments: map[int64]*query.AttachmentInfo{
						51: {ID: 51, Filename: "report 2024✓.pdf", MimeType: "application/pdf", Size: int64(len(unicodeContent)), ContentHash: unicodeHash},
					},
				},
			},
			attachmentsDir: tmpDir,
		}
		r := mcptest.CallToolDirect(t, "get_attachment", h2.getAttachment, map[string]any{"attachment_id": float64(51)})
		require.False(r.IsError, "unexpected error: %s", mcptest.ResultText(t, r))

		// Metadata JSON must be valid and preserve the filename exactly.
		var meta attachmentMeta
		require.NoError(json.Unmarshal([]byte(mcptest.ResultText(t, r)), &meta), "metadata is not valid JSON")
		assert.Equal("report 2024✓.pdf", meta.Filename, "filename")

		// The resource URI is opaque and must not disclose the filename.
		require.NotNil(r.EmbeddedResource, "embedded resource")
		const wantURI = "msgvault://attachment/51"
		assert.Equal(wantURI, r.EmbeddedResource.URI, "URI")
		assert.NotContains(r.EmbeddedResource.URI, meta.Filename)
	})

	// Error cases using the shared engine/handler.
	sharedErrorCases := []struct {
		name string
		args map[string]any
	}{
		{"missing attachment_id", map[string]any{}},
		{"non-integer id", map[string]any{"attachment_id": float64(1.5)}},
		{"not found", map[string]any{"attachment_id": float64(999)}},
		{"missing hash", map[string]any{"attachment_id": float64(11)}},
	}
	for _, tt := range sharedErrorCases {
		t.Run(tt.name, func(t *testing.T) {
			mcptest.RunToolExpectError(t, "get_attachment", h.getAttachment, tt.args)
		})
	}

	// Error cases requiring custom engine/handler configuration.
	customErrorCases := []struct {
		name        string
		attachments map[int64]*query.AttachmentInfo
		attDir      string
		args        map[string]any
		errContains string // if non-empty, assert error text contains this
	}{
		{
			name:        "invalid content hash (path traversal)",
			attachments: map[int64]*query.AttachmentInfo{30: {ID: 30, Filename: "evil.pdf", MimeType: "application/pdf", Size: 100, ContentHash: "../../etc/passwd"}},
			attDir:      tmpDir,
			args:        map[string]any{"attachment_id": float64(30)},
			errContains: "invalid content hash",
		},
		{
			name:        "non-hex content hash",
			attachments: map[int64]*query.AttachmentInfo{31: {ID: 31, Filename: "bad.pdf", MimeType: "application/pdf", Size: 100, ContentHash: "zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz"}},
			attDir:      tmpDir,
			args:        map[string]any{"attachment_id": float64(31)},
		},
		{
			name:        "attachmentsDir not configured",
			attachments: map[int64]*query.AttachmentInfo{10: {ID: 10, Filename: "report.pdf", MimeType: "application/pdf", Size: 100, ContentHash: hash}},
			attDir:      "",
			args:        map[string]any{"attachment_id": float64(10)},
		},
		{
			name:        "file not on disk",
			attachments: map[int64]*query.AttachmentInfo{20: {ID: 20, Filename: "gone.pdf", MimeType: "application/pdf", Size: 100, ContentHash: "deadbeef1234567890abcdef1234567890abcdef1234567890abcdef12345678"}},
			attDir:      tmpDir,
			args:        map[string]any{"attachment_id": float64(20)},
		},
	}
	for _, tt := range customErrorCases {
		t.Run(tt.name, func(t *testing.T) {
			h2 := &handlers{
				Handlers:       messages.Handlers{Engine: &querytest.MockEngine{Attachments: tt.attachments}},
				attachmentsDir: tt.attDir,
			}
			r := mcptest.RunToolExpectError(t, "get_attachment", h2.getAttachment, tt.args)
			if tt.errContains != "" {
				assert.Contains(t, mcptest.ResultText(t, r), tt.errContains, "error message")
			}
		})
	}

	t.Run("oversized attachment", func(t *testing.T) {
		bigHash := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		createAttachmentFixture(t, tmpDir, bigHash, nil)
		bigPath := filepath.Join(tmpDir, bigHash[:2], bigHash)
		require.NoError(t, os.Truncate(bigPath, maxAttachmentSize+1), "Truncate")

		h2 := &handlers{
			Handlers: messages.Handlers{
				Engine: &querytest.MockEngine{
					Attachments: map[int64]*query.AttachmentInfo{
						40: {ID: 40, Filename: "huge.bin", MimeType: "application/octet-stream", Size: maxAttachmentSize + 1, ContentHash: bigHash},
					},
				},
			},
			attachmentsDir: tmpDir,
		}
		r := mcptest.RunToolExpectError(t, "get_attachment", h2.getAttachment, map[string]any{"attachment_id": float64(40)})
		assert.Contains(t, mcptest.ResultText(t, r), "too large", "error message")
	})
}

func TestExportAttachment(t *testing.T) {
	srcDir := t.TempDir()
	hash := "abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890"
	content := []byte("hello world PDF content")
	createAttachmentFixture(t, srcDir, hash, content)

	eng := &querytest.MockEngine{
		Attachments: map[int64]*query.AttachmentInfo{
			10: {ID: 10, Filename: "report.pdf", MimeType: "application/pdf", Size: int64(len(content)), ContentHash: hash},
		},
	}
	h := &handlers{
		Handlers:       messages.Handlers{Engine: eng},
		attachmentsDir: srcDir,
	}

	t.Run("export to custom destination", func(t *testing.T) {
		assert := assert.New(t)
		destDir := t.TempDir()
		resp := mcptest.RunTool[exportAttachmentResponse](t, "export_attachment", h.exportAttachment, map[string]any{
			"attachment_id": float64(10),
			"destination":   destDir,
		})
		assert.Equal("report.pdf", resp.Filename, "filename")
		assert.Equal(int64(len(content)), resp.Size, "size")
		wantPath := filepath.Join(destDir, "report.pdf")
		assert.Equal(wantPath, resp.Path, "path")
		got, err := os.ReadFile(wantPath)
		require.NoError(t, err, "ReadFile")
		assert.Equal(string(content), string(got), "content")
	})

	t.Run("reports a file it could not mark as downloaded", func(t *testing.T) {
		previous := markUntrusted
		markUntrusted = func(string) error { return errors.New("not supported here") }
		t.Cleanup(func() { markUntrusted = previous })
		resp := mcptest.RunTool[exportAttachmentResponse](t, "export_attachment", h.exportAttachment, map[string]any{
			"attachment_id": float64(10),
			"destination":   t.TempDir(),
		})
		assert.FileExists(t, resp.Path)
		assert.Contains(t, resp.Warning, "report.pdf")
		assert.Contains(t, resp.Warning, "not supported here")
	})

	t.Run("filename collision appends suffix", func(t *testing.T) {
		destDir := t.TempDir()
		// Create existing file to force collision.
		require.NoError(t, os.WriteFile(filepath.Join(destDir, "report.pdf"), []byte("old"), 0644), "WriteFile")
		resp := mcptest.RunTool[exportAttachmentResponse](t, "export_attachment", h.exportAttachment, map[string]any{
			"attachment_id": float64(10),
			"destination":   destDir,
		})
		assert.Equal(t, "report_1.pdf", resp.Filename, "filename")
		// Original file should be untouched.
		old, _ := os.ReadFile(filepath.Join(destDir, "report.pdf"))
		assert.Equal(t, "old", string(old), "original file should not be overwritten")
	})

	t.Run("directory collision appends suffix", func(t *testing.T) {
		destDir := t.TempDir()
		// Create a directory with the same name as the attachment.
		require.NoError(t, os.Mkdir(filepath.Join(destDir, "report.pdf"), 0755), "Mkdir")
		resp := mcptest.RunTool[exportAttachmentResponse](t, "export_attachment", h.exportAttachment, map[string]any{
			"attachment_id": float64(10),
			"destination":   destDir,
		})
		assert.Equal(t, "report_1.pdf", resp.Filename, "filename")
	})

	t.Run("default destination is ~/Downloads", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		downloads := filepath.Join(home, "Downloads")
		require.NoError(t, os.Mkdir(downloads, 0755), "Mkdir Downloads")

		resp := mcptest.RunTool[exportAttachmentResponse](t, "export_attachment", h.exportAttachment, map[string]any{
			"attachment_id": float64(10),
		})
		assert.True(t, strings.HasPrefix(resp.Path, downloads), "expected path under ~/Downloads, got %s", resp.Path)
	})

	t.Run("invalid destination", func(t *testing.T) {
		mcptest.RunToolExpectError(t, "export_attachment", h.exportAttachment, map[string]any{
			"attachment_id": float64(10),
			"destination":   "/nonexistent/path/that/does/not/exist",
		})
	})

	t.Run("missing attachment_id", func(t *testing.T) {
		mcptest.RunToolExpectError(t, "export_attachment", h.exportAttachment, map[string]any{})
	})

	t.Run("attachment not found", func(t *testing.T) {
		mcptest.RunToolExpectError(t, "export_attachment", h.exportAttachment, map[string]any{
			"attachment_id": float64(999),
		})
	})
}

func TestSanitizeFilename(t *testing.T) {
	tests := []struct {
		input, want string
	}{
		{"report.pdf", "report.pdf"},
		{"file:name.pdf", "file_name.pdf"},
		{"path/to/file.txt", "path_to_file.txt"},
		{"back\\slash.doc", "back_slash.doc"},
		{"tab\there.txt", "tab_here.txt"},
		{"new\nline.txt", "new_line.txt"},
		{"pipe|star*.txt", "pipe_star_.txt"},
		{"quotes\"angle<>.txt", "quotes_angle__.txt"},
		{"clean-file_v2.pdf", "clean-file_v2.pdf"},
		{"invoice\u202efdp.exe", "invoice_fdp.exe"},
		{"bell\x07.txt", "bell_.txt"},
		{"résumé 日本.pdf", "résumé 日本.pdf"},
		{"", ""},
	}
	for _, tc := range tests {
		t.Run(tc.input, func(t *testing.T) {
			got := export.SanitizeFilename(tc.input)
			assert.Equal(t, tc.want, got, "SanitizeFilename(%q)", tc.input)
		})
	}
}

func TestExportAttachment_EdgeFilenames(t *testing.T) {
	srcDir := t.TempDir()
	hash := "abcdef1234567890abcdef1234567890abcdef1234567890abcdef1234567890"
	content := []byte("data")
	createAttachmentFixture(t, srcDir, hash, content)

	tests := []struct {
		name         string
		filename     string
		wantFilename string // expected output filename
	}{
		{"empty filename falls back to hash", "", hash},
		{"dot filename falls back to hash", ".", hash},
		{"parent directory falls back to hash", "..", hash},
		{"leading dot becomes visible", ".npmrc", "_npmrc"},
		{"path traversal stripped by Base", "../evil.pdf", "evil.pdf"},
		{"special chars sanitized", "file:name|v2.pdf", "file_name_v2.pdf"},
		{"long name keeps its extension", strings.Repeat("a", 300) + ".pdf", strings.Repeat("a", 236) + ".pdf"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			destDir := t.TempDir()
			h := &handlers{
				Handlers: messages.Handlers{
					Engine: &querytest.MockEngine{
						Attachments: map[int64]*query.AttachmentInfo{
							1: {ID: 1, Filename: tc.filename, MimeType: "application/pdf", Size: int64(len(content)), ContentHash: hash},
						},
					},
				},
				attachmentsDir: srcDir,
			}
			resp := mcptest.RunTool[exportAttachmentResponse](t, "export_attachment", h.exportAttachment, map[string]any{
				"attachment_id": float64(1),
				"destination":   destDir,
			})
			assert.Equal(t, tc.wantFilename, resp.Filename, "filename")
		})
	}
}

func TestGetAttachment_RejectsOversizedBeforeFileIO(t *testing.T) {
	// The att.Size metadata from the database tells us this attachment is too
	// large BEFORE we try to open the file. The handler should reject with a
	// "too large" error immediately, without attempting any file I/O.
	//
	// Without the pre-flight check, the handler would try to open the file
	// and produce a misleading "not available" error instead.

	oversizeAtt := &query.AttachmentInfo{
		ID:          99,
		Filename:    "huge.bin",
		MimeType:    "application/octet-stream",
		Size:        maxAttachmentSize + 1,
		ContentHash: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd",
	}

	h := &handlers{
		Handlers: messages.Handlers{
			Engine: &querytest.MockEngine{
				Attachments: map[int64]*query.AttachmentInfo{99: oversizeAtt},
			},
		},
		attachmentsDir: t.TempDir(), // empty dir — file does NOT exist on disk
	}

	// getAttachment should reject based on metadata size, not file I/O error
	r := mcptest.RunToolExpectError(t, "get_attachment", h.getAttachment, map[string]any{
		"attachment_id": float64(99),
	})
	txt := mcptest.ResultText(t, r)
	assert.Contains(t, txt, "too large", "expected 'too large' rejection from metadata check, got: %s")
}

func TestExportAttachment_RejectsOversizedBeforeFileIO(t *testing.T) {
	oversizeAtt := &query.AttachmentInfo{
		ID:          99,
		Filename:    "huge.bin",
		MimeType:    "application/octet-stream",
		Size:        maxAttachmentSize + 1,
		ContentHash: "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd",
	}

	h := &handlers{
		Handlers: messages.Handlers{
			Engine: &querytest.MockEngine{
				Attachments: map[int64]*query.AttachmentInfo{99: oversizeAtt},
			},
		},
		attachmentsDir: t.TempDir(),
	}

	r := mcptest.RunToolExpectError(t, "export_attachment", h.exportAttachment, map[string]any{
		"attachment_id": float64(99),
		"destination":   t.TempDir(),
	})
	txt := mcptest.ResultText(t, r)
	assert.Contains(t, txt, "too large", "expected 'too large' rejection from metadata check, got: %s")
}

type captureDeletionManifestSaver struct {
	manifest  *deletion.Manifest
	manifests []*deletion.Manifest
}

func (s *captureDeletionManifestSaver) SaveManifest(_ context.Context, manifest *deletion.Manifest) error {
	s.manifest = manifest
	s.manifests = append(s.manifests, manifest)
	return nil
}

func TestStageDeletion(t *testing.T) {
	eng := &querytest.MockEngine{
		Accounts: []query.AccountInfo{
			{ID: 1, SourceType: "gmail", Identifier: "alice@example.com"},
		},
		DeletionTargets: []query.DeletionTarget{
			{MessageID: 1, SourceID: 1, SourceType: "gmail", SourceIdentifier: "alice@example.com", SourceMessageID: "gmail-001"},
			{MessageID: 2, SourceID: 1, SourceType: "gmail", SourceIdentifier: "alice@example.com", SourceMessageID: "gmail-002"},
		},
		GmailIDs: []string{"gmail-010", "gmail-011"},
	}

	t.Run("structured filter staging", func(t *testing.T) {
		dataDir := t.TempDir()
		h := &handlers{
			Handlers: messages.Handlers{Engine: eng},
			dataDir:  dataDir,
		}

		resp := mcptest.RunTool[stageDeletionResponse](
			t, "stage_deletion", h.stageDeletion,
			map[string]any{"from": "news@example.com"},
		)
		assert.Equal(t, 2, resp.MessageCount, "MessageCount")
	})

	t.Run("uses injected manifest saver", func(t *testing.T) {
		assert := assert.
			New(t)

		dataDir := t.TempDir()
		saver := &captureDeletionManifestSaver{}
		h := &handlers{
			Handlers:      messages.Handlers{Engine: eng},
			dataDir:       dataDir,
			manifestSaver: saver,
		}

		resp := mcptest.RunTool[stageDeletionResponse](
			t, "stage_deletion", h.stageDeletion,
			map[string]any{"query": "from:news"},
		)
		require.NotNil(t, saver.manifest, "manifest saver should receive manifest")
		assert.Equal(resp.BatchID, saver.manifest.ID, "manifest ID")
		assert.Equal([]string{"gmail-001", "gmail-002"}, saver.manifest.GmailIDs, "gmail IDs")
		assert.Equal(2, saver.manifest.Version)
		require.NotNil(t, saver.manifest.Source)
		assert.Equal(deletion.SourceReference{ID: 1, Type: "gmail", Identifier: "alice@example.com"}, *saver.manifest.Source)
		assert.NoDirExists(filepath.Join(dataDir, "deletions"), "local fallback should not be used")
	})

	t.Run("whitespace-only query rejected", func(t *testing.T) {
		dataDir := t.TempDir()
		h := &handlers{
			Handlers: messages.Handlers{Engine: eng},
			dataDir:  dataDir,
		}

		r := mcptest.RunToolExpectError(
			t, "stage_deletion", h.stageDeletion,
			map[string]any{"query": "   "},
		)
		txt := mcptest.ResultText(t, r)
		assert.Contains(t, txt, "must provide", "expected validation error, got: %s")
	})

	t.Run("query and filters rejected", func(t *testing.T) {
		dataDir := t.TempDir()
		h := &handlers{
			Handlers: messages.Handlers{Engine: eng},
			dataDir:  dataDir,
		}

		r := mcptest.RunToolExpectError(
			t, "stage_deletion", h.stageDeletion,
			map[string]any{
				"query": "from:alice",
				"from":  "alice@example.com",
			},
		)
		txt := mcptest.ResultText(t, r)
		assert.Contains(t, txt, "not both", "expected mutual exclusion error, got: %s")
	})

	t.Run("no filters rejected", func(t *testing.T) {
		dataDir := t.TempDir()
		h := &handlers{
			Handlers: messages.Handlers{Engine: eng},
			dataDir:  dataDir,
		}

		r := mcptest.RunToolExpectError(
			t, "stage_deletion", h.stageDeletion,
			map[string]any{},
		)
		txt := mcptest.ResultText(t, r)
		assert.Contains(t, txt, "must provide", "expected validation error, got: %s")
	})

	t.Run("no matches returns error", func(t *testing.T) {
		dataDir := t.TempDir()
		emptyEng := &querytest.MockEngine{
			SearchFastResults: nil,
			GmailIDs:          nil,
		}
		h := &handlers{
			Handlers: messages.Handlers{Engine: emptyEng},
			dataDir:  dataDir,
		}

		r := mcptest.RunToolExpectError(
			t, "stage_deletion", h.stageDeletion,
			map[string]any{"from": "nobody@example.com"},
		)
		txt := mcptest.ResultText(t, r)
		assert.Contains(t, txt, "no messages match", "expected no-match error, got: %s")
	})

	t.Run("account filter propagated", func(t *testing.T) {
		dataDir := t.TempDir()
		var capturedFilter query.MessageFilter
		eng := &querytest.MockEngine{
			Accounts: []query.AccountInfo{
				{ID: 1, Identifier: "alice@example.com"},
			},
			GetDeletionTargetsByFilterFunc: func(_ context.Context, f query.MessageFilter) ([]query.DeletionTarget, error) {
				capturedFilter = f
				return []query.DeletionTarget{{
					MessageID: 100, SourceID: 1, SourceType: "gmail",
					SourceIdentifier: "alice@example.com", SourceMessageID: "gmail-100",
				}}, nil
			},
		}
		h := &handlers{
			Handlers: messages.Handlers{Engine: eng},
			dataDir:  dataDir,
		}

		mcptest.RunTool[stageDeletionResponse](
			t, "stage_deletion", h.stageDeletion,
			map[string]any{
				"account": "alice@example.com",
				"from":    "news@example.com",
			},
		)
		require.NotNil(t, capturedFilter.SourceID, "expected SourceID to be set")
		assert.Equal(t, int64(1), *capturedFilter.SourceID, "SourceID")
	})

	t.Run("invalid account rejected", func(t *testing.T) {
		dataDir := t.TempDir()
		h := &handlers{
			Handlers: messages.Handlers{Engine: eng},
			dataDir:  dataDir,
		}

		r := mcptest.RunToolExpectError(
			t, "stage_deletion", h.stageDeletion,
			map[string]any{
				"account": "unknown-account",
				"from":    "news@example.com",
			},
		)
		txt := mcptest.ResultText(t, r)
		assert.Contains(t, txt, "account not found", "expected account error, got: %s")
	})

	t.Run("ambiguous account rejected", func(t *testing.T) {
		dataDir := t.TempDir()
		ambiguous := &querytest.MockEngine{
			Accounts: []query.AccountInfo{
				{ID: 1, SourceType: "gmail", Identifier: "shared@example.invalid"},
				{ID: 2, SourceType: "imap", Identifier: "shared@example.invalid"},
			},
		}
		h := &handlers{
			Handlers: messages.Handlers{Engine: ambiguous},
			dataDir:  dataDir,
		}

		r := mcptest.RunToolExpectError(
			t, "stage_deletion", h.stageDeletion,
			map[string]any{
				"account": "shared@example.invalid",
				"from":    "news@example.invalid",
			},
		)
		assert.Contains(t, mcptest.ResultText(t, r), "matches multiple sources")
	})

	t.Run("selection over the limit is refused without a batch", func(t *testing.T) {
		saver := &captureDeletionManifestSaver{}
		engine := &querytest.MockEngine{GetDeletionTargetsBySearchBoundedFunc: func(_ context.Context, _ *search.Query, _ query.MessageFilter, mode query.DeletionSearchMode, limit int) ([]query.DeletionTarget, int, error) {
			assert.Equal(t, query.DeletionSearchFast, mode)
			assert.Equal(t, 100001, limit)
			return nil, 100001, nil
		}}
		h := &handlers{
			Handlers:      messages.Handlers{Engine: engine},
			manifestSaver: saver,
		}
		result := mcptest.RunToolExpectError(t, "stage_deletion", h.stageDeletion, map[string]any{"query": "from:news"})
		assert.Contains(t, mcptest.ResultText(t, result), "before:/after: or account")
		assert.Nil(t, saver.manifest)
	})
	t.Run("structured selection over the limit is refused without a batch", func(t *testing.T) {
		saver := &captureDeletionManifestSaver{}
		engine := &querytest.MockEngine{GetDeletionTargetsByFilterFunc: func(_ context.Context, f query.MessageFilter) ([]query.DeletionTarget, error) {
			assert.Equal(t, 100001, f.Pagination.Limit)
			return make([]query.DeletionTarget, 100001), nil
		}}
		h := &handlers{
			Handlers:      messages.Handlers{Engine: engine},
			manifestSaver: saver,
		}
		result := mcptest.RunToolExpectError(t, "stage_deletion", h.stageDeletion, map[string]any{"domain": "example.com"})
		assert.Contains(t, mcptest.ResultText(t, result), "before:/after: or account")
		assert.Nil(t, saver.manifest)
	})
	for _, tc := range []struct {
		name    string
		targets []query.DeletionTarget
		matched int
	}{
		{name: "query-based staging", targets: eng.DeletionTargets, matched: 2},
		{name: "all matches undeletable refuses without a batch", matched: 3},
		{name: "undeletable matches are skipped and counted", targets: eng.DeletionTargets, matched: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			saver := &captureDeletionManifestSaver{}
			engine := &querytest.MockEngine{GetDeletionTargetsBySearchBoundedFunc: func(context.Context, *search.Query, query.MessageFilter, query.DeletionSearchMode, int) ([]query.DeletionTarget, int, error) {
				return tc.targets, tc.matched, nil
			}}
			h := &handlers{
				Handlers:      messages.Handlers{Engine: engine},
				manifestSaver: saver,
			}
			if len(tc.targets) == 0 {
				result := mcptest.RunToolExpectError(t, "stage_deletion", h.stageDeletion, map[string]any{"query": "archive"})
				assert.Contains(mcptest.ResultText(t, result), "3 messages match, but none can be deleted from their source")
				assert.Nil(saver.manifest)
				return
			}
			resp := mcptest.RunTool[stageDeletionResponse](t, "stage_deletion", h.stageDeletion, map[string]any{"query": "archive"})
			assert.Equal(2, resp.MessageCount)
			assert.Equal("pending", resp.Status)
			assert.NotEmpty(resp.BatchID)
			assert.Contains(resp.NextStep, "'msgvault deletion execute "+resp.BatchID+"'")
			assert.Contains(resp.NextStep, "'MSGVAULT_ENABLE_REMOTE_DELETE=1 msgvault deletion execute "+resp.BatchID+"'")
			if tc.matched == 2 {
				assert.Zero(resp.SkippedCount)
				assert.NotContains(resp.NextStep, "skipped")
			} else {
				assert.Equal(1, resp.SkippedCount)
				assert.Contains(resp.NextStep, "1 of 3 matching item(s)")
			}
			require.NotNil(saver.manifest)
			assert.Equal([]string{"gmail-001", "gmail-002"}, saver.manifest.GmailIDs)
		})
	}
}

func TestStageDeletionRejectsInvalidOrEmptyParsedQuery(t *testing.T) {
	f := storetest.New(t)
	messageID := f.NewMessage().
		WithSourceMessageID("unrelated-message").
		WithSubject("Unrelated message").
		Create(t, f.Store)
	h := &handlers{Handlers: messages.Handlers{Engine: query.NewEngine(f.Store.DB(), f.Store.IsPostgreSQL())}}

	for _, queryText := range []string{"list:", "list:(example.org)"} {
		t.Run(queryText, func(t *testing.T) {
			saver := &captureDeletionManifestSaver{}
			h.manifestSaver = saver

			result := mcptest.CallToolDirect(t, "stage_deletion", h.stageDeletion,
				map[string]any{"query": queryText})

			assert.True(t, result.IsError, "invalid query must be rejected")
			assert.Nil(t, saver.manifest,
				"invalid query must not stage unrelated message %d", messageID)
		})
	}
}

// TestSearchMessageBodiesTool_KeywordOnly guards the contract split:
// search_message_bodies is keyword-only and must not advertise the
// vector/hybrid parameters (mode/explain/min_score). Those live on
// semantic_search_messages instead.
func TestSearchMessageBodiesTool_KeywordOnly(t *testing.T) {
	assert := assert.New(t)
	tool := searchMessageBodiesDefinition(&handlers{}).tool()
	properties := toolInputSchema(t, tool).Properties
	assert.NotContains(properties, "mode", "keyword tool must not advertise 'mode'")
	assert.NotContains(properties, "explain", "keyword tool must not advertise 'explain'")
	assert.NotContains(properties, "min_score", "keyword tool must not advertise 'min_score'")
	assert.False(strings.Contains(tool.Description, "mode=vector") || strings.Contains(tool.Description, "mode=hybrid"),
		"keyword tool description mentions vector modes: %q", tool.Description)
}

func TestSearchMessagesTool_DeprecatedCompatibilitySchema(t *testing.T) {
	assert := assert.New(t)
	tool := searchMessagesDefinition(&handlers{}, true).tool()
	properties := toolInputSchema(t, tool).Properties

	assert.Equal(messages.ToolSearchMessages, tool.Name)
	assert.Contains(tool.Description, "Deprecated")
	assert.Contains(tool.Description, "search_metadata")
	assert.Contains(tool.Description, "semantic_search_messages")
	assert.Contains(properties, "mode")
	assert.Contains(properties, "explain")
	assert.Contains(properties, "min_score")
}

// TestSemanticSearchMessagesTool_AdvertisesVectorParams guards the companion
// contract: semantic_search_messages owns mode/explain/min_score and only
// advertises them when vector search is configured.
func TestSemanticSearchMessagesTool_AdvertisesVectorParams(t *testing.T) {
	assert := assert.New(t)

	disabled := semanticSearchMessagesDefinition(&handlers{}, false).tool()
	disabledProperties := toolInputSchema(t, disabled).Properties
	assert.NotContains(disabledProperties, "mode", "vectorAvailable=false: semantic tool advertises 'mode' but vector modes are unsupported")
	assert.NotContains(disabledProperties, "explain", "vectorAvailable=false: semantic tool advertises 'explain' but vector modes are unsupported")
	assert.NotContains(disabledProperties, "min_score", "vectorAvailable=false: semantic tool advertises 'min_score' but vector modes are unsupported")

	enabled := semanticSearchMessagesDefinition(&handlers{}, true).tool()
	enabledProperties := toolInputSchema(t, enabled).Properties
	assert.Contains(enabledProperties, "mode", "vectorAvailable=true: semantic tool is missing 'mode' parameter")
	assert.Contains(enabledProperties, "explain", "vectorAvailable=true: semantic tool is missing 'explain' parameter")
	assert.Contains(enabledProperties, "min_score", "vectorAvailable=true: semantic tool is missing 'min_score' parameter")
	assert.Contains(enabled.Description, "free-text", "vectorAvailable=true: semantic tool description should call out the free-text requirement, got: %q", enabled.Description)
	assert.Contains(enabled.Description, "subject and body", "semantic scope should match the embedding corpus")
	assert.Contains(enabled.Description, "chunk excerpts only", "min_score should not claim to filter ranked messages")
	assert.Contains(enabled.Description, "may be omitted", "vector locations should document expected omission")
}

// TestSearchInMessageTool_AdvertisesVectorModeWhenConfigured guards the
// contract that search_in_message only advertises mode=vector and min_score
// when the in-process vector components (HybridEngine + Backend) are wired.
// The production CLI wires only the daemon HybridSearcher, so vector within-message
// search is unavailable there and the tool must not advertise a mode it cannot
// deliver (roborev: advertised vector mode unavailable in production config).
func TestSearchInMessageTool_AdvertisesVectorModeWhenConfigured(t *testing.T) {
	assert := assert.New(t)

	disabled := searchInMessageDefinition(&handlers{}, false).tool()
	disabledProperties := toolInputSchema(t, disabled).Properties
	assert.NotContains(disabledProperties, "mode", "vector-in-message unavailable: tool advertises 'mode' but vector mode is unsupported")
	assert.NotContains(disabledProperties, "min_score", "vector-in-message unavailable: tool advertises 'min_score' but vector mode is unsupported")
	assert.NotContains(disabled.Description, "mode=vector",
		"vector-in-message unavailable: tool description mentions vector mode: %q", disabled.Description)

	enabled := searchInMessageDefinition(&handlers{}, true).tool()
	enabledProperties := toolInputSchema(t, enabled).Properties
	assert.Contains(enabledProperties, "mode", "vector-in-message available: tool is missing 'mode' parameter")
	assert.Contains(enabledProperties, "min_score", "vector-in-message available: tool is missing 'min_score' parameter")
	assert.Contains(enabled.Description, "mode=vector", "vector-in-message available: tool description should mention vector mode, got: %q", enabled.Description)
}

// TestServeHTTPWithOptions_ContextCancellation verifies that the HTTP
// transport honours ctx cancellation by gracefully shutting the server
// down and returning ctx.Err(). Regression-guards a roborev #299
// finding where Start was called without ever consulting ctx.
func TestServeHTTPWithOptions_ContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())

	// Bind on :0 so we don't conflict with anything on the host.
	opts := ServeOptions{
		Engine:         &querytest.MockEngine{},
		AttachmentsDir: t.TempDir(),
		DataDir:        t.TempDir(),
	}

	done := make(chan error, 1)
	go func() {
		done <- ServeHTTPWithOptions(ctx, opts, HTTPOptions{
			Addr:   "127.0.0.1:0",
			APIKey: "test-api-key",
		})
	}()

	// Give the goroutine a moment to start the listener.
	time.Sleep(50 * time.Millisecond) //nolint:kennlint // sleeptest: gives the real TCP listener time to start
	cancel()

	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled, "expected context.Canceled")
	case <-time.After(15 * time.Second):
		require.Fail(t, "ServeHTTPWithOptions did not return after context cancellation")
	}
}

func TestServeHTTPWithOptionsLiveListenerRequiresBearerAuth(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	probe, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(err)
	addr := probe.Addr().String()
	require.NoError(probe.Close())

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	stopped := make(chan struct{})
	attachmentsDir := t.TempDir()
	dataDir := t.TempDir()
	go func() {
		defer close(stopped)
		done <- ServeHTTPWithOptions(ctx, ServeOptions{
			Engine:         &querytest.MockEngine{},
			AttachmentsDir: attachmentsDir,
			DataDir:        dataDir,
		}, HTTPOptions{Addr: addr, APIKey: "test-api-key"})
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-stopped:
		case <-time.After(15 * time.Second):
			assert.Fail("ServeHTTPWithOptions did not stop during test cleanup")
		}
	})

	client := &http.Client{Timeout: time.Second}
	var responseStatus int
	var responseChallenge string
	var responseCloseErr error
	require.Eventually(func() bool {
		req, requestErr := http.NewRequestWithContext(t.Context(), http.MethodPatch, "http://"+addr+"/mcp", nil)
		if requestErr != nil {
			return false
		}
		resp, requestErr := client.Do(req)
		if requestErr != nil {
			return false
		}
		responseStatus = resp.StatusCode
		responseChallenge = resp.Header.Get("WWW-Authenticate")
		responseCloseErr = resp.Body.Close()
		return true
	}, 5*time.Second, 10*time.Millisecond)
	require.NoError(responseCloseErr)
	assert.Equal(http.StatusUnauthorized, responseStatus)
	assert.Equal("Bearer", responseChallenge)

	cancel()
	select {
	case serveErr := <-done:
		require.ErrorIs(serveErr, context.Canceled)
	case <-time.After(15 * time.Second):
		require.Fail("ServeHTTPWithOptions did not return after context cancellation")
	}
}

func TestBearerAuthHandler(t *testing.T) {
	const apiKey = "test-api-key"

	methods := []string{
		http.MethodPost,
		http.MethodGet,
		http.MethodDelete,
		http.MethodHead,
		http.MethodPatch,
	}
	tests := []struct {
		name          string
		addAuth       func(*http.Request)
		wantStatus    int
		wantChallenge string
		wantCalled    bool
	}{
		{
			name:          "missing",
			wantStatus:    http.StatusUnauthorized,
			wantChallenge: "Bearer",
		},
		{
			name: "wrong",
			addAuth: func(req *http.Request) {
				req.Header.Set("Authorization", "Bearer wrong-key")
			},
			wantStatus:    http.StatusUnauthorized,
			wantChallenge: "Bearer",
		},
		{
			name: "valid",
			addAuth: func(req *http.Request) {
				req.Header.Set("Authorization", "Bearer "+apiKey)
			},
			wantStatus: http.StatusNoContent,
			wantCalled: true,
		},
	}

	for _, method := range methods {
		for _, tt := range tests {
			t.Run(method+"_"+tt.name, func(t *testing.T) {
				called := false
				next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					called = true
					w.WriteHeader(http.StatusNoContent)
				})
				handler := bearerAuthHandler(apiKey, next)
				req := httptest.NewRequestWithContext(t.Context(), method, "/mcp", nil)
				req.Header.Set("Mcp-Session-Id", "test-session")
				if tt.addAuth != nil {
					tt.addAuth(req)
				}
				resp := httptest.NewRecorder()

				handler.ServeHTTP(resp, req)

				assert.Equal(t, tt.wantStatus, resp.Code)
				assert.Equal(t, tt.wantChallenge, resp.Header().Get("WWW-Authenticate"))
				assert.Equal(t, tt.wantCalled, called)
			})
		}
	}
}

func TestBearerAuthHandlerRejectsMalformedCredentials(t *testing.T) {
	tests := []struct {
		name    string
		headers []string
	}{
		{name: "wrong scheme", headers: []string{"Basic test-api-key"}},
		{name: "missing credential", headers: []string{"Bearer"}},
		{name: "extra field", headers: []string{"Bearer test-api-key extra"}},
		{name: "duplicate", headers: []string{"Bearer test-api-key", "Bearer test-api-key"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			called := false
			handler := bearerAuthHandler("test-api-key", http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				called = true
			}))
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/mcp", nil)
			for _, header := range tt.headers {
				req.Header.Add("Authorization", header)
			}
			resp := httptest.NewRecorder()

			handler.ServeHTTP(resp, req)

			assert.Equal(t, http.StatusUnauthorized, resp.Code)
			assert.Equal(t, "Bearer", resp.Header().Get("WWW-Authenticate"))
			assert.False(t, called)
		})
	}
}

func TestBearerAuthHandlerCompatibilityAndSchemeCase(t *testing.T) {
	t.Run("empty key passes through", func(t *testing.T) {
		called := false
		handler := bearerAuthHandler("", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			called = true
			w.WriteHeader(http.StatusAccepted)
		}))
		resp := httptest.NewRecorder()

		handler.ServeHTTP(resp, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/mcp", nil))

		assert.Equal(t, http.StatusAccepted, resp.Code)
		assert.True(t, called)
	})

	t.Run("bearer scheme is case insensitive", func(t *testing.T) {
		called := false
		handler := bearerAuthHandler("test-api-key", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			called = true
			w.WriteHeader(http.StatusAccepted)
		}))
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/mcp", nil)
		req.Header.Set("Authorization", "bEaReR test-api-key")
		resp := httptest.NewRecorder()

		handler.ServeHTTP(resp, req)

		assert.Equal(t, http.StatusAccepted, resp.Code)
		assert.True(t, called)
	})
}

func TestMCPHTTPServerMountsProtectedEndpoint(t *testing.T) {
	checks := assert.New(t)
	stdlibServer := newMCPHTTPServer(ServeOptions{
		Engine:         &querytest.MockEngine{},
		AttachmentsDir: t.TempDir(),
		DataDir:        t.TempDir(),
	}, HTTPOptions{Addr: "127.0.0.1:0", APIKey: "test-api-key"})
	checks.Equal(10*time.Second, stdlibServer.ReadHeaderTimeout)
	checks.Equal(120*time.Second, stdlibServer.IdleTimeout)

	missing := httptest.NewRecorder()
	missingRequest := httptest.NewRequestWithContext(t.Context(), http.MethodPatch, "/mcp", nil)
	missingRequest.Header.Set("Mcp-Session-Id", "test-session")
	stdlibServer.Handler.ServeHTTP(missing, missingRequest)
	checks.Equal(http.StatusUnauthorized, missing.Code)

	authorized := httptest.NewRecorder()
	authorizedRequest := httptest.NewRequestWithContext(t.Context(), http.MethodPatch, "/mcp", nil)
	authorizedRequest.Header.Set("Authorization", "Bearer test-api-key")
	stdlibServer.Handler.ServeHTTP(authorized, authorizedRequest)
	checks.Equal(http.StatusMethodNotAllowed, authorized.Code)
	checks.Equal(http.MethodPost, authorized.Header().Get("Allow"))

	must := require.New(t)
	live := httptest.NewServer(stdlibServer.Handler)
	defer live.Close()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, live.URL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`))
	must.NoError(err)
	request.Host = "archive.example"
	request.Header.Set("Authorization", "Bearer test-api-key")
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	request.Header.Set("Mcp-Protocol-Version", "2025-11-25")
	response, err := live.Client().Do(request)
	must.NoError(err)
	defer func() { must.NoError(response.Body.Close()) }()
	checks.Equal(http.StatusForbidden, response.StatusCode)
}

func TestStageDeletionPipeORUsesSearch(t *testing.T) {
	for _, tc := range []struct {
		name    string
		query   string
		account string
		mode    query.DeletionSearchMode
	}{
		{name: "metadata OR", query: "subject:first | subject:second", mode: query.DeletionSearchFast},
		{name: "full-text OR", query: "alpha | gamma", account: "archive@example.com", mode: query.DeletionSearchDeep},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			var mode query.DeletionSearchMode
			var parsed *search.Query
			engine := &querytest.MockEngine{
				Accounts: []query.AccountInfo{
					{ID: 1, SourceType: "gmail", Identifier: "other@example.com"},
					{ID: 2, SourceType: "gmail", Identifier: "archive@example.com"},
				},
				GetDeletionTargetsBySearchBoundedFunc: func(_ context.Context, q *search.Query, _ query.MessageFilter, selected query.DeletionSearchMode, _ int) ([]query.DeletionTarget, int, error) {
					mode = selected
					parsed = q
					return []query.DeletionTarget{
						{MessageID: 3, SourceID: 2, SourceType: "gmail", SourceIdentifier: "archive@example.com", SourceMessageID: "gmail-alpha"},
						{MessageID: 4, SourceID: 2, SourceType: "gmail", SourceIdentifier: "archive@example.com", SourceMessageID: "gmail-gamma"},
					}, 2, nil
				},
			}
			saver := &captureDeletionManifestSaver{}
			h := &handlers{
				Handlers:      messages.Handlers{Engine: engine},
				manifestSaver: saver,
			}
			args := map[string]any{"query": tc.query}
			if tc.account != "" {
				args["account"] = tc.account
			}
			resp := mcptest.RunTool[stageDeletionResponse](t, "stage_deletion", h.stageDeletion, args)
			require.NotNil(saver.manifest)
			assert.Equal([]string{"gmail-alpha", "gmail-gamma"}, saver.manifest.GmailIDs)
			assert.Equal(2, resp.MessageCount)
			assert.Equal(tc.mode, mode)
			if tc.mode == query.DeletionSearchFast {
				assert.NotContains(resp.NextStep, "body matches")
			} else {
				assert.Equal("archive@example.com", saver.manifest.Filters.Account)
				require.NotNil(saver.manifest.Source)
				assert.Equal(deletion.SourceReference{ID: 2, Type: "gmail", Identifier: "archive@example.com"}, *saver.manifest.Source)
				require.NotNil(parsed)
				assert.Equal([]int64{2}, parsed.AccountIDs)
				assert.Contains(resp.NextStep, "Full-text OR search includes body matches.")
			}
		})
	}
}

func TestHTTPCallsSkipFamilyDiscovery(t *testing.T) {
	probes := 0
	handler, closeHandler := NewHTTPHandler(ServeOptions{
		Engine:           &querytest.MockEngine{Messages: map[int64]*query.MessageDetail{42: {ID: 42, Subject: "synthetic message"}}},
		DiscoverFamilies: func(context.Context) *ArchiveFamilies { probes++; return &ArchiveFamilies{} },
	}, HTTPOptions{})
	defer closeHandler()
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_message","arguments":{"id":42}}}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	request.Header.Set("Mcp-Protocol-Version", "2025-11-25")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	assert.Zero(t, probes)
}
