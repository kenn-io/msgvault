// Package jev shares bounded, consent-gated provider transport across purposes.
package jev

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

var ErrConsentRevoked = errors.New("provider consent was revoked before dispatch")

// StatusError retains only an HTTP status, never provider response text.
type StatusError struct{ StatusCode int }

func (e *StatusError) Error() string { return fmt.Sprintf("jev returned HTTP %d", e.StatusCode) }

type Client struct {
	Endpoint, Key, UserAgent string
	HTTPClient               *http.Client
	RequestGate              func(context.Context, func() error) (bool, error)
}

// Do checks purpose-specific authority anew for every HTTP attempt.
func (c Client) Do(ctx context.Context, body []byte) ([]byte, int, error) {
	requests := 0
	client := c.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	clientCopy := *client
	if clientCopy.Timeout <= 0 || clientCopy.Timeout > 15*time.Second {
		clientCopy.Timeout = 15 * time.Second
	}
	clientCopy.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	client = &clientCopy
	for attempt := range 3 {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Endpoint, bytes.NewReader(body))
		if err != nil {
			return nil, requests, errors.New("create Jev request")
		}
		req.Header.Set("Authorization", "Bearer "+c.Key)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", c.UserAgent)
		var statusCode int
		var data []byte
		var responseErr error
		dispatch := func() error {
			requests++
			resp, dispatchErr := client.Do(req)
			if dispatchErr != nil {
				return dispatchErr
			}
			statusCode = resp.StatusCode
			data, responseErr = io.ReadAll(io.LimitReader(resp.Body, (1<<20)+1))
			if responseErr == nil && len(data) > 1<<20 {
				responseErr = errors.New("jev response exceeds limit")
			}
			if closeErr := resp.Body.Close(); responseErr == nil {
				responseErr = closeErr
			}
			return nil
		}
		allowed := true
		if c.RequestGate != nil {
			allowed, err = c.RequestGate(ctx, dispatch)
		} else {
			err = dispatch()
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil, requests, ctx.Err()
			}
			return nil, requests, errors.New("jev request failed")
		}
		if !allowed {
			return nil, requests, ErrConsentRevoked
		}
		if responseErr != nil {
			return nil, requests, errors.New("read Jev response")
		}
		if statusCode == http.StatusTooManyRequests || statusCode == 529 {
			if attempt == 2 {
				return nil, requests, errors.New("jev rate limit or overload retry exhausted")
			}
			select {
			case <-ctx.Done():
				return nil, requests, ctx.Err()
			case <-time.After(time.Duration(1<<attempt) * 100 * time.Millisecond):
			}
			continue
		}
		if statusCode != http.StatusOK {
			return nil, requests, &StatusError{StatusCode: statusCode}
		}
		return data, requests, nil
	}
	return nil, requests, errors.New("jev retry exhausted")
}
