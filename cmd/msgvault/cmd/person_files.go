package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/clioutput"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/filenamediscovery"
	"go.kenn.io/msgvault/internal/personscope"
	personresolver "go.kenn.io/msgvault/internal/personscope/resolver"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/textutil"
	"go.kenn.io/msgvault/internal/vector/visual"
	"go.kenn.io/msgvault/pkg/client/generated"
)

const (
	personFilesLaneMetadata = "metadata"
	personFilesLaneVisual   = "visual"
	personFilesLaneAll      = "all"
)

type personFilesClient interface {
	SearchPersonFiles(ctx context.Context, options daemonclient.PersonFileSearchOptions) (generated.PersonFileSearchHTTPResponse, error)
	SuggestPersonFiles(ctx context.Context, options daemonclient.PersonFileSuggestionOptions) (generated.PersonFileSuggestionHTTPResponse, error)
	SearchVisualAttachmentsFiltered(ctx context.Context, options daemonclient.VisualSearchOptions) (*visual.SearchResponse, error)
}

type personFilesCommandDeps struct {
	openClient func(context.Context) (personFilesClient, func(), error)
}

type personFilesLaneStatus struct {
	Available bool   `json:"available"`
	Reason    string `json:"reason,omitempty"`
}

type personFilesOutput struct {
	PersonID      int64                                   `json:"person_id"`
	RequestedLane string                                  `json:"requested_lane"`
	Availability  map[string]personFilesLaneStatus        `json:"availability"`
	Metadata      *generated.PersonFileSearchHTTPResponse `json:"metadata,omitzero"`
	Visual        *visual.SearchResponse                  `json:"visual,omitzero"`
}

func defaultPersonFilesCommandDeps() personFilesCommandDeps {
	return personFilesCommandDeps{openClient: func(ctx context.Context) (personFilesClient, func(), error) {
		client, _, err := OpenHTTPStore(ctx)
		if err != nil {
			return nil, func() {}, err
		}
		return client, func() { _ = client.Close() }, nil
	}}
}

func newPersonFilesCommand(deps personFilesCommandDeps) *cobra.Command {
	var lane, queryText, filename, afterValue, beforeValue, cursor string
	var rawDirections, rawMIMEFamilies []string
	var limit int
	var fuzzyFilename bool
	command := &cobra.Command{
		Use:   "files <person-id>",
		Short: "Retrieve files related to one durable person",
		Args:  cobra.ExactArgs(1),
	}
	clioutput.BindView(command, func(command *cobra.Command, args []string) (clioutput.View, error) {
		personID, err := profileRuntime.PositiveID(command, args[0], personValue)
		if err != nil {
			return clioutput.View{}, err
		}
		lane = strings.ToLower(strings.TrimSpace(lane))
		switch lane {
		case personFilesLaneMetadata, personFilesLaneVisual, personFilesLaneAll:
		default:
			return clioutput.View{}, usageErr(command, errors.New("--lane must be metadata, visual, or all"))
		}
		if fuzzyFilename {
			if lane != personFilesLaneMetadata {
				return clioutput.View{}, usageErr(command, errors.New("--fuzzy-filename requires the metadata lane"))
			}
			if command.Flags().Changed("cursor") {
				return clioutput.View{}, usageErr(command, errors.New("--cursor cannot be used with --fuzzy-filename"))
			}
			if command.Flags().Changed("query") {
				return clioutput.View{}, usageErr(command, errors.New("--query cannot be used with --fuzzy-filename"))
			}
			if _, err := filenamediscovery.ParseQuery(filename); err != nil {
				return clioutput.View{}, usageErr(command, fmt.Errorf("--filename is required and must be a valid filename query: %w", err))
			}
			if len(rawMIMEFamilies) > 8 {
				return clioutput.View{}, usageErr(command, errors.New("--mime-family accepts at most eight values for filename suggestions"))
			}
		}
		if limit < 1 || limit > 100 {
			return clioutput.View{}, usageErr(command, errors.New("--limit must be between 1 and 100"))
		}
		queryText = strings.TrimSpace(queryText)
		filename = strings.TrimSpace(filename)
		if lane != personFilesLaneMetadata && queryText == "" {
			return clioutput.View{}, usageErr(command, errors.New("--query is required for visual and all lanes"))
		}
		if lane == personFilesLaneMetadata && queryText != "" {
			return clioutput.View{}, usageErr(command, errors.New("--query requires the visual or all lane"))
		}
		if lane == personFilesLaneAll && cursor != "" {
			return clioutput.View{}, usageErr(command, errors.New("--cursor requires one lane because lane cursors are independent"))
		}
		directions := make([]personscope.Direction, len(rawDirections))
		for i, raw := range rawDirections {
			directions[i] = personscope.Direction(raw)
		}
		if len(directions) > 0 {
			directions, _, err = personresolver.NormalizeDirections(directions)
			if err != nil {
				return clioutput.View{}, usageErr(command, err)
			}
		}
		mimeFamilies, err := parsePersonFileMIMEFamilies(rawMIMEFamilies)
		if err != nil {
			return clioutput.View{}, usageErr(command, err)
		}
		after, err := parsePersonSearchDate(afterValue)
		if err != nil {
			return clioutput.View{}, usageErr(command, fmt.Errorf("invalid --after: %w", err))
		}
		before, err := parsePersonSearchDate(beforeValue)
		if err != nil {
			return clioutput.View{}, usageErr(command, fmt.Errorf("invalid --before: %w", err))
		}
		if after != nil && before != nil && !after.Before(*before) {
			return clioutput.View{}, usageErr(command, errors.New("--after must be before --before"))
		}

		client, cleanup, err := deps.openClient(command.Context())
		if err != nil {
			return clioutput.View{}, err
		}
		defer cleanup()
		if fuzzyFilename {
			suggestionLimit := 0
			if command.Flags().Changed("limit") {
				suggestionLimit = limit
			}
			response, err := client.SuggestPersonFiles(command.Context(), daemonclient.PersonFileSuggestionOptions{
				PersonID: personID, Filename: filename, Directions: directions,
				After: after, Before: before, MIMEFamilies: mimeFamilies, Limit: suggestionLimit,
			})
			if err != nil {
				return clioutput.View{}, err
			}
			return clioutput.View{
				JSON: response,
				Text: func(w io.Writer) error { return writePersonFilenameSuggestionsOutput(w, response) },
			}, nil
		}
		output := personFilesOutput{
			PersonID: personID, RequestedLane: lane,
			Availability: make(map[string]personFilesLaneStatus, 3),
		}
		metadataRequest := daemonclient.PersonFileSearchOptions{
			PersonID: personID, Directions: directions, After: after, Before: before,
			Filename: filename, MIMEFamilies: mimeFamilies,
			Limit: limit, Cursor: cursor,
		}
		if lane == personFilesLaneMetadata || lane == personFilesLaneAll {
			metadata, metadataErr := client.SearchPersonFiles(command.Context(), metadataRequest)
			if metadataErr != nil {
				return clioutput.View{}, metadataErr
			}
			output.Metadata = &metadata
			status := personFilesLaneStatus{Available: true}
			if lane == personFilesLaneAll {
				status.Reason = "semantic query is not applied to authoritative metadata"
			}
			output.Availability[personFilesLaneMetadata] = status
		}

		if lane == personFilesLaneVisual || lane == personFilesLaneAll {
			mimePrefix, mimeErr := personFilesVisualMIMEPrefix(mimeFamilies)
			if mimeErr != nil {
				if lane == personFilesLaneVisual {
					return clioutput.View{}, usageErr(command, mimeErr)
				}
				output.Availability[personFilesLaneVisual] = personFilesLaneStatus{Reason: mimeErr.Error()}
			} else {
				visualResult, visualErr := client.SearchVisualAttachmentsFiltered(command.Context(), daemonclient.VisualSearchOptions{
					Text: queryText, Limit: limit, Cursor: cursor, PersonID: personID,
					Directions: directions, Filename: filename, MIMEPrefix: mimePrefix,
					After: after, Before: before,
				})
				if visualErr != nil {
					if lane == personFilesLaneVisual {
						return clioutput.View{}, visualErr
					}
					output.Availability[personFilesLaneVisual] = personFilesLaneStatus{Reason: visualErr.Error()}
				} else {
					output.Visual = visualResult
					output.Availability[personFilesLaneVisual] = personFilesLaneStatus{Available: true}
				}
			}
		}
		return clioutput.View{
			JSON: output,
			Text: func(w io.Writer) error { return writePersonFilesOutput(w, output) },
		}, nil
	})
	command.Flags().Lookup(flagJSON).Usage = "Output structured grouped JSON"
	command.Flags().StringSliceVar(&rawDirections, "direction", nil, "Person relation: from_person, to_person, or group")
	command.Flags().StringVar(&afterValue, "after", "", "Only messages on or after YYYY-MM-DD or RFC3339")
	command.Flags().StringVar(&beforeValue, "before", "", "Only messages before YYYY-MM-DD or RFC3339")
	command.Flags().StringSliceVar(&rawMIMEFamilies, "mime-family", nil, "Stable MIME family (repeatable)")
	command.Flags().StringVar(&filename, "filename", "", "Case-insensitive filename substring")
	command.Flags().BoolVar(&fuzzyFilename, "fuzzy-filename", false, "Suggest typo-tolerant filenames in the metadata lane (default limit 20)")
	command.Flags().StringVar(&lane, "lane", personFilesLaneMetadata, "Retrieval lane: metadata, visual, or all")
	command.Flags().StringVar(&queryText, "query", "", "Semantic query required by visual and all lanes")
	command.Flags().IntVarP(&limit, "limit", "n", 100, "Maximum results per lane")
	command.Flags().StringVar(&cursor, "cursor", "", "Opaque cursor for one selected lane")
	return command
}

func writePersonFilenameSuggestionsOutput(out io.Writer, response generated.PersonFileSuggestionHTTPResponse) error {
	w := newTableWriter(out)
	_, _ = fmt.Fprintln(w, "ATTACHMENT\tMESSAGE\tCONVERSATION\tSOURCE\tDATE\tFILE\tMIME\tSIZE\tCONTENT\tMATCH\tPARTICIPANTS\tROLES\tDIRECTIONS")
	for _, row := range response.Suggestions {
		_, _ = fmt.Fprintf(w, "%d\t%d\t%d\t%d\t%s\t%s\t%s\t%d\t%s\t%s\t%v\t%v\t%v\n",
			row.ID, row.MessageID, row.ConversationID, row.SourceID, personFilesTimestamp(row.OccurredAt),
			textutil.SanitizeTerminal(row.Filename), clioutput.StringValue(row.MimeType), row.SizeBytes, row.ContentState, row.FilenameMatch,
			row.PersonProvenance.ParticipantIds, row.PersonProvenance.Roles, row.PersonProvenance.Directions)
	}
	if err := w.Flush(); err != nil {
		return fmt.Errorf("flush filename suggestions output: %w", err)
	}
	if response.CandidateLimitReached {
		if _, err := fmt.Fprintln(out, "Candidate limit reached; suggestions may be incomplete."); err != nil {
			return fmt.Errorf("write filename suggestion notice: %w", err)
		}
	}
	return nil
}

func parsePersonFileMIMEFamilies(raw []string) ([]query.FileMIMEFamily, error) {
	allowed := map[query.FileMIMEFamily]bool{
		query.FileMIMEImage: true, query.FileMIMEPDF: true, query.FileMIMEAudio: true,
		query.FileMIMEVideo: true, query.FileMIMEText: true, query.FileMIMEDocument: true,
		query.FileMIMEArchive: true, query.FileMIMEOther: true,
	}
	result := make([]query.FileMIMEFamily, 0, len(raw))
	seen := make(map[query.FileMIMEFamily]bool, len(raw))
	for _, value := range raw {
		family := query.FileMIMEFamily(strings.ToLower(strings.TrimSpace(value)))
		if !allowed[family] {
			return nil, fmt.Errorf("unknown MIME family %q", value)
		}
		if !seen[family] {
			seen[family] = true
			result = append(result, family)
		}
	}
	return result, nil
}

func personFilesVisualMIMEPrefix(families []query.FileMIMEFamily) (string, error) {
	if len(families) == 0 {
		return "", nil
	}
	if len(families) > 1 {
		return "", errors.New("visual lane accepts at most one exactly mappable MIME family")
	}
	switch families[0] {
	case query.FileMIMEImage:
		return "image/", nil
	case query.FileMIMEVideo:
		return "video/", nil
	default:
		return "", fmt.Errorf("visual lane cannot exactly map MIME family %q", families[0])
	}
}

func writePersonFilesOutput(out io.Writer, output personFilesOutput) error {
	w := newTableWriter(out)
	for _, lane := range []string{personFilesLaneMetadata, personFilesLaneVisual} {
		status, selected := output.Availability[lane]
		if !selected {
			continue
		}
		state := "available"
		if !status.Available {
			state = "unavailable: " + status.Reason
		} else if status.Reason != "" {
			state += ": " + status.Reason
		}
		_, _ = fmt.Fprintf(w, "%s\t%s\n", strings.ToUpper(lane), state)
	}
	_, _ = fmt.Fprintln(w, "LANE\tRANK\tATTACHMENT\tMESSAGE\tCONVERSATION\tSOURCE\tENTRY\tSOURCE-MESSAGE\tDATE\tFILE\tPARTICIPANTS\tROLES\tDIRECTIONS\tMATCH")
	if output.Metadata != nil {
		for i, result := range output.Metadata.Files {
			_, _ = fmt.Fprintf(w, "metadata\t%d\t%d\t%d\t%d\t%d\t%s\t-\t%s\t%s\t%v\t%v\t%v\t-\n",
				i+1, result.ID, result.MessageID, result.ConversationID, result.SourceID, result.EntryKey,
				personFilesTimestamp(&result.OccurredAt), textutil.SanitizeTerminal(clioutput.StringValue(result.Filename)),
				result.PersonProvenance.ParticipantIds, result.PersonProvenance.Roles,
				result.PersonProvenance.Directions)
		}
	}
	if output.Visual != nil {
		for _, result := range output.Visual.Results {
			participants, roles, directions := personProvenanceColumns(result.PersonProvenance)
			_, _ = fmt.Fprintf(w, "visual\t%d\t%d\t%d\t%d\t%d\t-\t%s\t%s\t%s\t%v\t%v\t%v\t%.4f\n",
				result.Rank, result.AttachmentID, result.MessageID, result.ConversationID, result.SourceID,
				result.SourceMessageID, personFilesTimestamp(&result.SentAt), textutil.SanitizeTerminal(result.Filename),
				participants, roles, directions, result.Score)
		}
	}
	if err := w.Flush(); err != nil {
		return fmt.Errorf("flush person files output: %w", err)
	}
	return nil
}

func personFilesTimestamp(value *time.Time) string {
	if value == nil || value.IsZero() {
		return "-"
	}
	return value.UTC().Format(time.RFC3339)
}

func personProvenanceColumns(provenance *personscope.Provenance) ([]int64, []personscope.Role, []personscope.Direction) {
	if provenance == nil {
		return nil, nil, nil
	}
	return provenance.ParticipantIDs, provenance.Roles, provenance.Directions
}
