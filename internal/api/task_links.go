package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/api/taskbackend"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/tasklinks"
)

func registerTaskLinkRoutes(api huma.API) {
	withLinks := func(handle func(taskbackend.LinkHandler, http.ResponseWriter, *http.Request)) http.HandlerFunc {
		return withServer(func(s *Server, w http.ResponseWriter, r *http.Request) {
			handle(taskbackend.LinkHandler{Operations: s.taskLinkOperations, Message: s.taskMessage}, w, r)
		})
	}
	registerAPIV1RawHumaJSONRouteWithRequest[taskbackend.TaskLinkMutationRequest, taskbackend.TaskLinkMutationResponse](api,
		"createOrLinkMessageTask", http.MethodPost, "/messages/{id}/tasks", "Create or link a task for an archived email", withLinks(taskbackend.LinkHandler.CreateOrLinkMessageTask), http.StatusCreated)
	registerAPIV1RawHumaJSONRoute[taskbackend.TaskLinkLookupResponse](api,
		"listMessageTasks", http.MethodGet, "/messages/{id}/tasks", "List tasks linked to an archived email", withLinks(taskbackend.LinkHandler.ListMessageTasks))
	registerAPIV1RawHumaJSONRoute[taskbackend.TaskLinkMutationResponse](api,
		"unlinkMessageTask", http.MethodDelete, "/messages/{id}/tasks/{task_id}", "Unlink a task from an archived email", withLinks(taskbackend.LinkHandler.UnlinkMessageTask))
	registerAPIV1RawHumaJSONRoute[taskbackend.TaskSearchResponse](api,
		"searchIntegrationTasks", http.MethodGet, "/integrations/tasks/search", "Search tasks in the configured project", withLinks(taskbackend.LinkHandler.SearchIntegrationTasks))
}

func (s *Server) taskMessage(r *http.Request) (tasklinks.MessageIdentity, *apiwire.HTTPError) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		return tasklinks.MessageIdentity{}, apiwire.NewHTTPError(http.StatusBadRequest, "invalid_message_id", "Message ID must be a positive integer")
	}
	message, err := s.getMessage(r.Context(), id)
	switch {
	case errors.Is(err, store.ErrMessageNotFound):
		return tasklinks.MessageIdentity{}, apiwire.NewHTTPError(http.StatusNotFound, "not_found", "Message not found")
	case errors.Is(err, context.DeadlineExceeded):
		return tasklinks.MessageIdentity{}, apiwire.NewHTTPError(http.StatusServiceUnavailable, "query_timeout",
			"the query exceeded the server time limit; narrow the query and retry")
	case errors.Is(err, context.Canceled):
		return tasklinks.MessageIdentity{}, apiwire.NewHTTPError(http.StatusServiceUnavailable, "query_canceled",
			"the query was canceled before it completed")
	case err != nil:
		s.logger.Error("failed to load message for task links", "id", id, "error", err)
		return tasklinks.MessageIdentity{}, apiwire.NewHTTPError(http.StatusInternalServerError, "internal_error", "Failed to retrieve message")
	}
	if !store.IsEmailMessageType(message.MessageType) {
		return tasklinks.MessageIdentity{}, apiwire.NewHTTPError(http.StatusUnprocessableEntity, "email_required", "Task links are available only for concrete email rows")
	}
	identity, err := s.taskIdentityResolver(r.Context(), message)
	if err != nil {
		return tasklinks.MessageIdentity{}, apiwire.NewHTTPError(http.StatusServiceUnavailable, "identity_unavailable", "Archive identity is unavailable")
	}
	return identity, nil
}

func (s *Server) resolveTaskMessageIdentity(ctx context.Context, message *APIMessage) (tasklinks.MessageIdentity, error) {
	archive, ok := s.store.(ArchiveIdentifier)
	if !ok {
		return tasklinks.MessageIdentity{}, errors.New("archive identity unavailable")
	}
	uid, err := archive.ArchiveUIDContext(ctx)
	if err != nil {
		return tasklinks.MessageIdentity{}, err
	}
	sources, ok := s.store.(SourceStatusStore)
	if !ok {
		return tasklinks.MessageIdentity{}, errors.New("source identity unavailable")
	}
	all, err := sources.ListSources("")
	if err != nil {
		return tasklinks.MessageIdentity{}, err
	}
	var sourceType, identifier string
	for _, source := range all {
		if source.ID == message.SourceID {
			sourceType, identifier = source.SourceType, source.Identifier
			break
		}
	}
	if sourceType == "" {
		return tasklinks.MessageIdentity{}, fmt.Errorf("source %d not found", message.SourceID)
	}
	return tasklinks.MessageIdentity{ArchiveUID: uid, ArchiveRevision: store.ArchiveRevisionV1, MessageID: message.ID, ConversationID: message.ConversationID,
		Subject: message.Subject, From: message.From, SentAt: message.SentAt, SourceType: sourceType,
		SourceIdentifier: identifier, SourceMessageID: message.SourceMessageID}, nil
}
