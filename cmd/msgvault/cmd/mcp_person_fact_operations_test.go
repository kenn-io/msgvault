package cmd

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	mcpserver "go.kenn.io/msgvault/internal/mcp"
	"go.kenn.io/msgvault/internal/personfacts"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/pkg/client/generated"
)

func factFixture(t *testing.T, observe ...func(*http.Request)) (*daemonMCPOperations, *store.Store, int64, personfacts.TargetDescriptor) {
	t.Helper()
	st := testutil.NewSQLiteTestStore(t)
	participant, err := st.EnsureParticipant("facts@example.test", "Synthetic Person", "example.test")
	require.NoError(t, err)
	person, _, err := st.CreatePersonFromParticipant(participant)
	require.NoError(t, err)
	_, err = st.SetPersonTrackingContext(t.Context(), person.ID, true)
	require.NoError(t, err)
	catalog, err := st.BuildPersonFactCatalogContext(t.Context(), true)
	require.NoError(t, err)
	var target personfacts.TargetDescriptor
	for _, item := range catalog.Targets {
		if item.Slug == store.AttributeSlugPrimaryChannel {
			target = item
		}
	}
	require.NotEmpty(t, target.Key)
	return factBackend(t, st, observe...), st, person.ID, target
}

func factBackend(t *testing.T, st *store.Store, observe ...func(*http.Request)) *daemonMCPOperations {
	t.Helper()
	cfg := config.NewDefaultConfig()
	cfg.Data.DataDir = t.TempDir()
	fixture := api.NewServerWithOptions(api.ServerOptions{Config: cfg, Store: &storeAPIAdapter{store: st}, Logger: slog.New(slog.DiscardHandler)})
	if len(observe) == 0 {
		return sourceOperationFixture(t, fixture)
	}
	return sourceOperationHandlerFixture(t, fixture, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { observe[0](r); fixture.Router().ServeHTTP(w, r) }))
}

func TestPersonFactDisclosureAndPin(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	pinQuery := make(chan string, 1)
	backend, st, id, _ := factFixture(t, func(r *http.Request) {
		if r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/fact-pins/") {
			select {
			case pinQuery <- r.URL.Query().Get("visible_only"):
			default:
			}
		}
	})
	target := personfacts.TargetRef{Kind: personfacts.TargetEmployment, Key: "system:employment"}
	args := map[string]any{"person_id": id, "kind": string(target.Kind), "key": target.Key, "pinned": true}
	disclosure, err := backend.OperationDisclosure(t.Context(), "set_person_fact_pin", args)
	requirements.NoError(err)
	assertions.Contains(disclosure, `"pinned":true`)
	assertions.Contains(disclosure, "may change profile and vCard projections")
	disclosure, err = backend.OperationDisclosure(t.Context(), "set_person_tracking", map[string]any{"person_id": id, "tracked": false})
	requirements.NoError(err)
	assertions.Contains(disclosure, `"tracked":false`)
	assertions.Contains(disclosure, "removes queued sweep work")
	assertions.Contains(disclosure, "pending enrichment")
	disclosure, err = backend.OperationDisclosure(t.Context(), "set_person_tracking", map[string]any{"person_id": id, "tracked": true})
	requirements.NoError(err)
	assertions.Contains(disclosure, "configured sweep model")
	assertions.Contains(disclosure, "external enrichment")
	result, err := backend.ExecuteOperation(t.Context(), "set_person_fact_pin", args)
	requirements.NoError(err)
	requirements.False(result.IsError)
	select {
	case value := <-pinQuery:
		assertions.Equal("true", value)
	default:
		assertions.Fail("pin request was not sent")
	}
	pins, err := st.ListPersonFactPinsContext(t.Context(), id)
	requirements.NoError(err)
	assertions.True(slices.ContainsFunc(pins, func(pin personfacts.PinState) bool {
		return pin.Target.Kind == target.Kind && pin.Target.Key == target.Key && pin.Pinned
	}))
	args["pinned"] = false
	result, err = backend.ExecuteOperation(t.Context(), "set_person_fact_pin", args)
	requirements.NoError(err)
	requirements.False(result.IsError)
	pins, err = st.ListPersonFactPinsContext(t.Context(), id)
	requirements.NoError(err)
	assertions.False(slices.ContainsFunc(pins, func(pin personfacts.PinState) bool {
		return pin.Target.Kind == target.Kind && pin.Target.Key == target.Key && pin.Pinned
	}))
	for _, tracked := range []bool{false, true} {
		result, err := backend.ExecuteOperation(t.Context(), "set_person_tracking", map[string]any{"person_id": id, "tracked": tracked})
		requirements.NoError(err)
		requirements.False(result.IsError)
		state, err := st.GetPersonTrackingContext(t.Context(), id)
		requirements.NoError(err)
		assertions.Equal(tracked, state.Tracked)
	}
}

func TestPersonFactRefusals(t *testing.T) {
	requirements := require.New(t)
	backend, st, id, target := factFixture(t)
	_, err := st.SetPersonTrackingContext(t.Context(), id, false)
	requirements.NoError(err)
	for _, tc := range []struct {
		name, operation string
		args            map[string]any
		want            string
	}{
		{"untracked pin", "set_person_fact_pin", map[string]any{"person_id": id, "kind": string(target.Kind), "key": target.Key, "pinned": true}, `{"error":"person_fact_conflict","operation_may_have_completed":false}`},
		{"include requires target", "list_person_fact_claims", map[string]any{"person_id": id, "include_evidence": true}, `{"error":"invalid_arguments","operation_may_have_completed":false}`},
		{"invalid claims target", "list_person_fact_claims", map[string]any{"person_id": id, "target": "invalid"}, `{"error":"invalid_target","operation_may_have_completed":false}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requirements := require.New(t)
			result, err := backend.ExecuteOperation(t.Context(), tc.operation, tc.args)
			requirements.NoError(err)
			requirements.True(result.IsError)
			data, err := json.Marshal(result.Output)
			requirements.NoError(err)
			assert.JSONEq(t, tc.want, string(data))
		})
	}
}

func TestPersonFactClaimsExcludeSensitiveContent(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	var st *store.Store
	var definition *store.AttributeDefinition
	var changeOnClaims atomic.Bool
	evidenceQuery := make(chan string, 1)
	changed := make(chan error, 1)
	backend, fixtureStore, id, publicTarget := factFixture(t, func(r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/fact-evidence") {
			select {
			case evidenceQuery <- r.URL.Query().Get("visible_only"):
			default:
			}
		}
		if strings.HasSuffix(r.URL.Path, "/fact-claims") && changeOnClaims.CompareAndSwap(true, false) {
			_, err := st.UpdateAttributeDefinitionContext(r.Context(), definition.ID, definition.Revision, store.AttributeDefinitionUpdate{IsSensitive: new(true)})
			changed <- err
		}
	})
	st = fixtureStore
	definition, err := st.CreateAttributeDefinitionContext(t.Context(), store.AttributeDefinitionInput{UniversalID: "test-retired", ObjectType: store.AttributeObjectPerson, Slug: "retired_fixture", Label: "Retired fixture", Description: new("A synthetic fact"), ValueType: store.AttributeValueText, FieldType: store.AttributeFieldText, Cardinality: store.AttributeCardinalitySingle, Ownership: store.AttributeOwnershipUser, APIMutable: true, IsDeletable: true})
	requirements.NoError(err)
	catalog, err := st.BuildPersonFactCatalogContext(t.Context(), true)
	requirements.NoError(err)
	var sensitiveTarget, retiredTarget personfacts.TargetDescriptor
	for _, target := range catalog.Targets {
		if target.Slug == store.AttributeSlugReligion {
			sensitiveTarget = target
		}
		if target.Slug == "retired_fixture" {
			retiredTarget = target
		}
	}
	requirements.True(sensitiveTarget.Sensitive)
	requirements.NotEmpty(retiredTarget.Key)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	sensitiveEvidence := personfacts.EvidenceInput{PersonID: id, SourceClass: personfacts.EvidencePublic, Directness: personfacts.DirectSelf, Authority: personfacts.AuthorityAuthoritative, SourceURL: "https://example.test/sensitive", SubjectPersonID: &id, SubjectRef: "synthetic", Excerpt: "Fixture evidence", SourceVersion: "v1", EventTime: now, RecordedTime: now, IdentityScore: 990}
	retiredEvidence := sensitiveEvidence
	retiredEvidence.SourceURL = "https://example.test/retired"
	additionalEvidence := sensitiveEvidence
	additionalEvidence.SourceURL = "https://example.test/public-extra"
	_, err = st.ApplyPersonFactGenerationContext(t.Context(), personfacts.GenerationInput{
		PersonID: id, SourceCursors: []personfacts.SourceCursor{{Lane: "fixture", Start: "start", End: "end"}},
		ProgramID: "fixture", ProgramVersion: "v1", ProgramFingerprint: strings.Repeat("a", 64), CatalogFingerprint: "fixture", Provider: "fixture", ProviderVersion: "v1", Model: "fixture", ModelVersion: "v1", ResolvedAt: now,
		Policy: personfacts.PolicyContext{AllowSensitive: true, ProviderPolicyFingerprint: "fixture"},
		Claims: []personfacts.ProposedClaim{
			{Target: publicTarget, Relation: personfacts.RelationSupport, SubmittedValue: jsontext.Value(`"chat"`), Origin: personfacts.OriginExtraction, Confidence: personfacts.ConfidenceInputs{ReportedScore: 900}, Evidence: []personfacts.EvidenceInput{{PersonID: id, SourceClass: personfacts.EvidencePublic, Directness: personfacts.DirectSelf, Authority: personfacts.AuthorityAuthoritative, SourceURL: "https://example.test/public", SubjectPersonID: &id, SubjectRef: "synthetic", Excerpt: "Fixture evidence", SourceVersion: "v1", EventTime: now, RecordedTime: now, IdentityScore: 990}, additionalEvidence, sensitiveEvidence}},
			{Target: sensitiveTarget, Relation: personfacts.RelationSupport, SubmittedValue: jsontext.Value(`"Sensitive fixture belief"`), Origin: personfacts.OriginExtraction, Confidence: personfacts.ConfidenceInputs{ReportedScore: 900}, Evidence: []personfacts.EvidenceInput{sensitiveEvidence}},
			{Target: retiredTarget, Relation: personfacts.RelationSupport, SubmittedValue: jsontext.Value(`"retired"`), Origin: personfacts.OriginExtraction, Confidence: personfacts.ConfidenceInputs{ReportedScore: 900}, Evidence: []personfacts.EvidenceInput{retiredEvidence}},
		},
	}, nil)
	requirements.NoError(err)
	claims, err := st.ListPersonFactClaimsContext(t.Context(), id, personfacts.ClaimFilter{})
	requirements.NoError(err)
	var sensitiveKey, publicKey, retiredKey string
	for _, claim := range claims {
		switch claim.Target.Key {
		case sensitiveTarget.Key:
			sensitiveKey = claim.ClaimKey
		case publicTarget.Key:
			publicKey = claim.ClaimKey
		case retiredTarget.Key:
			retiredKey = claim.ClaimKey
		}
	}
	requirements.NotEmpty(sensitiveKey)
	requirements.NotEmpty(publicKey)
	requirements.NotEmpty(retiredKey)
	decisions, err := st.ListPersonFactDecisionsContext(t.Context(), id, personfacts.DecisionFilter{})
	requirements.NoError(err)
	requirements.True(slices.ContainsFunc(decisions, func(decision personfacts.Decision) bool { return decision.ClaimKey == publicKey }))
	session := operationMCPSession(t, backend, []mcpserver.OperationFamily{mcpserver.OperationFamilyPersonFacts}, &sdkmcp.ClientOptions{ElicitationHandler: func(context.Context, *sdkmcp.ElicitRequest) (*sdkmcp.ElicitResult, error) {
		return &sdkmcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}, nil
	}})

	publicRef, err := personfacts.EncodeTargetRef(personfacts.TargetRef{Kind: publicTarget.Kind, Key: publicTarget.Key, Revision: publicTarget.Revision})
	requirements.NoError(err)
	sensitiveRef, err := personfacts.EncodeTargetRef(personfacts.TargetRef{Kind: sensitiveTarget.Kind, Key: sensitiveTarget.Key, Revision: sensitiveTarget.Revision})
	requirements.NoError(err)
	changeOnClaims.Store(true)
	race, err := backend.ExecuteOperation(t.Context(), "list_person_fact_claims", map[string]any{"person_id": id})
	requirements.NoError(err)
	select {
	case err := <-changed:
		requirements.NoError(err)
	default:
		requirements.FailNow("claims request was not observed")
	}
	requirements.False(race.IsError)
	raceData, err := json.Marshal(race.Output)
	requirements.NoError(err)
	assertions.Contains(string(raceData), publicKey)
	assertions.NotContains(string(raceData), retiredKey)
	result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "list_person_fact_claims", Arguments: map[string]any{"person_id": id, "limit": 3}})
	requirements.NoError(err)
	requirements.False(result.IsError)
	data, err := json.Marshal(result.StructuredContent)
	requirements.NoError(err)
	assertions.Contains(string(data), publicKey)
	assertions.NotContains(string(data), sensitiveKey)
	var output mcpserver.PersonFactClaimsOutput
	requirements.NoError(json.Unmarshal(data, &output))
	requirements.NotNil(output.NextOffset)
	assertions.EqualValues(3, *output.NextOffset)
	result, err = session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "list_person_fact_claims", Arguments: map[string]any{"person_id": id, "target": publicRef, "include_evidence": true, "include_decisions": true, "limit": 3}})
	requirements.NoError(err)
	requirements.False(result.IsError)
	select {
	case value := <-evidenceQuery:
		assertions.Equal("true", value)
	default:
		requirements.FailNow("evidence request was not sent")
	}
	data, err = json.Marshal(result.StructuredContent)
	requirements.NoError(err)
	output = mcpserver.PersonFactClaimsOutput{}
	requirements.NoError(json.Unmarshal(data, &output))
	assertions.True(slices.ContainsFunc(output.Decisions, func(decision generated.PersonFactDecision) bool { return decision.ClaimKey == publicKey }))
	requirements.NotEmpty(output.Evidence)
	firstEvidenceID := output.Evidence[0].ID
	assertions.Nil(output.NextOffset)
	result, err = session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "list_person_fact_claims", Arguments: map[string]any{"person_id": id, "target": publicRef, "include_evidence": true, "limit": 1, "offset": 1}})
	requirements.NoError(err)
	requirements.False(result.IsError)
	data, err = json.Marshal(result.StructuredContent)
	requirements.NoError(err)
	output = mcpserver.PersonFactClaimsOutput{}
	requirements.NoError(json.Unmarshal(data, &output))
	assertions.Empty(output.Claims)
	requirements.Len(output.Evidence, 1)
	assertions.NotEqual(firstEvidenceID, output.Evidence[0].ID)
	requirements.NotNil(output.NextOffset)
	assertions.EqualValues(2, *output.NextOffset)
	result, err = session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "list_person_fact_claims", Arguments: map[string]any{"person_id": id, "target": sensitiveRef}})
	requirements.NoError(err)
	assertions.True(result.IsError)
	data, err = json.Marshal(result.StructuredContent)
	requirements.NoError(err)
	assertions.Contains(string(data), "invalid_fact_target")
}

func TestPersonFactCapabilitiesRequireExactContracts(t *testing.T) {
	requirements := require.New(t)
	backend := factBackend(t, testutil.NewSQLiteTestStore(t))
	caps, err := backend.client.MCPCapabilities(t.Context())
	requirements.NoError(err)
	assert.Contains(t, newDaemonMCPOperations(backend.client, caps).capabilities(), "set_person_fact_pin")
	assert.Contains(t, newDaemonMCPOperations(backend.client, caps).capabilities(), "list_person_fact_claims")
	for i := range caps.Routes {
		r := &caps.Routes[i]
		if r.OperationID == "listPersonFactEvidence" || r.OperationID == "setPersonFactPin" {
			r.QueryParameters = slices.DeleteFunc(r.QueryParameters, func(v string) bool { return v == "visible_only" })
		}
	}
	assert.NotContains(t, newDaemonMCPOperations(backend.client, caps).capabilities(), "list_person_fact_claims")
	assert.NotContains(t, newDaemonMCPOperations(backend.client, caps).capabilities(), "set_person_fact_pin")
}

func TestPersonFactPinBecomesSensitiveBetweenReads(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	var st *store.Store
	var definition *store.AttributeDefinition
	changed := make(chan error, 1)
	backend, fixtureStore, id, publicTarget := factFixture(t, func(r *http.Request) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/fact-pins") {
			_, err := st.UpdateAttributeDefinitionContext(r.Context(), definition.ID, definition.Revision, store.AttributeDefinitionUpdate{IsSensitive: new(true)})
			select {
			case changed <- err:
			default:
			}
		}
	})
	st = fixtureStore
	var err error
	definition, err = st.CreateAttributeDefinitionContext(t.Context(), store.AttributeDefinitionInput{UniversalID: "test-pin-sensitive-change", ObjectType: store.AttributeObjectPerson, Slug: "pin_sensitive_change", Label: "Pin sensitive change", Description: new("A synthetic fact"), ValueType: store.AttributeValueText, FieldType: store.AttributeFieldText, Cardinality: store.AttributeCardinalitySingle, Ownership: store.AttributeOwnershipUser, APIMutable: true, IsDeletable: true})
	requirements.NoError(err)
	catalog, err := st.BuildPersonFactCatalogContext(t.Context(), false)
	requirements.NoError(err)
	var target personfacts.TargetDescriptor
	for _, item := range catalog.Targets {
		if item.Key == definition.UniversalID {
			target = item
		}
	}
	requirements.NotEmpty(target.Key)
	_, err = st.SetPersonFactPinContext(t.Context(), id, personfacts.TargetRef{Kind: target.Kind, Key: target.Key, Revision: target.Revision}, true, "fixture")
	requirements.NoError(err)
	_, err = st.SetPersonFactPinContext(t.Context(), id, personfacts.TargetRef{Kind: publicTarget.Kind, Key: publicTarget.Key, Revision: publicTarget.Revision}, true, "fixture")
	requirements.NoError(err)
	result, err := backend.ExecuteOperation(t.Context(), "list_person_fact_pins", map[string]any{"person_id": id})
	requirements.NoError(err)
	select {
	case err := <-changed:
		requirements.NoError(err)
	default:
		requirements.FailNow("pins request was not observed")
	}
	output := operationOutput[generated.PersonFactPinsResponse](t, result)
	assertions.True(slices.ContainsFunc(output.Pins, func(pin generated.PinState) bool { return pin.Target.Key == publicTarget.Key && pin.Pinned }))
	assertions.False(slices.ContainsFunc(output.Pins, func(pin generated.PinState) bool { return pin.Target.Key == target.Key }), "newly sensitive pin must be omitted")
}

func TestPersonFactEvidenceReloadsWhenSharedTargetTurnsSensitive(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	var st *store.Store
	var definition *store.AttributeDefinition
	var evidenceRead, changedOnce atomic.Bool
	changed := make(chan error, 1)
	backend, fixtureStore, id, publicTarget := factFixture(t, func(r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/fact-evidence") {
			evidenceRead.Store(true)
		}
		// Turn the sharing target sensitive after the daemon filtered evidence
		// but before the final visibility read.
		if strings.HasSuffix(r.URL.Path, "/person-fact-targets") && evidenceRead.Load() && changedOnce.CompareAndSwap(false, true) {
			_, err := st.UpdateAttributeDefinitionContext(r.Context(), definition.ID, definition.Revision, store.AttributeDefinitionUpdate{IsSensitive: new(true)})
			changed <- err
		}
	})
	st = fixtureStore
	var err error
	definition, err = st.CreateAttributeDefinitionContext(t.Context(), store.AttributeDefinitionInput{UniversalID: "test-shared-evidence", ObjectType: store.AttributeObjectPerson, Slug: "shared_evidence_fixture", Label: "Shared evidence fixture", Description: new("A synthetic fact"), ValueType: store.AttributeValueText, FieldType: store.AttributeFieldText, Cardinality: store.AttributeCardinalitySingle, Ownership: store.AttributeOwnershipUser, APIMutable: true, IsDeletable: true})
	requirements.NoError(err)
	catalog, err := st.BuildPersonFactCatalogContext(t.Context(), false)
	requirements.NoError(err)
	var sharingTarget personfacts.TargetDescriptor
	for _, item := range catalog.Targets {
		if item.Key == definition.UniversalID {
			sharingTarget = item
		}
	}
	requirements.NotEmpty(sharingTarget.Key)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	publicEvidence := personfacts.EvidenceInput{PersonID: id, SourceClass: personfacts.EvidencePublic, Directness: personfacts.DirectSelf, Authority: personfacts.AuthorityAuthoritative, SourceURL: "https://example.test/public", SubjectPersonID: &id, SubjectRef: "synthetic", Excerpt: "Public fixture evidence", SourceVersion: "v1", EventTime: now, RecordedTime: now, IdentityScore: 990}
	sharedEvidence := publicEvidence
	sharedEvidence.SourceURL, sharedEvidence.Excerpt = "https://example.test/shared", "Shared fixture evidence"
	_, err = st.ApplyPersonFactGenerationContext(t.Context(), personfacts.GenerationInput{
		PersonID: id, SourceCursors: []personfacts.SourceCursor{{Lane: "fixture", Start: "start", End: "end"}},
		ProgramID: "fixture", ProgramVersion: "v1", ProgramFingerprint: strings.Repeat("a", 64), CatalogFingerprint: "fixture", Provider: "fixture", ProviderVersion: "v1", Model: "fixture", ModelVersion: "v1", ResolvedAt: now,
		Policy: personfacts.PolicyContext{AllowSensitive: true, ProviderPolicyFingerprint: "fixture"},
		Claims: []personfacts.ProposedClaim{
			{Target: publicTarget, Relation: personfacts.RelationSupport, SubmittedValue: jsontext.Value(`"chat"`), Origin: personfacts.OriginExtraction, Confidence: personfacts.ConfidenceInputs{ReportedScore: 900}, Evidence: []personfacts.EvidenceInput{publicEvidence, sharedEvidence}},
			{Target: sharingTarget, Relation: personfacts.RelationSupport, SubmittedValue: jsontext.Value(`"shared"`), Origin: personfacts.OriginExtraction, Confidence: personfacts.ConfidenceInputs{ReportedScore: 900}, Evidence: []personfacts.EvidenceInput{sharedEvidence}},
		},
	}, nil)
	requirements.NoError(err)
	publicRef, err := personfacts.EncodeTargetRef(personfacts.TargetRef{Kind: publicTarget.Kind, Key: publicTarget.Key, Revision: publicTarget.Revision})
	requirements.NoError(err)

	result, err := backend.ExecuteOperation(t.Context(), "list_person_fact_claims", map[string]any{"person_id": id, "target": publicRef, "include_evidence": true})
	requirements.NoError(err)
	select {
	case err := <-changed:
		requirements.NoError(err)
	default:
		requirements.FailNow("visibility did not change after the evidence read")
	}
	requirements.False(result.IsError)
	data, err := json.Marshal(result.Output)
	requirements.NoError(err)
	assertions.Contains(string(data), "Public fixture evidence")
	assertions.NotContains(string(data), "Shared fixture evidence", "evidence shared with a newly sensitive target must be reloaded away")
}
