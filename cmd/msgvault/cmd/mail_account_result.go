package cmd

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"

	"github.com/spf13/cobra"
)

// --result-json adds a machine-readable result line to account registration output.
func registerMailAccountResultFlag(cmd *cobra.Command) {
	cmd.Flags().Bool("result-json", false, "Print the registered source as JSON")
}

func printMailAccountResult(cmd *cobra.Command, sourceID int64, identifier string) error {
	selected, err := cmd.Flags().GetBool("result-json")
	if err != nil {
		return fmt.Errorf("read result-json flag: %w", err)
	}
	if !selected {
		return nil
	}
	return json.MarshalEncode(jsontext.NewEncoder(cmd.OutOrStdout()), struct {
		SourceID   int64  `json:"source_id"`
		Identifier string `json:"identifier"`
	}{SourceID: sourceID, Identifier: identifier})
}
