// Package mcptest shares fixtures for MCP handler and server tests.
package mcptest

import (
	"context"
	"encoding/json/v2"
	"errors"
	"math"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/mcp/contract"
	"go.kenn.io/msgvault/internal/mcp/searchapi"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/pkg/client/generated"
)

// StubEmbedder is an EmbeddingClient placeholder for tests where the
// engine never reaches the embed step (e.g. ResolveActiveForFingerprint
// fails first). Calling Embed signals a test bug.
type StubEmbedder struct{}

func (StubEmbedder) Embed(_ context.Context, _ []string) ([][]float32, error) {
	return nil, errors.New("stubEmbedder.Embed should not be called in this test")
}

type HybridSearcherFunc func(context.Context, searchapi.HybridSearchRequest) (*searchapi.HybridSearchResult, error)

func (f HybridSearcherFunc) SearchHybrid(ctx context.Context, req searchapi.HybridSearchRequest) (*searchapi.HybridSearchResult, error) {
	return f(ctx, req)
}

type SimilarSearcherFunc func(context.Context, searchapi.SimilarSearchRequest) (*searchapi.SimilarSearchResult, error)

func (f SimilarSearcherFunc) FindSimilar(ctx context.Context, req searchapi.SimilarSearchRequest) (*searchapi.SimilarSearchResult, error) {
	return f(ctx, req)
}

// ToolHandler is the function signature for MCP tool handler methods.
type ToolHandler func(context.Context, contract.Request) (*contract.Result, error)

type PaginatedSearchMessages struct {
	Data     []searchMessageRow `json:"data"`
	Total    int64              `json:"total"`
	Returned int                `json:"returned"`
	Offset   int                `json:"offset"`
	HasMore  bool               `json:"has_more"`
}

type searchMessageRow struct {
	query.MessageSummary

	Matches          []searchapi.MessageMatch `json:"matches"`
	MatchesTruncated bool                     `json:"matches_truncated"`
}

type PaginatedInMessageMatches struct {
	Data     []searchapi.MessageMatch `json:"data"`
	Total    int64                    `json:"total"`
	Returned int                      `json:"returned"`
	Offset   int                      `json:"offset"`
	HasMore  bool                     `json:"has_more"`
}

// CallToolDirect invokes a handler directly with the given arguments and returns the raw result.
func CallToolDirect(t *testing.T, name string, fn ToolHandler, args map[string]any) *contract.Result {
	t.Helper()
	req := contract.Request{Arguments: args}
	result, err := fn(t.Context(), req)
	require.NoError(t, err, "%s handler returned error", name)
	return result
}

func ResultText(t *testing.T, r *contract.Result) string {
	t.Helper()
	require.NotEmpty(t, r.Text, "empty content")
	return r.Text
}

// RunTool invokes a handler, asserts no error, and unmarshals the JSON result into T.
func RunTool[T any](t *testing.T, name string, fn ToolHandler, args map[string]any) T {
	t.Helper()
	r := CallToolDirect(t, name, fn, args)
	require.False(t, r.IsError, "unexpected error: %s", ResultText(t, r))
	var out T
	require.NoError(t, json.Unmarshal([]byte(ResultText(t, r)), &out, json.MatchCaseInsensitiveNames(true)), "unmarshal failed")
	return out
}

// RunToolExpectError invokes a handler and asserts it returns an error result.
func RunToolExpectError(t *testing.T, name string, fn ToolHandler, args map[string]any) *contract.Result {
	t.Helper()
	r := CallToolDirect(t, name, fn, args)
	require.True(t, r.IsError, "expected error result")
	return r
}

type RecordingPersonFileSearcher struct {
	Request searchapi.PersonFileSearchRequest
}

func (s *RecordingPersonFileSearcher) SearchPersonFiles(
	_ context.Context,
	request searchapi.PersonFileSearchRequest,
) (generated.PersonFileSearchHTTPResponse, error) {
	s.Request = request
	filename, mimeType := "inspection.png", "image/png"
	return generated.PersonFileSearchHTTPResponse{
		Files: []generated.PersonFileSearchRow{{
			ID: 17, MessageID: 18, ConversationID: 19, SourceID: 20,
			SourceIdentifier: "synthetic-source", Filename: &filename, MimeType: &mimeType,
			PersonProvenance: generated.PersonFileProvenance{
				ParticipantIds: []int64{4}, Roles: []generated.PersonFileProvenanceRoles{generated.From},
				Directions: []generated.PersonFileProvenanceDirections{generated.FromPerson},
			},
		}},
		TotalCount: 1, CacheRevision: "synthetic-revision",
	}, nil
}

// RealEmbedder returns a deterministic vector. Used for end-to-end
// MCP hybrid tests that exercise the engine's embed → backend.Search
// path; pickEmbedGeneration tests use StubEmbedder instead.
type RealEmbedder struct {
	Dim int
}

func (e RealEmbedder) Embed(_ context.Context, inputs []string) ([][]float32, error) {
	out := make([][]float32, len(inputs))
	for i := range inputs {
		v := make([]float32, e.Dim)
		v[0] = 1
		out[i] = v
	}
	return out, nil
}

// FakeBackend is a minimal vector.Backend used to exercise
// find_similar_messages and get_stats without standing up a real
// sqlitevec backend. LoadVector/ActiveGeneration/Search are driven
// by their dedicated fields; BuildingGeneration and Stats expose
// optional fields so the get_stats tests can populate them. Methods
// not otherwise configured return errors and should not be called.
type FakeBackend struct {
	LoadVec         []float32
	LoadErr         error
	LoadCalls       int
	Active          vector.Generation
	ActiveErr       error
	ActiveCalls     int
	ActiveSequence  []vector.Generation
	LastActive      vector.Generation
	SearchHits      []vector.Hit
	searchErr       error
	SearchCalls     int
	searchGen       vector.GenerationID
	SearchFilter    vector.Filter
	fusedHits       []vector.FusedHit
	fusedErr        error
	FusedCalls      int
	Building        *vector.Generation
	buildingErr     error
	GenerationStats map[vector.GenerationID]vector.Stats
	StatsErr        error
	ChunkHits       map[int64][]vector.ChunkHit
	chunkErr        error
	ChunkGen        vector.GenerationID
}

func (f *FakeBackend) LoadVector(_ context.Context, _ int64) ([]float32, error) {
	f.LoadCalls++
	return f.LoadVec, f.LoadErr
}
func (f *FakeBackend) ResetWatermarkBelow(_ context.Context, _ int64) error {
	return nil
}
func (f *FakeBackend) EmbeddedMessageCount(_ context.Context, _ vector.GenerationID) (int64, error) {
	return 0, errors.New("not implemented")
}
func (f *FakeBackend) ActiveGeneration(_ context.Context) (vector.Generation, error) {
	call := f.ActiveCalls
	f.ActiveCalls++
	if call < len(f.ActiveSequence) {
		f.LastActive = f.ActiveSequence[call]
		return f.LastActive, nil
	}
	f.LastActive = f.Active
	return f.Active, f.ActiveErr
}
func (f *FakeBackend) Search(_ context.Context, gen vector.GenerationID, _ []float32, _ int, filter vector.Filter) ([]vector.Hit, error) {
	f.SearchCalls++
	f.searchGen = gen
	f.SearchFilter = filter
	return f.SearchHits, f.searchErr
}
func (f *FakeBackend) ScoreMessageChunks(_ context.Context, gen vector.GenerationID, messageID int64, _ []float32) ([]vector.ChunkHit, error) {
	f.ChunkGen = gen
	if f.chunkErr != nil {
		return nil, f.chunkErr
	}
	if f.ChunkHits != nil {
		return f.ChunkHits[messageID], nil
	}
	return nil, nil
}
func (f *FakeBackend) FusedSearch(_ context.Context, req vector.FusedRequest) ([]vector.FusedHit, vector.SearchMetadata, error) {
	f.FusedCalls++
	if f.fusedErr != nil {
		return nil, vector.SearchMetadata{}, f.fusedErr
	}
	hits := f.fusedHits
	if hits == nil {
		hits = make([]vector.FusedHit, len(f.SearchHits))
		for i, h := range f.SearchHits {
			hits[i] = vector.FusedHit{
				MessageID:   h.MessageID,
				VectorScore: h.Score,
				RRFScore:    h.Score,
				BM25Score:   math.NaN(),
			}
		}
	}
	return hits, vector.SearchMetadata{PoolSaturated: len(hits) >= req.Limit}, nil
}
func (f *FakeBackend) CreateGeneration(_ context.Context, _ string, _ int, _ string) (vector.GenerationID, error) {
	return 0, errors.New("not implemented")
}
func (f *FakeBackend) ActivateGeneration(_ context.Context, _ vector.GenerationID, _ bool) error {
	return errors.New("not implemented")
}
func (f *FakeBackend) RetireGeneration(_ context.Context, _ vector.GenerationID, _ bool) error {
	return errors.New("not implemented")
}
func (f *FakeBackend) BuildingGeneration(_ context.Context) (*vector.Generation, error) {
	return f.Building, f.buildingErr
}
func (f *FakeBackend) Upsert(_ context.Context, _ vector.GenerationID, _ []vector.Chunk) error {
	return errors.New("not implemented")
}
func (f *FakeBackend) Delete(_ context.Context, _ vector.GenerationID, _ []int64) error {
	return errors.New("not implemented")
}
func (f *FakeBackend) Stats(_ context.Context, gen vector.GenerationID) (vector.Stats, error) {
	if f.StatsErr != nil {
		return vector.Stats{}, f.StatsErr
	}
	return f.GenerationStats[gen], nil
}
func (f *FakeBackend) Close() error { return nil }

var (
	_ vector.Backend             = (*FakeBackend)(nil)
	_ vector.FusingBackend       = (*FakeBackend)(nil)
	_ vector.ChunkScoringBackend = (*FakeBackend)(nil)
)

func SimilarVectorConfig(messageTypes ...string) vector.Config {
	return vector.Config{
		Embeddings: vector.EmbeddingsConfig{
			Model:         "nomic-embed",
			Dimension:     4,
			MaxInputChars: 6000,
		},
		Embed: vector.EmbedConfig{
			Scope: vector.EmbedScopeConfig{MessageTypes: messageTypes},
		},
	}
}

func SimilarActiveGeneration(cfg vector.Config) vector.Generation {
	return vector.Generation{
		ID:          7,
		Model:       cfg.Embeddings.Model,
		Dimension:   cfg.Embeddings.Dimension,
		Fingerprint: cfg.GenerationFingerprint(),
		State:       vector.GenerationActive,
	}
}

func (*FakeBackend) EmbeddingCheckpoints() vector.EmbeddingCheckpoints {
	return vector.EmbeddingCheckpoints{}
}
