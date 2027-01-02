package cmd

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"

	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonanalytics"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/mcpdiscovery"
	"go.uber.org/fx"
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
	client.EnableLocalDaemonRecovery(mcpDaemonResolver(invocationFromContext(ctx), keyChanged))
	return client, info, nil
}

// Only predict a replacement when every live owner would be upgraded.
// A lock alone can also mean another command is starting the daemon.
func mcpDaemonUpgradePending(ctx context.Context, cfg *config.Config) bool {
	policy := localDaemonRestartPolicy(cfg, cfg.DaemonConfigError())
	records, held, err := inspectDaemonRuntimeRecords(ctx, cfg.Data.DataDir)
	if err != nil || !held {
		return false
	}
	found := false
	for _, rec := range records {
		// Only startup records can survive a mismatch without proving identity.
		if rec.Metadata[runtimeStartupPhase] != "" && runtimeRecordIdentityMismatched(rec) {
			continue
		}
		rt := daemonRuntimeFromRecord(rec)
		upgrade := shouldUpgradeDaemonRuntimeWithPolicy
		if daemonRuntimeCompatibilityError(rt) != nil {
			upgrade = shouldUpgradeIncompatibleDaemonRuntimeWithPolicy
		}
		if !upgrade(rt, Version, policy) {
			return false
		}
		found = true
	}
	return found
}

func openUpgradingMCPStore(ctx context.Context, lc fx.Lifecycle, cancel context.CancelCauseFunc) (*daemonclient.Client, error) {
	state := invocationFromContext(ctx)
	// Port zero forces the first request through local recovery without
	// sending credentials or a request to the retiring daemon.
	client, err := newDaemonCLIClient(ctx, daemonclient.Config{
		URL: "http://127.0.0.1:0", AllowInsecure: true, BusyWaitLimit: -1,
		HTTPClient: provedDaemonHTTPClient(currentDaemonRecords(state.cfg.Data.DataDir)),
	})
	if err != nil {
		return nil, err
	}
	lc.Append(fx.StopHook(client.Close))
	resolve := mcpDaemonResolver(state, nil)
	var ready chan struct{}
	lc.Append(fx.Hook{
		OnStart: func(context.Context) error {
			ready = make(chan struct{})
			go func() {
				defer close(ready)
				if _, err := resolve(ctx); err != nil {
					cancel(fmt.Errorf("open daemon: %w", err))
				}
			}()
			return nil
		},
		OnStop: func(context.Context) error {
			// A stdio disconnect must not abandon the archive after stopping its owner.
			if ready != nil {
				<-ready
				if cause := context.Cause(ctx); cause != nil {
					return fmt.Errorf("MCP daemon upgrade: %w", cause)
				}
			}
			return nil
		},
	})
	client.EnableLocalDaemonRecovery(func(ctx context.Context) (daemonclient.LocalDaemonEndpoint, error) {
		select {
		case <-ctx.Done():
			return daemonclient.LocalDaemonEndpoint{}, ctx.Err()
		case <-ready:
			// The replacement may have restarted before the first tool call.
			return resolve(ctx)
		}
	})
	return client, nil
}

func mcpDaemonResolver(invocation *invocation, keyChanged func(error)) func(context.Context) (daemonclient.LocalDaemonEndpoint, error) {
	// Discovery refreshes credentials. Keep those mutations private to the
	// serialized resolver rather than changing the shared invocation config.
	cfg := *invocation.cfg
	startKey := cfg.Server.AuthenticationKey()
	return func(ctx context.Context) (daemonclient.LocalDaemonEndpoint, error) {
		// MCP tool contexts carry request cancellation but not command metadata.
		// Reattach the original invocation so a replacement daemon honors flags
		// such as --config while retaining the request's cancellation chain.
		resolveCtx := withInvocation(ctx, invocation)
		runtime, _, err := ensureLocalDaemonRuntimeWithStartupCacheIntent(resolveCtx, &cfg, daemonanalytics.IntentNone)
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
	}
}
