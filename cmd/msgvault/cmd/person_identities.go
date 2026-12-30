package cmd

import (
	"fmt"
	"io"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/clioutput"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/textutil"
	apiclient "go.kenn.io/msgvault/pkg/client"
	"go.kenn.io/msgvault/pkg/client/generated"
)

func newPersonIdentitiesCommand() *cobra.Command {
	command := &cobra.Command{
		Use:   "identities <person-id>",
		Short: "List a person's archived email addresses, phone numbers, and chat IDs",
		Long: `List the email addresses, phone numbers, and chat IDs archived for a
durable person. JSON has person_id and identities (kind, value,
supported); supported means the value can be a draft recipient.`,
		Example: `  msgvault person identities 1 --json`,
		Args:    cobra.ExactArgs(1),
	}
	clioutput.BindResult(command, func(cmd *cobra.Command, args []string) (*generated.PersonIdentitiesResponse, error) {
		id, err := profileRuntime.PositiveID(cmd, args[0], personValue)
		if err != nil {
			return nil, err
		}
		client, _, err := OpenHTTPStore(cmd.Context())
		if err != nil {
			return nil, err
		}
		defer func() { _ = client.Close() }()
		response, err := daemonclient.APIResponse(client,
			func(api *apiclient.Client) (*generated.ListPersonIdentitiesResp, error) {
				return api.ListPersonIdentitiesWithResponse(cmd.Context(),
					&generated.ListPersonIdentitiesRequestOptions{
						PathParams: &generated.ListPersonIdentitiesPath{ID: id},
					})
			})
		if err != nil {
			return nil, err
		}
		return clioutput.NonEmpty(response.JSON200, "person identities response was empty")
	}, clioutput.WriteCompactJSON, writePersonIdentities)
	return command
}

func writePersonIdentities(w io.Writer, page *generated.PersonIdentitiesResponse) error {
	if len(page.Identities) == 0 {
		if _, err := fmt.Fprintf(w, "Person %d has no archived identities\n", page.PersonID); err != nil {
			return fmt.Errorf("write person identities: %w", err)
		}
		return nil
	}
	writer := newTableWriter(w)
	_, _ = fmt.Fprintln(writer, "KIND\tVALUE\tDRAFTS")
	for _, identity := range page.Identities {
		drafts := "unsupported"
		if identity.Supported {
			drafts = "supported"
		}
		_, _ = fmt.Fprintf(writer, "%s\t%s\t%s\n",
			textutil.SanitizeTerminal(identity.Kind), textutil.SanitizeTerminal(identity.Value), drafts)
	}
	if err := writer.Flush(); err != nil {
		return fmt.Errorf("write person identities: %w", err)
	}
	return nil
}
