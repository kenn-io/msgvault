package cmd

import (
	"errors"
	"fmt"
	"os"
	"strconv"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/muesli/hook"
)

var muesliHookInstall string
var muesliHookCmd = &cobra.Command{
	Use: "muesli-hook", Short: "Sync the meeting named by a Muesli completion event", Args: cobra.NoArgs,
	Example: `  msgvault muesli-hook < completion-event.json
  msgvault muesli-hook --install /path/to/launchers`,
	RunE: func(cmd *cobra.Command, _ []string) error {
		if muesliHookInstall != "" {
			executable, err := os.Executable()
			if err != nil {
				return fmt.Errorf("install Muesli hook: %w", err)
			}
			path, err := hook.Install(muesliHookInstall, executable, os.Args[0])
			if err == nil {
				_, _ = fmt.Fprintln(cmd.OutOrStdout(), path)
			}
			return err
		}
		id, err := hook.Decode(cmd.InOrStdin())
		if err != nil {
			return err
		}
		state := invocationFromCommand(cmd)
		if state == nil || state.cfg == nil {
			return errors.New("configuration is unavailable")
		}
		sources, err := muesliSources(state.cfg).selected(nil)
		if err != nil {
			return err
		}
		if len(sources) != 1 {
			return errors.New("muesli completion hook requires exactly one configured source")
		}
		if isRemoteModeFor(state) {
			return runMuesliClientSync(cmd, nil, id)
		}
		return runDaemonCLICommandHTTPWithEnv(cmd, []string{"sync-muesli", sources[0].Identifier, "--meeting-id", strconv.FormatInt(id, 10)}, nil, false, false)
	},
}

func init() {
	muesliHookCmd.Flags().StringVar(&muesliHookInstall, "install", "", "create the native executable symlink in this directory")
	rootCmd.AddCommand(muesliHookCmd)
}
