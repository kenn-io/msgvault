package cmd

import (
	"errors"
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
		Short: "List or unbind a person's archived email addresses, phone numbers, and chat IDs",
		Long: `List the email addresses, phone numbers, and chat IDs archived for a
durable person. JSON has person_id and identities (participant_id, kind,
value, supported); supported means the value can be a draft recipient.

Use 'person identities remove <person-id> <participant-id>' (alias: unbind)
to detach one archived participant from a person profile.`,
		Example: `  msgvault person identities 1 --json
  msgvault person identities remove 1 42 --json`,
		Args: cobra.ExactArgs(1),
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
	command.AddCommand(newPersonIdentitiesRemoveCommand())
	return command
}

func newPersonIdentitiesRemoveCommand() *cobra.Command {
	command := &cobra.Command{
		Use:     "remove <person-id> <participant-id>",
		Aliases: []string{"unbind"},
		Short:   "Unbind an archived participant from a durable person",
		Long: `Detach one archived participant from a durable person profile, cutting
its identity links to the remaining participants while keeping the remaining
participants connected. Fails if the participant belongs to an active merge
lineage; use 'person split' to separate merged profiles.`,
		Example: `  msgvault person identities remove 1 42 --json`,
		Args:    cobra.ExactArgs(2),
	}
	clioutput.BindResult(command, func(cmd *cobra.Command, args []string) (*generated.Person, error) {
		personID, err := profileRuntime.PositiveID(cmd, args[0], personValue)
		if err != nil {
			return nil, err
		}
		participantID, err := profileRuntime.PositiveID(cmd, args[1], "participant")
		if err != nil {
			return nil, err
		}
		client, _, err := OpenHTTPStore(cmd.Context())
		if err != nil {
			return nil, err
		}
		defer func() { _ = client.Close() }()
		current, err := getCLIPerson(cmd, client, personID)
		if err != nil {
			return nil, err
		}
		if current.JSON200 == nil {
			return nil, errors.New("person response was empty")
		}
		etag := fmt.Sprintf(`"person-%d-r%d"`, personID, current.JSON200.Revision)
		response, err := daemonclient.APIResponse(client,
			func(api *apiclient.Client) (*generated.UnbindPersonIdentityResp, error) {
				return api.UnbindPersonIdentityWithResponse(cmd.Context(),
					&generated.UnbindPersonIdentityRequestOptions{
						PathParams: &generated.UnbindPersonIdentityPath{
							ID:            personID,
							ParticipantID: participantID,
						},
						Header: &generated.UnbindPersonIdentityHeaders{IfMatch: etag},
					})
			})
		if err != nil {
			return nil, err
		}
		return clioutput.NonEmpty(response.JSON200, "person response was empty")
	}, clioutput.WriteCompactJSON, writeCLIPerson)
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
	_, _ = fmt.Fprintln(writer, "PARTICIPANT\tKIND\tVALUE\tDRAFTS")
	for _, identity := range page.Identities {
		drafts := "unsupported"
		if identity.Supported {
			drafts = "supported"
		}
		_, _ = fmt.Fprintf(writer, "%d\t%s\t%s\t%s\n",
			identity.ParticipantID,
			textutil.SanitizeTerminal(identity.Kind), textutil.SanitizeTerminal(identity.Value), drafts)
	}
	if err := writer.Flush(); err != nil {
		return fmt.Errorf("write person identities: %w", err)
	}
	return nil
}
