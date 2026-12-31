package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/api/mediasearch"
	"go.kenn.io/msgvault/internal/docbankmedia"
	"go.kenn.io/msgvault/internal/mediadelivery"
	"go.kenn.io/msgvault/internal/personscope"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/docbank"
	"go.kenn.io/msgvault/internal/store/docbank/ledger"
	"go.kenn.io/msgvault/internal/testutil/mediafixture"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

type mediaSearchFixture struct {
	*recordingFixture

	documentReport       *docbankmedia.SearchReport
	documentRequests     []docbankmedia.SearchRequest
	fenceResolves        int
	documentStatus       int
	documentReason       string
	duringDocumentSearch func()
	report               docbankmedia.SearchReport
	requests             []docbankmedia.SearchRequest
	validated            int
	duringSearch         func()
	remoteStatus         int
	waitForCancel        bool
}

func TestMediaSearchStatus(t *testing.T) {
	for _, state := range []string{"configured", "no reader", "no client"} {
		t.Run(state, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			f := newMediaSearchFixture(t)
			server := f.server(false)
			server.mediaSearchRateLimiter.Close()
			server.mediaSearchRateLimiter = NewRateLimiter(1, 1)
			t.Cleanup(server.mediaSearchRateLimiter.Close)
			require.True(server.mediaSearchRateLimiter.Allow("owner"))
			gate := &recordingOperationGate{allow: false}
			server.operationGate = gate
			switch state {
			case "no reader":
				server.messageRecordings = nil
			case "no client":
				server.messageRecordings.Client = nil
			}
			request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/media/search/status", nil)
			request.RemoteAddr = "127.0.0.1:1234"
			request.Header.Set("X-Api-Key", recordingsTestAPIKey)
			response := httptest.NewRecorder()
			server.Router().ServeHTTP(response, request)
			assert.Zero(f.validated)
			assert.Empty(f.requests)
			require.Equal(http.StatusOK, response.Code, response.Body.String())
			var status mediasearch.MediaSearchStatusResponse
			require.NoError(json.Unmarshal(response.Body.Bytes(), &status))
			assert.Equal(state == "configured", status.Configured)
			assert.Zero(f.docbank.requestCount())
			begin, _ := gate.counts()
			assert.Zero(begin)
			if state == "no reader" {
				server.operationGate = nil
				server.mediaSearchRateLimiter.Close()
				server.mediaSearchRateLimiter = NewRateLimiter(1, 1)
				t.Cleanup(server.mediaSearchRateLimiter.Close)
				code, _, raw := searchMediaFor(t, server, "q=words")
				assert.Equal(http.StatusServiceUnavailable, code, raw)
				assert.Contains(raw, "media_search_unavailable")
				assert.Contains(raw, "Configure Docbank to search transcripts and attachment text")
				assert.Empty(f.requests)
			}
		})
	}
}

func newMediaSearchFixture(t *testing.T) *mediaSearchFixture {
	t.Helper()
	f := &mediaSearchFixture{recordingFixture: newRecordingFixture(t), report: docbankmedia.SearchReport{
		MediaSourceSelection: true, MediaSelections: []docbankmedia.SearchMediaSelection{}, RequestedMode: "lexical", ActualMode: "lexical", Coverage: docbankmedia.SearchCoverage{State: "complete"}, Results: []docbankmedia.SearchHit{},
	}}
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/processing/source-fences/resolve":
			f.fenceResolves++
			assert.Equal(t, http.MethodPost, r.Method)
			var request map[string]json.RawMessage
			if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&request)) {
				return
			}
			assert.NotContains(t, request, "content_version_ids")
			assert.NoError(t, json.NewEncoder(w).Encode(struct {
				Fence docbankmedia.SearchFence `json:"fence"`
			}{docbankmedia.SearchFence{VaultUID: "00000000-0000-4000-8000-000000000010", ContentVersionIDs: []string{}}}))
		case "/api/v1/search", "/api/v1/search/validate":
			var request docbankmedia.SearchRequest
			if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&request)) {
				return
			}
			if r.URL.Path == "/api/v1/search/validate" {
				assert.Equal(t, "lexical", request.Mode)
			}
			assert.True(t, request.ContentFirst)
			if r.URL.Path == "/api/v1/search/validate" {
				assert.Nil(t, request.Fence)
				f.validated++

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
						assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{"title": http.StatusText(f.documentStatus), "status": f.documentStatus, "code": f.documentReason, "detail": "synthetic private detail"}))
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
				assert.NoError(t, json.NewEncoder(w).Encode(report))
				return
			}
			f.requests = append(f.requests, request)
			if f.waitForCancel {
				<-r.Context().Done()
				return
			}
			if f.remoteStatus != 0 {
				w.WriteHeader(f.remoteStatus)
				return
			}
			if f.duringSearch != nil {
				f.duringSearch()
			}
			assert.NoError(t, json.NewEncoder(w).Encode(f.report))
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

func (f *mediaSearchFixture) match(t *testing.T, id string) recordingSeed {
	t.Helper()
	seed := f.retained(t, id)
	_, err := f.f.Store.DB().ExecContext(t.Context(), f.f.Store.Rebind(`UPDATE beeper_media_deliveries SET profile = 'asr' WHERE processing_key = ?`), "delivery-"+id)
	require.NoError(t, err)
	f.report.Results = append(f.report.Results, docbankmedia.SearchHit{VaultUID: "vault", NodeID: 1, ContentVersionID: seed.contentVersionID,
		Rank: len(f.report.Results) + 1, Excerpt: "quarterly numbers", Evidence: []docbankmedia.SearchEvidence{{Kind: "rendition_segment", BuildID: "build", SegmentID: "segment", MediaSources: []docbankmedia.SearchMediaSource{{SourceID: seed.sourceID, SourceVersionID: "version", ContentVersionID: seed.contentVersionID}}}},
	})
	f.report.MediaSelections = append(f.report.MediaSelections, docbankmedia.SearchMediaSelection{SourceID: seed.sourceID, SourceVersionID: "version", ContentVersionID: seed.contentVersionID, Origin: "generated", Completeness: "complete"})
	f.report.Coverage.ScopedDocuments++
	f.report.Coverage.CompleteDocuments++
	return seed
}

func searchMediaFor(t *testing.T, server *Server, query string) (int, mediasearch.MediaSearchResponse, string) {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/media/search?"+query, nil)
	r.Header.Set("X-Api-Key", recordingsTestAPIKey)
	w := httptest.NewRecorder()
	server.Router().ServeHTTP(w, r)
	var response mediasearch.MediaSearchResponse
	if w.Code == http.StatusOK {
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
	}
	return w.Code, response, w.Body.String()
}

func TestMediaSearchOccurrencesAndTiming(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	t.Parallel()
	f := newMediaSearchFixture(t)
	seed := f.match(t, "first")
	f.sameAudio["second"] = "first"
	id := f.message(t, "second")
	f.audio(t, id, "second", "", "delivery-first", &mediadelivery.Result{VaultUID: "vault", DocbankSourceID: seed.sourceID, ContentVersionID: seed.contentVersionID})
	f.report.Results[0].Evidence[0].TimeSpan = &docbankmedia.MediaTimeSpan{StartMS: 1200, EndMS: 2800}
	sentAt := time.Date(2026, time.July, 18, 12, 0, 0, 0, time.UTC)
	_, err := f.f.Store.DB().ExecContext(t.Context(), f.f.Store.Rebind(`UPDATE messages SET subject = ?, sent_at = ? WHERE id = ?`), "Quarterly review", sentAt, seed.messageID)
	require.NoError(err)
	status, response, raw := searchMediaFor(t, f.server(true), "q=quarterly+numbers")
	require.Equal(http.StatusOK, status, raw)
	require.Len(response.Results, 2)
	assert.Equal(seed.messageID, response.Results[0].MessageID)
	assert.Equal("voice.wav", response.Results[0].Filename)
	assert.Equal("Quarterly review", response.Results[0].ContainingTitle)
	require.NotNil(response.Results[0].OccurredAt)
	assert.True(sentAt.Equal(*response.Results[0].OccurredAt), "occurred_at %s", response.Results[0].OccurredAt)
	assert.Equal(id, response.Results[1].MessageID)
	assert.Equal(int64(1200), *response.Results[1].StartMS)
	assert.False(response.Partial)
	require.Len(f.requests, 1)
	assert.Equal([]string{seed.contentVersionID}, f.requests[0].Fence.ContentVersionIDs)
	assert.Equal(0, f.docbank.requestCount())
	status, response, raw = searchMediaFor(t, f.server(true), "q=quarterly+numbers&limit=1")
	require.Equal(http.StatusOK, status, raw)
	assert.Len(response.Results, 1)
	assert.True(response.Truncated)
}

func TestMediaSearchEmptyAndCoverage(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	t.Parallel()
	f := newMediaSearchFixture(t)
	status, response, raw := searchMediaFor(t, f.server(true), "q=quarterly+numbers")
	require.Equal(http.StatusOK, status, raw)
	assert.Empty(response.Results)
	assert.False(response.Partial)
	assert.Equal(1, f.validated)
	assert.Empty(f.requests)
	seed := f.match(t, "filename-only")
	f.report.Results = []docbankmedia.SearchHit{}
	f.report.Coverage.State = "unknown"
	status, response, raw = searchMediaFor(t, f.server(true), "q=quarterly+numbers")
	require.Equal(http.StatusOK, status, raw)
	assert.Empty(response.Results)
	assert.Equal("unknown", response.Coverage.State)
	assert.True(response.Partial)
	assert.Equal([]string{seed.contentVersionID}, f.requests[0].Fence.ContentVersionIDs)
}

func TestMediaSearchCompletePopulation(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	t.Parallel()
	f := newMediaSearchFixture(t)
	f.retained(t, "seed")
	cloneSearchOccurrences(t, f, "msgvault:seed", 1000)
	seed := f.match(t, "beyond-worker-window")
	f.report.Coverage = docbankmedia.SearchCoverage{State: "incomplete", ScopedDocuments: 1002, CompleteDocuments: 1}
	status, response, raw := searchMediaFor(t, f.server(true), "q=quarterly+numbers")
	require.Equal(http.StatusOK, status, raw)
	require.Len(response.Results, 1)
	assert.Equal(seed.messageID, response.Results[0].MessageID)
	require.Len(f.requests, 1)
	assert.Len(f.requests[0].Fence.ContentVersionIDs, 1002)
}

func TestMediaSearchParametersAndAuthorization(t *testing.T) {
	assert := assert.New(t)

	t.Parallel()
	f := newMediaSearchFixture(t)
	for _, query := range []string{"q=words&mode=semantic", "q=words&mode=hybrid", "q=words&mode=invalid", "q=words&limit=101", "q=words&person_id=0", "q=words&participant_id=7&person_id=7", "q=words&direction=from_person", "q=words&person_id=7&direction=invalid", "q=words&person_id=7&direction=", "q=" + url.QueryEscape(strings.Repeat("x", 8193))} {
		status, _, raw := searchMediaFor(t, f.server(true), query)
		want := http.StatusBadRequest
		switch {
		case strings.Contains(query, "mode=semantic"):
			want = http.StatusServiceUnavailable
		case strings.Contains(query, "mode=hybrid"):
			want = http.StatusOK
		}
		assert.Equal(want, status, raw)
		if strings.Contains(query, "participant_id=7&person_id=7") {
			assert.Contains(raw, "mutually exclusive")
		}
		assert.Empty(f.requests)
	}
	w := httptest.NewRecorder()
	f.server(true).Router().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/media/search?q=words", nil))
	assert.Equal(http.StatusUnauthorized, w.Code)
}

// cloneSearchOccurrences creates clones that share the seed's attachment, message, source, and processing key and differ only in occurrence_ref and content_version_id.
func cloneSearchOccurrences(t *testing.T, f *mediaSearchFixture, ref string, count int) {
	t.Helper()
	// Clone mapped identities to exercise the public fence ceiling without thousands of imports.
	_, err := f.f.Store.DB().ExecContext(t.Context(), f.f.Store.Rebind(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < ?)
		INSERT INTO beeper_media_occurrences (
		destination_key, occurrence_ref, revision, source_type, source_identifier, source_conversation_id,
		source_message_id, source_attachment_id, source_part_key, source_sha256, byte_length,
		occurrence_json, request_filename, request_mime_type, retention_state, vault_uid,
		source_id, source_version_id, content_version_id, processing_key)
		SELECT destination_key, 'msgvault:copy-' || i, revision, source_type, source_identifier, source_conversation_id,
		source_message_id, source_attachment_id, source_part_key, source_sha256, byte_length,
		occurrence_json, request_filename, request_mime_type, retention_state, vault_uid,
		source_id, source_version_id, 'content-' || i, processing_key
		FROM beeper_media_occurrences, n WHERE occurrence_ref = ?`), count, ref)
	require.NoError(t, err)
}

func TestMediaSearchOversizedPopulation(t *testing.T) {
	assert := assert.New(t)

	t.Parallel()
	f := newMediaSearchFixture(t)
	f.retained(t, "seed")
	cloneSearchOccurrences(t, f, "msgvault:seed", docbankmedia.MaxSearchVersions)
	status, _, raw := searchMediaFor(t, f.server(true), "q=quarterly+numbers")
	assert.Equal(http.StatusBadRequest, status, raw)
	assert.Contains(raw, "media_search_scope_limit")
	assert.Empty(f.requests)
}

func TestMediaSearchParticipantScope(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	t.Parallel()
	f := newMediaSearchFixture(t)
	selected := f.match(t, "selected")
	aliased := f.match(t, "aliased")
	participant := f.f.EnsureParticipant("selected@example.com", "Selected Person", "example.com")
	alias := f.f.EnsureParticipant("alias@example.com", "Alias", "example.com")
	_, err := f.f.Store.LinkParticipants(participant, alias)
	require.NoError(err)
	for messageID, sender := range map[int64]int64{selected.messageID: participant, aliased.messageID: alias} {
		_, err = f.f.Store.DB().ExecContext(t.Context(), f.f.Store.Rebind(`UPDATE messages SET sender_id = ? WHERE id = ?`), sender, messageID)
		require.NoError(err)
	}
	fullReport := f.report
	f.duringSearch = func() {
		fence := f.requests[len(f.requests)-1].Fence.ContentVersionIDs
		f.report = fullReport
		f.report.Results = slices.DeleteFunc(slices.Clone(fullReport.Results), func(hit docbankmedia.SearchHit) bool {
			return !slices.Contains(fence, hit.ContentVersionID)
		})
		f.report.MediaSelections = slices.DeleteFunc(slices.Clone(fullReport.MediaSelections), func(selection docbankmedia.SearchMediaSelection) bool {
			return !slices.Contains(fence, selection.ContentVersionID)
		})
		f.report.Coverage.ScopedDocuments, f.report.Coverage.CompleteDocuments = len(f.report.Results), len(f.report.Results)
	}
	search := func(server *Server, parameters string) []int64 {
		t.Helper()
		status, response, raw := searchMediaFor(t, server, "q=quarterly+numbers&"+parameters)
		require.Equal(http.StatusOK, status, raw)
		var messageIDs []int64
		for _, result := range response.Results {
			messageIDs = append(messageIDs, result.MessageID)
		}
		return messageIDs
	}
	byParticipant := fmt.Sprintf("participant_id=%d", participant)

	assert.ElementsMatch([]int64{selected.messageID, aliased.messageID}, search(f.server(true), byParticipant), "live links widen the cluster")
	_, err = f.f.Store.UnlinkParticipants(participant, alias)
	require.NoError(err)
	assert.Equal([]int64{selected.messageID}, search(f.server(true), byParticipant), "unlinked alias leaves the cluster")
	assert.Equal([]string{selected.contentVersionID}, f.requests[len(f.requests)-1].Fence.ContentVersionIDs)

	analytical := f.server(true)
	clusters := fmt.Sprintf(`(%d::BIGINT, %d::BIGINT), (%d::BIGINT, %d::BIGINT)`, participant, participant, alias, participant)
	engine, _ := newExploreDuckDBFixtureWithClusters(t, exploreFixtureDefaultMessages, exploreFixtureDefaultRecipients, clusters, 3, identityCacheFixtureOptions{})
	analytical.SetAnalyticsEngine(engine, AnalyticsModeDuckDB)
	assert.ElementsMatch([]int64{selected.messageID, aliased.messageID}, search(analytical, byParticipant), "committed Explore clusters win over live links")

	_, err = f.f.Store.DB().ExecContext(t.Context(), f.f.Store.Rebind(`UPDATE messages SET sender_id = NULL WHERE id = ?`), selected.messageID)
	require.NoError(err)
	_, err = f.f.Store.DB().ExecContext(t.Context(), f.f.Store.Rebind(`INSERT INTO message_recipients (message_id, participant_id, recipient_type) VALUES (?, ?, 'mention')`), selected.messageID, participant)
	require.NoError(err)
	assert.Equal([]int64{selected.messageID}, search(f.server(true), byParticipant), "a mention matches like Explore's Person filter")
	assert.Empty(search(f.server(true), byParticipant+"&direction=from_person"), "a direction disables membership matching")
}

func TestMediaSearchPersonDirection(t *testing.T) {
	t.Parallel()
	for _, direction := range []string{"from_person", "to_person", "membership change", "person deleted", "all mapped", "multi mapped", "all hidden", "all bytes", "all late hidden", "all late bytes", "all wrong destination", "all late wrong destination", "all no audio", "competing delivery", "delivery input"} {
		t.Run(direction, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			f := newMediaSearchFixture(t)
			seed := f.match(t, "sender")
			scoped := strings.HasPrefix(direction, "all ") || strings.HasPrefix(direction, "multi ")
			state := ""
			if scoped {
				state = strings.SplitN(direction, " ", 2)[1]
			}
			var other recordingSeed
			if state == "no audio" {
				other.messageID = f.message(t, "other")
				other.attachmentID, _ = f.storedAudio(t, other.messageID, "other", "")
			} else if scoped {
				other = f.match(t, "other")
			} else {
				other = f.retained(t, "other")
			}
			participant := f.f.EnsureParticipant("speaker@example.com", "Speaker", "example.com")
			person, _, err := f.f.Store.CreatePersonFromParticipant(participant)
			require.NoError(err)
			_, err = f.f.Store.DB().ExecContext(t.Context(), f.f.Store.Rebind(`UPDATE messages SET sender_id = ? WHERE id = ?`), participant, seed.messageID)
			require.NoError(err)
			if scoped {
				_, err := f.f.Store.DB().ExecContext(t.Context(), f.f.Store.Rebind(`INSERT INTO message_recipients (message_id, participant_id, recipient_type) VALUES (?, ?, 'to')`), other.messageID, participant)
				require.NoError(err)
				change := func() {
					var err error
					switch strings.TrimPrefix(state, "late ") {
					case "hidden":
						_, err = f.f.Store.MergeDuplicates(t.Context(), seed.messageID, []int64{other.messageID}, "batch")
					case "bytes":
						_, err = f.f.Store.DB().ExecContext(t.Context(), f.f.Store.Rebind(`UPDATE attachments SET content_hash = ? WHERE id = ?`), strings.Repeat("c", 64), other.attachmentID)
					case "wrong destination":
						_, err = f.f.Store.DB().ExecContext(t.Context(), f.f.Store.Rebind(`UPDATE beeper_media_occurrences SET destination_key = 'other-destination' WHERE attachment_id = ?`), other.attachmentID)
					case "no audio":
						_, err = f.f.Store.DB().ExecContext(t.Context(), f.f.Store.Rebind(`UPDATE attachments SET filename = 'note.txt', mime_type = 'text/plain', media_type = 'file' WHERE id = ?`), other.attachmentID)
					}
					require.NoError(err)
				}
				if strings.HasPrefix(state, "late ") {
					f.duringSearch = change
				} else {
					change()
					if state != "mapped" {
						f.report.Results = f.report.Results[:1]
						f.report.MediaSelections = f.report.MediaSelections[:1]
						f.report.Coverage.ScopedDocuments, f.report.Coverage.CompleteDocuments = 1, 1
					}
				}
			}
			if direction == "competing delivery" || direction == "delivery input" {
				_, err := f.f.Store.DB().ExecContext(t.Context(), `UPDATE beeper_media_deliveries SET profile = 'supplied-transcript', supplied_input_id = 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa'`)
				require.NoError(err)
				f.report.MediaSelections[0].Origin = "supplied"
				f.report.MediaSelections[0].SuppliedInputID = strings.Repeat("a", 64)
				f.duringSearch = func() {
					if direction == "competing delivery" {
						f.sameAudio["competitor"] = "sender"
						f.retained(t, "competitor")
						f.report.Results = []docbankmedia.SearchHit{}
						f.report.MediaSelections = []docbankmedia.SearchMediaSelection{}
						f.report.Coverage.State = "incomplete"
						f.report.Coverage.CompleteDocuments = 0
					} else {
						_, err := f.f.Store.DB().ExecContext(t.Context(), `UPDATE beeper_media_deliveries SET supplied_input_id = 'cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc'`)
						assert.NoError(err)
					}
				}
			}
			relation := direction
			if direction == "competing delivery" || direction == "delivery input" {
				relation = "from_person"
			}
			if direction == "membership change" || direction == "person deleted" {
				relation = "from_person"
				if direction == "person deleted" {
					f.report.Results = []docbankmedia.SearchHit{}
				}
				f.duringSearch = func() {
					var err error
					if direction == "person deleted" {
						err = f.f.Store.DeletePersonContext(t.Context(), person.ID, person.Revision)
					} else {
						_, err = f.f.Store.DB().ExecContext(t.Context(), f.f.Store.Rebind(`UPDATE messages SET sender_id = NULL WHERE id = ?`), seed.messageID)
					}
					require.NoError(err)
				}
			}
			query := fmt.Sprintf("q=quarterly+numbers&person_id=%d", person.ID)
			if strings.HasPrefix(direction, "multi ") {
				query += "&direction=from_person,to_person"
			} else if !scoped {
				query += "&direction=" + relation
			}
			status, response, raw := searchMediaFor(t, f.server(true), query)
			if direction == "person deleted" {
				assert.Equal(http.StatusNotFound, status, raw)
				assert.Contains(raw, "person_not_found")
				return
			}
			require.Equal(http.StatusOK, status, raw)
			if scoped {
				wantFence := []string{seed.contentVersionID}
				if state == "mapped" || strings.HasPrefix(state, "late ") {
					wantFence = append(wantFence, other.contentVersionID)
				}
				require.Len(f.requests, 1)
				assert.ElementsMatch(wantFence, f.requests[0].Fence.ContentVersionIDs)
				wantResults := 1
				if state == "mapped" {
					wantResults = 2
				}
				assert.Len(response.Results, wantResults)
				for _, result := range response.Results {
					assert.True(result.MessageID == seed.messageID || state == "mapped" && result.MessageID == other.messageID)
				}
				gap := 0
				if strings.HasSuffix(state, "bytes") || strings.HasSuffix(state, "wrong destination") {
					gap = 1
				}
				assert.Equal(gap, response.UnavailableOccurrences)
				assert.Zero(response.PendingOccurrences)
				return
			}
			switch direction {
			case "from_person":
				require.Len(response.Results, 1)
				assert.Equal(seed.messageID, response.Results[0].MessageID)
				assert.NotEqual(other.messageID, response.Results[0].MessageID)
				assert.Equal([]string{seed.contentVersionID}, f.requests[0].Fence.ContentVersionIDs)
			case "membership change", "competing delivery", "delivery input":
				assert.Empty(response.Results)
				assert.True(response.Partial)
				assert.Equal([]string{seed.contentVersionID}, f.requests[0].Fence.ContentVersionIDs)
			default:
				assert.Empty(response.Results)
				assert.Equal(1, f.validated)
			}
		})
	}
}

func TestMediaSearchSelectedProfilesForSharedContent(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	t.Parallel()
	f := newMediaSearchFixture(t)
	generated := f.match(t, "generated")
	f.transcripts["supplied"] = "current supplied quarterly numbers"
	f.sameAudio["supplied"] = "generated"
	messageID := f.message(t, "supplied")
	supplied := f.audio(t, messageID, "supplied", "", "delivery-supplied", &mediadelivery.Result{VaultUID: "vault", DocbankSourceID: "other-source", ContentVersionID: generated.contentVersionID})
	_, err := f.f.Store.DB().ExecContext(t.Context(), f.f.Store.Rebind(`UPDATE beeper_media_deliveries SET phase = 'blocked' WHERE processing_key = ?`), "delivery-supplied")
	require.NoError(err)
	f.report.Results[0].Evidence[0].BuildID = "current-asr"
	f.report.Results[0].Excerpt = "current generated quarterly numbers"
	f.report.MediaSelections = append(f.report.MediaSelections, docbankmedia.SearchMediaSelection{SourceID: supplied.sourceID, SourceVersionID: "version", ContentVersionID: supplied.contentVersionID, Origin: "supplied", SuppliedInputID: supplied.suppliedInputID, Completeness: "complete"})
	f.report.Results = append(f.report.Results, docbankmedia.SearchHit{VaultUID: "vault", NodeID: 1, ContentVersionID: supplied.contentVersionID, Rank: 2, Excerpt: "current supplied quarterly numbers", Evidence: []docbankmedia.SearchEvidence{{Kind: "rendition_segment", BuildID: "current-supplied", SegmentID: "segment-supplied", MediaSources: []docbankmedia.SearchMediaSource{{SourceID: supplied.sourceID, SourceVersionID: "version", ContentVersionID: supplied.contentVersionID}}, TimeSpan: &docbankmedia.MediaTimeSpan{StartMS: 50, EndMS: 100}}}})
	status, response, raw := searchMediaFor(t, f.server(true), "q=quarterly+numbers")
	require.Equal(http.StatusOK, status, raw)
	require.Len(response.Results, 2)
	assert.Equal(generated.messageID, response.Results[0].MessageID)
	assert.Equal("generated", response.Results[0].Origin)
	assert.Equal(supplied.messageID, response.Results[1].MessageID)
	assert.Equal("supplied", response.Results[1].Origin)
	assert.Equal("current supplied quarterly numbers", response.Results[1].Excerpt)
	assert.False(response.Partial)
	assert.Zero(response.AttributionUnavailable)
	require.Len(f.requests, 1)
	assert.Len(f.requests[0].MediaSources, 2)
	assert.Len(f.requests[0].Fence.ContentVersionIDs, 1)
}

func TestMediaSearchRemoteErrors(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"503", "timeout"} {
		t.Run(name, func(t *testing.T) {
			f := newMediaSearchFixture(t)
			f.match(t, "matched")
			f.remoteStatus = http.StatusServiceUnavailable
			if name == "timeout" {
				f.remoteStatus = 0
				f.waitForCancel = true
			}
			r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/media/search?q=words", nil)
			r.Header.Set("X-Api-Key", recordingsTestAPIKey)
			if name == "timeout" {
				ctx, cancel := context.WithTimeout(r.Context(), 300*time.Millisecond) //nolint:kennlint // deadlinetest: the deadline is the expected result; the remote blocks until cancellation
				defer cancel()
				r = r.WithContext(ctx)
			}
			w := httptest.NewRecorder()
			f.server(true).Router().ServeHTTP(w, r)
			assert.Equal(t, http.StatusServiceUnavailable, w.Code, w.Body.String())
			if name == "timeout" {
				assert.Contains(t, w.Body.String(), "query_timeout")
			} else {
				assert.Contains(t, w.Body.String(), "media_search_unavailable")
			}
		})
	}
}

func TestMediaSearchBulkRevisionEligibility(t *testing.T) {
	t.Parallel()
	for _, change := range []string{"provider text", "supplied provider text", "supplied missing raw"} {
		t.Run(change, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)

			f := newMediaSearchFixture(t)
			seed := f.match(t, "matched")
			supplied := strings.HasPrefix(change, "supplied ")
			mutation := strings.TrimPrefix(change, "supplied ")
			if supplied {
				_, err := f.f.Store.DB().ExecContext(t.Context(), `UPDATE beeper_media_deliveries SET profile = 'supplied-transcript'`)
				require.NoError(err)
				f.report.MediaSelections[0].Origin = "supplied"
				f.report.MediaSelections[0].SuppliedInputID = seed.suppliedInputID
			}
			if !supplied && change == "provider text" {
				_, err := f.f.Store.DB().ExecContext(t.Context(), `UPDATE beeper_media_deliveries SET profile = 'supplied-transcript', phase = 'pending-process', operation_state = 'queued'`)
				require.NoError(err)
			}
			var err error
			switch mutation {
			case "provider text":
				f.transcripts["matched"] = "new transcript"
				f.writeRaw(t, seed.messageID, "matched")
			case "missing raw":
				_, err = f.f.Store.DB().ExecContext(t.Context(), `DELETE FROM message_raw`)
			}
			require.NoError(err)
			if mutation == "provider text" || mutation == "missing raw" {
				if supplied {
					f.report.MediaSelections = []docbankmedia.SearchMediaSelection{}
					f.report.Results = []docbankmedia.SearchHit{}
					f.report.Coverage.State = "incomplete"
					f.report.Coverage.CompleteDocuments = 0
				}
				status, response, raw := searchMediaFor(t, f.server(true), "q=words")
				require.Equal(http.StatusOK, status, raw)
				if supplied {
					assert.Empty(response.Results)
					require.Len(f.requests, 1)
					assert.Equal([]string{}, f.requests[0].MediaSources[0].SuppliedInputIDs)
					assert.True(response.Partial)
				} else {
					require.Len(response.Results, 1)
					assert.Equal(seed.messageID, response.Results[0].MessageID)
					assert.Len(f.requests, 1)
					assert.False(response.Partial)
					if change == "provider text" {
						assert.Empty(f.requests[0].MediaSources[0].SuppliedInputIDs)
					}
				}
			}
		})
	}
}

func TestMediaSearchUnreadySelectionKeepsReadyMatches(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"pending-process", "observing", "done", "missing revision", "generated pending", "hidden", "asr pending-process", "asr pending-process opt out"} {
		t.Run(state, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			f := newMediaSearchFixture(t)
			ready := f.match(t, "ready")
			unready := f.retained(t, "pending-selection")
			phase := state
			consent := !strings.HasSuffix(state, "opt out")
			if strings.HasPrefix(state, "asr ") {
				phase = strings.Fields(state)[1]
				_, err := f.f.Store.DB().ExecContext(t.Context(), f.f.Store.Rebind(`UPDATE beeper_media_deliveries SET profile = 'configured-asr', supplied_input_id = '' WHERE processing_key = ?`), "delivery-pending-selection")
				require.NoError(err)
			}
			if state == "missing revision" || strings.HasPrefix(state, "generated ") || state == "hidden" {
				phase = "pending-process"
			}
			_, err := f.f.Store.DB().ExecContext(t.Context(), f.f.Store.Rebind(`UPDATE beeper_media_deliveries SET phase = ?, operation_state = 'queued' WHERE processing_key = ?`), phase, "delivery-pending-selection")
			require.NoError(err)
			f.report.Coverage = docbankmedia.SearchCoverage{State: "incomplete", ScopedDocuments: 2, CompleteDocuments: 1}
			pending, unavailable := 1, 0
			if state == "done" || state == "missing revision" || !consent {
				pending, unavailable = 0, 1
			}
			if state == "missing revision" {
				require.NoError(f.f.Store.UpsertMessageRawWithFormat(unready.messageID, []byte("invalid"), "beeper_json"))
			}
			if strings.HasPrefix(state, "generated ") {
				f.report.MediaSelections = append(f.report.MediaSelections, docbankmedia.SearchMediaSelection{SourceID: unready.sourceID, SourceVersionID: "version", ContentVersionID: unready.contentVersionID, Origin: "generated", Completeness: "complete"})
				f.report.Coverage.State, f.report.Coverage.CompleteDocuments = "complete", 2
				pending = 0
			}
			if state == "hidden" {
				f.duringSearch = func() {
					_, err := f.f.Store.MergeDuplicates(t.Context(), ready.messageID, []int64{unready.messageID}, "batch")
					require.NoError(err)
				}
				pending = 0
			}
			queries := []string{"q=quarterly+numbers"}
			if state == "pending-process" {
				queries = append(queries, "q=absent+words")
			}
			for _, query := range queries {
				status, response, raw := searchMediaFor(t, f.server(consent), query)
				require.Equal(http.StatusOK, status, raw)
				assert.Equal(pending, response.PendingOccurrences)
				assert.Equal(unavailable, response.UnavailableOccurrences)
				assert.Zero(response.AttributionUnavailable)
				assert.Equal(!strings.HasPrefix(state, "generated "), response.Partial)
				if query == "q=quarterly+numbers" {
					require.Len(response.Results, 1)
					assert.Equal(ready.messageID, response.Results[0].MessageID)
					require.Len(f.requests, 1)
					assert.Contains(f.requests[0].Fence.ContentVersionIDs, unready.contentVersionID)
				} else {
					assert.Empty(response.Results)
				}
				f.report.Results = []docbankmedia.SearchHit{}
				f.duringSearch = nil
			}
		})
	}
}

func TestMediaSearchLocalGapsUseDurableWork(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"unmapped", "mapped", "another destination", "skipped"} {
		t.Run(state, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)

			f := newMediaSearchFixture(t)
			id := f.message(t, "pending")
			switch state {
			case "mapped":
				f.audio(t, id, "pending", "", "", nil)
			case "skipped":
				attachmentID, _ := f.storedAudio(t, id, "pending", "")
				_, err := f.f.Store.DB().ExecContext(t.Context(), f.f.Store.Rebind(`UPDATE attachments SET attachment_state = 'skipped', content_hash = NULL, storage_path = '' WHERE id = ?`), attachmentID)
				require.NoError(err)
			case "another destination":
				seed := f.audio(t, id, "pending", "", "", &mediadelivery.Result{VaultUID: "vault"})
				_, err := f.f.Store.DB().ExecContext(t.Context(), `UPDATE sources SET source_type = 'gmail'`)
				require.NoError(err)
				_, err = f.f.Store.DB().ExecContext(t.Context(), `UPDATE beeper_media_occurrences SET source_type = 'gmail', destination_key = 'other-destination'`)
				require.NoError(err)
				_, err = f.f.Store.DB().ExecContext(t.Context(), f.f.Store.Rebind(`UPDATE attachments SET filename = 'header.bin', mime_type = 'application/octet-stream', media_type = '' WHERE id = ?`), seed.attachmentID)
				require.NoError(err)
			default:
				attachmentID, _ := f.storedAudio(t, id, "pending", "")
				_, err := f.f.Store.DB().ExecContext(t.Context(), `UPDATE sources SET source_type = 'gmail'`)
				require.NoError(err)
				_, err = f.f.Store.DB().ExecContext(t.Context(), f.f.Store.Rebind(`UPDATE attachments SET filename = 'note.ogg', mime_type = 'application/octet-stream', attachment_role = 'unknown' WHERE id = ?`), attachmentID)
				require.NoError(err)
			}
			status, response, raw := searchMediaFor(t, f.server(true), "q=words")
			require.Equal(http.StatusOK, status, raw)
			assert.True(response.Partial)
			if state == "mapped" {
				assert.Equal(1, response.PendingOccurrences)
				assert.Zero(response.UnavailableOccurrences)
			} else {
				assert.Zero(response.PendingOccurrences)
				assert.Equal(1, response.UnavailableOccurrences)
			}
			assert.Empty(f.requests)
		})
	}
}

func TestMediaSearchSharedSourceAllowedInputs(t *testing.T) {
	t.Parallel()
	setup := func(t *testing.T) (f *mediaSearchFixture, first, second recordingSeed) {
		t.Helper()
		f = newMediaSearchFixture(t)
		f.transcripts["first-input"] = "caption A"
		first = f.retained(t, "first-input")
		f.sameAudio["second-input"] = "first-input"
		f.transcripts["second-input"] = "caption B"
		second = f.audio(t, f.message(t, "second-input"), "second-input", "", "delivery-second-input", &mediadelivery.Result{VaultUID: "vault", DocbankSourceID: first.sourceID, ContentVersionID: first.contentVersionID})
		return f, first, second
	}
	shared, sharedFirst, sharedSecond := setup(t)
	emptyReport := shared.report
	for _, test := range []struct {
		name              string
		hits, attribution int
		partial           bool
	}{
		{"caption A only", 0, 1, true}, {"neither caption", 0, 1, true}, {"caption B", 1, 1, true},
		{"generated", 2, 0, false}, {"generated nohit", 0, 0, false}, {"partial generated", 0, 0, true}, {"degraded provenance", 0, 0, true}, {"late caption", 0, 2, true}, {"hide unmatched", 0, 0, true}, {"hide selected", 0, 1, true}, {"no-hit bytes", 0, 1, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			f, first, second := shared, sharedFirst, sharedSecond
			f.report, f.requests = emptyReport, nil
			switch test.name {
			case "late caption", "hide unmatched", "hide selected", "no-hit bytes":
				f, first, second = setup(t) // These change the archive during the search.
			}
			source := docbankmedia.SearchMediaSource{SourceID: first.sourceID, SourceVersionID: "version", ContentVersionID: first.contentVersionID}
			selection := docbankmedia.SearchMediaSelection{SearchMediaSource: source, Origin: "supplied", SuppliedInputID: second.suppliedInputID, Completeness: "complete"}
			if strings.HasPrefix(test.name, "generated") || test.name == "partial generated" || test.name == "degraded provenance" {
				selection.Origin, selection.SuppliedInputID = "generated", ""
			}
			if test.name == "partial generated" {
				selection.Completeness = "partial"
			}
			if test.name == "degraded provenance" {
				selection.Completeness = "degraded_provenance"
			}
			f.report.MediaSelections = []docbankmedia.SearchMediaSelection{selection}
			f.report.Coverage = docbankmedia.SearchCoverage{State: "complete", ScopedDocuments: 1, CompleteDocuments: 1}
			if test.hits > 0 {
				f.report.Results = []docbankmedia.SearchHit{{VaultUID: "vault", NodeID: 1, ContentVersionID: first.contentVersionID, Rank: 1, Excerpt: "selected caption B", Evidence: []docbankmedia.SearchEvidence{{Kind: "rendition_segment", BuildID: "build", SegmentID: "segment", MediaSources: []docbankmedia.SearchMediaSource{source}}}}}
			}
			f.duringSearch = func() {
				var err error
				switch test.name {
				case "late caption":
					f.transcripts["second-input"] = "edited caption B"
					f.writeRaw(t, second.messageID, "second-input")
				case "hide unmatched", "hide selected":
					hidden := first.messageID
					if test.name == "hide selected" {
						hidden = second.messageID
					}
					_, err = f.f.Store.MergeDuplicates(t.Context(), f.message(t, "survivor"), []int64{hidden}, "hidden")
				case "no-hit bytes":
					_, err = f.f.Store.DB().ExecContext(t.Context(), f.f.Store.Rebind(`UPDATE attachments SET content_hash = ? WHERE id = ?`), strings.Repeat("c", 64), second.attachmentID)
				}
				require.NoError(err)
			}
			status, response, raw := searchMediaFor(t, f.server(true), "q="+url.QueryEscape(test.name))
			require.Equal(http.StatusOK, status, raw)
			require.Len(f.requests, 1)
			require.Len(f.requests[0].MediaSources, 1)
			assert.ElementsMatch([]string{first.suppliedInputID, second.suppliedInputID}, f.requests[0].MediaSources[0].SuppliedInputIDs)
			assert.Len(response.Results, test.hits)
			assert.Equal(test.attribution, response.AttributionUnavailable)
			assert.Equal(test.partial, response.Partial)
			if test.name == "caption B" {
				assert.Equal(second.messageID, response.Results[0].MessageID)
			}
		})
	}
}

// The cases build on one archive, because each needs all 64 allowed inputs.
func TestMediaSearchSuppliedInputLimit(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	f := newMediaSearchFixture(t)
	f.transcripts["first-input"] = "caption A"
	first := f.retained(t, "first-input")
	inputs := []string{first.suppliedInputID}
	addInput := func(i int) string {
		id := fmt.Sprintf("caption-%d", i)
		f.transcripts[id] = id
		f.sameAudio[id] = "first-input"
		seed := f.audio(t, f.message(t, id), id, "", "delivery-"+id, &mediadelivery.Result{VaultUID: "vault", DocbankSourceID: first.sourceID, ContentVersionID: first.contentVersionID})
		f.deliver(t, "delivery-"+id, "succeeded")
		inputs = append(inputs, seed.suppliedInputID)
		return id
	}
	for i := 1; i < 64; i++ {
		addInput(i)
	}
	// A repeated caption on another occurrence uses the same allowed input.
	f.transcripts["duplicate"] = "caption A"
	f.sameAudio["duplicate"] = "first-input"
	f.audio(t, f.message(t, "duplicate"), "duplicate", "", "delivery-first-input", &mediadelivery.Result{VaultUID: "vault", DocbankSourceID: first.sourceID, ContentVersionID: first.contentVersionID})
	emptyReport := f.report
	search := func(t *testing.T) mediasearch.MediaSearchResponse {
		t.Helper()
		f.requests, f.validated = nil, 0
		status, response, raw := searchMediaFor(t, f.server(true), "q=words")
		require.Equal(http.StatusOK, status, raw)
		assert.Zero(t, response.PendingOccurrences)
		return response
	}
	requireRequest := func(t *testing.T, selected recordingSeed, wantInputs []string) {
		t.Helper()
		assert.Zero(t, f.validated)
		require.Len(f.requests, 1)
		assert.Equal(t, []string{selected.contentVersionID}, f.requests[0].Fence.ContentVersionIDs)
		require.Len(f.requests[0].MediaSources, 1)
		assert.Equal(t, docbankmedia.SearchMediaSource{SourceID: selected.sourceID, SourceVersionID: "version", ContentVersionID: selected.contentVersionID}, f.requests[0].MediaSources[0].SearchMediaSource)
		assert.ElementsMatch(t, wantInputs, f.requests[0].MediaSources[0].SuppliedInputIDs)
	}

	t.Run("64 inputs", func(t *testing.T) {
		f.report.MediaSelections = []docbankmedia.SearchMediaSelection{{SourceID: first.sourceID, SourceVersionID: "version", ContentVersionID: first.contentVersionID, Origin: "supplied", SuppliedInputID: first.suppliedInputID, Completeness: "complete"}}
		response := search(t)
		assert.Zero(t, response.UnavailableOccurrences)
		requireRequest(t, first, inputs)
	})

	last := addInput(64)
	t.Run("65 inputs with pending caption", func(t *testing.T) {
		_, err := f.f.Store.DB().ExecContext(t.Context(), f.f.Store.Rebind(`UPDATE beeper_media_deliveries SET phase = 'pending-process', operation_state = 'queued' WHERE processing_key = ?`), "delivery-"+last)
		require.NoError(err)
		f.report = emptyReport
		response := search(t)
		assert.Equal(t, 66, response.UnavailableOccurrences)
		assert.True(t, response.Partial)
		assert.Empty(t, f.requests)
		assert.Equal(t, 1, f.validated)
		assert.Empty(t, response.Results)
	})
	f.deliver(t, "delivery-"+last, "succeeded")

	t.Run("65 inputs and shared content version", func(t *testing.T) {
		shared := f.audio(t, f.message(t, "shared"), "shared", "", "delivery-shared", &mediadelivery.Result{VaultUID: "vault", DocbankSourceID: "ordinary-source", ContentVersionID: first.contentVersionID})
		f.deliver(t, "delivery-shared", "succeeded")
		source := docbankmedia.SearchMediaSource{SourceID: shared.sourceID, SourceVersionID: "version", ContentVersionID: shared.contentVersionID}
		f.report = emptyReport
		f.report.MediaSelections = []docbankmedia.SearchMediaSelection{{SearchMediaSource: source, Origin: "supplied", SuppliedInputID: shared.suppliedInputID, Completeness: "complete"}}
		f.report.Results = []docbankmedia.SearchHit{{VaultUID: "vault", NodeID: 1, ContentVersionID: shared.contentVersionID, Rank: 1, Excerpt: "ordinary caption", Evidence: []docbankmedia.SearchEvidence{{Kind: "rendition_segment", BuildID: "build", SegmentID: "segment", MediaSources: []docbankmedia.SearchMediaSource{source}}}}}
		response := search(t)
		assert.Equal(t, 66, response.UnavailableOccurrences)
		assert.True(t, response.Partial)
		requireRequest(t, shared, []string{shared.suppliedInputID})
		require.Len(response.Results, 1)
		assert.Equal(t, shared.messageID, response.Results[0].MessageID)
		_, err := f.f.Store.DB().ExecContext(t.Context(), f.f.Store.Rebind(`DELETE FROM beeper_media_occurrences WHERE attachment_id = ?`), shared.attachmentID)
		require.NoError(err)
		_, err = f.f.Store.DB().ExecContext(t.Context(), f.f.Store.Rebind(`DELETE FROM attachments WHERE id = ?`), shared.attachmentID)
		require.NoError(err)
	})

	t.Run("65 inputs and ordinary recording", func(t *testing.T) {
		f.report = emptyReport
		ordinary := f.match(t, "ordinary")
		response := search(t)
		assert.Equal(t, 66, response.UnavailableOccurrences)
		assert.True(t, response.Partial)
		requireRequest(t, ordinary, []string{ordinary.suppliedInputID})
		require.Len(response.Results, 1)
		assert.Equal(t, ordinary.messageID, response.Results[0].MessageID)
	})
}

func (f *mediaSearchFixture) attachmentReader() *mediasearch.DocbankAttachmentReader {
	return &mediasearch.DocbankAttachmentReader{Store: docbank.New(f.f.Store), Client: f.client, Destination: "attachments"}
}

func (f *mediaSearchFixture) document(t *testing.T, server *Server) (int64, int64) {
	t.Helper()
	first, second := f.message(t, "first-document"), f.message(t, "second-document")
	server.docbankAttachments = f.attachmentReader()
	f.documentReport = mediafixture.MirroredPDF(t, f.f.Store, "attachments", first, second)
	return first, second
}

func TestMediaSearchDocumentsShared(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := newMediaSearchFixture(t)
	recording := f.match(t, "audio")
	server := f.server(false)
	first, second := f.document(t, server)
	query := "q=quartz"
	hash := strings.Repeat("b", 64)
	staleDocumentVersion := "00000000-0000-4000-8000-000000000002"
	require.NoError(f.f.Store.UpsertAttachmentRecord(t.Context(), first, store.AttachmentWrite{ContentHash: hash, Filename: "stale.pdf", StoragePath: "bb/" + hash, State: "stored"}))
	require.NoError(docbank.New(f.f.Store).RecordDocbankAttachment(t.Context(), "attachments", docbank.DocbankAttachmentDelivery{ContentHash: hash, MIMEType: "application/pdf"}, ledger.DocbankAttachmentRef{NodeID: 8, VersionID: staleDocumentVersion}, ""))
	status, response, raw := searchMediaFor(t, server, query)
	require.Equal(http.StatusOK, status, raw)
	require.NotNil(response.Attachments)
	require.Len(response.Results, 1)
	assert.Equal(recording.messageID, response.Results[0].MessageID)
	assert.Equal("generated", response.Results[0].Origin)
	assert.False(response.Attachments.Truncated)
	require.Nil(response.Attachments.Error, raw)
	require.Len(response.Attachments.Results, 2)
	assert.ElementsMatch([]int64{first, second}, []int64{response.Attachments.Results[0].MessageID, response.Attachments.Results[1].MessageID})
	for _, hit := range response.Attachments.Results {
		assert.Equal("quartz in the PDF", hit.Excerpt)
	}
}

func TestMediaSearchDocumentsOccurrenceLimit(t *testing.T) {
	for _, test := range []struct {
		name             string
		query            string
		docbankTruncated bool
		results          int
	}{
		{"occurrence limit", "q=quartz&limit=1", false, 1},
		{"Docbank limit", "q=quartz", true, 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			f := newMediaSearchFixture(t)
			f.match(t, "audio")
			server := f.server(false)
			f.document(t, server)
			f.documentReport.Truncated = test.docbankTruncated
			status, response, raw := searchMediaFor(t, server, test.query)
			require.Equal(http.StatusOK, status, raw)
			require.NotNil(response.Attachments)
			assert.True(response.Attachments.Truncated)
			require.Len(response.Attachments.Results, test.results)
			for _, hit := range response.Attachments.Results {
				assert.Equal("quartz in the PDF", hit.Excerpt)
			}
		})
	}
}

func TestMediaSearchDocumentsSearchesPastFenceLimit(t *testing.T) {
	t.Parallel()
	setup := func(t *testing.T) (f *mediaSearchFixture, first, second int64) {
		t.Helper()
		f = newMediaSearchFixture(t)
		f.match(t, "audio")
		first, second = f.document(t, f.server(false))
		return f, first, second
	}
	seedVersions := func(f *mediaSearchFixture, message int64, last int) {
		var documents []storetest.DocumentAttachment
		for i := 2; i <= last; i++ {
			documents = append(documents, storetest.DocumentAttachment{MIMEType: "application/pdf", VersionID: fmt.Sprintf("00000000-0000-4000-8000-%012x", i)})
		}
		f.f.SeedDocumentAttachments(message, documents)
	}
	shared, sharedFirst, sharedSecond := setup(t)
	sharedReport := *shared.documentReport
	seedVersions(shared, sharedFirst, 7)
	// A recent version sorts differently by date and ID, exposing API reordering.
	_, err := shared.f.Store.DB().ExecContext(t.Context(), shared.f.Store.Rebind(`UPDATE attachments SET message_id = ? WHERE LOWER(content_hash) = (SELECT content_hash FROM docbank_attachment_deliveries WHERE version_id = ?)`), sharedSecond, "00000000-0000-4000-8000-000000000007")
	require.NoError(t, err)
	_, err = shared.f.Store.DB().ExecContext(t.Context(), shared.f.Store.Rebind(`UPDATE messages SET sent_at=?,received_at=NULL,internal_date=NULL WHERE id=?`), time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), sharedSecond)
	require.NoError(t, err)
	for _, tc := range []struct {
		name                 string
		mode                 string
		hiddenBetweenBatches bool
		laterBatchFailure    bool
	}{
		{name: "all batches"},
		{name: "semantic batches", mode: "semantic"},
		{name: "hybrid batches", mode: "hybrid"},
		{name: "later batch failure", laterBatchFailure: true},
		{name: "hidden between batches", hiddenBetweenBatches: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			readOnly := !tc.laterBatchFailure && !tc.hiddenBetweenBatches
			f, first, second := shared, sharedFirst, sharedSecond
			if readOnly {
				report := sharedReport
				f.documentReport, f.documentRequests = &report, nil
			} else {
				f, first, second = setup(t)
			}
			server := f.server(false)
			server.docbankAttachments = f.attachmentReader()
			mode := tc.mode
			if mode == "" {
				mode = "lexical"
			}
			const batchLimit = 4
			server.docbankAttachments.MaxSearchVersions = batchLimit
			server.docbankAttachments.SearchProfile = "existing-profile"
			f.documentReport.RequestedMode, f.documentReport.ActualMode = mode, mode
			f.documentReport.Coverage = docbankmedia.SearchCoverage{State: "complete", ScopedDocuments: 1, CompleteDocuments: 1}
			lastVersion := 7
			if tc.hiddenBetweenBatches {
				lastVersion = 6
			}
			if !readOnly {
				seedVersions(f, first, lastVersion)
			}
			if tc.hiddenBetweenBatches {
				survivor := f.message(t, "visible-document")
				_, err := f.f.Store.DB().ExecContext(t.Context(), f.f.Store.Rebind(`UPDATE attachments SET message_id = ? WHERE LOWER(content_hash) = (SELECT content_hash FROM docbank_attachment_deliveries WHERE version_id = ?)`), survivor, "00000000-0000-4000-8000-000000000006")
				require.NoError(err)
				template := f.documentReport.Results[0]
				f.documentReport.Results = nil
				for _, version := range []int{1, 2, 5, 6} {
					hit := template
					hit.ContentVersionID = fmt.Sprintf("00000000-0000-4000-8000-%012x", version)
					hit.Rank = 1
					if version == 2 || version == 6 {
						hit.Rank = 2
					}
					hit.Excerpt = fmt.Sprintf("quartz %d", version)
					f.documentReport.Results = append(f.documentReport.Results, hit)
				}
				f.duringDocumentSearch = func() {
					if len(f.documentRequests) == 2 {
						assert.NoError(f.f.Store.MarkMessagesDeletedBatch(t.Context(), f.f.Source.ID, []string{"first-document", "second-document"}))
					}
				}

				status, response, raw := searchMediaFor(t, server, "q=quartz&limit=2")
				require.Equal(http.StatusOK, status, raw)
				require.Len(f.documentRequests, 2)
				assert.Len(f.documentRequests[0].Fence.ContentVersionIDs, batchLimit)
				assert.Equal([]string{"00000000-0000-4000-8000-000000000005", "00000000-0000-4000-8000-000000000006"}, f.documentRequests[1].Fence.ContentVersionIDs)
				require.NotNil(response.Attachments)
				require.Nil(response.Attachments.Error)
				require.Len(response.Attachments.Results, 1)
				assert.Equal(survivor, response.Attachments.Results[0].MessageID)
				assert.Equal("quartz 6", response.Attachments.Results[0].Excerpt)
				assert.False(response.Attachments.Truncated)
				return
			}
			if tc.laterBatchFailure {
				f.duringDocumentSearch = func() {
					if len(f.documentRequests) == 2 {
						f.documentStatus = http.StatusServiceUnavailable
					}
				}
			} else {
				template := f.documentReport.Results[0]
				f.documentReport.Results = []docbankmedia.SearchHit{
					{ContentVersionID: "00000000-0000-4000-8000-000000000002", Rank: 1, Excerpt: "first batch, first hit"},
					{ContentVersionID: "00000000-0000-4000-8000-000000000003", Rank: 2, Excerpt: "first batch, second hit"},
					{ContentVersionID: "00000000-0000-4000-8000-000000000007", Rank: 3, Excerpt: "first batch, third hit"},
					{ContentVersionID: "00000000-0000-4000-8000-000000000005", Rank: 1, Excerpt: "second batch, first hit"},
					{ContentVersionID: "00000000-0000-4000-8000-000000000006", Rank: 2, Excerpt: "second batch, second hit"},
					{ContentVersionID: "00000000-0000-4000-8000-000000000004", Rank: 3, Excerpt: "second batch, third hit"},
				}
				for i := range f.documentReport.Results {
					f.documentReport.Results[i].VaultUID = template.VaultUID
					f.documentReport.Results[i].NodeID = template.NodeID
					f.documentReport.Results[i].Evidence = template.Evidence
				}
			}
			status, response, raw := searchMediaFor(t, server, "q=quartz&limit=3&mode="+mode)
			require.Equal(http.StatusOK, status, raw)
			require.NotNil(response.Attachments)
			if tc.laterBatchFailure {
				require.Len(f.documentRequests, 2)
				assert.Contains(f.documentRequests[0].Fence.ContentVersionIDs, f.documentReport.Results[0].ContentVersionID)
				assert.NotContains(f.documentRequests[1].Fence.ContentVersionIDs, f.documentReport.Results[0].ContentVersionID)
				assert.Nil(response.Attachments.Error)
				assert.NotEmpty(response.Results, "recording matches remain available")
				assert.True(response.Attachments.Truncated, "the failed batch leaves attachment results incomplete")
				assert.True(response.Attachments.Partial)
				assert.Equal("incomplete", response.Attachments.Coverage.State)
				var messageIDs []int64
				for _, hit := range response.Attachments.Results {
					messageIDs = append(messageIDs, hit.MessageID)
					assert.Equal("quartz in the PDF", hit.Excerpt)
				}
				assert.ElementsMatch([]int64{first, second}, messageIDs, "retain both attachment occurrences from the successful first batch")
				return
			}
			assert.Nil(response.Attachments.Error)
			assert.Equal(mode, response.Attachments.ActualMode)
			assert.Equal(2, response.Attachments.Coverage.ScopedDocuments)
			assert.Equal(2, response.Attachments.Coverage.CompleteDocuments)
			assert.Equal("complete", response.Attachments.Coverage.State)
			assert.False(response.Attachments.Partial)
			require.Len(response.Attachments.Results, 3)
			assert.Equal("first batch, first hit", response.Attachments.Results[0].Excerpt)
			assert.Equal("second batch, first hit", response.Attachments.Results[1].Excerpt)
			assert.Equal("first batch, second hit", response.Attachments.Results[2].Excerpt)
			assert.True(response.Attachments.Truncated)
			require.Len(f.documentRequests, 2)
			var versions []string
			for _, request := range f.documentRequests {
				assert.LessOrEqual(len(request.Fence.ContentVersionIDs), batchLimit)
				versions = append(versions, request.Fence.ContentVersionIDs...)
			}
			assert.Len(versions, lastVersion)
			for i := 1; i <= lastVersion; i++ {
				assert.Contains(versions, fmt.Sprintf("00000000-0000-4000-8000-%012x", i))
			}
		})
	}
}

func TestMediaSearchDocumentsAttachmentFailure(t *testing.T) {
	t.Parallel()
	f := newMediaSearchFixture(t)
	f.match(t, "audio")
	f.document(t, f.server(false))
	for _, test := range []struct {
		name   string
		status int
		code   string
	}{
		{"unavailable", http.StatusServiceUnavailable, ""},
		{"rejected query", http.StatusBadRequest, "invalid_media_search"},
		{"store failure", 0, "server_error"},
		{"late store failure", 0, "server_error"},
	} {
		t.Run(test.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			server := f.server(false)
			server.docbankAttachments = f.attachmentReader()
			f.documentStatus, f.duringDocumentSearch = test.status, nil
			storeFailure := func() {
				_, err := f.f.Store.DB().ExecContext(t.Context(), `ALTER TABLE docbank_attachment_deliveries RENAME TO unavailable_attachment_deliveries`)
				require.NoError(err)
				t.Cleanup(func() {
					// Cleanup runs after the test context is canceled.
					_, err := f.f.Store.DB().ExecContext(context.WithoutCancel(t.Context()), `ALTER TABLE unavailable_attachment_deliveries RENAME TO docbank_attachment_deliveries`)
					require.NoError(err)
				})
			}
			switch test.name {
			case "store failure":
				storeFailure()
			case "late store failure":
				f.duringDocumentSearch = storeFailure
			}
			status, response, raw := searchMediaFor(t, server, "q=quartz")
			require.Equal(http.StatusOK, status, raw)
			require.NotNil(response.Attachments)
			require.NotNil(response.Attachments.Error)
			assert.Empty(response.Attachments.Results)
			assert.NotEmpty(response.Results)
			if test.code != "" {
				assert.Equal(test.code, response.Attachments.Error.Error)
			}
		})
	}
}

func TestMediaSearchDocumentsEmptyScope(t *testing.T) {
	for _, name := range []string{"no versions in scope", "no Docbank hits", "semantic no versions"} {
		t.Run(name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			f := newMediaSearchFixture(t)
			f.match(t, "audio")
			server := f.server(false)
			if name != "no Docbank hits" {
				server.docbankAttachments = &mediasearch.DocbankAttachmentReader{Store: docbank.New(f.f.Store), Client: f.client, Destination: "attachments"}
			} else {
				f.document(t, server)
				f.documentReport.Results = []docbankmedia.SearchHit{}
			}
			query := "q=quartz"
			if name == "semantic no versions" {
				server.docbankAttachments.SearchProfile = "existing-profile"
				query += "&mode=semantic"
			}
			status, response, raw := searchMediaFor(t, server, query)
			require.Equal(http.StatusOK, status, raw)
			require.NotNil(response.Attachments)
			assert.Nil(response.Attachments.Error)
			assert.Empty(response.Attachments.Results)
			assert.False(response.Attachments.Truncated)
			if name != "no Docbank hits" {
				assert.Equal("unavailable", response.Attachments.ActualMode)
				assert.Empty(f.documentRequests)
			}
			if name == "semantic no versions" {
				assert.Equal("unavailable", response.Attachments.ActualMode)
				assert.True(response.Attachments.Partial)
				assert.Equal("unknown", response.Attachments.Coverage.State)
				assert.Empty(f.documentRequests)
				assert.Empty(f.requests)
			}
		})
	}
}

func TestMediaSearchDocumentsRecordingFailure(t *testing.T) {
	f := newMediaSearchFixture(t)
	f.match(t, "audio")
	f.document(t, f.server(false))
	report := f.report
	for _, test := range []struct {
		name            string
		recordingStatus int
		documentStatus  int
		timeout         bool
		status          int
	}{
		{"timeout", 0, 0, true, http.StatusOK},
		{"unavailable", http.StatusServiceUnavailable, 0, false, http.StatusOK},
		{"late store failure", 0, 0, false, http.StatusOK},
		{"rejected query", http.StatusBadRequest, 0, false, http.StatusBadRequest},
		{"both fail", http.StatusServiceUnavailable, http.StatusServiceUnavailable, false, http.StatusServiceUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			f.report, f.duringSearch = report, nil
			server := f.server(false)
			server.docbankAttachments = f.attachmentReader()
			f.remoteStatus, f.documentStatus = test.recordingStatus, test.documentStatus
			f.waitForCancel = test.timeout
			if test.name == "late store failure" {
				f.report.Truncated = true
				f.duringSearch = func() {
					_, err := f.f.Store.DB().ExecContext(t.Context(), `ALTER TABLE beeper_media_occurrences RENAME TO unavailable_media_occurrences`)
					assert.NoError(err)
				}
				t.Cleanup(func() {
					// Cleanup runs after the test context is canceled.
					_, err := f.f.Store.DB().ExecContext(context.WithoutCancel(t.Context()), `ALTER TABLE unavailable_media_occurrences RENAME TO beeper_media_occurrences`)
					require.NoError(err)
				})
			}
			ctx := t.Context()
			if test.timeout {
				var cancel context.CancelFunc
				// The document search must finish before this deadline.
				ctx, cancel = context.WithTimeout(ctx, 2*time.Second)
				defer cancel()
			}
			request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/media/search?q=quartz", nil).WithContext(ctx)
			request.Header.Set("X-Api-Key", recordingsTestAPIKey)
			recorder := httptest.NewRecorder()
			server.Router().ServeHTTP(recorder, request)
			raw := recorder.Body.String()
			require.Equal(test.status, recorder.Code, raw)
			if test.status == http.StatusBadRequest {
				assert.Contains(raw, `"error":"invalid_media_search"`)
				return
			}
			if test.status != http.StatusOK {
				return
			}
			var response mediasearch.MediaSearchResponse
			require.NoError(json.Unmarshal(recorder.Body.Bytes(), &response))
			require.NotNil(response.Attachments)
			require.NotNil(response.RecordingsError)
			assert.Equal(docbankmedia.SearchCoverage{State: "unknown"}, response.Coverage)
			assert.False(response.Truncated)
			assert.Zero(response.PendingOccurrences)
			assert.Zero(response.UnavailableOccurrences)
			assert.Zero(response.AttributionUnavailable)
			assert.Empty(response.Results)
			assert.True(response.Partial)
			assert.False(response.Attachments.Truncated)
			require.Len(response.Attachments.Results, 2)
			for _, hit := range response.Attachments.Results {
				assert.Equal("quartz in the PDF", hit.Excerpt)
			}
		})
	}
}

func TestMediaSearchDocumentsUnlinkedDuringSearch(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := newMediaSearchFixture(t)
	f.match(t, "audio")
	server := f.server(false)
	first, second := f.document(t, server)
	query := "q=quartz"
	participant := f.f.EnsureParticipant("reader@example.com", "Reader", "example.com")
	alias := f.f.EnsureParticipant("alias@example.com", "Alias", "example.com")
	_, err := f.f.Store.LinkParticipants(participant, alias)
	require.NoError(err)
	_, err = f.f.Store.DB().ExecContext(t.Context(), f.f.Store.Rebind(`UPDATE messages SET sender_id=? WHERE id IN (?,?)`), alias, first, second)
	require.NoError(err)
	query += "&participant_id=" + strconv.FormatInt(participant, 10)
	f.duringDocumentSearch = func() {
		_, err := f.f.Store.UnlinkParticipants(participant, alias)
		assert.NoError(err)
	}
	status, response, raw := searchMediaFor(t, server, query)
	require.Equal(http.StatusOK, status, raw)
	require.NotNil(response.Attachments)
	assert.Empty(response.Results)
	assert.False(response.Attachments.Truncated)
	require.Empty(response.Attachments.Results)
}

// Local attribution can outlast the remote budget after a successful response.
func TestMediaSearchLocalMappingAfterDocbankBudget(t *testing.T) {
	for _, kind := range []string{"recording", "attachment"} {
		t.Run(kind, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			f := newMediaSearchFixture(t)
			recording := f.match(t, "audio")
			server := f.server(false)
			remoteCtx, cancel := context.WithCancel(t.Context())
			defer cancel()
			resolve := func() (*personscope.Scope, error) {
				// The request still has time for local queries when Docbank's budget ends.
				cancel()
				return nil, nil //nolint:nilnil // No Person filter searches the full visible archive.
			}
			if kind == "recording" {
				response, err := server.messageRecordings.SearchRecordings(t.Context(), remoteCtx, "quartz", "lexical", 20, nil, resolve)
				require.NoError(err)
				require.Len(response.Results, 1)
				assert.Equal(recording.messageID, response.Results[0].MessageID)
			} else {
				first, second := f.document(t, server)
				response, err := server.docbankAttachments.SearchAttachments(t.Context(), remoteCtx, "quartz", "lexical", 20, nil, resolve)
				require.NoError(err)
				assert.Nil(response.Error)
				var messages []int64
				for _, hit := range response.Results {
					messages = append(messages, hit.MessageID)
				}
				assert.ElementsMatch([]int64{first, second}, messages)
			}
		})
	}
}

func TestMediaSearchDocumentModes(t *testing.T) {
	for _, mode := range []string{"semantic", "hybrid"} {
		t.Run(mode, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			f := newMediaSearchFixture(t)
			server := f.server(false)
			first, second := f.document(t, server)
			_, imageErr := f.f.Store.DB().ExecContext(t.Context(), `UPDATE docbank_attachment_deliveries SET mime_type='image/png' WHERE destination_key='attachments'`)
			require.NoError(imageErr)
			server.docbankAttachments.SearchProfile = "existing-profile"
			f.documentReport.RequestedMode, f.documentReport.ActualMode = mode, mode
			f.documentReport.Coverage = docbankmedia.SearchCoverage{State: "complete", BindingRequired: true, ScopedDocuments: 1, CompleteDocuments: 1}
			f.documentReport.Results[0].Evidence = []docbankmedia.SearchEvidence{{Kind: "embedding"}}
			f.documentReport.Results[0].Excerpt = ""
			status, response, raw := searchMediaFor(t, server, "q=related+ideas&mode="+mode)
			require.Equal(http.StatusOK, status, raw)
			require.NotNil(response.Attachments)
			require.Nil(response.Attachments.Error, raw)
			require.Len(response.Attachments.Results, 2)
			assert.ElementsMatch([]int64{first, second}, []int64{response.Attachments.Results[0].MessageID, response.Attachments.Results[1].MessageID})
			assert.Equal(mode, response.Attachments.RequestedMode)
			assert.Equal(mode, response.Attachments.ActualMode)
			assert.False(response.Attachments.Partial)
			require.Len(f.documentRequests, 1)
			assert.Equal("existing-profile", f.documentRequests[0].Profile)
			assert.Empty(response.Attachments.Results[0].Excerpt)
			// Recordings have no search profile configured.
			if mode == "semantic" {
				require.NotNil(response.RecordingsError)
				assert.Equal("media_search_mode_unavailable", response.RecordingsError.Error)
				assert.Contains(response.RecordingsError.Message, "integrations.docbank.recording_search_profile")
			} else {
				assert.Nil(response.RecordingsError)
				assert.Equal([]string{"semantic_unconfigured"}, response.Degradations)
				assert.True(response.Partial)
			}
		})
	}
}

func TestMediaSearchRecordingModes(t *testing.T) {
	for _, test := range []struct {
		name, mode, profile, docbankMode string
		docbankDegradations              []string
		wantMode, wantProfile            string
		wantDegradations                 []string
		wantPartial                      bool
	}{
		{name: "semantic", mode: "semantic", profile: "transcript-vectors", docbankMode: "semantic", wantMode: "semantic", wantProfile: "transcript-vectors", wantDegradations: []string{}},
		{name: "hybrid", mode: "hybrid", profile: "transcript-vectors", docbankMode: "hybrid", wantMode: "hybrid", wantProfile: "transcript-vectors", wantDegradations: []string{}},
		{name: "unconfigured hybrid", mode: "hybrid", docbankMode: "lexical", wantMode: "lexical", wantProfile: "supplied-transcript", wantDegradations: []string{"semantic_unconfigured"}, wantPartial: true},
		{name: "embeddings unavailable", mode: "semantic", profile: "transcript-vectors", docbankMode: "lexical", docbankDegradations: []string{"semantic_unavailable"}, wantMode: "semantic", wantProfile: "transcript-vectors", wantDegradations: []string{"semantic_unavailable"}, wantPartial: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			f := newMediaSearchFixture(t)
			seed := f.match(t, "audio")
			server := f.server(true)
			server.messageRecordings.SearchProfile = test.profile
			f.report.RequestedMode, f.report.ActualMode, f.report.Degradations = test.wantMode, test.docbankMode, test.docbankDegradations
			lexical := f.report.Results[0].Evidence[0]
			lexical.TimeSpan = &docbankmedia.MediaTimeSpan{StartMS: 1200, EndMS: 2800}
			embedding := docbankmedia.SearchEvidence{Kind: "embedding", BuildID: lexical.BuildID, TimeSpan: lexical.TimeSpan, MediaSources: lexical.MediaSources}
			switch test.docbankMode {
			case "semantic":
				f.report.Results[0].Evidence = []docbankmedia.SearchEvidence{embedding}
			case "hybrid":
				f.report.Results[0].Evidence = []docbankmedia.SearchEvidence{lexical, embedding}
			default:
				f.report.Results[0].Evidence = []docbankmedia.SearchEvidence{lexical}
			}
			status, response, raw := searchMediaFor(t, server, "q=telescope+arrival&mode="+test.mode)
			require.Equal(http.StatusOK, status, raw)
			require.Len(f.requests, 1)
			assert.Equal(test.wantMode, f.requests[0].Mode)
			assert.Equal(test.wantProfile, f.requests[0].Profile)
			assert.Equal(test.docbankMode, response.ActualMode)
			assert.Equal(test.wantDegradations, response.Degradations)
			assert.Equal(test.wantPartial, response.Partial)
			assert.Nil(response.RecordingsError)
			require.Len(response.Results, 1)
			assert.Equal(seed.messageID, response.Results[0].MessageID)
			require.NotNil(response.Results[0].StartMS)
			assert.Equal(int64(1200), *response.Results[0].StartMS)
		})
	}
}

func TestMediaSearchRecordingModesKeepHitsWhenAttachmentsFail(t *testing.T) {
	for _, mode := range []string{"semantic", "hybrid"} {
		t.Run(mode, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			f := newMediaSearchFixture(t)
			seed := f.match(t, "audio")
			server := f.server(true)
			server.messageRecordings.SearchProfile = "transcript-vectors"
			f.report.RequestedMode, f.report.ActualMode = mode, mode
			f.document(t, server)
			if mode == "hybrid" {
				// Semantic without a profile fails locally; hybrid needs a remote failure.
				server.docbankAttachments.SearchProfile = "attachment-vectors"
				f.documentStatus = http.StatusServiceUnavailable
			}
			status, response, raw := searchMediaFor(t, server, "q=telescope&mode="+mode)
			require.Equal(http.StatusOK, status, raw)
			require.Len(response.Results, 1)
			assert.Equal(seed.messageID, response.Results[0].MessageID)
			assert.Equal(mode, response.ActualMode)
			assert.Nil(response.RecordingsError)
			require.NotNil(response.Attachments)
			require.NotNil(response.Attachments.Error)
			assert.Empty(response.Attachments.Results)
		})
	}
}

func TestMediaSearchRecordingModesWithoutSearch(t *testing.T) {
	t.Run("semantic unconfigured", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		f := newMediaSearchFixture(t)
		f.match(t, "audio")
		status, _, raw := searchMediaFor(t, f.server(true), "q=telescope&mode=semantic")
		require.Equal(http.StatusServiceUnavailable, status, raw)
		assert.Contains(raw, "media_search_mode_unavailable")
		assert.Contains(raw, "integrations.docbank.recording_search_profile")
		assert.Empty(f.requests)
		assert.Zero(f.validated)
	})
	t.Run("empty scope", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		f := newMediaSearchFixture(t)
		server := f.server(true)
		server.messageRecordings.SearchProfile = "transcript-vectors"
		status, response, raw := searchMediaFor(t, server, "q=telescope&mode=semantic")
		require.Equal(http.StatusOK, status, raw)
		assert.Equal("unavailable", response.ActualMode)
		assert.True(response.Partial)
		assert.Empty(response.Results)
		assert.Equal(1, f.validated, "the query is validated lexically")
		assert.Empty(f.requests)
	})
}

func TestMediaSearchDocumentFallbackAndCoverage(t *testing.T) {
	t.Parallel()
	f := newMediaSearchFixture(t)
	f.match(t, "audio")
	f.document(t, f.server(false))
	documentReport := *f.documentReport
	for _, scenario := range []string{"unconfigured hybrid", "unconfigured semantic", "remote downgrade", "incomplete empty", "lexical unknown", "semantic consent denied"} {
		t.Run(scenario, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			report := documentReport
			f.documentReport, f.documentRequests = &report, nil
			f.documentStatus, f.documentReason = 0, ""
			server := f.server(false)
			server.docbankAttachments = f.attachmentReader()
			mode := "hybrid"
			switch scenario {
			case "unconfigured semantic":
				mode = "semantic"
			case "remote downgrade":
				server.docbankAttachments.SearchProfile = "existing-profile"
				f.documentReport.RequestedMode = "hybrid"
			case "incomplete empty":
				server.docbankAttachments.SearchProfile = "existing-profile"
				f.documentReport.RequestedMode, f.documentReport.ActualMode = "hybrid", "hybrid"
				f.documentReport.Results = []docbankmedia.SearchHit{}
				f.documentReport.Coverage = docbankmedia.SearchCoverage{State: "incomplete", ScopedDocuments: 1}
			case "lexical unknown":
				mode = "lexical"
				server.docbankAttachments.SearchProfile = "existing-profile"
			}
			if scenario == "semantic consent denied" {
				mode = "semantic"
				server.docbankAttachments.SearchProfile = "existing-profile"
				f.documentStatus, f.documentReason = http.StatusPreconditionRequired, "processing_consent_required"
			}
			status, response, raw := searchMediaFor(t, server, "q=quartz&mode="+mode)
			if scenario == "semantic consent denied" {
				assert.Equal(http.StatusServiceUnavailable, status, raw)
				assert.NotContains(raw, "media_search_mode_unavailable")
				var failure apiwire.ErrorResponse
				require.NoError(json.Unmarshal([]byte(raw), &failure))
				assert.Equal("processing_consent_required", failure.Error)
				assert.Contains(failure.Message, "Attachment search")
				assert.Len(f.documentRequests, 1, "no retry or fallback on remote failure")
				// Reuse the refused-request case for a misspelled configured profile.
				f.documentStatus, f.documentReason = http.StatusUnprocessableEntity, "processing_profile_unavailable"
				status, _, raw = searchMediaFor(t, server, "q=quartz&mode=semantic")
				require.Equal(http.StatusServiceUnavailable, status)
				require.NoError(json.Unmarshal([]byte(raw), &failure))
				assert.Equal("processing_profile_unavailable", failure.Error)
				assert.Contains(failure.Message, "integrations.docbank.attachment_search_profile")
				assert.NotContains(raw, "synthetic private detail")
				return
			}
			if scenario == "unconfigured semantic" {
				require.Equal(http.StatusServiceUnavailable, status, raw)
				assert.Contains(raw, "media_search_mode_unavailable")
				assert.Contains(raw, "integrations.docbank.attachment_search_profile")
				assert.Empty(f.documentRequests)
				return
			}
			require.Equal(http.StatusOK, status, raw)
			require.NotNil(response.Attachments)
			attachment := response.Attachments
			assert.Equal(mode, attachment.RequestedMode)
			switch scenario {
			case "unconfigured hybrid", "remote downgrade":
				require.Nil(attachment.Error)
				assert.Equal("lexical", attachment.ActualMode)
				assert.True(attachment.Partial)
				switch scenario {
				case "unconfigured hybrid":
					assert.Equal([]string{"semantic_unconfigured"}, attachment.Degradations)
				default:
					assert.Empty(attachment.Degradations)
				}
			case "incomplete empty":
				require.Nil(attachment.Error)
				assert.Empty(attachment.Results)
				assert.Equal("incomplete", attachment.Coverage.State)
				assert.True(attachment.Partial)
				assert.False(attachment.Truncated)
			case "lexical unknown":
				assert.False(attachment.Partial)
				assert.Equal("unknown", attachment.Coverage.State)
			}
		})
	}
}

func TestMediaSearchDocumentsFolderScope(t *testing.T) {
	t.Parallel()
	t.Run("unscoped uses single folder-scoped search and filters visibility", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		f := newMediaSearchFixture(t)
		f.match(t, "audio")
		server := f.server(false)
		first, second := f.document(t, server)
		server.docbankAttachments.Folder = "/msgvault"
		// Add a deleted PDF and an audio file in the same mirror destination, plus
		// a foreign Docbank hit not in msgvault's delivery table.
		deletedMsg := f.message(t, "deleted-doc")
		deletedHash := strings.Repeat("c", 64)
		deletedVersion := "00000000-0000-4000-8000-000000000003"
		require.NoError(f.f.Store.UpsertAttachmentRecord(t.Context(), deletedMsg, store.AttachmentWrite{ContentHash: deletedHash, Filename: "deleted.pdf", StoragePath: "cc/" + deletedHash, State: "stored"}))
		require.NoError(docbank.New(f.f.Store).RecordDocbankAttachment(t.Context(), "attachments", docbank.DocbankAttachmentDelivery{ContentHash: deletedHash, MIMEType: "application/pdf"}, ledger.DocbankAttachmentRef{NodeID: 9, VersionID: deletedVersion}, ""))
		require.NoError(f.f.Store.MarkMessagesDeletedBatch(t.Context(), f.f.Source.ID, []string{"deleted-doc"}))

		audioHash := strings.Repeat("d", 64)
		audioVersion := "00000000-0000-4000-8000-000000000004"
		require.NoError(f.f.Store.UpsertAttachmentRecord(t.Context(), first, store.AttachmentWrite{ContentHash: audioHash, Filename: "clip.mp3", StoragePath: "dd/" + audioHash, State: "stored"}))
		require.NoError(docbank.New(f.f.Store).RecordDocbankAttachment(t.Context(), "attachments", docbank.DocbankAttachmentDelivery{ContentHash: audioHash, MIMEType: "audio/mpeg"}, ledger.DocbankAttachmentRef{NodeID: 10, VersionID: audioVersion}, ""))

		template := f.documentReport.Results[0]
		f.documentReport.Results = []docbankmedia.SearchHit{
			{VaultUID: template.VaultUID, NodeID: 99, ContentVersionID: "00000000-0000-4000-8000-000000000099", Rank: 1, Excerpt: "foreign", Evidence: template.Evidence},
			{VaultUID: template.VaultUID, NodeID: 9, ContentVersionID: deletedVersion, Rank: 2, Excerpt: "deleted", Evidence: template.Evidence},
			{VaultUID: template.VaultUID, NodeID: 10, ContentVersionID: audioVersion, Rank: 3, Excerpt: "audio", Evidence: template.Evidence},
			{VaultUID: template.VaultUID, NodeID: 7, ContentVersionID: template.ContentVersionID, Rank: 4, Excerpt: "quartz in the PDF", Evidence: template.Evidence},
		}

		status, response, raw := searchMediaFor(t, server, "q=quartz&limit=20")
		require.Equal(http.StatusOK, status, raw)
		assert.Zero(f.fenceResolves, "folder-scoped search skips source-fences/resolve")
		require.Len(f.documentRequests, 1)
		req := f.documentRequests[0]
		assert.Nil(req.Fence)
		require.NotNil(req.Scope)
		assert.Equal("all_live", req.Scope.Kind)
		require.NotNil(req.Scope.Filters)
		assert.Equal("/msgvault", req.Scope.Filters.UnderPath)
		assert.Equal(docbankmedia.MaxSearchResults, req.Limit)

		require.NotNil(response.Attachments)
		assert.Nil(response.Attachments.Error)
		assert.Equal("lexical", response.Attachments.ActualMode)
		assert.False(response.Attachments.Truncated)
		require.Len(response.Attachments.Results, 2)
		assert.ElementsMatch([]int64{first, second}, []int64{response.Attachments.Results[0].MessageID, response.Attachments.Results[1].MessageID})
	})

	t.Run("empty folder scope makes no Docbank call", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		f := newMediaSearchFixture(t)
		f.match(t, "audio")
		server := f.server(false)
		server.docbankAttachments = &mediasearch.DocbankAttachmentReader{
			Store: docbank.New(f.f.Store), Client: f.client, Destination: "attachments", Folder: "/msgvault", SearchProfile: "existing-profile",
		}
		status, response, raw := searchMediaFor(t, server, "q=quartz&mode=semantic")
		require.Equal(http.StatusOK, status, raw)
		assert.Empty(f.documentRequests)
		assert.Zero(f.fenceResolves)
		require.NotNil(response.Attachments)
		assert.Equal("unavailable", response.Attachments.ActualMode)
		assert.True(response.Attachments.Partial)
	})

	t.Run("crowded folder hits fall back to eligible version fence", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		f := newMediaSearchFixture(t)
		f.match(t, "audio")
		server := f.server(false)
		first, second := f.document(t, server)
		server.docbankAttachments.Folder = "/msgvault"

		deletedMsg := f.message(t, "deleted-crowding")
		deletedHash := strings.Repeat("e", 64)
		deletedVersion := "00000000-0000-4000-8000-000000000005"
		require.NoError(f.f.Store.UpsertAttachmentRecord(t.Context(), deletedMsg, store.AttachmentWrite{ContentHash: deletedHash, Filename: "deleted.pdf", StoragePath: "ee/" + deletedHash, State: "stored"}))
		require.NoError(docbank.New(f.f.Store).RecordDocbankAttachment(t.Context(), "attachments", docbank.DocbankAttachmentDelivery{ContentHash: deletedHash, MIMEType: "application/pdf"}, ledger.DocbankAttachmentRef{NodeID: 11, VersionID: deletedVersion}, ""))
		require.NoError(f.f.Store.MarkMessagesDeletedBatch(t.Context(), f.f.Source.ID, []string{"deleted-crowding"}))

		template := f.documentReport.Results[0]
		visibleHit := template
		crowdingHit := docbankmedia.SearchHit{VaultUID: template.VaultUID, NodeID: 11, ContentVersionID: deletedVersion, Rank: 1, Excerpt: "deleted crowding hit", Evidence: template.Evidence}
		// First call (folder-scoped) returns only crowding deleted hits with Truncated=true.
		// Second call (fenced fallback) returns the visible hit.
		f.documentReport.Results = []docbankmedia.SearchHit{crowdingHit}
		f.documentReport.Truncated = true
		f.duringDocumentSearch = func() {
			if len(f.documentRequests) == 2 {
				f.documentReport.Results = []docbankmedia.SearchHit{visibleHit}
				f.documentReport.Truncated = false
			}
		}

		status, response, raw := searchMediaFor(t, server, "q=quartz&limit=20")
		require.Equal(http.StatusOK, status, raw)
		assert.Equal(1, f.fenceResolves, "crowded folder search falls back to version fence")
		require.Len(f.documentRequests, 2)
		require.NotNil(f.documentRequests[0].Scope)
		assert.Nil(f.documentRequests[0].Fence)
		require.NotNil(f.documentRequests[1].Fence)
		assert.Nil(f.documentRequests[1].Scope)
		assert.Equal([]string{visibleHit.ContentVersionID}, f.documentRequests[1].Fence.ContentVersionIDs)
		require.NotNil(response.Attachments)
		assert.Nil(response.Attachments.Error)
		assert.False(response.Attachments.Truncated)
		require.Len(response.Attachments.Results, 2)
		assert.ElementsMatch([]int64{first, second}, []int64{response.Attachments.Results[0].MessageID, response.Attachments.Results[1].MessageID})
	})

	t.Run("crowded folder fallback failure keeps folder results as partial", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		f := newMediaSearchFixture(t)
		f.match(t, "audio")
		server := f.server(false)
		first, second := f.document(t, server)
		server.docbankAttachments.Folder = "/msgvault"

		f.documentReport.Truncated = true
		f.duringDocumentSearch = func() {
			if len(f.documentRequests) == 2 {
				f.documentStatus = http.StatusServiceUnavailable
			}
		}

		status, response, raw := searchMediaFor(t, server, "q=quartz&limit=5")
		require.Equal(http.StatusOK, status, raw)
		require.Len(f.documentRequests, 2)
		require.NotNil(response.Attachments)
		assert.Nil(response.Attachments.Error)
		assert.True(response.Attachments.Partial)
		assert.True(response.Attachments.Truncated)
		assert.Equal("incomplete", response.Attachments.Coverage.State)
		require.Len(response.Attachments.Results, 2)
		assert.ElementsMatch([]int64{first, second}, []int64{response.Attachments.Results[0].MessageID, response.Attachments.Results[1].MessageID})
	})

	t.Run("crowded folder partial fallback preserves known matches across failed later batch", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		f := newMediaSearchFixture(t)
		f.match(t, "audio")
		server := f.server(false)
		first, second := f.document(t, server)
		server.docbankAttachments.Folder = "/msgvault"
		server.docbankAttachments.MaxSearchVersions = 2

		// Seed two newer PDFs so they fill batch 1, pushing the older known match
		// ("00000000-0000-4000-8000-000000000001") into batch 2.
		batch1MsgA := f.message(t, "batch1-a")
		batch1MsgB := f.message(t, "batch1-b")
		newerTime := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
		olderTime := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
		_, err := f.f.Store.DB().ExecContext(t.Context(), f.f.Store.Rebind(`UPDATE messages SET sent_at=?,received_at=NULL,internal_date=NULL WHERE id IN (?,?)`), olderTime, first, second)
		require.NoError(err)
		for i, mid := range []int64{batch1MsgA, batch1MsgB} {
			hash := fmt.Sprintf("%064x", 200+i)
			ver := fmt.Sprintf("00000000-0000-4000-8000-%012x", 200+i)
			require.NoError(f.f.Store.UpsertAttachmentRecord(t.Context(), mid, store.AttachmentWrite{ContentHash: hash, Filename: fmt.Sprintf("new-%d.pdf", i), StoragePath: hash[:2] + "/" + hash, State: "stored"}))
			require.NoError(docbank.New(f.f.Store).RecordDocbankAttachment(t.Context(), "attachments", docbank.DocbankAttachmentDelivery{ContentHash: hash, MIMEType: "application/pdf"}, ledger.DocbankAttachmentRef{NodeID: int64(200 + i), VersionID: ver}, ""))
			_, err := f.f.Store.DB().ExecContext(t.Context(), f.f.Store.Rebind(`UPDATE messages SET sent_at=?,received_at=NULL,internal_date=NULL WHERE id=?`), newerTime.Add(time.Duration(i)*time.Hour), mid)
			require.NoError(err)
		}

		// Folder search returns the older match (which lives in batch 2) with Truncated=true.
		// Fallback batch 1 succeeds with 0 matches; fallback batch 2 fails with 503.
		knownHit := f.documentReport.Results[0]
		f.documentReport.Results = []docbankmedia.SearchHit{knownHit}
		f.documentReport.Truncated = true
		f.duringDocumentSearch = func() {
			if len(f.documentRequests) == 3 {
				f.documentStatus = http.StatusServiceUnavailable
			}
		}

		status, response, raw := searchMediaFor(t, server, "q=quartz&limit=5")
		require.Equal(http.StatusOK, status, raw)
		require.Len(f.documentRequests, 3, "folder call + batch 1 + failed batch 2")
		assert.NotContains(f.documentRequests[1].Fence.ContentVersionIDs, knownHit.ContentVersionID, "known match is in batch 2, not batch 1")
		assert.Contains(f.documentRequests[2].Fence.ContentVersionIDs, knownHit.ContentVersionID, "failed batch 2 holds the known match")
		require.NotNil(response.Attachments)
		assert.Nil(response.Attachments.Error)
		assert.True(response.Attachments.Partial)
		assert.True(response.Attachments.Truncated)
		assert.Equal("incomplete", response.Attachments.Coverage.State)
		require.Len(response.Attachments.Results, 2, "known visible matches from folder search are preserved")
		assert.Equal("quartz in the PDF", response.Attachments.Results[0].Excerpt)
	})

	t.Run("person scope keeps explicit version fence", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		f := newMediaSearchFixture(t)
		server := f.server(false)
		first, second := f.document(t, server)
		server.docbankAttachments.Folder = "/msgvault"
		// Attach a distinct delivered PDF only to the unselected message so
		// omitting the person filter from the outgoing fence would fail the test.
		otherHash := strings.Repeat("f", 64)
		otherVersion := "00000000-0000-4000-8000-000000000002"
		require.NoError(f.f.Store.UpsertAttachmentRecord(t.Context(), second, store.AttachmentWrite{ContentHash: otherHash, Filename: "other.pdf", StoragePath: "ff/" + otherHash, State: "stored"}))
		require.NoError(docbank.New(f.f.Store).RecordDocbankAttachment(t.Context(), "attachments", docbank.DocbankAttachmentDelivery{ContentHash: otherHash, MIMEType: "application/pdf"}, ledger.DocbankAttachmentRef{NodeID: 12, VersionID: otherVersion}, ""))

		participant := f.f.EnsureParticipant("scoped@example.com", "Scoped", "example.com")
		_, err := f.f.Store.DB().ExecContext(t.Context(), f.f.Store.Rebind(`UPDATE messages SET sender_id=? WHERE id=?`), participant, first)
		require.NoError(err)

		status, response, raw := searchMediaFor(t, server, "q=quartz&participant_id="+strconv.FormatInt(participant, 10))
		require.Equal(http.StatusOK, status, raw)
		assert.Equal(1, f.fenceResolves)
		require.Len(f.documentRequests, 1)
		assert.Nil(f.documentRequests[0].Scope)
		require.NotNil(f.documentRequests[0].Fence)
		assert.Equal([]string{"00000000-0000-4000-8000-000000000001"}, f.documentRequests[0].Fence.ContentVersionIDs)
		assert.NotContains(f.documentRequests[0].Fence.ContentVersionIDs, otherVersion)
		require.NotNil(response.Attachments)
		require.Len(response.Attachments.Results, 1)
		assert.Equal(first, response.Attachments.Results[0].MessageID)
	})
}

func TestMediaSearchGuardBypassesOperationGate(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	f := newMediaSearchFixture(t)
	f.match(t, "audio")
	server := f.server(false)
	f.document(t, server)
	server.docbankAttachments.Folder = "/msgvault"

	// Hold a real SerialOperationGate to prove media search is not blocked by
	// long-running gated operations such as `msgvault activity build`.
	gate := NewSerialOperationGate()
	release, ok := gate.BeginLabeledWorkContext(t.Context(), "msgvault activity")
	require.True(ok)
	t.Cleanup(release)
	server.operationGate = gate

	status, response, raw := searchMediaFor(t, server, "q=quartz")
	require.Equal(http.StatusOK, status, raw)
	require.Len(response.Results, 1)
	require.NotNil(response.Attachments)
	require.Len(response.Attachments.Results, 2)

	// Same-origin loopback check remains enforced.
	keyless := f.server(false)
	keyless.cfg.Server.APIKey = ""
	keyless.operationGate = gate
	crossOrigin := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/media/search?q=quartz", nil)
	crossOrigin.RemoteAddr = "127.0.0.1:4321"
	crossOrigin.Header.Set("Origin", "https://evil.example")
	w := httptest.NewRecorder()
	keyless.Router().ServeHTTP(w, crossOrigin)
	assert.Equal(http.StatusForbidden, w.Code, w.Body.String())
	assert.Contains(w.Body.String(), "cross_origin_loopback")

	// Rate limiter remains enforced.
	server.mediaSearchRateLimiter.Close()
	server.mediaSearchRateLimiter = NewRateLimiter(1, 1)
	t.Cleanup(server.mediaSearchRateLimiter.Close)
	require.True(server.mediaSearchRateLimiter.Allow("owner"))
	limited := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/media/search?q=quartz", nil)
	limited.RemoteAddr = "127.0.0.1:4321"
	limited.Header.Set("X-Api-Key", recordingsTestAPIKey)
	w = httptest.NewRecorder()
	server.Router().ServeHTTP(w, limited)
	assert.Equal(http.StatusTooManyRequests, w.Code, w.Body.String())
}
