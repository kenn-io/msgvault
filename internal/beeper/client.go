package beeper

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"time"

	"go.kenn.io/msgvault/internal/httpretry"
	"go.kenn.io/msgvault/internal/jobctx"
	"golang.org/x/time/rate"
)

type transportError struct{ error }

func (e transportError) Unwrap() error { return e.error }
func (transportError) Hint() string {
	return "open Beeper Desktop; if it's already open, check [beeper].url in config.toml"
}

const (
	maxRetries = 8
	// maxAssetAttempts bounds transient HTTP responses for one asset download,
	// including 429 and 5xx. A failed asset stays retryable on the next run.
	maxAssetAttempts = 3
	// maxErrorBodyBytes bounds how much of a non-200 response is read.
	maxErrorBodyBytes = 64 << 10
	maxRetryAfter     = httpretry.DefaultMaxRetryAfter
	// DefaultBaseURL is the Beeper Desktop API loopback address.
	DefaultBaseURL = "http://localhost:23373"
	// defaultQPS bounds request rate against the live Beeper Desktop app. The
	// API is loopback-only, so this protects the user's running client rather
	// than any remote quota.
	defaultQPS = 20
)

// ErrNotFound reports a 404 from the Beeper Desktop API (e.g. a message or
// chat that no longer exists). Callers distinguish it from transient errors.
var ErrNotFound = errors.New("not found")
var ErrUnauthorized = errors.New("beeper access token rejected")

// errPermanentResponse excludes rejected requests from the importer's
// transport retry loop. Retrying the same request cannot correct a 4xx error.
var errPermanentResponse = errors.New("request rejected")

// ErrAssetTooLarge reports an asset exceeding the caller's size cap; the cap
// is enforced while reading so oversized bodies are never fully buffered.
var ErrAssetTooLarge = errors.New("asset exceeds size cap")

// ErrAssetUnavailable reports an asset the source network has permanently
// deleted (WhatsApp expires old media from its servers). Retrying cannot
// succeed, so callers record it as terminal.
var ErrAssetUnavailable = errors.New("asset no longer available at source")

// ErrAssetNotFound reports media a bridge or repository cannot currently find.
// It ends this request's retries but does not prove the asset is permanently gone.
var ErrAssetNotFound = errors.New("asset not found at source")

// assetErrorPhrases are lower-cased phrases in a Beeper asset error body,
// checked in order, that classify the failure regardless of HTTP status: a
// bridge can wrap a not-found outcome in a 502 as readily as a 404. The
// definitive phrase is listed first so a body naming both resolves to it.
var assetErrorPhrases = []struct {
	phrase string
	err    error
}{
	{"media is no longer available", ErrAssetUnavailable},
	{"media no longer exists", ErrAssetUnavailable},
	{"media not found", ErrAssetNotFound},
	{"m_not_found", ErrAssetNotFound},
	{"failed to download file: http 404", ErrAssetNotFound},
}

// classifyAssetError reports which sentinel, if any, an asset error body
// matches. It returns nil when the body names neither outcome.
func classifyAssetError(body []byte) error {
	lower := strings.ToLower(string(body))
	for _, candidate := range assetErrorPhrases {
		if strings.Contains(lower, candidate.phrase) {
			return candidate.err
		}
	}
	return nil
}

// TokenFunc returns a bearer token for a Beeper Desktop API request.
type TokenFunc func(context.Context) (string, error)

// Client is a Beeper Desktop API client. Archive reads use only GET; SetDraft
// is the one write, reached only from an explicit draft command.
type Client struct {
	baseURL       string
	token         TokenFunc
	http          *http.Client
	limiter       *rate.Limiter
	retryAfterMax time.Duration
	maxJSONBytes  int64
}

// defaultMaxJSONBytes is far above a page of chats or messages.
const defaultMaxJSONBytes = 64 << 20

var errResponseTooLarge = errors.New("response is too large")

// NewClient creates a Client. baseURL is injected so tests can point at
// httptest servers. qps controls the token-bucket rate limit (default 20).
func NewClient(baseURL string, token TokenFunc, qps float64) *Client {
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	if qps <= 0 {
		qps = defaultQPS
	}
	return &Client{
		baseURL:       strings.TrimRight(baseURL, "/"),
		token:         token,
		http:          &http.Client{Timeout: 60 * time.Second},
		limiter:       rate.NewLimiter(rate.Limit(qps), 1),
		retryAfterMax: maxRetryAfter,
		maxJSONBytes:  defaultMaxJSONBytes,
	}
}

// get fetches path, respecting the rate limiter and retrying on 429/5xx with
// Retry-After or exponential back-off.
func (c *Client) get(ctx context.Context, path string) ([]byte, error) {
	return c.fetch(ctx, path, c.maxJSONBytes, false)
}

// fetch is get with an optional response-size cap (0 = unlimited). Bodies are
// read through a limited reader, so an over-cap asset costs at most
// maxBytes+1 of memory regardless of what the server sends. The cap applies
// to successful responses only; error bodies have their own small bound.
// asset enables asset-specific handling: a non-2xx asset body is classified
// against assetErrorPhrases regardless of status code (a bridge may wrap a
// not-found outcome in a 502), with the definitive "no longer available"
// phrase taking precedence over a not-found phrase when a body names both.
// A bare asset 404 with no matching phrase is ErrNotFound, an ordinary
// failure: without a bridge's words it could be a proxy or a missing route.
// Either sentinel ends this request's attempts without retrying; a not-found
// is not itself terminal, and the importer decides whether its age and
// history make the marker terminal. Transient 429/5xx responses are capped
// at maxAssetAttempts.
func (c *Client) fetch(ctx context.Context, path string, maxBytes int64, asset bool) ([]byte, error) {
	reqURL := c.baseURL + path
	assetAttempts := 0
	// A not-found that follows a transient failure in the same call is not a
	// clean miss, so it resets the importer's confirmation streak like any
	// other intervening error.
	sawTransientAssetFailure := false
	errTooLarge := errResponseTooLarge
	if asset {
		errTooLarge = ErrAssetTooLarge
	}
	for attempt := range maxRetries {
		if err := c.limiter.Wait(ctx); err != nil {
			return nil, fmt.Errorf("wait for beeper rate limit: %w", err)
		}
		tok, err := c.token(ctx)
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, reqURL, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Accept", "application/json")
		resp, err := c.http.Do(req)
		if err != nil {
			if errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.Errno(10061)) {
				return nil, transportError{fmt.Errorf("connect to Beeper Desktop at %s (is Beeper Desktop running?): %w", c.baseURL, err)}
			}
			return nil, err
		}
		if asset {
			assetAttempts++
		}
		ok := resp.StatusCode == http.StatusOK
		if ok && maxBytes > 0 && resp.ContentLength > maxBytes {
			_ = resp.Body.Close()
			return nil, fmt.Errorf("beeper GET %s: %d bytes: %w", reqURL, resp.ContentLength, errTooLarge)
		}
		reader := io.Reader(resp.Body)
		switch {
		case !ok:
			reader = io.LimitReader(resp.Body, maxErrorBodyBytes)
		case maxBytes > 0:
			reader = io.LimitReader(resp.Body, maxBytes+1)
		}
		body, readErr := io.ReadAll(reader)
		closeErr := resp.Body.Close()
		if readErr != nil {
			return nil, fmt.Errorf("beeper GET %s: read body: %w", reqURL, readErr)
		}
		if closeErr != nil {
			return nil, fmt.Errorf("beeper GET %s: close body: %w", reqURL, closeErr)
		}

		var assetErr error
		if asset && !ok {
			assetErr = classifyAssetError(body)
		}
		switch {
		case ok:
			if maxBytes > 0 && int64(len(body)) > maxBytes {
				return nil, fmt.Errorf("beeper GET %s: %w", reqURL, errTooLarge)
			}
			return body, nil
		case resp.StatusCode == http.StatusUnauthorized:
			return nil, fmt.Errorf("beeper GET %s: unauthorized (401): the access token was rejected; mint a new token in Beeper Desktop (Settings > Developer) and re-run 'msgvault add-beeper': %w: %w", reqURL, errPermanentResponse, ErrUnauthorized)
		case resp.StatusCode == http.StatusTooManyRequests:
			// Throttling is transient whatever the body says.
			if asset && assetAttempts >= maxAssetAttempts {
				return nil, fmt.Errorf("beeper GET %s: status %d after %d attempts: %s",
					reqURL, resp.StatusCode, assetAttempts, errorSnippet(body))
			}
			sawTransientAssetFailure = true
		case errors.Is(assetErr, ErrAssetNotFound) && sawTransientAssetFailure:
			return nil, fmt.Errorf("beeper GET %s: status %d after a transient failure earlier in this attempt: %s",
				reqURL, resp.StatusCode, errorSnippet(body))
		case assetErr != nil:
			return nil, fmt.Errorf("beeper GET %s: status %d: %s: %w",
				reqURL, resp.StatusCode, errorSnippet(body), assetErr)
		case resp.StatusCode == http.StatusNotFound:
			return nil, fmt.Errorf("beeper GET %s: %w", reqURL, ErrNotFound)
		case resp.StatusCode >= 500:
			if asset && assetAttempts >= maxAssetAttempts {
				return nil, fmt.Errorf("beeper GET %s: status %d after %d attempts: %s",
					reqURL, resp.StatusCode, assetAttempts, errorSnippet(body))
			}
			sawTransientAssetFailure = true
		default:
			if resp.StatusCode >= 400 && resp.StatusCode < 500 && resp.StatusCode != http.StatusRequestTimeout {
				return nil, fmt.Errorf("beeper GET %s: status %d: %s: %w", reqURL, resp.StatusCode, string(body), errPermanentResponse)
			}
			return nil, fmt.Errorf("beeper GET %s: status %d: %s", reqURL, resp.StatusCode, string(body))
		}
		if attempt == maxRetries-1 {
			break
		}
		wait := httpretry.RetryAfter(resp.Header.Get("Retry-After"), attempt, c.retryAfterMax)
		if err := waitToRetry(ctx, wait); err != nil {
			return nil, err
		}
	}
	return nil, fmt.Errorf("beeper GET %s: exhausted %d retries", reqURL, maxRetries)
}

// yieldRetriesKey marks requests whose retry waits end when the job is asked
// to yield to queued work. A request already in flight still finishes.
type yieldRetriesKey struct{}

func waitToRetry(ctx context.Context, wait time.Duration) error {
	var yield <-chan struct{}
	if ctx.Value(yieldRetriesKey{}) != nil {
		yield = jobctx.PreemptionSignal(ctx)
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-yield:
		return jobctx.ErrYieldedToWaiter
	case <-timer.C:
		return nil
	}
}

// errorSnippet returns a short single-line excerpt of an error body for logs.
func errorSnippet(body []byte) string {
	const limit = 300
	s := strings.Join(strings.Fields(strings.ToValidUTF8(string(body), "\uFFFD")), " ")
	if len(s) > limit {
		s = strings.ToValidUTF8(s[:limit], "") + "..."
	}
	return s
}

// getJSON fetches path and unmarshals the JSON body into out.
func (c *Client) getJSON(ctx context.Context, path string, out any) error {
	body, err := c.get(ctx, path)
	if err != nil {
		return err
	}
	return json.Unmarshal(body, out)
}

// ListAccounts returns the chat accounts connected to Beeper Desktop.
func (c *Client) ListAccounts(ctx context.Context) ([]Account, error) {
	var out []Account
	if err := c.getJSON(ctx, "/v1/accounts", &out); err != nil {
		return nil, err
	}
	return out, nil
}

// GetAccount reads authoritative bridge metadata with a bounded response.
func (c *Client) GetAccount(ctx context.Context, accountID string) (*Account, error) {
	body, err := c.fetch(ctx, "/v1/accounts/"+url.PathEscape(accountID), 64<<10, false)
	if err != nil {
		return nil, err
	}
	var account Account
	if err := json.Unmarshal(body, &account); err != nil {
		return nil, err
	}
	return &account, nil
}

// SearchChatsParams filters a chat search page.
type SearchChatsParams struct {
	AccountID         string
	Cursor            string // opaque; paired with direction=before
	LastActivityAfter time.Time
}

// SearchChats fetches one page of chats for an account, ordered by last
// activity (most recent first). Page onward with direction=before using
// OldestCursor.
func (c *Client) SearchChats(ctx context.Context, p SearchChatsParams) (*SearchChatsOutput, error) {
	q := url.Values{}
	q.Set("limit", "200")
	q.Set("type", "any")
	if p.AccountID != "" {
		q.Add("accountIDs", p.AccountID)
	}
	if p.Cursor != "" {
		q.Set("cursor", p.Cursor)
		q.Set("direction", "before")
	}
	if !p.LastActivityAfter.IsZero() {
		q.Set("lastActivityAfter", p.LastActivityAfter.UTC().Format(time.RFC3339))
	}
	var out SearchChatsOutput
	if err := c.getJSON(ctx, "/v1/chats/search?"+q.Encode(), &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// AllChats pages through every chat matching p, invoking fn per chat.
func (c *Client) AllChats(ctx context.Context, p SearchChatsParams, fn func(Chat) error) error {
	for {
		page, err := c.SearchChats(ctx, p)
		if err != nil {
			return err
		}
		for _, ch := range page.Items {
			if err := fn(ch); err != nil {
				return err
			}
		}
		if !page.HasMore || page.OldestCursor == "" {
			return nil
		}
		p.Cursor = page.OldestCursor
	}
}

// GetChat fetches one chat with its full participant list
// (maxParticipantCount=-1 returns all members).
func (c *Client) GetChat(ctx context.Context, chatID string) (*Chat, error) {
	var out Chat
	path := "/v1/chats/" + url.PathEscape(chatID) + "?maxParticipantCount=-1"
	if err := c.getJSON(ctx, path, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListMessagesPage fetches one page (~20 items) of a chat's messages. cursor
// is opaque; direction is "before" (older) or "after" (newer). Both empty
// fetch the newest page. Page-at-a-time is deliberate: the importer owns the
// loop so it can checkpoint between pages.
func (c *Client) ListMessagesPage(ctx context.Context, chatID, cursor, direction string) (*ListMessagesOutput, error) {
	q := url.Values{}
	if cursor != "" {
		q.Set("cursor", cursor)
		if direction != "" {
			q.Set("direction", direction)
		}
	}
	path := "/v1/chats/" + url.PathEscape(chatID) + "/messages"
	if enc := q.Encode(); enc != "" {
		path += "?" + enc
	}
	var out ListMessagesOutput
	if err := c.getJSON(ctx, path, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetAssetBytes downloads an asset (attachment media) by its mxc:// style
// URL via the assets/serve endpoint. Reads are capped at maxBytes (see
// ErrAssetTooLarge); asset sizes are untrusted remote metadata.
func (c *Client) GetAssetBytes(ctx context.Context, assetURL string, maxBytes int64) ([]byte, error) {
	return c.fetch(ctx, "/v1/assets/serve?url="+url.QueryEscape(assetURL), maxBytes, true)
}

// GetMessage fetches a single message by ID (used to refresh reaction targets
// and to verify the sync-state anchor probe).
func (c *Client) GetMessage(ctx context.Context, chatID, messageID string) (*Message, error) {
	var out Message
	path := "/v1/chats/" + url.PathEscape(chatID) + "/messages/" + url.PathEscape(messageID)
	if err := c.getJSON(ctx, path, &out); err != nil {
		return nil, err
	}
	return &out, nil
}
