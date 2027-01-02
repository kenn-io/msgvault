package meta

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const graphVersion = "v26.0"
const maxResponseBytes = 8 << 20

var errResponseTooLarge = errors.New("graph response too large")

const pageLimit = 100

// fieldsParam is Graph's query parameter that selects returned fields.
const fieldsParam = "fields"

var decimalID = regexp.MustCompile(`^[1-9][0-9]*$`)

// ValidAccountID validates configured app/Page IDs, not native object IDs.
func ValidAccountID(id string) bool { return decimalID.MatchString(id) }

// safeObjectID refuses path separators and URL syntax. IDs otherwise remain
// opaque: there is no numeric conversion or undocumented native-ID length cap.
func safeObjectID(id string) bool {
	return id != "" && id != "." && id != ".." && utf8.ValidString(id) &&
		!strings.ContainsAny(id, "/\\?#%") && strings.IndexFunc(id, unicode.IsControl) < 0
}

// Client binds credentials to one fixed Graph origin.
type Client struct {
	token, origin string
	http          *http.Client
	responseBytes int64
}

func NewClient(token string) (*Client, error) {
	return newClient(token, "https://graph.facebook.com", http.DefaultClient)
}

// The origin override is package-local for synthetic HTTP fixtures.
func newClient(token, origin string, h *http.Client) (*Client, error) {
	if strings.TrimSpace(token) == "" || strings.ContainsAny(token, "\r\n") {
		return nil, errors.New("invalid Facebook Page token")
	}
	if h == nil {
		return nil, errors.New("missing Graph HTTP client")
	}
	clone := *h
	clone.CheckRedirect = func(*http.Request, []*http.Request) error { return errors.New("graph redirects are not allowed") }
	clone.Timeout = 30 * time.Second
	return &Client{token: token, origin: origin, http: &clone, responseBytes: maxResponseBytes}, nil
}

// APIError retains no provider text, URLs, request headers or token. Code and
// Subcode are Meta's numeric error identifiers, zero when the body has none.
type APIError struct{ Status, Code, Subcode int }

func (e *APIError) Error() string {
	switch {
	case e.Code == 0:
		return fmt.Sprintf("graph request failed (HTTP %d)", e.Status)
	case e.Subcode == 0:
		return fmt.Sprintf("graph request failed (HTTP %d, code %d)", e.Status, e.Code)
	default:
		return fmt.Sprintf("graph request failed (HTTP %d, code %d, subcode %d)", e.Status, e.Code, e.Subcode)
	}
}

// objectMissing reports Graph's "object missing" error, which is code 100 with
// subcode 33 per Meta's error reference. Code 100 alone is any bad parameter.
func (e *APIError) objectMissing() bool { return e.Code == 100 && e.Subcode == 33 }

// ObjectMissing reports whether err is Graph's answer for an object that does
// not exist, such as a comment its author deleted.
func ObjectMissing(err error) bool {
	apiErr, ok := errors.AsType[*APIError](err)
	return ok && (apiErr.objectMissing() || apiErr.Code == 0 && apiErr.Status == http.StatusNotFound)
}

// APIErrorCode lets CLI diagnostics classify a refused provider read without
// interpreting discarded response bodies or inferring cursor expiry.
func (e *APIError) APIErrorCode() string { return "source_scope_unavailable" }

func (c *Client) get(ctx context.Context, path string, q url.Values, out any) error {
	return c.do(ctx, http.MethodGet, path, q, out)
}

// post sends form values in the request body rather than the URL.
func (c *Client) post(ctx context.Context, path string, form url.Values, out any) error {
	return c.do(ctx, http.MethodPost, path, form, out)
}

func (c *Client) delete(ctx context.Context, path string, out any) error {
	return c.do(ctx, http.MethodDelete, path, nil, out)
}

func (c *Client) do(ctx context.Context, method, path string, values url.Values, out any) error {
	target := c.origin + "/" + graphVersion + "/" + path
	var body io.Reader
	if method == http.MethodPost {
		body = strings.NewReader(values.Encode())
	} else if len(values) > 0 {
		target += "?" + values.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return errors.New("invalid Graph request")
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// net/http errors may embed the entire URL or a transport's credentials.
		return errors.New("graph request could not complete")
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return readAPIError(resp)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, c.responseBytes+1))
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return errors.New("graph response unreadable")
	}
	if int64(len(data)) > c.responseBytes {
		return errResponseTooLarge
	}
	var envelope struct {
		Error jsontext.Value `json:"error"`
	}
	if json.Unmarshal(data, &envelope) != nil {
		return errors.New("invalid Graph response")
	}
	if len(envelope.Error) > 0 {
		// Meta can refuse a request with HTTP 200. A readable code makes it a
		// provider refusal; anything else stays an unreadable response.
		if apiErr := apiErrorFromBody(resp.StatusCode, data); apiErr.Code != 0 {
			return apiErr
		}
		return errors.New("invalid Graph response")
	}
	if json.Unmarshal(data, out) != nil {
		return errors.New("invalid Graph response")
	}
	return nil
}

// readAPIError keeps only the numeric codes from a bounded error body.
func readAPIError(resp *http.Response) *APIError {
	const limit = 64 << 10
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(data) > limit {
		return &APIError{Status: resp.StatusCode}
	}
	return apiErrorFromBody(resp.StatusCode, data)
}

func apiErrorFromBody(status int, data []byte) *APIError {
	apiErr := &APIError{Status: status}
	var wire struct {
		Error struct {
			Code    int `json:"code"`
			Subcode int `json:"error_subcode"`
		} `json:"error"`
	}
	if json.Unmarshal(data, &wire) == nil {
		apiErr.Code, apiErr.Subcode = wire.Error.Code, wire.Error.Subcode
	}
	return apiErr
}

type graphPage[T any] struct {
	Data  []T
	After string
}

// readObjectPage shares bounded paging while callers choose explicit wire types.
// The ID projection applies the same producer validation to every platform.
// Some edges, such as Instagram tags, can omit paging.next before the last
// page; with untilEmpty the after cursor is followed until a page is empty.
func readObjectPage[T any](ctx context.Context, c *Client, path, after string, q url.Values, id func(T) string, untilEmpty bool) (graphPage[T], error) {
	if !c.safeCursor(after) {
		return graphPage[T]{}, errors.New("invalid Graph cursor")
	}
	if after != "" {
		q.Set("after", after)
	}
	var wire struct {
		Data   []T `json:"data"`
		Paging struct {
			Cursors struct {
				After string `json:"after"`
			} `json:"cursors"`
			Next string `json:"next"`
		} `json:"paging"`
	}
	err := c.get(ctx, path, q, &wire)
	// The full text of a page of long posts or messages can exceed the limit.
	// A smaller page continues from the same cursor.
	for limit, _ := strconv.Atoi(q.Get("limit")); errors.Is(err, errResponseTooLarge) && limit > 1; {
		limit /= 2
		q.Set("limit", strconv.Itoa(limit))
		err = c.get(ctx, path, q, &wire)
	}
	if err != nil {
		return graphPage[T]{}, err
	}
	if wire.Data == nil || len(wire.Data) > pageLimit {
		return graphPage[T]{}, errors.New("graph response missing or oversized data page")
	}
	next := ""
	if wire.Paging.Next != "" || (untilEmpty && len(wire.Data) > 0 && wire.Paging.Cursors.After != "") {
		next = wire.Paging.Cursors.After
		if next == "" || next == after || !c.safeCursor(next) {
			return graphPage[T]{}, errors.New("invalid Graph pagination progress")
		}
	}
	for _, object := range wire.Data {
		if !safeObjectID(id(object)) {
			return graphPage[T]{}, errors.New("invalid Graph object identity")
		}
	}
	return graphPage[T]{Data: wire.Data, After: next}, nil
}
