package cmd

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/mail"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/githubsync"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/synccmd"
	"go.kenn.io/msgvault/internal/textutil"
	apiclient "go.kenn.io/msgvault/pkg/client"
	"go.kenn.io/msgvault/pkg/client/generated"
)

func newPersonCreateCommand() *cobra.Command {
	var input store.PersonCreateInput
	var emails, phones []string
	var jsonOutput, publish bool
	var ifExists, githubLogin string
	command := &cobra.Command{
		Use: "create", Short: "Create a person without message participants", Args: cobra.NoArgs,
	}
	flags := command.Flags()
	flags.StringVar(&ifExists, "if-exists", "error", "Existing contacts: error or return the matching person")
	flags.StringVar(&input.Name, "name", "", "Person's display name (required)")
	flags.StringArrayVar(&emails, "email", nil,
		"Email address with optional :type; repeat for multiple addresses")
	flags.StringArrayVar(&phones, "phone", nil,
		"Phone number with optional :type; repeat for multiple numbers")
	flags.StringVar(&input.Org, "org", "", "Current organization")
	flags.StringVar(&input.Title, "title", "", "Job title at --org (requires --org)")
	flags.StringVar(&input.Address, "address", "", "Postal address")
	flags.StringVar(&input.Note, "note", "", "Private profile note")
	flags.StringVar(&githubLogin, "github", "",
		"Seed the person from a public GitHub profile (uses the daemon's GitHub token; does not enable GitHub sync)")
	flags.BoolVar(&jsonOutput, flagJSON, false, "Output the created person as JSON")
	flags.BoolVar(&publish, "publish", false,
		"Publish the new person to CardDAV")
	// The profile supplies the card, and a GitHub-sourced card needs export
	// approval, so it is published later with person publish.
	for _, name := range []string{"name", "email", "phone", "org", "title", "address", "note", "publish"} {
		command.MarkFlagsMutuallyExclusive("github", name)
	}
	command.RunE = func(cmd *cobra.Command, args []string) error {
		input.IfExists = store.PersonIfExists(ifExists)
		// Omit the default so creation still works against older daemons.
		if input.IfExists == store.PersonIfExistsError {
			input.IfExists = ""
		}
		if flags.Changed("github") {
			return runPersonCreateGitHub(cmd, args, githubLogin, input.IfExists, jsonOutput)
		}
		if inDaemon(cmd.Context()) {
			return errors.New("person create requires --github")
		}
		input.Emails = parsePersonCreateContacts(emails)
		input.Phones = parsePersonCreateContacts(phones)
		if err := store.ValidatePersonCreateInput(input); err != nil {
			return usageErr(cmd, err)
		}
		client, _, err := OpenHTTPStore(cmd.Context())
		if err != nil {
			return err
		}
		defer func() { _ = client.Close() }()
		person, err := client.CreateStandalonePerson(cmd.Context(), input)
		if err != nil {
			var conflict *daemonclient.APIError
			if errors.As(err, &conflict) && (conflict.Code == store.PersonCreateCodeAmbiguous || conflict.Code == store.PersonCreateCodeMatchesParticipant) {
				if jsonOutput {
					if writeErr := json.MarshalEncode(jsontext.NewEncoder(cmd.OutOrStdout()), struct {
						Error   string         `json:"error"`
						Message string         `json:"message"`
						Details jsontext.Value `json:"details,omitempty"`
					}{conflict.Code, conflict.Message, conflict.Details}); writeErr != nil {
						return writeErr
					}
				}
				return fmt.Errorf("%s: %s", conflict.Code, conflict.Message)
			}
			return err
		}
		if person == nil {
			return errors.New("person creation response was empty")
		}
		var basis []store.PersonMatchBasis
		matched := person.Ensure != nil && store.PersonEnsureStatus(person.Ensure.Status) == store.PersonEnsureMatchedExisting
		if matched && len(person.Ensure.MatchBasis) > 0 {
			match := person.Ensure.MatchBasis[0]
			basis = append(basis, store.PersonMatchBasis{Kind: store.ContactAddressKind(match.Kind), Value: match.Value})
		}
		if err := writePersonCreateResult(cmd, person, person.ID, person.DisplayName, strings.TrimSpace(input.Name), matched, basis, nil, jsonOutput); err != nil {
			return err
		}
		out := cmd.OutOrStdout()
		if !publish || (input.IfExists == store.PersonIfExistsReturn && (person.Ensure == nil || store.PersonEnsureStatus(person.Ensure.Status) != store.PersonEnsureCreated)) {
			return nil
		}
		_, err = daemonclient.APIResponse(client,
			func(api *apiclient.Client) (*generated.PublishCardDAVPersonResp, error) {
				return api.PublishCardDAVPersonWithResponse(cmd.Context(),
					&generated.PublishCardDAVPersonRequestOptions{
						PathParams: &generated.PublishCardDAVPersonPath{PersonID: person.ID},
					})
			})
		if err != nil {
			if jsonOutput {
				err = fmt.Errorf("person %d was created; %w", person.ID, err)
			}
			return fmt.Errorf("CardDAV publication failed: %w; retry with msgvault person publish %d "+
				"(use --preview and --approve if review is required)", err, person.ID)
		}
		if !jsonOutput {
			_, _ = fmt.Fprintf(out, "Person %d CardDAV publication updated\n", person.ID)
		}
		return nil
	}
	return command
}

// runPersonCreateGitHub seeds a person from a public GitHub profile. The
// daemon runs it so it holds the token and a caller cannot supply the profile.
func runPersonCreateGitHub(
	cmd *cobra.Command, args []string, login string, ifExists store.PersonIfExists, jsonOutput bool,
) (runErr error) {
	if ifExists != "" && ifExists != store.PersonIfExistsError && ifExists != store.PersonIfExistsReturn {
		return usageErr(cmd, fmt.Errorf("%w: if_exists must be error or return", store.ErrPersonCreateInvalid))
	}
	if !githubsync.ValidLogin(login) {
		return usageErr(cmd, fmt.Errorf("invalid GitHub login %q", login))
	}
	if sourceRequestFrom(cmd) == nil {
		return runDaemonCLICommandHTTPFromCobra(cmd, args)
	}
	if jsonOutput {
		defer func() {
			if runErr == nil {
				return
			}
			code := "person_create_failed"
			if errors.Is(runErr, store.ErrPersonBindingConflict) {
				code = "person_binding_conflict"
			}
			if _, ok := errors.AsType[*githubPersonExistsError](runErr); ok {
				code = "person_contact_exists"
			}
			if err := json.MarshalEncode(jsontext.NewEncoder(cmd.OutOrStdout()), struct {
				Error   string `json:"error"`
				Message string `json:"message"`
			}{code, runErr.Error()}); err != nil {
				runErr = errors.Join(runErr, err)
			}
		}()
	}
	state := invocationFromCommand(cmd)
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	st, cleanup, err := requestStore(cmd.Context())
	if err != nil {
		return err
	}
	defer cleanup()
	id, _, err := st.ParticipantByIdentifierContext(cmd.Context(), githubsync.SourceType, strings.ToLower(login))
	if err != nil {
		return err
	}
	var person *store.Person
	if id != 0 {
		person, err = st.PersonForParticipantsContext(cmd.Context(), []int64{id})
		if err != nil {
			return err
		}
	}
	if person != nil {
		person.Ensure = &store.PersonEnsureInfo{Status: store.PersonEnsureMatchedExisting, MatchBasis: []store.PersonMatchBasis{}, UnappliedContacts: []store.PersonUnappliedContact{}}
	} else {
		client, err := synccmd.OpenGitHub(state.cfg)
		if err != nil {
			return err
		}
		profile, err := client.Profile(cmd.Context(), login)
		if err != nil {
			return err
		}
		person, err = st.CreatePersonFromParticipantSeedContext(cmd.Context(), githubsync.SourceType,
			strings.ToLower(profile.Login), profile.Name, store.PersonProfileSeed{
				Company: profile.Company, Blog: profile.Blog, Email: profile.Email,
				SourceRef: "https://github.com/" + profile.Login,
			})
		if err != nil {
			return err
		}
		if person.Ensure.Status == store.PersonEnsureCreated {
			if err := reportLeftOutGitHubCompany(cmd, st, person.ID, profile.Company); err != nil {
				return err
			}
		}
	}
	matched := person.Ensure != nil && person.Ensure.Status == store.PersonEnsureMatchedExisting
	if matched && ifExists != store.PersonIfExistsReturn {
		return &githubPersonExistsError{login: login, personID: person.ID}
	}
	name := ""
	if person.DisplayName != nil {
		name = *person.DisplayName
	}
	return writePersonCreateResult(cmd, person, person.ID, person.DisplayName, name, matched,
		person.Ensure.MatchBasis, person.Ensure.UnappliedContacts, jsonOutput)
}

func reportLeftOutGitHubCompany(cmd *cobra.Command, st *store.Store, personID int64, company string) error {
	company = strings.TrimSpace(company)
	if company == "" {
		return nil
	}
	employments, err := st.ListEmploymentsContext(cmd.Context(), store.EmploymentFilter{PersonID: personID})
	if err != nil {
		return err
	}
	if len(employments) == 0 {
		if _, err := fmt.Fprintf(cmd.ErrOrStderr(), "Left out company %s: could not add it to the person\n", textutil.SanitizeTerminal(company)); err != nil {
			return fmt.Errorf("report left out company: %w", err)
		}
	}
	return nil
}

type githubPersonExistsError struct {
	login    string
	personID int64
}

func (e *githubPersonExistsError) Error() string {
	return fmt.Sprintf("GitHub user %s already belongs to person %d; use msgvault person get %d or --if-exists return", e.login, e.personID, e.personID)
}

func writePersonCreateResult(cmd *cobra.Command, person any, id int64, displayName *string, createdName string,
	matched bool, basis []store.PersonMatchBasis, unapplied []store.PersonUnappliedContact, jsonOutput bool,
) error {
	out := cmd.OutOrStdout()
	if jsonOutput {
		if err := json.MarshalEncode(jsontext.NewEncoder(out), person, json.Deterministic(true)); err != nil {
			return fmt.Errorf("write created person: %w", err)
		}
		return nil
	}
	var err error
	if matched {
		name := ""
		if displayName != nil {
			name = textutil.SanitizeTerminal(*displayName)
		}
		if len(basis) > 0 {
			_, err = fmt.Fprintf(out, "Matched person %d (%s) by %s %s\n", id, name, basis[0].Kind, textutil.SanitizeTerminal(basis[0].Value))
		} else {
			_, err = fmt.Fprintf(out, "Matched person %d (%s)\n", id, name)
		}
	} else {
		_, err = fmt.Fprintf(out, "Created person %d: %s\n", id, textutil.SanitizeTerminal(createdName))
	}
	for _, left := range unapplied {
		if err == nil {
			_, err = fmt.Fprintf(out, "Left out %s %s: another person or participant already holds it\n", left.Kind, textutil.SanitizeTerminal(left.Value))
		}
	}
	if err != nil {
		return fmt.Errorf("write created person: %w", err)
	}
	return nil
}

// parsePersonCreateContacts splits an optional trailing :type from each value.
// A bare email address keeps its full value.
func parsePersonCreateContacts(values []string) []store.PersonCreateContact {
	contacts := make([]store.PersonCreateContact, 0, len(values))
	for _, raw := range values {
		value, kind := raw, ""
		trimmed := strings.TrimSpace(raw)
		address, err := mail.ParseAddress(trimmed)
		if err != nil || address.Address != trimmed {
			if prefix, suffix, found := strings.CutLast(raw, ":"); found {
				value, kind = prefix, suffix
			}
		}
		contacts = append(contacts, store.PersonCreateContact{Value: value, Type: kind})
	}
	return contacts
}

func init() { personCmd.AddCommand(newPersonCreateCommand()) }
