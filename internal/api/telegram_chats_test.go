package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubTelegramChats struct {
	local, refresh TelegramChatsResponse
	refreshed      int
}

func (s *stubTelegramChats) Local(context.Context) (TelegramChatsResponse, error) {
	return s.local, nil
}

func (s *stubTelegramChats) Refresh(context.Context) (TelegramChatsResponse, error) {
	s.refreshed++
	return s.refresh, nil
}

func telegramChatsRequest(t *testing.T, srv *Server, method, path string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), method, path, nil))
	return w
}

func TestTelegramChatsRoutes(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	srv, _ := newTestServerWithMockStore(t)

	w := telegramChatsRequest(t, srv, http.MethodGet, "/api/v1/telegram/chats")
	assertions.Equal(http.StatusServiceUnavailable, w.Code, w.Body.String())

	stub := &stubTelegramChats{
		local: TelegramChatsResponse{Chats: []TelegramChat{{Account: "user1", Key: "chat456", Type: "group", Title: "Book club"}}},
		refresh: TelegramChatsResponse{
			Chats:  []TelegramChat{{Account: "user1", Key: "user11", Type: "private", Title: "Ada Example"}},
			Errors: []TelegramChatsAccountError{{Account: "user2", Code: "busy", Message: "busy"}},
		},
	}
	srv.telegramChats = stub

	w = telegramChatsRequest(t, srv, http.MethodGet, "/api/v1/telegram/chats")
	requirements.Equal(http.StatusOK, w.Code, w.Body.String())
	assertions.JSONEq(`{"chats":[{"account":"user1","key":"chat456","type":"group","title":"Book club"}],"errors":[]}`, w.Body.String())
	assertions.Zero(stub.refreshed, "a read must not contact Telegram")

	w = telegramChatsRequest(t, srv, http.MethodPost, "/api/v1/telegram/chats/refresh")
	requirements.Equal(http.StatusOK, w.Code, w.Body.String())
	var response TelegramChatsResponse
	requirements.NoError(json.Unmarshal(w.Body.Bytes(), &response))
	assertions.Equal(stub.refresh, response)
	assertions.Equal(1, stub.refreshed)
}
