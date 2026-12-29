package cmd

import (
	"context"
	"errors"
	"strconv"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/config"
)

func addServeConfigFlags(cmd *cobra.Command) {
	cmd.Flags().Bool("mcp-allow-writes", false, "Expose the independent /mcp/writes catalog for trusted owner bearer clients")
	addMCPWriteFlags(cmd, "mcp-")
	cmd.Flags().String("bind", "", "Bind address or iface:NAME (overrides environment and config)")
	cmd.Flags().Int("port", 0, "HTTP API port (0 reuses the last automatic port if available; overrides environment and config)")
}

func serveRuntimeOverrides(cmd *cobra.Command) config.RuntimeOverrides {
	var overrides config.RuntimeOverrides
	if cmd.Name() != "serve" {
		return overrides
	}
	if flag := cmd.Flags().Lookup("bind"); flag != nil && flag.Changed {
		value, _ := cmd.Flags().GetString("bind") // Cobra has validated the declared string flag.
		overrides.BindAddr = &value
	}
	if flag := cmd.Flags().Lookup("port"); flag != nil && flag.Changed {
		value, _ := cmd.Flags().GetInt("port") // Cobra has validated the declared integer flag.
		overrides.APIPort = &value
	}
	return overrides
}

func resolveServeBind(address string) (string, error) {
	return config.ResolveBindAddress(address)
}

func prepareServeConfig(cfg *config.Config) error {
	if cfg == nil {
		return errors.New("configuration is unavailable")
	}
	if _, err := cfg.ResolveServerBindAddress(); err != nil {
		return err
	}
	return cfg.ValidateServerKey()
}

// daemonRuntimeChildEnv keeps serve flags effective when children reload config.
// It also names the loaded home directory: a relative MSGVAULT_HOME would mean
// another place in a child that runs in the caller's directory.
func daemonRuntimeChildEnv(ctx context.Context, env []string) []string {
	state := invocationFromContext(ctx)
	if state == nil || state.cfg == nil {
		return env
	}
	bind := state.cfg.Server.BindAddr
	if bind == "" {
		bind = defaultDaemonBindAddr
	}
	if state.cfg.HomeDir != "" {
		env = append(env, "MSGVAULT_HOME="+state.cfg.HomeDir)
	}
	// exec.Cmd uses the last value for a duplicate environment key.
	return append(env,
		"MSGVAULT_BIND_ADDR="+bind,
		"MSGVAULT_API_PORT="+strconv.Itoa(state.cfg.Server.APIPort),
	)
}
