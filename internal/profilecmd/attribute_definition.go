package profilecmd

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/api/directory"
	"go.kenn.io/msgvault/internal/clioutput"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/textutil"
	apiclient "go.kenn.io/msgvault/pkg/client"
	"go.kenn.io/msgvault/pkg/client/generated"
)

const attributeDefinitionEmpty = "attribute definition response was empty"

type attributeDefinitionCommands struct {
	Runtime

	attributeDefinitionObjectType       string
	attributeDefinitionIncludeHidden    bool
	attributeDefinitionDocument         string
	attributeDefinitionDryRun           bool
	attributeDefinitionLabel            string
	attributeDefinitionDescription      string
	attributeDefinitionClearDescription bool
}

func (r Runtime) AttributeDefinitions() *cobra.Command {
	c := &attributeDefinitionCommands{Runtime: r}
	attributeDefinitionCmd := &cobra.Command{
		Use:   "attribute-definition",
		Short: "Manage portable attribute definitions",
		Long: "Manage portable attribute definitions. Definitions are metadata rows:\n" +
			"creating one never changes the database schema. The registry does not\n" +
			"offer a uniqueness flag, because Msgvault only claims constraints a\n" +
			"portable database index enforces.",
	}
	attributeDefinitionListCmd := &cobra.Command{
		Use:   "list",
		Short: "List attribute definitions",
		Args:  cobra.NoArgs,
	}
	attributeDefinitionGetCmd := &cobra.Command{
		Use:   "get <definition-id>",
		Short: "Get one attribute definition",
		Args:  cobra.ExactArgs(1),
	}
	attributeDefinitionCreateCmd := &cobra.Command{
		Use:   "create --definition <json|@path|->",
		Short: "Create a user attribute definition from a JSON document",
		Long: "Create a user attribute definition from a JSON document. Pass the\n" +
			"document inline, as @path to read a file, or - to read standard input.\n" +
			"--dry-run applies the server's definition validation locally (except\n" +
			"conflicts with existing definitions) and prints what would be sent.",
		Args: cobra.NoArgs,
	}
	attributeDefinitionRenameCmd := &cobra.Command{
		Use:   "rename <definition-id> --label <text>",
		Short: "Change an attribute definition's human label",
		Long: "Change an attribute definition's human label. The universal identifier\n" +
			"and slug are immutable, so a rename never breaks a stored reference.",
		Args: cobra.ExactArgs(1),
	}
	attributeDefinitionDeleteCmd := &cobra.Command{
		Use:   "delete <definition-id>",
		Short: "Delete a user attribute definition",
		Long: "Delete a user attribute definition. The daemon refuses definitions that\n" +
			"ship with Msgvault, definitions marked not deletable, and definitions\n" +
			"that still have stored values.",
		Args: cobra.ExactArgs(1),
		RunE: c.runDelete,
	}

	attributeDefinitionCmd.AddCommand(attributeDefinitionListCmd,
		attributeDefinitionGetCmd, attributeDefinitionCreateCmd,
		attributeDefinitionRenameCmd, attributeDefinitionDeleteCmd)
	clioutput.BindResult(attributeDefinitionListCmd, c.runList, clioutput.WriteCompactJSON, writeCLIAttributeDefinitions)
	clioutput.BindResult(attributeDefinitionGetCmd, c.runGet, clioutput.WriteCompactJSON, writeCLIAttributeDefinition)
	clioutput.BindResult(attributeDefinitionRenameCmd, c.runRename, clioutput.WriteCompactJSON, writeCLIAttributeDefinition)
	clioutput.BindResult(attributeDefinitionCreateCmd, c.runCreate, writeCLIAttributeDefinitionCreationJSON, writeCLIAttributeDefinitionCreation)
	attributeDefinitionListCmd.Flags().StringVar(&c.attributeDefinitionObjectType,
		"object-type", "", "Filter by object type: person or organization")
	attributeDefinitionListCmd.Flags().BoolVar(&c.attributeDefinitionIncludeHidden,
		"include-hidden", false, "Include deactivated definitions")
	attributeDefinitionCreateCmd.Flags().StringVar(&c.attributeDefinitionDocument,
		"definition", "", "Definition JSON document, @path, or - for standard input")
	attributeDefinitionCreateCmd.Flags().BoolVar(&c.attributeDefinitionDryRun,
		"dry-run", false, "Validate and print the request without sending it")
	attributeDefinitionRenameCmd.Flags().StringVar(&c.attributeDefinitionLabel,
		"label", "", "New human label")
	attributeDefinitionRenameCmd.Flags().StringVar(&c.attributeDefinitionDescription,
		"description", "", "New description")
	attributeDefinitionRenameCmd.Flags().BoolVar(&c.attributeDefinitionClearDescription,
		"clear-description", false, "Clear the description")
	return attributeDefinitionCmd
}

func (c *attributeDefinitionCommands) runList(cmd *cobra.Command, _ []string) ([]generated.AttributeDefinition, error) {
	objectType, err := c.attributeObjectTypeArg(cmd)
	if err != nil {
		return nil, err
	}
	client, err := c.Open(cmd.Context())
	if err != nil {
		return nil, err
	}
	defer func() { _ = client.Close() }()

	options := &generated.ListAttributeDefinitionsRequestOptions{
		Query: &generated.ListAttributeDefinitionsQuery{},
	}
	if objectType != "" {
		options.Query.ObjectType = &objectType
	}
	if c.attributeDefinitionIncludeHidden {
		includeHidden := true
		options.Query.IncludeHidden = &includeHidden
	}
	resp, err := daemonclient.APIResponse(client,
		func(api *apiclient.Client) (*generated.ListAttributeDefinitionsResp, error) {
			return api.ListAttributeDefinitionsWithResponse(cmd.Context(), options)
		})
	if err != nil {
		return nil, err
	}
	if resp.JSON200 == nil {
		return nil, errors.New("attribute definitions response was empty")
	}
	return resp.JSON200.Definitions, nil
}

func writeCLIAttributeDefinitions(w io.Writer, definitions []generated.AttributeDefinition) error {
	table := textutil.NewTableWriter(w)
	_, _ = fmt.Fprintln(table,
		"ID\tSLUG\tLABEL\tOBJECT\tVALUE TYPE\tWIDGET\tCARDINALITY\tOWNER\tSENSITIVE\tMODE\tUNIVERSAL ID")
	for _, definition := range definitions {
		_, _ = fmt.Fprintf(table, "%d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%t\t%s\t%s\n",
			definition.ID, definition.Slug, definition.Label,
			definition.ObjectType, definition.ValueType, definition.FieldType,
			definition.Cardinality, definition.Ownership, definition.IsSensitive,
			attributeDefinitionMode(definition), definition.UniversalID)
	}
	return table.Flush()
}

func attributeDefinitionMode(definition generated.AttributeDefinition) string {
	if definition.DerivedSource != nil {
		return "derived (" + *definition.DerivedSource + ")"
	}
	if !definition.IsActive {
		return "inactive"
	}
	return "writable"
}

func (c *attributeDefinitionCommands) runGet(cmd *cobra.Command, args []string) (*generated.AttributeDefinition, error) {
	id, err := c.PositiveID(cmd, args[0], "attribute definition")
	if err != nil {
		return nil, err
	}
	client, err := c.Open(cmd.Context())
	if err != nil {
		return nil, err
	}
	defer func() { _ = client.Close() }()
	resp, err := getCLIAttributeDefinition(cmd, client, id)
	if err != nil {
		return nil, err
	}
	return clioutput.NonEmpty(resp.JSON200, attributeDefinitionEmpty)
}

// attributeDefinitionCreation is what create prints: the stored definition, or
// with --dry-run the request that was validated and not sent.
type attributeDefinitionCreation struct {
	created *generated.AttributeDefinition
	preview *generated.CreateAttributeDefinitionBody
}

func (c *attributeDefinitionCommands) runCreate(cmd *cobra.Command, _ []string) (attributeDefinitionCreation, error) {
	body, raw, err := c.decodeCLIAttributeDefinitionDocument(cmd, c.attributeDefinitionDocument)
	if err != nil {
		return attributeDefinitionCreation{}, err
	}
	if c.attributeDefinitionDryRun {
		return attributeDefinitionCreation{preview: body}, c.validateCLIAttributeDefinition(cmd, raw)
	}
	client, err := c.Open(cmd.Context())
	if err != nil {
		return attributeDefinitionCreation{}, err
	}
	defer func() { _ = client.Close() }()
	resp, err := daemonclient.APIResponseWithStatuses(client,
		[]int{http.StatusCreated},
		func(api *apiclient.Client) (*generated.CreateAttributeDefinitionResp, error) {
			return api.CreateAttributeDefinitionWithResponse(cmd.Context(),
				&generated.CreateAttributeDefinitionRequestOptions{Body: body})
		})
	if err != nil {
		return attributeDefinitionCreation{}, err
	}
	definition, err := clioutput.NonEmpty(resp.JSON201, attributeDefinitionEmpty)
	return attributeDefinitionCreation{created: definition}, err
}

func writeCLIAttributeDefinitionCreationJSON(w io.Writer, result attributeDefinitionCreation) error {
	if result.preview == nil {
		return clioutput.WriteCompactJSON(w, result.created)
	}
	return clioutput.WriteCompactJSON(w, struct {
		DryRun     bool                                     `json:"dry_run"`
		Definition *generated.CreateAttributeDefinitionBody `json:"definition"`
	}{true, result.preview})
}

func writeCLIAttributeDefinitionCreation(w io.Writer, result attributeDefinitionCreation) error {
	if result.preview == nil {
		return writeCLIAttributeDefinition(w, result.created)
	}
	encoded, err := json.Marshal(result.preview, jsontext.WithIndent("  "), json.Deterministic(true))
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "Would create attribute definition:\n%s\n", encoded); err != nil {
		return fmt.Errorf("write attribute definition preview: %w", err)
	}
	return nil
}

func (c *attributeDefinitionCommands) runRename(cmd *cobra.Command, args []string) (*generated.AttributeDefinition, error) {
	id, err := c.PositiveID(cmd, args[0], "attribute definition")
	if err != nil {
		return nil, err
	}
	label := strings.TrimSpace(c.attributeDefinitionLabel)
	description := strings.TrimSpace(c.attributeDefinitionDescription)
	if label == "" && !c.attributeDefinitionClearDescription && description == "" {
		return nil, c.UsageError(cmd, errors.New("--label or --description is required"))
	}
	if c.attributeDefinitionClearDescription && description != "" {
		return nil, c.UsageError(cmd, errors.New(
			"--clear-description cannot be combined with --description"))
	}
	client, err := c.Open(cmd.Context())
	if err != nil {
		return nil, err
	}
	defer func() { _ = client.Close() }()
	current, err := getCLIAttributeDefinition(cmd, client, id)
	if err != nil {
		return nil, err
	}
	if current.JSON200 == nil {
		return nil, errors.New(attributeDefinitionEmpty)
	}
	etag := fmt.Sprintf(`"attribute-definition-%d-r%d"`, id, current.JSON200.Revision)
	body := generated.PatchAttributeDefinitionBody{}
	if label != "" {
		body.Label = &label
	}
	switch {
	case c.attributeDefinitionClearDescription:
		empty := ""
		body.Description = &empty
	case description != "":
		body.Description = &description
	}
	resp, err := daemonclient.APIResponse(client,
		func(api *apiclient.Client) (*generated.PatchAttributeDefinitionResp, error) {
			return api.PatchAttributeDefinitionWithResponse(cmd.Context(),
				&generated.PatchAttributeDefinitionRequestOptions{
					PathParams: &generated.PatchAttributeDefinitionPath{ID: id},
					Header:     &generated.PatchAttributeDefinitionHeaders{IfMatch: etag},
					Body:       &body,
				})
		})
	if err != nil {
		return nil, err
	}
	if body.Description != nil {
		warnEnrichmentProviders(cmd, client, current.JSON200, false)
	}
	return clioutput.NonEmpty(resp.JSON200, attributeDefinitionEmpty)
}

func (c *attributeDefinitionCommands) runDelete(cmd *cobra.Command, args []string) error {
	id, err := c.PositiveID(cmd, args[0], "attribute definition")
	if err != nil {
		return err
	}
	client, err := c.Open(cmd.Context())
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()
	current, err := getCLIAttributeDefinition(cmd, client, id)
	if err != nil {
		return err
	}
	if current.JSON200 == nil {
		return errors.New(attributeDefinitionEmpty)
	}
	etag := fmt.Sprintf(`"attribute-definition-%d-r%d"`, id, current.JSON200.Revision)
	_, err = daemonclient.APIResponseWithStatuses(client,
		[]int{http.StatusNoContent},
		func(api *apiclient.Client) (*generated.DeleteAttributeDefinitionResp, error) {
			return api.DeleteAttributeDefinitionWithResponse(cmd.Context(),
				&generated.DeleteAttributeDefinitionRequestOptions{
					PathParams: &generated.DeleteAttributeDefinitionPath{ID: id},
					Header:     &generated.DeleteAttributeDefinitionHeaders{IfMatch: etag},
				})
		})
	if err != nil {
		return err
	}
	warnEnrichmentProviders(cmd, client, current.JSON200, true)
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Deleted attribute definition %d\n", id)
	return nil
}

func warnEnrichmentProviders(cmd *cobra.Command, client *daemonclient.Client, field *generated.AttributeDefinition, deleted bool) {
	resp, err := daemonclient.APIResponse(client, func(api *apiclient.Client) (*generated.GetSettingsResp, error) {
		return api.GetSettingsWithResponse(cmd.Context())
	})
	if err != nil || resp.JSON200 == nil {
		return
	}
	for _, p := range resp.JSON200.PersonEnrichmentProviders {
		if !slices.Contains(p.TargetKeys, field.UniversalID) {
			continue
		}
		if deleted {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Provider %q still lists the deleted field %q. Clear it in Settings → People.\n", p.Name, field.Label)
		} else if p.Notice != nil {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "%s: %s\n", p.Name, *p.Notice)
		}
	}
}

func (c *attributeDefinitionCommands) attributeObjectTypeArg(cmd *cobra.Command) (string, error) {
	value := strings.TrimSpace(c.attributeDefinitionObjectType)
	if value == "" || value == personValue || value == "organization" {
		return value, nil
	}
	return "", c.UsageError(cmd, errors.New("object type must be person or organization"))
}

func (r Runtime) readCLIDocument(cmd *cobra.Command, value string) ([]byte, error) {
	trimmed := strings.TrimSpace(value)
	switch {
	case trimmed == "":
		return nil, r.UsageError(cmd, errors.New("a JSON document is required"))
	case trimmed == "-":
		data, err := io.ReadAll(cmd.InOrStdin())
		if err != nil {
			return nil, fmt.Errorf("read document from standard input: %w", err)
		}
		return data, nil
	case strings.HasPrefix(trimmed, "@"):
		filename := strings.TrimPrefix(trimmed, "@")
		data, err := os.ReadFile(filename)
		if err != nil {
			return nil, fmt.Errorf("read document %s: %w", filename, err)
		}
		return data, nil
	default:
		return []byte(trimmed), nil
	}
}

func (c *attributeDefinitionCommands) decodeCLIAttributeDefinitionDocument(
	cmd *cobra.Command, value string,
) (*generated.CreateAttributeDefinitionBody, []byte, error) {
	data, err := c.readCLIDocument(cmd, value)
	if err != nil {
		return nil, nil, err
	}
	var fields map[string]jsontext.Value
	if err := json.Unmarshal(data, &fields); err != nil || fields == nil {
		return nil, nil, c.UsageError(cmd, errors.New(
			"attribute definition document must be a JSON object"))
	}
	for _, reserved := range []string{"is_unique", "unique"} {
		if _, present := fields[reserved]; present {
			return nil, nil, c.UsageError(cmd, errors.New(
				"attribute definition uniqueness is not supported: a uniqueness claim "+
					"must be backed by a portable database index"))
		}
	}
	decoder := jsontext.NewDecoder(strings.NewReader(string(data)), json.RejectUnknownMembers(true))

	var body generated.CreateAttributeDefinitionBody
	if err := json.UnmarshalDecode(decoder, &body); err != nil {
		return nil, nil, c.UsageError(cmd, fmt.Errorf("invalid attribute definition document: %w", err))
	}
	if err := body.Validate(); err != nil {
		return nil, nil, c.UsageError(cmd, fmt.Errorf("invalid attribute definition document: %w", err))
	}
	return &body, data, nil
}

// validateCLIAttributeDefinition applies the store's full definition
// validation locally so a dry run rejects what the server would reject
// (conflicts with existing definitions excepted, which need the database).
func (c *attributeDefinitionCommands) validateCLIAttributeDefinition(cmd *cobra.Command, data []byte) error {
	var request directory.CreateAttributeDefinitionRequest
	if err := json.Unmarshal(data, &request); err != nil {
		return c.UsageError(cmd, fmt.Errorf("invalid attribute definition document: %w", err))
	}
	universalID, err := store.NewAttributeUniversalID()
	if err != nil {
		return err
	}
	if _, err := store.ValidateAttributeDefinitionInput(
		request.StoreInput(universalID)); err != nil {
		return c.UsageError(cmd, err)
	}
	return nil
}

func getCLIAttributeDefinition(
	cmd *cobra.Command, client *daemonclient.Client, id int64,
) (*generated.GetAttributeDefinitionResp, error) {
	return daemonclient.APIResponse(client,
		func(api *apiclient.Client) (*generated.GetAttributeDefinitionResp, error) {
			return api.GetAttributeDefinitionWithResponse(cmd.Context(),
				&generated.GetAttributeDefinitionRequestOptions{
					PathParams: &generated.GetAttributeDefinitionPath{ID: id},
				})
		})
}

func writeCLIAttributeDefinition(w io.Writer, definition *generated.AttributeDefinition) error {
	_, err := fmt.Fprintf(w,
		"Definition: %d\nSlug: %s\nLabel: %s\nObject: %s\nValue type: %s\n"+
			"Widget: %s\nCardinality: %s\nOwner: %s\nSensitive: %t\nMode: %s\nUniversal ID: %s\n"+
			"Revision: %d\n",
		definition.ID, definition.Slug, definition.Label, definition.ObjectType,
		definition.ValueType, definition.FieldType, definition.Cardinality,
		definition.Ownership, definition.IsSensitive, attributeDefinitionMode(*definition),
		definition.UniversalID, definition.Revision)
	if err != nil {
		return fmt.Errorf("write attribute definition: %w", err)
	}
	return nil
}
