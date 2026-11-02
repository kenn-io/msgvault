package beeper

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/url"
)

// ArchiveWriteError reports a failed chat archive write with its HTTP status,
// or 0 when the request may have reached Beeper without a response.
type ArchiveWriteError struct {
	Status int
	Err    error
}

func (e *ArchiveWriteError) Error() string {
	if e.Status != 0 {
		return fmt.Sprintf("archive Beeper chat: status %d", e.Status)
	}
	return fmt.Sprintf("archive Beeper chat: %v", e.Err)
}

func (e *ArchiveWriteError) Unwrap() error { return e.Err }

// ArchiveChat sets the whole chat's inbox state. Send once: an interrupted
// response is uncertain and the caller must read back before reporting success.
func (c *Client) ArchiveChat(ctx context.Context, chatID string, archived bool) error {
	if err := c.limiter.Wait(ctx); err != nil {
		return fmt.Errorf("wait for Beeper archive rate limit: %w", err)
	}
	token, err := c.token(ctx)
	if err != nil {
		return err
	}
	body := []byte(fmt.Sprintf(`{"archived":%t}`, archived))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/chats/"+url.PathEscape(chatID)+"/archive", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.GetBody = nil // never let net/http replay the write on a broken connection
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	client := *c.http
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return &ArchiveWriteError{Err: err}
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return &ArchiveWriteError{Status: resp.StatusCode}
	}
	return nil
}
