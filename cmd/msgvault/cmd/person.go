package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/clioutput"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/enrichmentcmd"
	"go.kenn.io/msgvault/internal/profilecmd"
	"go.kenn.io/msgvault/internal/textutil"
	apiclient "go.kenn.io/msgvault/pkg/client"
	"go.kenn.io/msgvault/pkg/client/generated"
)

var (
	personGetJSON          bool
	personClearDisplayName bool
)

const personValue = "person"

var personCmd = &cobra.Command{
	Use:   personValue,
	Short: "Find contacts and manage durable person profiles",
	Long: `A participant is one address or handle seen in messages. A person is a
durable profile that groups participants and carries notes, attributes,
relationships, and briefs. People come from 'person create', 'person promote',
or imported CardDAV contacts.

Find saved people without semantic search (read-only):
  msgvault person directory --query "Alex Example"
  msgvault person directory --address alex@example.test
Find observed contacts, including those without a saved person (read-only):
  msgvault query "SELECT id, email_address, display_name FROM participants WHERE email_address ILIKE '%alice%'"
Promote that participant id to a person (writes):
  msgvault person promote <participant-id> --json
Then read it with person get, identities, or files <person-id>.
person search needs semantic search; see 'msgvault setup status'.`,
	Example: `  msgvault person list --json
  msgvault person identities 1 --json`,
}

var personPromoteCmd = &cobra.Command{
	Use:   "promote <participant-id>",
	Short: "Promote a participant's identity cluster to a durable person",
	Long: `Create a durable person from a participant and its identity cluster, or
return the person it already belongs to. <participant-id> is an id from
the participants query in 'msgvault person --help'. Prints the person;
--json prints it as JSON.`,
	Example: `  msgvault person promote 1 --json`,
	Args:    cobra.ExactArgs(1),
}

func runPersonPromote(cmd *cobra.Command, args []string) (*generated.Person, error) {
	participantID, err := profileRuntime.PositiveID(cmd, args[0], "participant")
	if err != nil {
		return nil, err
	}
	client, _, err := OpenHTTPStore(cmd.Context())
	if err != nil {
		return nil, err
	}
	defer func() { _ = client.Close() }()
	body := generated.CreatePersonBody{ParticipantID: participantID}
	resp, err := daemonclient.APIResponseWithStatuses(client,
		[]int{http.StatusOK, http.StatusCreated},
		func(api *apiclient.Client) (*generated.CreatePersonResp, error) {
			return api.CreatePersonWithResponse(cmd.Context(),
				&generated.CreatePersonRequestOptions{Body: &body})
		})
	if err != nil {
		return nil, err
	}
	// 201 carries a newly created person; 200 an idempotent re-promotion.
	person := resp.JSON201
	if person == nil {
		person = resp.JSON200
	}
	return clioutput.NonEmpty(person, "person response was empty")
}

var personGetCmd = &cobra.Command{
	Use:   "get [person-id]",
	Short: "Get a durable person profile",
	Long: `Show one durable person: id, display_name (when known), vcard_uid,
participant_ids, revision, created_at, and updated_at. Pass a <person-id>
from 'msgvault person list --json', or --vcard-uid with the person's vcard_uid
or a bound CardDAV contact UID. Addresses are in 'person identities'.
JSON includes contact_state when history is available.`,
	Example: `  msgvault person get 1 --json
  msgvault person get --vcard-uid 4f6c1a2e-0000-4000-8000-000000000001 --json`,
	Args: personGetArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		uid, err := personGetUID(cmd)
		if err != nil {
			return err
		}
		var id int64
		if uid == "" {
			id, err = profileRuntime.PositiveID(cmd, args[0], personValue)
			if err != nil {
				return err
			}
		}
		client, _, err := OpenHTTPStore(cmd.Context())
		if err != nil {
			return err
		}
		defer func() { _ = client.Close() }()
		if uid != "" {
			resp, err := getCLIPersonByUID(cmd, client, uid)
			if err != nil {
				return err
			}
			return writeCLIGetPerson(cmd, client, resp.JSON200)
		}
		resp, err := getCLIPerson(cmd, client, id)
		if err != nil {
			return err
		}
		return writeCLIGetPerson(cmd, client, resp.JSON200)
	},
}

func personGetUID(cmd *cobra.Command) (string, error) {
	uid, err := cmd.Flags().GetString("vcard-uid")
	if err != nil {
		return "", fmt.Errorf("read --vcard-uid: %w", err)
	}
	return strings.TrimSpace(uid), nil
}

func personGetArgs(cmd *cobra.Command, args []string) error {
	uid, err := personGetUID(cmd)
	if err != nil {
		return err
	}
	if uid != "" {
		if len(args) != 0 {
			return usageErr(cmd, errors.New("--vcard-uid cannot be combined with a person ID"))
		}
		return nil
	}
	if len(args) != 1 {
		return usageErr(cmd, errors.New("provide a person ID or --vcard-uid"))
	}
	return nil
}

var personListCmd = &cobra.Command{
	Use:   cmdUseList,
	Short: "List durable person profiles",
	Long: `List durable people as id, participant_ids, revision, vcard_uid,
created_at, updated_at, and display_name (when known). Addresses
are not included: use 'person identities <id>'. Filter saved people with
'person directory --query <name>' or '--address <address>'. Empty until a person is
created with 'person create', a participant is promoted with 'person promote',
or a CardDAV contact is imported.`,
	Example: `  msgvault person list --json`,
	Args:    cobra.NoArgs,
}

func runPersonList(cmd *cobra.Command, _ []string) ([]generated.Person, error) {
	client, _, err := OpenHTTPStore(cmd.Context())
	if err != nil {
		return nil, err
	}
	defer func() { _ = client.Close() }()
	resp, err := daemonclient.APIResponse(client,
		func(api *apiclient.Client) (*generated.ListPeopleResp, error) {
			return api.ListPeopleWithResponse(cmd.Context())
		})
	if err != nil {
		return nil, err
	}
	return resp.JSON200.People, nil
}

func writeCLIPeople(w io.Writer, people []generated.Person) error {
	table := newTableWriter(w)
	_, _ = fmt.Fprintln(table, "ID\tDISPLAY NAME\tVCARD UID\tPARTICIPANTS\tREVISION")
	for _, person := range people {
		_, _ = fmt.Fprintf(table, "%d\t%s\t%s\t%d\t%d\n", person.ID,
			profilecmd.DisplayName(person.DisplayName), textutil.SanitizeTerminal(person.VcardUID),
			len(person.ParticipantIds), person.Revision)
	}
	return table.Flush()
}

var personSetDisplayNameCmd = &cobra.Command{
	Use:   "set-display-name <person-id> [display-name]",
	Short: "Set a durable person's display-name override",
	Args: func(cmd *cobra.Command, args []string) error {
		switch {
		case personClearDisplayName && len(args) != 1:
			return usageErr(cmd, errors.New("--clear cannot be used with a display name"))
		case !personClearDisplayName && len(args) != 2:
			return usageErr(cmd, errors.New("display name is required unless --clear is used"))
		}
		return nil
	},
}

func runPersonSetDisplayName(cmd *cobra.Command, args []string) (*generated.Person, error) {
	id, err := profileRuntime.PositiveID(cmd, args[0], personValue)
	if err != nil {
		return nil, err
	}
	var displayName *string
	if !personClearDisplayName {
		value := strings.TrimSpace(args[1])
		if value == "" {
			return nil, usageErr(cmd, errors.New("display name must not be empty"))
		}
		displayName = &value
	}
	client, _, err := OpenHTTPStore(cmd.Context())
	if err != nil {
		return nil, err
	}
	defer func() { _ = client.Close() }()
	current, err := getCLIPerson(cmd, client, id)
	if err != nil {
		return nil, err
	}
	if current.JSON200 == nil {
		return nil, errors.New("person response was empty")
	}
	etag := fmt.Sprintf(`"person-%d-r%d"`, id, current.JSON200.Revision)
	body := generated.PatchPersonBody{DisplayName: displayName}
	resp, err := daemonclient.APIResponse(client,
		func(api *apiclient.Client) (*generated.PatchPersonResp, error) {
			return api.PatchPersonWithResponse(cmd.Context(), &generated.PatchPersonRequestOptions{
				PathParams: &generated.PatchPersonPath{ID: id},
				Header:     &generated.PatchPersonHeaders{IfMatch: etag},
				Body:       &body,
			})
		})
	if err != nil {
		return nil, err
	}
	return clioutput.NonEmpty(resp.JSON200, "person response was empty")
}

var personDeleteCmd = &cobra.Command{
	Use:   "delete <person-id>",
	Short: "Permanently delete a durable person profile",
	Long: "Permanently delete a durable person profile. The person's participant\n" +
		"bindings are removed and its vCard UID is retired forever; re-promoting\n" +
		"the same cluster afterwards creates a new person with a new UID.",
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		id, err := profileRuntime.PositiveID(cmd, args[0], personValue)
		if err != nil {
			return err
		}
		client, _, err := OpenHTTPStore(cmd.Context())
		if err != nil {
			return err
		}
		defer func() { _ = client.Close() }()
		current, err := getCLIPerson(cmd, client, id)
		if err != nil {
			return err
		}
		if current.JSON200 == nil {
			return errors.New("person response was empty")
		}
		etag := fmt.Sprintf(`"person-%d-r%d"`, id, current.JSON200.Revision)
		if _, err := daemonclient.APIResponseWithStatuses(client,
			[]int{http.StatusNoContent},
			func(api *apiclient.Client) (*generated.DeletePersonResp, error) {
				return api.DeletePersonWithResponse(cmd.Context(), &generated.DeletePersonRequestOptions{
					PathParams: &generated.DeletePersonPath{ID: id},
					Header:     &generated.DeletePersonHeaders{IfMatch: etag},
				})
			}); err != nil {
			return err
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Deleted person %d\n", id)
		return nil
	},
}

func getCLIPerson(
	cmd *cobra.Command, client *daemonclient.Client, id int64,
) (*generated.GetPersonProfileResp, error) {
	return daemonclient.APIResponse(client,
		func(api *apiclient.Client) (*generated.GetPersonProfileResp, error) {
			return api.GetPersonProfileWithResponse(cmd.Context(),
				&generated.GetPersonProfileRequestOptions{
					PathParams: &generated.GetPersonProfilePath{ID: id},
				})
		})
}

func getCLIPersonByUID(
	cmd *cobra.Command, client *daemonclient.Client, uid string,
) (*generated.GetPersonByUIDResp, error) {
	return daemonclient.APIResponse(client,
		func(api *apiclient.Client) (*generated.GetPersonByUIDResp, error) {
			return api.GetPersonByUIDWithResponse(cmd.Context(),
				&generated.GetPersonByUIDRequestOptions{
					Query: &generated.GetPersonByUIDQuery{UID: uid},
				})
		})
}

// writeCLIGetPerson chooses the format itself: only JSON asks the daemon for
// the contact state.
func writeCLIGetPerson(cmd *cobra.Command, client *daemonclient.Client, person *generated.Person) error {
	if person == nil {
		return errors.New("person response was empty")
	}
	if !personGetJSON {
		return writeCLIPerson(cmd.OutOrStdout(), person)
	}
	response, err := daemonclient.APIResponse(client, func(api *apiclient.Client) (*generated.GetPersonContactStateResp, error) {
		return api.GetPersonContactStateWithResponse(cmd.Context(), &generated.GetPersonContactStateRequestOptions{PathParams: &generated.GetPersonContactStatePath{ID: person.ID}})
	})
	if err != nil {
		return clioutput.WriteCompactJSON(cmd.OutOrStdout(), person)
	}
	return clioutput.WriteCompactJSON(cmd.OutOrStdout(), struct {
		*generated.Person `json:",inline"`

		ContactState *generated.ContactState `json:"contact_state"`
	}{person, response.JSON200})
}

func writeCLIPerson(w io.Writer, person *generated.Person) error {
	_, err := fmt.Fprintf(w,
		"Person: %d\nDisplay name: %s\nvCard UID: %s\nParticipants: %v\nRevision: %d\n",
		person.ID, profilecmd.DisplayName(person.DisplayName), textutil.SanitizeTerminal(person.VcardUID),
		person.ParticipantIds, person.Revision)
	if err != nil {
		return fmt.Errorf("write person: %w", err)
	}
	return nil
}

var profileRuntime = profilecmd.Runtime{
	Open: func(ctx context.Context) (*daemonclient.Client, error) {
		client, _, err := OpenHTTPStore(ctx)
		return client, err
	},
	UsageError: usageErr,
}

func newPersonFactsCommand() *cobra.Command {
	facts := &cobra.Command{
		Use:   "facts",
		Short: "Inspect person fact diagnostics and control pins",
	}

	facts.AddCommand(profileRuntime.FactCommands()...)
	return facts
}

func init() {
	rootCmd.AddCommand(profileRuntime.AttributeDefinitions(), profileRuntime.Employment())
	relationshipTypes, relationships := profileRuntime.Relationships()
	rootCmd.AddCommand(relationshipTypes)
	personCmd.AddCommand(profileRuntime.Attributes(), relationships)
	personCmd.AddCommand(
		profileRuntime.DeliveryPolicy("read"),
		profileRuntime.DeliveryPolicy("set"),
		profileRuntime.DeliveryPolicy("clear"),
	)
	rootCmd.AddCommand(personCmd)
	personCmd.AddCommand(newPersonProviderCommand(defaultPersonProviderCommandDeps()))
	personCmd.AddCommand(newPersonSweepCommand(defaultPersonSweepCommandDeps()))
	personCmd.AddCommand(personTierRuntime().Tiers())
	personCmd.AddCommand(enrichmentcmd.NewCommand(personEnrichmentRuntime()))
	personCmd.AddCommand(profileRuntime.Brief())
	personCmd.AddCommand(profileRuntime.Agenda())
	personCmd.AddCommand(profileRuntime.Scoring())
	track, untrack := profileRuntime.Tracking()
	personCmd.AddCommand(personPromoteCmd, personGetCmd, personListCmd,
		personSetDisplayNameCmd, personDeleteCmd, track, untrack,
		profileRuntime.Merge(), profileRuntime.Split(), profileRuntime.MergeHistory(), profileRuntime.MergeShow(),
		profileRuntime.MergeCandidate(), profileRuntime.Notes(),
		newPersonFilesCommand(defaultPersonFilesCommandDeps()), personSearchCmd,
		newPersonWhoKnowsCommand(),
		newPersonFactsCommand(), newPersonDirectoryCommand(), newPersonIdentitiesCommand())
	clioutput.BindResult(personPromoteCmd, runPersonPromote, clioutput.WriteCompactJSON, writeCLIPerson)
	clioutput.BindResult(personListCmd, runPersonList, clioutput.WriteCompactJSON, writeCLIPeople)
	clioutput.BindResult(personSetDisplayNameCmd, runPersonSetDisplayName, clioutput.WriteCompactJSON, writeCLIPerson)
	personGetCmd.Flags().BoolVar(&personGetJSON, flagJSON, false, "Output as JSON")
	personGetCmd.Flags().String("vcard-uid", "", "Look up by a person or bound CardDAV UID")
	personSetDisplayNameCmd.Flags().BoolVar(
		&personClearDisplayName, "clear", false, "Clear the display-name override",
	)
}
