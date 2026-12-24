//go:build cgo

package mcp

import (
	"database/sql"
	"encoding/json/v2"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/gmail"
	"go.kenn.io/msgvault/internal/mcp/mcptest"
	"go.kenn.io/msgvault/internal/mcp/messages"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/store"
	msync "go.kenn.io/msgvault/internal/sync"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestGmailSnippetsUnescapedAcrossHTTPAPIAndMCP(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	st := testutil.NewSQLiteTestStore(t)
	src, err := st.GetOrCreateSource("gmail", "reader@example.com")
	require.NoError(err)

	// 1. Seed a legacy HTML-escaped Gmail row and run the upgrade migration.
	legacyConvID, err := st.EnsureConversation(ctx, src.ID, "thread-legacy", "Legacy Thread")
	require.NoError(err)
	legacyMsgID, err := st.UpsertMessage(&store.Message{
		SourceID:        src.ID,
		ConversationID:  legacyConvID,
		SourceMessageID: "gmail-legacy",
		MessageType:     store.MessageTypeEmail,
		Subject:         sql.NullString{String: "Vendor reply", Valid: true},
		Snippet:         sql.NullString{String: "Here&#39;s the vendor&#39;s reply &amp; Sam&#39;s note", Valid: true},
		SentAt:          sql.NullTime{Time: time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC), Valid: true},
	})
	require.NoError(err)
	require.NoError(st.UpsertMessageBody(legacyMsgID, sql.NullString{String: "Here's the vendor's reply & Sam's note", Valid: true}, sql.NullString{}))
	require.NoError(st.UpsertFTS(legacyMsgID, "Vendor reply", "Here's the vendor's reply & Sam's note", "alice@example.com", "reader@example.com", ""))
	_, err = st.DB().ExecContext(ctx, `DELETE FROM applied_migrations WHERE name = 'gmail_snippet_unescape_v1'`)
	require.NoError(err)
	_, err = st.DB().ExecContext(ctx, `UPDATE archive_metadata SET value = '68' WHERE key = 'schema_version'`)
	require.NoError(err)
	require.NoError(st.InitSchemaContext(ctx))

	// 2. Sync a new Gmail message carrying an HTML-escaped API snippet.
	mock := gmail.NewMockAPI()
	mock.Profile = &gmail.Profile{EmailAddress: "reader@example.com", MessagesTotal: 1, HistoryID: 100}
	mock.Messages["gmail-new"] = &gmail.RawMessage{
		ID:           "gmail-new",
		ThreadID:     "thread-new",
		LabelIDs:     []string{"INBOX"},
		Raw:          []byte("From: Sam Example <sam@example.com>\r\nTo: reader@example.com\r\nSubject: Fresh sync\r\nDate: Mon, 02 Feb 2026 10:00:00 +0000\r\nMessage-ID: <fresh@example.com>\r\n\r\nFresh body text.\r\n"),
		Snippet:      "Sam&#39;s &amp; Alex&#39;s &quot;fresh&quot; snippet &lt;v2&gt;",
		InternalDate: time.Date(2026, 2, 2, 10, 0, 0, 0, time.UTC).UnixMilli(),
		SizeEstimate: 200,
	}
	syncer := msync.New(mock, st, nil)
	_, err = syncer.Full(ctx, "reader@example.com")
	require.NoError(err)

	var newMsgID int64
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT id FROM messages WHERE source_message_id = 'gmail-new'`).Scan(&newMsgID))

	const wantLegacy = "Here's the vendor's reply & Sam's note"
	const wantNew = `Sam's & Alex's "fresh" snippet <v2>`

	// 3. Verify HTTP API JSON endpoints (/api/v1/messages/{id} and /api/v1/search).
	eng := query.NewSQLiteEngine(st.DB())
	srv := api.NewServerWithOptions(api.ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIKey: "synthetic-owner-key"}},
		Store:  st,
		Engine: eng,
		Logger: slog.New(slog.DiscardHandler),
	})

	getJSON := func(path string) []byte {
		t.Helper()
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil)
		req.Header.Set("X-Api-Key", "synthetic-owner-key")
		rec := httptest.NewRecorder()
		srv.Router().ServeHTTP(rec, req)
		require.Equal(http.StatusOK, rec.Code, "GET %s: %s", path, rec.Body.String())
		return rec.Body.Bytes()
	}

	var detailResp struct {
		Snippet string `json:"snippet"`
	}
	require.NoError(json.Unmarshal(getJSON("/api/v1/messages/"+strconv.FormatInt(legacyMsgID, 10)), &detailResp))
	assert.Equal(wantLegacy, detailResp.Snippet)

	require.NoError(json.Unmarshal(getJSON("/api/v1/messages/"+strconv.FormatInt(newMsgID, 10)), &detailResp))
	assert.Equal(wantNew, detailResp.Snippet)

	var searchResp struct {
		Messages []struct {
			ID      int64  `json:"id"`
			Snippet string `json:"snippet"`
		} `json:"messages"`
	}
	require.NoError(json.Unmarshal(getJSON("/api/v1/search?q=fresh"), &searchResp))
	require.Len(searchResp.Messages, 1)
	assert.Equal(newMsgID, searchResp.Messages[0].ID)
	assert.Equal(wantNew, searchResp.Messages[0].Snippet)

	// 4. Verify MCP search_messages, search_metadata, and get_message tools.
	adapter := metadataDaemon(t, eng, nil)
	h := newTestHandlers(adapter)

	type mcpMsg struct {
		ID      int64  `json:"id"`
		Snippet string `json:"snippet"`
	}
	type mcpList struct {
		Data []mcpMsg `json:"data"`
	}

	gotSearch := mcptest.RunTool[mcpList](t, "search_messages", h.SearchMessages, map[string]any{"query": "vendor"})
	require.Len(gotSearch.Data, 1)
	assert.Equal(legacyMsgID, gotSearch.Data[0].ID)
	assert.Equal(wantLegacy, gotSearch.Data[0].Snippet)

	gotMeta := mcptest.RunTool[mcpList](t, messages.ToolSearchMetadata, h.SearchMetadata, map[string]any{"query": `Sam's`})
	require.Len(gotMeta.Data, 2)
	byID := map[int64]string{}
	for _, item := range gotMeta.Data {
		byID[item.ID] = item.Snippet
	}
	assert.Equal(wantLegacy, byID[legacyMsgID])
	assert.Equal(wantNew, byID[newMsgID])

	gotDetail := mcptest.RunTool[mcpMsg](t, "get_message", h.GetMessage, map[string]any{"id": float64(newMsgID)})
	assert.Equal(wantNew, gotDetail.Snippet)
}
