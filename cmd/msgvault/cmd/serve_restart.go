package cmd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strconv"

	"go.kenn.io/kit/atomicfile"
	"go.kenn.io/msgvault/internal/config"
)

var errRestart = errors.New("daemon restart requested")

func validateRestartListener(fresh, configured *config.Config, bind string, port int) error {
	if cmp.Or(fresh.Server.BindAddr, defaultDaemonBindAddr) != bind {
		return restartListenerChangedError("server.bind_addr")
	}
	if fresh.Server.APIPort != configured.Server.APIPort && fresh.Server.APIPort != 0 && fresh.Server.APIPort != port {
		return restartListenerChangedError("server.api_port")
	}
	return nil
}

func recordRestart(ctx context.Context, state *invocation, fresh *config.Config, port int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// Keep the current port if the user removed a fixed api_port before
	// clicking Restart now or if serve.port is missing.
	if fresh.Server.APIPort == 0 {
		if err := atomicfile.WriteFile(servePortPath(state.cfg.Data.DataDir), []byte(strconv.Itoa(port)+"\n")); err != nil {
			return fmt.Errorf("save server port: %w", err)
		}
	}
	state.restart.Store(true)
	return nil
}
