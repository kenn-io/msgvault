package cmd

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"

	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/mcpdiscovery"
)

var errMCPServerKeyChanged = errors.New("the API key of the daemon changed, and this MCP server still accepts the old one; start `msgvault mcp --http` again to use the new key")

// openMCPHTTPStore gives a long-lived local proxy the same runtime discovery
// policy as a fresh CLI invocation. Configured remote and delegated endpoints
// retain their fixed URL and authentication behavior.
//
// keyChanged, if set, is called when a restarted daemon has another API key. The
// client then does not connect again.
func openMCPHTTPStore(ctx context.Context, keyChanged func(error)) (*daemonclient.Client, HTTPStoreInfo, error) {
	client, info, err := OpenHTTPStore(ctx)
	if err != nil {
		return nil, info, err
	}
	// MCP tool calls return daemon busy errors directly to the caller instead
	// of printing interactive CLI wait notices or blocking until client timeout.
	client.SetBusyNotifier(nil)
	client.SetBusyWaitLimit(-1)
	if info.Kind != HTTPStoreLocalDaemon {
		return client, info, nil
	}
	invocation := invocationFromContext(ctx)
	// Discovery refreshes credentials. Keep those mutations private to the
	// serialized resolver rather than changing the shared invocation config.
	cfg := *invocation.cfg
	startKey := cfg.Server.AuthenticationKey()
	client.EnableLocalDaemonRecovery(func(ctx context.Context) (daemonclient.LocalDaemonEndpoint, error) {
		// MCP tool contexts carry request cancellation but not command metadata.
		// Reattach the original invocation so a replacement daemon honors flags
		// such as --config while retaining the request's cancellation chain.
		resolveCtx := withInvocation(ctx, invocation)
		runtime, _, err := ensureLocalDaemonRuntimeWithStartupCacheIntent(resolveCtx, &cfg, startupCacheBuildIntentNone)
		if err != nil {
			return daemonclient.LocalDaemonEndpoint{}, err
		}
		if err := cfg.ResolveServerKey(); err != nil {
			return daemonclient.LocalDaemonEndpoint{}, fmt.Errorf("refresh daemon API key: %w", err)
		}
		if keyChanged != nil && cfg.Server.AuthenticationKey() != startKey {
			keyChanged(errMCPServerKeyChanged)
			return daemonclient.LocalDaemonEndpoint{}, errMCPServerKeyChanged
		}
		endpoint := daemonclient.LocalDaemonEndpoint{
			URL: urlFromDaemonRuntime(runtime), APIKey: cfg.Server.AuthenticationKey(),
			RuntimeToken: runtime.Record.Metadata[runtimeShutdownToken],
		}
		if err := mcpdiscovery.UpdateBackendURL(filepath.Join(cfg.HomeDir, "mcp"), endpoint.URL); err != nil {
			slog.Warn("update MCP backend discovery", "error", err)
		}
		return endpoint, nil
	})
	return client, info, nil
}
