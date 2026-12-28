package api

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/store"
)

type ChatDiscoveryStore interface {
	ChatMembersPendingContext(ctx context.Context) (bool, error)
	RefreshChatMembersContext(ctx context.Context) error
	SearchChatsMetadataContext(ctx context.Context, q store.ChatDiscoveryQuery) (*store.ChatDiscoveryPage, error)
}

func (s *Server) handleSearchChats(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		apiwire.RejectBadParam(w, apiwire.NewParamError("query", "chat discovery query is malformed"))
		return
	}
	for _, key := range []string{"limit", "source_id"} {
		if values.Has(key) && strings.TrimSpace(values.Get(key)) == "" {
			apiwire.WriteError(w, http.StatusBadRequest, "invalid_query", key+" must not be empty")
			return
		}
	}
	limit, present, err := apiwire.QueryInt(r, "limit")
	if err != nil {
		apiwire.RejectBadParam(w, err)
		return
	}
	if present && limit == 0 {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_query", "limit must be between 1 and 100")
		return
	}
	sourceID, present, err := apiwire.QueryInt64(r, "source_id")
	if err != nil {
		apiwire.RejectBadParam(w, err)
		return
	}
	if present && sourceID == 0 {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_query", "source_id must be positive")
		return
	}
	q := store.ChatDiscoveryQuery{Query: values.Get("q"), Limit: limit, SourceID: sourceID}
	if err := store.ValidateChatDiscoveryQuery(q); err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_query", err.Error())
		return
	}
	reader, ok := s.store.(ChatDiscoveryStore)
	if !ok {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "chat_discovery_unavailable", "Chat discovery is unavailable")
		return
	}
	q.LiveMembership = s.archiveUpgradePending()
	if !q.LiveMembership {
		if gate, labeled := s.operationGate.(LabeledOperationGate); labeled && gate.Draining() {
			writeOperationGateBusy(w, r, s.operationGate)
			return
		}
		var pending bool
		pending, err = reader.ChatMembersPendingContext(r.Context())
		if err == nil && pending {
			waitCtx, cancel := context.WithTimeout(r.Context(), optionalGateWait)
			done, acquired := s.beginBackgroundOperationGateWork(waitCtx, "chat membership refresh")
			cancel()
			if acquired {
				err = reader.RefreshChatMembersContext(r.Context())
				done()
			} else {
				gate, labeled := s.operationGate.(LabeledOperationGate)
				if r.Context().Err() != nil || !labeled || gate.Draining() {
					writeOperationGateBusy(w, r, s.operationGate)
					return
				}
				// Another operation holds the gate, so the projection cannot be
				// refreshed. Read membership from messages instead of waiting.
				q.LiveMembership = true
			}
		}
	}
	var page *store.ChatDiscoveryPage
	if err == nil {
		page, err = reader.SearchChatsMetadataContext(r.Context(), q)
	}
	if err != nil {
		if apiwire.WriteIfContextError(w, err) {
			return
		}
		if errors.Is(err, store.ErrInvalidChatDiscoveryQuery) {
			apiwire.WriteError(w, http.StatusBadRequest, "invalid_query", err.Error())
			return
		}
		s.logger.Error("discover archived chats", "error", err)
		apiwire.WriteError(w, http.StatusInternalServerError, "internal_error", "Could not discover archived chats")
		return
	}
	apiwire.WriteJSON(w, http.StatusOK, page)
}
