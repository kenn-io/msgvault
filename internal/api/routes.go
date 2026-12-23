package api

import (
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"sync"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"
	"go.kenn.io/kit/daemon"
	"go.kenn.io/msgvault/internal/deletion"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/visual"
)

const (
	// limitParam names the shared pagination query/form parameter.
	limitParam     = "limit"
	recipientParam = "recipient"
)

const (
	queryParamLocation   = "query"
	apiKeySecurityScheme = "apiKey"
	cliRouteTag          = "CLI"
)

var configureHumaOnce sync.Once

// marshalAPIJSONBytes encodes an API response with the wire options every
// JSON route shares: nil slices encode as empty arrays to match the OpenAPI
// schema, and invalid UTF-8 bytes are replaced with U+FFFD.
func marshalAPIJSONBytes(value any) ([]byte, error) {
	data, err := jsonv2.Marshal(value,
		jsonv2.FormatNilSliceAsNull(false),
		// Replace each invalid UTF-8 byte with U+FFFD, as encoding/json v1
		// did, so one damaged stored value cannot fail a whole response.
		jsontext.AllowInvalidUTF8(true),
	)
	if err != nil {
		return nil, fmt.Errorf("marshal API JSON: %w", err)
	}
	return data, nil
}

// marshalAPIJSON writes the complete encoded value in one Write, or nothing.
// Streaming straight to w would flush finished top-level members before a
// later member failed, leaving the client a truncated body.
func marshalAPIJSON(w io.Writer, value any) error {
	data, err := marshalAPIJSONBytes(value)
	if err != nil {
		return err
	}
	_, err = w.Write(data)
	return err
}

type apiHTTPError struct {
	ErrorResponse

	status int
}

func (e *apiHTTPError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message != "" {
		return e.Message
	}
	return e.ErrorResponse.Error
}

func (e *apiHTTPError) GetStatus() int {
	if e == nil {
		return http.StatusInternalServerError
	}
	return e.status
}

func newAPIHTTPError(status int, code string, message string) *apiHTTPError {
	return &apiHTTPError{
		status: status,
		ErrorResponse: ErrorResponse{
			Error:   code,
			Message: message,
		},
	}
}

func configureHuma() {
	configureHumaOnce.Do(func() {
		// The API uses encoding/json/v2, which encodes nil slices as empty
		// arrays. Keep Huma's schemas aligned with that wire contract.
		huma.DefaultArrayNullable = false
	})
}

// transformHumaError gives Huma's own errors, such as request validation
// failures and huma.ErrorXXX results, this API's {error,message} envelope.
// It runs only for this API. Replacing huma.NewError instead would change the
// error responses of every other Huma API in the same process.
func transformHumaError(ctx huma.Context, _ string, value any) (any, error) {
	model, ok := value.(*huma.ErrorModel)
	if !ok {
		return value, nil
	}
	message := model.Detail
	if message == "" {
		message = http.StatusText(model.Status)
	}
	// huma.ErrorModel negotiates application/problem+json; the envelope
	// is plain JSON.
	ctx.SetHeader("Content-Type", "application/json")
	return newAPIHTTPError(model.Status, errorCodeForStatus(model.Status), message), nil
}

func errorCodeForStatus(status int) string {
	switch status {
	case http.StatusBadRequest:
		return "bad_request"
	case http.StatusUnauthorized:
		return "unauthorized"
	case http.StatusForbidden:
		return "forbidden"
	case http.StatusNotFound:
		return "not_found"
	case http.StatusRequestEntityTooLarge:
		return "request_too_large"
	case http.StatusRequestTimeout:
		return "request_timeout"
	case http.StatusUnsupportedMediaType:
		return "unsupported_media_type"
	case http.StatusUnprocessableEntity:
		return "validation_failed"
	case http.StatusPreconditionFailed:
		return "precondition_failed"
	case http.StatusPreconditionRequired:
		return "precondition_required"
	case http.StatusTooManyRequests:
		return "rate_limited"
	case http.StatusServiceUnavailable:
		return "service_unavailable"
	default:
		if status >= 500 {
			return "internal_error"
		}
		return strings.ToLower(strings.ReplaceAll(http.StatusText(status), " ", "_"))
	}
}

func setupHumaAPI(mux humago.Mux, daemonVersion string) huma.API {
	configureHuma()

	config := huma.DefaultConfig("msgvault API", APISchemaVersion)
	config.Components.Schemas = huma.NewMapRegistry("#/components/schemas/", prefixedSchemaName)
	jsonFormat := huma.Format{
		Marshal: marshalAPIJSON,
		Unmarshal: func(data []byte, value any) error {
			return jsonv2.Unmarshal(data, value)
		},
	}
	config.Formats = map[string]huma.Format{
		"application/json": jsonFormat,
		"json":             jsonFormat,
	}
	// Disable huma's built-in /docs page: it loads Stoplight Elements from
	// unpkg.com on the same origin as the browser session cookie, so a
	// compromised CDN response could use the session to read archive data or
	// call authenticated mutations. The OpenAPI document at /openapi.json is
	// unaffected.
	config.DocsPath = ""
	// DefaultConfig's only CreateHook installs huma's SchemaLinkTransformer,
	// which injects a `$schema` field (and Link header) into typed
	// huma.Register response bodies. Clearing the hook keeps those routes'
	// success and error bodies on the single bare {error,message} envelope the
	// raw handlers already use, instead of the $schema-wrapped variant.
	config.CreateHooks = nil
	config.Transformers = append(config.Transformers, transformHumaError)
	config.Components.Schemas.RegisterTypeAlias(
		reflect.TypeFor[query.MessageSummary](),
		reflect.TypeFor[CLIQueryMessageSummary](),
	)
	if daemonVersion != "" {
		if config.Info.Extensions == nil {
			config.Info.Extensions = map[string]any{}
		}
		config.Info.Extensions["x-msgvault-daemon-version"] = daemonVersion
	}
	config.Components.SecuritySchemes = map[string]*huma.SecurityScheme{
		apiKeySecurityScheme: {
			Type: "apiKey",
			In:   headerParamLocation,
			Name: "X-Api-Key",
		},
	}

	api := humago.New(mux, config)
	documentAPIErrors(api)
	return api
}

// documentAPIErrors makes the OpenAPI document describe the error envelope
// transformHumaError writes. Huma documents each operation's errors with the
// type huma.NewError returns, which this API no longer replaces, so the hook
// swaps that schema for apiHTTPError and drops Huma's own error types from
// the components.
func documentAPIErrors(api huma.API) {
	registry := api.OpenAPI().Components.Schemas
	envelope := registry.Schema(reflect.TypeFor[apiHTTPError](), true, "")
	humaModel := registry.Schema(reflect.TypeFor[huma.ErrorModel](), true, "").Ref
	humaDetail := registry.Schema(reflect.TypeFor[huma.ErrorDetail](), true, "").Ref
	dropHumaErrors := func() {
		for _, ref := range []string{humaModel, humaDetail} {
			delete(registry.Map(), strings.TrimPrefix(ref, "#/components/schemas/"))
		}
	}
	dropHumaErrors()
	api.OpenAPI().OnAddOperation = append(api.OpenAPI().OnAddOperation,
		func(_ *huma.OpenAPI, op *huma.Operation) {
			for _, response := range op.Responses {
				if media := response.Content["application/problem+json"]; media != nil &&
					media.Schema != nil && media.Schema.Ref == humaModel {
					delete(response.Content, "application/problem+json")
					response.Content["application/json"] = &huma.MediaType{Schema: envelope}
				}
			}
			dropHumaErrors()
		})
}

func setupAPIV1Group(api huma.API) huma.API {
	apiV1 := huma.NewGroup(api, "/api/v1")
	apiV1.UseMiddleware(func(ctx huma.Context, next func(huma.Context)) {
		servingServer(ctx.Context()).humaAuthMiddleware(ctx, next)
	})
	return apiV1
}

func withAPIKeySecurity(op huma.Operation) huma.Operation {
	op.Security = []map[string][]string{
		{apiKeySecurityScheme: {}},
	}
	return op
}

func (s *Server) humaAuthMiddleware(ctx huma.Context, next func(huma.Context)) {
	req, _ := humago.Unwrap(ctx)
	auth := s.requestAuthentication(req)
	switch auth.Mode {
	case AuthModeDelegated:
		op := ctx.Operation()
		if op == nil || !delegatedOperationAllowed(op.OperationID) {
			s.logUnauthorizedAPIRequest(req)
			writeHumaError(ctx, http.StatusUnauthorized, "unauthorized", "Invalid or missing API key")
			return
		}
		permission, err := agentReadPermission(op.OperationID, auth.Grant)
		if err != nil {
			writeHumaError(ctx, err.status, err.ErrorResponse.Error, err.Message)
			return
		}
		finishRead, ok := s.enterBackupReadHuma(ctx, req, auth)
		if !ok {
			return
		}
		defer finishRead()
		if permission != "" && op.OperationID != "listChangedMessages" {
			release, err := s.beginAgentRead(req, op.OperationID, auth.Grant, permission)
			if err != nil {
				writeHumaError(ctx, err.status, err.ErrorResponse.Error, err.Message)
				return
			}
			defer release()
		}
		next(ctx)
		return
	case AuthModeRemoteClient:
		if op := ctx.Operation(); op == nil || !remoteClientOperationAllowed(op.OperationID, auth.RemoteClient.CollectionsWrite) {
			s.logger.Warn("remote client operation denied", pathKey, loggedPath(req), "client_id", auth.RemoteClient.ClientID)
			writeHumaError(ctx, http.StatusForbidden, "forbidden", "Operation is not available to remote clients")
			return
		}
		finishRead, ok := s.enterBackupReadHuma(ctx, req, auth)
		if !ok {
			return
		}
		defer finishRead()
		next(ctx)
		return
	case AuthModeRequired:
		s.logUnauthorizedAPIRequest(req)
		writeHumaError(ctx, http.StatusUnauthorized, "unauthorized", "Invalid or missing API key")
		return
	default:
		finishRead, ok := s.enterBackupReadHuma(ctx, req, auth)
		if !ok {
			return
		}
		defer finishRead()
		next(ctx)
		return
	}
}

// enterBackupReadHuma tracks and gates an authorized /api/v1/ read request
// against the backup freeze read gate before any handler or agent read
// snapshot opens SQLite.
func (s *Server) enterBackupReadHuma(ctx huma.Context, r *http.Request, auth requestAuthentication) (func(), bool) {
	kind, _, err := classifyRequestGate(r, auth)
	if err != nil {
		if errors.Is(err, errCLIRunGateInspectionBodyTooLarge) {
			writeHumaError(ctx, http.StatusRequestEntityTooLarge, "request_too_large",
				"request body is too large to inspect before routing")
			return nil, false
		}
		writeHumaError(ctx, http.StatusBadRequest, "invalid_request", "request body could not be read")
		return nil, false
	}
	if kind != requestGateAPIRead {
		return func() {}, true
	}
	readCtx, finish, busy, ctxErr := s.backupReads.enter(r.Context(), r.Method, r.URL.Path, operationGateWaitLimit, s.clockNow)
	if ctxErr != nil {
		if apiErr := contextAPIHTTPError(ctxErr); apiErr != nil {
			writeHumaError(ctx, apiErr.GetStatus(), apiErr.ErrorResponse.Error, apiErr.Message)
		} else {
			writeHumaError(ctx, http.StatusServiceUnavailable, "query_canceled", "the query was canceled before it completed")
		}
		return nil, false
	}
	if busy {
		code, message := backupFreezeBusyResponse(r, s.operationGate, &s.backupReads, s.clockNow)
		writeHumaError(ctx, http.StatusServiceUnavailable, code, message)
		return nil, false
	}
	*r = *r.WithContext(readCtx)
	return finish, true
}

func writeHumaError(ctx huma.Context, status int, code string, message string) {
	ctx.SetHeader("Content-Type", applicationJSONMediaType)
	ctx.SetStatus(status)
	_ = marshalAPIJSON(ctx.BodyWriter(), ErrorResponse{
		Error:   code,
		Message: message,
	})
}

func registerHumaRoutes(api huma.API, apiV1 huma.API) {
	registerMCPCapabilitiesRoute(api, apiV1)
	registerSessionRoutes(api)
	registerDocbankAttachmentRoutes(apiV1)
	registerMCPEventsRoutes(apiV1)
	registerRawHumaJSONRoute[HealthResponse](api, huma.Operation{
		OperationID: "health",
		Method:      http.MethodGet,
		Path:        "/health",
		Tags:        []string{"System"},
		Summary:     "Health check",
	}, withServer((*Server).handleHealth))
	registerRawHumaRoute(api, huma.Operation{
		OperationID: "headHealth",
		Method:      http.MethodHead,
		Path:        "/health",
		Tags:        []string{"System"},
		Summary:     "Health check",
	}, withServer((*Server).handleHealth))
	registerAPIV1RawHumaJSONRoute[HealthResponse](apiV1, "getHealth", http.MethodGet, "/health", "Get authenticated health details", withServer((*Server).handleAuthenticatedHealth))
	registerRawHumaJSONRoute[daemon.PingInfo](api, huma.Operation{
		OperationID: "daemonPing",
		Method:      http.MethodGet,
		Path:        daemon.DefaultPingPath,
		Tags:        []string{"Daemon"},
		Summary:     "Daemon discovery ping",
	}, withServer(func(s *Server, w http.ResponseWriter, r *http.Request) {
		daemon.NewPingHandler(daemon.PingHandlerOptions{
			Service: "msgvault",
			Version: s.daemonVersion,
		}).ServeHTTP(w, r)
	}))
	registerRawHumaRoute(api, huma.Operation{
		OperationID: "daemonIdentity",
		Method:      http.MethodGet,
		Path:        DaemonIdentityPath,
		Tags:        []string{"Daemon"},
		Summary:     "Prove local daemon identity",
		Hidden:      true,
		Responses:   rawHumaResponses(http.StatusNoContent),
	}, withServer((*Server).handleDaemonIdentity))
	registerRawHumaRoute(api, huma.Operation{
		OperationID: "daemonShutdown",
		Method:      http.MethodPost,
		Path:        DaemonShutdownPath,
		Tags:        []string{"Daemon"},
		Summary:     "Stop the local daemon",
		Hidden:      true,
		Responses:   rawHumaResponses(http.StatusAccepted),
	}, withServer((*Server).handleDaemonShutdown))

	registerAPIV1RawHumaJSONRoute[StatsResponse](apiV1, "getStats", http.MethodGet, "/stats", "Get archive statistics", withServer((*Server).handleStats))
	restartOp := rawAPIV1Operation("restartDaemon", http.MethodPost, "/daemon/restart", "Restart the daemon")
	restartOp.Responses = rawHumaResponses(http.StatusAccepted)
	registerRawHumaRoute(apiV1, restartOp, withServer((*Server).handleDaemonRestart))
	registerImportJobRoutes(apiV1)
	registerMailSignInRoutes(apiV1)
	registerGmailReconnectRoutes(apiV1)
	registerMailFileRoutes(apiV1)
	registerLocalEmbeddingsRoutes(apiV1)
	registerSettingsRoutes(apiV1)
	registerCardDAVRoutes(apiV1)
	registerSavedViewRoutes(apiV1)
	registerExploreRoutes(apiV1)
	registerFilesRoutes(apiV1)
	registerAPIV1RawHumaJSONRouteWithErrors[MediaSearchStatusResponse](apiV1, "getMediaSearchStatus", http.MethodGet, "/media/search/status", "Get recording transcript search configuration status", withServer((*Server).handleMediaSearchStatus))
	registerAPIV1RawHumaJSONRouteWithErrors[MediaSearchResponse](apiV1, "searchMedia", http.MethodGet, "/media/search", "Search recording transcripts and mirrored attachment text as visible messages", withServer((*Server).guardedMediaSearch), http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound, http.StatusConflict, http.StatusUnprocessableEntity, http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusServiceUnavailable)
	registerTelemetryRoutes(apiV1)
	registerPersonProfileRoutes(apiV1)
	registerPersonIdentityRoutes(apiV1)
	registerContactRouteRoutes(apiV1)
	registerDeliveryPolicyRoutes(apiV1)
	registerEmailFamilyRoutes(apiV1)
	registerPersonNetworkRoutes(apiV1)
	registerPersonTrackingRoutes(apiV1)
	registerPersonTierRoutes(apiV1)
	registerEmailTagRoutes(apiV1)
	registerMessageArchiveRoute(apiV1)
	registerPersonAgendaRoutes(apiV1)
	registerKataIssueRoutes(apiV1)
	registerPersonBriefRoutes(apiV1)
	registerPersonCardRoutes(apiV1)
	registerPersonMergeRoutes(apiV1)
	registerOrganizationRoutes(apiV1)
	registerEmploymentRoutes(apiV1)
	registerActivityRoutes(apiV1)
	registerLoopRoutes(apiV1)
	registerPersonProfileValueRoutes(apiV1)
	registerCommunicationServiceRoutes(apiV1)
	registerAttributeDefinitionRoutes(apiV1)
	registerPersonAttributeRoutes(apiV1)
	registerPersonFactRoutes(apiV1)
	registerParticipantRoutes(apiV1)
	registerRelationshipRoutes(apiV1)
	registerPersonRelationshipRoutes(apiV1)
	registerIdentityLinkRoutes(apiV1)
	registerIdentityMatchRoutes(apiV1)
	registerPersonMatchScoringRoutes(apiV1)
	registerTaskIntegrationRoutes(apiV1)
	registerTaskLinkRoutes(apiV1)
	registerSearchCoverageRoute(apiV1)
	visualSearchOp := rawAPIV1Operation("searchVisualAttachments", http.MethodPost, "/search/attachments/visual", "Search visual attachment content")
	// Tagged Exploration: the handler reads the committed vector index and
	// calls the embedding provider without touching archive state, so the
	// operation gate classifies it with the other analytical POST reads.
	visualSearchOp.Tags = []string{"Exploration"}
	visualSearchOp.RequestBody = jsonRequestBodyFor[visualTextSearchRequest](apiV1)
	// Image queries arrive as multipart/form-data with an `image` file field
	// plus the same scalar fields as the JSON body.
	visualSearchOp.RequestBody.Content["multipart/form-data"] = &huma.MediaType{
		Schema: &huma.Schema{
			Type: huma.TypeObject,
			Properties: map[string]*huma.Schema{
				"image":    {Type: huma.TypeString, Format: "binary", Description: "Query image (JPEG, PNG, WebP, or still GIF)"},
				limitParam: {Type: huma.TypeString}, "sender_person_id": {Type: huma.TypeString},
				"person_id": {Type: huma.TypeString}, "participant_id": {Type: huma.TypeString},
				"direction": {Type: huma.TypeArray, Items: &huma.Schema{Type: huma.TypeString, Enum: []any{"from_person", "to_person", "group"}}},
				"source_id": {Type: huma.TypeString}, "message_id": {Type: huma.TypeString},
				"filename": {Type: huma.TypeString}, "mime_prefix": {Type: huma.TypeString},
				"cursor": {Type: huma.TypeString}, "after": {Type: huma.TypeString}, "before": {Type: huma.TypeString},
			},
			Required: []string{"image"},
		},
	}
	visualSearchOp.Responses = jsonResponsesFor[visual.SearchResponse](apiV1)
	addErrorResponses(apiV1, visualSearchOp.Responses, http.StatusBadRequest, http.StatusConflict,
		http.StatusNotFound, http.StatusServiceUnavailable)
	registerRawHumaRoute(apiV1, visualSearchOp, withServer((*Server).handleVisualSearch))
	registerAPIV1RawHumaJSONRoute[visual.Status](apiV1, "getVisualAttachmentStatus", http.MethodGet, "/multimodal/status", "Get visual attachment embedding status", withServer((*Server).handleVisualStatus))
	embeddingStatusOp := rawAPIV1Operation("getEmbeddingStatus", http.MethodGet, "/embeddings/status", "Get message embedding coverage and live batch diagnostics")
	minimumSourceID := float64(1)
	embeddingStatusOp.Parameters = []*huma.Param{{Name: "source_id", In: queryParamLocation, Description: "Filter eligible/current/pending by source ID; diagnostics, throughput, job, and failures remain run-wide; ETA is null", Schema: &huma.Schema{Type: "integer", Format: "int64", Minimum: &minimumSourceID}}}
	embeddingStatusOp.Responses = jsonResponsesFor[vector.EmbeddingStatus](apiV1)
	embeddingStatusOp.Responses["400"] = errorResponseFor(apiV1)
	embeddingStatusOp.Responses["503"] = errorResponseFor(apiV1)
	registerRawHumaRoute(apiV1, embeddingStatusOp, withServer((*Server).handleEmbeddingStatus))
	registerAPIV1RawHumaJSONRouteWithRequest[visualBuildRequest, visual.Status](apiV1, "startVisualAttachmentBuild", http.MethodPost, "/multimodal/build", "Consent and run one bounded visual attachment embedding pass", withServer((*Server).handleVisualBuild))
	registerAPIV1RawHumaJSONRoute[visual.Status](apiV1, "resumeVisualAttachmentBuild", http.MethodPost, "/multimodal/run", "Resume one bounded visual attachment embedding pass", withServer((*Server).handleVisualRun))
	registerAPIV1RawHumaJSONRouteWithRequest[visualRetryRequest, visual.Status](apiV1, "retryVisualAttachmentOwner", http.MethodPost, "/multimodal/retry", "Retry one visual attachment owner", withServer((*Server).handleVisualRetry))
	retireVisualOp := withAPIKeySecurity(huma.Operation{OperationID: "retireVisualAttachmentGeneration", Method: http.MethodPost, Path: "/multimodal/retire", Tags: []string{"Search"}, Summary: "Retire the visual attachment generation", Responses: rawHumaResponses(http.StatusNoContent)})
	retireVisualOp.RequestBody = jsonRequestBodyFor[visualRetireRequest](apiV1)
	registerRawHumaRoute(apiV1, retireVisualOp, withServer((*Server).handleVisualRetire))
	registerAPIV1RawHumaJSONRoute[cliInitDBResponse](apiV1, "initCLIArchive", http.MethodPost, "/cli/init-db", "Initialize the archive for CLI use", withServer((*Server).handleCLIInitDB))
	registerAPIV1RawHumaJSONRoute[cliStatsResponse](apiV1, "getCLIStats", http.MethodGet, "/cli/stats", "Get CLI-compatible archive statistics", withServer((*Server).handleCLIStats))
	registerAPIV1RawHumaJSONRoute[cliSearchResponse](apiV1, "searchCLI", http.MethodGet, "/cli/search", "Search messages for CLI output", withServer((*Server).handleCLISearch))
	registerAPIV1RawHumaJSONRoute[cliAccountsResponse](apiV1, "listCLIAccounts", http.MethodGet, "/cli/accounts", "List accounts for CLI output", withServer((*Server).handleCLIAccounts))
	registerAPIV1RawHumaJSONRoute[cliCacheStatsResponse](apiV1, "getCLICacheStats", http.MethodGet, "/cli/cache-stats", "Get CLI-compatible analytics cache statistics", withServer((*Server).handleCLICacheStats))
	registerAPIV1RawHumaNDJSONRoute[CLICacheBuildEvent](apiV1, "buildCLICache", http.MethodPost, "/cli/build-cache", "Build the CLI analytics cache", withServer((*Server).handleCLIBuildCache))
	registerAPIV1RawHumaNDJSONRoute[CLISyncEvent](apiV1, "syncCLI", http.MethodPost, "/cli/sync", "Run CLI incremental sync", withServer((*Server).handleCLISync))
	registerAPIV1RawHumaNDJSONRoute[CLISyncEvent](apiV1, "syncFullCLI", http.MethodPost, "/cli/sync-full", "Run CLI full sync", withServer((*Server).handleCLISyncFull))
	registerAPIV1RawHumaNDJSONRouteWithRequest[CLIRepairMessageRequest, CLIRepairMessageEvent](apiV1, "repairMessageCLI", http.MethodPost, "/cli/repair-message", "Repair or audit Gmail message snapshots", withServer((*Server).handleCLIRepairMessage))
	registerAPIV1RawHumaNDJSONRoute[CLIVerifyEvent](apiV1, "verifyCLI", http.MethodPost, "/cli/verify", "Verify the CLI archive against Gmail", withServer((*Server).handleCLIVerify))
	registerAPIV1RawHumaNDJSONRoute[CLIRepairEncodingEvent](apiV1, "repairEncodingCLI", http.MethodPost, "/cli/repair-encoding", "Repair CLI archive encoding", withServer((*Server).handleCLIRepairEncoding))
	registerAPIV1RawHumaJSONRouteWithRequest[CLIAddCalendarPlanRequest, CLIAddCalendarPlanResponse](apiV1, "planCLIAddCalendar", http.MethodPost, "/cli/add-calendar/plan", "Plan CLI Calendar account setup", withServer((*Server).handleCLIAddCalendarPlan))
	registerAPIV1RawHumaJSONRouteWithRequest[CLIDeleteStagedPlanRequest, CLIDeleteStagedPlanResponse](apiV1, "planCLIDeleteStaged", http.MethodPost, "/cli/delete-staged/plan", "Plan CLI staged deletion execution", withServer((*Server).handleCLIDeleteStagedPlan))
	registerAPIV1RawHumaJSONRouteWithRequest[deletion.Manifest, CLIDeletionManifestResponse](apiV1, "createCLIDeletionManifest", http.MethodPost, "/cli/deletion-manifests", "Create a staged deletion manifest", withServer((*Server).handleCLICreateDeletionManifest))
	registerAPIV1RawHumaJSONRouteWithRequest[CLIEmbeddingsPlanRequest, CLIEmbeddingsPlanResponse](apiV1, "planCLIEmbeddings", http.MethodPost, "/cli/embeddings/plan", "Plan CLI embeddings management", withServer((*Server).handleCLIEmbeddingsPlan))
	registerAPIV1RawHumaNDJSONRouteWithRequest[CLIRunRequest, CLIRunEvent](apiV1, "runCLI", http.MethodPost, "/cli/run", "Run an allowlisted CLI command", withServer((*Server).handleCLIRun))
	registerAPIV1RawHumaJSONRouteWithErrors[cliMessageResponse](apiV1, "getCLIMessage", http.MethodGet, "/cli/message", "Get one message for CLI output", withServer((*Server).handleCLIMessage), http.StatusRequestEntityTooLarge)
	registerAPIV1RawHumaJSONRouteWithErrors[cliOriginalMessageResponse](apiV1, "getCLIMessageOriginal", http.MethodGet, "/cli/message/original", "Get one message's original MIME for export", withServer((*Server).handleCLIMessageOriginal),
		http.StatusBadRequest, http.StatusNotFound, http.StatusConflict, http.StatusRequestEntityTooLarge, http.StatusServiceUnavailable)
	registerAPIV1RawHumaJSONRouteWithErrors[query.ThreadPage](apiV1, "getCLIMessageThread", http.MethodGet, "/cli/message/thread", "List one conversation in chronological order for export. SQLite compares instants to the millisecond, with ties in message-ID order.", withServer((*Server).handleCLIMessageThread),
		http.StatusBadRequest, http.StatusNotFound, http.StatusConflict, http.StatusRequestEntityTooLarge, http.StatusServiceUnavailable)
	// Agent-token management routes: owner API key required.
	registerAPIV1RawHumaJSONRouteWithRequest[agentTokenIssueRequest, agentTokenIssueResponse](apiV1, "issueAgentToken", http.MethodPost, "/agent-tokens", "Issue a restricted agent grant", withServer((*Server).handleIssueAgentToken), http.StatusCreated)
	registerAPIV1RawHumaJSONRoute[agentTokenListResponse](apiV1, "listAgentTokens", http.MethodGet, "/agent-tokens", "List agent grants", withServer((*Server).handleListAgentTokens))
	registerAPIV1RawHumaJSONRoute[agentTokenView](apiV1, "getAgentTokenSelf", http.MethodGet, "/agent-tokens/self", "Get the calling agent's grant", withServer((*Server).handleGetAgentTokenSelf))
	{
		op := rawAPIV1Operation("revokeAgentToken", http.MethodDelete, "/agent-tokens/{id}", "Revoke an agent grant by ID")
		op.Responses = rawHumaResponses(http.StatusNoContent)
		registerRawHumaRoute(apiV1, op, withServer((*Server).handleRevokeAgentToken))
	}
	registerAPIV1RawHumaBinaryRoute(
		apiV1,
		"getCLIMessageRaw",
		http.MethodGet,
		"/cli/message/raw",
		"Get one raw message for CLI export",
		"message/rfc822",
		withServer((*Server).handleCLIMessageRaw),
		http.StatusBadRequest,
		http.StatusUnauthorized,
		http.StatusNotFound,
		http.StatusConflict,
		http.StatusRequestEntityTooLarge,
		http.StatusInternalServerError,
		http.StatusServiceUnavailable,
	)
	registerAPIV1RawHumaBinaryRoute(
		apiV1,
		"getCLIAttachment",
		http.MethodGet,
		"/cli/attachment",
		"Get one attachment for CLI export",
		"application/octet-stream",
		withServer((*Server).handleCLIAttachment),
		http.StatusBadRequest,
		http.StatusUnauthorized,
		http.StatusForbidden,
		http.StatusNotFound,
		http.StatusRequestEntityTooLarge,
		http.StatusInternalServerError,
		http.StatusServiceUnavailable,
	)
	registerAPIV1RawHumaBinaryRoute(
		apiV1,
		"exportCLIMessages",
		http.MethodGet,
		"/cli/messages/export",
		"Stream messages in a time window as msgvault-message-export/1 JSON Lines",
		"application/x-ndjson",
		withServer((*Server).handleCLIMessageExport),
		http.StatusBadRequest,
		http.StatusUnauthorized,
		http.StatusForbidden,
		http.StatusNotFound,
		http.StatusInternalServerError,
		http.StatusServiceUnavailable,
	)
	registerAPIV1RawHumaJSONRoute[cliCollectionsResponse](apiV1, "listCLICollections", http.MethodGet, "/cli/collections", "List collections for CLI output", withServer((*Server).handleCLICollections))
	registerAPIV1RawHumaJSONRoute[cliCollectionEnvelope](apiV1, "getCLICollection", http.MethodGet, "/cli/collection", "Get one collection for CLI output", withServer((*Server).handleCLICollection))
	registerAPIV1RawHumaJSONRoute[cliCollectionMembersResponse](apiV1, "getCLICollectionMembers", http.MethodGet, "/cli/collection/members", "Get collection source IDs", withServer((*Server).handleCLICollectionMembers))
	registerCLIAccountHumaRoutes(apiV1)
	registerCLICollectionHumaRoutes(apiV1)
	registerCLIIdentityHumaRoutes(apiV1)
	registerCLIIdentityDiscoveryRoute(apiV1)
	registerCLIDedupHumaRoutes(apiV1)
	registerCLIDeletionPurgeHumaRoutes(apiV1)
	registerAPIV1RawHumaNDJSONRoute[cliRebuildFTSEvent](apiV1, "rebuildCLIFTS", http.MethodPost, "/cli/rebuild-fts", "Rebuild the CLI full-text search index", withServer((*Server).handleCLIRebuildFTS))

	registerAPIV1RawHumaJSONRoute[MessageListResponse](apiV1, "listMessages", http.MethodGet, "/messages", "List messages", withServer((*Server).handleListMessages))
	registerAPIV1RawHumaJSONRoute[MessageDetail](apiV1, "getMessage", http.MethodGet, "/messages/{id}", "Get one message", withServer((*Server).handleGetMessage))
	registerAPIV1RawHumaJSONRoute[MessageRecordingsResponse](apiV1, "listMessageRecordings", http.MethodGet, "/messages/{id}/recordings", "List a message's recordings with transcript state", withServer((*Server).handleListMessageRecordings))
	registerMeetingImportRoute(apiV1)
	registerMessageImportRoute(apiV1)
	registerMuesliImportRoute(apiV1)
	registerHexImportRoute(apiV1)
	registerMeetingRoutes(apiV1)
	registerMeetingRecordRoute(apiV1)
	registerMeetingSuggestionRoute(apiV1)
	registerCalendarControlRoute(apiV1)
	registerAPIV1RawHumaJSONRoute[store.ChatDiscoveryPage](apiV1, "searchChats", http.MethodGet, "/conversations/search", "Find archived chats by ranked name tokens", withServer((*Server).handleSearchChats))
	registerCalendarEventsRoute(apiV1)
	registerTimelineRoute(apiV1)
	registerAPIV1RawHumaJSONRouteWithErrors[TelegramChatsResponse](apiV1, "listTelegramChats", http.MethodGet, "/telegram/chats", "List the Telegram chats known locally, without contacting Telegram", withServer((*Server).handleListTelegramChats), http.StatusServiceUnavailable)
	registerAPIV1RawHumaJSONRouteWithErrors[TelegramChatsResponse](apiV1, "refreshTelegramChats", http.MethodPost, strings.TrimPrefix(telegramChatsRefreshPath, "/api/v1"), "List the chats of Telegram accounts from Telegram", withServer((*Server).handleRefreshTelegramChats), http.StatusServiceUnavailable)
	registerAPIV1RawHumaJSONRoute[ConversationResponse](apiV1, "getConversation", http.MethodGet, "/conversations/{id}", "Get a bounded containing conversation", withServer((*Server).handleGetConversation))
	registerAPIV1RawHumaJSONRoute[AttachmentInfo](apiV1, "getAttachment", http.MethodGet, "/attachments/{id}", "Get attachment metadata", withServer((*Server).handleGetAttachment))
	registerAPIV1RawHumaBinaryRoute(
		apiV1,
		"getFileContent",
		http.MethodGet,
		"/files/{id}/content",
		"Download content for one authoritative file row",
		"*/*",
		withServer((*Server).handleGetFileContent),
		http.StatusBadRequest,
		http.StatusUnauthorized,
		http.StatusNotFound,
		http.StatusInternalServerError,
		http.StatusServiceUnavailable,
	)
	registerAPIV1RawHumaBinaryRoute(
		apiV1,
		"getAttachmentContent",
		http.MethodGet,
		"/attachments/{hash}/content",
		"Download attachment content by SHA-256 hash",
		"*/*",
		withServer((*Server).handleGetAttachmentContent),
		http.StatusBadRequest,
		http.StatusUnauthorized,
		http.StatusForbidden,
		http.StatusNotFound,
		http.StatusInternalServerError,
		http.StatusServiceUnavailable,
	)
	registerAPIV1RawHumaBinaryRoute(
		apiV1,
		"getMessageInlinePart",
		http.MethodGet,
		"/messages/{id}/inline",
		"Get an inline MIME part",
		"application/octet-stream",
		withServer((*Server).handleMessageInline),
		http.StatusBadRequest,
		http.StatusUnauthorized,
		http.StatusNotFound,
		http.StatusUnsupportedMediaType,
		http.StatusInternalServerError,
		http.StatusNotImplemented,
		http.StatusServiceUnavailable,
	)
	// POST (not GET) so browsers treat the proxy as an unsafe method: the
	// session CSRF middleware then requires same-origin plus X-Csrf-Token,
	// and an <img> embed can never trigger an authenticated outbound fetch.
	registerAPIV1RawHumaBinaryRouteWithRequest[RemoteImageRequest](
		apiV1,
		"getRemoteImage",
		http.MethodPost,
		"/content/remote-image",
		"Fetch a consented remote mail image through the SSRF-hardened daemon proxy",
		"image/*",
		withServer((*Server).handleRemoteImage),
		http.StatusBadRequest,
		http.StatusUnauthorized,
		http.StatusUnsupportedMediaType,
		http.StatusBadGateway,
	)
	searchOp := rawAPIV1Operation("searchMessages", http.MethodGet, "/search", "Search messages")
	searchOp.Responses = oneOfJSONResponses(apiV1, reflect.TypeFor[SearchResult](), reflect.TypeFor[hybridSearchResponse]())
	searchOp.Responses[httpStatusKey(http.StatusServiceUnavailable)] = searchErrorResponseFor(apiV1)
	registerRawHumaRoute(apiV1, searchOp, withServer((*Server).handleSearch))

	for _, route := range []struct {
		id, path, summary string
		handler           http.HandlerFunc
	}{
		{"runQuery", "/query", "Run an aggregate query", withServer((*Server).handleQuery)},
		{"runArchiveQuery", "/query/archive", "Run SQL restricted to archive analytics files", withServer((*Server).handleArchiveQuery)},
	} {
		queryOp := rawAPIV1Operation(route.id, http.MethodPost, route.path, route.summary)
		queryOp.RequestBody = jsonRequestBodyFor[QueryRequest](apiV1)
		queryOp.Responses = jsonResponsesFor[query.QueryResult](apiV1)
		queryOp.Responses[httpStatusKey(http.StatusAccepted)] = &huma.Response{
			Description: http.StatusText(http.StatusAccepted),
			Content: map[string]*huma.MediaType{
				applicationJSONMediaType: {Schema: schemaFor[CacheBuildAccepted](apiV1)},
			},
		}
		registerRawHumaRoute(apiV1, queryOp, route.handler)
	}
	registerAPIV1RawHumaJSONRoute[CacheBuildStatus](apiV1, "getCacheBuildStatus", http.MethodGet, "/cache-builds/{job_id}", "Get analytics cache build status", withServer((*Server).handleCacheBuildStatus))
	registerAPIV1RawHumaJSONRoute[AggregateResponse](apiV1, "getAggregates", http.MethodGet, "/aggregates", "Get aggregate rows", withServer((*Server).handleAggregates))
	registerAPIV1RawHumaJSONRoute[AggregateResponse](apiV1, "getSubAggregates", http.MethodGet, "/aggregates/sub", "Get nested aggregate rows", withServer((*Server).handleSubAggregates))
	registerAPIV1RawHumaJSONRoute[FilteredMessagesResponse](apiV1, "filterMessages", http.MethodGet, "/messages/filter", "List filtered messages", withServer((*Server).handleFilteredMessages))
	// The change feed's error statuses are contract, not incident: a 400 means
	// invalid input or an incompatible cursor; 404 and 422 describe a person
	// scope that cannot be used. Other failures can be retried from the same
	// cursor. Declaring them keeps that
	// distinction in the generated client rather than in every consumer's
	// hand-written decode.
	//
	// 429 is on the list because it is not the handler's to raise and is
	// reached anyway: every request passes this endpoint's dedicated limiter,
	// including trusted loopback traffic, because its whole usage pattern is
	// polling. Undeclared, the generated
	// client reports it as an unexpected status and drops the body a consumer
	// needs to tell "slow down" from "give up on this cursor".
	registerAPIV1RawHumaJSONRouteWithErrors[ChangesResponse](
		apiV1, "listChangedMessages", http.MethodGet, "/messages/changes",
		"List messages whose content changed since a cursor", withServer((*Server).guardedMessageChanges),
		http.StatusBadRequest,
		http.StatusUnauthorized,
		http.StatusForbidden,
		http.StatusNotFound,
		http.StatusConflict,
		http.StatusUnprocessableEntity,
		http.StatusTooManyRequests,
		http.StatusInternalServerError,
		http.StatusServiceUnavailable,
	)
	registerAPIV1RawHumaOperationJSONRoute[OperationRunsResponse](
		apiV1, "listOperationRuns", http.MethodGet, "/operations/runs",
		"List normalized operation history", withServer((*Server).handleOperationRuns),
		http.StatusBadRequest, http.StatusConflict, http.StatusInternalServerError,
		http.StatusServiceUnavailable,
	)
	registerAPIV1RawHumaOperationJSONRoute[OperationStatusResponse](
		apiV1, "getOperationStatus", http.MethodGet, "/operations/status",
		"Get normalized operation lane status", withServer((*Server).handleOperationStatus),
	)
	registerAPIV1RawHumaOperationJSONRoute[OperationRunDetail](
		apiV1, "getOperationRun", http.MethodGet, "/operations/runs/{id}",
		"Get one normalized operation run", withServer((*Server).handleOperationRunDetail),
		http.StatusBadRequest, http.StatusNotFound, http.StatusInternalServerError,
		http.StatusServiceUnavailable,
	)
	registerAPIV1RawHumaJSONRoute[GmailIDsResponse](apiV1, "getGmailIDsByFilter", http.MethodGet, "/messages/gmail-ids", "List Gmail message IDs matching a filter", withServer((*Server).handleGmailIDsByFilter))
	registerAPIV1RawHumaJSONRoute[TotalStatsResponse](apiV1, "getTotalStats", http.MethodGet, "/stats/total", "Get aggregate totals", withServer((*Server).handleTotalStats))
	registerAPIV1RawHumaJSONRoute[FilteredMessagesResponse](apiV1, "searchMessagesByDomains", http.MethodGet, "/search/domains", "Search messages by participant domains", withServer((*Server).handleSearchByDomains))
	similarOp := rawAPIV1Operation("findSimilarMessages", http.MethodGet, "/search/similar", "Find messages similar to a seed message")
	similarOp.Responses = jsonResponsesFor[similarSearchResponse](apiV1)
	similarOp.Responses[httpStatusKey(http.StatusServiceUnavailable)] = searchErrorResponseFor(apiV1)
	registerRawHumaRoute(apiV1, similarOp, withServer((*Server).handleSimilarSearch))
	registerAPIV1RawHumaJSONRoute[SearchFastResponse](apiV1, "fastSearch", http.MethodGet, "/search/fast", "Run fast aggregate search", withServer((*Server).handleFastSearch))
	registerAPIV1RawHumaJSONRoute[DeepSearchResponse](apiV1, "deepSearch", http.MethodGet, "/search/deep", "Run full-text message search", withServer((*Server).handleDeepSearch))
	registerAPIV1RawHumaJSONRoute[TextConversationsResponse](apiV1, "listTextConversations", http.MethodGet, "/text/conversations", "List text conversations", withServer((*Server).handleTextConversations))
	registerAPIV1RawHumaJSONRoute[AggregateResponse](apiV1, "getTextAggregates", http.MethodGet, "/text/aggregates", "Get text aggregate rows", withServer((*Server).handleTextAggregates))
	registerAPIV1RawHumaJSONRoute[TextMessagesResponse](apiV1, "listTextConversationMessages", http.MethodGet, "/text/conversations/{id}/messages", "List messages in a text conversation", withServer((*Server).handleTextConversationMessages))
	registerAPIV1RawHumaJSONRoute[TextSearchResponse](apiV1, "searchTextMessages", http.MethodGet, "/text/search", "Search text messages", withServer((*Server).handleTextSearch))
	registerAPIV1RawHumaJSONRoute[TotalStatsResponse](apiV1, "getTextStats", http.MethodGet, "/text/stats", "Get text message totals", withServer((*Server).handleTextStats))

	registerAPIV1RawHumaJSONRoute[AccountListResponse](apiV1, "listAccounts", http.MethodGet, "/accounts", "List scheduler-configured accounts (with sync schedules); use /cli/accounts for all archived sources", withServer((*Server).handleListAccounts))
	registerAPIV1RawHumaJSONRouteWithRequest[AddAccountRequest, StatusMessageResponse](apiV1, "addAccount", http.MethodPost, "/accounts", "Add an account", withServer((*Server).handleAddAccount), http.StatusOK, http.StatusCreated)
	registerSourceSyncSettingsRoutes(apiV1)
	registerAPIV1RawHumaJSONRoute[SourceStatusResponse](apiV1, "listSourceStatus", http.MethodGet, "/sources/status", "List source sync status", withServer((*Server).handleSourceStatus))
	registerAPIV1RawHumaJSONRoute[SourceIdentitiesResponse](apiV1, "listSourceIdentities", http.MethodGet, "/sources/{source_id}/identities", "List confirmed identities for one source", withServer((*Server).handleSourceIdentities))
	repairOp := rawAPIV1Operation("repairAccountAttribution", http.MethodPost, "/sources/{source_id}/account-attribution/repair", "Retry account matching for one source")
	repairOp.Responses = rawHumaResponses(http.StatusAccepted)
	registerRawHumaRoute(apiV1, repairOp, withServer((*Server).handleAccountAttributionRepair))
	registerAPIV1RawHumaJSONRoute[TriggerSyncResponse](apiV1, "triggerSync", http.MethodPost, "/sync/{account}", "Trigger account sync", withServer((*Server).handleTriggerSync), http.StatusAccepted)
	registerAPIV1RawHumaJSONRoute[SchedulerStatusResponse](apiV1, "getSchedulerStatus", http.MethodGet, "/scheduler/status", "Get scheduler status", withServer((*Server).handleSchedulerStatus))
	registerAPIV1RawHumaJSONRouteWithRequest[TokenUploadRequest, StatusMessageResponse](apiV1, "uploadToken", http.MethodPost, "/auth/token/{email}", "Upload an OAuth token", withServer((*Server).handleUploadToken), http.StatusCreated)

	registerAPIV1RawHumaJSONRoute[backupFreezeBeginResponse](apiV1, "beginBackupFreeze", http.MethodPost, "/backup/freeze/begin", "Begin a backup freeze window", withServer((*Server).handleBackupFreezeBegin))
	registerAPIV1RawHumaJSONRouteWithRequest[backupFreezeEndRequest, backupFreezeEndResponse](apiV1, "endBackupFreeze", http.MethodPost, "/backup/freeze/end", "End a backup freeze window", withServer((*Server).handleBackupFreezeEnd))

	registerAPIV1RawHumaJSONRouteWithRequest[StageDeletionRequest, StageDeletionResponse](
		apiV1, "stageDeletion", http.MethodPost, "/deletions",
		"Stage messages for deletion", withServer((*Server).handleStageDeletion),
		http.StatusOK, http.StatusCreated)
	registerAPIV1RawHumaJSONRoute[ListDeletionsResponse](
		apiV1, "listDeletions", http.MethodGet, "/deletions",
		"List staged deletion manifests", withServer((*Server).handleListDeletions))
	registerAPIV1RawHumaJSONRoute[DeletionManifestDetail](
		apiV1, "getDeletion", http.MethodGet, "/deletions/{id}",
		"Inspect a staged deletion manifest", withServer((*Server).handleGetDeletion))
	registerAPIV1RawHumaJSONRoute[cliRunStopResponse](apiV1, "cancelCLIRun", http.MethodDelete, "/cli/runs/{id}", "Cancel a CLI run", withServer((*Server).handleCancelCLIRun), http.StatusAccepted)
	registerAPIV1RawHumaJSONRoute[CancelDeletionResponse](
		apiV1, "cancelDeletion", http.MethodDelete, "/deletions/{id}",
		"Cancel a staged deletion manifest", withServer((*Server).handleCancelDeletion))
}

func registerAPIV1RawHumaJSONRoute[T any](
	api huma.API,
	operationID string,
	method string,
	path string,
	summary string,
	handler http.HandlerFunc,
	successStatuses ...int,
) {
	op := rawAPIV1Operation(operationID, method, path, summary)
	op.Responses = jsonResponsesFor[T](api, successStatuses...)
	registerRawHumaRoute(api, op, handler)
}

// registerAPIV1RawHumaJSONRouteWithErrors is registerAPIV1RawHumaJSONRoute for
// an endpoint whose error statuses are part of its published contract rather
// than incidental. Declaring them makes the generated client model each one, so
// a consumer can branch on the `error` code in the body instead of decoding it
// by hand off an opaque status; the catch-all `default` response stays, so a
// status not listed here still decodes as an error.
func registerAPIV1RawHumaJSONRouteWithErrors[T any](
	api huma.API,
	operationID string,
	method string,
	path string,
	summary string,
	handler http.HandlerFunc,
	errorStatuses ...int,
) {
	op := rawAPIV1Operation(operationID, method, path, summary)
	op.Responses = jsonResponsesFor[T](api)
	for _, status := range errorStatuses {
		op.Responses[httpStatusKey(status)] = errorResponseFor(api)
	}
	registerRawHumaRoute(api, op, handler)
}

// registerAPIV1RawHumaOperationJSONRoute keeps the Operations error contract
// closed without changing the legacy error schema used by unrelated routes.
func registerAPIV1RawHumaOperationJSONRoute[T any](
	api huma.API,
	operationID string,
	method string,
	path string,
	summary string,
	handler http.HandlerFunc,
	errorStatuses ...int,
) {
	op := rawAPIV1Operation(operationID, method, path, summary)
	op.Responses = jsonResponsesFor[T](api)
	op.Responses["default"] = operationErrorResponseFor(api)
	for _, status := range errorStatuses {
		op.Responses[httpStatusKey(status)] = operationErrorResponseFor(api)
	}
	registerRawHumaRoute(api, op, handler)
}

func registerAPIV1RawHumaJSONRouteWithRequest[Req any, Resp any](
	api huma.API,
	operationID string,
	method string,
	path string,
	summary string,
	handler http.HandlerFunc,
	successStatuses ...int,
) {
	op := rawAPIV1Operation(operationID, method, path, summary)
	op.RequestBody = jsonRequestBodyFor[Req](api)
	op.Responses = jsonResponsesFor[Resp](api, successStatuses...)
	registerRawHumaRoute(api, op, handler)
}

//nolint:unparam // Retain method for symmetry with the other raw-route helpers and future non-GET binary endpoints.
func registerAPIV1RawHumaBinaryRoute(
	api huma.API,
	operationID string,
	method string,
	path string,
	summary string,
	contentType string,
	handler http.HandlerFunc,
	errorStatuses ...int,
) {
	op := rawAPIV1Operation(operationID, method, path, summary)
	op.Responses = binaryResponsesFor(api, contentType, errorStatuses...)
	registerRawHumaRoute(api, op, handler)
}

func registerAPIV1RawHumaBinaryRouteWithRequest[Req any](
	api huma.API,
	operationID string,
	method string,
	path string,
	summary string,
	contentType string,
	handler http.HandlerFunc,
	errorStatuses ...int,
) {
	op := rawAPIV1Operation(operationID, method, path, summary)
	op.RequestBody = jsonRequestBodyFor[Req](api)
	op.Responses = binaryResponsesFor(api, contentType, errorStatuses...)
	registerRawHumaRoute(api, op, handler)
}

func registerAPIV1RawHumaNDJSONRoute[T any](
	api huma.API,
	operationID string,
	method string,
	path string,
	summary string,
	handler http.HandlerFunc,
) {
	op := rawAPIV1Operation(operationID, method, path, summary)
	op.Responses = ndjsonResponsesFor[T](api)
	registerRawHumaRoute(api, op, handler)
}

func registerAPIV1RawHumaNDJSONRouteWithRequest[Req any, Resp any](
	api huma.API,
	operationID string,
	method string,
	path string,
	summary string,
	handler http.HandlerFunc,
) {
	op := rawAPIV1Operation(operationID, method, path, summary)
	op.RequestBody = jsonRequestBodyFor[Req](api)
	op.Responses = ndjsonResponsesFor[Resp](api)
	registerRawHumaRoute(api, op, handler)
}

func registerRawHumaJSONRoute[T any](api huma.API, op huma.Operation, handler http.HandlerFunc) {
	op.Responses = jsonResponsesFor[T](api)
	registerRawHumaRoute(api, op, handler)
}

func rawAPIV1Operation(operationID, method, path, summary string) huma.Operation {
	return withAPIKeySecurity(huma.Operation{
		OperationID: operationID,
		Method:      method,
		Path:        path,
		Tags:        []string{"API"},
		Summary:     summary,
		Errors:      []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusInternalServerError},
		Parameters:  rawRouteParameters(operationID),
	})
}

func rawRouteParameters(operationID string) []*huma.Param {
	switch operationID {
	case "searchChats":
		q := queryStringParam("q", "Name or title tokens; OR matching, exact matches ranked first", true)
		limit := queryIntegerParam("limit", "Maximum results (default 20, max 100)")
		minimum, maximum := float64(1), float64(100)
		limit.Schema.Minimum, limit.Schema.Maximum = &minimum, &maximum
		source := queryIntegerParam("source_id", "Restrict to one archived source")
		source.Schema.Minimum = &minimum
		return []*huma.Param{q, limit, source}
	case "listOperationRuns":
		kind := queryStringParam("kind", "Exact operation kind", false)
		kind.Schema.Enum = stringsToAny(operationKindValues())
		lane := queryStringParam("lane", "Exact semantic operation lane", false)
		lane.Schema.Enum = stringsToAny(operationLaneValues())
		state := queryStringParam("state", "Exact operation state", false)
		state.Schema.Enum = stringsToAny(operationStateValues())
		startedFrom := queryStringParam("started_from", "Inclusive canonical UTC RFC3339 lower bound", false)
		startedFrom.Schema.Format = "date-time"
		startedBefore := queryStringParam("started_before", "Exclusive canonical UTC RFC3339 upper bound", false)
		startedBefore.Schema.Format = "date-time"
		limit := queryIntegerParam("limit", "Maximum runs to return (default 25, max 100)")
		minimum, maximum := float64(1), float64(100)
		limit.Schema.Minimum, limit.Schema.Maximum = &minimum, &maximum
		return []*huma.Param{
			kind,
			lane,
			state,
			startedFrom,
			startedBefore,
			limit,
			queryStringParam("cursor", "Opaque cursor bound to this archive and the complete normalized filter set", false),
		}
	case "getOperationRun":
		return []*huma.Param{pathStringParam("id", "Opaque archive-bound operation run ID")}
	case "getCacheBuildStatus":
		return []*huma.Param{pathStringParam("job_id", "Analytics cache build job ID")}
	case "runQuery", "runArchiveQuery":
		return []*huma.Param{queryBooleanParam("fresh", "Request a background cache check including writes committed before this request")}
	case "getCLIStats":
		return cliScopeParams()
	case "getImportJob":
		return []*huma.Param{pathStringParam("job_id", "Historical import job ID")}
	case "searchCLI":
		return append([]*huma.Param{
			queryBooleanParam("include_snippet", "Include attachment names and bounded FTS match context"),
			queryStringParam("group_by", "Group results by conversation", false),
			queryStringParam("q", "Search query; full text accepts standalone pipe-separated OR alternatives", true),
			queryIntegerParam(limitParam, "Maximum number of rows to return"),
			queryIntegerParam("offset", "Zero-based row offset"),
			queryStringParam("message_type", "Message type filter; repeat or comma-separate for multiple values", false),
			queryStringParam("deletion_scope", "Source deletion scope: active (default), deleted, or any", false),
		}, cliScopeParams()...)
	case "searchMedia":
		return []*huma.Param{
			queryStringParam("q", "Words to find in recordings and attachments", true),
			queryStringParam("mode", "Search mode for recordings and attachments: lexical (default), semantic, or hybrid", false),
			queryIntegerParam("person_id", "Durable person ID"),
			queryIntegerParam("participant_id", "Observed participant ID; selects its current Explore identity cluster; mutually exclusive with person_id"),
			queryRefArrayParam("direction", "Person relation: from_person, to_person, or group"),
			queryIntegerParam(limitParam, "Maximum occurrences to return, default 20, max 100"),
		}
	case "getCLIMessage", "getCLIMessageRaw":
		return []*huma.Param{queryStringParam("id", "Message numeric ID or source message ID", true)}
	case "getCLIMessageOriginal":
		return []*huma.Param{
			queryIntegerParam("id", "Internal message ID"),
			queryIntegerParam("max_bytes", "Maximum decoded MIME bytes; omit for an unrestricted export"),
			queryStringParam("source_message_id", "Provider message ID", false),
			queryStringParam("account", "Source identifier that narrows the lookup", false),
		}
	case "getCLIMessageThread":
		return []*huma.Param{
			queryIntegerParam("id", "Internal ID of a message in the conversation"),
			queryStringParam("source_message_id", "Provider ID of a message in the conversation", false),
			queryStringParam("thread_id", "Provider conversation ID", false),
			queryStringParam("account", "Source identifier that narrows the lookup", false),
			queryBooleanParam("all", "Return fixed membership for the entire conversation; cannot be combined with limit or offset"),
			queryIntegerParam(limitParam, "Messages per page (default 100, max 500)"),
			queryIntegerParam("offset", "Messages to skip"),
		}
	case "getCLIAttachment":
		return []*huma.Param{queryStringParam("content_hash", "Attachment SHA-256 content hash", true)}
	case "exportCLIMessages":
		return []*huma.Param{
			queryStringParam("start", "Inclusive RFC3339 lower bound", true),
			queryStringParam("end", "Exclusive RFC3339 upper bound", true),
			queryRefArrayParam("message_type", "Exact message type to include (repeatable)"),
			queryRefArrayParam("source", "Source selector type:identifier from list-accounts (repeatable)"),
			queryIntegerParam("person_id", "Export messages for the durable person's bound participants"),
		}
	case "getCLICollection", "getCLICollectionMembers":
		return []*huma.Param{queryStringParam("name", "Collection name", true)}
	case "buildCLICache":
		return []*huma.Param{queryBooleanParam("full_rebuild", "Rebuild all cache files from scratch")}
	case "syncCLI":
		return []*huma.Param{
			queryBooleanParam("recover_expired_history", "Allow recovery when Gmail History expires"),
			queryBooleanParam("build-cache", "Build the analytics cache after sync even inside the interval"),
			queryBooleanParam("no-build-cache", "Skip the analytics cache refresh after sync"),
			queryStringParam("email", "Account email or display name to sync", false),
			queryIntegerParam("source_id", "Exact source ID to sync"),
			queryRefArrayParam("folder", "IMAP folder names to include (repeatable)"),
			queryRefArrayParam("skip-folder", "IMAP folder names to exclude (repeatable)"),
		}
	case "syncFullCLI":
		return []*huma.Param{
			queryBooleanParam("build-cache", "Build the analytics cache after sync even inside the interval"),
			queryBooleanParam("no-build-cache", "Skip the analytics cache refresh after sync"),
			queryStringParam("email", "Account email or display name to sync", false),
			queryIntegerParam("source_id", "Exact source ID to sync"),
			queryStringParam("query", "Gmail search query", false),
			queryStringParam("after", "Only messages on or after this YYYY-MM-DD date", false),
			queryStringParam("before", "Only messages before this YYYY-MM-DD date", false),
			queryIntegerParam(limitParam, "Maximum messages to sync"),
			queryBooleanParam("noresume", "Ignore checkpoints and start fresh"),
			queryBooleanParam("refresh_labels", "Refresh archived labels for one unrestricted Gmail source"),
			queryRefArrayParam("folder", "IMAP folder names to include (repeatable)"),
			queryRefArrayParam("skip-folder", "IMAP folder names to exclude (repeatable)"),
		}
	case "verifyCLI":
		return []*huma.Param{
			queryStringParam("email", "Account email to verify", true),
			queryIntegerParam("sample", "Number of messages to sample for MIME verification"),
			queryBooleanParam("skip_db_check", "Skip SQLite integrity check"),
			queryBooleanParam("json", "Emit JSON summary output"),
		}
	case "listMessages":
		return paginationParams("page", "page_size")
	case "getMessage", "listMessageRecordings":
		return []*huma.Param{pathIntegerParam("Message ID")}
	case "listMessageTasks", "createOrLinkMessageTask":
		params := []*huma.Param{pathIntegerParam("Archived email message ID")}
		if operationID == "createOrLinkMessageTask" {
			params = append(params, param("X-Request-Id", headerParamLocation, "string", "Browser-generated retry-stable request ID", true))
		}
		return params
	case "listIdentityMatchCandidates":
		return []*huma.Param{
			queryStringParam("state",
				"Candidate state filter (candidate, accepted, rejected, conflict); "+
					"repeat or comma-separate for multiple values", false),
			queryIntegerParam(limitParam, "Maximum candidates to return (default 100, max 500)"),
			queryIntegerParam("offset", "Zero-based candidate offset"),
		}
	case "getIdentityMatchCandidate", "reviewAcceptIdentityMatchCandidate",
		"reviewRejectIdentityMatchCandidate":
		return []*huma.Param{pathIntegerParam("Identity match candidate ID")}
	case "searchIntegrationTasks":
		return []*huma.Param{queryStringParam("q", "Task title search within the configured project; omit to list tasks", false)}
	case "unlinkMessageTask":
		return []*huma.Param{
			pathIntegerParam("Archived email message ID"),
			pathStringParam("task_id", "External task ID"),
		}
	case "getConversation":
		return []*huma.Param{
			pathIntegerParam("Conversation ID"),
			queryRequiredIntegerParam("anchor", "Selected message ID anchoring the chronological window"),
			queryIntegerParam("before", "Messages before the anchor (default 25, max 50)"),
			queryIntegerParam("after", "Messages after the anchor (default 25, max 50)"),
			queryStringParam("start",
				"Lower UTC bound, inclusive (RFC3339). Restricts the window, before/after "+
					"counts, and has_before/has_after to messages in [start, end)", false),
			queryStringParam("end",
				"Upper UTC bound, exclusive (RFC3339). Restricts the window, before/after "+
					"counts, and has_before/has_after to messages in [start, end)", false),
		}
	case "listDeletions":
		return []*huma.Param{queryStringParam("status",
			"Filter manifests by status (pending, in_progress, completed, failed, cancelled)", false)}
	case "cancelCLIRun":
		return []*huma.Param{pathStringParam("id", "CLI run ID")}
	case "getDeletion", "cancelDeletion":
		return []*huma.Param{pathStringParam("id", "Deletion manifest ID")}
	case "getAttachment":
		return []*huma.Param{pathIntegerParam("Attachment ID")}
	case "getFile", "getFileContent":
		return []*huma.Param{pathIntegerParam("File attachment ID")}
	case "getParticipant", "getParticipantTimeline", "getParticipantContextSummary", "searchParticipantFiles", "listParticipantInboxes":
		return []*huma.Param{pathIntegerParam("Observed participant cluster member ID")}
	case "getRelationshipTimeline", "getRelationshipCalendar":
		return []*huma.Param{pathIntegerParam("Any member participant ID of the counterpart's identity cluster")}
	case "getDomain", "getDomainTimeline", "getDomainContextSummary", "searchDomainFiles":
		return []*huma.Param{pathStringParam("domain", "Exact normalized domain fact")}
	case "getAttachmentContent":
		return []*huma.Param{pathStringParam("hash", "Attachment SHA-256 content hash")}
	case "getMessageInlinePart":
		return []*huma.Param{
			pathIntegerParam("Message ID"),
			queryStringParam("cid", "Inline MIME Content-ID", true),
		}
	case "searchMessages":
		return mergeParams([]*huma.Param{
			queryStringParam("q", "Search query; fts (and auto when falling back to fts) accepts standalone pipe-separated OR alternatives; vector and hybrid read pipes as text", true),
			queryStringParam("mode", "Search mode: fts, vector, hybrid, or auto. auto runs hybrid when vector search is ready and falls back to fts otherwise. fts accepts standalone pipe-separated OR alternatives; vector and hybrid read pipes as text. conversation_id applies in every mode; other structured filter parameters require vector or hybrid execution", false),
			queryIntegerParam("page", "One-based page number (default 1; values below 1 are clamped to 1). Rejected above 1 in vector or hybrid mode; converted to offset in auto mode when offset is omitted or 0. Non-numeric values are rejected with 400."),
			queryIntegerParam("page_size", "Page size (default 20, max 100 for fts; out-of-range values are clamped). Non-numeric values are rejected with 400."),
			queryIntegerParam("offset", "Zero-based ranking offset for vector, hybrid, or auto search (default 0)"),
			queryBooleanParam("explain", "Include score explanation when hybrid or vector search runs"),
			queryBooleanParam("include_matches", "Include scored semantic chunk excerpts when hybrid or vector search runs"),
			queryNumberParam("min_score", "Minimum chunk score for included excerpts; does not filter ranked messages"),
			queryStringParam("message_type", "Message type filter; repeat or comma-separate for multiple values", false),
		}, scopeParams(), semanticMessageFilterParams())
	case "getAggregates":
		return append([]*huma.Param{
			queryStringParam("view_type", "Aggregate view type", false),
		}, aggregateOptionParams()...)
	case "getSubAggregates":
		// Aggregate params first so the sort/limit docs reflect
		// parseAggregateOptions (the handler's actual source for those
		// values) rather than the message-filter sort enum, which the
		// sub-aggregate endpoint does not accept.
		return append([]*huma.Param{
			queryStringParam("view_type", "Aggregate view type", true),
		}, mergeParams(aggregateOptionParams(), messageFilterParams())...)
	case "filterMessages":
		return messageFilterParams()
	case "listChangedMessages":
		return changesParams()
	case "getGmailIDsByFilter":
		return append(messageFilterParams(),
			queryStringParam("q", "Structured search query", false),
			queryStringParam("search_mode", "Search mode: fast, deep, or aggregate; required with q", false),
			queryIntegerParam("max_results", "Maximum results for bounded search-aware deletion resolution (max 100001)"),
			queryStringParam("view_type", "Aggregate view type; required for aggregate search", false),
			queryStringParam("aggregate_key", "Displayed aggregate row key; required for aggregate search", false),
		)
	case "searchMessagesByDomains":
		return []*huma.Param{
			queryIntegerParam("source_id", "Source account ID"),
			queryIntegerArrayParam("source_ids", "Source account IDs"),
			queryStringParam("domains", "Comma-separated participant domains", true),
			queryStringParam("after", "Lower date/time bound (RFC3339 or YYYY-MM-DD)", false),
			queryStringParam("before", "Upper date/time bound (RFC3339 or YYYY-MM-DD)", false),
			queryIntegerParam("offset", "Zero-based row offset"),
			queryIntegerParam(limitParam, "Maximum number of rows to return"),
		}
	case "findSimilarMessages":
		return []*huma.Param{
			queryRequiredIntegerParam("message_id", "Seed message ID"),
			queryIntegerParam(limitParam, "Maximum number of rows to return"),
			queryIntegerParam("source_id", "Restrict to one archived source"),
			queryStringParam("account", "Account email or configured source identifier", false),
			queryStringParam("account_scopes", "JSON list of account scopes that intersect, for structured clients", false),
			queryStringParam("message_type", "Message type filter", false),
			queryStringParam("after", "Lower date/time bound (RFC3339 or YYYY-MM-DD)", false),
			queryStringParam("before", "Upper date/time bound (RFC3339 or YYYY-MM-DD)", false),
			queryBooleanParam("has_attachment", "Only include messages with attachments"),
		}
	case "getTotalStats":
		return mergeParams([]*huma.Param{
			queryIntegerArrayParam("source_ids", "Source IDs; repeat the parameter for multiple sources"),
			queryStringParam("search_query", "Search query; full text accepts standalone pipe-separated OR alternatives", false),
			queryBooleanParam("search_scope", "Include all message types when the search has no explicit message_type"),
			queryStringParam("group_by", "Aggregate view type for grouping", false),
		}, messageFilterScopeParams())
	case "fastSearch":
		params := append([]*huma.Param{
			queryStringParam("group_by", "Group results by conversation", false),
			queryStringParam("q", "Search query; full text accepts standalone pipe-separated OR alternatives", true),
			queryStringParam("view_type", "Request aggregate stats grouped by this view; omit to skip stats", false),
		}, messageFilterParams()...)
		return params
	case "deepSearch":
		filterParams := messageFilterParams()
		for _, parameter := range filterParams {
			switch parameter.Name {
			case "source_ids":
				parameter.Description += "; not supported by deep search"
			case "sender", "sender_name", recipientParam, "recipient_name", "domain", "label",
				"time_period", "conversation_id",
				"empty_targets", "message_type", "list_id":
				parameter.Description += "; not supported when scope=body"
			}
		}
		return append([]*huma.Param{
			queryStringParam("group_by", "Group results by conversation (requires scope=body)", false),
			queryStringParam("q", "Search query; full text accepts standalone pipe-separated OR alternatives", true),
			queryStringParam("scope", "Exact search scope: body; omit for composite full-text search", false),
		}, filterParams...)
	case "listTextConversations":
		return textFilterParams()
	case "getTextAggregates":
		return append([]*huma.Param{
			queryStringParam("view_type", "Text aggregate view type", false),
			queryStringParam("sort", "Sort field: count or name", false),
			queryStringParam("direction", "Sort direction: asc or desc", false),
			queryIntegerParam(limitParam, "Maximum number of rows to return"),
			queryStringParam("time_granularity", "Time bucket granularity", false),
			queryIntegerParam("source_id", "Source ID"),
			queryStringParam("search_query", "Search query", false),
			queryStringParam("after", "Lower date/time bound (RFC3339 or YYYY-MM-DD)", false),
			queryStringParam("before", "Upper date/time bound (RFC3339 or YYYY-MM-DD)", false),
		}, textDrillParams()...)
	case "listTextConversationMessages":
		return append([]*huma.Param{
			pathIntegerParam("Conversation ID"),
			queryStringParam("search_query", "Full-text search within the conversation", false),
		}, textFilterParams()...)
	case "searchTextMessages":
		return []*huma.Param{
			queryIntegerParam("source_id", "Source ID"),
			queryStringParam("q", "Search query", true),
			queryIntegerParam("offset", "Zero-based row offset"),
			queryIntegerParam(limitParam, "Maximum number of rows to return"),
		}
	case "getTextStats":
		return append([]*huma.Param{
			queryIntegerParam("source_id", "Source ID"),
			queryStringParam("search_query", "Search query", false),
		}, textDrillParams()...)
	case "listSourceStatus":
		return []*huma.Param{queryStringParam("source_type", "Restrict to one source type", false)}
	case "listSourceIdentities", "repairAccountAttribution":
		return []*huma.Param{pathNamedIntegerParam("source_id", "Source ID")}
	case "triggerSync":
		return []*huma.Param{
			pathStringParam("account", "Account email or configured source identifier"),
			queryStringParam("source_type", "Source type; required to trigger a generic (non-account) source", false),
		}
	case "uploadToken":
		return []*huma.Param{pathStringParam("email", "Account email address")}
	case "revokeAgentToken":
		return []*huma.Param{pathStringParam("id", "Agent grant ID to revoke")}
	default:
		return nil
	}
}

func stringsToAny(values []string) []any {
	result := make([]any, 0, len(values))
	for _, value := range values {
		result = append(result, value)
	}
	return result
}

func cliScopeParams() []*huma.Param {
	return append(scopeParams(), queryIntegerParam("source_id", "Restrict to one source ID; cannot be combined with account or collection"))
}

func scopeParams() []*huma.Param {
	return []*huma.Param{
		queryStringParam("account", "Restrict to one account/source", false),
		queryStringParam("collection", "Restrict to one collection", false),
	}
}

func paginationParams(pageName, pageSizeName string) []*huma.Param {
	return []*huma.Param{
		queryIntegerParam(pageName, "One-based page number (default 1; values below 1 are clamped to 1). Non-numeric values are rejected with 400."),
		queryIntegerParam(pageSizeName, "Page size (default 20, max 100; out-of-range values are clamped). Non-numeric values are rejected with 400."),
	}
}

func aggregateOptionParams() []*huma.Param {
	return []*huma.Param{
		queryStringParam("account_scopes", "JSON list of account scopes that intersect, for structured clients", false),
		queryStringParam("sort", "Sort field: count, size, attachment_size, or name", false),
		queryStringParam("direction", "Sort direction: asc or desc", false),
		queryIntegerParam(limitParam, "Maximum number of rows to return (default 100; values below 1 fall back to the default)"),
		queryStringParam("time_granularity", "Time bucket granularity", false),
		queryIntegerParam("source_id", "Source ID"),
		queryIntegerArrayParam("source_ids", "Source IDs; repeat or comma-separate values"),
		queryBooleanParam("attachments_only", "Only include messages with attachments"),
		queryBooleanParam("hide_deleted", "Exclude deleted messages"),
		queryStringParam("search_query", "Search query; full text accepts standalone pipe-separated OR alternatives", false),
		queryStringParam("after", "Lower date/time bound (RFC3339 or YYYY-MM-DD)", false),
		queryStringParam("before", "Upper date/time bound (RFC3339 or YYYY-MM-DD)", false),
	}
}

func messageFilterParams() []*huma.Param {
	return append(messageFilterScopeParams(),
		queryIntegerParam("offset", "Zero-based row offset"),
		queryIntegerParam(limitParam, "Maximum number of rows to return (default and max 500; larger values are clamped)"),
		queryStringParam("sort", "Sort field: date, size, or subject", false),
		queryStringParam("direction", "Sort direction: asc or desc", false),
	)
}

func messageFilterScopeParams() []*huma.Param {
	return []*huma.Param{
		queryStringParam("account_scopes", "JSON list of account scopes that intersect, for structured clients", false),
		queryStringParam("sender", "Sender email/address filter", false),
		queryStringParam("sender_name", "Sender display-name filter", false),
		queryStringParam(recipientParam, "Recipient email/address filter", false),
		queryStringParam("recipient_name", "Recipient display-name filter", false),
		queryStringParam("domain", "Domain filter", false),
		queryStringParam("label", "Label filter", false),
		queryStringParam("list_id", "Exact case-insensitive RFC 2919 List-Id filter", false),
		queryStringParam("message_type", "Message type filter", false),
		queryStringParam("time_period", "Named time period", false),
		queryStringParam("time_granularity", "Time bucket granularity", false),
		queryIntegerParam("conversation_id", "Conversation ID"),
		queryIntegerParam("source_id", "Source ID"),
		queryIntegerArrayParam("source_ids", "Source IDs; repeat or comma-separate values"),
		queryBooleanParam("attachments_only", "Only include messages with attachments"),
		queryBooleanParam("hide_deleted", "Exclude deleted messages"),
		queryStringParam("after", "Lower date/time bound (RFC3339 or YYYY-MM-DD)", false),
		queryStringParam("before", "Upper date/time bound (RFC3339 or YYYY-MM-DD)", false),
		queryStringParam("empty_targets", "Comma-separated aggregate view names to match empty values", false),
	}
}

func semanticMessageFilterParams() []*huma.Param {
	return []*huma.Param{
		queryIntegerParam("conversation_id", "Exact conversation ID (all search modes)"),
		queryStringParam("sender", "Exact sender email/address filter (vector or hybrid mode only)", false),
		queryStringParam(recipientParam, "Exact recipient email filter across to, cc, and bcc (vector or hybrid mode only)", false),
		queryStringParam("domain", "Exact sender domain filter (vector or hybrid mode only)", false),
		queryStringParam("label", "Exact case-insensitive label filter (vector or hybrid mode only)", false),
		queryStringParam("list_id", "Exact case-insensitive RFC 2919 List-Id filter (vector or hybrid mode only)", false),
		queryStringParam("account_scopes", "JSON list of account scopes that intersect (vector or hybrid mode only)", false),
		queryStringParam("time_period", "Calendar period in YYYY, YYYY-MM, or YYYY-MM-DD format (vector or hybrid mode only)", false),
		queryStringParam("time_granularity", "Time bucket granularity (vector or hybrid mode only)", false),
		queryIntegerParam("source_id", "Exact source ID (vector or hybrid mode only)"),
		queryBooleanParam("attachments_only", "Only include messages with attachments (vector or hybrid mode only)"),
		queryStringParam("after", "Lower date/time bound (RFC3339 or YYYY-MM-DD; vector or hybrid mode only)", false),
		queryStringParam("before", "Upper date/time bound (RFC3339 or YYYY-MM-DD; vector or hybrid mode only)", false),
	}
}

// changesParams documents the content-change feed's cursor. It is opaque so
// that what the feed tracks can change without breaking consumers: nothing
// outside this server is allowed to depend on its contents.
func changesParams() []*huma.Param {
	return []*huma.Param{
		queryIntegerParam("person_id", "Only messages sent by a linked identity of this person"),
		queryIntegerArrayParam("source_id", "Source IDs; repeat for multiple sources (maximum 50)"),
		queryIntegerArrayParam("conversation_id", "Conversation IDs; repeat for multiple conversations (maximum 50)"),
		queryBooleanParam("incoming_only", "Best-effort incoming filter; direction corrections alone do not redeliver changes"),
		queryStringParam("cursor",
			"Opaque cursor from the next_cursor of the previous response, sent back "+
				"verbatim. Do not parse, construct, compare, or order it; its contents may "+
				"change without notice. Omit, or send it empty, to start from the beginning "+
				"of the archive. The token is not authenticated: the server does not sign "+
				"it and cannot tell one it issued from a well-formed one you built, so a "+
				"fabricated cursor naming this archive is accepted and simply moves your "+
				"own position. Rejected with 400 invalid_cursor, rather than read as the "+
				"beginning: a token the server cannot read, one carrying a cursor format "+
				"this build does not speak, and one issued against a different archive", false),
		// No published minimum/maximum: the handler clamps rather than rejects,
		// so a range in the schema would make a generated client refuse
		// requests the server answers with 200 and would contradict this
		// description. Every other clamping limit in this API is unbounded in
		// the schema for the same reason.
		queryIntegerParam(limitParam,
			"Maximum number of rows to return (default 100, max 500; values below 1 fall back to the default)"),
	}
}

func textDrillParams() []*huma.Param {
	return []*huma.Param{
		queryStringParam("contact_phone", "Sender phone/address filter", false),
		queryStringParam("contact_name", "Sender display-name filter", false),
		queryStringParam("source_type", "Source type filter", false),
		queryStringParam("label", "Label filter", false),
		queryStringParam("time_period", "Named time period", false),
	}
}

func textFilterParams() []*huma.Param {
	return []*huma.Param{
		queryIntegerParam("source_id", "Source ID"),
		queryIntegerArrayParam("participant_id", "Exact participant cluster member IDs"),
		queryStringParam("contact_phone", "Sender phone/address filter", false),
		queryStringParam("contact_name", "Sender display-name filter", false),
		queryStringParam("source_type", "Source type filter", false),
		queryStringParam("label", "Label filter", false),
		queryStringParam("time_period", "Named time period", false),
		queryStringParam("time_granularity", "Time bucket granularity", false),
		queryStringParam("after", "Lower date/time bound (RFC3339 or YYYY-MM-DD)", false),
		queryStringParam("before", "Upper date/time bound (RFC3339 or YYYY-MM-DD)", false),
		queryIntegerParam("offset", "Zero-based row offset"),
		queryIntegerParam(limitParam, "Maximum number of rows to return"),
		queryStringParam("sort", "Sort field: last_message, count, or name", false),
		queryStringParam("direction", "Sort direction: asc or desc", false),
	}
}

func mergeParams(groups ...[]*huma.Param) []*huma.Param {
	seen := map[string]struct{}{}
	merged := []*huma.Param{}
	for _, group := range groups {
		for _, p := range group {
			key := p.In + "\x00" + p.Name
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			merged = append(merged, p)
		}
	}
	return merged
}

func pathStringParam(name, doc string) *huma.Param {
	return param(name, pathKey, huma.TypeString, doc, true)
}

func pathIntegerParam(doc string) *huma.Param {
	return pathNamedIntegerParam("id", doc)
}

func pathNamedIntegerParam(name, doc string) *huma.Param {
	p := param(name, pathKey, huma.TypeInteger, doc, true)
	p.Schema.Format = formatInt64
	return p
}

func queryStringParam(name, doc string, required bool) *huma.Param {
	return param(name, queryParamLocation, huma.TypeString, doc, required)
}

func queryIntegerParam(name, doc string) *huma.Param {
	p := param(name, queryParamLocation, huma.TypeInteger, doc, false)
	p.Schema.Format = formatInt64
	return p
}

func queryIntegerArrayParam(name, doc string) *huma.Param {
	p := param(name, queryParamLocation, huma.TypeArray, doc, false)
	p.Schema.Items = &huma.Schema{Type: huma.TypeInteger, Format: formatInt64}
	return p
}

func queryRefArrayParam(name, doc string) *huma.Param {
	p := param(name, queryParamLocation, huma.TypeArray, doc, false)
	p.Schema.Items = &huma.Schema{Type: huma.TypeString}
	return p
}

func queryRequiredIntegerParam(name, doc string) *huma.Param {
	p := queryIntegerParam(name, doc)
	p.Required = true
	return p
}

func queryBooleanParam(name, doc string) *huma.Param {
	return param(name, queryParamLocation, huma.TypeBoolean, doc, false)
}

func queryNumberParam(name, doc string) *huma.Param {
	return param(name, queryParamLocation, huma.TypeNumber, doc, false)
}

func param(name, in, typ, doc string, required bool) *huma.Param {
	return &huma.Param{
		Name:        name,
		In:          in,
		Description: doc,
		Required:    required,
		Schema:      &huma.Schema{Type: typ},
	}
}

func jsonRequestBodyFor[T any](api huma.API) *huma.RequestBody {
	return &huma.RequestBody{
		Required: true,
		Content: map[string]*huma.MediaType{
			applicationJSONMediaType: {Schema: schemaFor[T](api)},
		},
	}
}

func jsonResponsesFor[T any](api huma.API, successStatuses ...int) map[string]*huma.Response {
	if len(successStatuses) == 0 {
		successStatuses = []int{http.StatusOK}
	}
	responses := make(map[string]*huma.Response, len(successStatuses)+1)
	for _, status := range successStatuses {
		responses[httpStatusKey(status)] = &huma.Response{
			Description: http.StatusText(status),
			Content: map[string]*huma.MediaType{
				applicationJSONMediaType: {Schema: schemaFor[T](api)},
			},
		}
	}
	responses["default"] = errorResponseFor(api)
	return responses
}

func oneOfJSONResponses(api huma.API, responseTypes ...reflect.Type) map[string]*huma.Response {
	oneOf := make([]*huma.Schema, 0, len(responseTypes))
	for _, typ := range responseTypes {
		oneOf = append(oneOf, api.OpenAPI().Components.Schemas.Schema(typ, true, ""))
	}
	return map[string]*huma.Response{
		httpStatusKey(http.StatusOK): {
			Description: http.StatusText(http.StatusOK),
			Content: map[string]*huma.MediaType{
				applicationJSONMediaType: {Schema: &huma.Schema{OneOf: oneOf}},
			},
		},
		"default": errorResponseFor(api),
	}
}

func binaryResponsesFor(api huma.API, contentType string, errorStatuses ...int) map[string]*huma.Response {
	responses := map[string]*huma.Response{
		httpStatusKey(http.StatusOK): {
			Description: http.StatusText(http.StatusOK),
			Content: map[string]*huma.MediaType{
				contentType: {Schema: &huma.Schema{Type: huma.TypeString, Format: "binary"}},
			},
		},
		"default": errorResponseFor(api),
	}
	for _, status := range errorStatuses {
		responses[httpStatusKey(status)] = errorResponseFor(api)
	}
	return responses
}

func ndjsonResponsesFor[T any](api huma.API) map[string]*huma.Response {
	return map[string]*huma.Response{
		httpStatusKey(http.StatusOK): {
			Description: http.StatusText(http.StatusOK),
			Content: map[string]*huma.MediaType{
				"application/x-ndjson": {Schema: schemaFor[T](api)},
			},
		},
		"default": errorResponseFor(api),
	}
}

func searchErrorResponseFor(api huma.API) *huma.Response {
	return &huma.Response{
		Description: http.StatusText(http.StatusServiceUnavailable),
		Content: map[string]*huma.MediaType{
			applicationJSONMediaType: {Schema: schemaFor[SearchErrorResponse](api)},
		},
	}
}

func errorResponseFor(api huma.API) *huma.Response {
	return &huma.Response{
		Description: "Error",
		Content: map[string]*huma.MediaType{
			applicationJSONMediaType: {Schema: schemaFor[ErrorResponse](api)},
		},
	}
}

func operationErrorResponseFor(api huma.API) *huma.Response {
	return &huma.Response{
		Description: "Error",
		Content: map[string]*huma.MediaType{
			applicationJSONMediaType: {Schema: schemaFor[OperationErrorResponse](api)},
		},
	}
}

func schemaFor[T any](api huma.API) *huma.Schema {
	return api.OpenAPI().Components.Schemas.Schema(reflect.TypeFor[T](), true, "")
}

func registerRawHumaRoute(api huma.API, op huma.Operation, handler http.HandlerFunc) {
	if op.RequestBody != nil && len(op.RequestBody.Content) > 0 {
		handler = enforceRequestMediaType(op.RequestBody.Content, handler)
	}
	if op.Responses == nil {
		status := http.StatusOK
		if op.Method == http.MethodHead {
			status = http.StatusOK
		}
		op.Responses = rawHumaResponses(status)
	}

	if documenter, ok := api.(huma.OperationDocumenter); ok {
		documenter.DocumentOperation(&op)
	} else if !op.Hidden {
		api.OpenAPI().AddOperation(&op)
	}

	handlerWithMiddleware := api.Middlewares().Handler(op.Middlewares.Handler(func(ctx huma.Context) {
		req, w := humago.Unwrap(ctx)
		handler(w, req)
	}))
	api.Adapter().Handle(&op, handlerWithMiddleware)
}

func rawHumaResponses(successStatuses ...int) map[string]*huma.Response {
	responses := make(map[string]*huma.Response, len(successStatuses)+1)
	for _, status := range successStatuses {
		responses[httpStatusKey(status)] = &huma.Response{Description: http.StatusText(status)}
	}
	responses["default"] = &huma.Response{Description: "Error"}
	return responses
}

func httpStatusKey(status int) string {
	return strconv.Itoa(status)
}
