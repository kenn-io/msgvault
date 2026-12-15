package daemonclient

import (
	"context"
	"encoding/json/v2"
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
	var result store.TriageFeedback
	if err := json.Unmarshal(resp.Body, &result); err != nil {
		return nil, err
	}
	return &result, nil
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
	var result store.TriageExclusions
	if err := json.Unmarshal(resp.Body, &result); err != nil {
		return nil, err
	}
	return &result, nil
}

func (c *Client) RemoveTriageExclusion(ctx context.Context, id int64) error {
	_, err := APIResponseWithStatuses(c, []int{http.StatusNoContent}, func(api *apiclient.Client) (*generated.RemoveTriageExclusionResp, error) {
		return api.RemoveTriageExclusionWithResponse(ctx, &generated.RemoveTriageExclusionRequestOptions{
			PathParams: &generated.RemoveTriageExclusionPath{ID: id},
		})
	})
	return err
}
