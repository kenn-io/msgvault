package profilecmd

import (
	"errors"
	"fmt"
	"io"
	"strconv"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/clioutput"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/textutil"
	apiclient "go.kenn.io/msgvault/pkg/client"
	"go.kenn.io/msgvault/pkg/client/generated"
)

const (
	maxPersonBriefHistoryLimit = 200
	personBriefDateFormat      = "2006-01-02"
)

// personBriefGenerateLong warns that a manual generation is not free: the
// worker pays for the brief call and, when the person's cursors are already
// caught up, one bounded extraction page as well.
const personBriefGenerateLong = "Generate a person's brief now.\n\n" +
	"The daemon runs one manual sweep attempt for this person with the brief\n" +
	"forced, so it bypasses the minimum interval and the new-activity check but\n" +
	"still requires enrollment, a consented provider profile that allows\n" +
	"sensitive content, and available budget. A manual generation may also run\n" +
	"one bounded extraction page for the person, and it spends provider budget\n" +
	"for every call it makes.\n\n" +
	"A request that could never produce a brief is refused rather than reported\n" +
	"as a run that stored nothing: an unenrolled person, a brief lane turned off\n" +
	"with [people.sweep.brief] enabled = false, and a provider profile with\n" +
	"allow_sensitive = false each fail with the daemon's reason."

func (r Runtime) Brief() *cobra.Command {
	command := &cobra.Command{
		Use:   "brief",
		Short: "Read, generate, and enroll people in the \"last time we talked\" brief",
	}
	command.AddCommand(
		r.newPersonBriefShowCommand(),
		r.newPersonBriefHistoryCommand(),
		r.newPersonBriefGenerateCommand(),
		r.newPersonBriefRejectCommand(),
		r.newPersonBriefEnrollmentCommand("enroll", true),
		r.newPersonBriefEnrollmentCommand("unenroll", false),
	)
	return command
}

func (r Runtime) newPersonBriefShowCommand() *cobra.Command {
	command := &cobra.Command{
		Use:   "show <person-id>",
		Short: "Show a person's current brief version",
		Args:  cobra.ExactArgs(1),
	}
	clioutput.BindResult(command, func(cmd *cobra.Command, args []string) (personBriefResult[generated.PersonBrief], error) {
		personID, client, cleanup, err := r.openPersonBriefClient(cmd, args[0])
		if err != nil {
			return personBriefResult[generated.PersonBrief]{}, err
		}
		defer cleanup()
		response, err := daemonclient.APIResponse(client,
			func(api *apiclient.Client) (*generated.GetPersonBriefResp, error) {
				return api.GetPersonBriefWithResponse(cmd.Context(),
					&generated.GetPersonBriefRequestOptions{
						PathParams: &generated.GetPersonBriefPath{ID: personID},
					})
			})
		if err != nil {
			return personBriefResult[generated.PersonBrief]{}, err
		}
		return newPersonBriefResult(personID, response.JSON200, response.Body, "person brief response was empty")
	}, writePersonBriefRawJSON, writePersonBrief)
	return command
}

func (r Runtime) newPersonBriefHistoryCommand() *cobra.Command {
	var limit int
	command := &cobra.Command{
		Use:   "history <person-id>",
		Short: "List a person's brief version history",
		Args:  cobra.ExactArgs(1),
	}
	clioutput.BindResult(command, func(cmd *cobra.Command, args []string) (personBriefResult[generated.PersonBriefVersionsResponse], error) {
		personID, client, cleanup, err := r.openPersonBriefClient(cmd, args[0])
		if err != nil {
			return personBriefResult[generated.PersonBriefVersionsResponse]{}, err
		}
		defer cleanup()
		query := &generated.ListPersonBriefVersionsQuery{}
		if cmd.Flags().Changed("limit") {
			if limit < 1 || limit > maxPersonBriefHistoryLimit {
				return personBriefResult[generated.PersonBriefVersionsResponse]{}, r.UsageError(cmd, fmt.Errorf("--limit must be between 1 and %d",
					maxPersonBriefHistoryLimit))
			}
			bounded := int64(limit)
			query.Limit = &bounded
		}
		response, err := daemonclient.APIResponse(client,
			func(api *apiclient.Client) (*generated.ListPersonBriefVersionsResp, error) {
				return api.ListPersonBriefVersionsWithResponse(cmd.Context(),
					&generated.ListPersonBriefVersionsRequestOptions{
						PathParams: &generated.ListPersonBriefVersionsPath{ID: personID},
						Query:      query,
					})
			})
		if err != nil {
			return personBriefResult[generated.PersonBriefVersionsResponse]{}, err
		}
		return newPersonBriefResult(personID, response.JSON200, response.Body, "person brief history response was empty")
	}, writePersonBriefRawJSON, writePersonBriefHistory)
	command.Flags().IntVar(&limit, "limit", 20, "Maximum versions to list")
	return command
}

func (r Runtime) newPersonBriefGenerateCommand() *cobra.Command {
	command := &cobra.Command{
		Use:   "generate <person-id>",
		Short: "Generate a person's brief now",
		Long:  personBriefGenerateLong,
		Args:  cobra.ExactArgs(1),
	}
	clioutput.BindResult(command, func(cmd *cobra.Command, args []string) (personBriefResult[generated.PersonBriefRun], error) {
		personID, client, cleanup, err := r.openPersonBriefClient(cmd, args[0])
		if err != nil {
			return personBriefResult[generated.PersonBriefRun]{}, err
		}
		defer cleanup()
		response, err := daemonclient.APIResponse(client,
			func(api *apiclient.Client) (*generated.GeneratePersonBriefResp, error) {
				return api.GeneratePersonBriefWithResponse(cmd.Context(),
					&generated.GeneratePersonBriefRequestOptions{
						PathParams: &generated.GeneratePersonBriefPath{ID: personID},
					})
			})
		if err != nil {
			return personBriefResult[generated.PersonBriefRun]{}, err
		}
		return newPersonBriefResult(personID, response.JSON200, response.Body, "person brief generation response was empty")
	}, writePersonBriefRawJSON, writePersonBriefRun)
	return command
}

func (r Runtime) newPersonBriefRejectCommand() *cobra.Command {
	var reason string
	command := &cobra.Command{
		Use:   "reject <person-id>",
		Short: "Reject a person's current brief version",
		Long: "Reject a person's current brief version. The version stays readable in\n" +
			"history; the next generation produces the next version.",
		Args: cobra.ExactArgs(1),
	}
	clioutput.BindResult(command, func(cmd *cobra.Command, args []string) (personBriefResult[generated.PersonBrief], error) {
		personID, client, cleanup, err := r.openPersonBriefClient(cmd, args[0])
		if err != nil {
			return personBriefResult[generated.PersonBrief]{}, err
		}
		defer cleanup()
		// The route accepts an absent reason; the CLI always sends the
		// field so the request body says exactly what the owner typed.
		body := generated.RejectPersonBriefBody{Reason: &reason}
		response, err := daemonclient.APIResponse(client,
			func(api *apiclient.Client) (*generated.RejectPersonBriefResp, error) {
				return api.RejectPersonBriefWithResponse(cmd.Context(),
					&generated.RejectPersonBriefRequestOptions{
						PathParams: &generated.RejectPersonBriefPath{ID: personID},
						Body:       &body,
					})
			})
		if err != nil {
			return personBriefResult[generated.PersonBrief]{}, err
		}
		return newPersonBriefResult(personID, response.JSON200, response.Body, "person brief rejection response was empty")
	}, writePersonBriefRawJSON, writePersonBriefRejection)
	command.Flags().StringVar(&reason, "reason", "", "Why this version was rejected")
	return command
}

func (r Runtime) newPersonBriefEnrollmentCommand(action string, enrolled bool) *cobra.Command {
	var track bool
	short := "Enroll a durable person in generated briefs"
	if !enrolled {
		short = "Remove a durable person from generated briefs"
	}
	command := &cobra.Command{
		Use:   action + " <person-id>",
		Short: short,
		Args:  cobra.ExactArgs(1),
	}
	clioutput.BindResult(command, func(cmd *cobra.Command, args []string) (personBriefResult[generated.PersonBriefEnrollment], error) {
		personID, client, cleanup, err := r.openPersonBriefClient(cmd, args[0])
		if err != nil {
			return personBriefResult[generated.PersonBriefEnrollment]{}, err
		}
		defer cleanup()
		body := generated.SetPersonBriefEnrollmentBody{Enrolled: enrolled, Track: &track}
		response, err := daemonclient.APIResponse(client,
			func(api *apiclient.Client) (*generated.SetPersonBriefEnrollmentResp, error) {
				return api.SetPersonBriefEnrollmentWithResponse(cmd.Context(),
					&generated.SetPersonBriefEnrollmentRequestOptions{
						PathParams: &generated.SetPersonBriefEnrollmentPath{ID: personID},
						Body:       &body,
					})
			})
		if err != nil {
			return personBriefResult[generated.PersonBriefEnrollment]{}, err
		}
		return newPersonBriefResult(personID, response.JSON200, response.Body, "person brief enrollment response was empty")
	}, writePersonBriefRawJSON, writePersonBriefEnrollment)
	if enrolled {
		command.Flags().BoolVar(&track, "track", false,
			"Track the person first when it is not tracked yet")
	}
	return command
}

// openPersonBriefClient validates the person ID before any network call and
// opens the daemon client every brief command talks to.
func (r Runtime) openPersonBriefClient(
	cmd *cobra.Command, rawPersonID string,
) (int64, *daemonclient.Client, func(), error) {
	personID, err := r.PositiveID(cmd, rawPersonID, personValue)
	if err != nil {
		return 0, nil, nil, err
	}
	client, err := r.Open(cmd.Context())
	if err != nil {
		return 0, nil, nil, err
	}
	return personID, client, func() { _ = client.Close() }, nil
}

// personBriefResult pairs a decoded brief response with the daemon's exact body,
// which --json forwards so it never reshapes the contract a script depends on.
type personBriefResult[T any] struct {
	personID int64
	value    T
	body     []byte
}

func newPersonBriefResult[T any](
	personID int64, value *T, body []byte, emptyMessage string,
) (personBriefResult[T], error) {
	if value == nil {
		return personBriefResult[T]{}, errors.New(emptyMessage)
	}
	return personBriefResult[T]{personID: personID, value: *value, body: body}, nil
}

func writePersonBriefRawJSON[T any](w io.Writer, result personBriefResult[T]) error {
	if err := clioutput.WriteRawJSON(w, result.body); err != nil {
		return fmt.Errorf("write person brief JSON: %w", err)
	}
	return nil
}

func writePersonBriefRejection(w io.Writer, result personBriefResult[generated.PersonBrief]) error {
	brief := result.value
	_, err := fmt.Fprintf(w, "Person %d brief version %d: %s\nReason: %s\n",
		result.personID, brief.Version, brief.Status,
		personBriefReasonOrDash(brief.RejectedReason))
	if err != nil {
		return fmt.Errorf("write person brief rejection: %w", err)
	}
	return nil
}

func writePersonBriefEnrollment(w io.Writer, result personBriefResult[generated.PersonBriefEnrollment]) error {
	state := "not enrolled"
	if result.value.Enrolled {
		state = "enrolled"
	}
	if _, err := fmt.Fprintf(w, "Person %d brief: %s\n",
		result.personID, state); err != nil {
		return fmt.Errorf("write person brief enrollment: %w", err)
	}
	return nil
}

func writePersonBrief(w io.Writer, result personBriefResult[generated.PersonBrief]) error {
	brief := result.value
	if _, err := fmt.Fprintf(w, "Person %d brief version %d (%s, generated %s)\n",
		result.personID, brief.Version, brief.Status,
		brief.GeneratedAt.UTC().Format(personBriefDateFormat)); err != nil {
		return fmt.Errorf("write person brief: %w", err)
	}
	if _, err := fmt.Fprintf(w, "%s\n",
		textutil.SanitizeTerminal(brief.RenderedText)); err != nil {
		return fmt.Errorf("write person brief: %w", err)
	}
	if brief.RejectedAt != nil {
		if _, err := fmt.Fprintf(w, "Rejected %s: %s\n",
			brief.RejectedAt.UTC().Format(personBriefDateFormat),
			personBriefReasonOrDash(brief.RejectedReason)); err != nil {
			return fmt.Errorf("write person brief: %w", err)
		}
	}
	if brief.DroppedItemCount > 0 {
		if _, err := fmt.Fprintf(w, "Dropped items: %d\n", brief.DroppedItemCount); err != nil {
			return fmt.Errorf("write person brief: %w", err)
		}
	}
	if len(brief.Evidence) == 0 {
		if _, err := fmt.Fprintln(w, "Evidence: none"); err != nil {
			return fmt.Errorf("write person brief: %w", err)
		}
		return nil
	}
	if _, err := fmt.Fprintln(w, "Evidence:"); err != nil {
		return fmt.Errorf("write person brief: %w", err)
	}
	for _, item := range brief.Evidence {
		support := ""
		if !item.EvidenceSupported {
			support = " (unsupported)"
		}
		if _, err := fmt.Fprintf(w, "- %s %s%s\n",
			item.EventTime.UTC().Format(personBriefDateFormat),
			textutil.SanitizeTerminal(item.Directness), support); err != nil {
			return fmt.Errorf("write person brief: %w", err)
		}
	}
	return nil
}

func writePersonBriefHistory(w io.Writer, result personBriefResult[generated.PersonBriefVersionsResponse]) error {
	table := textutil.NewTableWriter(w)
	_, _ = fmt.Fprintln(table, "VERSION\tSTATUS\tGENERATED\tDROPPED\tEVIDENCE")
	for _, version := range result.value.Versions {
		_, _ = fmt.Fprintf(table, "%d\t%s\t%s\t%d\t%d\n", version.Version,
			textutil.SanitizeTerminal(version.Status),
			version.GeneratedAt.UTC().Format(personBriefDateFormat),
			version.DroppedItemCount, len(version.Evidence))
	}
	if err := table.Flush(); err != nil {
		return fmt.Errorf("write person brief history: %w", err)
	}
	return nil
}

func writePersonBriefRun(w io.Writer, result personBriefResult[generated.PersonBriefRun]) error {
	run := result.value
	attempt := run.AttemptID
	if attempt == "" {
		attempt = "-"
	}
	outcome := "no new version"
	if run.BriefVersion > 0 {
		outcome = "version " + strconv.FormatInt(run.BriefVersion, 10)
	}
	if run.BriefFailureClass != "" {
		outcome += " (" + textutil.SanitizeTerminal(run.BriefFailureClass) + ")"
	}
	if _, err := fmt.Fprintf(w, "Person %d brief run %s: attempt=%s %s\n", result.personID,
		textutil.SanitizeTerminal(run.RunID), textutil.SanitizeTerminal(attempt),
		outcome); err != nil {
		return fmt.Errorf("write person brief run: %w", err)
	}
	return nil
}

func personBriefReasonOrDash(reason string) string {
	if reason == "" {
		return "-"
	}
	return textutil.SanitizeTerminal(reason)
}
