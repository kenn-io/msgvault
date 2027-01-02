package cmd

import (
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/clioutput"
	msgsync "go.kenn.io/msgvault/internal/sync"
)

var acquisitionStateLabels = map[string]string{
	msgsync.AcquisitionActive:        "still failing",
	msgsync.AcquisitionResolved:      "fixed",
	msgsync.AcquisitionDeferred:      "deferred",
	msgsync.AcquisitionHistorical:    "retired",
	msgsync.AcquisitionIndeterminate: "unknown",
}

func init() { rootCmd.AddCommand(newDiagnoseAcquisitionCmd()) }

func newDiagnoseAcquisitionCmd() *cobra.Command {
	var sourceID int64
	var all bool
	command := &cobra.Command{
		Use:   "diagnose-acquisition --source-id ID",
		Short: "List Gmail acquisition failures",
		Args:  cobra.NoArgs,
	}
	clioutput.BindResult(command, func(cmd *cobra.Command, _ []string) ([]msgsync.AcquisitionDiagnosticItem, error) {
		ctx := cmd.Context()
		if IsRemoteMode(invocationFromContext(ctx)) {
			return nil, errors.New("diagnose-acquisition requires a local archive; use --local when remote.url is configured")
		}
		st, cleanup, err := openReadOnlyStoreForInvocation(ctx, invocationFromContext(ctx))
		if err != nil {
			return nil, err
		}
		defer cleanup()
		items, err := msgsync.DiagnoseAcquisitionContext(ctx, st, sourceID)
		if err != nil {
			return nil, err
		}
		if !all {
			items = slices.DeleteFunc(items, func(item msgsync.AcquisitionDiagnosticItem) bool {
				return item.State != msgsync.AcquisitionActive && item.State != msgsync.AcquisitionDeferred
			})
		}
		return items, nil
	}, clioutput.WriteIndentedJSON, func(w io.Writer, items []msgsync.AcquisitionDiagnosticItem) error {
		if len(items) == 0 {
			empty := "No pending acquisition failures."
			if all {
				empty = "No recorded acquisition failures."
			}
			if _, err := fmt.Fprintln(w, empty); err != nil {
				return fmt.Errorf("write acquisition diagnostic: %w", err)
			}
			return nil
		}
		for _, item := range items {
			if _, err := fmt.Fprintf(w, "%s\t%s\t%s\n", item.SourceMessageID, acquisitionStateLabels[item.State], msgsync.AcquisitionFailureDescription(item.ErrorKind)); err != nil {
				return fmt.Errorf("write acquisition diagnostic: %w", err)
			}
		}
		return nil
	})
	command.Flags().Lookup(flagJSON).Usage = "Emit JSON"
	command.Flags().Int64Var(&sourceID, "source-id", 0, "Gmail source ID (required)")
	command.Flags().BoolVar(&all, "all", false, "Include fixed, retired, and unknown failures")
	_ = command.MarkFlagRequired("source-id")
	return command
}
