package cmd

import (
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/clioutput"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/profilecmd"
	"go.kenn.io/msgvault/internal/vector"
	apiclient "go.kenn.io/msgvault/pkg/client"
	"go.kenn.io/msgvault/pkg/client/generated"
)

const (
	defaultPersonSearchLimit = 20
	maximumPersonSearchLimit = 100
)

var (
	personSearchLimit          = defaultPersonSearchLimit
	personSearchOrganizationID int64
)

type personSearchCLIResult struct {
	ID          int64   `json:"id"`
	DisplayName *string `json:"display_name"`
	Score       float64 `json:"score"`
	VCardUID    string  `json:"vcard_uid"`
}

type personSearchCLIResponse struct {
	Results []personSearchCLIResult `json:"results"`
}

var personSearchCmd = &cobra.Command{
	Use:   "search <free-text>",
	Short: "Search durable person profiles semantically",
	Long: `Rank durable people by semantic similarity to free text. Needs the semantic
people lane; 'msgvault setup status' shows whether it is on and how to
enable it. Query text is sent to the configured embedding provider under
separate people-embedding consent. Ranking is non-exhaustive;
private Notes, sensitive fields, observations and unsupported attribute types
are excluded. For saved names or address fragments without semantic search,
use 'person directory --query <name>' or '--address <address>'.`,
	Example: `  msgvault person search "works on billing" --json`,
	Args:    cobra.MinimumNArgs(1),
}

func runPersonSearch(cmd *cobra.Command, args []string) (personSearchCLIResponse, error) {
	query := strings.TrimSpace(strings.Join(args, " "))
	if query == "" {
		return personSearchCLIResponse{}, usageErr(cmd, errors.New("query must contain non-whitespace text"))
	}
	if personSearchLimit < 1 || personSearchLimit > maximumPersonSearchLimit {
		return personSearchCLIResponse{}, usageErr(cmd, fmt.Errorf("--limit must be between 1 and 100, got %d", personSearchLimit))
	}

	client, _, err := OpenHTTPStore(cmd.Context())
	if err != nil {
		return personSearchCLIResponse{}, err
	}
	defer func() { _ = client.Close() }()

	limit := int64(personSearchLimit)
	body := generated.SearchPeopleBody{Query: query, Limit: &limit}
	if personSearchOrganizationID != 0 {
		body.OrganizationID = &personSearchOrganizationID
	}
	response, err := daemonclient.APIResponse(client,
		func(api *apiclient.Client) (*generated.SearchPeopleResp, error) {
			return api.SearchPeopleWithResponse(cmd.Context(), &generated.SearchPeopleRequestOptions{
				Body: &body,
			})
		})
	if err != nil {
		if semanticPeopleSearchDisabled(err) {
			return personSearchCLIResponse{}, fmt.Errorf("%w; run 'msgvault setup status' to see how to enable semantic people search", err)
		}
		return personSearchCLIResponse{}, err
	}
	if response.JSON200 == nil {
		return personSearchCLIResponse{}, errors.New("person search response was empty")
	}

	output := personSearchCLIResponse{Results: make([]personSearchCLIResult, len(response.JSON200.Results))}
	for i, result := range response.JSON200.Results {
		output.Results[i] = personSearchCLIResult{
			ID: result.Person.ID, DisplayName: result.Person.DisplayName, Score: result.Score, VCardUID: result.Person.VcardUID,
		}
	}
	return output, nil
}

func writePersonSearch(w io.Writer, output personSearchCLIResponse) error {
	writer := newTableWriter(w)
	_, _ = fmt.Fprintln(writer, "ID\tDISPLAY NAME\tSCORE")
	for _, result := range output.Results {
		_, _ = fmt.Fprintf(writer, "%d\t%s\t%.6f\n",
			result.ID, profilecmd.DisplayName(result.DisplayName), result.Score)
	}
	return writer.Flush()
}

func init() {
	personSearchCmd.Flags().IntVar(
		&personSearchLimit, "limit", defaultPersonSearchLimit, "Maximum number of results",
	)
	personSearchCmd.Flags().Int64Var(&personSearchOrganizationID, "organization-id", 0, "Exact active organization ID; current employment only")
	clioutput.BindResult(personSearchCmd, runPersonSearch, clioutput.WriteCompactJSON, writePersonSearch)
}

// semanticPeopleSearchDisabled reports whether the daemon refused person
// search because vector search or the [vector.people] lane is off.
func semanticPeopleSearchDisabled(err error) bool {
	if errors.Is(err, vector.ErrNotEnabled) {
		return true
	}
	var apiErr *daemonclient.APIError
	return errors.As(err, &apiErr) && apiErr.APIErrorCode() == "person_embeddings_disabled"
}
