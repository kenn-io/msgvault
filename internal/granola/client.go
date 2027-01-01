package granola

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/httpretry"
	"golang.org/x/time/rate"
)

var ErrUnauthorized = errors.New("granola API rejected the key (401): check [[granola]] api_key in config.toml (a grn_… key from the desktop app's settings; requires a Business plan)")

const (
	maxRetries    = 8
	maxRetryAfter = httpretry.ProviderMaxRetryAfter
)

// maxPageSize is the API's page_size ceiling.
const maxPageSize = 30

// Client is a minimal Granola public-API client with token-bucket rate
// limiting and Retry-After back-off. The documented limits are a sustained
// 5 req/s with a burst capacity of 25 per 5 seconds.
type Client struct {
	baseURL string
	apiKey  string
	http    *http.Client
	limiter *rate.Limiter
}

// NewClient creates a Client. baseURL is injected so tests can point at
// httptest servers; pass DefaultBaseURL for production. apiKey is the
// "grn_…" personal or workspace key from the desktop app's settings.
func NewClient(baseURL, apiKey string) *Client {
	return &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		apiKey:  apiKey,
		http:    &http.Client{Timeout: 60 * time.Second},
		limiter: rate.NewLimiter(rate.Limit(5), 25),
	}
}

// get fetches path (with query already encoded), respecting the rate limiter
// and retrying on 429/5xx with Retry-After or exponential back-off.
func (c *Client) get(ctx context.Context, path string) ([]byte, error) {
	reqURL := c.baseURL + path
	for attempt := range maxRetries {
		if err := c.limiter.Wait(ctx); err != nil {
			return nil, fmt.Errorf("wait for granola rate limit: %w", err)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
		req.Header.Set("Accept", "application/json")
		resp, err := c.http.Do(req)
		if err != nil {
			return nil, err
		}
		body, readErr := io.ReadAll(resp.Body)
		closeErr := resp.Body.Close()
		if readErr != nil {
			return nil, fmt.Errorf("granola GET %s: read body: %w", reqURL, readErr)
		}
		if closeErr != nil {
			return nil, fmt.Errorf("granola GET %s: close body: %w", reqURL, closeErr)
		}

		switch {
		case resp.StatusCode == http.StatusOK:
			return body, nil
		case resp.StatusCode == http.StatusUnauthorized:
			return nil, ErrUnauthorized
		case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
			wait := httpretry.RetryAfter(resp.Header.Get("Retry-After"), attempt, maxRetryAfter)
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			case <-timer.C:
			}
			continue
		default:
			return nil, &apiError{URL: reqURL, StatusCode: resp.StatusCode, Body: string(body)}
		}
	}
	return nil, fmt.Errorf("granola GET %s: exhausted %d retries", reqURL, maxRetries)
}

type apiError struct {
	URL        string
	StatusCode int
	Body       string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("granola GET %s: status %d: %s", e.URL, e.StatusCode, e.Body)
}

func isTranscriptTooLarge(err error) bool {
	apiErr, ok := errors.AsType[*apiError](err)
	if !ok {
		return false
	}
	return apiErr.StatusCode == http.StatusRequestEntityTooLarge ||
		strings.Contains(apiErr.Body, "TRANSCRIPT_TOO_LARGE")
}

// ListNotesParams filters GET /v1/notes. Zero-value fields are omitted.
type ListNotesParams struct {
	CreatedAfter  time.Time
	CreatedBefore time.Time
	UpdatedAfter  time.Time
	FolderID      string
	Cursor        string
	PageSize      int
}

// ListNotes fetches one page of note summaries.
func (c *Client) ListNotes(ctx context.Context, p ListNotesParams) (*ListNotesOutput, error) {
	q := url.Values{}
	if !p.CreatedAfter.IsZero() {
		q.Set("created_after", p.CreatedAfter.UTC().Format(time.RFC3339))
	}
	if !p.CreatedBefore.IsZero() {
		q.Set("created_before", p.CreatedBefore.UTC().Format(time.RFC3339))
	}
	if !p.UpdatedAfter.IsZero() {
		q.Set("updated_after", p.UpdatedAfter.UTC().Format(time.RFC3339Nano))
	}
	if p.FolderID != "" {
		q.Set("folder_id", p.FolderID)
	}
	if p.Cursor != "" {
		q.Set("cursor", p.Cursor)
	}
	if p.PageSize > 0 {
		q.Set("page_size", strconv.Itoa(min(p.PageSize, maxPageSize)))
	}
	path := "/v1/notes"
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	body, err := c.get(ctx, path)
	if err != nil {
		return nil, err
	}
	var out ListNotesOutput
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("granola list notes: decode: %w", err)
	}
	return &out, nil
}

// GetNote fetches a full note including its transcript. When Granola rejects an
// inline transcript with 413 / TRANSCRIPT_TOO_LARGE, GetNote fetches the note
// without the inline transcript and pages /v1/notes/{id}/transcript instead.
// The verbatim response body (with paged transcript segments merged in) is
// preserved in Note.Raw.
func (c *Client) GetNote(ctx context.Context, noteID string) (*Note, error) {
	escapedID := url.PathEscape(noteID)
	body, err := c.get(ctx, "/v1/notes/"+escapedID+"?include=transcript")
	if err != nil {
		if !isTranscriptTooLarge(err) {
			return nil, err
		}
		return c.getNoteWithPagedTranscript(ctx, noteID, escapedID)
	}
	var n Note
	if err := json.Unmarshal(body, &n); err != nil {
		return nil, fmt.Errorf("granola get note %s: decode: %w", noteID, err)
	}
	n.Raw = jsontext.Value(body)
	return &n, nil
}

func (c *Client) getNoteWithPagedTranscript(ctx context.Context, noteID, escapedID string) (*Note, error) {
	noteBody, err := c.get(ctx, "/v1/notes/"+escapedID)
	if err != nil {
		return nil, err
	}
	var n Note
	if err := json.Unmarshal(noteBody, &n); err != nil {
		return nil, fmt.Errorf("granola get note %s: decode: %w", noteID, err)
	}
	segments, rawSegments, err := c.getTranscriptPages(ctx, noteID, escapedID)
	if err != nil {
		return nil, err
	}
	n.Transcript = segments
	mergedRaw, err := setRawTranscript(noteBody, rawSegments)
	if err != nil {
		return nil, fmt.Errorf("granola get note %s: merge paged transcript: %w", noteID, err)
	}
	n.Raw = mergedRaw
	return &n, nil
}

func (c *Client) getTranscriptPages(ctx context.Context, noteID, escapedID string) ([]TranscriptSegment, []jsontext.Value, error) {
	var (
		segments    []TranscriptSegment
		rawSegments []jsontext.Value
		cursor      string
		seenCursors = make(map[string]struct{})
	)
	for {
		path := "/v1/notes/" + escapedID + "/transcript"
		if cursor != "" {
			path += "?cursor=" + url.QueryEscape(cursor)
		}
		body, err := c.get(ctx, path)
		if err != nil {
			return nil, nil, err
		}
		var page struct {
			Transcript *[]jsontext.Value `json:"transcript"`
			HasMore    *bool             `json:"hasMore"`
			Cursor     string            `json:"cursor"`
		}
		if err := json.Unmarshal(body, &page); err != nil {
			return nil, nil, fmt.Errorf("granola get transcript %s: decode: %w", noteID, err)
		}
		if page.Transcript == nil {
			return nil, nil, fmt.Errorf("granola get transcript %s: response missing transcript array", noteID)
		}
		if page.HasMore == nil {
			return nil, nil, fmt.Errorf("granola get transcript %s: response missing hasMore flag", noteID)
		}
		for _, item := range *page.Transcript {
			var seg TranscriptSegment
			if err := json.Unmarshal(item, &seg); err != nil {
				return nil, nil, fmt.Errorf("granola get transcript %s: decode segment: %w", noteID, err)
			}
			segments = append(segments, seg)
			rawSegments = append(rawSegments, item)
		}
		if !*page.HasMore {
			return segments, rawSegments, nil
		}
		if page.Cursor == "" {
			return nil, nil, fmt.Errorf("granola get transcript %s: response has more segments but no cursor", noteID)
		}
		if _, ok := seenCursors[page.Cursor]; ok {
			return nil, nil, fmt.Errorf("granola get transcript %s: repeated transcript cursor %q", noteID, page.Cursor)
		}
		seenCursors[page.Cursor] = struct{}{}
		cursor = page.Cursor
	}
}

func setRawTranscript(noteBody []byte, rawSegments []jsontext.Value) (jsontext.Value, error) {
	var fields map[string]jsontext.Value
	if err := json.Unmarshal(noteBody, &fields); err != nil {
		return nil, err
	}
	if fields == nil {
		fields = make(map[string]jsontext.Value)
	}
	if rawSegments == nil {
		rawSegments = []jsontext.Value{}
	}
	encoded, err := json.Marshal(rawSegments)
	if err != nil {
		return nil, err
	}
	fields["transcript"] = jsontext.Value(encoded)
	merged, err := json.Marshal(fields, json.Deterministic(true))
	if err != nil {
		return nil, err
	}
	return jsontext.Value(merged), nil
}
