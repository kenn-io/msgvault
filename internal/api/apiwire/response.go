// Package apiwire defines the shared HTTP request, response and OpenAPI conventions for msgvault routes.
package apiwire

import (
	"context"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"

	"go.kenn.io/msgvault/internal/query/cachepub"
)

// MarshalJSONBytes encodes an API response with the wire options every
// JSON route shares: nil slices encode as empty arrays to match the OpenAPI
// schema, and invalid UTF-8 bytes are replaced with U+FFFD.
func MarshalJSONBytes(value any) ([]byte, error) {
	data, err := jsonv2.Marshal(value,
		jsonv2.FormatNilSliceAsNull(false),
		// Replace each invalid UTF-8 byte with U+FFFD, as encoding/json v1
		// did, so one damaged stored value cannot fail a whole response.
		jsontext.AllowInvalidUTF8(true),
	)
	if err != nil {
		return nil, fmt.Errorf("marshal API JSON: %w", err)
	}
	return data, nil
}

// MarshalJSON writes the complete encoded value in one Write, or nothing.
// Streaming straight to w would flush finished top-level members before a
// later member failed, leaving the client a truncated body.
func MarshalJSON(w io.Writer, value any) error {
	data, err := MarshalJSONBytes(value)
	if err != nil {
		return err
	}
	_, err = w.Write(data)
	return err
}

type HTTPError struct {
	ErrorResponse

	status int
}

func (e *HTTPError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message != "" {
		return e.Message
	}
	return e.ErrorResponse.Error
}

func (e *HTTPError) GetStatus() int {
	if e == nil {
		return http.StatusInternalServerError
	}
	return e.status
}

func NewHTTPError(status int, code string, message string) *HTTPError {
	return &HTTPError{
		status: status,
		ErrorResponse: ErrorResponse{
			Error:   code,
			Message: message,
		},
	}
}

// ErrorResponse represents an API error.
type ErrorResponse struct {
	Error   string `json:"error"`
	Message string `json:"message,omitempty"`
}

// encodeFailureBody is written when a response value cannot be encoded. It
// is a literal so it cannot fail the same way.
const encodeFailureBody = `{"error":"internal_error","message":"Failed to encode response"}`

// WriteJSON writes a JSON response. The body is encoded before the status
// line so an encoding failure becomes a 500 with an error body instead of a
// success status followed by a truncated or empty body.
func WriteJSON(w http.ResponseWriter, status int, data any) {
	body, err := MarshalJSONBytes(data)
	w.Header().Set("Content-Type", JSONMediaType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if err != nil {
		slog.Error("encode API response", "status", status, "error", err)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, encodeFailureBody)
		return
	}
	w.WriteHeader(status)
	// A write error here means the client went away; nothing to recover.
	// #nosec G705 -- The body is JSON-encoded, served as application/json, and marked nosniff.
	_, _ = w.Write(body)
}

// WriteError writes an error response.
func WriteError(w http.ResponseWriter, status int, err string, message string) {
	WriteJSON(w, status, ErrorResponse{Error: err, Message: message})
}

// WriteIfContextError converts context and cache-unavailable errors into a
// structured 503 response and returns true. A request that overran its
// server-side query budget (see requestTimeoutForPath) or was abandoned by
// the client surfaces here as context.DeadlineExceeded/Canceled; without this
// mapping those bubble up as a misleading 400/500 with a raw driver message.
func WriteIfContextError(w http.ResponseWriter, err error) bool {
	if apiErr := ContextError(err); apiErr != nil {
		WriteHTTPError(w, apiErr)
		return true
	}
	return false
}

func ContextError(err error) *HTTPError {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return NewHTTPError(http.StatusServiceUnavailable, "query_timeout", "the query exceeded the server time limit; narrow the query and retry")
	case errors.Is(err, context.Canceled):
		return NewHTTPError(http.StatusServiceUnavailable, "query_canceled", "the query was canceled before it completed")
	case errors.Is(err, cachepub.ErrCacheUnavailable):
		return NewHTTPError(http.StatusServiceUnavailable, "analytical_cache_unavailable", "The committed analytical cache is unavailable")
	default:
		return nil
	}
}

func WriteHTTPError(w http.ResponseWriter, err *HTTPError) {
	resp := err.ErrorResponse
	WriteError(w, err.GetStatus(), resp.Error, resp.Message)
}
