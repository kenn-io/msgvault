// Package githubsync archives threads touched by a GitHub account.
package githubsync

import (
	"context"
	"encoding/json/jsontext"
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

// NewClientWithBaseURL is NewClient against a GitHub API served at baseURL,
// which must end in a slash. Tests use it with a fake server.
func NewClientWithBaseURL(token, baseURL string) (*Client, error) {
	api, err := github.NewClient(github.WithAuthToken(token), github.WithURLs(&baseURL, nil))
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
