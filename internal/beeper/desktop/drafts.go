package desktop

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"go.kenn.io/msgvault/internal/beeper/wire"
)

// maxDraftResponseBytes bounds a PATCH response, which carries the whole chat.
const maxDraftResponseBytes = 16 << 20

// WriteError reports a failed write. Status is the HTTP status Beeper
// returned, 400 for a 200 upload response that carries an error payload, or
// 0 when the request may have reached Beeper without a complete success
// response.
type WriteError struct {
	Status int
	Err    error
}

func (e *WriteError) Error() string {
	return fmt.Sprintf("beeper write failed (status %d)", e.Status)
}

func (e *WriteError) Unwrap() error { return e.Err }

// SetDraft replaces a chat's composer draft with text, or clears it when text
// is nil. Beeper rejects setting text over an occupied draft, so callers clear
// first. The write is sent once; response bodies never reach the error.
func (c *Client) SetDraft(ctx context.Context, chatID string, text *string) (*wire.Chat, error) {
	body := []byte(`{"draft":null}`)
	if text != nil {
		encoded, err := json.Marshal(map[string]map[string]string{"draft": {"text": *text}})
		if err != nil {
			return nil, err
		}
		body = encoded
	}
	data, err := c.writeOnce(ctx, http.MethodPatch, "/v1/chats/"+url.PathEscape(chatID), "application/json", bytes.NewReader(body), c.HTTPClient.Timeout)
	if err != nil {
		return nil, err
	}
	var chat wire.Chat
	if err := json.Unmarshal(data, &chat); err != nil {
		return nil, &WriteError{Err: err}
	}
	return &chat, nil
}

// writeOnce sends one write without retrying or following redirects, since a
// replayed write could duplicate a message. A zero timeout disables the
// client timeout for streamed uploads; ctx still bounds them.
func (c *Client) writeOnce(ctx context.Context, method, path, contentType string, body io.Reader, timeout time.Duration) ([]byte, error) {
	if err := c.limiter.Wait(ctx); err != nil {
		return nil, fmt.Errorf("wait for beeper rate limit: %w", err)
	}
	tok, err := c.token(ctx)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", contentType)
	writeClient := *c.HTTPClient
	writeClient.Timeout = timeout
	writeClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := writeClient.Do(req)
	if err != nil {
		return nil, &WriteError{Err: err}
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxDraftResponseBytes))
	if err != nil {
		failure := &WriteError{Err: err}
		if resp.StatusCode < 200 || resp.StatusCode > 299 {
			failure.Status = resp.StatusCode
		}
		return nil, failure
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, &WriteError{Status: resp.StatusCode, Err: ErrPermanentResponse}
	}
	return data, nil
}
