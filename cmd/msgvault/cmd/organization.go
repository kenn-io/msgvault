package cmd

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/clioutput"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/profilecmd"
	apiclient "go.kenn.io/msgvault/pkg/client"
	"go.kenn.io/msgvault/pkg/client/generated"
)

var (
	organizationLimit, organizationOffset                                                              int64
	organizationQuery, organizationName, organizationKind, organizationDomain, organizationDescription string
	organizationShowHistory, organizationIncludeRetired, organizationIncludeSuperseded                 bool
	organizationTextValue, organizationSource, organizationDefinitionSlugValue                         string
	organizationExpectedValueID, organizationAttributeOrdinal                                          int64
	organizationDryRun                                                                                 bool
)

var organizationCmd = &cobra.Command{Use: "organization", Aliases: []string{"org"}, Short: "Manage curated organizations and their employment records"}

var organizationListCmd = &cobra.Command{Use: cmdUseList, Short: "List curated organizations", Args: cobra.NoArgs}

func runOrganizationList(cmd *cobra.Command, _ []string) (*generated.OrganizationsResponse, error) {
	client, _, err := OpenHTTPStore(cmd.Context())
	if err != nil {
		return nil, err
	}
	defer func() { _ = client.Close() }()
	query := &generated.ListOrganizationsQuery{}
	if cmd.Flags().Changed("limit") {
		query.Limit = &organizationLimit
	}
	if cmd.Flags().Changed("offset") {
		query.Offset = &organizationOffset
	}
	if cmd.Flags().Changed("query") {
		query.Q = &organizationQuery
	}
	if cmd.Flags().Changed("include-retired") {
		query.IncludeRetired = &organizationIncludeRetired
	}
	resp, err := daemonclient.APIResponse(client, func(api *apiclient.Client) (*generated.ListOrganizationsResp, error) {
		return api.ListOrganizationsWithResponse(cmd.Context(), &generated.ListOrganizationsRequestOptions{Query: query})
	})
	if err != nil {
		return nil, err
	}
	return clioutput.NonEmpty(resp.JSON200, "organization list response was empty")
}

func writeOrganizationList(w io.Writer, list *generated.OrganizationsResponse) error {
	table := newTableWriter(w)
	_, _ = fmt.Fprintln(table, "ID\tNAME\tKIND\tDOMAIN\tSTATUS\tREVISION")
	for _, org := range list.Organizations {
		status := "active"
		if org.RetiredAt != nil {
			status = "retired"
		}
		_, _ = fmt.Fprintf(table, "%d\t%s\t%s\t%s\t%s\t%d\n", org.ID, org.Name, org.Kind, clioutput.StringOrDash(org.PrimaryDomain), status, org.Revision)
	}
	return table.Flush()
}

var organizationCreateCmd = &cobra.Command{Use: "create <name>", Short: "Create a curated organization", Args: cobra.ExactArgs(1)}

func runOrganizationCreate(cmd *cobra.Command, args []string) (*generated.Organization, error) {
	name := strings.TrimSpace(args[0])
	if name == "" {
		return nil, usageErr(cmd, errors.New("name must not be empty"))
	}
	client, _, err := OpenHTTPStore(cmd.Context())
	if err != nil {
		return nil, err
	}
	defer func() { _ = client.Close() }()
	body := generated.CreateOrganizationBody{Name: name}
	if cmd.Flags().Changed("kind") {
		kind := generated.OrganizationCreateBodyKind(organizationKind)
		body.Kind = &kind
	}
	if cmd.Flags().Changed("domain") {
		body.PrimaryDomain = &organizationDomain
	}
	if cmd.Flags().Changed("description") {
		body.Description = &organizationDescription
	}
	resp, err := daemonclient.APIResponseWithStatuses(client, []int{http.StatusCreated}, func(api *apiclient.Client) (*generated.CreateOrganizationResp, error) {
		return api.CreateOrganizationWithResponse(cmd.Context(), &generated.CreateOrganizationRequestOptions{Body: &body})
	})
	if err != nil {
		return nil, err
	}
	return clioutput.NonEmpty(resp.JSON201, "organization response was empty")
}

var organizationShowCmd = &cobra.Command{Use: "show <id>", Short: "Show an organization", Args: cobra.ExactArgs(1)}

func runOrganizationShow(cmd *cobra.Command, args []string) (*generated.OrganizationProfile, error) {
	id, err := profileRuntime.PositiveID(cmd, args[0], "organization")
	if err != nil {
		return nil, err
	}
	client, _, err := OpenHTTPStore(cmd.Context())
	if err != nil {
		return nil, err
	}
	defer func() { _ = client.Close() }()
	if organizationShowHistory {
		resp, getErr := daemonclient.APIResponse(client, func(api *apiclient.Client) (*generated.GetOrganizationHistoryResp, error) {
			return api.GetOrganizationHistoryWithResponse(cmd.Context(), &generated.GetOrganizationHistoryRequestOptions{PathParams: &generated.GetOrganizationHistoryPath{ID: id}})
		})
		if getErr != nil {
			return nil, getErr
		}
		return clioutput.NonEmpty(resp.JSON200, "organization history response was empty")
	}
	resp, err := getCLIOrganization(cmd, client, id)
	if err != nil {
		return nil, err
	}
	return clioutput.NonEmpty(resp.JSON200, "organization response was empty")
}

var organizationSetCmd = &cobra.Command{Use: "set <id>", Short: "Replace an organization's mutable fields", Args: cobra.ExactArgs(1)}

func runOrganizationSet(cmd *cobra.Command, args []string) (*generated.Organization, error) {
	if !cmd.Flags().Changed("name") {
		return nil, usageErr(cmd, errors.New("--name is required"))
	}
	id, err := profileRuntime.PositiveID(cmd, args[0], "organization")
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(organizationName) == "" {
		return nil, usageErr(cmd, errors.New("name must not be empty"))
	}
	client, _, err := OpenHTTPStore(cmd.Context())
	if err != nil {
		return nil, err
	}
	defer func() { _ = client.Close() }()
	current, err := getCLIOrganization(cmd, client, id)
	if err != nil {
		return nil, err
	}
	if current.JSON200 == nil {
		return nil, errors.New("organization response was empty")
	}
	body := generated.PatchOrganizationBody{Name: organizationName}
	if cmd.Flags().Changed("kind") {
		kind := generated.OrganizationBodyKind(organizationKind)
		body.Kind = &kind
	} else {
		kind := generated.OrganizationBodyKind(current.JSON200.Organization.Kind)
		body.Kind = &kind
	}
	if cmd.Flags().Changed("domain") {
		body.PrimaryDomain = &organizationDomain
	} else {
		body.PrimaryDomain = current.JSON200.Organization.PrimaryDomain
	}
	if cmd.Flags().Changed("description") {
		body.Description = &organizationDescription
	} else {
		body.Description = current.JSON200.Organization.Description
	}
	retired := current.JSON200.Organization.RetiredAt != nil
	body.Retired = &retired
	resp, err := daemonclient.APIResponse(client, func(api *apiclient.Client) (*generated.PatchOrganizationResp, error) {
		return api.PatchOrganizationWithResponse(cmd.Context(), &generated.PatchOrganizationRequestOptions{PathParams: &generated.PatchOrganizationPath{ID: id}, Header: &generated.PatchOrganizationHeaders{IfMatch: organizationETag(id, current.JSON200.Organization.Revision)}, Body: &body})
	})
	if err != nil {
		return nil, err
	}
	return clioutput.NonEmpty(resp.JSON200, "organization response was empty")
}

func runOrganizationRetired(retired bool) func(*cobra.Command, []string) (*generated.Organization, error) {
	return func(cmd *cobra.Command, args []string) (*generated.Organization, error) {
		id, err := profileRuntime.PositiveID(cmd, args[0], "organization")
		if err != nil {
			return nil, err
		}
		client, _, err := OpenHTTPStore(cmd.Context())
		if err != nil {
			return nil, err
		}
		defer func() { _ = client.Close() }()
		current, err := getCLIOrganization(cmd, client, id)
		if err != nil {
			return nil, err
		}
		if current.JSON200 == nil {
			return nil, errors.New("organization response was empty")
		}
		kind := generated.OrganizationBodyKind(current.JSON200.Organization.Kind)
		body := generated.PatchOrganizationBody{
			Name: current.JSON200.Organization.Name, Kind: &kind,
			PrimaryDomain: current.JSON200.Organization.PrimaryDomain,
			Description:   current.JSON200.Organization.Description,
			Retired:       &retired,
		}
		resp, err := daemonclient.APIResponse(client, func(api *apiclient.Client) (*generated.PatchOrganizationResp, error) {
			return api.PatchOrganizationWithResponse(cmd.Context(), &generated.PatchOrganizationRequestOptions{PathParams: &generated.PatchOrganizationPath{ID: id}, Header: &generated.PatchOrganizationHeaders{IfMatch: organizationETag(id, current.JSON200.Organization.Revision)}, Body: &body})
		})
		if err != nil {
			return nil, err
		}
		return clioutput.NonEmpty(resp.JSON200, "organization response was empty")
	}
}

var organizationRetireCmd = &cobra.Command{Use: "retire <id>", Short: "Retire an organization", Args: cobra.ExactArgs(1)}
var organizationUnretireCmd = &cobra.Command{Use: "unretire <id>", Short: "Unretire an organization", Args: cobra.ExactArgs(1)}

var organizationDeleteCmd = &cobra.Command{Use: "delete <id>", Short: "Permanently delete an organization", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
	id, err := profileRuntime.PositiveID(cmd, args[0], "organization")
	if err != nil {
		return err
	}
	client, _, err := OpenHTTPStore(cmd.Context())
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()
	current, err := getCLIOrganization(cmd, client, id)
	if err != nil {
		return err
	}
	if current.JSON200 == nil {
		return errors.New("organization response was empty")
	}
	_, err = daemonclient.APIResponseWithStatuses(client, []int{http.StatusNoContent}, func(api *apiclient.Client) (*generated.DeleteOrganizationResp, error) {
		return api.DeleteOrganizationWithResponse(cmd.Context(), &generated.DeleteOrganizationRequestOptions{PathParams: &generated.DeleteOrganizationPath{ID: id}, Header: &generated.DeleteOrganizationHeaders{IfMatch: organizationETag(id, current.JSON200.Organization.Revision)}})
	})
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Deleted organization %d\n", id)
	return nil
}}

var organizationMergeCmd = &cobra.Command{Use: "merge <survivor-id> <losing-id>", Short: "Merge a losing organization into a survivor", Args: cobra.ExactArgs(2)}

func runOrganizationMerge(cmd *cobra.Command, args []string) (*generated.Organization, error) {
	survivor, err := profileRuntime.PositiveID(cmd, args[0], "organization")
	if err != nil {
		return nil, err
	}
	losing, err := profileRuntime.PositiveID(cmd, args[1], "organization")
	if err != nil {
		return nil, err
	}
	if survivor == losing {
		return nil, usageErr(cmd, errors.New("survivor and losing organization must differ"))
	}
	client, _, err := OpenHTTPStore(cmd.Context())
	if err != nil {
		return nil, err
	}
	defer func() { _ = client.Close() }()
	current, err := getCLIOrganization(cmd, client, survivor)
	if err != nil {
		return nil, err
	}
	loser, err := getCLIOrganization(cmd, client, losing)
	if err != nil {
		return nil, err
	}
	if current.JSON200 == nil || loser.JSON200 == nil {
		return nil, errors.New("organization response was empty")
	}
	body := generated.MergeOrganizationBody{LosingOrganizationID: losing, LosingRevision: loser.JSON200.Organization.Revision}
	resp, err := daemonclient.APIResponse(client, func(api *apiclient.Client) (*generated.MergeOrganizationResp, error) {
		return api.MergeOrganizationWithResponse(cmd.Context(), &generated.MergeOrganizationRequestOptions{PathParams: &generated.MergeOrganizationPath{ID: survivor}, Header: &generated.MergeOrganizationHeaders{IfMatch: organizationETag(survivor, current.JSON200.Organization.Revision)}, Body: &body})
	})
	if err != nil {
		return nil, err
	}
	return clioutput.NonEmpty(resp.JSON200, "organization response was empty")
}

var organizationAttributeCmd = &cobra.Command{Use: "attribute", Short: "Inspect and set organization attributes"}
var organizationAttributeListCmd = &cobra.Command{Use: "list <id>", Short: "List organization attribute values", Args: cobra.ExactArgs(1)}

func runOrganizationAttributeList(cmd *cobra.Command, args []string) (*generated.OrganizationAttributesResponse, error) {
	id, err := profileRuntime.PositiveID(cmd, args[0], "organization")
	if err != nil {
		return nil, err
	}
	client, _, err := OpenHTTPStore(cmd.Context())
	if err != nil {
		return nil, err
	}
	defer func() { _ = client.Close() }()
	query := &generated.ListOrganizationAttributesQuery{}
	if cmd.Flags().Changed("include-superseded") {
		query.IncludeSuperseded = &organizationIncludeSuperseded
	}
	if cmd.Flags().Changed("definition") {
		query.DefinitionSlug = &organizationDefinitionSlugValue
	}
	resp, err := daemonclient.APIResponse(client, func(api *apiclient.Client) (*generated.ListOrganizationAttributesResp, error) {
		return api.ListOrganizationAttributesWithResponse(cmd.Context(), &generated.ListOrganizationAttributesRequestOptions{PathParams: &generated.ListOrganizationAttributesPath{ID: id}, Query: query})
	})
	if err != nil {
		return nil, err
	}
	return clioutput.NonEmpty(resp.JSON200, "organization attributes response was empty")
}

func writeOrganizationAttributes(w io.Writer, attributes *generated.OrganizationAttributesResponse) error {
	table := newTableWriter(w)
	_, _ = fmt.Fprintln(table, "SLUG\tORDINAL\tVALUE\tSOURCE\tACTIVE FROM\tACTIVE UNTIL")
	for _, value := range attributes.Values {
		_, _ = fmt.Fprintf(table, "%s\t%d\t%s\t%s\t%s\t%s\n", value.DefinitionSlug, value.Ordinal, profilecmd.FormatAttributeValue(value.Value), value.Source, value.ActiveFrom.Format("2006-01-02T15:04:05Z07:00"), profilecmd.FormatOptionalTime(value.ActiveUntil))
	}
	return table.Flush()
}

var organizationAttributeSetCmd = &cobra.Command{Use: "set <id>", Short: "Set a text organization attribute", Args: cobra.ExactArgs(1)}

func runOrganizationAttributeSet(cmd *cobra.Command, args []string) (*generated.OrganizationAttributeWrite, error) {
	id, err := profileRuntime.PositiveID(cmd, args[0], "organization")
	if err != nil {
		return nil, err
	}
	if !cmd.Flags().Changed("definition") {
		return nil, usageErr(cmd, errors.New("--definition is required"))
	}
	if !cmd.Flags().Changed("text") {
		return nil, usageErr(cmd, errors.New("--text is required"))
	}
	source := strings.TrimSpace(organizationSource)
	if source == "" {
		source = "user"
	}
	typedSource := generated.SetOrganizationAttributeBodySource(source)
	value := generated.AttributeValue{Type: "text", Text: &organizationTextValue}
	body := generated.SetOrganizationAttributeBody{DefinitionSlug: organizationDefinitionSlugValue, Source: typedSource, Value: value}
	if cmd.Flags().Changed("ordinal") {
		if organizationAttributeOrdinal < 0 {
			return nil, usageErr(cmd, errors.New("--ordinal must be a non-negative integer"))
		}
		body.Ordinal = &organizationAttributeOrdinal
	}
	if cmd.Flags().Changed("expected-value-id") {
		if organizationExpectedValueID <= 0 {
			return nil, usageErr(cmd, errors.New("--expected-value-id must be a positive integer"))
		}
		body.ExpectedValueID = &organizationExpectedValueID
	}
	if organizationDryRun {
		body.DryRun = &organizationDryRun
	}
	client, _, err := OpenHTTPStore(cmd.Context())
	if err != nil {
		return nil, err
	}
	defer func() { _ = client.Close() }()
	resp, err := daemonclient.APIResponseWithStatuses(client, []int{http.StatusOK, http.StatusCreated}, func(api *apiclient.Client) (*generated.SetOrganizationAttributeResp, error) {
		return api.SetOrganizationAttributeWithResponse(cmd.Context(), &generated.SetOrganizationAttributeRequestOptions{PathParams: &generated.SetOrganizationAttributePath{ID: id}, Body: &body})
	})
	if err != nil {
		return nil, err
	}
	write := resp.JSON200
	if write == nil {
		write = resp.JSON201
	}
	return clioutput.NonEmpty(write, "organization attribute response was empty")
}

var organizationAttributeClearCmd = &cobra.Command{Use: "clear <id> <slug>", Short: "Supersede an organization attribute value", Args: cobra.ExactArgs(2)}

func runOrganizationAttributeClear(cmd *cobra.Command, args []string) (*generated.OrganizationAttributeWrite, error) {
	id, err := profileRuntime.PositiveID(cmd, args[0], "organization")
	if err != nil {
		return nil, err
	}
	slug := strings.TrimSpace(args[1])
	if slug == "" {
		return nil, usageErr(cmd, errors.New("attribute slug must not be empty"))
	}
	if cmd.Flags().Changed("expected-value-id") && organizationExpectedValueID <= 0 {
		return nil, usageErr(cmd, errors.New("--expected-value-id must be a positive integer"))
	}
	client, _, err := OpenHTTPStore(cmd.Context())
	if err != nil {
		return nil, err
	}
	defer func() { _ = client.Close() }()
	query := &generated.ClearOrganizationAttributeQuery{}
	if cmd.Flags().Changed("ordinal") {
		if organizationAttributeOrdinal < 0 {
			return nil, usageErr(cmd, errors.New("--ordinal must be a non-negative integer"))
		}
		query.Ordinal = &organizationAttributeOrdinal
	}
	if cmd.Flags().Changed("expected-value-id") {
		query.ExpectedValueID = &organizationExpectedValueID
	}
	if organizationDryRun {
		dryRun := true
		query.DryRun = &dryRun
	}
	resp, err := daemonclient.APIResponse(client, func(api *apiclient.Client) (*generated.ClearOrganizationAttributeResp, error) {
		return api.ClearOrganizationAttributeWithResponse(cmd.Context(), &generated.ClearOrganizationAttributeRequestOptions{
			PathParams: &generated.ClearOrganizationAttributePath{ID: id, Slug: slug}, Query: query,
		})
	})
	if err != nil {
		return nil, err
	}
	return clioutput.NonEmpty(resp.JSON200, "organization attribute response was empty")
}

func getCLIOrganization(cmd *cobra.Command, client *daemonclient.Client, id int64) (*generated.GetOrganizationResp, error) {
	return daemonclient.APIResponse(client, func(api *apiclient.Client) (*generated.GetOrganizationResp, error) {
		return api.GetOrganizationWithResponse(cmd.Context(), &generated.GetOrganizationRequestOptions{PathParams: &generated.GetOrganizationPath{ID: id}})
	})
}
func organizationETag(id, revision int64) string {
	return fmt.Sprintf(`"organization-%d-r%d"`, id, revision)
}
func writeCLIOrganization(w io.Writer, org *generated.Organization) error {
	status := "active"
	if org.RetiredAt != nil {
		status = "retired"
	}
	_, _ = fmt.Fprintf(w, "Organization: %d\nName: %s\nKind: %s\nPrimary domain: %s\nDescription: %s\nStatus: %s\nRevision: %d\n", org.ID, org.Name, org.Kind, clioutput.StringOrDash(org.PrimaryDomain), clioutput.StringOrDash(org.Description), status, org.Revision)
	return nil
}

// writeCLIOrganizationProfile adds the superseded rows for show --history.
func writeCLIOrganizationProfile(w io.Writer, profile *generated.OrganizationProfile) error {
	if err := writeCLIOrganization(w, &profile.Organization); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(w, "Names: %d\nIdentifiers: %d\nAddresses: %d\nContact points: %d\nMedia: %d\nCategories: %d\n", len(profile.Names), len(profile.Identifiers), len(profile.Addresses), len(profile.ContactPoints), len(profile.Media), len(profile.Categories))
	if !organizationShowHistory {
		return nil
	}
	for _, name := range profile.Names {
		if name.Envelope.ActiveUntil != nil {
			_, _ = fmt.Fprintf(w, "Name: %s (active until %s)\n", name.Name, profilecmd.FormatOptionalTime(name.Envelope.ActiveUntil))
		}
	}
	for _, identifier := range profile.Identifiers {
		if identifier.Envelope.ActiveUntil != nil {
			_, _ = fmt.Fprintf(w, "Identifier: %s (active until %s)\n", identifier.IdentifierValue, profilecmd.FormatOptionalTime(identifier.Envelope.ActiveUntil))
		}
	}
	for _, address := range profile.Addresses {
		if address.Envelope.ActiveUntil != nil {
			_, _ = fmt.Fprintf(w, "Address: %s (active until %s)\n", address.OriginalValue, profilecmd.FormatOptionalTime(address.Envelope.ActiveUntil))
		}
	}
	for _, point := range profile.ContactPoints {
		if point.Envelope.ActiveUntil != nil {
			_, _ = fmt.Fprintf(w, "Contact point: %s (active until %s)\n", point.OriginalValue, profilecmd.FormatOptionalTime(point.Envelope.ActiveUntil))
		}
	}
	for _, medium := range profile.Media {
		if medium.Envelope.ActiveUntil != nil {
			_, _ = fmt.Fprintf(w, "Media: %s (active until %s)\n", medium.OriginalValue, profilecmd.FormatOptionalTime(medium.Envelope.ActiveUntil))
		}
	}
	for _, category := range profile.Categories {
		if category.Envelope.ActiveUntil != nil {
			_, _ = fmt.Fprintf(w, "Category: %s (active until %s)\n", category.Category, profilecmd.FormatOptionalTime(category.Envelope.ActiveUntil))
		}
	}
	return nil
}
func writeCLIOrganizationAttribute(w io.Writer, write *generated.OrganizationAttributeWrite) error {
	prefix := ""
	if write.DryRun {
		prefix = "Dry run: "
	}
	if write.Superseded != nil {
		_, _ = fmt.Fprintf(w, "%sSuperseded %s ordinal %d: %s (active until %s)\n",
			prefix, write.Superseded.DefinitionSlug, write.Superseded.Ordinal,
			profilecmd.FormatAttributeValue(write.Superseded.Value), profilecmd.FormatOptionalTime(write.Superseded.ActiveUntil))
	}
	if write.Value != nil {
		_, _ = fmt.Fprintf(w, "%sSet %s: %s\n",
			prefix, write.Value.DefinitionSlug, profilecmd.FormatAttributeValue(write.Value.Value))
	}
	return nil
}

func init() {
	rootCmd.AddCommand(organizationCmd)
	organizationCmd.AddCommand(organizationListCmd, organizationCreateCmd, organizationShowCmd, organizationSetCmd, organizationRetireCmd, organizationUnretireCmd, organizationDeleteCmd, organizationMergeCmd, organizationAttributeCmd)
	organizationAttributeCmd.AddCommand(organizationAttributeListCmd, organizationAttributeSetCmd, organizationAttributeClearCmd)
	clioutput.BindResult(organizationListCmd, runOrganizationList, clioutput.WriteCompactJSON, writeOrganizationList)
	clioutput.BindResult(organizationCreateCmd, runOrganizationCreate, clioutput.WriteCompactJSON, writeCLIOrganization)
	clioutput.BindResult(organizationShowCmd, runOrganizationShow, clioutput.WriteCompactJSON, writeCLIOrganizationProfile)
	clioutput.BindResult(organizationSetCmd, runOrganizationSet, clioutput.WriteCompactJSON, writeCLIOrganization)
	clioutput.BindResult(organizationRetireCmd, runOrganizationRetired(true), clioutput.WriteCompactJSON, writeCLIOrganization)
	clioutput.BindResult(organizationUnretireCmd, runOrganizationRetired(false), clioutput.WriteCompactJSON, writeCLIOrganization)
	clioutput.BindResult(organizationMergeCmd, runOrganizationMerge, clioutput.WriteCompactJSON, writeCLIOrganization)
	clioutput.BindResult(organizationAttributeListCmd, runOrganizationAttributeList, clioutput.WriteCompactJSON, writeOrganizationAttributes)
	clioutput.BindResult(organizationAttributeSetCmd, runOrganizationAttributeSet, clioutput.WriteCompactJSON, writeCLIOrganizationAttribute)
	clioutput.BindResult(organizationAttributeClearCmd, runOrganizationAttributeClear, clioutput.WriteCompactJSON, writeCLIOrganizationAttribute)
	organizationListCmd.Flags().Int64Var(&organizationLimit, "limit", 0, "Maximum results")
	organizationListCmd.Flags().Int64Var(&organizationOffset, "offset", 0, "Results to skip")
	organizationListCmd.Flags().StringVar(&organizationQuery, "query", "", "Canonical name or current alias prefix")
	organizationListCmd.Flags().BoolVar(&organizationIncludeRetired, "include-retired", false, "Include retired organizations")
	for _, command := range []*cobra.Command{organizationCreateCmd, organizationSetCmd} {
		command.Flags().StringVar(&organizationKind, "kind", "", "Organization kind")
		command.Flags().StringVar(&organizationDomain, "domain", "", "Primary domain")
		command.Flags().StringVar(&organizationDescription, "description", "", "Description")
	}
	organizationSetCmd.Flags().StringVar(&organizationName, "name", "", "Organization name")
	organizationShowCmd.Flags().BoolVar(&organizationShowHistory, "history", false, "Include superseded profile rows")
	organizationAttributeListCmd.Flags().BoolVar(&organizationIncludeSuperseded, "include-superseded", false, "Include superseded values")
	organizationAttributeListCmd.Flags().StringVar(&organizationDefinitionSlugValue, "definition", "", "Restrict to definition slug")
	organizationAttributeSetCmd.Flags().StringVar(&organizationDefinitionSlugValue, "definition", "", "Definition slug")
	organizationAttributeSetCmd.Flags().StringVar(&organizationTextValue, "text", "", "Text value")
	organizationAttributeSetCmd.Flags().StringVar(&organizationSource, "source", "", "Value source")
	organizationAttributeSetCmd.Flags().Int64Var(
		&organizationExpectedValueID, "expected-value-id", 0,
		"Expected current value ID for compare-and-swap")
	organizationAttributeSetCmd.Flags().BoolVar(&organizationDryRun, "dry-run", false, "Validate without writing")
	organizationAttributeSetCmd.Flags().Int64Var(
		&organizationAttributeOrdinal, "ordinal", 0,
		"Ordinal for a multi-valued definition")
	organizationAttributeClearCmd.Flags().Int64Var(&organizationAttributeOrdinal, "ordinal", 0, "Ordinal for a multi-valued definition")
	organizationAttributeClearCmd.Flags().Int64Var(
		&organizationExpectedValueID, "expected-value-id", 0,
		"Expected current value ID for compare-and-swap")
	organizationAttributeClearCmd.Flags().BoolVar(&organizationDryRun, "dry-run", false, "Validate without writing")
}
