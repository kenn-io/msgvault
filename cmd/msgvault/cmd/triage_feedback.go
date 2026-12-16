package cmd

import (
	"fmt"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/textutil"
)

func init() {
	rootCmd.AddCommand(newTriageFeedbackCommand())
}

func newTriageFeedbackCommand() *cobra.Command {
	root := &cobra.Command{Use: "triage-feedback", Short: "Record explicit triage corrections and manage local exclusions"}
	var asJSON bool
	root.PersistentFlags().BoolVar(&asJSON, flagJSON, false, "Output as JSON")
	for _, op := range []struct{ use, short string }{
		{"add", "Record a correction for a shared category"},
		{cmdUseList, "Inspect active exclusions and sweep rollbacks"},
		{"remove <id>", "Remove an active exclusion"},
		{"reconfirm <id>", "Restore a rolled-back exclusion after a sweep"},
	} {
		var filter store.TriageFilter
		var batch bool
		var conversationID int64
		command := &cobra.Command{Use: op.use, Short: op.short, Args: cobra.NoArgs}
		switch command.Name() {
		case "add", cmdUseList:
			flags := command.Flags()
			flags.StringVar(&filter.IdentifierType, "identifier-type", "", "Handle type such as email, phone or signal")
			flags.StringVar(&filter.Identifier, "identifier", "", "Exact address or handle")
			flags.StringVar(&filter.Category, "category", "", "Shared category name")
			command.MarkFlagsRequiredTogether("identifier-type", "identifier")
			if command.Name() == "add" {
				_ = command.MarkFlagRequired("identifier-type")
				_ = command.MarkFlagRequired("identifier")
				_ = command.MarkFlagRequired("category")
				flags.BoolVar(&batch, "batch", false, "Log without learning an exclusion. Counts toward the ten-correction threshold and can undo same-category exclusions learned in the last 15 minutes.")
				flags.Int64Var(&conversationID, "conversation-id", 0, "Archive thread or chat ID")
			}
		default:
			command.Args = cobra.ExactArgs(1)
		}
		command.RunE = func(cmd *cobra.Command, args []string) error {
			var id int64
			if len(args) > 0 {
				var err error
				id, err = positivePersonCLIArg(cmd, args[0], "exclusion")
				if err != nil {
					return err
				}
			}
			for _, name := range []string{"category", "identifier-type", "identifier"} {
				if cmd.Flags().Changed(name) && strings.TrimSpace(cmd.Flags().Lookup(name).Value.String()) == "" {
					return usageErr(cmd, fmt.Errorf("--%s must not be empty", name))
				}
			}
			ctx := cmd.Context()
			client, _, err := OpenHTTPStore(ctx)
			if err != nil {
				return err
			}
			defer func() { _ = client.Close() }()
			out := cmd.OutOrStdout()
			var result any
			switch cmd.Name() {
			case "remove":
				if err := client.RemoveTriageExclusion(ctx, id); err != nil {
					return err
				}
				if !asJSON {
					_, err = fmt.Fprintf(out, "Removed exclusion %d\n", id)
					return wrapError(err, "write exclusion removal confirmation")
				}
				result = map[string]int64{"removed_id": id}
			case cmdUseList:
				list, err := client.ListTriageExclusions(ctx, filter)
				if err != nil {
					return err
				}
				if !asJSON {
					writer := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
					_, _ = fmt.Fprintln(writer, "ID\tSTATE\tBATCH\tCATEGORY\tHANDLE\tPERSON UID\tSOURCE\tCREATED\tCONVERSATION\tROLLBACK")
					for _, row := range list.Exclusions {
						conversation, rollback := "-", "-"
						if row.ConversationID != nil {
							conversation = strconv.FormatInt(*row.ConversationID, 10)
						}
						if row.RolledBackAt != nil && row.RolledBackBy != nil {
							rollback = fmt.Sprintf("by %d at %s", *row.RolledBackBy, row.RolledBackAt.Format(time.RFC3339))
						}
						_, _ = fmt.Fprintf(writer, "%d\t%s\t%t\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", row.ID, row.State, row.Batch, textutil.SanitizeTerminal(row.Category), textutil.SanitizeTerminal(row.IdentifierType+":"+row.Identifier), textutil.SanitizeTerminal(row.PersonUID), row.Source, row.CreatedAt.Format(time.RFC3339), conversation, rollback)
					}
					return writer.Flush()
				}
				result = list
			default:
				in := store.TriageFeedbackInput{Source: "human", Category: filter.Category, IdentifierType: filter.IdentifierType, Identifier: filter.Identifier, Batch: batch}
				if cmd.Flags().Changed("conversation-id") {
					in.ConversationID = &conversationID
				}
				if id > 0 {
					in.ReconfirmID = &id
				}
				row, err := client.RecordTriageFeedback(ctx, in)
				if err != nil {
					return err
				}
				if !asJSON {
					if _, err := fmt.Fprintf(out, "Feedback %d: %s\n", row.ID, textutil.SanitizeTerminal(row.Outcome)); err != nil {
						return wrapError(err, "write triage feedback confirmation")
					}
					if len(row.RolledBackIDs) > 0 {
						_, err = fmt.Fprintf(out, "Rolled back exclusions %v\n", row.RolledBackIDs)
						return wrapError(err, "write rolled-back exclusion IDs")
					}
					return nil
				}
				result = row
			}
			return printJSONTo(out, result)
		}
		root.AddCommand(command)
	}
	return root
}
