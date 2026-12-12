package daemonclient

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	apiclient "go.kenn.io/msgvault/pkg/client"
	"go.kenn.io/msgvault/pkg/client/generated"
)

// IssueAgentToken creates a restricted agent grant and returns its one-time secret.
func (c *Client) IssueAgentToken(
	ctx context.Context,
	label string,
	permissions []string,
	sourceIDs []int64,
	senderSelections, incomingSenders map[int64][]string,
	expires time.Time,
) (*generated.AgentTokenIssueResponse, error) {
	encodedIncomingSenders := make(map[string][]string, len(incomingSenders))
	for sourceID, values := range incomingSenders {
		encodedIncomingSenders[strconv.FormatInt(sourceID, 10)] = append([]string(nil), values...)
	}
	encodedSelections := make(map[string][]string, len(senderSelections))
	for sourceID, values := range senderSelections {
		encodedSelections[strconv.FormatInt(sourceID, 10)] = append([]string(nil), values...)
	}
	var expiresAt *time.Time
	if !expires.IsZero() {
		expiresAt = &expires
	}
	resp, err := APIResponseWithStatuses(c, []int{http.StatusCreated}, func(client *apiclient.Client) (*generated.IssueAgentTokenResp, error) {
		return client.IssueAgentTokenWithResponse(ctx, &generated.IssueAgentTokenRequestOptions{
			Body: &generated.IssueAgentTokenBody{
				Label: label, Permissions: permissions, SourceIds: sourceIDs,
				ExpiresAt:        expiresAt,
				SenderSelections: encodedSelections,
				IncomingSenders:  encodedIncomingSenders,
			},
		})
	})
	if err != nil {
		return nil, err
	}
	if resp.JSON201 == nil || resp.JSON201.Secret == "" {
		return nil, errors.New("issue agent token: response missing secret")
	}
	return resp.JSON201, nil
}

// ListAgentTokens returns all grant metadata, including expired grants, without secrets.
func (c *Client) ListAgentTokens(ctx context.Context) ([]generated.AgentTokenView, error) {
	resp, err := APIResponse(c, func(client *apiclient.Client) (*generated.ListAgentTokensResp, error) {
		return client.ListAgentTokensWithResponse(ctx)
	})
	if err != nil {
		return nil, err
	}
	return resp.JSON200.Tokens, nil
}

// RevokeAgentToken deletes a grant by ID, whether or not it exists.
func (c *Client) RevokeAgentToken(ctx context.Context, id string) error {
	_, err := APIResponseWithStatuses(c, []int{http.StatusNoContent}, func(client *apiclient.Client) (*generated.RevokeAgentTokenResp, error) {
		return client.RevokeAgentTokenWithResponse(ctx, &generated.RevokeAgentTokenRequestOptions{
			PathParams: &generated.RevokeAgentTokenPath{ID: id},
		})
	})
	return err
}

// AgentTokenSelf returns the grant behind the client's agent token.
func (c *Client) AgentTokenSelf(ctx context.Context) (*generated.AgentTokenView, error) {
	resp, err := APIResponse(c, func(client *apiclient.Client) (*generated.GetAgentTokenSelfResp, error) {
		return client.GetAgentTokenSelfWithResponse(ctx)
	})
	if err != nil {
		return nil, err
	}
	return resp.JSON200, nil
}
