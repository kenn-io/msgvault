package cmd

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	mcpserver "go.kenn.io/msgvault/internal/mcp"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/pkg/client/generated"
)

func TestMCPRelationshipTypeMutationPreservesEmptyAndRevision(t *testing.T) {
	st := testutil.NewTestStore(t)
	backend := sourceOperationFixture(t, api.NewServerWithOptions(api.ServerOptions{Config: &config.Config{}, Store: &storeAPIAdapter{store: st}, Logger: slog.New(slog.DiscardHandler)}))
	created, err := backend.ExecuteOperation(t.Context(), "create_relationship_type", map[string]any{"slug": "mentor", "forward_label": "mentor", "reverse_label": "mentee", "description": "initial"})
	require.NoError(t, err)
	record := operationOutput[mcpserver.RelationshipTypeRecord](t, created)
	require.NotEmpty(t, record.ETag)
	updated, err := backend.ExecuteOperation(t.Context(), "update_relationship_type", map[string]any{"id": record.RelationshipType.ID, "etag": record.ETag, "description": ""})
	require.NoError(t, err)
	changed := operationOutput[mcpserver.RelationshipTypeRecord](t, updated)
	assert.Nil(t, changed.RelationshipType.Description)
	stale, err := backend.ExecuteOperation(t.Context(), "delete_relationship_type", map[string]any{"id": record.RelationshipType.ID, "etag": record.ETag})
	require.NoError(t, err)
	assert.True(t, stale.IsError)
	deleted, err := backend.ExecuteOperation(t.Context(), "delete_relationship_type", map[string]any{"id": record.RelationshipType.ID, "etag": changed.ETag})
	require.NoError(t, err)
	assert.False(t, deleted.IsError)
}

func TestMCPRelationshipRecordPresenceAndDirection(t *testing.T) {
	st := testutil.NewTestStore(t)
	first, err := st.EnsureParticipant("first@example.com", "First Example", "example.com")
	require.NoError(t, err)
	second, err := st.EnsureParticipant("second@example.com", "Second Example", "example.com")
	require.NoError(t, err)
	source, _, err := st.CreatePersonFromParticipant(first)
	require.NoError(t, err)
	target, _, err := st.CreatePersonFromParticipant(second)
	require.NoError(t, err)
	backend := sourceOperationFixture(t, api.NewServerWithOptions(api.ServerOptions{Config: &config.Config{}, Store: &storeAPIAdapter{store: st}, Logger: slog.New(slog.DiscardHandler)}))
	result, err := backend.ExecuteOperation(t.Context(), "create_person_relationship", map[string]any{"source_person_id": source.ID, "target_person_id": target.ID, "relationship_type_slug": "parent", "notes": "synthetic"})
	require.NoError(t, err)
	created := operationOutput[mcpserver.PersonRelationshipRecord](t, result)
	require.NotNil(t, created.Relationship.Notes)
	listed, err := backend.ExecuteOperation(t.Context(), "list_person_relationships", map[string]any{"person_id": target.ID})
	require.NoError(t, err)
	views := relationshipListOutput[generated.PersonRelationshipsResponse](t, listed)
	require.Len(t, views.Relationships, 1)
	assert.Equal(t, "incoming", views.Relationships[0].Direction)
	invalid, err := backend.ExecuteOperation(t.Context(), "update_person_relationship", map[string]any{"id": created.Relationship.ID, "etag": created.ETag, "end_date": " "})
	require.NoError(t, err)
	require.True(t, invalid.IsError)
	assert.Equal(t, "bad_request", operationOutputError(t, invalid))
	ended, err := backend.ExecuteOperation(t.Context(), "update_person_relationship", map[string]any{"id": created.Relationship.ID, "etag": created.ETag, "end_date": "2020"})
	require.NoError(t, err)
	changed := operationOutput[mcpserver.PersonRelationshipRecord](t, ended)
	require.NotNil(t, changed.Relationship.Notes)
	assert.Equal(t, "synthetic", *changed.Relationship.Notes)
	cleared, err := backend.ExecuteOperation(t.Context(), "update_person_relationship", map[string]any{"id": changed.Relationship.ID, "etag": changed.ETag, "notes": nil})
	require.NoError(t, err)
	current := operationOutput[mcpserver.PersonRelationshipRecord](t, cleared)
	assert.Nil(t, current.Relationship.Notes)
	_, err = backend.OperationDisclosure(t.Context(), "delete_person_relationship", map[string]any{"id": current.Relationship.ID, "etag": created.ETag})
	var refusal *mcpserver.OperationRefusalError
	require.ErrorAs(t, err, &refusal)
	assert.Equal(t, "relationship_revision_conflict", refusal.Code)
	disclosure, err := backend.OperationDisclosure(t.Context(), "delete_person_relationship", map[string]any{"id": current.Relationship.ID, "etag": current.ETag})
	require.NoError(t, err)
	var disclosed struct {
		Relationship relationshipParties                `json:"relationship"`
		Current      mcpserver.PersonRelationshipRecord `json:"current"`
	}
	require.NoError(t, json.Unmarshal([]byte(disclosure), &disclosed))
	assert.Equal(t, current, disclosed.Current)
	assert.Equal(t, relationshipParty{PersonID: source.ID, VCardUID: source.VCardUID, Name: "First Example", Role: "parent"}, disclosed.Relationship.Source)
	assert.Equal(t, relationshipParty{PersonID: target.ID, VCardUID: target.VCardUID, Name: "Second Example", Role: "child"}, disclosed.Relationship.Target)
	assert.Equal(t, fmt.Sprintf("First Example (person %d) is the parent of Second Example (person %d)", source.ID, target.ID), disclosed.Relationship.Statement)
	createDisclosure, err := backend.OperationDisclosure(t.Context(), "create_person_relationship", map[string]any{"source_person_id": target.ID, "target_person_id": source.ID, "relationship_type_slug": "parent"})
	require.NoError(t, err)
	assert.Contains(t, createDisclosure, fmt.Sprintf("Second Example (person %d) is the parent of First Example (person %d)", target.ID, source.ID))
	_, err = backend.OperationDisclosure(t.Context(), "create_person_relationship", map[string]any{"source_person_id": target.ID, "target_person_id": source.ID, "relationship_type_slug": "missing"})
	require.ErrorAs(t, err, &refusal)
	assert.Equal(t, "relationship_type_not_found", refusal.Code)
	deleted, err := backend.ExecuteOperation(t.Context(), "delete_person_relationship", map[string]any{"id": current.Relationship.ID, "etag": current.ETag})
	require.NoError(t, err)
	assert.False(t, deleted.IsError)
	_, err = backend.OperationDisclosure(t.Context(), "delete_person_relationship", map[string]any{"id": current.Relationship.ID, "etag": current.ETag})
	require.ErrorAs(t, err, &refusal)
	assert.Equal(t, "person_relationship_not_found", refusal.Code)
	person, err := st.GetPerson(target.ID)
	require.NoError(t, err)
	ref, uid := "example-ref", "example-uid"
	imported, err := st.ResolveRelatedValueContext(t.Context(), store.RelatedImport{PersonID: source.ID, RawValue: person.VCardUID, RawType: "agent", ValueKind: store.RelatedValueKindText, Source: store.ProvenanceVCardImport, SourceRef: &ref, SourceResourceUID: &uid, Actor: "system"})
	require.NoError(t, err)
	require.NotNil(t, imported.Relationship)
	require.NotNil(t, imported.Relationship.SourceRef)
	require.NotNil(t, imported.Relationship.SourceResourceUID)
	got, err := backend.ExecuteOperation(t.Context(), "get_person_relationship_record", map[string]any{"id": imported.Relationship.ID})
	require.NoError(t, err)
	importedRecord := operationOutput[mcpserver.PersonRelationshipRecord](t, got)
	assert.Nil(t, importedRecord.Relationship.SourceRef)
	assert.Nil(t, importedRecord.Relationship.SourceResourceUID)
	listed, err = backend.ExecuteOperation(t.Context(), "list_person_relationships", map[string]any{"person_id": source.ID, "include_ended": true})
	require.NoError(t, err)
	views = relationshipListOutput[generated.PersonRelationshipsResponse](t, listed)
	require.Len(t, views.Relationships, 1)
	assert.Equal(t, imported.Relationship.ID, views.Relationships[0].Relationship.ID)
	assert.Nil(t, views.Relationships[0].Relationship.SourceRef)
	assert.Nil(t, views.Relationships[0].Relationship.SourceResourceUID)
	disclosure, err = backend.OperationDisclosure(t.Context(), "delete_person_relationship", map[string]any{"id": imported.Relationship.ID, "etag": importedRecord.ETag})
	require.NoError(t, err)
	assert.NotContains(t, disclosure, "source_ref")
	assert.NotContains(t, disclosure, "source_resource_uid")
}

func TestMCPRelationshipCreateConfirmationMatchesStoredInverse(t *testing.T) {
	st := testutil.NewTestStore(t)
	first, err := st.EnsureParticipant("first@example.com", "First Example", "example.com")
	require.NoError(t, err)
	second, err := st.EnsureParticipant("second@example.com", "Second Example", "example.com")
	require.NoError(t, err)
	child, _, err := st.CreatePersonFromParticipant(first)
	require.NoError(t, err)
	guardian, _, err := st.CreatePersonFromParticipant(second)
	require.NoError(t, err)
	parent, err := st.GetRelationshipTypeBySlugContext(t.Context(), "parent")
	require.NoError(t, err)
	forward, reverse := "guardian", "ward"
	_, err = st.UpdateRelationshipTypeContext(t.Context(), parent.ID, parent.Revision, store.RelationshipTypeUpdate{ForwardLabel: &forward, ReverseLabel: &reverse})
	require.NoError(t, err)
	backend := sourceOperationFixture(t, api.NewServerWithOptions(api.ServerOptions{Config: &config.Config{}, Store: &storeAPIAdapter{store: st}, Logger: slog.New(slog.DiscardHandler)}))
	args := map[string]any{"source_person_id": child.ID, "target_person_id": guardian.ID, "relationship_type_slug": "child"}
	disclosure, err := backend.OperationDisclosure(t.Context(), "create_person_relationship", args)
	require.NoError(t, err)
	var disclosed struct {
		Relationship relationshipParties `json:"relationship"`
	}
	require.NoError(t, json.Unmarshal([]byte(disclosure), &disclosed))
	assert.Equal(t, fmt.Sprintf("Second Example (person %d) is the guardian of First Example (person %d)", guardian.ID, child.ID), disclosed.Relationship.Statement)
	result, err := backend.ExecuteOperation(t.Context(), "create_person_relationship", args)
	require.NoError(t, err)
	created := operationOutput[mcpserver.PersonRelationshipRecord](t, result)
	assert.Equal(t, disclosed.Relationship.Source.PersonID, created.Relationship.SourcePersonID)
	assert.Equal(t, disclosed.Relationship.Target.PersonID, created.Relationship.TargetPersonID)
	assert.Equal(t, disclosed.Relationship.Source.Role, created.Relationship.ForwardLabel)
	assert.Equal(t, disclosed.Relationship.Target.Role, created.Relationship.ReverseLabel)
}

func TestMCPRelationshipSDKConfirmationAndNativeGuard(t *testing.T) {
	st := testutil.NewTestStore(t)
	backend := sourceOperationFixture(t, api.NewServerWithOptions(api.ServerOptions{Config: &config.Config{}, Store: &storeAPIAdapter{store: st}, Logger: slog.New(slog.DiscardHandler)}))
	approvals := 0
	session := operationMCPSession(t, backend, []mcpserver.OperationFamily{mcpserver.OperationFamilyRelationshipRecords}, &sdkmcp.ClientOptions{ElicitationHandler: func(_ context.Context, request *sdkmcp.ElicitRequest) (*sdkmcp.ElicitResult, error) {
		approvals++
		assert.Contains(t, request.Params.Message, "create_relationship_type")
		return &sdkmcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}, nil
	}})
	result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "create_relationship_type", Arguments: map[string]any{"slug": "colleague-custom", "forward_label": "colleague", "reverse_label": "colleague", "is_symmetric": true}})
	require.NoError(t, err)
	require.False(t, result.IsError)
	assert.Equal(t, 1, approvals)
	types, err := st.ListRelationshipTypesContext(t.Context())
	require.NoError(t, err)
	found := false
	for _, typ := range types {
		if typ.Slug == "colleague-custom" {
			found = true
		}
	}
	assert.True(t, found)
}

func TestMCPRelationshipNetworkReviewsAndRefusalCodes(t *testing.T) {
	st := testutil.NewTestStore(t)
	first, err := st.EnsureParticipant("network-a@example.com", "Example A", "example.com")
	require.NoError(t, err)
	second, err := st.EnsureParticipant("network-b@example.com", "Example B", "example.com")
	require.NoError(t, err)
	a, _, err := st.CreatePersonFromParticipant(first)
	require.NoError(t, err)
	b, _, err := st.CreatePersonFromParticipant(second)
	require.NoError(t, err)
	backend := sourceOperationFixture(t, api.NewServerWithOptions(api.ServerOptions{Config: &config.Config{}, Store: &storeAPIAdapter{store: st}, Logger: slog.New(slog.DiscardHandler)}))
	edge, err := backend.ExecuteOperation(t.Context(), "create_person_relationship", map[string]any{"source_person_id": a.ID, "target_person_id": b.ID, "relationship_type_slug": "parent"})
	require.NoError(t, err)
	require.False(t, edge.IsError)
	graphResult, err := backend.ExecuteOperation(t.Context(), "get_person_network", map[string]any{"person_id": a.ID, "depth": 1})
	require.NoError(t, err)
	graph := operationOutput[generated.PersonNetwork](t, graphResult)
	assert.Equal(t, a.ID, graph.RootPersonID)
	assert.NotEmpty(t, graph.Edges)
	sourceRef, sourceUID := "example-ref", "example-uid"
	_, err = st.ResolveRelatedValueContext(t.Context(), store.RelatedImport{PersonID: a.ID, RawValue: "Unknown Example", RawType: "friend", ValueKind: store.RelatedValueKindText, Source: store.ProvenanceVCardImport, SourceRef: &sourceRef, SourceResourceUID: &sourceUID, VCardIdentity: store.VCardIdentity{Property: "RELATED"}, Actor: "system"})
	require.NoError(t, err)
	reviewsResult, err := backend.ExecuteOperation(t.Context(), "list_person_relationship_reviews", map[string]any{"person_id": a.ID, "status": "pending"})
	require.NoError(t, err)
	reviews := relationshipListOutput[generated.RelationshipReviewsResponse](t, reviewsResult)
	require.Len(t, reviews.Reviews, 1)
	assert.Equal(t, "Unknown Example", reviews.Reviews[0].RawRelatedValue)
	assert.Nil(t, reviews.Reviews[0].SourceRef)
	assert.Nil(t, reviews.Reviews[0].SourceResourceUID)
	invalidStatus, err := backend.ExecuteOperation(t.Context(), "list_person_relationship_reviews", map[string]any{"status": "pendng"})
	require.NoError(t, err)
	require.True(t, invalidStatus.IsError)
	assert.Equal(t, "invalid_status", operationOutputError(t, invalidStatus))
	absentType, err := backend.ExecuteOperation(t.Context(), "get_relationship_type", map[string]any{"id": int64(999999)})
	require.NoError(t, err)
	require.True(t, absentType.IsError)
	assert.Equal(t, "relationship_type_not_found", operationOutputError(t, absentType))
	typesResult, err := backend.ExecuteOperation(t.Context(), "list_relationship_types", nil)
	require.NoError(t, err)
	types := relationshipListOutput[generated.RelationshipTypesResponse](t, typesResult)
	var seed int64
	for _, typ := range types.RelationshipTypes {
		if typ.Slug == "parent" {
			seed = typ.ID
		}
	}
	require.Positive(t, seed)
	typeResult, err := backend.ExecuteOperation(t.Context(), "get_relationship_type", map[string]any{"id": seed})
	require.NoError(t, err)
	seedType := operationOutput[mcpserver.RelationshipTypeRecord](t, typeResult)
	rejected, err := backend.ExecuteOperation(t.Context(), "delete_relationship_type", map[string]any{"id": seed, "etag": seedType.ETag})
	require.NoError(t, err)
	require.True(t, rejected.IsError)
	assert.Equal(t, "relationship_type_not_deletable", operationOutputError(t, rejected))
	typeResult, err = backend.ExecuteOperation(t.Context(), "create_relationship_type", map[string]any{"slug": "advisor", "forward_label": "advisor", "reverse_label": "advisee"})
	require.NoError(t, err)
	typ := operationOutput[mcpserver.RelationshipTypeRecord](t, typeResult)
	edge, err = backend.ExecuteOperation(t.Context(), "create_person_relationship", map[string]any{"source_person_id": a.ID, "target_person_id": b.ID, "relationship_type_slug": "advisor"})
	require.NoError(t, err)
	require.False(t, edge.IsError)
	rejected, err = backend.ExecuteOperation(t.Context(), "delete_relationship_type", map[string]any{"id": typ.RelationshipType.ID, "etag": typ.ETag})
	require.NoError(t, err)
	require.True(t, rejected.IsError)
	assert.Equal(t, "relationship_type_in_use", operationOutputError(t, rejected))
	gate := api.NewSerialOperationGate()
	gate.StartDrain()
	busy := sourceOperationFixture(t, api.NewServerWithOptions(api.ServerOptions{Config: &config.Config{}, Store: &storeAPIAdapter{store: st}, OperationGate: gate, Logger: slog.New(slog.DiscardHandler)}))
	rejected, err = busy.ExecuteOperation(t.Context(), "create_relationship_type", map[string]any{"slug": "busy", "forward_label": "busy", "reverse_label": "busy"})
	require.NoError(t, err)
	assert.Equal(t, "server_busy", operationOutputError(t, rejected))
	assertLoopRefusal(t, rejected, "server_busy", false)
}

func operationOutputError(t *testing.T, result *mcpserver.OperationResult) string {
	t.Helper()
	data, err := json.Marshal(result.Output)
	require.NoError(t, err)
	var value struct {
		Error string `json:"error"`
	}
	require.NoError(t, json.Unmarshal(data, &value))
	return value.Error
}

func TestMCPRelationshipWriteRefusesInvalidPresence(t *testing.T) {
	st := testutil.NewTestStore(t)
	backend := sourceOperationFixture(t, api.NewServerWithOptions(api.ServerOptions{Config: &config.Config{}, Store: &storeAPIAdapter{store: st}, Logger: slog.New(slog.DiscardHandler)}))
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"update_person_relationship", map[string]any{"id": 1, "etag": "tag"}},
		{"get_person_network", map[string]any{"person_id": 1, "depth": 4}},
	} {
		result, err := backend.ExecuteOperation(t.Context(), tc.name, tc.args)
		require.NoError(t, err)
		require.True(t, result.IsError)
		assert.Equal(t, "invalid_arguments", operationOutputError(t, result))
	}
}

func TestMCPRelationshipCapabilityRequiresEveryPatchProperty(t *testing.T) {
	st := testutil.NewTestStore(t)
	backend := sourceOperationFixture(t, api.NewServerWithOptions(api.ServerOptions{Config: &config.Config{}, Store: &storeAPIAdapter{store: st}, Logger: slog.New(slog.DiscardHandler)}))
	assert.Contains(t, backend.capabilities(), "create_relationship_type")
	assert.Contains(t, backend.capabilities(), "update_person_relationship")
	caps, err := backend.client.MCPCapabilities(t.Context())
	require.NoError(t, err)
	for i := range caps.Routes {
		if caps.Routes[i].OperationID == "patchPersonRelationship" {
			caps.Routes[i].RequestProperties = []string{"end_date"}
		}
	}
	limited := newDaemonMCPOperations(backend.client, caps)
	assert.NotContains(t, limited.capabilities(), "update_person_relationship")
	assert.Contains(t, limited.capabilities(), "get_person_relationship_record")
	assert.Contains(t, limited.capabilities(), "delete_person_relationship")
}

func TestMCPRelationshipReadChunksOversizedAndRefusesRawErrors(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/relationship-types" {
			_, _ = io.WriteString(w, `{"relationship_types":[{"slug":"synthetic","description":"`+strings.Repeat("x", 1<<20+1)+`"}]}`)
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"error":"private-secret"}`)
	}))
	t.Cleanup(server.Close)
	client, err := daemonclient.New(daemonclient.Config{URL: server.URL, AllowInsecure: true})
	require.NoError(t, err)
	backend := newDaemonMCPOperations(client, nil)
	result, handled, err := backend.executeRelationshipRead(t.Context(), "list_relationship_types", nil)
	require.NoError(t, err)
	require.True(t, handled)
	require.False(t, result.IsError, "lists over 1 MiB are returned for chunking")
	assert.Greater(t, len(result.Data), 1<<20)
	result, handled, err = backend.executeRelationshipRead(t.Context(), "get_relationship_type", map[string]any{"id": 1})
	require.NoError(t, err)
	require.True(t, handled)
	require.True(t, result.IsError)
	assert.Equal(t, "operation_refused", operationOutputError(t, result))
}

func relationshipListOutput[T any](t *testing.T, result *mcpserver.OperationResult) T {
	t.Helper()
	require.NotNil(t, result)
	require.False(t, result.IsError)
	var output T
	require.NoError(t, json.Unmarshal(result.Data, &output))
	return output
}

func TestMCPRelationshipListsOverOneMiBArriveInChunks(t *testing.T) {
	assertions, requirements := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	owner, err := st.EnsureParticipant("owner@example.com", "Owner Example", "example.com")
	requirements.NoError(err)
	root, _, err := st.CreatePersonFromParticipant(owner)
	requirements.NoError(err)
	// JSON writes this control character as six bytes, so a few 4 KiB notes
	// exceed the 1 MiB inline response limit.
	notes := strings.Repeat("\x01", 4096)
	const count = 50
	for i := range count {
		participant, err := st.EnsureParticipant(fmt.Sprintf("friend-%d@example.com", i), fmt.Sprintf("Friend %d", i), "example.com")
		requirements.NoError(err)
		friend, _, err := st.CreatePersonFromParticipant(participant)
		requirements.NoError(err)
		_, err = st.AddPersonRelationshipContext(t.Context(), store.PersonRelationshipInput{SourcePersonID: root.ID, TargetPersonID: friend.ID, TypeSlug: "colleague", Notes: &notes, Source: store.ProvenanceUser, Actor: "user"})
		requirements.NoError(err)
	}
	backend := sourceOperationFixture(t, api.NewServerWithOptions(api.ServerOptions{Config: &config.Config{}, Store: &storeAPIAdapter{store: st}, Logger: slog.New(slog.DiscardHandler)}))
	session := loopOperationMCPSession(t, backend, nil, nil)
	var assembled bytes.Buffer
	args := map[string]any{"person_id": root.ID}
	for {
		result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "list_person_relationships", Arguments: args})
		requirements.NoError(err)
		chunk := loopToolOutput[mcpserver.RelationshipList[generated.PersonRelationshipsResponse]](t, result)
		assertions.Nil(chunk.List)
		requirements.NotNil(chunk.DataBase64)
		decoded, err := base64.StdEncoding.DecodeString(*chunk.DataBase64)
		requirements.NoError(err)
		_, err = assembled.Write(decoded)
		requirements.NoError(err)
		requirements.NotNil(chunk.Complete)
		if *chunk.Complete {
			break
		}
		args = map[string]any{"person_id": root.ID, "offset": *chunk.Offset + *chunk.Length, "sha256": *chunk.SHA256}
	}
	var listed generated.PersonRelationshipsResponse
	requirements.NoError(json.Unmarshal(assembled.Bytes(), &listed))
	assertions.Len(listed.Relationships, count)

	small, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "list_relationship_types", Arguments: map[string]any{}})
	requirements.NoError(err)
	types := loopToolOutput[mcpserver.RelationshipList[generated.RelationshipTypesResponse]](t, small)
	requirements.NotNil(types.List, "lists under 1 MiB stay inline")
	assertions.NotEmpty(types.List.RelationshipTypes)
}

func TestMCPRelationshipCreateConfirmationReadsLargeTypeCatalog(t *testing.T) {
	st := testutil.NewTestStore(t)
	first, err := st.EnsureParticipant("first@example.com", "First Example", "example.com")
	require.NoError(t, err)
	second, err := st.EnsureParticipant("second@example.com", "Second Example", "example.com")
	require.NoError(t, err)
	source, _, err := st.CreatePersonFromParticipant(first)
	require.NoError(t, err)
	target, _, err := st.CreatePersonFromParticipant(second)
	require.NoError(t, err)
	backend := sourceOperationFixture(t, api.NewServerWithOptions(api.ServerOptions{Config: &config.Config{}, Store: &storeAPIAdapter{store: st}, Logger: slog.New(slog.DiscardHandler)}))
	// Two custom types with 600 KiB descriptions push the catalog past the
	// 1 MiB inline limit.
	description := strings.Repeat("d", 600<<10)
	for _, slug := range []string{"mentor", "sponsor"} {
		created, err := backend.ExecuteOperation(t.Context(), "create_relationship_type", map[string]any{"slug": slug, "forward_label": slug, "reverse_label": slug + "-of", "description": description})
		require.NoError(t, err)
		require.False(t, created.IsError)
	}
	disclosure, err := backend.OperationDisclosure(t.Context(), "create_person_relationship", map[string]any{"source_person_id": source.ID, "target_person_id": target.ID, "relationship_type_slug": "parent"})
	require.NoError(t, err)
	assert.Contains(t, disclosure, fmt.Sprintf("First Example (person %d) is the parent of Second Example (person %d)", source.ID, target.ID))
}
