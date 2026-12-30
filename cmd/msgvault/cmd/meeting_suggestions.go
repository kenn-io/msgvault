package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/clioutput"
	"go.kenn.io/msgvault/internal/store"
)

type meetingSuggestionClient interface {
	SuggestMeetingLinks(ctx context.Context, ref string, limit int) (store.MeetingSuggestionPage, error)
}

func newMeetingSuggestionsCommand(deps meetingCommandDeps) *cobra.Command {
	var limit int
	command := &cobra.Command{Use: "suggest <ref>", Short: "Suggest links between meeting notes and calendar events", Args: cobra.ExactArgs(1)}
	command.Flags().IntVar(&limit, "limit", 10, "maximum suggestions")
	clioutput.BindResult(command, func(cmd *cobra.Command, args []string) (store.MeetingSuggestionPage, error) {
		if limit < 1 || limit > 100 {
			return store.MeetingSuggestionPage{}, usageErr(cmd, errors.New("limit must be between 1 and 100"))
		}
		ref, err := meetingLinksRef(args[0])
		if err != nil {
			return store.MeetingSuggestionPage{}, usageErr(cmd, err)
		}
		client, cleanup, err := openMeetingCommandClient(cmd.Context(), deps)
		if err != nil {
			return store.MeetingSuggestionPage{}, err
		}
		defer cleanup()
		backend, ok := client.(meetingSuggestionClient)
		if !ok {
			return store.MeetingSuggestionPage{}, errors.New("meeting suggestions are unavailable")
		}
		page, err := backend.SuggestMeetingLinks(cmd.Context(), ref, limit)
		if err != nil {
			return store.MeetingSuggestionPage{}, err
		}
		return page, nil
	}, writeMeetingJSONWithoutNewline, func(w io.Writer, page store.MeetingSuggestionPage) error {
		out := newTableWriter(w)
		if _, err := fmt.Fprintln(out, "EVENT\tNOTE\tSTART\tTITLE\tOVERLAP (MIN)\tSHARED ATTENDEES\tSHARED WORDS"); err != nil {
			return fmt.Errorf("write suggestions header: %w", err)
		}
		for _, item := range page.Suggestions {
			if _, err := fmt.Fprintf(out, "%s\t%d\t%s\t%s\t%d\t%d\t%d\n", item.Ref, item.MemberMessageID, item.Start.Format(time.RFC3339), normalizeSearchTableText(item.Title), item.OverlapMinutes, item.SharedAttendees, item.TitleTokens); err != nil {
				return fmt.Errorf("write suggestion: %w", err)
			}
		}
		if err := out.Flush(); err != nil {
			return fmt.Errorf("flush suggestions: %w", err)
		}
		return writeCalendarExpansionWarnings(command.ErrOrStderr(), page.Unexpandable)
	})
	command.Flags().Lookup(flagJSON).Usage = "print suggestions as JSON"
	return command
}
