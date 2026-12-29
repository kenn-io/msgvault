package api

import (
	"context"
	"errors"
	"net/http"

	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/vector"
)

// errServerRequestTimeout marks request deadlines installed by the daemon's
// own timeoutMiddleware so handlers can distinguish a server timeout from a
// caller-supplied deadline or client disconnect.
var errServerRequestTimeout = errors.New("server request timeout")

const (
	cancellationOriginServerTimeout    = "server_timeout"
	cancellationOriginCallerDeadline   = "caller_deadline"
	cancellationOriginClientDisconnect = "client_disconnect"
	cancellationOriginEmbeddingTimeout = "embedding_timeout"
)

// SearchPhaseDiagnostics carries bounded, privacy-safe phase timings and
// cancellation provenance on vector/hybrid/similar search failures.
type SearchPhaseDiagnostics struct {
	Phase              string `json:"phase"`
	Accelerator        string `json:"accelerator,omitempty"`
	CancellationOrigin string `json:"cancellation_origin,omitempty"`
	TookMS             int64  `json:"took_ms"`
	QueryEmbeddingMS   int64  `json:"query_embedding_ms,omitzero"`
	SeedLookupMS       int64  `json:"seed_lookup_ms,omitzero"`
	RetrievalMS        int64  `json:"retrieval_ms,omitzero"`
	HydrationMS        int64  `json:"hydration_ms,omitzero"`
}

// SearchErrorResponse is the structured 503 error envelope for semantic and
// similar search timeouts and cancellations.
type SearchErrorResponse struct {
	Error   string                  `json:"error"`
	Message string                  `json:"message,omitempty"`
	Details *SearchPhaseDiagnostics `json:"details,omitempty" nullable:"false"`
}

func classifySearchDeadlineError(reqCtx context.Context, err error) (code, message string, ok bool) {
	isDeadline := errors.Is(err, context.DeadlineExceeded)
	isCanceled := errors.Is(err, context.Canceled)
	isEmbedTimeout := errors.Is(err, vector.ErrEmbeddingTimeout)
	if !isDeadline && !isCanceled && !isEmbedTimeout {
		return "", "", false
	}
	switch {
	case errors.Is(reqCtx.Err(), context.Canceled):
		return "query_canceled",
			"the query was canceled before it completed",
			true
	case isEmbedTimeout:
		if errors.Is(reqCtx.Err(), context.DeadlineExceeded) {
			return "embedding_timeout",
				"the request timed out while embedding the query; retry or raise the request deadline",
				true
		}
		return "embedding_timeout",
			"the embedding endpoint did not respond in time; retry, or raise [vector.embeddings].timeout",
			true
	case errors.Is(reqCtx.Err(), context.DeadlineExceeded), isDeadline:
		return "query_timeout",
			"the query exceeded the time limit; narrow the query and retry",
			true
	default:
		return "query_canceled",
			"the query was canceled before it completed",
			true
	}
}

func searchCancellationOrigin(reqCtx context.Context, err error) string {
	switch {
	case errors.Is(context.Cause(reqCtx), errServerRequestTimeout):
		return cancellationOriginServerTimeout
	case errors.Is(reqCtx.Err(), context.DeadlineExceeded):
		return cancellationOriginCallerDeadline
	case errors.Is(reqCtx.Err(), context.Canceled):
		return cancellationOriginClientDisconnect
	case errors.Is(err, vector.ErrEmbeddingTimeout):
		return cancellationOriginEmbeddingTimeout
	case errors.Is(err, context.DeadlineExceeded):
		return cancellationOriginCallerDeadline
	case errors.Is(err, context.Canceled):
		return cancellationOriginClientDisconnect
	default:
		return ""
	}
}

func (s *Server) writeSearchDeadlineOrCancelError(
	reqCtx context.Context,
	w http.ResponseWriter,
	err error,
	operation string,
	mode string,
	scoped bool,
	limit int,
	diag SearchPhaseDiagnostics,
) bool {
	code, message, ok := classifySearchDeadlineError(reqCtx, err)
	if !ok {
		return false
	}
	diag.CancellationOrigin = searchCancellationOrigin(reqCtx, err)
	s.logger.Warn("vector search interrupted",
		"operation", operation,
		"code", code,
		"mode", mode,
		"scoped", scoped,
		"limit", limit,
		"phase", diag.Phase,
		"accelerator", diag.Accelerator,
		"cancellation_origin", diag.CancellationOrigin,
		"took_ms", diag.TookMS,
		"query_embedding_ms", diag.QueryEmbeddingMS,
		"seed_lookup_ms", diag.SeedLookupMS,
		"retrieval_ms", diag.RetrievalMS,
		"hydration_ms", diag.HydrationMS,
	)
	apiwire.WriteJSON(w, http.StatusServiceUnavailable, SearchErrorResponse{
		Error:   code,
		Message: message,
		Details: &diag,
	})
	return true
}
