package profilecmd

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/clioutput"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/textutil"
	apiclient "go.kenn.io/msgvault/pkg/client"
	"go.kenn.io/msgvault/pkg/client/generated"
)

type relationshipCommands struct {
	Runtime

	relationshipStartDate              string
	relationshipEndDate                string
	relationshipNotes                  string
	relationshipIncludeEnded           bool
	relationshipTypeSymmetric          bool
	relationshipTypeColor              string
	relationshipTypeIcon               string
	relationshipTypeUpdateForwardLabel string
	relationshipTypeUpdateReverseLabel string
	relationshipTypeUpdateRelatedType  string
	relationshipTypeUpdateColor        string
	relationshipTypeUpdateIcon         string
	relationshipTypeUpdateDescription  string
	relationshipReviewStatus           string
}

// Relationships builds the top-level relationship-type command and the relationship subcommand of person.
func (r Runtime) Relationships() (types, relationships *cobra.Command) {
	c := &relationshipCommands{Runtime: r}
	relationshipTypeCmd := &cobra.Command{
		Use:   "relationship-type",
		Short: "Manage person relationship types",
		Long: "Manage person relationship types.\n\n" +
			"A type carries a forward and a reverse label so one stored relationship renders\n" +
			"correctly from both people's profiles; Msgvault never stores a mirrored second row.\n" +
			"The forward label completes the sentence \"<source> is the ___ of <target>\".",
	}
	relationshipTypeListCmd := &cobra.Command{
		Use:   "list",
		Short: "List person relationship types",
		Args:  cobra.NoArgs,
	}
	relationshipTypeCreateCmd := &cobra.Command{
		Use:   "create <slug> <forward-label> <reverse-label>",
		Short: "Create a user-owned relationship type",
		Long: "Create a user-owned relationship type.\n\n" +
			"The forward label completes \"<source> is the ___ of <target>\"; the reverse label\n" +
			"completes the same sentence for the other person. For --symmetric types both labels\n" +
			"must be identical.",
		Args: cobra.ExactArgs(3),
	}
	relationshipTypeUpdateCmd := &cobra.Command{
		Use:   "update <type-id>",
		Short: "Update a relationship type's labels or presentation",
		Args:  cobra.ExactArgs(1),
	}
	relationshipTypeDeleteCmd := &cobra.Command{
		Use:   "delete <type-id>",
		Short: "Delete an unused user-owned relationship type",
		Args:  cobra.ExactArgs(1),
		RunE:  c.runTypeDelete,
	}
	personRelationshipCmd := &cobra.Command{
		Use:   "relationship",
		Short: "Manage a person's typed relationships",
	}
	personRelationshipListCmd := &cobra.Command{
		Use:   "list <person-id>",
		Short: "List one person's relationships from that person's side",
		Args:  cobra.ExactArgs(1),
	}
	personRelationshipAddCmd := &cobra.Command{
		Use:   "add <source-person-id> <type-slug> <target-person-id>",
		Short: "Declare a relationship between two persons",
		Long: "Declare a relationship between two persons.\n\n" +
			"Arguments read as a sentence: \"<source> is the <type> of <target>\". Exactly one row\n" +
			"is stored; the type's reverse label presents the same row from the other person's side.",
		Args: cobra.ExactArgs(3),
	}
	personRelationshipEndCmd := &cobra.Command{
		Use:   "end <relationship-id> <until-date>",
		Short: "Record that a relationship stopped being true",
		Args:  cobra.ExactArgs(2),
	}
	personRelationshipDeleteCmd := &cobra.Command{
		Use:   "delete <relationship-id>",
		Short: "Delete a relationship that should never have been recorded",
		Args:  cobra.ExactArgs(1),
		RunE:  c.runDelete,
	}
	personRelationshipReviewsCmd := &cobra.Command{
		Use:   "reviews",
		Short: "List imported vCard RELATED values awaiting review",
		Args:  cobra.NoArgs,
	}

	relationshipTypeCmd.AddCommand(relationshipTypeListCmd, relationshipTypeCreateCmd,
		relationshipTypeUpdateCmd, relationshipTypeDeleteCmd)
	personRelationshipCmd.AddCommand(personRelationshipListCmd, personRelationshipAddCmd,
		personRelationshipEndCmd, personRelationshipDeleteCmd, personRelationshipReviewsCmd)

	clioutput.BindResult(relationshipTypeListCmd, c.runTypeList, clioutput.WriteCompactJSON, writeCLIRelationshipTypes)
	clioutput.BindResult(relationshipTypeCreateCmd, c.runTypeCreate, clioutput.WriteCompactJSON, writeCLIRelationshipType)
	clioutput.BindResult(relationshipTypeUpdateCmd, c.runTypeUpdate, clioutput.WriteCompactJSON, writeCLIRelationshipType)
	clioutput.BindResult(personRelationshipListCmd, c.runList, clioutput.WriteCompactJSON, writeCLIPersonRelationships)
	clioutput.BindResult(personRelationshipAddCmd, c.runAdd, clioutput.WriteCompactJSON, writeCLIPersonRelationship)
	clioutput.BindResult(personRelationshipEndCmd, c.runEnd, clioutput.WriteCompactJSON, writeCLIPersonRelationship)
	clioutput.BindResult(personRelationshipReviewsCmd, c.runReviews, clioutput.WriteCompactJSON, writeCLIRelationshipReviews)
	relationshipTypeCreateCmd.Flags().BoolVar(&c.relationshipTypeSymmetric, "symmetric", false,
		"The relationship reads the same from both sides; both labels must be identical")
	relationshipTypeCreateCmd.Flags().StringVar(&c.relationshipTypeColor, "color", "", "Presentation colour")
	relationshipTypeCreateCmd.Flags().StringVar(&c.relationshipTypeIcon, "icon", "", "Presentation icon")
	relationshipTypeUpdateCmd.Flags().StringVar(&c.relationshipTypeUpdateForwardLabel, "forward-label", "", "Forward label")
	relationshipTypeUpdateCmd.Flags().StringVar(&c.relationshipTypeUpdateReverseLabel, "reverse-label", "", "Reverse label")
	relationshipTypeUpdateCmd.Flags().StringVar(&c.relationshipTypeUpdateRelatedType, "vcard-related-type", "", "vCard RELATED TYPE mapping")
	relationshipTypeUpdateCmd.Flags().StringVar(&c.relationshipTypeUpdateColor, "color", "", "Presentation colour")
	relationshipTypeUpdateCmd.Flags().StringVar(&c.relationshipTypeUpdateIcon, "icon", "", "Presentation icon")
	relationshipTypeUpdateCmd.Flags().StringVar(&c.relationshipTypeUpdateDescription, "description", "", "Description")
	personRelationshipAddCmd.Flags().StringVar(&c.relationshipStartDate, "from", "", "Partial start date: YYYY, YYYY-MM, or YYYY-MM-DD")
	personRelationshipAddCmd.Flags().StringVar(&c.relationshipEndDate, "until", "", "Partial end date for a relationship that has already ended")
	personRelationshipAddCmd.Flags().StringVar(&c.relationshipNotes, "notes", "", "Free-text notes")
	personRelationshipListCmd.Flags().BoolVar(&c.relationshipIncludeEnded, "include-ended", false,
		"Include relationships that have ended")
	personRelationshipReviewsCmd.Flags().StringVar(&c.relationshipReviewStatus, "status", "",
		"Filter by review status: pending, accepted, or rejected")
	return relationshipTypeCmd, personRelationshipCmd
}

func (c *relationshipCommands) runTypeList(cmd *cobra.Command, _ []string) ([]generated.RelationshipType, error) {
	client, err := c.Open(cmd.Context())
	if err != nil {
		return nil, err
	}
	defer func() { _ = client.Close() }()
	resp, err := daemonclient.APIResponse(client,
		func(api *apiclient.Client) (*generated.ListRelationshipTypesResp, error) {
			return api.ListRelationshipTypesWithResponse(cmd.Context())
		})
	if err != nil {
		return nil, err
	}
	if resp.JSON200 == nil {
		return nil, errors.New("relationship types response was empty")
	}
	return resp.JSON200.RelationshipTypes, nil
}

func writeCLIRelationshipTypes(w io.Writer, relationshipTypes []generated.RelationshipType) error {
	table := textutil.NewTableWriter(w)
	_, _ = fmt.Fprintln(table, "ID\tSLUG\tFORWARD\tREVERSE\tSYMMETRIC\tVCARD TYPE\tOWNER\tREVISION")
	for _, relationshipType := range relationshipTypes {
		_, _ = fmt.Fprintf(table, "%d\t%s\t%s\t%s\t%t\t%s\t%s\t%d\n",
			relationshipType.ID, relationshipType.Slug, relationshipType.ForwardLabel,
			relationshipType.ReverseLabel, relationshipType.IsSymmetric,
			clioutput.StringOrDash(relationshipType.VcardRelatedType), relationshipType.Ownership,
			relationshipType.Revision)
	}
	return table.Flush()
}

func (c *relationshipCommands) runTypeCreate(cmd *cobra.Command, args []string) (*generated.RelationshipType, error) {
	slug, forward, reverse := strings.TrimSpace(args[0]), strings.TrimSpace(args[1]), strings.TrimSpace(args[2])
	if slug == "" || forward == "" || reverse == "" {
		return nil, c.UsageError(cmd, errors.New("slug, forward label, and reverse label are required"))
	}
	if c.relationshipTypeSymmetric && forward != reverse {
		return nil, c.UsageError(cmd, errors.New("a symmetric type requires identical forward and reverse labels"))
	}
	client, err := c.Open(cmd.Context())
	if err != nil {
		return nil, err
	}
	defer func() { _ = client.Close() }()
	body := generated.CreateRelationshipTypeBody{
		Slug: slug, ForwardLabel: forward, ReverseLabel: reverse, IsSymmetric: &c.relationshipTypeSymmetric,
		Color: optionalCLIFlag(c.relationshipTypeColor), Icon: optionalCLIFlag(c.relationshipTypeIcon),
	}
	resp, err := daemonclient.APIResponseWithStatuses(client, []int{http.StatusCreated},
		func(api *apiclient.Client) (*generated.CreateRelationshipTypeResp, error) {
			return api.CreateRelationshipTypeWithResponse(cmd.Context(),
				&generated.CreateRelationshipTypeRequestOptions{Body: &body})
		})
	if err != nil {
		return nil, err
	}
	return clioutput.NonEmpty(resp.JSON201, "relationship type response was empty")
}

func (c *relationshipCommands) runTypeUpdate(cmd *cobra.Command, args []string) (*generated.RelationshipType, error) {
	id, err := c.PositiveID(cmd, args[0], "relationship type")
	if err != nil {
		return nil, err
	}
	body, err := c.relationshipTypeUpdateBody(cmd)
	if err != nil {
		return nil, err
	}
	client, err := c.Open(cmd.Context())
	if err != nil {
		return nil, err
	}
	defer func() { _ = client.Close() }()
	current, err := getCLIRelationshipType(cmd, client, id)
	if err != nil {
		return nil, err
	}
	if current.JSON200 == nil {
		return nil, errors.New("relationship type response was empty")
	}
	etag := fmt.Sprintf(`"relationship-type-%d-r%d"`, id, current.JSON200.Revision)
	resp, err := daemonclient.APIResponse(client,
		func(api *apiclient.Client) (*generated.PatchRelationshipTypeResp, error) {
			return api.PatchRelationshipTypeWithResponse(cmd.Context(),
				&generated.PatchRelationshipTypeRequestOptions{
					PathParams: &generated.PatchRelationshipTypePath{ID: id},
					Header:     &generated.PatchRelationshipTypeHeaders{IfMatch: etag},
					Body:       body,
				})
		})
	if err != nil {
		return nil, err
	}
	return clioutput.NonEmpty(resp.JSON200, "relationship type response was empty")
}

func (c *relationshipCommands) relationshipTypeUpdateBody(cmd *cobra.Command) (*generated.PatchRelationshipTypeBody, error) {
	flags := cmd.Flags()
	body := &generated.PatchRelationshipTypeBody{}
	if flags.Changed("forward-label") {
		value := strings.TrimSpace(c.relationshipTypeUpdateForwardLabel)
		if value == "" {
			return nil, c.UsageError(cmd, errors.New("forward label must not be empty"))
		}
		body.ForwardLabel = &value
	}
	if flags.Changed("reverse-label") {
		value := strings.TrimSpace(c.relationshipTypeUpdateReverseLabel)
		if value == "" {
			return nil, c.UsageError(cmd, errors.New("reverse label must not be empty"))
		}
		body.ReverseLabel = &value
	}
	if flags.Changed("vcard-related-type") {
		value := strings.TrimSpace(c.relationshipTypeUpdateRelatedType)
		body.VcardRelatedType = &value
	}
	if flags.Changed("color") {
		value := strings.TrimSpace(c.relationshipTypeUpdateColor)
		body.Color = &value
	}
	if flags.Changed("icon") {
		value := strings.TrimSpace(c.relationshipTypeUpdateIcon)
		body.Icon = &value
	}
	if flags.Changed("description") {
		value := strings.TrimSpace(c.relationshipTypeUpdateDescription)
		body.Description = &value
	}
	if body.ForwardLabel == nil && body.ReverseLabel == nil && body.VcardRelatedType == nil &&
		body.Color == nil && body.Icon == nil && body.Description == nil {
		return nil, c.UsageError(cmd, errors.New("at least one update flag is required"))
	}
	return body, nil
}

func (c *relationshipCommands) runTypeDelete(cmd *cobra.Command, args []string) error {
	id, err := c.PositiveID(cmd, args[0], "relationship type")
	if err != nil {
		return err
	}
	client, err := c.Open(cmd.Context())
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()
	current, err := getCLIRelationshipType(cmd, client, id)
	if err != nil {
		return err
	}
	if current.JSON200 == nil {
		return errors.New("relationship type response was empty")
	}
	etag := fmt.Sprintf(`"relationship-type-%d-r%d"`, id, current.JSON200.Revision)
	if _, err := daemonclient.APIResponseWithStatuses(client, []int{http.StatusNoContent},
		func(api *apiclient.Client) (*generated.DeleteRelationshipTypeResp, error) {
			return api.DeleteRelationshipTypeWithResponse(cmd.Context(),
				&generated.DeleteRelationshipTypeRequestOptions{
					PathParams: &generated.DeleteRelationshipTypePath{ID: id},
					Header:     &generated.DeleteRelationshipTypeHeaders{IfMatch: etag},
				})
		}); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Deleted relationship type %d\n", id)
	return nil
}

func (c *relationshipCommands) runList(cmd *cobra.Command, args []string) ([]generated.PersonRelationshipView, error) {
	personID, err := c.PositiveID(cmd, args[0], personValue)
	if err != nil {
		return nil, err
	}
	client, err := c.Open(cmd.Context())
	if err != nil {
		return nil, err
	}
	defer func() { _ = client.Close() }()
	query := &generated.ListPersonRelationshipsQuery{}
	if c.relationshipIncludeEnded {
		query.IncludeEnded = &c.relationshipIncludeEnded
	}
	resp, err := daemonclient.APIResponse(client,
		func(api *apiclient.Client) (*generated.ListPersonRelationshipsResp, error) {
			return api.ListPersonRelationshipsWithResponse(cmd.Context(),
				&generated.ListPersonRelationshipsRequestOptions{
					PathParams: &generated.ListPersonRelationshipsPath{ID: personID}, Query: query,
				})
		})
	if err != nil {
		return nil, err
	}
	if resp.JSON200 == nil {
		return nil, errors.New("person relationships response was empty")
	}
	return resp.JSON200.Relationships, nil
}

func writeCLIPersonRelationships(w io.Writer, views []generated.PersonRelationshipView) error {
	table := textutil.NewTableWriter(w)
	_, _ = fmt.Fprintln(table, "ID\tCOUNTERPART\tIS\tDIRECTION\tFROM\tUNTIL\tSTATUS")
	for _, view := range views {
		_, _ = fmt.Fprintf(table, "%d\t%s\t%s\t%s\t%s\t%s\t%s\n",
			view.Relationship.ID, formatCLIRelationshipCounterpart(view.CounterpartPersonID,
				view.CounterpartDisplayName, view.CounterpartVcardUID), view.CounterpartLabel,
			view.Direction, formatCLIPartialDate(view.Relationship.StartDate),
			formatCLIPartialDate(view.Relationship.EndDate), view.Relationship.Status)
	}
	return table.Flush()
}

func (c *relationshipCommands) runAdd(cmd *cobra.Command, args []string) (*generated.PersonRelationship, error) {
	sourceID, err := c.PositiveID(cmd, args[0], "source person")
	if err != nil {
		return nil, err
	}
	typeSlug := strings.TrimSpace(args[1])
	if typeSlug == "" {
		return nil, c.UsageError(cmd, errors.New("relationship type slug is required"))
	}
	targetID, err := c.PositiveID(cmd, args[2], "target person")
	if err != nil {
		return nil, err
	}
	if sourceID == targetID {
		return nil, c.UsageError(cmd, errors.New("a person cannot have a relationship with itself"))
	}
	client, err := c.Open(cmd.Context())
	if err != nil {
		return nil, err
	}
	defer func() { _ = client.Close() }()
	body := generated.CreatePersonRelationshipBody{
		SourcePersonID: sourceID, TargetPersonID: targetID, RelationshipTypeSlug: typeSlug,
		StartDate: optionalCLIFlag(c.relationshipStartDate), EndDate: optionalCLIFlag(c.relationshipEndDate),
		Notes: optionalCLIFlag(c.relationshipNotes),
	}
	resp, err := daemonclient.APIResponseWithStatuses(client, []int{http.StatusCreated},
		func(api *apiclient.Client) (*generated.CreatePersonRelationshipResp, error) {
			return api.CreatePersonRelationshipWithResponse(cmd.Context(),
				&generated.CreatePersonRelationshipRequestOptions{Body: &body})
		})
	if err != nil {
		return nil, err
	}
	return clioutput.NonEmpty(resp.JSON201, "relationship response was empty")
}

func (c *relationshipCommands) runEnd(cmd *cobra.Command, args []string) (*generated.PersonRelationship, error) {
	id, err := c.PositiveID(cmd, args[0], "relationship")
	if err != nil {
		return nil, err
	}
	until := strings.TrimSpace(args[1])
	if until == "" {
		return nil, c.UsageError(cmd, errors.New("an end date is required"))
	}
	client, err := c.Open(cmd.Context())
	if err != nil {
		return nil, err
	}
	defer func() { _ = client.Close() }()
	current, err := getCLIPersonRelationship(cmd, client, id)
	if err != nil {
		return nil, err
	}
	if current.JSON200 == nil {
		return nil, errors.New("relationship response was empty")
	}
	etag := fmt.Sprintf(`"person-relationship-%d-r%d"`, id, current.JSON200.Revision)
	body := generated.PatchPersonRelationshipBody{EndDate: &until}
	resp, err := daemonclient.APIResponse(client,
		func(api *apiclient.Client) (*generated.PatchPersonRelationshipResp, error) {
			return api.PatchPersonRelationshipWithResponse(cmd.Context(),
				&generated.PatchPersonRelationshipRequestOptions{
					PathParams: &generated.PatchPersonRelationshipPath{ID: id},
					Header:     &generated.PatchPersonRelationshipHeaders{IfMatch: etag}, Body: &body,
				})
		})
	if err != nil {
		return nil, err
	}
	return clioutput.NonEmpty(resp.JSON200, "relationship response was empty")
}

func (c *relationshipCommands) runDelete(cmd *cobra.Command, args []string) error {
	id, err := c.PositiveID(cmd, args[0], "relationship")
	if err != nil {
		return err
	}
	client, err := c.Open(cmd.Context())
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()
	current, err := getCLIPersonRelationship(cmd, client, id)
	if err != nil {
		return err
	}
	if current.JSON200 == nil {
		return errors.New("relationship response was empty")
	}
	etag := fmt.Sprintf(`"person-relationship-%d-r%d"`, id, current.JSON200.Revision)
	if _, err := daemonclient.APIResponseWithStatuses(client, []int{http.StatusNoContent},
		func(api *apiclient.Client) (*generated.DeletePersonRelationshipResp, error) {
			return api.DeletePersonRelationshipWithResponse(cmd.Context(),
				&generated.DeletePersonRelationshipRequestOptions{
					PathParams: &generated.DeletePersonRelationshipPath{ID: id},
					Header:     &generated.DeletePersonRelationshipHeaders{IfMatch: etag},
				})
		}); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Deleted relationship %d\n", id)
	return nil
}

func (c *relationshipCommands) runReviews(cmd *cobra.Command, _ []string) ([]generated.RelationshipReview, error) {
	status := strings.TrimSpace(c.relationshipReviewStatus)
	query := &generated.ListPersonRelationshipReviewsQuery{}
	if status != "" {
		switch status {
		case "pending", "accepted", "rejected":
			value := generated.ListPersonRelationshipReviewsQueryStatus(status)
			query.Status = &value
		default:
			return nil, c.UsageError(cmd, errors.New("status must be pending, accepted, or rejected"))
		}
	}
	client, err := c.Open(cmd.Context())
	if err != nil {
		return nil, err
	}
	defer func() { _ = client.Close() }()
	resp, err := daemonclient.APIResponse(client,
		func(api *apiclient.Client) (*generated.ListPersonRelationshipReviewsResp, error) {
			return api.ListPersonRelationshipReviewsWithResponse(cmd.Context(),
				&generated.ListPersonRelationshipReviewsRequestOptions{Query: query})
		})
	if err != nil {
		return nil, err
	}
	if resp.JSON200 == nil {
		return nil, errors.New("person relationship reviews response was empty")
	}
	return resp.JSON200.Reviews, nil
}

func writeCLIRelationshipReviews(w io.Writer, reviews []generated.RelationshipReview) error {
	table := textutil.NewTableWriter(w)
	_, _ = fmt.Fprintln(table, "ID\tPERSON\tRELATED VALUE\tTYPE\tKIND\tMATCHED\tSTATUS")
	for _, review := range reviews {
		matched := "-"
		if review.MatchedPersonID != nil {
			matched = strconv.FormatInt(*review.MatchedPersonID, 10)
		}
		_, _ = fmt.Fprintf(table, "%d\t%d\t%s\t%s\t%s\t%s\t%s\n", review.ID, review.PersonID,
			review.RawRelatedValue, dashIfEmpty(review.RawRelatedType), review.ValueKind, matched, review.Status)
	}
	return table.Flush()
}

func getCLIRelationshipType(
	cmd *cobra.Command, client *daemonclient.Client, id int64,
) (*generated.GetRelationshipTypeResp, error) {
	return daemonclient.APIResponse(client,
		func(api *apiclient.Client) (*generated.GetRelationshipTypeResp, error) {
			return api.GetRelationshipTypeWithResponse(cmd.Context(),
				&generated.GetRelationshipTypeRequestOptions{PathParams: &generated.GetRelationshipTypePath{ID: id}})
		})
}

func getCLIPersonRelationship(
	cmd *cobra.Command, client *daemonclient.Client, id int64,
) (*generated.GetPersonRelationshipResp, error) {
	return daemonclient.APIResponse(client,
		func(api *apiclient.Client) (*generated.GetPersonRelationshipResp, error) {
			return api.GetPersonRelationshipWithResponse(cmd.Context(),
				&generated.GetPersonRelationshipRequestOptions{PathParams: &generated.GetPersonRelationshipPath{ID: id}})
		})
}

func writeCLIRelationshipType(w io.Writer, relationshipType *generated.RelationshipType) error {
	_, _ = fmt.Fprintf(w,
		"Relationship type: %d\nSlug: %s\nForward: %s\nReverse: %s\nSymmetric: %t\nRevision: %d\n",
		relationshipType.ID, relationshipType.Slug, relationshipType.ForwardLabel,
		relationshipType.ReverseLabel, relationshipType.IsSymmetric, relationshipType.Revision)
	return nil
}

func writeCLIPersonRelationship(w io.Writer, edge *generated.PersonRelationship) error {
	_, _ = fmt.Fprintf(w,
		"Relationship: %d\nPerson %d is the %s of person %d\nFrom: %s\nUntil: %s\nStatus: %s\nRevision: %d\n",
		edge.ID, edge.SourcePersonID, edge.ForwardLabel, edge.TargetPersonID,
		formatCLIPartialDate(edge.StartDate), formatCLIPartialDate(edge.EndDate), edge.Status, edge.Revision)
	return nil
}

func optionalCLIFlag(value string) *string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return nil
	}
	return &trimmed
}

func formatCLIPartialDate(value *generated.PartialDate) string {
	if value == nil || value.Year == nil {
		return "-"
	}
	if value.Month == nil {
		return fmt.Sprintf("%04d", *value.Year)
	}
	if value.Day == nil {
		return fmt.Sprintf("%04d-%02d", *value.Year, *value.Month)
	}
	return fmt.Sprintf("%04d-%02d-%02d", *value.Year, *value.Month, *value.Day)
}

func formatCLIRelationshipCounterpart(id int64, displayName *string, vcardUID string) string {
	if displayName != nil && strings.TrimSpace(*displayName) != "" {
		if safe := textutil.SanitizeTerminal(*displayName); strings.TrimSpace(safe) != "" {
			return fmt.Sprintf("%d (%s)", id, safe)
		}
	}
	if strings.TrimSpace(vcardUID) != "" {
		if safe := textutil.SanitizeTerminal(vcardUID); strings.TrimSpace(safe) != "" {
			return fmt.Sprintf("%d (%s)", id, safe)
		}
	}
	return strconv.FormatInt(id, 10)
}

func dashIfEmpty(value string) string {
	if strings.TrimSpace(value) == "" {
		return "-"
	}
	return value
}
