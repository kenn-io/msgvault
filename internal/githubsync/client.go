// Package githubsync archives threads touched by a GitHub account.
package githubsync

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/google/go-github/v88/github"
	"go.kenn.io/msgvault/internal/jobctx"
)

// Client accesses the GitHub API with the source account's token.
type Client struct {
	api *github.Client
}

// NewClient creates a client authenticated with token.
func NewClient(token string) (*Client, error) {
	api, err := github.NewClient(github.WithAuthToken(token))
	if err != nil {
		return nil, fmt.Errorf("create GitHub client: %w", err)
	}
	return &Client{api: api}, nil
}

// Account returns the authenticated account.
func (c *Client) Account(ctx context.Context) (*github.User, error) {
	user, _, err := c.api.Users.Get(ctx, "")
	if err != nil {
		return nil, fmt.Errorf("get GitHub account: %w", err)
	}
	return user, nil
}

// GraphQL executes a GitHub GraphQL request and decodes its response.
func (c *Client) GraphQL(ctx context.Context, request, response any) error {
	req, err := c.api.NewRequest(ctx, http.MethodPost, "graphql", request)
	if err != nil {
		return fmt.Errorf("create GitHub GraphQL request: %w", err)
	}
	if _, err := c.api.Do(req, response); err != nil {
		return fmt.Errorf("execute GitHub GraphQL request: %w", err)
	}
	return nil
}

// getRaw retains the original response for archival and supports validators.
func (c *Client) getRaw(ctx context.Context, path, etag string) (json.RawMessage, string, bool, error) {
	req, err := c.api.NewRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, "", false, err
	}
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	var raw json.RawMessage
	response, err := c.api.Do(req, &raw)
	if response != nil && response.StatusCode == http.StatusNotModified {
		return nil, etag, true, nil
	}
	if err != nil {
		return nil, "", false, err
	}
	return raw, response.Header.Get("ETag"), false, nil
}

func (c *Client) eachPage(ctx context.Context, path string, fn func([]json.RawMessage) error) error {
	for page := 1; page != 0; {
		if jobctx.PreemptionRequested(ctx) {
			return jobctx.ErrYieldedToWaiter
		}
		req, err := c.api.NewRequest(ctx, http.MethodGet, fmt.Sprintf("%s?per_page=100&page=%d", path, page), nil)
		if err != nil {
			return err
		}
		var rows []json.RawMessage
		response, err := c.api.Do(req, &rows)
		if err != nil {
			return err
		}
		if err := fn(rows); err != nil {
			return err
		}
		page = response.NextPage
	}
	return nil
}
