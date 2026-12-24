package mcp

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net"

	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/mcp/contract"
	"go.kenn.io/msgvault/internal/vector"
)

const (
	mcpCancelOriginCallerDeadline   = "caller_deadline"
	mcpCancelOriginClientDisconnect = "client_disconnect"
	mcpCancelOriginMCPCancel        = "mcp_cancel"
	mcpCancelOriginEmbeddingTimeout = "embedding_timeout"
	mcpCancelOriginDaemonTimeout    = "daemon_timeout"
)

// searchPhaseDiagnostics captures privacy-safe phase timings and cancellation
// origin for semantic and stored-vector search failures.
type searchPhaseDiagnostics struct {
	Phase              string `json:"phase"`
	Accelerator        string `json:"accelerator,omitempty"`
	CancellationOrigin string `json:"cancellation_origin,omitempty"`
	TookMS             int64  `json:"took_ms"`
	QueryEmbeddingMS   int64  `json:"query_embedding_ms,omitzero"`
	SeedLookupMS       int64  `json:"seed_lookup_ms,omitzero"`
	RetrievalMS        int64  `json:"retrieval_ms,omitzero"`
	HydrationMS        int64  `json:"hydration_ms,omitzero"`
	DaemonForwardingMS int64  `json:"daemon_forwarding_ms,omitzero"`
}

func isNetTimeout(err error) bool {
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func classifyMCPSearchDeadlineError(ctx context.Context, err error) (code string, ok bool) {
	var coded daemonAPIErrorCoder
	if errors.As(err, &coded) {
		switch coded.APIErrorCode() {
		case "embedding_timeout", "query_timeout", "query_canceled":
			return coded.APIErrorCode(), true
		}
	}
	isDeadline := errors.Is(err, context.DeadlineExceeded) || isNetTimeout(err)
	isCanceled := errors.Is(err, context.Canceled)
	isEmbedTimeout := errors.Is(err, vector.ErrEmbeddingTimeout)
	if !isDeadline && !isCanceled && !isEmbedTimeout {
		return "", false
	}
	switch {
	case errors.Is(ctx.Err(), context.Canceled):
		return "query_canceled", true
	case isEmbedTimeout:
		return "embedding_timeout", true
	case errors.Is(ctx.Err(), context.DeadlineExceeded), isDeadline:
		return "query_timeout", true
	default:
		return "query_canceled", true
	}
}

func mcpSearchDeadlineSummary(code, origin string) string {
	switch code {
	case "embedding_timeout":
		if origin == "" || origin == mcpCancelOriginEmbeddingTimeout {
			return "the embedding endpoint did not respond in time; retry, or raise [vector.embeddings].timeout in config"
		}
		return "the search timed out while embedding the query; retry or raise the request deadline"
	case "query_timeout":
		return "the search exceeded its deadline; narrow the query or raise the caller deadline and retry"
	case "query_canceled":
		return "the search was canceled before it completed"
	default:
		return "the search did not complete"
	}
}

func mcpCancellationOrigin(ctx context.Context, err error, daemonOrigin string, forwarded bool) string {
	switch {
	case errors.Is(context.Cause(ctx), contract.ErrHTTPRequestDeadline):
		return mcpCancelOriginCallerDeadline
	case errors.Is(context.Cause(ctx), contract.ErrHTTPRequestCanceled):
		return mcpCancelOriginClientDisconnect
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return mcpCancelOriginCallerDeadline
	case errors.Is(ctx.Err(), context.Canceled):
		return mcpCancelOriginMCPCancel
	case daemonOrigin != "":
		return daemonOrigin
	case errors.Is(err, vector.ErrEmbeddingTimeout):
		return mcpCancelOriginEmbeddingTimeout
	case forwarded && (errors.Is(err, context.DeadlineExceeded) || isNetTimeout(err)):
		return mcpCancelOriginDaemonTimeout
	case errors.Is(err, context.DeadlineExceeded), isNetTimeout(err):
		return mcpCancelOriginCallerDeadline
	case errors.Is(err, context.Canceled):
		return mcpCancelOriginClientDisconnect
	default:
		return ""
	}
}

func searchDeadlineToolError(
	ctx context.Context,
	err error,
	tool string,
	mode string,
	scoped bool,
	limit int,
	forwarded bool,
	diag searchPhaseDiagnostics,
) (*contract.Result, bool) {
	code, ok := classifyMCPSearchDeadlineError(ctx, err)
	if !ok {
		return nil, false
	}

	var daemonOrigin string
	if daemonDiag, hasDaemon := daemonclient.DecodeSearchPhaseDiagnostics(err); hasDaemon {
		diag.Phase = daemonDiag.Phase
		if daemonDiag.Accelerator != "" {
			diag.Accelerator = daemonDiag.Accelerator
		}
		daemonOrigin = daemonDiag.CancellationOrigin
		if daemonDiag.QueryEmbeddingMS > 0 {
			diag.QueryEmbeddingMS = daemonDiag.QueryEmbeddingMS
		}
		if daemonDiag.SeedLookupMS > 0 {
			diag.SeedLookupMS = daemonDiag.SeedLookupMS
		}
		if daemonDiag.RetrievalMS > 0 {
			diag.RetrievalMS = daemonDiag.RetrievalMS
		}
		if daemonDiag.HydrationMS > 0 {
			diag.HydrationMS = daemonDiag.HydrationMS
		}
	}
	diag.CancellationOrigin = mcpCancellationOrigin(ctx, err, daemonOrigin, forwarded)
	summary := mcpSearchDeadlineSummary(code, diag.CancellationOrigin)

	slog.Warn("MCP vector search interrupted",
		"tool", tool,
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
		"daemon_forwarding_ms", diag.DaemonForwardingMS,
	)

	encoded, marshalErr := json.Marshal(diag)
	if marshalErr != nil {
		return contract.ErrorResult(fmt.Sprintf("%s: %s", code, summary)), true
	}
	return contract.ErrorResult(fmt.Sprintf("%s: %s (%s)", code, summary, string(encoded))), true
}
