package api

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"slices"

	"go.kenn.io/msgvault/internal/agentgrant"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/apiprotocol"
)

const (
	DraftReply   = "draft-reply"
	DraftCompose = "draft-compose"
	DraftForward = "draft-forward"
	DraftGet     = "draft-get"
	DraftEdit    = "draft-edit"
	DraftDelete  = "draft-delete"
	DraftRecover = "draft-recover"
	DraftSendAs  = "draft-send-as"
)

type DraftRunner interface {
	RunDraft(ctx context.Context, req apiprotocol.DraftRequest, grant *agentgrant.Grant, emit func(CLIRunEvent) error) error
}

func delegatedDraftAdmitted(operation string, grant *agentgrant.Grant) bool {
	if grant == nil {
		return false
	}
	switch operation {
	case DraftReply, DraftCompose:
		return grant.HasPermission(agentgrant.PermissionDraftCreate)
	case DraftRecover:
		return grant.HasPermission(agentgrant.PermissionDraftEdit) || grant.HasPermission(agentgrant.PermissionDraftDelete)
	}
	return slices.ContainsFunc(DraftLifecyclePermissions(operation), grant.HasPermission)
}

func (s *Server) handleDraft(w http.ResponseWriter, r *http.Request) {
	var req apiprotocol.DraftRequest
	if err := json.UnmarshalRead(http.MaxBytesReader(w, r.Body, cliRunGateInspectionMaxBytes), &req, json.RejectUnknownMembers(true)); err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_request", "invalid JSON request body")
		return
	}
	auth := s.requestAuthentication(r)
	if auth.Mode == AuthModeDelegated && !delegatedDraftAdmitted(req.Operation, auth.Grant) {
		apiwire.WriteError(w, http.StatusBadRequest, "command_not_allowed", "command is not allowed through the daemon CLI runner")
		return
	}
	runner, ok := s.store.(DraftRunner)
	if !ok {
		apiwire.WriteHTTPError(w, cliStoreUnavailableError())
		return
	}
	emit := newCLINDJSONEventWriter[CLIRunEvent](w)
	last := CLIRunEvent{Type: cliStreamEventTypeComplete}
	if err := runner.RunDraft(s.WithPublishedVectorConfig(r.Context()), req, auth.Grant, emit); err != nil {
		if coded, ok := errors.AsType[*CLIRunCodedError](err); ok {
			s.logger.Error("draft failed", "error_code", coded.Code, "cause", coded.Err)
		}
		last = CLIRunEvent{Type: cliStreamEventTypeError, Error: err.Error()}
	}
	if err := emit(last); err != nil {
		s.logger.Error("failed to stream draft result", "error", err)
	}
}

// DraftLifecyclePermissions lists the grant permissions that authorize a
// delegated draft-get, draft-edit, or draft-delete. Any listed permission
// admits the command; the daemon then requires it on the draft's source.
func DraftLifecyclePermissions(command string) []agentgrant.Permission {
	switch command {
	case DraftGet:
		return []agentgrant.Permission{
			agentgrant.PermissionDraftCreate,
			agentgrant.PermissionDraftEdit,
			agentgrant.PermissionDraftDelete,
		}
	case DraftEdit:
		return []agentgrant.Permission{agentgrant.PermissionDraftEdit}
	case DraftDelete:
		return []agentgrant.Permission{agentgrant.PermissionDraftDelete}
	default:
		return nil
	}
}
