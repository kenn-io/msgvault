package cmd

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/textutil"
	"go.kenn.io/msgvault/internal/timeline"
)

type timelineClient interface {
	Timeline(ctx context.Context, req timeline.Request) (*timeline.Timeline, string, error)
}

var timelineOpen = func(ctx context.Context) (timelineClient, func(), error) {
	client, _, err := OpenHTTPStore(ctx)
	if err != nil {
		return nil, nil, err
	}
	return client, func() { _ = client.Close() }, nil
}

func init() {
	rootCmd.AddCommand(newTimelineCommand())
}

func newTimelineCommand() *cobra.Command {
	var req timeline.Request
	var jsonOutput bool
	command := &cobra.Command{
		Use:     "timeline",
		PreRunE: refuseBlankFlags("date", "from", "to", "with", "around"),
		Short:   "Read activity by day, person, or anchor",
		Long:    "Read a bounded timeline of archived messages, meetings, loops, and notes.\nUse an entry's open targets to read its details.",
		Args:    cobra.NoArgs,
		Example: "  msgvault timeline\n  msgvault timeline --with person:7\n  msgvault timeline --around msg:42 --before 5 --after 5\n  msgvault timeline --json",
	}
	flags := command.Flags()
	flags.StringVar(&req.Date, "date", "", "One local date (YYYY-MM-DD)")
	flags.StringVar(&req.From, "from", "", "First local date, inclusive; requires --to")
	flags.StringVar(&req.To, "to", "", "Last local date, inclusive; requires --from")
	flags.IntVar(&req.Days, "days", 0, "Days ending today (1-31); defaults to two without other date bounds")
	flags.StringVar(&req.With, "with", "", "Person, participant, email, or exact display name reference")
	flags.StringVar(&req.Around, "around", "", "Message, conversation, event, date, or RFC3339 datetime reference")
	flags.IntVar(&req.Before, "before", timeline.DefaultNeighbors, "Anchor neighbors before the target (0-50)")
	flags.IntVar(&req.After, "after", timeline.DefaultNeighbors, "Anchor neighbors after the target (0-50)")
	flags.BoolVar(&jsonOutput, flagJSON, false, "Output compact JSON instead of Markdown")
	command.RunE = func(cmd *cobra.Command, _ []string) error {
		if cmd.Flags().Changed("days") && req.Days == 0 {
			return errors.New("--days must be between 1 and 31")
		}
		req.BeforeSet = cmd.Flags().Changed("before")
		req.AfterSet = cmd.Flags().Changed("after")
		client, closeClient, err := timelineOpen(cmd.Context())
		if err != nil {
			return err
		}
		defer closeClient()
		req.Format = "markdown"
		if jsonOutput {
			req.Format = "json"
		}
		result, markdown, err := client.Timeline(cmd.Context(), req)
		if err != nil {
			if ambiguous, ok := errors.AsType[*timeline.ErrAmbiguousReference](err); ok {
				for _, candidate := range ambiguous.Candidates {
					var ref string
					if candidate.PersonID > 0 {
						ref = fmt.Sprintf("person:%d", candidate.PersonID)
					} else if candidate.ParticipantID > 0 {
						ref = fmt.Sprintf("participant:%d", candidate.ParticipantID)
					} else {
						continue
					}
					if _, writeErr := fmt.Fprintf(cmd.ErrOrStderr(), "%s\t%s\t%s\n", ref, textutil.SanitizeTerminal(candidate.DisplayName), textutil.SanitizeTerminal(candidate.Address)); writeErr != nil {
						return fmt.Errorf("write timeline candidates: %w", writeErr)
					}
				}
			}
			return err
		}
		if !jsonOutput {
			_, err = io.WriteString(cmd.OutOrStdout(), textutil.SanitizeTerminalMultiline(markdown))
			return err
		}
		data, err := json.Marshal(result, json.Deterministic(true), json.FormatNilSliceAsNull(false), jsontext.AllowInvalidUTF8(true))
		if err != nil {
			return fmt.Errorf("encode timeline: %w", err)
		}
		_, err = cmd.OutOrStdout().Write(data)
		return err
	}
	return command
}
