package mcp

import (
	"context"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"sync"

	"github.com/google/jsonschema-go/jsonschema"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/mcp/contract"
	"go.kenn.io/msgvault/internal/mcp/download"
)

// OperationBackend executes only the registered operation name. Each owning
// adapter validates typed arguments and results; paths, commands and disclosure
// policy are never selected by tool arguments.
type OperationBackend interface {
	ExecuteOperation(ctx context.Context, name string, args map[string]any) (*OperationResult, error)
	OperationDisclosure(ctx context.Context, name string, args map[string]any) (string, error)
}

// OperationResult contains the owning adapter's validated public output. A
// failed result may retain a structured partial or uncertain operation receipt.
type OperationResult struct {
	Data      []byte
	MediaType string
	Output    any
	IsError   bool
	// Text overrides the default JSON text content with a fixed public message.
	// Adapters must never populate Text from raw provider diagnostics.
	Text string
	// ETag is adapter metadata. It is exposed only by an owning typed projection.
	ETag string
}

// OperationRefusalError exposes a fixed safe code selected by the owning adapter;
// provider diagnostics and response messages must never populate Code.
type OperationRefusalError struct{ Code, Text string }

func (e *OperationRefusalError) Error() string { return e.Code }

type OperationFamily string

const (
	OperationFamilySources             OperationFamily = "sources"
	OperationFamilyRecords             OperationFamily = "records"
	OperationFamilyLoops               OperationFamily = "loops"
	OperationFamilyImports             OperationFamily = "imports"
	OperationFamilyCurated             OperationFamily = "curated"
	OperationFamilyAttributes          OperationFamily = "attributes"
	OperationFamilyBriefs              OperationFamily = "briefs"
	OperationFamilySweep               OperationFamily = "sweep"
	OperationFamilyCardDAV             OperationFamily = "carddav"
	OperationFamilyRelationshipRecords OperationFamily = "relationship_records"
	OperationFamilyPersonFacts         OperationFamily = "person_facts"
)

type operationalDefinition struct {
	definition toolDefinition
	family     OperationFamily
	writes     bool
	chunked    *chunkedOperation
}
type chunkedOperation struct {
	inline func(*download.Snapshot) (any, error)
	chunk  func(*download.Snapshot, download.Chunk) any
}

// Roots are built once, independent of capability combinations. Selecting any
// subset retains pointer identity for the official SDK's shared schema cache.
var fixedOperationalDefinitions = sync.OnceValue(func() []operationalDefinition {
	return slices.Concat(sourceOperationalDefinitions(), loopOperationalDefinitions(), personBriefOperationalDefinitions(), deletionReviewOperationalDefinitions(), personRecordDefinitions(), personExportDefinitions(), importJobDefinitions(), recordAttributeDefinitions(), operationRunDefinitions(), documentOperationalDefinitions(), enrichmentSettingsDefinitions(), peopleSweepDefinitions(), cardDAVOperationalDefinitions(), relationshipRecordDefinitions(), mergeRecoveryDefinitions(), deletionSelectionDefinitions(), personFactOperationalDefinitions())
})

func operationalCatalog(opts ServeOptions, allowWrites bool) []operationalDefinition {
	if opts.Operations == nil {
		return nil
	}
	definitions := make([]operationalDefinition, 0)
	for _, definition := range fixedOperationalDefinitions() {
		if !opts.Families.allows(definition.definition.name) || !slices.Contains(opts.OperationCapabilities, definition.definition.name) {
			continue
		}
		if opts.DelegatedOnly {
			permission, ok := agentToolPermission(definition.definition.name)
			if definition.writes || !ok || !slices.Contains(opts.GrantPermissions, string(permission)) {
				continue
			}
		}
		if definition.writes && (!allowWrites || !slices.Contains(opts.OperationWriteFamilies, definition.family)) {
			continue
		}
		// Exploration only feeds stage_deletion's selection input.
		if definition.definition.name == toolExploreDeletionSelection && (!allowWrites || !deletionSelectionAvailable(opts)) {
			continue
		}
		definitions = append(definitions, definition)
	}
	return definitions
}

func newOperationalDefinition(name, description string, family OperationFamily, input, output *jsonschema.Schema, writes bool) operationalDefinition {
	definition := toolDefinition{name: name, description: description, inputSchema: input, outputSchema: operationalOutputSchema(output), annotations: toolAnnotations(!writes)}
	openWorld := writes && (family == OperationFamilySources || family == OperationFamilyImports || family == OperationFamilySweep || (family == OperationFamilyCardDAV && name != "update_carddav_book_roles"))
	definition.annotations.OpenWorldHint = &openWorld
	return operationalDefinition{definition: definition, family: family, writes: writes}
}

// Operational tools can return a declared refusal instead of their success
// receipt. The SDK validates structured error results against this same root.
func operationalOutputSchema(output *jsonschema.Schema) *jsonschema.Schema {
	failure := closedObject(map[string]*jsonschema.Schema{
		"error":                        stringSchema("Fixed public refusal code"),
		"operation_may_have_completed": {Type: "boolean"},
	}, "error")
	return successOrFailureOutputSchema(output, failure)
}

func (d operationalDefinition) bind(backend OperationBackend, downloads *download.Cache) func(context.Context, contract.Request) (*contract.Result, error) {
	return func(ctx context.Context, request contract.Request) (*contract.Result, error) {
		if d.chunked != nil {
			req, present, err := download.ParseArgs(request.Arguments)
			if err != nil {
				return operationalToolResponse(d.definition.name, &OperationResult{Output: map[string]any{"error": "invalid_arguments"}, IsError: true}, nil)
			}
			args := maps.Clone(request.Arguments)
			delete(args, "offset")
			delete(args, "length")
			delete(args, "sha256")
			identity, err := json.Marshal(args, json.Deterministic(true))
			if err != nil {
				return nil, contract.NewInternalError("encode operation arguments", err)
			}
			key := download.Key{Operation: d.definition.name, Identity: string(identity)}
			var failed *OperationResult
			var backendErr error
			snapshot, err := downloads.Get(ctx, key, req, func() (*download.Snapshot, error) {
				result, err := backend.ExecuteOperation(ctx, d.definition.name, args)
				if err != nil || result == nil || result.IsError {
					failed, backendErr = result, err
					if err == nil {
						err = errors.New("operation refused")
					}
					return nil, err
				}
				return &download.Snapshot{Data: result.Data, ETag: result.ETag, MediaType: result.MediaType}, nil
			})
			if failed != nil {
				return operationalToolResponse(d.definition.name, failed, backendErr)
			}
			if err != nil {
				if errors.Is(err, download.ErrExpired) {
					return operationalToolResponse(d.definition.name, &OperationResult{Output: map[string]any{"error": "download_expired"}, IsError: true}, nil)
				}
				if errors.Is(err, download.ErrTooLarge) {
					return operationalToolResponse(d.definition.name, &OperationResult{Output: map[string]any{"error": "operation_response_limit_exceeded"}, IsError: true}, nil)
				}
				return nil, contract.NewInternalError(d.definition.name, err)
			}
			if !present && d.chunked.inline != nil && len(snapshot.Data) <= download.DefaultChunkBytes {
				output, err := d.chunked.inline(snapshot)
				if err != nil {
					return nil, contract.NewInternalError("decode operation response", err)
				}
				return operationalToolResponse(d.definition.name, &OperationResult{Output: output}, nil)
			}
			chunk, err := download.Slice(snapshot.Data, snapshot.Digest, req)
			if err != nil {
				return operationalToolResponse(d.definition.name, &OperationResult{Output: map[string]any{"error": "invalid_arguments"}, IsError: true}, nil)
			}
			return operationalToolResponse(d.definition.name, &OperationResult{Output: d.chunked.chunk(snapshot, chunk)}, nil)
		}

		if d.writes {
			disclosure, err := backend.OperationDisclosure(ctx, d.definition.name, request.Arguments)
			if err != nil {
				if refusal, ok := errors.AsType[*OperationRefusalError](err); ok {
					result, jsonErr := contract.JSONResult(map[string]any{"error": refusal.Code})
					if jsonErr != nil {
						return nil, jsonErr
					}
					result.IsError = true
					if refusal.Text != "" {
						result.Text = refusal.Text
					}
					return result, nil
				}
				return nil, contract.NewInternalError("read operation disclosure", err)
			}
			if disclosure == "" {
				return nil, contract.NewInternalError("read operation disclosure", errors.New("empty disclosure"))
			}
			if err := request.ConfirmUserAction(ctx, disclosure); err != nil {
				return contract.ConfirmationToolError(err)
			}
		}
		result, err := backend.ExecuteOperation(ctx, d.definition.name, request.Arguments)
		return operationalToolResponse(d.definition.name, result, err)
	}
}

func operationalToolResponse(name string, result *OperationResult, err error) (*contract.Result, error) {
	if err != nil {
		if result == nil || !result.IsError {
			return nil, contract.NewInternalError(name, err)
		}
		slog.Error("MCP operation returned a partial failure", "operation", name, "error", err)
	}
	if result == nil || result.Output == nil {
		return nil, contract.NewInternalError(name, errors.New("missing operation result"))
	}
	response, jsonErr := contract.JSONResult(result.Output)
	if jsonErr != nil {
		return nil, jsonErr
	}
	response.IsError = result.IsError
	if result.Text != "" {
		response.Text = result.Text
	}
	if local, ok := errors.AsType[*daemonclient.LocalDaemonUnavailableError](err); ok {
		response.Text = local.Error()
	}
	return response, nil
}
