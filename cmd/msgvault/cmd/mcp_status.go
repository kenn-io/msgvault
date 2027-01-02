package cmd

import (
	"errors"
	"fmt"
	"io"
	"path/filepath"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/clioutput"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/mcpdiscovery"
)

func newMCPStatusCommand() *cobra.Command {
	command := &cobra.Command{
		Use:   "status",
		Short: "List running HTTP MCP listeners",
		Args:  cobra.NoArgs,
		PersistentPreRunE: func(command *cobra.Command, _ []string) error {
			inv := prepareInvocation(command)
			if inv == nil {
				return errors.New("missing invocation state")
			}
			// MCP status is intentionally a config reader. It must not run the
			// root owner lifecycle, create the home directory, or initialize
			// logging just to inspect listener records.
			command.SilenceUsage = true
			return nil
		},
	}
	clioutput.BindResult(command, func(command *cobra.Command, _ []string) ([]mcpdiscovery.Endpoint, error) {
		inv := invocationFromCommand(command)
		if inv == nil {
			return nil, errors.New("missing invocation state")
		}
		cfg, err := config.LoadClientWithOverrides(inv.options.cfgFile, inv.options.homeDir, config.RuntimeOverrides{})
		if err != nil {
			return nil, err
		}
		inv.cfg = cfg
		directory := filepath.Join(cfg.HomeDir, "mcp")
		return mcpdiscovery.List(directory)
	}, clioutput.WriteCompactJSON, func(w io.Writer, endpoints []mcpdiscovery.Endpoint) error {
		if len(endpoints) == 0 {
			_, err := fmt.Fprintln(w, "No HTTP MCP listeners are running.")
			if err != nil {
				return fmt.Errorf("write MCP status: %w", err)
			}
			return nil
		}
		for _, endpoint := range endpoints {
			suffix := ""
			if endpoint.PIDUnchecked {
				suffix = ", unchecked"
			}
			if _, err := fmt.Fprintf(w, "MCP %s (pid %d%s)\n", endpoint.URL, endpoint.PID, suffix); err != nil {
				return fmt.Errorf("write MCP status: %w", err)
			}
		}
		return nil
	})
	command.Flags().Lookup(flagJSON).Usage = "Print listener discovery as JSON"
	return command
}
