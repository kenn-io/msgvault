package daemonclient

import (
	"context"
	"errors"
	"net/http"

	"go.kenn.io/msgvault/internal/store"
	apiclient "go.kenn.io/msgvault/pkg/client"
	"go.kenn.io/msgvault/pkg/client/generated"
)

func (c *Client) RecordTriageFeedback(ctx context.Context, in store.TriageFeedbackInput) (*store.TriageFeedback, error) {
	resp, err := APIResponse(c, func(api *apiclient.Client) (*generated.RecordTriageFeedbackResp, error) {
		return api.RecordTriageFeedbackWithResponse(ctx, &generated.RecordTriageFeedbackRequestOptions{
			Body: &generated.RecordTriageFeedbackBody{
				Source: generated.TriageFeedbackInputSource(in.Source), IdentifierType: optionalString(in.IdentifierType),
				Identifier: optionalString(in.Identifier), Category: optionalString(in.Category), ConversationID: in.ConversationID,
				Batch: &in.Batch, Instructed: &in.Instructed, ReconfirmID: in.ReconfirmID,
			},
		})
	})
	if err != nil {
		return nil, err
	}
	if resp.JSON200 == nil || len(resp.Body) == 0 {
		return nil, errors.New("triage feedback response was empty")
	}
	result := triageFeedback(*resp.JSON200)
	return &result, nil
}

func triageFeedback(row generated.TriageFeedback) store.TriageFeedback {
	return store.TriageFeedback{
		ID: row.ID, IdentifierType: row.IdentifierType, Identifier: row.Identifier,
		PersonUID: stringValue(row.PersonUID), Category: row.Category, Source: row.Source,
		ConversationID: row.ConversationID, Batch: row.Batch, Instructed: row.Instructed,
		State: stringValue(row.State), Outcome: row.Outcome, CreatedAt: row.CreatedAt,
		RolledBackAt: row.RolledBackAt, RolledBackBy: row.RolledBackBy,
		ReconfirmsID: row.ReconfirmsID, RolledBackIDs: row.RolledBackIds,
	}
}

func (c *Client) ListTriageExclusions(ctx context.Context, filter store.TriageFilter) (*store.TriageExclusions, error) {
	resp, err := APIResponse(c, func(api *apiclient.Client) (*generated.ListTriageExclusionsResp, error) {
		return api.ListTriageExclusionsWithResponse(ctx, &generated.ListTriageExclusionsRequestOptions{
			Query: &generated.ListTriageExclusionsQuery{
				Category: optionalString(filter.Category), IdentifierType: optionalString(filter.IdentifierType), Identifier: optionalString(filter.Identifier),
			},
		})
	})
	if err != nil {
		return nil, err
	}
	if resp.JSON200 == nil || len(resp.Body) == 0 {
		return nil, errors.New("triage exclusions response was empty")
	}
	result := &store.TriageExclusions{Exclusions: make([]store.TriageFeedback, len(resp.JSON200.Exclusions))}
	for i, row := range resp.JSON200.Exclusions {
		result.Exclusions[i] = triageFeedback(row)
	}
	return result, nil
}

func (c *Client) RemoveTriageExclusion(ctx context.Context, id int64) error {
	_, err := APIResponseWithStatuses(c, []int{http.StatusNoContent}, func(api *apiclient.Client) (*generated.RemoveTriageExclusionResp, error) {
		return api.RemoveTriageExclusionWithResponse(ctx, &generated.RemoveTriageExclusionRequestOptions{
			PathParams: &generated.RemoveTriageExclusionPath{ID: id},
		})
	})
	return err
}
