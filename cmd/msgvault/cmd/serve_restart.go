package cmd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/config"
)

const restartPortEnv = "MSGVAULT_RESTART_PORT"

func restartPortPath(dataDir string) string { return filepath.Join(dataDir, "serve.restart-port") }

func validateRestartListener(fresh, configured *config.Config, bind string, port int) error {
	originalBind, err := config.ResolveBindAddress(configured.Server.BindAddr)
	if err != nil {
		return err
	}
	freshBind := cmp.Or(fresh.Server.BindAddr, defaultDaemonBindAddr)
	if freshBind != cmp.Or(originalBind, defaultDaemonBindAddr) && freshBind != bind {
		return restartListenerChangedError("server.bind_addr")
	}
	if fresh.Server.APIPort != configured.Server.APIPort && fresh.Server.APIPort != 0 && fresh.Server.APIPort != port {
		return restartListenerChangedError("server.api_port")
	}
	return nil
}

func recordRestart(ctx context.Context, state *invocation, port int) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	state.restart.Store(&restartError{port: port})
	return nil
}

func restartServeConfig(cmd *cobra.Command, state *invocation) (*config.Config, config.RuntimeOverrides, error) {
	cfg := state.cfg
	overrides := serveRuntimeOverrides(cmd)
	restartAddress, err := os.ReadFile(restartPortPath(cfg.Data.DataDir))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, overrides, fmt.Errorf("read restart listener: %w", err)
	}
	if err == nil {
		bind, portString, splitErr := net.SplitHostPort(string(restartAddress))
		if splitErr != nil {
			return nil, overrides, fmt.Errorf("invalid restart listener: %w", splitErr)
		}
		port, parseErr := strconv.Atoi(portString)
		if parseErr != nil || port < 1 || port > 65535 || bind == "" {
			return nil, overrides, errors.New("invalid restart listener")
		}
		overrides.BindAddr, overrides.APIPort = &bind, &port
		cfg, err = config.LoadWithOverrides(state.options.cfgFile, state.options.homeDir, overrides)
		if err != nil {
			return nil, overrides, err
		}
		state.cfg = cfg
	}
	_, err = cfg.ResolveServerBindAddress()
	return cfg, overrides, err
}

type restartError struct {
	port int
}

func (r *restartError) Error() string { return "daemon restart requested" }
