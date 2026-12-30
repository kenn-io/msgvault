package profilecmd

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/clioutput"
	"go.kenn.io/msgvault/internal/contactcadence"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/textutil"
	apiclient "go.kenn.io/msgvault/pkg/client"
	"go.kenn.io/msgvault/pkg/client/generated"
)

type personAttributesCommands struct {
	Runtime

	personAttributesHistory   bool
	personAttributesSlug      string
	personAttributeList       string
	personAttributeValue      string
	personAttributeValueJSON  string
	personAttributeOrdinal    int64
	personAttributeSource     string
	personAttributeSourceRef  string
	personAttributeConfidence float64
	personAttributeActor      string
	personAttributeExpectedID int64
	personAttributeDryRun     bool
}

func (r Runtime) Attributes() *cobra.Command {
	c := &personAttributesCommands{Runtime: r}
	personAttributesCmd := &cobra.Command{
		Use:   "attributes",
		Short: "Inspect and set a person's typed attribute values",
		Long: "Inspect and set a person's typed attribute values. Setting a value\n" +
			"supersedes the previous one rather than overwriting it, so history stays\n" +
			"readable. Read-only derived definitions are listed with no value until\n" +
			"their producing subsystem supplies one.",
	}
	personAttributesListCmd := &cobra.Command{
		Use:   "list <person-id>",
		Short: "List a person's attribute definitions and values",
		Args:  cobra.ExactArgs(1),
	}
	personAttributesSetCmd := &cobra.Command{
		Use:   "set <person-id> <slug>",
		Short: "Set a person's attribute value",
		Args:  cobra.ExactArgs(2),
	}
	personAttributesClearCmd := &cobra.Command{
		Use:   "clear <person-id> <slug>",
		Short: "Supersede a person's current attribute value",
		Long: "Supersede a person's current attribute value. The historical row is\n" +
			"retained; this is not a delete.",
		Args: cobra.ExactArgs(2),
	}

	personAttributesCmd.AddCommand(personAttributesListCmd,
		personAttributesSetCmd, personAttributesClearCmd)
	clioutput.BindResult(personAttributesListCmd, c.runList, clioutput.WriteCompactJSON, c.writeCLIPersonAttributes)
	clioutput.BindResult(personAttributesSetCmd, c.runSet, clioutput.WriteCompactJSON, writeCLIPersonAttributeWrite)
	clioutput.BindResult(personAttributesClearCmd, c.runClear, clioutput.WriteCompactJSON, writeCLIPersonAttributeWrite)
	personAttributesListCmd.Flags().BoolVar(&c.personAttributesHistory,
		"history", false, "Include superseded values")
	personAttributesListCmd.Flags().StringVar(&c.personAttributesSlug,
		"slug", "", "Restrict the listing to one definition slug")
	personAttributesSetCmd.Flags().StringVar(&c.personAttributeList, "list", "", "Sivers-style contact_frequency preset: A, B, C, or D")
	personAttributesSetCmd.Flags().StringVar(&c.personAttributeValue,
		"value", "", "Scalar value coerced to the definition's storage type")
	personAttributesSetCmd.Flags().StringVar(&c.personAttributeValueJSON,
		"value-json", "", "Typed value envelope as JSON, @path, or - for standard input")
	personAttributesSetCmd.Flags().StringVar(&c.personAttributeSource,
		"source", "", "Provenance: user, carddav_import, vcard_import, "+
			"archive_observation, extraction, enrichment, or system")
	personAttributesSetCmd.Flags().StringVar(&c.personAttributeSourceRef,
		"source-ref", "", "Reference to the resource or message that produced the value")
	personAttributesSetCmd.Flags().Float64Var(&c.personAttributeConfidence,
		"confidence", 0, "Confidence between 0 and 1; only for derived or suggested values")
	personAttributesSetCmd.Flags().StringVar(&c.personAttributeActor,
		"actor", "", "Actor recorded with the value")
	for _, command := range []*cobra.Command{personAttributesSetCmd, personAttributesClearCmd} {
		command.Flags().Int64Var(&c.personAttributeExpectedID,
			"expected-value-id", 0,
			"Compare-and-swap: the current value ID expected to be superseded")
		command.Flags().Int64Var(&c.personAttributeOrdinal, "ordinal", 0,
			"Ordinal for a multi-valued definition")
		command.Flags().BoolVar(&c.personAttributeDryRun, "dry-run", false,
			"Validate and preview without writing")
	}
	personAttributesSetCmd.MarkFlagsMutuallyExclusive("value", "value-json", "list")
	return personAttributesCmd
}

func (c *personAttributesCommands) runList(cmd *cobra.Command, args []string) (*generated.PersonAttributesResponse, error) {
	personID, err := c.PositiveID(cmd, args[0], personValue)
	if err != nil {
		return nil, err
	}
	client, err := c.Open(cmd.Context())
	if err != nil {
		return nil, err
	}
	defer func() { _ = client.Close() }()
	resp, err := listCLIPersonAttributes(cmd, client, personID,
		c.personAttributesHistory, c.personAttributesSlug)
	if err != nil {
		return nil, err
	}
	return clioutput.NonEmpty(resp.JSON200, "person attributes response was empty")
}

func (c *personAttributesCommands) writeCLIPersonAttributes(w io.Writer, response *generated.PersonAttributesResponse) error {
	table := textutil.NewTableWriter(w)
	_, _ = fmt.Fprintln(table, "SLUG\tORDINAL\tVALUE\tSOURCE\tACTIVE FROM\tACTIVE UNTIL\tMODE")
	for _, group := range response.Attributes {
		mode := attributeDefinitionMode(group.Definition)
		if len(group.Current) == 0 && len(group.History) == 0 {
			_, _ = fmt.Fprintf(table, "%s\t-\t-\t-\t-\t-\t%s\n", group.Definition.Slug, mode)
			continue
		}
		rows := group.Current
		if c.personAttributesHistory {
			rows = group.History
		}
		for _, value := range rows {
			_, _ = fmt.Fprintf(table, "%s\t%d\t%s\t%s\t%s\t%s\t%s\n",
				value.DefinitionSlug, value.Ordinal,
				strings.ReplaceAll(textutil.SanitizeTerminal(FormatAttributeValue(value.Value)), "\t", " "), value.Source,
				value.ActiveFrom.Format(time.RFC3339),
				FormatOptionalTime(value.ActiveUntil), mode)
		}
	}
	return table.Flush()
}

func (c *personAttributesCommands) runSet(cmd *cobra.Command, args []string) (*generated.PersonAttributeWrite, error) {
	personAttributeOrdinalSet := cmd.Flags().Changed("ordinal")
	personAttributeConfidenceSet := cmd.Flags().Changed("confidence")
	personID, err := c.PositiveID(cmd, args[0], personValue)
	if err != nil {
		return nil, err
	}
	slug := strings.TrimSpace(args[1])
	if slug == "" {
		return nil, c.UsageError(cmd, errors.New("attribute slug must not be empty"))
	}
	hasScalar := cmd.Flags().Changed("value")
	hasJSON := cmd.Flags().Changed("value-json")
	hasList := cmd.Flags().Changed("list")
	var listDays int64
	if hasList {
		var valid bool
		listDays, valid = contactcadence.DaysForList(c.personAttributeList)
		if !valid || hasScalar || hasJSON {
			return nil, c.UsageError(cmd, errors.New("--list requires A/B/C/D and no --value or --value-json"))
		}
	}
	expectedValueIDSet := cmd.Flags().Changed("expected-value-id")
	switch {
	case hasScalar && hasJSON:
		return nil, c.UsageError(cmd, errors.New("--value and --value-json are mutually exclusive"))
	case !hasScalar && !hasJSON && !hasList:
		return nil, c.UsageError(cmd, errors.New("--value or --value-json is required"))
	}
	if expectedValueIDSet && c.personAttributeExpectedID < 1 {
		return nil, c.UsageError(cmd, errors.New("--expected-value-id must be a positive integer"))
	}

	client, err := c.Open(cmd.Context())
	if err != nil {
		return nil, err
	}
	defer func() { _ = client.Close() }()

	body := generated.SetPersonAttributeBody{}
	if hasList {
		// The Directory reads the contact interval by its universal ID, so
		// --list follows that identity rather than the archive-local slug.
		definition, defErr := cliPersonAttributeDefinition(cmd, client, personID, slug)
		if defErr != nil {
			return nil, defErr
		}
		if definition.UniversalID != store.AttributeUniversalIDContactFrequency {
			return nil, c.UsageError(cmd, fmt.Errorf("--list sets the contact interval attribute; %q is a different attribute", slug))
		}
		body.Value = generated.AttributeValue{Type: "integer", Integer: &listDays}
	} else if hasJSON {
		document, readErr := c.readCLIDocument(cmd, c.personAttributeValueJSON)
		if readErr != nil {
			return nil, readErr
		}
		decoder := jsontext.NewDecoder(strings.NewReader(string(document)), json.RejectUnknownMembers(true))
		if err := json.UnmarshalDecode(decoder, &body.Value); err != nil {
			return nil, c.UsageError(cmd, fmt.Errorf("invalid --value-json document: %w", err))
		}
	} else {
		definition, defErr := cliPersonAttributeDefinition(cmd, client, personID, slug)
		if defErr != nil {
			return nil, defErr
		}
		if err := c.applyCLIScalarAttributeValue(
			cmd, &body.Value, definition.ValueType, c.personAttributeValue); err != nil {
			return nil, err
		}
	}
	source := strings.TrimSpace(c.personAttributeSource)
	if source == "" {
		source = "user"
	}
	typedSource := generated.SetPersonAttributeRequestSource(source)
	body.Source = &typedSource
	if sourceRef := strings.TrimSpace(c.personAttributeSourceRef); sourceRef != "" {
		body.SourceRef = &sourceRef
	}
	if personAttributeConfidenceSet {
		body.Confidence = &c.personAttributeConfidence
	}
	if actor := strings.TrimSpace(c.personAttributeActor); actor != "" {
		body.Actor = &actor
	}
	if personAttributeOrdinalSet {
		body.Ordinal = &c.personAttributeOrdinal
	}
	if expectedValueIDSet {
		body.ExpectedValueID = &c.personAttributeExpectedID
	}
	if err := body.Validate(); err != nil {
		return nil, c.UsageError(cmd, fmt.Errorf("invalid person attribute value: %w", err))
	}

	query := &generated.SetPersonAttributeQuery{}
	if c.personAttributeDryRun {
		dryRun := true
		query.DryRun = &dryRun
	}
	resp, err := daemonclient.APIResponse(client,
		func(api *apiclient.Client) (*generated.SetPersonAttributeResp, error) {
			return api.SetPersonAttributeWithResponse(cmd.Context(),
				&generated.SetPersonAttributeRequestOptions{
					PathParams: &generated.SetPersonAttributePath{ID: personID, Slug: slug},
					Query:      query,
					Body:       &body,
				})
		})
	if err != nil {
		return nil, err
	}
	return clioutput.NonEmpty(resp.JSON200, "person attribute response was empty")
}

func (c *personAttributesCommands) runClear(cmd *cobra.Command, args []string) (*generated.PersonAttributeWrite, error) {
	personAttributeOrdinalSet := cmd.Flags().Changed("ordinal")
	expectedValueIDSet := cmd.Flags().Changed("expected-value-id")
	personID, err := c.PositiveID(cmd, args[0], personValue)
	if err != nil {
		return nil, err
	}
	slug := strings.TrimSpace(args[1])
	if slug == "" {
		return nil, c.UsageError(cmd, errors.New("attribute slug must not be empty"))
	}
	if expectedValueIDSet && c.personAttributeExpectedID < 1 {
		return nil, c.UsageError(cmd, errors.New("--expected-value-id must be a positive integer"))
	}
	client, err := c.Open(cmd.Context())
	if err != nil {
		return nil, err
	}
	defer func() { _ = client.Close() }()

	query := &generated.ClearPersonAttributeQuery{}
	if personAttributeOrdinalSet {
		query.Ordinal = &c.personAttributeOrdinal
	}
	if expectedValueIDSet {
		query.ExpectedValueID = &c.personAttributeExpectedID
	}
	if c.personAttributeDryRun {
		dryRun := true
		query.DryRun = &dryRun
	}
	resp, err := daemonclient.APIResponse(client,
		func(api *apiclient.Client) (*generated.ClearPersonAttributeResp, error) {
			return api.ClearPersonAttributeWithResponse(cmd.Context(),
				&generated.ClearPersonAttributeRequestOptions{
					PathParams: &generated.ClearPersonAttributePath{ID: personID, Slug: slug},
					Query:      query,
				})
		})
	if err != nil {
		return nil, err
	}
	return clioutput.NonEmpty(resp.JSON200, "person attribute response was empty")
}

func listCLIPersonAttributes(
	cmd *cobra.Command, client *daemonclient.Client,
	personID int64, history bool, slug string,
) (*generated.ListPersonAttributesResp, error) {
	query := &generated.ListPersonAttributesQuery{}
	if history {
		includeHistory := true
		query.History = &includeHistory
	}
	if trimmed := strings.TrimSpace(slug); trimmed != "" {
		query.Slug = &trimmed
	}
	return daemonclient.APIResponse(client,
		func(api *apiclient.Client) (*generated.ListPersonAttributesResp, error) {
			return api.ListPersonAttributesWithResponse(cmd.Context(),
				&generated.ListPersonAttributesRequestOptions{
					PathParams: &generated.ListPersonAttributesPath{ID: personID},
					Query:      query,
				})
		})
}

func cliPersonAttributeDefinition(
	cmd *cobra.Command, client *daemonclient.Client, personID int64, slug string,
) (*generated.AttributeDefinition, error) {
	resp, err := listCLIPersonAttributes(cmd, client, personID, false, slug)
	if err != nil {
		return nil, err
	}
	if resp.JSON200 == nil {
		return nil, errors.New("person attributes response was empty")
	}
	for i := range resp.JSON200.Attributes {
		if resp.JSON200.Attributes[i].Definition.Slug == slug {
			return &resp.JSON200.Attributes[i].Definition, nil
		}
	}
	return nil, fmt.Errorf("no active attribute definition with slug %q", slug)
}

func (r Runtime) applyCLIScalarAttributeValue(
	cmd *cobra.Command, value *generated.AttributeValue, valueType, raw string,
) error {
	value.Type = valueType
	trimmed := strings.TrimSpace(raw)
	switch valueType {
	case "text":
		value.Text = &trimmed
	case "integer":
		parsed, err := strconv.ParseInt(trimmed, 10, 64)
		if err != nil {
			return r.UsageError(cmd, fmt.Errorf("--value %q must be an integer", trimmed))
		}
		value.Integer = &parsed
	case "real":
		parsed, err := strconv.ParseFloat(trimmed, 64)
		if err != nil {
			return r.UsageError(cmd, fmt.Errorf("--value %q must be a number", trimmed))
		}
		value.Real = &parsed
	case "boolean":
		parsed, err := strconv.ParseBool(trimmed)
		if err != nil {
			return r.UsageError(cmd, fmt.Errorf("--value %q must be a boolean", trimmed))
		}
		value.Boolean = &parsed
	case "date":
		if _, err := time.Parse("2006-01-02", trimmed); err != nil {
			return r.UsageError(cmd, fmt.Errorf("--value %q must be a YYYY-MM-DD date", trimmed))
		}
		value.Date = &trimmed
	case "timestamp":
		parsed, err := time.Parse(time.RFC3339, trimmed)
		if err != nil {
			return r.UsageError(cmd, fmt.Errorf(
				"--value %q must be an RFC3339 timestamp", trimmed))
		}
		utc := parsed.UTC()
		value.Timestamp = &utc
	default:
		return r.UsageError(cmd, fmt.Errorf(
			"value type %s needs a structured value; use --value-json", valueType))
	}
	return nil
}

func FormatAttributeValue(value generated.AttributeValue) string {
	switch {
	case value.Text != nil:
		return *value.Text
	case value.Integer != nil:
		return strconv.FormatInt(*value.Integer, 10)
	case value.Real != nil:
		return strconv.FormatFloat(*value.Real, 'g', -1, 64)
	case value.Boolean != nil:
		return strconv.FormatBool(*value.Boolean)
	case value.Date != nil:
		return *value.Date
	case value.Timestamp != nil:
		return value.Timestamp.Format(time.RFC3339)
	case value.RecordType != nil && value.RecordID != nil:
		return fmt.Sprintf("%s:%d", *value.RecordType, *value.RecordID)
	case len(value.JSON) > 0:
		return string(value.JSON)
	default:
		return "-"
	}
}

func FormatOptionalTime(value *time.Time) string {
	if value == nil {
		return "-"
	}
	return value.Format(time.RFC3339)
}

func writeCLIPersonAttributeWrite(w io.Writer, write *generated.PersonAttributeWrite) error {
	prefix := ""
	if write.DryRun {
		prefix = "Dry run: "
	}
	if write.Superseded != nil {
		_, _ = fmt.Fprintf(w,
			"%sSuperseded %s ordinal %d: %s (active until %s)\n",
			prefix, write.Superseded.DefinitionSlug, write.Superseded.Ordinal,
			FormatAttributeValue(write.Superseded.Value),
			FormatOptionalTime(write.Superseded.ActiveUntil))
	}
	if write.Value != nil {
		_, _ = fmt.Fprintf(w,
			"%sSet %s ordinal %d: %s (source %s, active from %s)\n",
			prefix, write.Value.DefinitionSlug, write.Value.Ordinal,
			FormatAttributeValue(write.Value.Value), write.Value.Source,
			write.Value.ActiveFrom.Format(time.RFC3339))
	}
	return nil
}
