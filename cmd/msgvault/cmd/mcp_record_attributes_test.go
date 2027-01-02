package cmd

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/apiprotocol"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	mcpserver "go.kenn.io/msgvault/internal/mcp"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/pkg/client/generated"
)

func recordAttributesFixture(t *testing.T) (*daemonMCPOperations, *store.Store, int64) {
	t.Helper()
	st := lendTestArchive(t)
	person := addAttributePerson(t, st, "attribute@example.com")
	cfg := &config.Config{Data: config.DataConfig{DataDir: t.TempDir()}}
	backend := sourceOperationFixture(t, api.NewServerWithOptions(api.ServerOptions{Config: cfg, Store: st, Logger: slog.New(slog.DiscardHandler)}))
	return backend, st, person
}

func addAttributePerson(t *testing.T, st *store.Store, address string) int64 {
	t.Helper()
	participant, err := st.EnsureParticipant(address, "Synthetic Person", "example.com")
	require.NoError(t, err)
	person, _, err := st.CreatePersonFromParticipant(participant)
	require.NoError(t, err)
	return person.ID
}

func TestMCPAttributeWritesRequireDefinitionRoute(t *testing.T) {
	b, _, _ := recordAttributesFixture(t)
	caps, err := b.client.MCPCapabilities(t.Context())
	require.NoError(t, err)
	caps.Routes = slices.DeleteFunc(caps.Routes, func(route apiprotocol.MCPRouteDescriptor) bool {
		return route.OperationID == "listPersonAttributes"
	})
	names := newDaemonMCPOperations(b.client, caps).capabilities()
	assert.Contains(t, names, "set_person_attribute")
	assert.Contains(t, names, "clear_person_attribute")
	caps.Routes = slices.DeleteFunc(caps.Routes, func(route apiprotocol.MCPRouteDescriptor) bool {
		return route.OperationID == "getAttributeDefinition"
	})
	names = newDaemonMCPOperations(b.client, caps).capabilities()
	assert.NotContains(t, names, "set_person_attribute")
	assert.NotContains(t, names, "clear_person_attribute")

	// Older daemons lacking source on clearPersonAttribute must not expose clear_person_attribute over MCP.
	freshCaps, err := b.client.MCPCapabilities(t.Context())
	require.NoError(t, err)
	for i := range freshCaps.Routes {
		if freshCaps.Routes[i].OperationID == "clearPersonAttribute" {
			freshCaps.Routes[i].QueryParameters = slices.DeleteFunc(slices.Clone(freshCaps.Routes[i].QueryParameters), func(p string) bool { return p == "source" })
		}
	}
	assert.NotContains(t, newDaemonMCPOperations(b.client, freshCaps).capabilities(), "clear_person_attribute")
}

func attributeOperation(t *testing.T, b *daemonMCPOperations, name string, args map[string]any) *mcpserver.OperationResult {
	t.Helper()
	result, err := b.ExecuteOperation(t.Context(), name, args)
	require.NoError(t, err)
	require.NotNil(t, result)
	return result
}

func attributeError(t *testing.T, result *mcpserver.OperationResult, code string) {
	t.Helper()
	require.True(t, result.IsError)
	data, err := json.Marshal(result.Output)
	require.NoError(t, err)
	assert.JSONEq(t, fmt.Sprintf(`{"error":%q,"operation_may_have_completed":false}`, code), string(data))
}

func attributeRefused(t *testing.T, err error, code string) {
	t.Helper()
	var refusal *mcpserver.OperationRefusalError
	require.ErrorAs(t, err, &refusal)
	assert.Equal(t, code, refusal.Code)
}

func attributeValues(t *testing.T, st *store.Store, person int64, slug string) []store.PersonAttributeValue {
	t.Helper()
	values, err := st.ListPersonAttributeValuesContext(t.Context(), person, store.PersonAttributeQuery{DefinitionSlug: slug})
	require.NoError(t, err)
	return values
}

func attributeAccept() *sdkmcp.ElicitResult {
	return &sdkmcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}
}

// Protocol 2025-06-18 confirms through Elicitation; an empty version uses InputResponses.
func attributeSession(t *testing.T, b *daemonMCPOperations, ops mcpserver.OperationBackend, options *sdkmcp.ClientOptions, protocol string) *sdkmcp.ClientSession {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	clientTransport, serverTransport := sdkmcp.NewInMemoryTransports()
	opts := daemonMCPServeOptions(ctx, b.client, nil)
	if ops != nil {
		opts.Operations = ops
	}
	opts.OperationWriteFamilies = []mcpserver.OperationFamily{mcpserver.OperationFamilyAttributes}
	done := make(chan error, 1)
	go func() { done <- mcpserver.ServeTransport(ctx, opts, serverTransport) }()
	client := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "attribute-test", Version: "1"}, options)
	session, err := client.Connect(ctx, clientTransport, &sdkmcp.ClientSessionOptions{ProtocolVersion: protocol})
	require.NoError(t, err)
	t.Cleanup(func() { _ = session.Close(); cancel(); <-done })
	return session
}

func TestMCPAttributeNotesFallbackRouting(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	b, st, person := recordAttributesFixture(t)
	_, err := st.DB().ExecContext(t.Context(), st.Rebind(`DELETE FROM attribute_definitions WHERE universal_id = ?`), store.AttributeUniversalIDNotes)
	require.NoError(err)
	var legacy store.AttributeDefinitionInput
	for _, d := range store.SeededAttributeDefinitions() {
		if d.UniversalID == store.AttributeUniversalIDNotes {
			legacy = d
		}
	}
	legacy.UniversalID, legacy.Ownership, legacy.IsDeletable = "994e8d78-4711-42ec-9801-e3348e6fd133", store.AttributeOwnershipUser, true
	_, err = st.CreateAttributeDefinitionContext(t.Context(), legacy)
	require.NoError(err)
	require.NoError(st.InitSchema())
	definitions := operationOutput[generated.AttributeDefinitionsResponse](t, attributeOperation(t, b, "list_attribute_definitions", map[string]any{"include_hidden": true}))
	var notes string
	for _, d := range definitions.Definitions {
		if d.UniversalID == store.AttributeUniversalIDNotes {
			notes = d.Slug
		}
	}
	require.NotEmpty(notes)
	assert.NotEqual(store.AttributeSlugNotes, notes)

	var approvals []string
	session := attributeSession(t, b, nil, &sdkmcp.ClientOptions{ElicitationHandler: func(_ context.Context, request *sdkmcp.ElicitRequest) (*sdkmcp.ElicitResult, error) {
		approvals = append(approvals, request.Params.Message)
		return attributeAccept(), nil
	}}, "2025-06-18")
	call := func(name string, args map[string]any) *sdkmcp.CallToolResult {
		t.Helper()
		result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: name, Arguments: args})
		require.NoError(err)
		return result
	}
	assert.Contains(mcpDraftResultText(t, call("set_person_attribute", map[string]any{"person_id": person, "slug": notes, "value": map[string]any{"type": "text", "text": "x"}})), "attribute_notes_use_update_person_notes")
	text := "existing note"
	_, err = st.SetPersonAttributeValueContext(t.Context(), store.PersonAttributeValueInput{PersonID: person, DefinitionSlug: notes, Value: store.AttributeValue{Type: store.AttributeValueText, Text: &text}, Source: store.ProvenanceUser})
	require.NoError(err)
	assert.Contains(mcpDraftResultText(t, call("clear_person_attribute", map[string]any{"person_id": person, "slug": notes})), "attribute_notes_use_update_person_notes")
	assert.Empty(approvals)

	result := call("set_person_attribute", map[string]any{"person_id": person, "slug": store.AttributeSlugNotes, "value": map[string]any{"type": "text", "text": "ordinary"}})
	require.False(result.IsError)
	values := attributeValues(t, st, person, store.AttributeSlugNotes)
	require.Len(values, 1)
	assert.Equal("ordinary", *values[0].Value.Text)
}

func TestMCPAttributeProvenance(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	b, st, person := recordAttributesFixture(t)
	var approvals []string
	session := attributeSession(t, b, nil, &sdkmcp.ClientOptions{ElicitationHandler: func(_ context.Context, request *sdkmcp.ElicitRequest) (*sdkmcp.ElicitResult, error) {
		approvals = append(approvals, request.Params.Message)
		return attributeAccept(), nil
	}}, "2025-06-18")
	call := func(name string, args map[string]any) *sdkmcp.CallToolResult {
		t.Helper()
		result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: name, Arguments: args})
		require.NoError(err)
		return result
	}
	// MCP always writes enrichment provenance and rejects caller-supplied source.
	for _, source := range []any{"user", "enrichment", "", " ", nil} {
		args := map[string]any{"person_id": person, "slug": store.AttributeSlugPrimaryChannel, "value": map[string]any{"type": "text", "text": "email"}, "source": source}
		assert.True(call("set_person_attribute", args).IsError, "source=%v", source)
		_, err := b.OperationDisclosure(t.Context(), "set_person_attribute", args)
		attributeRefused(t, err, "invalid_arguments")
		attributeError(t, attributeOperation(t, b, "set_person_attribute", args), "invalid_arguments")
	}
	assert.Empty(approvals)
	assert.Empty(attributeValues(t, st, person, store.AttributeSlugPrimaryChannel))

	for _, tc := range []struct{ actor, wantActor, supplied string }{
		{"", "mcp", ""},
		{"  \t ", "mcp", ""},
		{"owner", "owner", `"supplied_by_assistant":["actor"]`},
	} {
		args := map[string]any{"person_id": person, "slug": store.AttributeSlugPrimaryChannel, "value": map[string]any{"type": "text", "text": "email"}}
		if tc.actor != "" {
			args["actor"] = tc.actor
		}
		require.False(call("set_person_attribute", args).IsError)
		assert.Contains(approvals[len(approvals)-1], fmt.Sprintf(`"actor":%q`, tc.wantActor))
		assert.Contains(approvals[len(approvals)-1], `"source":"enrichment"`)
		if tc.supplied == "" {
			assert.NotContains(approvals[len(approvals)-1], `"supplied_by_assistant"`)
		} else {
			assert.Contains(approvals[len(approvals)-1], tc.supplied)
		}
		values := attributeValues(t, st, person, store.AttributeSlugPrimaryChannel)
		require.Len(values, 1)
		assert.Equal(store.ProvenanceEnrichment, values[0].Source)
		assert.Equal(tc.wantActor, *values[0].Actor)
	}

	// Setting a vCard-mapped attribute over MCP advances CardDAV inference review state.
	vcardProp := "X-MCP-FAVORITE"
	def, err := st.CreateAttributeDefinitionContext(t.Context(), store.AttributeDefinitionInput{
		UniversalID: "a1c9a03d-5cf0-4d3b-a029-4248d56ef3c1", ObjectType: store.AttributeObjectPerson,
		Slug: "mcp_favorite", Label: "MCP favorite",
		ValueType: store.AttributeValueText, FieldType: store.AttributeFieldText,
		Ownership: store.AttributeOwnershipUser, APIMutable: true, IsDeletable: true,
		VCardProperty: &vcardProp,
	})
	require.NoError(err)
	require.False(call("set_person_attribute", map[string]any{
		"person_id": person, "slug": "mcp_favorite", "value": map[string]any{"type": "text", "text": "oolong"},
	}).IsError)
	var inferenceRev int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COALESCE(MAX(inference_revision), 0) FROM person_carddav_inference_state WHERE person_id = ?`), person).Scan(&inferenceRev))
	assert.Positive(inferenceRev)

	// Clearing a user-declared exported attribute over MCP rejects caller-supplied source,
	// discloses enrichment provenance, advances inference_revision, and records no manual pin.
	userVal := "sencha"
	_, err = st.SetPersonAttributeValueContext(t.Context(), store.PersonAttributeValueInput{
		PersonID: person, DefinitionSlug: "mcp_favorite",
		Value: store.AttributeValue{Type: store.AttributeValueText, Text: &userVal}, Source: store.ProvenanceUser,
	})
	require.NoError(err)
	var revBeforeClear, pinsBeforeClear int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COALESCE(MAX(inference_revision), 0) FROM person_carddav_inference_state WHERE person_id = ?`), person).Scan(&revBeforeClear))
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM person_fact_pin_events WHERE person_id = ? AND target_key = ? AND pinned = TRUE`), person, def.UniversalID).Scan(&pinsBeforeClear))

	clearWithSource := map[string]any{"person_id": person, "slug": "mcp_favorite", "source": "user"}
	assert.True(call("clear_person_attribute", clearWithSource).IsError)
	_, err = b.OperationDisclosure(t.Context(), "clear_person_attribute", clearWithSource)
	attributeRefused(t, err, "invalid_arguments")
	attributeError(t, attributeOperation(t, b, "clear_person_attribute", clearWithSource), "invalid_arguments")

	require.False(call("clear_person_attribute", map[string]any{"person_id": person, "slug": "mcp_favorite"}).IsError)
	assert.Contains(approvals[len(approvals)-1], `"source":"enrichment"`)
	var revAfterClear, pinsAfterClear int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COALESCE(MAX(inference_revision), 0) FROM person_carddav_inference_state WHERE person_id = ?`), person).Scan(&revAfterClear))
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM person_fact_pin_events WHERE person_id = ? AND target_key = ? AND pinned = TRUE`), person, def.UniversalID).Scan(&pinsAfterClear))
	assert.Greater(revAfterClear, revBeforeClear)
	assert.Equal(pinsBeforeClear, pinsAfterClear)
}

func TestMCPAttributePersonDefinitions(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	b, st, _ := recordAttributesFixture(t)
	organization := store.AttributeDefinitionInput{
		UniversalID: "1583e7c1-5e7c-4115-b636-c8b03dab5010", ObjectType: store.AttributeObjectOrganization,
		Slug: "organization_example", Label: "Organization example",
		ValueType: store.AttributeValueText, FieldType: store.AttributeFieldText,
		Ownership: store.AttributeOwnershipUser, APIMutable: true, IsDeletable: true,
	}
	orgDefinition, err := st.CreateAttributeDefinitionContext(t.Context(), organization)
	require.NoError(err)
	definitions := operationOutput[generated.AttributeDefinitionsResponse](t, attributeOperation(t, b, "list_attribute_definitions", map[string]any{"include_hidden": true}))
	for _, d := range definitions.Definitions {
		assert.Equal("person", d.ObjectType)
	}

	created := operationOutput[mcpserver.AttributeDefinitionReceipt](t, attributeOperation(t, b, "create_attribute_definition", map[string]any{"definition": map[string]any{"slug": "favorite_tea", "label": "Favorite tea", "description": "old", "value_type": "text", "field_type": "text"}}))
	assert.Equal("person", created.Definition.ObjectType)
	patched := operationOutput[mcpserver.AttributeDefinitionReceipt](t, attributeOperation(t, b, "patch_attribute_definition", map[string]any{"definition_id": created.Definition.ID, "etag": created.ETag, "changes": map[string]any{"description": nil}}))
	assert.Nil(patched.Definition.Description)
	staleDelete := map[string]any{"definition_id": created.Definition.ID, "etag": created.ETag}
	_, err = b.OperationDisclosure(t.Context(), "delete_attribute_definition", staleDelete)
	require.NoError(err)
	attributeError(t, attributeOperation(t, b, "delete_attribute_definition", staleDelete), "attribute_definition_revision_conflict")
	assert.False(attributeOperation(t, b, "delete_attribute_definition", map[string]any{"definition_id": created.Definition.ID, "etag": patched.ETag}).IsError)
	attributeError(t, attributeOperation(t, b, "get_attribute_definition", map[string]any{"definition_id": created.Definition.ID}), "attribute_definition_not_found")
	attributeError(t, attributeOperation(t, b, "get_attribute_definition", map[string]any{"definition_id": orgDefinition.ID}), "attribute_definition_not_found")
	for _, name := range []string{"patch_attribute_definition", "delete_attribute_definition"} {
		args := map[string]any{"definition_id": orgDefinition.ID, "etag": "example"}
		if name == "patch_attribute_definition" {
			args["changes"] = map[string]any{"label": "Changed"}
		}
		_, err = b.OperationDisclosure(t.Context(), name, args)
		attributeRefused(t, err, "attribute_definition_not_found")
	}
}

func TestMCPAttributeDefinitionMissingETagAfterWrite(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := lendTestArchive(t)
	fixture := api.NewServerWithOptions(api.ServerOptions{Config: &config.Config{Data: config.DataConfig{DataDir: t.TempDir()}}, Store: st, Logger: slog.New(slog.DiscardHandler)})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fixture.Router().ServeHTTP(missingETagResponseWriter{w}, r)
	}))
	t.Cleanup(server.Close)
	client, err := daemonclient.New(daemonclient.Config{URL: server.URL, AllowInsecure: true})
	require.NoError(err)
	capabilities, err := client.MCPCapabilities(t.Context())
	require.NoError(err)
	b := newDaemonMCPOperations(client, capabilities)

	result := attributeOperation(t, b, "create_attribute_definition", map[string]any{"definition": map[string]any{"slug": "favorite_tea", "label": "Favorite tea", "value_type": "text", "field_type": "text"}})
	require.True(result.IsError)
	data, err := json.Marshal(result.Output)
	require.NoError(err)
	assert.JSONEq(`{"error":"operation_receipt_unavailable","operation_may_have_completed":true}`, string(data))
	assert.Equal("operation_context_unavailable", operationContextRefusal(result).Code)
	definition, err := st.GetAttributeDefinitionBySlugContext(t.Context(), store.AttributeObjectPerson, "favorite_tea")
	require.NoError(err)
	assert.Equal("Favorite tea", definition.Label)
}

type attributeRaceBackend struct {
	*daemonMCPOperations

	count int
	race  func()
}

// Races after the retry's final dry-run disclosure, before confirmation consumes request state.
func (b *attributeRaceBackend) OperationDisclosure(ctx context.Context, name string, args map[string]any) (string, error) {
	disclosure, err := b.daemonMCPOperations.OperationDisclosure(ctx, name, args)
	if b.count++; b.count == 2 && err == nil {
		b.race()
	}
	return disclosure, err
}

func TestMCPAttributeEditDuringApproval(t *testing.T) {
	b, st, _ := recordAttributesFixture(t)
	for _, modern := range []bool{false, true} {
		for _, scenario := range []string{"empty", "existing", "multi", "clear", "large"} {
			if modern && scenario != "empty" {
				continue
			}
			t.Run(fmt.Sprintf("%s/modern=%t", scenario, modern), func(t *testing.T) {
				assert := assert.New(t)
				require := require.New(t)
				person := addAttributePerson(t, st, fmt.Sprintf("%s-%t@example.com", scenario, modern))
				slug := store.AttributeSlugPrimaryChannel
				if scenario == "multi" || scenario == "large" {
					slug = "favorite_tea_" + scenario
					definition := map[string]any{"slug": slug, "label": "Favorite tea", "value_type": "text", "field_type": "text"}
					if scenario == "multi" {
						definition["cardinality"] = "multi"
					}
					attributeOperation(t, b, "create_attribute_definition", map[string]any{"definition": definition})
				}
				competing := map[string]any{"person_id": person, "slug": slug, "value": map[string]any{"type": "text", "text": "phone"}}
				if scenario == "existing" || scenario == "clear" {
					require.False(attributeOperation(t, b, "set_person_attribute", map[string]any{"person_id": person, "slug": slug, "value": map[string]any{"type": "text", "text": "email"}}).IsError)
				}
				compete := func() { assert.False(attributeOperation(t, b, "set_person_attribute", competing).IsError) }
				want := "phone"
				if scenario == "large" {
					want = strings.Repeat("x", 70<<10)
					compete = func() {
						_, err := st.SetPersonAttributeValueContext(t.Context(), store.PersonAttributeValueInput{PersonID: person, DefinitionSlug: slug, Value: store.AttributeValue{Type: store.AttributeValueText, Text: &want}, Source: store.ProvenanceUser})
						assert.NoError(err)
					}
				}
				args := map[string]any{"person_id": person, "slug": slug, "value": map[string]any{"type": "text", "text": "chat"}}
				if scenario == "empty" {
					args["expected_value_id"] = 0
				}
				params := &sdkmcp.CallToolParams{Name: "set_person_attribute", Arguments: args}
				if scenario == "clear" {
					params.Name = "clear_person_attribute"
					params.Arguments = map[string]any{"person_id": person, "slug": slug}
				}
				var result *sdkmcp.CallToolResult
				var err error
				if modern {
					session := attributeSession(t, b, &attributeRaceBackend{daemonMCPOperations: b, race: compete}, &sdkmcp.ClientOptions{MultiRoundTrip: &sdkmcp.MultiRoundTripOptions{Disabled: true}}, "")
					result, err = session.CallTool(t.Context(), params)
					require.NoError(err)
					require.NotEmpty(result.RequestState)
					params.RequestState, params.InputResponses = result.RequestState, sdkmcp.InputResponseMap{"confirm": attributeAccept()}
					result, err = session.CallTool(t.Context(), params)
				} else {
					session := attributeSession(t, b, nil, &sdkmcp.ClientOptions{ElicitationHandler: func(_ context.Context, request *sdkmcp.ElicitRequest) (*sdkmcp.ElicitResult, error) {
						if scenario != "existing" && scenario != "clear" {
							assert.Contains(request.Params.Message, `"expected_value_id":0`)
						}
						compete()
						return attributeAccept(), nil
					}}, "2025-06-18")
					result, err = session.CallTool(t.Context(), params)
				}
				require.NoError(err)
				require.True(result.IsError)
				assert.Contains(mcpDraftResultText(t, result), `"error":"attribute_value_conflict"`)
				if scenario == "large" {
					assert.Contains(mcpDraftResultText(t, result), `"operation_may_have_completed":false`)
				}
				values := attributeValues(t, st, person, slug)
				require.Len(values, 1)
				assert.Equal(want, *values[0].Value.Text)
			})
		}
	}
}

func TestMCPAttributeExactTokens(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	b, st, person := recordAttributesFixture(t)
	attributeOperation(t, b, "create_attribute_definition", map[string]any{"definition": map[string]any{"slug": "metadata", "label": "Metadata", "value_type": "json", "field_type": "json"}})
	session := attributeSession(t, b, nil, &sdkmcp.ClientOptions{MultiRoundTrip: &sdkmcp.MultiRoundTripOptions{Disabled: true}}, "")
	attributeOperation(t, b, "create_attribute_definition", map[string]any{"definition": map[string]any{"slug": "large_integer", "label": "Large integer", "value_type": "integer", "field_type": "duration"}})
	integerParams := &sdkmcp.CallToolParams{Name: "set_person_attribute", Arguments: map[string]any{"person_id": person, "slug": "large_integer", "value": map[string]any{"type": "integer", "integer": int64(9007199254740993)}}}
	pending, err := session.CallTool(t.Context(), integerParams)
	require.NoError(err)
	require.NotEmpty(pending.RequestState)
	prompt, ok := pending.InputRequests["confirm"].(*sdkmcp.ElicitParams)
	require.True(ok)
	assert.Contains(prompt.Message, `"integer":9007199254740993`)
	integerParams.RequestState, integerParams.InputResponses = pending.RequestState, sdkmcp.InputResponseMap{"confirm": attributeAccept()}
	result, err := session.CallTool(t.Context(), integerParams)
	require.NoError(err)
	require.False(result.IsError, "%v", result.Content)
	values := attributeValues(t, st, person, "large_integer")
	require.Len(values, 1)
	require.NotNil(values[0].Value.Integer)
	assert.Equal(int64(9007199254740993), *values[0].Value.Integer)
	confirm := func(approved, retried string) (string, *sdkmcp.CallToolResult) {
		value := map[string]any{"type": "json", "json": jsontext.Value(approved)}
		params := &sdkmcp.CallToolParams{Name: "set_person_attribute", Arguments: map[string]any{"person_id": person, "slug": "metadata", "value": value}}
		pending, err := session.CallTool(t.Context(), params)
		require.NoError(err)
		require.NotEmpty(pending.RequestState)
		prompt, ok := pending.InputRequests["confirm"].(*sdkmcp.ElicitParams)
		require.True(ok)
		value["json"] = jsontext.Value(retried)
		params.RequestState, params.InputResponses = pending.RequestState, sdkmcp.InputResponseMap{"confirm": attributeAccept()}
		result, err := session.CallTool(t.Context(), params)
		require.NoError(err)
		return prompt.Message, result
	}
	list := &sdkmcp.CallToolParams{Name: "list_person_attributes", Arguments: map[string]any{"person_id": person, "slug": "metadata"}}
	for _, token := range []string{"1e2", "1E+2", "0.1234567890123456789", "9007199254740993", `{"n":1e2}`} {
		approval, result := confirm(token, token)
		require.False(result.IsError, "%v", result.Content)
		assert.Contains(approval, token)
		listed, err := session.CallTool(t.Context(), list)
		require.NoError(err)
		assert.Contains(mcpDraftResultText(t, listed), token)
	}
	_, changed := confirm("0.1234567890123456789", "0.1234567890123456788")
	assert.True(changed.IsError)
	listed, err := session.CallTool(t.Context(), list)
	require.NoError(err)
	assert.Contains(mcpDraftResultText(t, listed), `{"n":1e2}`)

	// Inspect the wire to verify that attribute JSON retains its exact numeric tokens.
	_, err = st.SetPersonAttributeValueContext(t.Context(), store.PersonAttributeValueInput{PersonID: person, DefinitionSlug: "metadata", Value: store.AttributeValue{Type: store.AttributeValueJSON, JSON: jsontext.Value("1e400")}, Source: store.ProvenanceUser})
	require.NoError(err)
	ctx, cancel := context.WithCancel(t.Context())
	clientTransport, serverTransport := sdkmcp.NewInMemoryTransports()
	done := make(chan error, 1)
	go func() {
		done <- mcpserver.ServeTransport(ctx, daemonMCPServeOptions(ctx, b.client, nil), serverTransport)
	}()
	conn, err := clientTransport.Connect(ctx)
	require.NoError(err)
	defer func() { _ = conn.Close(); cancel(); <-done }()
	var response string
	for _, raw := range []string{`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"raw-test","version":"1"}}}`, `{"jsonrpc":"2.0","method":"notifications/initialized"}`, fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list_person_attributes","arguments":{"person_id":%d,"slug":"metadata"}}}`, person)} {
		msg, err := jsonrpc.DecodeMessage([]byte(raw))
		require.NoError(err)
		require.NoError(conn.Write(ctx, msg))
		if strings.Contains(raw, `"id":`) {
			reply, err := conn.Read(ctx)
			require.NoError(err)
			encoded, err := jsonrpc.EncodeMessage(reply)
			require.NoError(err)
			response = string(encoded)
		}
	}
	assert.Contains(response, `"json":1e400`)
}

func TestMCPListAndClearAttributeWithLargeSiblings(t *testing.T) {
	b, st, person := recordAttributesFixture(t)
	created := attributeOperation(t, b, "create_attribute_definition", map[string]any{"definition": map[string]any{"slug": "large_multi", "label": "Large multi", "value_type": "json", "field_type": "json", "cardinality": "multi"}})
	require.False(t, created.IsError)
	large := `"` + strings.Repeat("x", 600<<10) + `"`
	for _, value := range []string{large, large, `"small"`} {
		_, err := st.SetPersonAttributeValueContext(t.Context(), store.PersonAttributeValueInput{PersonID: person, DefinitionSlug: "large_multi", Value: store.AttributeValue{Type: store.AttributeValueJSON, JSON: jsontext.Value(value)}, Source: store.ProvenanceUser})
		require.NoError(t, err)
	}
	session := attributeSession(t, b, nil, &sdkmcp.ClientOptions{ElicitationHandler: func(_ context.Context, _ *sdkmcp.ElicitRequest) (*sdkmcp.ElicitResult, error) {
		return attributeAccept(), nil
	}}, "2025-06-18")
	listed, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "list_person_attributes", Arguments: map[string]any{"person_id": person, "slug": "large_multi", "ordinal": 2}})
	require.NoError(t, err)
	require.False(t, listed.IsError, "%v", listed.Content)
	var page generated.PersonAttributesResponse
	require.NoError(t, json.Unmarshal([]byte(mcpDraftResultText(t, listed)), &page))
	require.Len(t, page.Attributes, 1)
	require.Len(t, page.Attributes[0].Current, 1)
	selected := page.Attributes[0].Current[0]
	require.Equal(t, `"small"`, string(selected.Value.JSON))
	result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "clear_person_attribute", Arguments: map[string]any{"person_id": person, "slug": "large_multi", "ordinal": selected.Ordinal, "expected_value_id": selected.ID}})
	require.NoError(t, err)
	require.False(t, result.IsError, "%v", result.Content)
	remaining := attributeValues(t, st, person, "large_multi")
	require.Len(t, remaining, 2)
	assert.Equal(t, large, string(remaining[0].Value.JSON))
	assert.Equal(t, large, string(remaining[1].Value.JSON))
}
