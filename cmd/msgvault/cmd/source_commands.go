package cmd

import (
	"github.com/spf13/cobra"
)

const sourceCommandName = "source"

// Register ordinary Cobra commands so they work before the shared grammar
// migration, which can reuse this source group when it lands.
func registerMetaSourceProvider(name, short string, commands ...*cobra.Command) {
	var source *cobra.Command
	for _, command := range rootCmd.Commands() {
		if command.Name() == sourceCommandName {
			source = command
			break
		}
	}
	if source == nil {
		source = &cobra.Command{Use: sourceCommandName, Short: "Add and sync provider sources"}
		rootCmd.AddCommand(source)
	}
	provider := &cobra.Command{Use: name, Short: short}
	provider.AddCommand(commands...)
	source.AddCommand(provider)
}
