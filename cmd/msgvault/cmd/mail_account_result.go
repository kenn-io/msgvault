package cmd

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"os"

	"github.com/spf13/cobra"
)

// --result-json adds a machine-readable result line to account registration output.
func registerMailAccountResultFlag(cmd *cobra.Command) {
	cmd.Flags().Bool("result-json", false, "Print the registered source as JSON")
}

func printMailAccountResult(cmd *cobra.Command, sourceID int64) error {
	selected, err := cmd.Flags().GetBool("result-json")
	if err != nil || !selected {
		return err
	}
	return json.MarshalEncode(jsontext.NewEncoder(os.Stdout), struct {
		SourceID int64 `json:"source_id"`
	}{SourceID: sourceID})
}
