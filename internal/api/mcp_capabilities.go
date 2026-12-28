package api

import (
	"net/http"
	"sort"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/apiprotocol"
)

type MCPCapabilitiesResponse = apiprotocol.MCPCapabilities

func registerMCPCapabilitiesRoute(root, apiV1 huma.API) {
	registerAPIV1RawHumaJSONRoute[MCPCapabilitiesResponse](apiV1,
		"getMCPCapabilities", http.MethodGet, "/mcp/capabilities",
		"Describe supported MCP daemon operations", func(w http.ResponseWriter, r *http.Request) {
			response := MCPCapabilities(root.OpenAPI(), servingServer(r.Context()).mcpEventsEnabled())
			apiwire.WriteJSON(w, http.StatusOK, response)
		})
}

// MCPCapabilities describes the operations offered by this build.
func MCPCapabilities(doc *huma.OpenAPI, eventsEnabled bool) MCPCapabilitiesResponse {
	return MCPCapabilitiesResponse{
		Version:      1,
		Routes:       mcpRouteDescriptors(doc, eventsEnabled),
		CLIContracts: []string{apiprotocol.MCPCLIContractPeopleSweep},
	}
}

func mcpRouteDescriptors(doc *huma.OpenAPI, mcpEventsEnabled bool) []apiprotocol.MCPRouteDescriptor {
	descriptors := make([]apiprotocol.MCPRouteDescriptor, 0)
	for _, operation := range documentOperations(doc) {
		if !mcpOperationDescribed(operation.OperationID, mcpEventsEnabled) {
			continue
		}
		descriptor := apiprotocol.MCPRouteDescriptor{
			OperationID: operation.OperationID, Method: operation.Method, Path: operation.Path,
			QueryParameters: []string{}, RequestProperties: []string{},
		}
		for _, parameter := range operation.Parameters {
			if parameter.In == apiwire.QueryParamLocation {
				descriptor.QueryParameters = append(descriptor.QueryParameters, parameter.Name)
			}
		}
		if operation.RequestBody != nil {
			if media, ok := operation.RequestBody.Content["application/json"]; ok && media.Schema != nil {
				schema := media.Schema
				if name, ok := strings.CutPrefix(schema.Ref, "#/components/schemas/"); ok {
					schema = doc.Components.Schemas.Map()[name]
				}
				if schema != nil {
					for name := range schema.Properties {
						descriptor.RequestProperties = append(descriptor.RequestProperties, name)
					}
				}
			}
		}
		sort.Strings(descriptor.QueryParameters)
		sort.Strings(descriptor.RequestProperties)
		descriptors = append(descriptors, descriptor)
	}
	sort.Slice(descriptors, func(i, j int) bool { return descriptors[i].OperationID < descriptors[j].OperationID })
	return descriptors
}

// Advertise only routes consumed by MCP tools, and only when their real routes
// are registered.
func mcpOperationDescribed(operationID string, mcpEventsEnabled bool) bool {
	if mcpEventsEnabled && (operationID == "mcpEventsSubscribe" || operationID == "mcpEventsUnsubscribe") {
		return true
	}
	switch operationID {
	case "listChangedMessages", "listCLICollections", "getCLICollectionMembers", "listSourceStatus", "runCLI", "listSourceIdentities", "getSchedulerStatus", "triggerSync",
		"getSettings", "patchSettings", "putSettingsPersonEnrichmentProvider", "getParticipant", "getCacheBuildStatus",
		"getPersonProfile", "patchPerson", "createPerson", "enableLocalEmbeddings",
		"listDeletions", "getDeletion", "explore", "preflightExploreSelection", "stageDeletion",
		"createImportJob", "getImportJob",
		"listCardDAVConnections", "listCardDAVBooks", "listCardDAVRuns", "getCardDAVStatus", "syncCardDAV",
		"listCardDAVConflicts", "getCardDAVConflict", "updateCardDAVBookRoles", "resolveCardDAVConflict", "unpublishCardDAVPerson", "getCardDAVPublication",
		"listLoops", "markLoopDone", "snoozeLoop", "reopenLoop",
		"listPersonAttributes", "setPersonAttribute", "clearPersonAttribute",
		"listAttributeDefinitions", "getAttributeDefinition", "createAttributeDefinition",
		"patchAttributeDefinition", "deleteAttributeDefinition",
		"getPersonStructuredProfile", "patchPersonStructuredProfile", "getPersonProfileHistory", "getPersonProfileMediaContent",
		"getOperationStatus", "listOperationRuns", "getOperationRun",
		"getDocbankAttachmentStatus",
		"listPersonBriefVersions", "getPersonBriefEnrollment", "setPersonBriefEnrollment",
		"listPersonFactTargets", "listPersonFactEvidence", "listPersonFactClaims", "listPersonFactDecisions", "listPersonFactPins", "setPersonFactPin", "setPersonTracking",
		"listRelationshipTypes", "getRelationshipType", "getPersonRelationship", "createRelationshipType", "patchRelationshipType", "deleteRelationshipType",
		"createPersonRelationship", "patchPersonRelationship", "deletePersonRelationship",
		"listPersonRelationships", "listPersonRelationshipReviews", "getPersonNetwork",
		"listPersonMerges", "getPersonMerge", "decidePersonMergeCandidate", "splitPersonMerge":
		return true
	default:
		return false
	}
}
