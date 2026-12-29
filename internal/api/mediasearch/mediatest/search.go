package mediatest

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api/mediasearch"
	"go.kenn.io/msgvault/internal/docbankmedia"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

type SearchFixture struct {
	*recordingFixture

	documentReport       *docbankmedia.SearchReport
	documentRequests     []docbankmedia.SearchRequest
	fenceResolves        int
	documentStatus       int
	documentReason       string
	duringDocumentSearch func()
	Report               docbankmedia.SearchReport
	Requests             []docbankmedia.SearchRequest
	Validated            int
	DuringSearch         func()
	remoteStatus         int
	waitForCancel        bool
}

func NewSearchFixture(t *testing.T) *SearchFixture {
	t.Helper()
	f := &SearchFixture{recordingFixture: newRecordingFixture(t), Report: docbankmedia.SearchReport{
		MediaSourceSelection: true, MediaSelections: []docbankmedia.SearchMediaSelection{}, RequestedMode: "lexical", ActualMode: "lexical", Coverage: docbankmedia.SearchCoverage{State: "complete"}, Results: []docbankmedia.SearchHit{},
	}}
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/processing/source-fences/resolve":
			f.fenceResolves++
			assert.Equal(t, http.MethodPost, r.Method)
			var request map[string]jsontext.Value
			if !assert.NoError(t, json.UnmarshalRead(r.Body, &request)) {
				return
			}
			assert.NotContains(t, request, "content_version_ids")
			assert.NoError(t, json.MarshalWrite(w, struct {
				Fence docbankmedia.SearchFence `json:"fence"`
			}{docbankmedia.SearchFence{VaultUID: "00000000-0000-4000-8000-000000000010", ContentVersionIDs: []string{}}}))
		case "/api/v1/search", "/api/v1/search/validate":
			var request docbankmedia.SearchRequest
			if !assert.NoError(t, json.UnmarshalRead(r.Body, &request)) {
				return
			}
			if r.URL.Path == "/api/v1/search/validate" {
				assert.Equal(t, "lexical", request.Mode)
			}
			assert.True(t, request.ContentFirst)
			if r.URL.Path == "/api/v1/search/validate" {
				assert.Nil(t, request.Fence)
				f.Validated++

				_, _ = w.Write([]byte(`{"valid":true}`))
				return
			}
			if len(request.MediaSources) == 0 {
				if request.Fence != nil {
					for _, id := range request.Fence.ContentVersionIDs {
						assert.Regexp(t, `^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`, id)
					}
				}
				f.documentRequests = append(f.documentRequests, request)
				if request.Mode == "lexical" {
					assert.Equal(t, "supplied-transcript", request.Profile)
				}

				if f.duringDocumentSearch != nil {
					f.duringDocumentSearch()
				}
				if f.documentStatus != 0 {
					w.WriteHeader(f.documentStatus)
					if f.documentReason != "" {
						assert.NoError(t, json.MarshalWrite(w, map[string]any{"title": http.StatusText(f.documentStatus), "status": f.documentStatus, "code": f.documentReason, "detail": "synthetic private detail"}))
					}
					return
				}
				report := *f.documentReport
				if request.Fence != nil {
					report.Results = slices.DeleteFunc(slices.Clone(report.Results), func(hit docbankmedia.SearchHit) bool {
						return !slices.Contains(request.Fence.ContentVersionIDs, hit.ContentVersionID)
					})
				} else {
					report.Results = slices.Clone(report.Results)
				}
				assert.NoError(t, json.MarshalWrite(w, report))
				return
			}
			f.Requests = append(f.Requests, request)
			if f.waitForCancel {
				<-r.Context().Done()
				return
			}
			if f.remoteStatus != 0 {
				w.WriteHeader(f.remoteStatus)
				return
			}
			if f.DuringSearch != nil {
				f.DuringSearch()
			}
			assert.NoError(t, json.MarshalWrite(w, f.Report))
		default:
			f.docbank.server.Config.Handler.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(remote.Close)
	client, err := docbankmedia.NewClient(remote.URL, nil)
	require.NoError(t, err)
	f.client = client
	return f
}

func (f *SearchFixture) Match(t *testing.T, id string) Seed {
	t.Helper()
	seed := f.retained(t, id)
	_, err := f.Archive.Store.DB().ExecContext(t.Context(), f.Archive.Store.Rebind(`UPDATE beeper_media_deliveries SET profile = 'asr' WHERE processing_key = ?`), "delivery-"+id)
	require.NoError(t, err)
	f.Report.Results = append(f.Report.Results, docbankmedia.SearchHit{VaultUID: "vault", NodeID: 1, ContentVersionID: seed.ContentVersionID,
		Rank: len(f.Report.Results) + 1, Excerpt: "quarterly numbers", Evidence: []docbankmedia.SearchEvidence{{Kind: "rendition_segment", BuildID: "build", SegmentID: "segment", MediaSources: []docbankmedia.SearchMediaSource{{SourceID: seed.sourceID, SourceVersionID: "version", ContentVersionID: seed.ContentVersionID}}}},
	})
	f.Report.MediaSelections = append(f.Report.MediaSelections, docbankmedia.SearchMediaSelection{SourceID: seed.sourceID, SourceVersionID: "version", ContentVersionID: seed.ContentVersionID, Origin: "generated", Completeness: "complete"})
	f.Report.Coverage.ScopedDocuments++
	f.Report.Coverage.CompleteDocuments++
	return seed
}

func Search(t *testing.T, handler http.Handler, query string) (int, mediasearch.MediaSearchResponse, string) {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/media/search?"+query, nil)
	r.Header.Set("X-Api-Key", APIKey)
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	var response mediasearch.MediaSearchResponse
	if w.Code == http.StatusOK {
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
	}
	return w.Code, response, w.Body.String()
}

func (f *SearchFixture) Document(t *testing.T) (int64, int64) {
	t.Helper()
	first, second := f.message(t, "first-document"), f.message(t, "second-document")
	f.documentReport = storetest.MirroredPDF(t, f.Archive.Store, "attachments", first, second)
	return first, second
}

// AttachmentReader searches the mirrored documents in this fixture.
func (f *SearchFixture) AttachmentReader() *mediasearch.DocbankAttachmentReader {
	return &mediasearch.DocbankAttachmentReader{Store: f.Archive.Store, Client: f.client, Destination: "attachments"}
}

func (f *SearchFixture) TranscriptRequests() int {
	return f.docbank.requestCount()
}
