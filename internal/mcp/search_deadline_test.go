//go:build fts5 && sqlite_vec

package mcp

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/mcp/messages"
)

func TestRequestCancellationMiddlewarePreservesDeadlineAndOrigin(t *testing.T) {
	t.Run("http deadline preserves DeadlineExceeded and caller_deadline origin", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			reqCtx, cancelReq := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancelReq()

			method := requestCancellationMiddleware(reqCtx)(func(ctx context.Context, _ string, _ sdkmcp.Request) (sdkmcp.Result, error) {
				<-ctx.Done()
				require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
				assert.Equal(t, messages.CancelOriginCallerDeadline, messages.CancellationOrigin(ctx, ctx.Err(), "", false))
				return nil, ctx.Err()
			})
			_, err := method(t.Context(), "tools/call", nil)
			require.ErrorIs(t, err, context.DeadlineExceeded)
		})
	})

	t.Run("http disconnect sets client_disconnect origin", func(t *testing.T) {
		reqCtx, cancelReq := context.WithCancel(t.Context())
		cancelReq()

		method := requestCancellationMiddleware(reqCtx)(func(ctx context.Context, _ string, _ sdkmcp.Request) (sdkmcp.Result, error) {
			require.ErrorIs(t, ctx.Err(), context.Canceled)
			assert.Equal(t, messages.CancelOriginClientDisconnect, messages.CancellationOrigin(ctx, ctx.Err(), "", false))
			return nil, ctx.Err()
		})
		_, err := method(t.Context(), "tools/call", nil)
		require.ErrorIs(t, err, context.Canceled)
	})

	t.Run("sdk cancel sets mcp_cancel origin", func(t *testing.T) {
		sdkCtx, cancelSDK := context.WithCancel(t.Context())
		cancelSDK()

		method := requestCancellationMiddleware(t.Context())(func(ctx context.Context, _ string, _ sdkmcp.Request) (sdkmcp.Result, error) {
			require.ErrorIs(t, ctx.Err(), context.Canceled)
			assert.Equal(t, messages.CancelOriginMCPCancel, messages.CancellationOrigin(ctx, ctx.Err(), "", false))
			return nil, ctx.Err()
		})
		_, err := method(sdkCtx, "tools/call", nil)
		require.ErrorIs(t, err, context.Canceled)
	})
}
