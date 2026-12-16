package cmd

import (
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/textutil"
)

func newSyncBeeperReplacementsCmd() *cobra.Command {
	var sourceID int64
	var specs []string
	var apply, undo, asJSON bool
	cmd := &cobra.Command{
		Use: "replacements", Short: "List, preview or undo links between replaced Beeper rooms",
		Long: `Group explicitly mapped archive conversation IDs inside one Beeper source.
With no pairs, list links. With pairs, preview changes unless --yes is set.
Messages stay in their original rooms. No copies are hidden.`,
		Example: `  msgvault sync-beeper replacements --source-id 7 --pair 41=58 --pair 58=73
  msgvault sync-beeper replacements --source-id 7 --pair 41=58 --undo --yes`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if sourceID <= 0 {
				return usageErr(cmd, errors.New("a positive --source-id is required"))
			}
			if len(specs) == 0 && (apply || undo) {
				return usageErr(cmd, errors.New("--undo and --yes require --pair"))
			}
			req := store.BeeperReplacementRequest{SourceID: sourceID, Apply: apply, Undo: undo}
			for _, spec := range specs {
				left, right, _ := strings.Cut(spec, "=")
				old, err1 := strconv.ParseInt(left, 10, 64)
				next, err2 := strconv.ParseInt(right, 10, 64)
				if err1 != nil || err2 != nil || old <= 0 || next <= 0 {
					return usageErr(cmd, fmt.Errorf("invalid --pair %q: expected positive archive IDs OLD=NEW", spec))
				}
				req.Pairs = append(req.Pairs, store.BeeperReplacementPair{OldID: old, NewID: next})
			}
			if !isDaemonCLISubprocess() {
				return runDaemonCLICommandHTTPFromCobra(cmd, args)
			}
			// Only the link table and derived revision change. No provider or policy initialization.
			st, cleanup, err := openInitializedStoreForInvocation(cmd.Context(), invocationFromCommand(cmd))
			if err != nil {
				return err
			}
			defer cleanup()
			report, err := st.BeeperReplacementsContext(cmd.Context(), req)
			if err != nil && len(report.Conflicts) == 0 {
				return err
			}
			return errors.Join(err, writeBeeperReplacements(cmd.OutOrStdout(), report, asJSON))
		},
	}
	cmd.Flags().Int64Var(&sourceID, "source-id", 0, "Beeper archive source ID (required)")
	cmd.Flags().StringArrayVar(&specs, "pair", nil, "Old and new archive conversation IDs, OLD=NEW (repeatable)")
	cmd.Flags().BoolVar(&apply, "yes", false, "Commit the proposed changes")
	cmd.Flags().BoolVar(&undo, "undo", false, "Remove the specified direct links")
	cmd.Flags().BoolVar(&asJSON, flagJSON, false, "Output the report as JSON")
	return cmd
}

func writeBeeperReplacements(w io.Writer, report store.BeeperReplacementReport, asJSON bool) error {
	if asJSON {
		return printJSONTo(w, report)
	}
	room := func(r store.BeeperReplacementRoom) string {
		key := textutil.SanitizeTerminal(r.RoomKey)
		if r.OriginalConversationID != "" {
			key += " (original " + textutil.SanitizeTerminal(r.OriginalConversationID) + ")"
		}
		return fmt.Sprintf("%d %s [%d messages]", r.ID, key, r.Messages)
	}
	var out strings.Builder
	fmt.Fprintf(&out, "Beeper source %d • %s • %s\n", report.SourceID, report.Operation, report.State)
	for _, p := range report.Pairs {
		fmt.Fprintf(&out, "  %s -> %s", room(p.Old), room(p.New))
		if p.TerminalID != 0 {
			fmt.Fprintf(&out, ", terminal %d [%d messages]", p.TerminalID, p.GroupMessages)
		}
		out.WriteByte('\n')
	}
	for _, conflict := range report.Conflicts {
		fmt.Fprintf(&out, "  %s\n", conflict)
	}
	out.WriteString("0 copies hidden (no provider message ID archived)\n")
	_, err := io.WriteString(w, out.String())
	return err
}
