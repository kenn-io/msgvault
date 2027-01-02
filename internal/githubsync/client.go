// Package githubsync archives threads touched by a GitHub account.
package githubsync

import (
	"context"
	"encoding/json/jsontext"
	"fmt"
	"net/http"
	"time"

	"github.com/google/go-github/v93/github"
	"go.kenn.io/msgvault/internal/jobctx"
)

// requestTimeout bounds one request to GitHub, including its whole reply.
// Without it a server that never answers keeps the sync, and every scheduled
// job after it, waiting.
const requestTimeout = 2 * time.Minute

// Client accesses the GitHub API with the source account's token.
type Client struct {
	api *github.Client
}

// NewClient creates a client authenticated with token.
func NewClient(token string) (*Client, error) {
	return newClient(token, http.DefaultTransport)
}

func newClient(token string, transport http.RoundTripper, opts ...github.ClientOptionsFunc) (*Client, error) {
	allOpts := make([]github.ClientOptionsFunc, 0, len(opts)+2)
	allOpts = append(allOpts,
		github.WithHTTPClient(&http.Client{Timeout: requestTimeout, Transport: transport}),
		github.WithAuthToken(token),
	)
	allOpts = append(allOpts, opts...)
	api, err := github.NewClient(allOpts...)
	if err != nil {
		return nil, fmt.Errorf("create GitHub client: %w", err)
	}
	return &Client{api: api}, nil
}

// getRaw retains the original response for archival and supports validators.
func (c *Client) getRaw(ctx context.Context, path, etag string) (jsontext.Value, string, bool, error) {
	req, err := c.api.NewRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, "", false, fmt.Errorf("create GitHub request: %w", err)
	}
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	var raw jsontext.Value
	response, err := c.api.Do(req, &raw)
	if response != nil && response.StatusCode == http.StatusNotModified {
		return nil, etag, true, nil
	}
	if err != nil {
		return nil, "", false, fmt.Errorf("execute GitHub request: %w", err)
	}
	return raw, response.Header.Get("ETag"), false, nil
}

func (c *Client) eachPage(ctx context.Context, path string, fn func([]jsontext.Value) error) error {
	for page := 1; page != 0; {
		if jobctx.PreemptionRequested(ctx) {
			return jobctx.ErrYieldedToWaiter
		}
		req, err := c.api.NewRequest(ctx, http.MethodGet, fmt.Sprintf("%s?per_page=100&page=%d", path, page), nil)
		if err != nil {
			return fmt.Errorf("create GitHub request: %w", err)
		}
		var rows []jsontext.Value
		response, err := c.api.Do(req, &rows)
		if err != nil {
			return fmt.Errorf("execute GitHub request: %w", err)
		}
		if err := fn(rows); err != nil {
			return err
		}
		page = response.NextPage
	}
	return nil
}
