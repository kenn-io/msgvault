package daemonclient

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"go.kenn.io/msgvault/internal/operations"
	apiclient "go.kenn.io/msgvault/pkg/client"
	"go.kenn.io/msgvault/pkg/client/generated"
)

// PersonMergeContext contains the two exact profile revisions required by the
// merge route. A caller must use these ETags without rewriting them.
type PersonMergeContext struct {
	Survivor     generated.Person `json:"survivor"`
	SurvivorETag string           `json:"survivor_etag"`
	Absorbed     generated.Person `json:"absorbed"`
	AbsorbedETag string           `json:"absorbed_etag"`
}

func (c *Client) GetPersonMergeContext(ctx context.Context, survivorID, absorbedID int64) (*PersonMergeContext, error) {
	read := func(id int64) (*generated.GetPersonProfileResp, error) {
		return APIResponse(c, func(api *apiclient.Client) (*generated.GetPersonProfileResp, error) {
			return api.GetPersonProfileWithResponse(ctx, &generated.GetPersonProfileRequestOptions{PathParams: &generated.GetPersonProfilePath{ID: id}})
		})
	}
	survivor, err := read(survivorID)
	if err != nil {
		return nil, err
	}
	absorbed, err := read(absorbedID)
	if err != nil {
		return nil, err
	}
	if survivor.JSON200 == nil || survivor.Headers200 == nil || absorbed.JSON200 == nil || absorbed.Headers200 == nil {
		return nil, errors.New("person merge context response was incomplete")
	}
	return &PersonMergeContext{Survivor: *survivor.JSON200, SurvivorETag: survivor.Headers200.ETag,
		Absorbed: *absorbed.JSON200, AbsorbedETag: absorbed.Headers200.ETag}, nil
}

func (c *Client) MergePerson(ctx context.Context, survivorID, absorbedID int64, survivorETag, absorbedETag, key string) (*generated.PersonMergeResult, error) {
	response, err := APIResponse(c, func(api *apiclient.Client) (*generated.MergePersonsResp, error) {
		return api.MergePersonsWithResponse(ctx, &generated.MergePersonsRequestOptions{
			PathParams: &generated.MergePersonsPath{ID: survivorID},
			Body:       &generated.MergePersonsBody{AbsorbedPersonID: absorbedID},
			Header:     &generated.MergePersonsHeaders{IfMatch: survivorETag + ", " + absorbedETag, IdempotencyKey: key},
		})
	})
	if err != nil {
		return nil, err
	}
	if response.JSON200 == nil {
		return nil, errors.New("person merge response was empty")
	}
	return response.JSON200, nil
}

func (c *Client) GetCardDAVPublication(ctx context.Context, id int64) (*generated.CardDAVPublicationResponse, error) {
	response, err := APIResponse(c, func(api *apiclient.Client) (*generated.GetCardDAVPublicationResp, error) {
		return api.GetCardDAVPublicationWithResponse(ctx, &generated.GetCardDAVPublicationRequestOptions{PathParams: &generated.GetCardDAVPublicationPath{PersonID: id}})
	})
	if err != nil {
		return nil, err
	}
	if response.JSON200 == nil {
		return nil, errors.New("CardDAV publication response was empty")
	}
	return response.JSON200, nil
}

func (c *Client) PreviewCardDAVPublication(ctx context.Context, id int64) (*generated.CardDAVPublicationPreviewResponse, error) {
	response, err := APIResponse(c, func(api *apiclient.Client) (*generated.PreviewCardDAVPublicationResp, error) {
		return api.PreviewCardDAVPublicationWithResponse(ctx, &generated.PreviewCardDAVPublicationRequestOptions{PathParams: &generated.PreviewCardDAVPublicationPath{PersonID: id}})
	})
	if err != nil {
		return nil, err
	}
	if response.JSON200 == nil {
		return nil, errors.New("CardDAV preview response was empty")
	}
	return response.JSON200, nil
}

func (c *Client) ApproveCardDAVPublication(ctx context.Context, id int64, token string) (*generated.CardDAVPublicationResponse, error) {
	response, err := APIResponse(c, func(api *apiclient.Client) (*generated.ApproveCardDAVPublicationResp, error) {
		return api.ApproveCardDAVPublicationWithResponse(ctx, &generated.ApproveCardDAVPublicationRequestOptions{
			PathParams: &generated.ApproveCardDAVPublicationPath{PersonID: id},
			Body:       &generated.ApproveCardDAVPublicationBody{ApprovalToken: token},
		})
	})
	if err != nil {
		return nil, err
	}
	if response.JSON200 == nil {
		return nil, errors.New("CardDAV approval response was empty")
	}
	return response.JSON200, nil
}

// SupportsCardDAVSelector is false without a discovery-backed wrapper.
func (c *Client) SupportsCardDAVSelector() bool { return false }

// SyncCardDAV synchronizes the selected connection, or all if nil.
func (c *Client) SyncCardDAV(ctx context.Context, full bool, connection *string) (*generated.SyncResult, error) {
	response, err := APIResponse(c, func(api *apiclient.Client) (*generated.SyncCardDAVResp, error) {
		return api.SyncCardDAVWithResponse(ctx, &generated.SyncCardDAVRequestOptions{Body: &generated.SyncCardDAVBody{Full: &full, Connection: connection}})
	})
	if err != nil {
		return nil, err
	}
	if response.JSON200 == nil {
		return nil, errors.New("CardDAV sync response was empty")
	}
	return response.JSON200, nil
}

// GetCardDAVSyncStatus reads the selected connection, or the aggregate if nil.
func (c *Client) GetCardDAVSyncStatus(ctx context.Context, connection *string) (*generated.CardDAVStatusResponse, error) {
	response, err := APIResponse(c, func(api *apiclient.Client) (*generated.GetCardDAVStatusResp, error) {
		return api.GetCardDAVStatusWithResponse(ctx, &generated.GetCardDAVStatusRequestOptions{Query: &generated.GetCardDAVStatusQuery{Connection: connection}})
	})
	if err != nil {
		return nil, err
	}
	if response.JSON200 == nil {
		return nil, errors.New("CardDAV status response was empty")
	}
	return response.JSON200, nil
}

// SafeMCPErrorForPerson is SafeMCPError, except that a contact over Outlook's
// limit names personID, which the caller validated.
func SafeMCPErrorForPerson(err error, personID int64) error {
	if apiErr, ok := errors.AsType[*APIError](err); ok && apiErr.Code == "microsoft_contact_too_large" {
		return fmt.Errorf("daemon request failed (%d, %s): %s", apiErr.Status, apiErr.Code, operations.MicrosoftContactTooLargeMessage(personID))
	}
	return SafeMCPError(err)
}

// SafeMCPError keeps daemon-provided prose out of MCP tool errors: upstream
// failure details can include private contact data. The stable code and HTTP
// status still identify conflicts and blockers.
func SafeMCPError(err error) error {
	if local, ok := errors.AsType[*LocalDaemonUnavailableError](err); ok {
		return local
	}
	if _, ok := errors.AsType[*OperationInProgressError](err); ok {
		return fmt.Errorf("daemon request failed (%d, %s)", http.StatusServiceUnavailable, operationInProgressCode)
	}
	if apiErr, ok := errors.AsType[*APIError](err); ok {
		switch apiErr.Code {
		case "invalid_triage_feedback":
			return errors.New("invalid_triage_feedback: provide an exact identifier type and value, or a reconfirm_id alone")
		case "invalid_triage_category":
			return errors.New("invalid_triage_category: use a shared category of 1–256 bytes without control characters")
		case "unknown_triage_conversation":
			return errors.New("unknown_triage_conversation: use an existing archive conversation ID or omit conversation_id")
		case "invalid_triage_reconfirmation":
			return errors.New("invalid_triage_reconfirmation: choose a non-batch rolled-back ID from list_triage_exclusions and set user_instructed")
		case "exclusion_not_found":
			return errors.New("exclusion_not_found: choose an active ID from list_triage_exclusions")
		case "microsoft_contact_too_large":
			return fmt.Errorf("daemon request failed (%d, %s): %s", apiErr.Status, apiErr.Code, operations.FixedPublicError(operations.PublicErrorMicrosoftContactTooLarge).Message)
		case "person_merge_revision_conflict", "person_merge_idempotency_conflict",
			"invalid_if_match", "invalid_idempotency_key", "if_match_required", "idempotency_key_required",
			"person_profile_not_found", "person_merge_invalid", "person_merge_failed",
			"person_carddav_published", "person_merge_required",
			"carddav_review_stale", "carddav_inference_review_required",
			"carddav_unavailable", "carddav_paused_for_upgrade", "google_authorization_required", "microsoft_authorization_required", "carddav_preview_too_large",
			"carddav_conflict_stale", "carddav_conflict_pending", "carddav_publication_pending",
			"carddav_retry_after", "carddav_upstream_failed", "carddav_storage_failed", "carddav_failed",
			"bad_request", "not_found", "conflict", "invalid_request",
			"consent_required", "credential_unavailable", "scoring_disabled",
			"invalid_config", "feature_unavailable", "scoring_status_unavailable", "history_unavailable",
			"operation_in_progress", "server_busy",
			"identity_matches_unavailable", "invalid_identity_match_state", "review_token_required",
			"invalid_candidate_id", "invalid_participant_id", "invalid_before_id",
			"invalid_limit", "identity_match_state_unavailable", "identity_match_not_found",
			"identity_match_review_stale", "identity_match_not_acceptable",
			"identity_match_already_accepted", "identity_match_already_applied",
			"identity_match_state_changed", "identity_match_endpoint_unsupported",
			"identity_match_failed", "person_binding_conflict",
			"archive_unavailable", "authentication_required", "evidence_changed", "evidence_limit",
			"evidence_unavailable", "evidence_unprocessed", "evidence_unsupported", "idempotency_conflict",
			"invalid_evidence", "invalid_offset", "invalid_ref", "issue_evidence_full", "kata_conflict", "kata_issue_changed", "kata_issue_deleted",
			"kata_issue_not_found", "kata_issue_outside_project", "kata_request_rejected", "kata_unavailable", "person_identity_required",
			"person_identity_unavailable", "quote_ambiguous", "quote_not_found", "ref_required",
			"revision_conflict", "unknown_person", "invalid_policy",
			"detached_endpoint", "ambiguous_endpoint", "scope_acknowledgement_missing",
			"delivery_policy_unavailable",
			"unsupported_issue_evidence", "wrong_project":
			return fmt.Errorf("daemon request failed (%d, %s)", apiErr.Status, apiErr.Code)
		default:
			return fmt.Errorf("daemon request failed (%d)", apiErr.Status)
		}
	}
	return errors.New("daemon request failed")
}
