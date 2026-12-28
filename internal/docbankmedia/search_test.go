package docbankmedia

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSearchFenceAndContract(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	t.Parallel()
	ids := make([]string, MaxSearchVersions)
	for i := range ids {
		ids[i] = uuid.NewString()
	}
	sources := make([]SearchMediaSelector, len(ids))
	for i, id := range ids {
		sources[i] = SearchMediaSelector{SourceID: strings.Repeat("\x01", 252) + fmt.Sprintf("%04x", i), SourceVersionID: strings.Repeat("\x02", 256), ContentVersionID: id, SuppliedInputIDs: []string{strings.Repeat("a", 64)}}
	}
	var requests atomic.Int64
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		var body json.RawMessage
		if !assert.NoError(json.NewDecoder(r.Body).Decode(&body)) {
			return
		}
		var request SearchRequest
		var wire struct {
			Fence        map[string]json.RawMessage   `json:"fence"`
			MediaSources []map[string]json.RawMessage `json:"media_sources"`
		}
		if !assert.NoError(json.Unmarshal(body, &request)) || !assert.NoError(json.Unmarshal(body, &wire)) {
			return
		}
		assert.JSONEq(`"vault"`, string(wire.Fence["vault_uid"]))
		encodedIDs, err := json.Marshal(ids)
		if !assert.NoError(err) {
			return
		}
		assert.JSONEq(string(encodedIDs), string(wire.Fence["content_version_ids"]))
		value, exists := wire.MediaSources[0]["supplied_input_ids"]
		assert.Equal(sources[0].SuppliedInputIDs != nil, exists)
		if sources[0].SuppliedInputIDs != nil {
			encoded, err := json.Marshal(sources[0].SuppliedInputIDs)
			if !assert.NoError(err) {
				return
			}
			assert.JSONEq(string(encoded), string(value))
		}
		assert.True(request.ContentFirst)
		assert.Equal("lexical", request.Mode)
		assert.Equal(sources, request.MediaSources)
		_, _ = w.Write([]byte(`{"media_source_selection":true,"media_selections":[],"requested_mode":"lexical","actual_mode":"lexical","coverage":{"binding_required":true,"scoped_documents":2,"complete_documents":1,"state":"unknown"},"results":[]}`))
	}))
	t.Cleanup(remote.Close)
	client, err := NewClient(remote.URL, nil)
	require.NoError(err)
	request := SearchRequest{Query: "quarterly numbers", Mode: "lexical", Limit: 100, Profile: "supplied-transcript", ContentFirst: true, MediaSources: sources, Fence: &SearchFence{VaultUID: "vault", ContentVersionIDs: ids}}
	report, err := client.Search(t.Context(), request)
	require.NoError(err)
	assert.Equal(SearchCoverage{BindingRequired: true, ScopedDocuments: 2, CompleteDocuments: 1, State: "unknown"}, report.Coverage)
	for _, inputs := range [][]string{nil, {}} {
		for i := range sources {
			sources[i].SuppliedInputIDs = inputs
		}
		_, err = client.Search(t.Context(), request)
		require.NoError(err)
	}
	for _, tc := range []struct {
		name   string
		mutate func(*SearchRequest)
	}{
		{"blank query", func(r *SearchRequest) { r.Query = " \t\n" }},
		{"unsupported mode", func(r *SearchRequest) { r.Mode = "auto" }},
		{"empty profile", func(r *SearchRequest) { r.Profile = "" }},
		{"content first disabled", func(r *SearchRequest) { r.ContentFirst = false }},
		{"zero limit", func(r *SearchRequest) { r.Limit = 0 }},
		{"excessive limit", func(r *SearchRequest) { r.Limit = 101 }},
	} {
		invalid := request
		tc.mutate(&invalid)
		validation := invalid
		validation.Fence, validation.MediaSources = nil, nil
		require.ErrorIs(client.ValidateSearch(t.Context(), validation), ErrInvalidRequest, tc.name)
		_, err := client.Search(t.Context(), invalid)
		require.ErrorIs(err, ErrInvalidRequest, tc.name)
	}
	request.MediaSources = nil
	_, err = client.Search(t.Context(), request)
	require.ErrorIs(err, ErrInvalidRequest)
	assert.Equal(int64(3), requests.Load())
}

func TestSearchSelectedEvidenceBoundary(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"valid", "partial completeness", "degraded provenance", "unsupported completeness", "foreign vault", "foreign version", "wrong mode", "missing results", "null summary", "old producer empty", "malformed", "generated with supplied input", "summary only", "duplicate summary", "foreign summary", "empty summary origin", "empty summary completeness", "supplied allowed", "supplied excluded", "foreign source", "wrong content association", "missing build", "missing segment", "bad time", "duplicate build", "duplicate source across builds"} {
		t.Run(name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)

			source := SearchMediaSource{SourceID: "source", SourceVersionID: "version", ContentVersionID: "123e4567-e89b-42d3-a456-426614174000"}
			evidence := SearchEvidence{Kind: "rendition_segment", BuildID: "build", SegmentID: "segment", MediaSources: []SearchMediaSource{source}}
			report := SearchReport{MediaSourceSelection: true, MediaSelections: []SearchMediaSelection{{SearchMediaSource: source, Origin: "generated", Completeness: "complete"}}, RequestedMode: "lexical", ActualMode: "lexical", Coverage: SearchCoverage{State: "complete", ScopedDocuments: 1, CompleteDocuments: 1}, Results: []SearchHit{{VaultUID: "vault", NodeID: 1, ContentVersionID: "123e4567-e89b-42d3-a456-426614174000", Rank: 1, Excerpt: "\x01words\x02", Evidence: []SearchEvidence{evidence}}}}
			e := &report.Results[0].Evidence[0]
			inputs := []string{}
			switch name {
			case "partial completeness":
				report.MediaSelections[0].Completeness = "partial"
			case "degraded provenance":
				report.MediaSelections[0].Completeness = "degraded_provenance"
			case "unsupported completeness":
				report.MediaSelections[0].Completeness = "uncertain"
			case "foreign vault":
				report.Results[0].VaultUID = "foreign"
			case "foreign version":
				report.Results[0].ContentVersionID = "foreign"
			case "wrong mode":
				report.ActualMode = "semantic"
			case "missing results":
				report.Results = nil
			case "old producer empty":
				report.MediaSourceSelection = false
				report.Results = []SearchHit{}
			case "null summary":
				report.MediaSelections = nil
			case "generated with supplied input":
				report.MediaSelections[0].SuppliedInputID = strings.Repeat("a", 64)
			case "summary only":
				report.Results = []SearchHit{}
			case "duplicate summary":
				report.MediaSelections = append(report.MediaSelections, report.MediaSelections[0])
			case "foreign summary":
				report.MediaSelections[0].SourceID = "foreign"
			case "empty summary origin":
				report.MediaSelections[0].Origin = ""
			case "empty summary completeness":
				report.MediaSelections[0].Completeness = ""
			case "supplied allowed", "supplied excluded":
				report.MediaSelections[0].Origin, report.MediaSelections[0].SuppliedInputID = "supplied", strings.Repeat("a", 64)
				if name != "supplied excluded" {
					inputs = []string{report.MediaSelections[0].SuppliedInputID}
				}
			case "foreign source":
				e.MediaSources[0].SourceID = "foreign"
			case "wrong content association":
				e.MediaSources[0].ContentVersionID = "other"
			case "missing build":
				e.BuildID = ""
			case "missing segment":
				e.SegmentID = ""
			case "bad time":
				e.TimeSpan = &MediaTimeSpan{StartMS: -1, EndMS: 2}
			case "duplicate build":
				report.Results = append(report.Results, report.Results[0])
			case "duplicate source across builds":
				other := report.Results[0]
				other.Evidence = []SearchEvidence{evidence}
				other.Evidence[0].BuildID = "another"
				report.Results = append(report.Results, other)
			}
			remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if name == "malformed" {
					_, _ = w.Write([]byte(`{"results":`))
					return
				}
				assert.NoError(json.NewEncoder(w).Encode(report))
			}))
			t.Cleanup(remote.Close)
			client, err := NewClient(remote.URL, nil)
			require.NoError(err)
			got, err := client.Search(t.Context(), SearchRequest{Query: "words", Mode: "lexical", Profile: "supplied-transcript", ContentFirst: true, Limit: 100, Fence: &SearchFence{VaultUID: "vault", ContentVersionIDs: []string{"123e4567-e89b-42d3-a456-426614174000"}}, MediaSources: []SearchMediaSelector{{SearchMediaSource: source, SuppliedInputIDs: inputs}}})
			if name == "valid" || name == "summary only" || name == "supplied allowed" || name == "partial completeness" || name == "degraded provenance" {
				require.NoError(err)
				if name != "summary only" {
					assert.Equal("words", got.Results[0].Excerpt)
				}
			} else {
				require.ErrorIs(err, ErrInvalidReceipt)
			}
		})
	}
}

func TestSearchSelectedModes(t *testing.T) {
	t.Parallel()
	source := SearchMediaSource{SourceID: "source", SourceVersionID: "version", ContentVersionID: "123e4567-e89b-42d3-a456-426614174000"}
	lexical := SearchEvidence{Kind: "rendition_segment", BuildID: "build", SegmentID: "segment", TimeSpan: &MediaTimeSpan{StartMS: 1200, EndMS: 2800}, MediaSources: []SearchMediaSource{source}}
	embedding := SearchEvidence{Kind: "embedding", BuildID: "build", MediaSources: []SearchMediaSource{source}}
	for _, tc := range []struct {
		name, mode, actual string
		degradations       []string
		evidence           func() []SearchEvidence
		valid              bool
	}{
		{name: "semantic", mode: "semantic", actual: "semantic", evidence: func() []SearchEvidence { return []SearchEvidence{embedding} }, valid: true},
		{name: "hybrid both kinds", mode: "hybrid", actual: "hybrid", evidence: func() []SearchEvidence { return []SearchEvidence{lexical, embedding} }, valid: true},
		{name: "hybrid downgrade", mode: "hybrid", actual: "lexical", evidence: func() []SearchEvidence { return []SearchEvidence{lexical} }, valid: true},
		{name: "semantic unavailable", mode: "semantic", actual: "lexical", degradations: []string{"semantic_unavailable"}, evidence: func() []SearchEvidence { return []SearchEvidence{lexical} }, valid: true},
		{name: "silent semantic downgrade", mode: "semantic", actual: "lexical", evidence: func() []SearchEvidence { return []SearchEvidence{lexical} }},
		{name: "lexical embedding", mode: "lexical", actual: "lexical", evidence: func() []SearchEvidence { return []SearchEvidence{embedding} }},
		{name: "duplicate kind", mode: "hybrid", actual: "hybrid", evidence: func() []SearchEvidence { return []SearchEvidence{embedding, embedding} }},
		{name: "second build", mode: "hybrid", actual: "hybrid", evidence: func() []SearchEvidence {
			other := embedding
			other.BuildID = "other"
			return []SearchEvidence{lexical, other}
		}},
		{name: "second foreign source", mode: "hybrid", actual: "hybrid", evidence: func() []SearchEvidence {
			other := embedding
			other.MediaSources = []SearchMediaSource{{SourceID: "foreign", SourceVersionID: "version", ContentVersionID: source.ContentVersionID}}
			return []SearchEvidence{lexical, other}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			report := SearchReport{MediaSourceSelection: true, MediaSelections: []SearchMediaSelection{{SearchMediaSource: source, Origin: "generated", Completeness: "complete"}},
				RequestedMode: tc.mode, ActualMode: tc.actual, Degradations: tc.degradations, Coverage: SearchCoverage{State: "complete", ScopedDocuments: 1, CompleteDocuments: 1},
				Results: []SearchHit{{VaultUID: "vault", NodeID: 1, ContentVersionID: source.ContentVersionID, Rank: 1, Excerpt: "\x01telescope\x02 arrives", Evidence: tc.evidence()}}}
			remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request SearchRequest
				if assert.NoError(json.NewDecoder(r.Body).Decode(&request)) {
					assert.Equal(tc.mode, request.Mode)
					assert.Equal("transcript-vectors", request.Profile)
				}
				assert.NoError(json.NewEncoder(w).Encode(report))
			}))
			t.Cleanup(remote.Close)
			client, err := NewClient(remote.URL, nil)
			require.NoError(err)
			got, err := client.Search(t.Context(), SearchRequest{Query: "when does it arrive", Mode: tc.mode, Profile: "transcript-vectors", ContentFirst: true, Limit: 100,
				Fence: &SearchFence{VaultUID: "vault", ContentVersionIDs: []string{source.ContentVersionID}}, MediaSources: []SearchMediaSelector{{SearchMediaSource: source}}})
			if !tc.valid {
				require.ErrorIs(err, ErrInvalidReceipt)
				return
			}
			require.NoError(err)
			assert.Equal(tc.actual, got.ActualMode)
			require.Len(got.Results, 1)
			assert.Equal("telescope arrives", got.Results[0].Excerpt)
		})
	}
}

func TestSearchDocumentsContract(t *testing.T) {
	for _, fault := range []string{"content evidence", "content blob", "node name", "full name page", "mixed", "foreign vault", "unknown evidence", "mixed unknown evidence"} {
		t.Run(fault, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			report := SearchReport{RequestedMode: "lexical", ActualMode: "lexical", Coverage: SearchCoverage{State: "complete"}, Results: []SearchHit{{VaultUID: "00000000-0000-4000-8000-000000000010", NodeID: 7, ContentVersionID: "00000000-0000-4000-8000-000000000001", Rank: 1, Excerpt: "found \x01quartz\x02 here", Evidence: []SearchEvidence{{Kind: "rendition_segment", BuildID: "build", SegmentID: "segment"}}}}}
			switch fault {
			case "content blob":
				report.Results[0].Evidence[0].Kind = "content_blob"
			case "node name", "full name page":
				report.Results[0].Evidence[0].Kind = "node_name"
				report.Truncated = fault == "full name page"
			case "mixed":
				report.Results[0].Evidence = append(report.Results[0].Evidence, SearchEvidence{Kind: "node_name"})
			case "foreign vault":
				report.Results[0].VaultUID = "00000000-0000-4000-8000-000000000020"
			case "unknown evidence":
				report.Results[0].Evidence[0].Kind = "unknown"
			case "mixed unknown evidence":
				report.Results[0].Evidence = append(report.Results[0].Evidence, SearchEvidence{Kind: "unknown"})
			}
			remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request SearchRequest
				if !assert.NoError(json.NewDecoder(r.Body).Decode(&request)) {
					return
				}
				assert.Equal([]string{"00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002"}, request.Fence.ContentVersionIDs)
				assert.NoError(json.NewEncoder(w).Encode(report))
			}))
			defer remote.Close()
			client, err := NewClient(remote.URL, nil)
			require.NoError(err)
			got, err := client.SearchDocuments(t.Context(), SearchRequest{Query: "quartz", Mode: "lexical", Limit: 1, Profile: "supplied-transcript", ContentFirst: true, Fence: &SearchFence{VaultUID: "00000000-0000-4000-8000-000000000010", ContentVersionIDs: []string{"00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002"}}})
			switch fault {
			case "foreign vault", "unknown evidence", "mixed unknown evidence":
				require.ErrorIs(err, ErrInvalidReceipt)
				return
			}
			if fault == "node name" || fault == "full name page" {
				require.NoError(err)
				assert.Empty(got.Results)
				assert.Equal(fault == "full name page", got.Truncated)
				return
			}
			require.NoError(err)
			assert.Equal("found quartz here", got.Results[0].Excerpt)
		})
	}
}

func TestSearchDocumentsModesAndReports(t *testing.T) {
	for _, mode := range []string{"semantic", "hybrid", "downgrade", "wrong mode"} {
		t.Run(mode, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			requested, actual := "hybrid", mode
			excerpt := ""
			if mode == "semantic" {
				requested = mode
			}
			if mode == "downgrade" {
				actual, excerpt = "lexical", "meaning"
			}
			if mode == "wrong mode" {
				requested, actual, excerpt = "semantic", "lexical", "meaning"
			}
			evidence := "embedding"
			if actual == "lexical" {
				evidence = "content_blob"
			}
			report := SearchReport{RequestedMode: requested, ActualMode: actual, Coverage: SearchCoverage{State: "complete"}, Results: []SearchHit{{VaultUID: "vault", NodeID: 1, ContentVersionID: "version", Rank: 1, Excerpt: excerpt, Evidence: []SearchEvidence{{Kind: evidence}}}}}
			remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request map[string]any
				if !assert.NoError(json.NewDecoder(r.Body).Decode(&request)) {
					return
				}
				assert.Equal("existing-profile", request["profile"])
				assert.NotContains(request, "binding_id")
				assert.NoError(json.NewEncoder(w).Encode(report))
			}))
			t.Cleanup(remote.Close)
			client, err := NewClient(remote.URL, nil)
			require.NoError(err)
			got, err := client.SearchDocuments(t.Context(), SearchRequest{Query: "concept", Mode: requested, Profile: "existing-profile", ContentFirst: true, Limit: 1, Fence: &SearchFence{VaultUID: "vault", ContentVersionIDs: []string{"version"}}})
			if mode == "wrong mode" {
				require.ErrorIs(err, ErrInvalidReceipt)
				return
			}
			require.NoError(err)
			require.Len(got.Results, 1)
			assert.Equal(actual, got.ActualMode)
			assert.Equal(excerpt, got.Results[0].Excerpt)
		})
	}
}

func TestSearchDocumentsFolderScopeContract(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		mutateReq func(*SearchRequest)
		mutateRep func(*SearchReport)
		wantErr   error
		wantHits  int
	}{
		{name: "valid folder scope", wantHits: 1},
		{name: "node name skipped", mutateRep: func(r *SearchReport) {
			r.Results[0].Evidence = []SearchEvidence{{Kind: "node_name"}}
		}, wantHits: 0},
		{name: "missing vault uid", mutateRep: func(r *SearchReport) {
			r.Results[0].VaultUID = ""
		}, wantErr: ErrInvalidReceipt},
		{name: "mixed vault uids", mutateRep: func(r *SearchReport) {
			second := r.Results[0]
			second.VaultUID = "00000000-0000-4000-8000-000000000020"
			second.ContentVersionID = "00000000-0000-4000-8000-000000000002"
			second.Rank = 2
			r.Results = append(r.Results, second)
		}, wantErr: ErrInvalidReceipt},
		{name: "missing version id", mutateRep: func(r *SearchReport) {
			r.Results[0].ContentVersionID = ""
		}, wantErr: ErrInvalidReceipt},
		{name: "unknown evidence", mutateRep: func(r *SearchReport) {
			r.Results[0].Evidence = []SearchEvidence{{Kind: "unknown"}}
		}, wantErr: ErrInvalidReceipt},
		{name: "both fence and scope", mutateReq: func(req *SearchRequest) {
			req.Fence = &SearchFence{VaultUID: "vault", ContentVersionIDs: []string{"v1"}}
		}, wantErr: ErrInvalidRequest},
		{name: "neither fence nor scope", mutateReq: func(req *SearchRequest) {
			req.Scope = nil
		}, wantErr: ErrInvalidRequest},
		{name: "wrong scope kind", mutateReq: func(req *SearchRequest) {
			req.Scope.Kind = "other"
		}, wantErr: ErrInvalidRequest},
		{name: "relative under_path", mutateReq: func(req *SearchRequest) {
			req.Scope.Filters.UnderPath = "msgvault"
		}, wantErr: ErrInvalidRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			report := SearchReport{
				RequestedMode: "lexical",
				ActualMode:    "lexical",
				Coverage:      SearchCoverage{State: "unknown"},
				Results: []SearchHit{{
					VaultUID:         "00000000-0000-4000-8000-000000000010",
					NodeID:           7,
					ContentVersionID: "00000000-0000-4000-8000-000000000001",
					Rank:             1,
					Excerpt:          "found \x01quartz\x02 here",
					Evidence:         []SearchEvidence{{Kind: "rendition_segment", BuildID: "build", SegmentID: "segment"}},
				}},
			}
			if tc.mutateRep != nil {
				tc.mutateRep(&report)
			}
			var calls atomic.Int64
			remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				var raw map[string]any
				if assert.NoError(json.NewDecoder(r.Body).Decode(&raw)) {
					assert.NotContains(raw, "fence")
					scope, ok := raw["scope"].(map[string]any)
					if assert.True(ok) {
						assert.Equal("all_live", scope["kind"])
						filters, ok := scope["filters"].(map[string]any)
						if assert.True(ok) {
							assert.Equal("/msgvault", filters["under_path"])
						}
					}
				}
				assert.NoError(json.NewEncoder(w).Encode(report))
			}))
			t.Cleanup(remote.Close)
			client, err := NewClient(remote.URL, nil)
			require.NoError(err)
			req := SearchRequest{
				Query:        "quartz",
				Mode:         "lexical",
				Limit:        MaxSearchResults,
				Profile:      "supplied-transcript",
				ContentFirst: true,
				Scope:        &SearchScope{Kind: "all_live", Filters: &SearchScopeFilters{UnderPath: "/msgvault"}},
			}
			if tc.mutateReq != nil {
				tc.mutateReq(&req)
			}
			got, err := client.SearchDocuments(t.Context(), req)
			if tc.wantErr != nil {
				require.ErrorIs(err, tc.wantErr)
				if errors.Is(tc.wantErr, ErrInvalidRequest) {
					assert.Zero(calls.Load())
				}
				return
			}
			require.NoError(err)
			require.Len(got.Results, tc.wantHits)
			if tc.wantHits > 0 {
				assert.Equal("found quartz here", got.Results[0].Excerpt)
			}
		})
	}
}
