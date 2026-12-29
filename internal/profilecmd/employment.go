package profilecmd

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/clioutput"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/textutil"
	apiclient "go.kenn.io/msgvault/pkg/client"
	"go.kenn.io/msgvault/pkg/client/generated"
)

type employmentCommands struct {
	Runtime

	employmentJSON                                                                                   bool
	employmentPersonID, employmentOrganizationID                                                     int64
	employmentLimit, employmentOffset                                                                int64
	employmentTitle, employmentRole, employmentDepartment, employmentLocation, employmentDescription string
	employmentStartDate, employmentEndDate, employmentSource                                         string
	employmentPrimary, employmentNoPrimary, employmentNotCurrent, employmentCurrentOnly              bool
	employmentMarkCurrent, employmentClearStart, employmentClearEnd                                  bool
}

func (r Runtime) Employment() *cobra.Command {
	c := &employmentCommands{Runtime: r}
	employmentCmd := &cobra.Command{Use: "employment", Short: "Manage employment records linking people and organizations"}
	employmentAddCmd := &cobra.Command{Use: "add", Short: "Add an employment record", Args: cobra.NoArgs, RunE: c.runAdd}
	employmentShowCmd := &cobra.Command{Use: "show <id>", Short: "Show an employment record", Args: cobra.ExactArgs(1), RunE: c.runShow}
	employmentSetCmd := &cobra.Command{Use: "set <id>", Short: "Update an employment record's mutable fields", Args: cobra.ExactArgs(1), RunE: c.runSet}
	employmentEndCmd := &cobra.Command{Use: "end <id>", Short: "End an employment without deleting its history", Args: cobra.ExactArgs(1), RunE: c.runEnd}
	employmentSetPrimaryCmd := &cobra.Command{Use: "set-primary <id>", Short: "Set the primary current employment", Args: cobra.ExactArgs(1), RunE: c.runSetPrimary}
	employmentDeleteCmd := &cobra.Command{Use: "delete <id>", Short: "Permanently delete an employment record", Args: cobra.ExactArgs(1), RunE: c.runDelete}
	employmentListCmd := &cobra.Command{Use: "list", Short: "List employment records", Args: cobra.NoArgs, RunE: c.runList}

	employmentCmd.AddCommand(employmentAddCmd, employmentShowCmd, employmentSetCmd, employmentEndCmd, employmentSetPrimaryCmd, employmentDeleteCmd, employmentListCmd)
	for _, command := range []*cobra.Command{employmentAddCmd, employmentShowCmd, employmentSetCmd, employmentEndCmd, employmentSetPrimaryCmd, employmentListCmd} {
		command.Flags().BoolVar(&c.employmentJSON, flagJSON, false, "Output as JSON")
	}
	employmentSetCmd.Flags().BoolVar(&c.employmentMarkCurrent, "current", false, "Mark the employment current again")
	employmentSetCmd.Flags().BoolVar(&c.employmentClearStart, "clear-start", false, "Remove the start date")
	employmentSetCmd.Flags().BoolVar(&c.employmentClearEnd, "clear-end", false, "Remove the end date")
	for _, command := range []*cobra.Command{employmentAddCmd, employmentSetCmd} {
		command.Flags().Int64Var(&c.employmentPersonID, "person", 0, "Person ID")
		command.Flags().Int64Var(&c.employmentOrganizationID, "organization", 0, "Organization ID")
		command.Flags().StringVar(&c.employmentTitle, "title", "", "Employment title")
		command.Flags().StringVar(&c.employmentRole, "role", "", "Employment role")
		command.Flags().StringVar(&c.employmentDepartment, "department", "", "Department")
		command.Flags().StringVar(&c.employmentLocation, "location", "", "Location")
		command.Flags().StringVar(&c.employmentDescription, "description", "", "Description")
		command.Flags().StringVar(&c.employmentStartDate, "start", "", "Partial start date")
		command.Flags().StringVar(&c.employmentEndDate, "end", "", "Partial end date")
		command.Flags().StringVar(&c.employmentSource, "source", "", "Value source")
		command.Flags().BoolVar(&c.employmentPrimary, "primary", false, "Make primary")
		command.Flags().BoolVar(&c.employmentNoPrimary, "no-primary", false, "Do not make primary")
		command.Flags().BoolVar(&c.employmentNotCurrent, "not-current", false, "Mark not current")
	}
	employmentEndCmd.Flags().StringVar(&c.employmentEndDate, "end", "", "Partial end date")
	employmentListCmd.Flags().Int64Var(&c.employmentPersonID, "person", 0, "Person ID")
	employmentListCmd.Flags().Int64Var(&c.employmentOrganizationID, "organization", 0, "Organization ID")
	employmentListCmd.Flags().BoolVar(&c.employmentCurrentOnly, "current-only", false, "Only current employments")
	employmentListCmd.Flags().Int64Var(&c.employmentLimit, "limit", 0, "Maximum results")
	employmentListCmd.Flags().Int64Var(&c.employmentOffset, "offset", 0, "Results to skip")
	return employmentCmd
}

func (c *employmentCommands) runAdd(cmd *cobra.Command, _ []string) error {
	body, err := c.employmentBodyFromFlags(cmd)
	if err != nil {
		return err
	}
	client, err := c.Open(cmd.Context())
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()
	resp, err := daemonclient.APIResponseWithStatuses(client, []int{http.StatusCreated}, func(api *apiclient.Client) (*generated.CreateEmploymentResp, error) {
		return api.CreateEmploymentWithResponse(cmd.Context(), &generated.CreateEmploymentRequestOptions{Body: &body})
	})
	if err != nil {
		return err
	}
	return c.writeCLIEmployment(cmd, resp.JSON201)
}

func (c *employmentCommands) runShow(cmd *cobra.Command, args []string) error {
	id, err := c.PositiveID(cmd, args[0], "employment")
	if err != nil {
		return err
	}
	client, err := c.Open(cmd.Context())
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()
	resp, err := getCLIEmployment(cmd, client, id)
	if err != nil {
		return err
	}
	return c.writeCLIEmployment(cmd, resp.JSON200)
}

func (c *employmentCommands) runSet(cmd *cobra.Command, args []string) error {
	id, err := c.PositiveID(cmd, args[0], "employment")
	if err != nil {
		return err
	}
	if c.employmentPrimary && c.employmentNoPrimary {
		return c.UsageError(cmd, errors.New("--primary and --no-primary are mutually exclusive"))
	}
	client, err := c.Open(cmd.Context())
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()
	current, err := getCLIEmployment(cmd, client, id)
	if err != nil {
		return err
	}
	if current.JSON200 == nil {
		return errors.New("employment response was empty")
	}
	body, err := c.employmentSetBody(cmd, current.JSON200)
	if err != nil {
		return err
	}
	resp, err := daemonclient.APIResponse(client, func(api *apiclient.Client) (*generated.PatchEmploymentResp, error) {
		return api.PatchEmploymentWithResponse(cmd.Context(), &generated.PatchEmploymentRequestOptions{PathParams: &generated.PatchEmploymentPath{ID: id}, Header: &generated.PatchEmploymentHeaders{IfMatch: employmentETag(id, current.JSON200.Revision)}, Body: &body})
	})
	if err != nil {
		return err
	}
	return c.writeCLIEmployment(cmd, resp.JSON200)
}

func (c *employmentCommands) runEnd(cmd *cobra.Command, args []string) error {
	id, err := c.PositiveID(cmd, args[0], "employment")
	if err != nil {
		return err
	}
	if strings.TrimSpace(c.employmentEndDate) == "" {
		return c.UsageError(cmd, errors.New("--end is required"))
	}
	client, err := c.Open(cmd.Context())
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()
	current, err := getCLIEmployment(cmd, client, id)
	if err != nil {
		return err
	}
	if current.JSON200 == nil {
		return errors.New("employment response was empty")
	}
	body := generated.EndEmploymentBody{EndDate: c.employmentEndDate}
	resp, err := daemonclient.APIResponse(client, func(api *apiclient.Client) (*generated.EndEmploymentResp, error) {
		return api.EndEmploymentWithResponse(cmd.Context(), &generated.EndEmploymentRequestOptions{PathParams: &generated.EndEmploymentPath{ID: id}, Header: &generated.EndEmploymentHeaders{IfMatch: employmentETag(id, current.JSON200.Revision)}, Body: &body})
	})
	if err != nil {
		return err
	}
	return c.writeCLIEmployment(cmd, resp.JSON200)
}

func (c *employmentCommands) runSetPrimary(cmd *cobra.Command, args []string) error {
	id, err := c.PositiveID(cmd, args[0], "employment")
	if err != nil {
		return err
	}
	client, err := c.Open(cmd.Context())
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()
	current, err := getCLIEmployment(cmd, client, id)
	if err != nil {
		return err
	}
	if current.JSON200 == nil {
		return errors.New("employment response was empty")
	}
	resp, err := daemonclient.APIResponse(client, func(api *apiclient.Client) (*generated.SetPrimaryEmploymentResp, error) {
		return api.SetPrimaryEmploymentWithResponse(cmd.Context(), &generated.SetPrimaryEmploymentRequestOptions{PathParams: &generated.SetPrimaryEmploymentPath{ID: id}, Header: &generated.SetPrimaryEmploymentHeaders{IfMatch: employmentETag(id, current.JSON200.Revision)}})
	})
	if err != nil {
		return err
	}
	return c.writeCLIEmployment(cmd, resp.JSON200)
}

func (c *employmentCommands) runDelete(cmd *cobra.Command, args []string) error {
	id, err := c.PositiveID(cmd, args[0], "employment")
	if err != nil {
		return err
	}
	client, err := c.Open(cmd.Context())
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()
	current, err := getCLIEmployment(cmd, client, id)
	if err != nil {
		return err
	}
	if current.JSON200 == nil {
		return errors.New("employment response was empty")
	}
	_, err = daemonclient.APIResponseWithStatuses(client, []int{http.StatusNoContent}, func(api *apiclient.Client) (*generated.DeleteEmploymentResp, error) {
		return api.DeleteEmploymentWithResponse(cmd.Context(), &generated.DeleteEmploymentRequestOptions{PathParams: &generated.DeleteEmploymentPath{ID: id}, Header: &generated.DeleteEmploymentHeaders{IfMatch: employmentETag(id, current.JSON200.Revision)}})
	})
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Deleted employment %d\n", id)
	return nil
}

func (c *employmentCommands) runList(cmd *cobra.Command, _ []string) error {
	personSet, organizationSet := cmd.Flags().Changed("person"), cmd.Flags().Changed("organization")
	if !personSet && !organizationSet {
		return c.UsageError(cmd, errors.New("--person or --organization is required"))
	}
	if personSet && organizationSet {
		return c.UsageError(cmd, errors.New("--person and --organization are mutually exclusive"))
	}
	var id int64
	if personSet {
		id = c.employmentPersonID
	} else {
		id = c.employmentOrganizationID
	}
	if id <= 0 {
		kind := "organization"
		if personSet {
			kind = personValue
		}
		return c.UsageError(cmd, fmt.Errorf("%s ID must be a positive integer", kind))
	}
	client, err := c.Open(cmd.Context())
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()
	currentOnly := c.employmentCurrentOnly
	var limit, offset *int64
	if cmd.Flags().Changed("limit") {
		limit = &c.employmentLimit
	}
	if cmd.Flags().Changed("offset") {
		offset = &c.employmentOffset
	}
	if personSet {
		resp, getErr := daemonclient.APIResponse(client, func(api *apiclient.Client) (*generated.ListPersonEmploymentsResp, error) {
			return api.ListPersonEmploymentsWithResponse(cmd.Context(), &generated.ListPersonEmploymentsRequestOptions{PathParams: &generated.ListPersonEmploymentsPath{ID: id}, Query: &generated.ListPersonEmploymentsQuery{CurrentOnly: &currentOnly, Limit: limit, Offset: offset}})
		})
		if getErr != nil {
			return getErr
		}
		if resp.JSON200 == nil {
			return errors.New("employment list response was empty")
		}
		return writeCLIEmploymentList(cmd, resp.JSON200, true, c.employmentJSON)
	}
	resp, getErr := daemonclient.APIResponse(client, func(api *apiclient.Client) (*generated.ListOrganizationEmploymentsResp, error) {
		return api.ListOrganizationEmploymentsWithResponse(cmd.Context(), &generated.ListOrganizationEmploymentsRequestOptions{PathParams: &generated.ListOrganizationEmploymentsPath{ID: id}, Query: &generated.ListOrganizationEmploymentsQuery{CurrentOnly: &currentOnly, Limit: limit, Offset: offset}})
	})
	if getErr != nil {
		return getErr
	}
	if resp.JSON200 == nil {
		return errors.New("employment list response was empty")
	}
	return writeCLIEmploymentList(cmd, resp.JSON200, false, c.employmentJSON)
}

func getCLIEmployment(cmd *cobra.Command, client *daemonclient.Client, id int64) (*generated.GetEmploymentResp, error) {
	return daemonclient.APIResponse(client, func(api *apiclient.Client) (*generated.GetEmploymentResp, error) {
		return api.GetEmploymentWithResponse(cmd.Context(), &generated.GetEmploymentRequestOptions{PathParams: &generated.GetEmploymentPath{ID: id}})
	})
}
func employmentETag(id, revision int64) string {
	return fmt.Sprintf(`"employment-%d-r%d"`, id, revision)
}

func (c *employmentCommands) employmentBodyFromFlags(cmd *cobra.Command) (generated.CreateEmploymentBody, error) {
	if c.employmentPrimary && c.employmentNoPrimary {
		return generated.CreateEmploymentBody{}, c.UsageError(cmd, errors.New("--primary and --no-primary are mutually exclusive"))
	}
	if c.employmentPersonID <= 0 {
		return generated.CreateEmploymentBody{}, c.UsageError(cmd, errors.New("--person is required and must be a positive integer"))
	}
	if c.employmentOrganizationID <= 0 {
		return generated.CreateEmploymentBody{}, c.UsageError(cmd, errors.New("--organization is required and must be a positive integer"))
	}
	source := strings.TrimSpace(c.employmentSource)
	if source == "" {
		source = "user"
	}
	body := generated.CreateEmploymentBody{PersonID: c.employmentPersonID, OrganizationID: c.employmentOrganizationID, Source: generated.EmploymentBodySource(source)}
	if cmd.Flags().Changed("title") {
		body.Title = &c.employmentTitle
	}
	if cmd.Flags().Changed("role") {
		body.Role = &c.employmentRole
	}
	if cmd.Flags().Changed("department") {
		body.Department = &c.employmentDepartment
	}
	if cmd.Flags().Changed("location") {
		body.Location = &c.employmentLocation
	}
	if cmd.Flags().Changed("description") {
		body.Description = &c.employmentDescription
	}
	if cmd.Flags().Changed("start") {
		body.StartDate = &c.employmentStartDate
	}
	if cmd.Flags().Changed("end") {
		body.EndDate = &c.employmentEndDate
	}
	if c.employmentPrimary {
		value := true
		body.IsPrimary = &value
	}
	if c.employmentNoPrimary {
		value := false
		body.IsPrimary = &value
	}
	if c.employmentNotCurrent {
		value := false
		body.IsCurrent = &value
	}
	return body, nil
}

// employmentSetBody merges changed flags over the fetched record so the
// full-replace PATCH never wipes fields the user did not mention.
func (c *employmentCommands) employmentSetBody(cmd *cobra.Command, current *generated.Employment) (generated.CreateEmploymentBody, error) {
	body := generated.CreateEmploymentBody{
		PersonID:       current.PersonID,
		OrganizationID: current.OrganizationID,
		Source:         generated.EmploymentBodySource(current.Source),
		SourceRef:      current.SourceRef,
		Confidence:     current.Confidence,
		AddressID:      current.AddressID,
		Title:          current.Title,
		Role:           current.Role,
		Department:     current.Department,
		Location:       current.Location,
		Description:    current.Description,
	}
	if cmd.Flags().Changed("person") {
		if c.employmentPersonID <= 0 {
			return body, c.UsageError(cmd, errors.New("--person must be a positive integer"))
		}
		body.PersonID = c.employmentPersonID
	}
	if cmd.Flags().Changed("organization") {
		if c.employmentOrganizationID <= 0 {
			return body, c.UsageError(cmd, errors.New("--organization must be a positive integer"))
		}
		body.OrganizationID = c.employmentOrganizationID
		if body.OrganizationID != current.OrganizationID {
			// The stored address belongs to the previous organization.
			body.AddressID = nil
		}
	}
	if cmd.Flags().Changed("source") {
		body.Source = generated.EmploymentBodySource(strings.TrimSpace(c.employmentSource))
		// The stored reference and confidence describe the previous provenance.
		body.SourceRef = nil
		body.Confidence = nil
	}
	if cmd.Flags().Changed("title") {
		body.Title = &c.employmentTitle
	}
	if cmd.Flags().Changed("role") {
		body.Role = &c.employmentRole
	}
	if cmd.Flags().Changed("department") {
		body.Department = &c.employmentDepartment
	}
	if cmd.Flags().Changed("location") {
		body.Location = &c.employmentLocation
	}
	if cmd.Flags().Changed("description") {
		body.Description = &c.employmentDescription
	}
	switch {
	case c.employmentClearStart:
		if cmd.Flags().Changed("start") {
			return body, c.UsageError(cmd, errors.New("--start and --clear-start are mutually exclusive"))
		}
	case cmd.Flags().Changed("start"):
		if strings.TrimSpace(c.employmentStartDate) == "" {
			return body, c.UsageError(cmd, errors.New("--start must not be empty; use --clear-start to remove the start date"))
		}
		body.StartDate = &c.employmentStartDate
	default:
		if date, ok := cliPartialDateString(current.StartDate); ok {
			body.StartDate = &date
		}
	}
	switch {
	case c.employmentClearEnd:
		if cmd.Flags().Changed("end") {
			return body, c.UsageError(cmd, errors.New("--end and --clear-end are mutually exclusive"))
		}
	case cmd.Flags().Changed("end"):
		if strings.TrimSpace(c.employmentEndDate) == "" {
			return body, c.UsageError(cmd, errors.New("--end must not be empty; use --clear-end to remove the end date"))
		}
		body.EndDate = &c.employmentEndDate
	default:
		if date, ok := cliPartialDateString(current.EndDate); ok {
			body.EndDate = &date
		}
	}
	if c.employmentMarkCurrent && c.employmentNotCurrent {
		return body, c.UsageError(cmd, errors.New("--current and --not-current are mutually exclusive"))
	}
	isCurrent := current.IsCurrent
	if c.employmentNotCurrent {
		isCurrent = false
	}
	if cmd.Flags().Changed("end") {
		isCurrent = false
	}
	if c.employmentMarkCurrent {
		if body.EndDate != nil {
			return body, c.UsageError(cmd, errors.New("--current requires the employment to have no end date; combine it with --clear-end"))
		}
		isCurrent = true
	}
	body.IsCurrent = &isCurrent
	isPrimary := current.IsPrimary
	if c.employmentPrimary {
		if !isCurrent {
			return body, c.UsageError(cmd,
				errors.New("--primary cannot be combined with --not-current or --end: a historical employment cannot be primary"))
		}
		isPrimary = true
	}
	if c.employmentNoPrimary {
		isPrimary = false
	}
	if !isCurrent {
		// The store rejects historical primaries; ending an employment
		// demotes it, matching the server-side end operation.
		isPrimary = false
	}
	body.IsPrimary = &isPrimary
	return body, nil
}

// cliPartialDateString renders a partial date for request bodies; the second
// return is false when there is no date to send.
func cliPartialDateString(value *generated.PartialDate) (string, bool) {
	if value == nil || value.Year == nil {
		return "", false
	}
	return formatCLIPartialDate(value), true
}

func (c *employmentCommands) writeCLIEmployment(cmd *cobra.Command, employment *generated.Employment) error {
	if employment == nil {
		return errors.New("employment response was empty")
	}
	if c.employmentJSON {
		return json.MarshalEncode(jsontext.NewEncoder(cmd.OutOrStdout()), employment, json.Deterministic(true))
	}
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Employment: %d\nPerson: %d\nOrganization: %d\nTitle: %s\nRole: %s\nDepartment: %s\nStart date: %s\nEnd date: %s\nCurrent: %t\nPrimary: %t\nSource: %s\nRevision: %d\n", employment.ID, employment.PersonID, employment.OrganizationID, clioutput.StringOrDash(employment.Title), clioutput.StringOrDash(employment.Role), clioutput.StringOrDash(employment.Department), formatCLIPartialDate(employment.StartDate), formatCLIPartialDate(employment.EndDate), employment.IsCurrent, employment.IsPrimary, employment.Source, employment.Revision)
	return nil
}
func writeCLIEmploymentList(
	cmd *cobra.Command, response *generated.EmploymentsResponse,
	personScoped, jsonOutput bool,
) error {
	if response == nil {
		return errors.New("employment list response was empty")
	}
	if jsonOutput {
		return json.MarshalEncode(jsontext.NewEncoder(cmd.OutOrStdout()), response, json.Deterministic(true))
	}

	// A person-scoped listing distinguishes rows by employer; an
	// organization-scoped listing distinguishes them by employee.
	counterpartHeader := "ORGANIZATION"
	counterpartID := func(employment generated.Employment) int64 { return employment.OrganizationID }
	if !personScoped {
		counterpartHeader = "PERSON"
		counterpartID = func(employment generated.Employment) int64 { return employment.PersonID }
	}
	w := textutil.NewTableWriter(cmd.OutOrStdout())
	_, _ = fmt.Fprintln(w, "ID\t"+counterpartHeader+"\tTITLE\tSTART\tEND\tCURRENT\tPRIMARY")
	for _, employment := range response.Employments {
		_, _ = fmt.Fprintf(w, "%d\t%d\t%s\t%s\t%s\t%t\t%t\n", employment.ID, counterpartID(employment), clioutput.StringOrDash(employment.Title), formatCLIPartialDate(employment.StartDate), formatCLIPartialDate(employment.EndDate), employment.IsCurrent, employment.IsPrimary)
	}
	if err := w.Flush(); err != nil {
		return fmt.Errorf("flush employment table: %w", err)
	}
	if personScoped && response.Projection != nil {
		projection := response.Projection
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Current company: %s\nCurrent title: %s\n", projection.OrganizationName, clioutput.StringOrDash(projection.Title))
		if projection.Role != nil && *projection.Role != "" {
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Current role: %s\n", *projection.Role)
		}
		if len(projection.Vcard.Org) > 0 {
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "vCard ORG: %s\n", strings.Join(projection.Vcard.Org, ";"))
		}
	}
	return nil
}
