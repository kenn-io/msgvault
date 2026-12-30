package cmd

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/doordash-oss/oapi-codegen-dd/v3/pkg/runtime"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/apiprotocol"
	"go.kenn.io/msgvault/internal/daemonclient"
	mcpserver "go.kenn.io/msgvault/internal/mcp"
	"go.kenn.io/msgvault/internal/mcp/download"
	"go.kenn.io/msgvault/pkg/client/generated"
)

const invalidArguments = "invalid_arguments"

type daemonMCPOperations struct {
	now       func() time.Time
	client    *daemonclient.Client
	supported []string
	delegated bool
	// mergeRowPageSize overrides mcpserver.MergeDetailPageRows when positive.
	mergeRowPageSize int
}

func mcpHasRoute(capabilities *apiprotocol.MCPCapabilities, id, method, path string, query ...string) bool {
	if capabilities == nil {
		return false
	}
	for _, route := range capabilities.Routes {
		if route.OperationID != id || route.Method != method || route.Path != path {
			continue
		}
		for _, name := range query {
			if !slices.Contains(route.QueryParameters, name) {
				return false
			}
		}
		return true
	}
	return false
}

func newDaemonMCPOperations(client *daemonclient.Client, capabilities *apiprotocol.MCPCapabilities) *daemonMCPOperations {
	backend := &daemonMCPOperations{client: client, now: time.Now}
	if capabilities == nil {
		return backend
	}
	hasRoute := func(id, method, path string, query ...string) bool {
		return mcpHasRoute(capabilities, id, method, path, query...)
	}
	if hasRoute("getSchedulerStatus", http.MethodGet, "/api/v1/scheduler/status") {
		backend.supported = append(backend.supported, "get_source_scheduler_status")
	}
	if hasRoute("triggerSync", http.MethodPost, "/api/v1/sync/{account}", "source_type") && hasRoute("listSourceStatus", http.MethodGet, "/api/v1/sources/status", "source_type") {
		backend.supported = append(backend.supported, "sync_source")
	}
	backend.supported = append(backend.supported, deletionReviewMCPCapabilities(hasRoute)...)
	backend.supported = append(backend.supported, deletionSelectionMCPCapabilities(hasRoute, capabilities)...)
	backend.supported = append(backend.supported, importJobMCPCapabilities(hasRoute, capabilities)...)
	if hasRoute("runCLI", http.MethodPost, "/api/v1/cli/run") {
		backend.supported = append(backend.supported, "export_person_messages")
		if slices.Contains(capabilities.CLIContracts, apiprotocol.MCPCLIContractPeopleSweep) {
			backend.supported = append(backend.supported, "get_people_sweep_status", "list_people_sweep_history", "run_people_sweep")
		}
	}
	backend.supported = append(backend.supported, personBriefMCPCapabilities(hasRoute, capabilities)...)
	backend.supported = append(backend.supported, loopMCPCapabilities(hasRoute, capabilities)...)
	backend.supported = append(backend.supported, sourceMCPCapabilities(hasRoute, capabilities)...)
	backend.supported = append(backend.supported, enrichmentMCPCapabilities(hasRoute, capabilities)...)
	backend.supported = append(backend.supported, personRecordCapabilities(hasRoute, capabilities)...)
	backend.supported = append(backend.supported, recordAttributeMCPCapabilities(hasRoute, capabilities)...)
	backend.supported = append(backend.supported, operationRunMCPCapabilities(hasRoute)...)
	backend.supported = append(backend.supported, documentMCPCapabilities(hasRoute)...)
	backend.supported = append(backend.supported, cardDAVMCPCapabilities(hasRoute, capabilities)...)
	backend.supported = append(backend.supported, relationshipRecordCapabilities(hasRoute, capabilities)...)
	backend.supported = append(backend.supported, mergeRecoveryCapabilities(hasRoute, capabilities)...)
	backend.supported = append(backend.supported, personFactMCPCapabilities(hasRoute)...)
	return backend
}

func hasRoute(capabilities *apiprotocol.MCPCapabilities, id, method, path string, query ...string) bool {
	if capabilities == nil {
		return false
	}
	for _, route := range capabilities.Routes {
		if route.OperationID != id || route.Method != method || route.Path != path {
			continue
		}
		for _, name := range query {
			if !slices.Contains(route.QueryParameters, name) {
				return false
			}
		}
		return true
	}
	return false
}

func (b *daemonMCPOperations) capabilities() []string { return slices.Clone(b.supported) }

func (b *daemonMCPOperations) ExecuteOperation(ctx context.Context, name string, args map[string]any) (*mcpserver.OperationResult, error) {
	if !slices.Contains(b.supported, name) {
		return operationFailure("operation_not_supported", false), nil
	}
	switch name {
	case "export_person_messages":
		return b.exportPersonMessages(ctx, args)
	case "get_source_scheduler_status":
		return readMCPOperationJSON[generated.SchedulerStatusResponse](ctx, b.client, http.MethodGet, "/api/v1/scheduler/status", nil, http.StatusOK)
	case "sync_source":
		account, sourceType, err := mcpSyncArguments(args)
		if err != nil {
			return operationFailure("invalid_source", false), nil //nolint:nilerr // Invalid arguments become a fixed structured tool refusal.
		}
		return readMCPOperationJSON[generated.TriggerSyncResponse](ctx, b.client, http.MethodPost, "/api/v1/sync/{account}", &generated.TriggerSyncRequestOptions{PathParams: &generated.TriggerSyncPath{Account: account}, Query: &generated.TriggerSyncQuery{SourceType: &sourceType}}, http.StatusAccepted)
	default:
		if result, handled, err := b.executePersonFactOperation(ctx, name, args); handled {
			return result, err
		}
		if result, handled := b.executePeopleSweep(ctx, name, args); handled {
			return result, nil
		}
		if result, handled, err := b.executeCardDAVOperation(ctx, name, args); handled {
			return result, err
		}
		if result, handled, err := b.executePersonRecord(ctx, name, args); handled {
			return result, err
		}
		if result, handled, err := b.executeDeletionReviewOperation(ctx, name, args); handled {
			return result, err
		}
		if result, handled, err := b.executeImportJob(ctx, name, args); handled {
			return result, err
		}
		if result, handled, err := b.executeRecordAttributeOperation(ctx, name, args); handled {
			return result, err
		}
		if result, handled, err := b.executeOperationRunRead(ctx, name, args); handled {
			return result, err
		}
		if result, handled, err := b.executeDocumentOperation(ctx, name, args); handled {
			return result, err
		}
		if result, handled, err := b.executeRelationshipWrite(ctx, name, args); handled {
			return result, err
		}
		if result, handled, err := b.executePersonBriefOperation(ctx, name, args); handled {
			return result, err
		}
		if result, handled, err := b.executeLoopOperation(ctx, name, args); handled {
			return result, err
		}
		if result, handled, err := b.executeEnrichmentOperation(ctx, name, args); handled {
			return result, err
		}
		if result, handled, err := b.executeSourceOperation(ctx, name, args); handled {
			return result, err
		}
		if result, handled, err := b.executeMergeRecovery(ctx, name, args); handled {
			return result, err
		}
		return operationFailure("operation_not_supported", false), nil
	}
}

func (b *daemonMCPOperations) OperationDisclosure(ctx context.Context, name string, args map[string]any) (string, error) {
	if slices.Contains(b.supported, name) {
		if disclosure, handled, err := b.personFactOperationDisclosure(name, args); handled {
			return disclosure, err
		}
		if disclosure, handled, err := b.peopleSweepDisclosure(ctx, name, args); handled {
			return disclosure, err
		}
		if disclosure, handled, err := b.cardDAVOperationDisclosure(ctx, name, args); handled {
			return disclosure, err
		}
		if disclosure, handled, err := importJobDisclosure(name, args); handled {
			return disclosure, err
		}
		if disclosure, handled, err := b.personRecordDisclosure(ctx, name, args); handled {
			return disclosure, err
		}
		if disclosure, handled, err := b.recordAttributeDisclosure(ctx, name, args); handled {
			return disclosure, err
		}
		if disclosure, handled, err := b.relationshipDisclosure(ctx, name, args); handled {
			return disclosure, err
		}
		if disclosure, handled, err := b.personBriefDisclosure(name, args); handled {
			return disclosure, err
		}
		if disclosure, handled, err := b.loopOperationDisclosure(name, args); handled {
			return disclosure, err
		}
		if disclosure, handled, err := b.enrichmentOperationDisclosure(ctx, name, args); handled {
			return disclosure, err
		}
		if disclosure, handled, err := b.sourceOperationDisclosure(ctx, name, args); handled {
			return disclosure, err
		}
		if disclosure, handled, err := b.mergeRecoveryDisclosure(ctx, name, args); handled {
			return disclosure, err
		}
	}
	if name != "sync_source" || !slices.Contains(b.supported, name) {
		return "", &mcpserver.OperationRefusalError{Code: "operation_not_supported"}
	}
	account, sourceType, err := mcpSyncArguments(args)
	if err != nil {
		return "", &mcpserver.OperationRefusalError{Code: "invalid_source"}
	}
	result, err := readMCPOperationJSON[generated.SourceStatusResponse](ctx, b.client, http.MethodGet, "/api/v1/sources/status", &generated.ListSourceStatusRequestOptions{Query: &generated.ListSourceStatusQuery{SourceType: &sourceType}}, http.StatusOK)
	if err != nil {
		return "", err
	}
	if result.IsError {
		return "", busyOrRefusal(result, "source_status_unavailable")
	}
	status, ok := result.Output.(generated.SourceStatusResponse)
	if !ok {
		return "", errors.New("unexpected source status result")
	}
	for _, source := range status.Sources {
		if source.Identifier != account || source.SourceType != sourceType {
			continue
		}
		if !source.CanSync {
			_, generic := api.SchedulerJobNameForSource(sourceType, account)
			// Generic jobs accept follow-up requests while running or queued.
			if !generic || !source.Scheduled || source.SyncUnavailableReason == nil || *source.SyncUnavailableReason != "sync_already_running" {
				return "", &mcpserver.OperationRefusalError{Code: "source_not_schedulable"}
			}
		}
		disclosure := struct {
			Operation  string `json:"operation"`
			SourceID   int64  `json:"source_id"`
			SourceType string `json:"source_type"`
			Identifier string `json:"identifier"`
			Scope      string `json:"scope"`
			Acceptance string `json:"acceptance"`
		}{"sync_source", source.ID, sourceType, account, "configured scheduler scope; generic source jobs synchronize the shared configured sources of this type", "acceptance schedules work; it is not completion"}
		data, err := json.Marshal(disclosure, json.Deterministic(true))
		return string(data), err
	}
	return "", &mcpserver.OperationRefusalError{Code: "not_found"}
}

func mcpSyncArguments(args map[string]any) (string, string, error) {
	account, ok := args["account"].(string)
	if !ok || strings.TrimSpace(account) == "" {
		return "", "", errors.New("missing source identifier")
	}
	sourceType, ok := args["source_type"].(string)
	if !ok || strings.TrimSpace(sourceType) == "" {
		return "", "", errors.New("missing source type")
	}
	return account, sourceType, nil
}

type operationFailureOutput struct {
	Error                     string `json:"error"`
	OperationMayHaveCompleted bool   `json:"operation_may_have_completed"`
}

func operationFailure(code string, uncertain bool) *mcpserver.OperationResult {
	return &mcpserver.OperationResult{IsError: true, Output: operationFailureOutput{
		Error:                     code,
		OperationMayHaveCompleted: uncertain,
	}}
}

func busyOperationFailure(busy *daemonclient.OperationInProgressError) *mcpserver.OperationResult {
	result := operationFailure(busy.APIErrorCode(), false)
	result.Text = busy.Error()
	return result
}

func operationContextRefusal(result *mcpserver.OperationResult) *mcpserver.OperationRefusalError {
	if result != nil {
		if failure, ok := result.Output.(operationFailureOutput); ok && !failure.OperationMayHaveCompleted {
			return &mcpserver.OperationRefusalError{Code: failure.Error, Text: result.Text}
		}
	}
	return &mcpserver.OperationRefusalError{Code: operationContextUnavailable}
}

func busyOrRefusal(result *mcpserver.OperationResult, fallback string) *mcpserver.OperationRefusalError {
	if refusal := operationContextRefusal(result); refusal.Code == "operation_in_progress" {
		return refusal
	}
	return &mcpserver.OperationRefusalError{Code: fallback}
}

func decodeOperationFailure(data []byte) (string, *mcpserver.OperationResult) {
	if busy := daemonclient.OperationInProgressFromBody(data); busy != nil {
		return busy.APIErrorCode(), busyOperationFailure(busy)
	}
	var failure struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(data, &failure) != nil {
		return "", nil
	}
	return failure.Error, nil
}

func classifyOperationFailure(data []byte, writes bool, classify func(string) bool, uncertainCodes []string) *mcpserver.OperationResult {
	code, busy := decodeOperationFailure(data)
	if busy != nil {
		return busy
	}
	if slices.Contains(uncertainCodes, code) {
		return operationFailure(code, true)
	}
	if classify != nil && classify(code) {
		return operationFailure(code, false)
	}
	switch code {
	case "operation_in_progress", "unauthorized", "not_found", "scheduler_unavailable", "source_not_schedulable", "store_unavailable", "missing_account", "sync_error", "settings_conflict", "settings_edit_rejected", "if_match_required", "person_revision_conflict", "person_profile_not_found", "person_enrichment_dispatch_in_progress", "persons_unavailable", "cache_build_not_found", "cache_build_unavailable", "bad_request", "invalid_participant_id", "participant_not_found", "analytical_cache_unavailable", "analytical_cache_unsupported", "query_resource_exhausted", "engine_unavailable":
		return operationFailure(code, false)
	case "validation_failed":
		// Settings credential cleanup can return this after the config commits.
		return operationFailure(code, writes)
	default:
		return operationFailure("operation_refused", writes)
	}
}

func invalidOperationResponse(writes bool) *mcpserver.OperationResult {
	if writes {
		return operationFailure("operation_receipt_unavailable", true)
	}
	return operationFailure("invalid_operation_response", false)
}

// The fixed route/request chosen by an adapter uses existing authentication and
// cancellation without the daemon client's busy retry loop. Mutations with an
// unclassified/interrupted response retain uncertain completion explicitly.
func readMCPOperationJSON[T any](ctx context.Context, client *daemonclient.Client, method, path string, options runtime.RequestOptions, success ...int) (*mcpserver.OperationResult, error) {
	return readMCPOperationJSONWithClassifier[T](ctx, client, method, path, options, nil, success...)
}

func readMCPOperationJSONWithClassifier[T any](ctx context.Context, client *daemonclient.Client, method, path string, options runtime.RequestOptions, classify func(string) bool, success ...int) (*mcpserver.OperationResult, error) {
	return readMCPOperationJSONWithUncertainCodes[T](ctx, client, method, path, options, classify, nil, success...)
}

func readMCPOperationJSONWithUncertainCodes[T any](ctx context.Context, client *daemonclient.Client, method, path string, options runtime.RequestOptions, classify func(string) bool, uncertainCodes []string, success ...int) (*mcpserver.OperationResult, error) {
	return readMCPOperationResponse[T](ctx, client, method, path, options, classify, uncertainCodes, false, false, false, success...)
}

// readMCPQueryJSON reads a POST that only queries the archive. It is not a
// mutation, so its success body skips receipt validation and a refusal never
// reports possible completion.
func readMCPQueryJSON[T any](ctx context.Context, client *daemonclient.Client, path string, options runtime.RequestOptions, classify func(string) bool) (*mcpserver.OperationResult, error) {
	return readMCPOperationResponse[T](ctx, client, http.MethodPost, path, options, classify, nil, false, false, true, http.StatusOK)
}

// readMCPArchivePageJSON reads a successful archive page without the 1 MiB
// cap. One stored message can exceed it, and a capped read would leave the
// caller unable to page past that message. Error responses stay capped.
func readMCPArchivePageJSON[T any](ctx context.Context, client *daemonclient.Client, path string, options runtime.RequestOptions, classify func(string) bool) (*mcpserver.OperationResult, error) {
	return readMCPOperationResponse[T](ctx, client, http.MethodGet, path, options, classify, nil, true, false, false, http.StatusOK)
}

func readMCPOperationResponse[T any](ctx context.Context, client *daemonclient.Client, method, path string, options runtime.RequestOptions, classify func(string) bool, uncertainCodes []string, uncappedSuccess, attributeWrite, query bool, success ...int) (*mcpserver.OperationResult, error) {
	writes := method != http.MethodGet && !query
	request := client.DoGeneratedRequestWithContext
	if attributeWrite {
		request = client.DoGeneratedAttributeWriteWithContext
	}
	response, err := request(ctx, method, path, options)
	if err != nil {
		if local, ok := errors.AsType[*daemonclient.LocalDaemonUnavailableError](err); ok {
			return operationFailure(local.APIErrorCode(), false), err
		}
		return operationFailure("operation_failed", writes), err
	}
	defer func() { _ = response.Body.Close() }()
	limited := !uncappedSuccess || !slices.Contains(success, response.StatusCode)
	var body io.Reader = response.Body
	if limited {
		body = io.LimitReader(body, (1<<20)+1)
	}
	data, err := io.ReadAll(body)
	if err != nil {
		if writes && slices.Contains(success, response.StatusCode) {
			return operationFailure("operation_receipt_unavailable", true), err
		}
		return operationFailure("operation_response_failed", writes), err
	}
	if limited && len(data) > 1<<20 {
		if writes && slices.Contains(success, response.StatusCode) {
			return operationFailure("operation_receipt_unavailable", true), nil
		}
		return operationFailure("operation_response_limit_exceeded", writes), nil
	}
	if !slices.Contains(success, response.StatusCode) {
		return classifyOperationFailure(data, writes, classify, uncertainCodes), nil
	}
	if response.StatusCode == http.StatusNoContent {
		return &mcpserver.OperationResult{Output: struct{}{}}, nil
	}
	var output T
	if err := json.Unmarshal(data, &output); err != nil {
		return invalidOperationResponse(writes), err
	}
	if writes {
		if validator, ok := any(output).(runtime.Validator); ok {
			if err := validator.Validate(); err != nil {
				return invalidOperationResponse(true), nil
			}
		}
	}
	return &mcpserver.OperationResult{Output: output, ETag: response.Header.Get("ETag")}, nil
}

func readMCPOperationBytes(ctx context.Context, client *daemonclient.Client, method, path string, options runtime.RequestOptions, classify func(string) bool, success ...int) ([]byte, http.Header, *mcpserver.OperationResult, error) {
	const limit = download.MaxBytes
	writes := method != http.MethodGet
	response, err := client.DoGeneratedRequestWithContext(ctx, method, path, options)
	if err != nil {
		if local, ok := errors.AsType[*daemonclient.LocalDaemonUnavailableError](err); ok {
			return nil, nil, operationFailure(local.APIErrorCode(), false), err
		}
		return nil, nil, operationFailure("operation_failed", writes), err
	}
	defer func() { _ = response.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil {
		return nil, nil, operationFailure("operation_response_failed", writes), err
	}
	if int64(len(data)) > limit {
		return nil, nil, operationFailure("operation_response_limit_exceeded", writes), nil
	}
	if !slices.Contains(success, response.StatusCode) {
		return nil, nil, classifyOperationFailure(data, writes, classify, nil), nil
	}
	return data, response.Header, nil, nil
}
