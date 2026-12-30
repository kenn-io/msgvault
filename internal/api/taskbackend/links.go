package taskbackend

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/taskclient"
	"go.kenn.io/msgvault/internal/tasklinks"
)

const (
	MaxTaskLinkRequestBytes  = 64 << 10
	MaxTaskSearchQueryLength = 256
)

type TaskLinkMutationRequest struct {
	TaskID      string   `json:"task_id,omitempty" doc:"Existing task to link; omit to create a task"`
	Title       string   `json:"title,omitempty"`
	Description string   `json:"description,omitempty"`
	Priority    string   `json:"priority,omitempty"`
	Labels      []string `json:"labels,omitempty"`
	AddedAt     string   `json:"added_at" doc:"Browser-generated retry-stable RFC3339 timestamp for the outbound mail link"`
}

type TaskLinkTask struct {
	ID       string `json:"id"`
	Project  string `json:"project"`
	Title    string `json:"title"`
	Revision string `json:"revision,omitempty"`
}

type TaskLinkMutationResponse struct {
	Task TaskLinkTask `json:"task"`
}

type TaskLinkOutboundMetadata struct {
	ArchiveUID       string `json:"archive_uid"`
	MessageID        int64  `json:"message_id"`
	ConversationID   int64  `json:"conversation_id"`
	Subject          string `json:"subject"`
	From             string `json:"from"`
	SentAt           string `json:"sent_at"`
	SourceType       string `json:"source_type"`
	SourceIdentifier string `json:"source_identifier"`
	SourceMessageID  string `json:"source_message_id"`
}

type TaskLinkLookupResponse struct {
	tasklinks.IndexStatus

	Tasks            []tasklinks.TaskSummary  `json:"tasks"`
	OutboundMetadata TaskLinkOutboundMetadata `json:"outbound_metadata"`
}

type TaskSearchResponse struct {
	Truncated bool                    `json:"truncated" doc:"More tasks matched than were returned"`
	Tasks     []tasklinks.TaskSummary `json:"tasks"`
}

type LinkOperations interface {
	Create(ctx context.Context, key string, create taskclient.TaskCreate, identity tasklinks.MessageIdentity, addedAt time.Time) (taskclient.Task, error)
	Link(ctx context.Context, taskID string, identity tasklinks.MessageIdentity, addedAt time.Time) (taskclient.Task, error)
	Unlink(ctx context.Context, taskID string, identity tasklinks.MessageIdentity) (taskclient.Task, error)
	Lookup(ctx context.Context, identity tasklinks.MessageIdentity) tasklinks.LookupResult
	Search(ctx context.Context, query string) ([]tasklinks.TaskSummary, bool, error)
}

// LinkHandler serves task requests against the archive selected by the server.
type LinkHandler struct {
	Operations LinkOperations
	Message    func(*http.Request) (tasklinks.MessageIdentity, *apiwire.HTTPError)
}

func (h LinkHandler) CreateOrLinkMessageTask(w http.ResponseWriter, r *http.Request) {
	browserRequestID := strings.TrimSpace(r.Header.Get("X-Request-ID"))
	if browserRequestID == "" {
		apiwire.WriteError(w, http.StatusBadRequest, "request_id_required", "X-Request-Id is required")
		return
	}
	identity, httpErr := h.Message(r)
	if httpErr != nil {
		apiwire.WriteHTTPError(w, httpErr)
		return
	}
	if h.Operations == nil {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "task_integration_unavailable", "Task integration is unavailable")
		return
	}
	var request TaskLinkMutationRequest
	r.Body = http.MaxBytesReader(w, r.Body, MaxTaskLinkRequestBytes)
	decoder := jsontext.NewDecoder(r.Body, json.RejectUnknownMembers(true))

	if err := json.UnmarshalDecode(decoder, &request); err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			apiwire.WriteError(w, http.StatusRequestEntityTooLarge, "request_too_large", "Task request is too large")
			return
		}
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_request", "Invalid task request")
		return
	}
	if err := json.UnmarshalDecode(decoder, &struct{}{}); !errors.Is(err, io.EOF) {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_request", "Task request must contain exactly one JSON value")
		return
	}
	addedAt, err := time.Parse(time.RFC3339, request.AddedAt)
	if err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "added_at_required", "added_at must be an RFC3339 timestamp")
		return
	}
	var task taskclient.Task
	if request.TaskID != "" {
		task, err = h.Operations.Link(r.Context(), request.TaskID, identity, addedAt)
	} else {
		if strings.TrimSpace(request.Title) == "" {
			apiwire.WriteError(w, http.StatusBadRequest, "title_required", "Task title is required")
			return
		}
		key := taskIdempotencyKey(browserRequestID, identity)
		task, err = h.Operations.Create(r.Context(), key, taskclient.TaskCreate{Title: request.Title, Notes: request.Description, Priority: request.Priority, Labels: request.Labels}, identity, addedAt)
	}
	if err != nil {
		writeTaskLinkError(w, err)
		return
	}
	apiwire.WriteJSON(w, http.StatusCreated, TaskLinkMutationResponse{Task: publicTask(task)})
}

func (h LinkHandler) ListMessageTasks(w http.ResponseWriter, r *http.Request) {
	identity, httpErr := h.Message(r)
	if httpErr != nil {
		apiwire.WriteHTTPError(w, httpErr)
		return
	}
	if h.Operations == nil {
		apiwire.WriteJSON(w, http.StatusOK, taskLinkLookupResponse(identity, tasklinks.LookupResult{State: tasklinks.StateUnavailable, Complete: false, Reason: tasklinks.ReasonUnavailable, Tasks: []tasklinks.TaskSummary{}}))
		return
	}
	apiwire.WriteJSON(w, http.StatusOK, taskLinkLookupResponse(identity, h.Operations.Lookup(r.Context(), identity)))
}

func taskLinkLookupResponse(identity tasklinks.MessageIdentity, result tasklinks.LookupResult) TaskLinkLookupResponse {
	metadata := tasklinks.NewMailLink(identity, time.Time{})
	return TaskLinkLookupResponse{IndexStatus: result.IndexStatus, Tasks: result.Tasks, OutboundMetadata: TaskLinkOutboundMetadata{
		ArchiveUID: metadata.ArchiveUID, MessageID: metadata.MessageID, ConversationID: metadata.ConversationID,
		Subject: metadata.Subject, From: metadata.From, SentAt: metadata.SentAt,
		SourceType: metadata.SourceType, SourceIdentifier: metadata.SourceIdentifier, SourceMessageID: metadata.SourceMessageID,
	}}
}

func (h LinkHandler) SearchIntegrationTasks(w http.ResponseWriter, r *http.Request) {
	if h.Operations == nil {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "task_integration_unavailable", "Task integration is unavailable")
		return
	}
	query := strings.TrimSpace(r.URL.Query().Get("q"))
	if len(query) > MaxTaskSearchQueryLength {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_query", "Task search query must be at most 256 bytes")
		return
	}
	tasks, truncated, err := h.Operations.Search(r.Context(), query)
	if err != nil {
		writeTaskLinkError(w, err)
		return
	}
	if tasks == nil {
		tasks = []tasklinks.TaskSummary{}
	}
	apiwire.WriteJSON(w, http.StatusOK, TaskSearchResponse{Tasks: tasks, Truncated: truncated})
}

func (h LinkHandler) UnlinkMessageTask(w http.ResponseWriter, r *http.Request) {
	identity, httpErr := h.Message(r)
	if httpErr != nil {
		apiwire.WriteHTTPError(w, httpErr)
		return
	}
	if h.Operations == nil {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "task_integration_unavailable", "Task integration is unavailable")
		return
	}
	taskID := r.PathValue("task_id")
	if taskID == "" {
		apiwire.WriteError(w, http.StatusBadRequest, "task_id_required", "Task ID is required")
		return
	}
	task, err := h.Operations.Unlink(r.Context(), taskID, identity)
	if err != nil {
		writeTaskLinkError(w, err)
		return
	}
	apiwire.WriteJSON(w, http.StatusOK, TaskLinkMutationResponse{Task: publicTask(task)})
}

func taskIdempotencyKey(requestID string, identity tasklinks.MessageIdentity) string {
	material := fmt.Sprintf("%s\x00%s\x00%s\x00%s\x00%s\x00%d", requestID, identity.ArchiveUID, identity.SourceType, identity.SourceIdentifier, identity.SourceMessageID, identity.MessageID)
	digest := sha256.Sum256([]byte(material))
	return "msgvault-" + hex.EncodeToString(digest[:])
}

func publicTask(task taskclient.Task) TaskLinkTask {
	return TaskLinkTask{ID: task.ID, Project: task.Project, Title: task.Title, Revision: task.Revision}
}

func writeTaskLinkError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, taskclient.ErrConflict):
		apiwire.WriteError(w, http.StatusConflict, "revision_conflict", "Task changed again; retry the operation")
	case errors.Is(err, taskclient.ErrAuthenticationRequired):
		apiwire.WriteError(w, http.StatusUnauthorized, "authentication_required", "Task service authentication is required")
	case errors.Is(err, taskclient.ErrIncompatible):
		apiwire.WriteError(w, http.StatusServiceUnavailable, "task_integration_incompatible", "Task service is incompatible")
	case errors.Is(err, taskclient.ErrRequestRejected):
		apiwire.WriteError(w, http.StatusUnprocessableEntity, "task_request_rejected", "The task service rejected this request; correct the request and retry")
	case errors.Is(err, tasklinks.ErrUnsafeMailLinks):
		apiwire.WriteError(w, http.StatusConflict, "unsafe_task_metadata", "Existing task metadata cannot be updated safely")
	default:
		apiwire.WriteError(w, http.StatusServiceUnavailable, "task_integration_unavailable", "Task service is unavailable")
	}
}
