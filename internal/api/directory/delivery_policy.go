package directory

import (
	"context"
	"errors"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/store"
)

const deliveryPolicyActor = "owner"

type deliveryPolicyStore interface {
	GetDeliveryPolicyContext(ctx context.Context, query store.DeliveryPolicyQuery) (*store.DeliveryPolicyState, error)
	SetDeliveryPolicyContext(ctx context.Context, write store.DeliveryPolicyWrite) (*store.DeliveryPolicyReceipt, error)
	ClearDeliveryPolicyContext(ctx context.Context, write store.DeliveryPolicyWrite) (*store.DeliveryPolicyReceipt, error)
}

func (resolve Routes) RegisterDeliveryPolicyRoutes(api huma.API) {
	read := apiwire.NewOperation("getDeliveryPolicy", http.MethodPost, "/people/delivery-policy/read", "Inspect a delivery policy")
	read.Description = "Choose exactly one of person_uid (optionally with a saved email endpoint), source_id or an exact lowercase ASCII domain. Returns stored and effective policy, inheritance source, reason and revision. Person and address reads exclude account rules. Pass that revision as expected_revision on a write."
	read.RequestBody = apiwire.JSONRequestBodyFor[store.DeliveryPolicyQuery](api)
	read.Responses = apiwire.JSONResponsesFor[store.DeliveryPolicyState](api)
	apiwire.AddErrorResponses(api, read.Responses, http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusServiceUnavailable)
	apiwire.RegisterRawRoute(api, read, resolve.bind((*Handler).handleDeliveryPolicyRead))

	write := apiwire.NewOperation("writeDeliveryPolicy", http.MethodPost, "/people/delivery-policy/write", "Set or clear a delivery policy")
	write.Description = "Owner only. Use the same single target as getDeliveryPolicy. Set draft_only or send_allowed, or clear an override with clear=true. Only source_id accepts off, which blocks all sending on that account. Requires expected_revision from getDeliveryPolicy and a reason. Person and address receipts exclude account rules. Approving the person-wide default requires scope_acknowledgement person_all_routes."
	write.RequestBody = apiwire.JSONRequestBodyFor[store.DeliveryPolicyWrite](api)
	write.Responses = apiwire.JSONResponsesFor[store.DeliveryPolicyReceipt](api)
	apiwire.AddErrorResponses(api, write.Responses, http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusConflict, http.StatusServiceUnavailable)
	apiwire.RegisterRawRoute(api, write, resolve.bind((*Handler).handleDeliveryPolicyWrite))
}

func decodeDeliveryPolicyRequest(w http.ResponseWriter, r *http.Request, target any) bool {
	fields, ok := apiwire.DecodeEntityRequestFields(w, r, target, "delivery policy")
	if !ok {
		return false
	}
	if endpoint := fields["endpoint"]; !store.HasOneDeliveryTarget(fields) || string(endpoint) == `""` || string(endpoint) == "null" {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_policy", "Choose one delivery policy target and omit endpoint unless giving a saved address")
		return false
	}
	return true
}

func (s *Handler) handleDeliveryPolicyRead(w http.ResponseWriter, r *http.Request) {
	policies, ok := s.Store.(deliveryPolicyStore)
	if !ok {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "delivery_policy_unavailable", "Delivery policy storage unavailable")
		return
	}
	var query store.DeliveryPolicyQuery
	if !decodeDeliveryPolicyRequest(w, r, &query) {
		return
	}
	state, err := policies.GetDeliveryPolicyContext(r.Context(), query)
	if err != nil {
		s.writeDeliveryPolicyError(w, err)
		return
	}
	apiwire.WriteJSON(w, http.StatusOK, state)
}

func (s *Handler) handleDeliveryPolicyWrite(w http.ResponseWriter, r *http.Request) {
	policies, ok := s.Store.(deliveryPolicyStore)
	if !ok {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "delivery_policy_unavailable", "Delivery policy storage unavailable")
		return
	}
	var request store.DeliveryPolicyWrite
	if !decodeDeliveryPolicyRequest(w, r, &request) {
		return
	}
	// Owner-authenticated route; caller cannot spoof the audit actor.
	request.Actor = deliveryPolicyActor
	var receipt *store.DeliveryPolicyReceipt
	var err error
	if request.Clear {
		receipt, err = policies.ClearDeliveryPolicyContext(r.Context(), request)
	} else {
		receipt, err = policies.SetDeliveryPolicyContext(r.Context(), request)
	}
	if err != nil {
		s.writeDeliveryPolicyError(w, err)
		return
	}
	apiwire.WriteJSON(w, http.StatusOK, receipt)
}

func (s *Handler) writeDeliveryPolicyError(w http.ResponseWriter, err error) {
	status := http.StatusServiceUnavailable
	switch {
	case errors.Is(err, store.ErrDeliveryPolicyInvalid):
		status = http.StatusBadRequest
	case errors.Is(err, store.ErrDeliveryPersonUnknown), errors.Is(err, store.ErrSourceNotFound):
		status = http.StatusNotFound
	case errors.Is(err, store.ErrDeliveryPolicyRevisionConflict):
		status = http.StatusConflict
	}
	message := "Delivery policy unavailable"
	if status != http.StatusServiceUnavailable {
		message = err.Error()
	}
	apiwire.WriteError(w, status, store.DeliveryErrorCode(err), message)
}
