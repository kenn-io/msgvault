package api

import (
	"errors"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/loops"
)

// CommitmentPromise cites the exact runes of one promise in the archived body.
type CommitmentPromise struct {
	Summary string  `json:"summary"`
	Quote   string  `json:"quote"`
	Start   int64   `json:"start" doc:"Rune offset of the quote in the message text"`
	End     int64   `json:"end"`
	DueOn   *string `json:"due_on,omitempty" doc:"Set only when the quote states the date"`
}

// LoopCommitment is one message with open promises.
type LoopCommitment struct {
	ID           string              `json:"id" doc:"The ID to pass to the decision route, for example c12. A decision covers every promise in the message."`
	MessageID    int64               `json:"message_id"`
	Direction    string              `json:"direction" enum:"owed_by,owed_to" doc:"owed_by is a promise you made; owed_to is one made to you"`
	Counterparty LoopCounterparty    `json:"counterparty"`
	PromisedAt   time.Time           `json:"promised_at"`
	Overdue      bool                `json:"overdue"`
	Promises     []CommitmentPromise `json:"promises"`
}

type CommitmentDecisionRequest struct {
	State string     `json:"state" doc:"open, done, or snoozed"`
	Until *time.Time `json:"until,omitempty" doc:"Required when state is snoozed, and must be in the future"`
}

type CommitmentDecisionResponse struct {
	ID           string     `json:"id"`
	State        string     `json:"state" doc:"open, done, or snoozed"`
	SnoozedUntil *time.Time `json:"snoozed_until,omitempty"`
}

func loopCommitments(commitments []loops.Commitment) []LoopCommitment {
	var response []LoopCommitment
	for _, c := range commitments {
		item := LoopCommitment{
			ID: loops.FormatCommitmentID(c.MessageID), MessageID: c.MessageID, Direction: c.Direction,
			Counterparty: loopCounterparty(c.Counterparty),
			PromisedAt:   c.PromisedAt.UTC(), Overdue: c.Overdue,
			Promises: make([]CommitmentPromise, len(c.Promises)),
		}
		for i, p := range c.Promises {
			item.Promises[i] = CommitmentPromise(p)
		}
		response = append(response, item)
	}
	return response
}

func registerCommitmentDecision(api huma.API) {
	op := rawAPIV1Operation("setCommitmentDecision", http.MethodPost, "/loops/commitments/{commitment_id}/decision", "Mark a message's promises done, snoozed, or open")
	op.Errors = []int{400, 401, 403, 404, 413, 415, 500, 503}
	op.Parameters = []*huma.Param{apiwire.PathStringParam("commitment_id", "The commitment ID, for example c12")}
	op.RequestBody = apiwire.JSONRequestBodyFor[CommitmentDecisionRequest](api)
	op.Responses = apiwire.JSONResponsesFor[CommitmentDecisionResponse](api)
	apiwire.AddErrorResponses(api, op.Responses, op.Errors...)
	apiwire.RegisterRawRoute(api, op, withServer((*Server).handleCommitmentDecision))
}

func (s *Server) handleCommitmentDecision(w http.ResponseWriter, r *http.Request) {
	loopStore, ok := s.loopStore(w)
	if !ok {
		return
	}
	id, err := loops.ParseCommitmentID(r.PathValue("commitment_id"))
	if err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	var request CommitmentDecisionRequest
	if !apiwire.DecodeEntityRequest(w, r, &request, "commitment decision") {
		return
	}
	err = loops.DecideCommitment(r.Context(), loopStore, id, request.State, request.Until, s.clockNow())
	switch {
	case errors.Is(err, loops.ErrInvalidCommitmentDecision):
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_request", err.Error())
	case errors.Is(err, loops.ErrDecisionNotFound):
		apiwire.WriteError(w, http.StatusNotFound, "commitment_not_found", "Commitment not found")
	case err != nil:
		apiwire.WriteError(w, http.StatusInternalServerError, "internal_error", "Failed to update the commitment")
	default:
		w.Header().Set("Cache-Control", "no-store")
		apiwire.WriteJSON(w, http.StatusOK, CommitmentDecisionResponse{
			ID: loops.FormatCommitmentID(id), State: request.State, SnoozedUntil: request.Until,
		})
	}
}
