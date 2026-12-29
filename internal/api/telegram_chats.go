package api

import (
	"context"
	"net/http"

	"go.kenn.io/msgvault/internal/api/apiwire"
)

// TelegramChat is one chat of a Telegram account that sync can select.
type TelegramChat struct {
	Account  string `json:"account" doc:"Identifier of the Telegram account, such as user123"`
	Key      string `json:"key" doc:"Chat key for telegram.chats and telegram.exclude_chats"`
	Type     string `json:"type" enum:"private,bot,saved,group,channel"`
	Title    string `json:"title"`
	Username string `json:"username,omitempty" doc:"Public Telegram username, without @"`
}

// TelegramChatsAccountError reports an account whose chats could not be listed.
type TelegramChatsAccountError struct {
	Account string `json:"account"`
	Code    string `json:"code" enum:"busy,timeout,unavailable" doc:"busy: a sync or another command holds the session; timeout: the refresh ran out of time; unavailable: Telegram or the session failed"`
	Message string `json:"message"`
}

type TelegramChatsResponse struct {
	Chats  []TelegramChat              `json:"chats"`
	Errors []TelegramChatsAccountError `json:"errors"`
}

// TelegramChats reads the chats that Telegram sync can select. Local never
// contacts Telegram; Refresh asks Telegram and reports each failed account.
type TelegramChats interface {
	Local(ctx context.Context) (TelegramChatsResponse, error)
	Refresh(ctx context.Context) (TelegramChatsResponse, error)
}

func (s *Server) handleListTelegramChats(w http.ResponseWriter, r *http.Request) {
	s.writeTelegramChats(w, r, func(ctx context.Context, chats TelegramChats) (TelegramChatsResponse, error) {
		return chats.Local(ctx)
	})
}

func (s *Server) handleRefreshTelegramChats(w http.ResponseWriter, r *http.Request) {
	s.writeTelegramChats(w, r, func(ctx context.Context, chats TelegramChats) (TelegramChatsResponse, error) {
		return chats.Refresh(ctx)
	})
}

func (s *Server) writeTelegramChats(w http.ResponseWriter, r *http.Request, read func(context.Context, TelegramChats) (TelegramChatsResponse, error)) {
	if s.telegramChats == nil {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "telegram_unavailable", "Telegram chat listing is unavailable")
		return
	}
	response, err := read(r.Context(), s.telegramChats)
	if err != nil {
		if apiwire.WriteIfContextError(w, err) {
			return
		}
		apiwire.WriteError(w, http.StatusInternalServerError, "telegram_chats_failed", err.Error())
		return
	}
	if response.Chats == nil {
		response.Chats = []TelegramChat{}
	}
	if response.Errors == nil {
		response.Errors = []TelegramChatsAccountError{}
	}
	apiwire.WriteJSON(w, http.StatusOK, response)
}
