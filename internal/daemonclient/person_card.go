package daemonclient

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"time"

	"go.kenn.io/msgvault/internal/personcard"
	apiclient "go.kenn.io/msgvault/pkg/client"
	"go.kenn.io/msgvault/pkg/client/generated"
)

// GetPersonCard reads an owner-only person card projection from the daemon
// without mutating profile data, archive state, or any external service.
func (c *Client) GetPersonCard(
	ctx context.Context,
	ref string,
	opts personcard.Options,
) (personcard.PersonCardResult, error) {
	query := &generated.GetPersonCardQuery{}
	if !opts.AsOf.IsZero() {
		value := opts.AsOf.UTC().Format(time.RFC3339)
		query.AsOf = &value
	}
	if opts.MaxItems != 0 {
		value := int64(opts.MaxItems)
		query.MaxItems = &value
	}
	if opts.MaxBytes != 0 {
		value := int64(opts.MaxBytes)
		query.MaxBytes = &value
	}
	if opts.Format != "" {
		value := generated.GetPersonCardQueryFormat(opts.Format)
		query.Format = &value
	}
	resp, err := APIResponse(c, func(client *apiclient.Client) (*generated.GetPersonCardResp, error) {
		return client.GetPersonCardWithResponse(ctx, &generated.GetPersonCardRequestOptions{
			PathParams: &generated.GetPersonCardPath{Ref: ref},
			Query:      query,
		})
	})
	if err != nil {
		return personcard.PersonCardResult{}, err
	}
	if resp.JSON200 == nil {
		return personcard.PersonCardResult{}, errors.New("get person card: empty response")
	}
	var result personcard.PersonCardResult
	if err := json.Unmarshal(resp.Body, &result); err != nil {
		return personcard.PersonCardResult{}, fmt.Errorf("decode person card: %w", err)
	}
	return result, nil
}
