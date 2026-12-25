package cmd

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"
	"go.kenn.io/kit/clisearch"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/personscope"
	"go.kenn.io/msgvault/internal/textutil"
)

func newMediaCmd(open func(context.Context) (*daemonclient.Client, func(), error)) *cobra.Command {
	parent := &cobra.Command{Use: "media", Short: "Search transcripts and mirrored document text"}
	var request daemonclient.MediaSearchOptions
	var directions []string
	var jsonOutput bool
	search := &cobra.Command{Use: "search <query>", PreRunE: refuseBlankFlags("direction"), Short: "Find transcript and document text in visible messages", Args: cobra.MinimumNArgs(1), RunE: func(command *cobra.Command, args []string) (result error) {
		request.Query = strings.Join(args, " ")
		if request.Limit < 1 || (command.Flags().Changed("person") && request.PersonID <= 0) {
			return usageErr(command, errors.New("limit and explicit --person must be positive"))
		}
		request.Directions = make([]personscope.Direction, len(directions))
		for i, direction := range directions {
			request.Directions[i] = personscope.Direction(direction)
		}
		client, cleanup, err := open(command.Context())
		if err != nil {
			return err
		}
		defer cleanup()
		response, err := client.SearchMedia(command.Context(), request)
		if err != nil {
			return err
		}
		if strings.TrimSpace(request.Query) != "" {
			defer reportSuccessfulCLIAction(command, client, "search_run", "search_type", "text", &result)
			if len(response.Results) == 0 && (response.Attachments == nil || len(response.Attachments.Results) == 0) {
				defer reportSuccessfulCLIAction(command, client, "search_empty", "search_type", "text", &result)
			}
		}
		if jsonOutput {
			return json.MarshalEncode(jsontext.NewEncoder(command.OutOrStdout()), response, json.Deterministic(true))
		}
		writer := tabwriter.NewWriter(command.OutOrStdout(), 0, 4, 2, ' ', 0)
		_, _ = fmt.Fprintln(writer, "MESSAGE\tCONVERSATION\tATTACHMENT\tORIGIN\tTIMING MS\tEXCERPT")
		for _, result := range response.Results {
			timing := ""
			if result.StartMs != nil && result.EndMs != nil {
				timing = fmt.Sprintf("%d-%d", *result.StartMs, *result.EndMs)
			}
			_, _ = fmt.Fprintf(writer, "%d\t%d\t%d\t%s\t%s\t%s\n", result.MessageID, result.ConversationID, result.AttachmentID, result.Origin, timing, strings.Join(strings.Fields(textutil.SanitizeTerminal(result.Excerpt)), " "))
		}
		if err := writer.Flush(); err != nil {
			return fmt.Errorf("render media search results: %w", err)
		}
		_, err = fmt.Fprintf(command.OutOrStdout(), "Recordings mode %s; coverage %s; pending %d; unavailable %d; attribution unavailable %d; partial %t; truncated %t\n", textutil.SanitizeTerminal(response.ActualMode), textutil.SanitizeTerminal(response.Coverage.State), response.PendingOccurrences, response.UnavailableOccurrences, response.AttributionUnavailable, response.Partial, response.Truncated)
		if err != nil {
			return fmt.Errorf("render media search coverage: %w", err)
		}
		if err := printDegradations(command, response.Degradations); err != nil {
			return err
		}
		if response.Attachments != nil {
			_, _ = fmt.Fprintln(writer, "MESSAGE\tCONVERSATION\tATTACHMENT\tFILENAME\tEXCERPT")
			for _, hit := range response.Attachments.Results {
				_, _ = fmt.Fprintf(writer, "%d\t%d\t%d\t%s\t%s\n", hit.MessageID, hit.ConversationID, hit.AttachmentID, strings.Join(strings.Fields(textutil.SanitizeTerminal(hit.Filename)), " "), strings.Join(strings.Fields(textutil.SanitizeTerminal(hit.Excerpt)), " "))
			}
			if err := writer.Flush(); err != nil {
				return fmt.Errorf("render attachment search results: %w", err)
			}
			if _, err := fmt.Fprintf(command.OutOrStdout(), "Attachments mode %s; coverage %s; partial %t; truncated %t\n", textutil.SanitizeTerminal(response.Attachments.ActualMode), textutil.SanitizeTerminal(response.Attachments.Coverage.State), response.Attachments.Partial, response.Attachments.Truncated); err != nil {
				return fmt.Errorf("render media search status: %w", err)
			}
			if err := printDegradations(command, response.Attachments.Degradations); err != nil {
				return err
			}
			if response.Attachments.Truncated {
				if _, err := fmt.Fprintln(command.OutOrStdout(), "More may match"); err != nil {
					return fmt.Errorf("render media search status: %w", err)
				}
			}
			if response.Attachments.ErrorData != nil && response.Attachments.ErrorData.Message != nil {
				if _, err := fmt.Fprintln(command.OutOrStdout(), textutil.SanitizeTerminal(*response.Attachments.ErrorData.Message)); err != nil {
					return fmt.Errorf("render media search status: %w", err)
				}
			}
			if response.RecordingsError != nil && response.RecordingsError.Message != nil {
				if _, err := fmt.Fprintln(command.OutOrStdout(), textutil.SanitizeTerminal(*response.RecordingsError.Message)); err != nil {
					return fmt.Errorf("render media search status: %w", err)
				}
			}
		}
		return nil
	}}
	search.Flags().StringVar(&request.Mode, "mode", "lexical", "Search mode: lexical, semantic, or hybrid")
	search.Flags().Int64Var(&request.PersonID, "person", 0, "Limit to one durable person")
	search.Flags().StringSliceVar(&directions, "direction", nil, "Person relation: from_person, to_person, or group")
	keepBlankItems(search.Flags(), "direction")
	search.Flags().IntVarP(&request.Limit, "limit", "n", 20, "Maximum occurrences per list, 1 to 100")
	search.Flags().BoolVar(&jsonOutput, flagJSON, false, "Output structured JSON")
	clisearch.SetKeywords(search, "extracted document attachments")
	parent.AddCommand(search)
	return parent
}

func printDegradations(command *cobra.Command, degradations []string) error {
	for _, degradation := range degradations {
		if degradation == "semantic_unconfigured" {
			degradation = "Semantic search is not configured."
		}
		if _, err := fmt.Fprintln(command.OutOrStdout(), textutil.SanitizeTerminal(degradation)); err != nil {
			return fmt.Errorf("render media search degradation: %w", err)
		}
	}
	return nil
}

func init() {
	rootCmd.AddCommand(newMediaCmd(func(ctx context.Context) (*daemonclient.Client, func(), error) {
		client, _, err := OpenHTTPStore(ctx)
		return client, func() {
			if client != nil {
				_ = client.Close()
			}
		}, err
	}))
}
