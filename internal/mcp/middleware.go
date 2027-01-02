package mcp

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"reflect"
	"slices"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/time/rate"

	"go.kenn.io/msgvault/internal/mcp/contract"
)

const (
	httpToolCallsPerSecond      = 20
	httpToolCallBurst           = 40
	httpConcurrentToolCalls     = 8
	stdioToolCallsPerSecond     = 100
	stdioToolCallBurst          = 100
	stdioConcurrentToolCalls    = 16
	discoveryCacheTTLMillis     = 3_600_000
	listCacheTTLMillis          = 300_000
	attachmentCacheTTLMillis    = 60_000
	invocationLimitErrorMessage = "server is busy; retry this tool call later"
	resourceLimitErrorCode      = -32000
	resourceLimitErrorMessage   = "server is busy; retry this resource read later"
)

var w3cPropagator = propagation.NewCompositeTextMapPropagator(
	propagation.TraceContext{},
	propagation.Baggage{},
)

type invocationPolicy struct {
	limiter   *rate.Limiter
	semaphore chan struct{}
}

func newInvocationPolicy(callsPerSecond rate.Limit, burst, concurrent int) *invocationPolicy {
	return &invocationPolicy{
		limiter:   rate.NewLimiter(callsPerSecond, burst),
		semaphore: make(chan struct{}, concurrent),
	}
}

func newHTTPInvocationPolicy() *invocationPolicy {
	return newInvocationPolicy(httpToolCallsPerSecond, httpToolCallBurst, httpConcurrentToolCalls)
}

func newStdioInvocationPolicy() *invocationPolicy {
	return newInvocationPolicy(stdioToolCallsPerSecond, stdioToolCallBurst, stdioConcurrentToolCalls)
}

// requestCancellationMiddleware joins the SDK method lifetime to its HTTP
// request without replacing SDK values or explicit MCP cancellation. This is
// safe for our stateless JSON responses, including older protocol clients that
// the SDK's PropagateRequestCancellation option does not cover.
func requestCancellationMiddleware(requestContext context.Context) sdkmcp.Middleware {
	return func(next sdkmcp.MethodHandler) sdkmcp.MethodHandler {
		return func(ctx context.Context, method string, req sdkmcp.Request) (sdkmcp.Result, error) {
			deadline, hasDeadline := requestContext.Deadline()
			if hasDeadline {
				var deadlineCancel context.CancelFunc
				ctx, deadlineCancel = context.WithDeadlineCause(ctx, deadline, contract.ErrHTTPRequestDeadline)
				defer deadlineCancel()
			}
			ctx, cancel := context.WithCancelCause(ctx)
			stop := context.AfterFunc(requestContext, func() {
				if errors.Is(requestContext.Err(), context.DeadlineExceeded) {
					if hasDeadline {
						return
					}
					cancel(contract.ErrHTTPRequestDeadline)
					return
				}
				cancel(contract.ErrHTTPRequestCanceled)
			})
			defer stop()
			defer cancel(nil)
			if err := requestContext.Err(); err != nil {
				if errors.Is(err, context.DeadlineExceeded) {
					if !hasDeadline {
						cancel(contract.ErrHTTPRequestDeadline)
					}
				} else {
					cancel(contract.ErrHTTPRequestCanceled)
				}
			}
			return next(ctx, method, req)
		}
	}
}

type httpRequestContextKey struct{}

// httpRequestContextHandler lets a shared server find the request it is serving.
// The SDK keeps context values but drops the request's cancellation and deadline.
func httpRequestContextHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), httpRequestContextKey{}, r.Context())))
	})
}

func httpRequestCancellationMiddleware(next sdkmcp.MethodHandler) sdkmcp.MethodHandler {
	return func(ctx context.Context, method string, req sdkmcp.Request) (sdkmcp.Result, error) {
		if requestContext, ok := ctx.Value(httpRequestContextKey{}).(context.Context); ok {
			return requestCancellationMiddleware(requestContext)(next)(ctx, method, req)
		}
		return next(ctx, method, req)
	}
}

func errorIsolationMiddleware(next sdkmcp.MethodHandler) sdkmcp.MethodHandler {
	return func(ctx context.Context, method string, req sdkmcp.Request) (sdkmcp.Result, error) {
		result, err := next(ctx, method, req)
		if err == nil {
			return result, nil
		}
		if _, ok := errors.AsType[*jsonrpc.Error](err); ok {
			return result, err
		}
		slog.Error("MCP method failed with unexpected error", "method", method, "error", err)
		return nil, &jsonrpc.Error{
			Code:    jsonrpc.CodeInternalError,
			Message: "internal server error",
		}
	}
}

func (p *invocationPolicy) acquire() bool {
	if p == nil {
		return true
	}
	if !p.limiter.Allow() {
		return false
	}
	select {
	case p.semaphore <- struct{}{}:
		return true
	default:
		return false
	}
}

func (p *invocationPolicy) release() {
	if p != nil {
		<-p.semaphore
	}
}

func invocationPolicyMiddleware(policy *invocationPolicy) sdkmcp.Middleware {
	return func(next sdkmcp.MethodHandler) sdkmcp.MethodHandler {
		return func(ctx context.Context, method string, req sdkmcp.Request) (sdkmcp.Result, error) {
			if method != "tools/call" && method != "resources/read" {
				return next(ctx, method, req)
			}
			if !policy.acquire() {
				if method == "resources/read" {
					return nil, &jsonrpc.Error{
						Code:    resourceLimitErrorCode,
						Message: resourceLimitErrorMessage,
					}
				}
				return invocationLimitResult(), nil
			}
			defer policy.release()
			return next(ctx, method, req)
		}
	}
}

func invocationLimitResult() *sdkmcp.CallToolResult {
	return &sdkmcp.CallToolResult{
		Content: []sdkmcp.Content{
			&sdkmcp.TextContent{Text: invocationLimitErrorMessage},
		},
		IsError: true,
	}
}

func cachePolicyMiddleware(next sdkmcp.MethodHandler) sdkmcp.MethodHandler {
	return func(ctx context.Context, method string, req sdkmcp.Request) (sdkmcp.Result, error) {
		result, err := next(ctx, method, req)
		if err != nil {
			return result, err
		}
		switch typed := result.(type) {
		case *sdkmcp.DiscoverResult:
			if method != "server/discover" {
				break
			}
			typed.TTLMs = discoveryCacheTTLMillis
			typed.CacheScope = "public"
		case *sdkmcp.ListToolsResult:
			if method != "tools/list" {
				break
			}
			typed.TTLMs = listCacheTTLMillis
			typed.CacheScope = "public"
		case *sdkmcp.ListResourcesResult:
			if method != "resources/list" {
				break
			}
			typed.TTLMs = listCacheTTLMillis
			typed.CacheScope = "public"
		case *sdkmcp.ListResourceTemplatesResult:
			if method != "resources/templates/list" {
				break
			}
			typed.TTLMs = listCacheTTLMillis
			typed.CacheScope = "public"
		case *sdkmcp.ReadResourceResult:
			if method != "resources/read" {
				break
			}
			typed.TTLMs = attachmentCacheTTLMillis
			typed.CacheScope = "private"
		}
		return result, nil
	}
}

// paramsMeta returns an inbound message's _meta map, or nil when the message
// carried no params at all.
//
// Comparing the interface against nil is not enough, and that was the bug:
// GetParams returns the Params interface, and a message sent without a "params"
// object arrives as a typed-nil pointer inside it. An interface holding a nil
// pointer is not itself nil, so the guard passed and the SDK's autogenerated
// GetMeta — promoted from an embedded Meta, so it dereferences its receiver —
// took the whole server down. Claude Code sends notifications/initialized with
// no params, which made that every connection (#629).
//
// The SDK declares Params.isNil for exactly this and does not export it, so the
// check is by reflection here. Indexing the nil result is safe for callers.
func paramsMeta(params sdkmcp.Params) map[string]any {
	if params == nil {
		return nil
	}
	if value := reflect.ValueOf(params); value.Kind() == reflect.Pointer && value.IsNil() {
		return nil
	}
	return params.GetMeta()
}

func traceMiddleware(next sdkmcp.MethodHandler) sdkmcp.MethodHandler {
	return func(ctx context.Context, method string, req sdkmcp.Request) (sdkmcp.Result, error) {
		carrier := propagation.MapCarrier{}
		meta := paramsMeta(req.GetParams())
		for _, key := range []string{"traceparent", "tracestate", "baggage"} {
			if value, ok := meta[key].(string); ok {
				carrier[key] = value
			}
		}
		ctx = w3cPropagator.Extract(ctx, carrier)
		ctx, span := otel.Tracer("go.kenn.io/msgvault/internal/mcp").Start(
			ctx,
			method,
			trace.WithSpanKind(trace.SpanKindServer),
		)
		defer span.End()
		return next(ctx, method, req)
	}
}

// familyDiscoveryMiddleware hides tools for data the archive does not hold now.
// All HTTP requests share the server, so filter the result and leave its
// registered tools alone.
func familyDiscoveryMiddleware(discover func(context.Context) *ArchiveFamilies) sdkmcp.Middleware {
	return func(next sdkmcp.MethodHandler) sdkmcp.MethodHandler {
		return func(ctx context.Context, method string, req sdkmcp.Request) (sdkmcp.Result, error) {
			result, err := next(ctx, method, req)
			if err != nil || discover == nil {
				return result, err
			}
			if listed, ok := result.(*sdkmcp.ListToolsResult); ok {
				families := discover(ctx)
				listed.Tools = slices.DeleteFunc(listed.Tools, func(tool *sdkmcp.Tool) bool { return !families.allows(tool.Name) })
			}
			return result, nil
		}
	}
}
