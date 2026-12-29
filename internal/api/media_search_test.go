package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api/mediasearch"
	"go.kenn.io/msgvault/internal/api/mediasearch/mediatest"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/docbankmedia"
)

func newMediaGuardServer(f *mediatest.SearchFixture, consent bool) *Server {
	return NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIKey: mediatest.APIKey}},
		Store:  f.Archive.Store, Logger: testLogger(), MessageRecordings: f.Reader(consent),
	})
}

func TestMediaSearchStatus(t *testing.T) {
	for _, state := range []string{"configured", "no reader", "no client"} {
		t.Run(state, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			f := mediatest.NewSearchFixture(t)
			server := newMediaGuardServer(f, false)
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
			request.Header.Set("X-Api-Key", mediatest.APIKey)
			response := httptest.NewRecorder()
			server.Router().ServeHTTP(response, request)
			assert.Zero(f.Validated)
			assert.Empty(f.Requests)
			require.Equal(http.StatusOK, response.Code, response.Body.String())
			var status mediasearch.MediaSearchStatusResponse
			require.NoError(json.Unmarshal(response.Body.Bytes(), &status))
			assert.Equal(state == "configured", status.Configured)
			assert.Zero(f.TranscriptRequests())
			begin, _ := gate.counts()
			assert.Zero(begin)
			if state == "no reader" {
				server.operationGate = nil
				server.mediaSearchRateLimiter.Close()
				server.mediaSearchRateLimiter = NewRateLimiter(1, 1)
				t.Cleanup(server.mediaSearchRateLimiter.Close)
				code, _, raw := mediatest.Search(t, server.Router(), "q=words")
				assert.Equal(http.StatusServiceUnavailable, code, raw)
				assert.Contains(raw, "media_search_unavailable")
				assert.Contains(raw, "Configure Docbank to search transcripts and attachment text")
				assert.Empty(f.Requests)
			}
		})
	}
}

func TestMediaSearchParticipantScope(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	t.Parallel()
	f := mediatest.NewSearchFixture(t)
	selected := f.Match(t, "selected")
	aliased := f.Match(t, "aliased")
	participant := f.Archive.EnsureParticipant("selected@example.com", "Selected Person", "example.com")
	alias := f.Archive.EnsureParticipant("alias@example.com", "Alias", "example.com")
	_, err := f.Archive.Store.LinkParticipants(participant, alias)
	require.NoError(err)
	for messageID, sender := range map[int64]int64{selected.MessageID: participant, aliased.MessageID: alias} {
		_, err = f.Archive.Store.DB().ExecContext(t.Context(), f.Archive.Store.Rebind(`UPDATE messages SET sender_id = ? WHERE id = ?`), sender, messageID)
		require.NoError(err)
	}
	fullReport := f.Report
	f.DuringSearch = func() {
		fence := f.Requests[len(f.Requests)-1].Fence.ContentVersionIDs
		f.Report = fullReport
		f.Report.Results = slices.DeleteFunc(slices.Clone(fullReport.Results), func(hit docbankmedia.SearchHit) bool {
			return !slices.Contains(fence, hit.ContentVersionID)
		})
		f.Report.MediaSelections = slices.DeleteFunc(slices.Clone(fullReport.MediaSelections), func(selection docbankmedia.SearchMediaSelection) bool {
			return !slices.Contains(fence, selection.ContentVersionID)
		})
		f.Report.Coverage.ScopedDocuments, f.Report.Coverage.CompleteDocuments = len(f.Report.Results), len(f.Report.Results)
	}
	search := func(server *Server, parameters string) []int64 {
		t.Helper()
		status, response, raw := mediatest.Search(t, server.Router(), "q=quarterly+numbers&"+parameters)
		require.Equal(http.StatusOK, status, raw)
		var messageIDs []int64
		for _, result := range response.Results {
			messageIDs = append(messageIDs, result.MessageID)
		}
		return messageIDs
	}
	byParticipant := fmt.Sprintf("participant_id=%d", participant)

	assert.ElementsMatch([]int64{selected.MessageID, aliased.MessageID}, search(newMediaGuardServer(f, true), byParticipant), "live links widen the cluster")
	_, err = f.Archive.Store.UnlinkParticipants(participant, alias)
	require.NoError(err)
	assert.Equal([]int64{selected.MessageID}, search(newMediaGuardServer(f, true), byParticipant), "unlinked alias leaves the cluster")
	assert.Equal([]string{selected.ContentVersionID}, f.Requests[len(f.Requests)-1].Fence.ContentVersionIDs)

	analytical := newMediaGuardServer(f, true)
	clusters := fmt.Sprintf(`(%d::BIGINT, %d::BIGINT), (%d::BIGINT, %d::BIGINT)`, participant, participant, alias, participant)
	engine, _ := newExploreDuckDBFixtureWithClusters(t, exploreFixtureDefaultMessages, exploreFixtureDefaultRecipients, clusters, 3, identityCacheFixtureOptions{})
	analytical.SetAnalyticsEngine(engine, AnalyticsModeDuckDB)
	assert.ElementsMatch([]int64{selected.MessageID, aliased.MessageID}, search(analytical, byParticipant), "committed Explore clusters win over live links")

	_, err = f.Archive.Store.DB().ExecContext(t.Context(), f.Archive.Store.Rebind(`UPDATE messages SET sender_id = NULL WHERE id = ?`), selected.MessageID)
	require.NoError(err)
	_, err = f.Archive.Store.DB().ExecContext(t.Context(), f.Archive.Store.Rebind(`INSERT INTO message_recipients (message_id, participant_id, recipient_type) VALUES (?, ?, 'mention')`), selected.MessageID, participant)
	require.NoError(err)
	assert.Equal([]int64{selected.MessageID}, search(newMediaGuardServer(f, true), byParticipant), "a mention matches like Explore's Person filter")
	assert.Empty(search(newMediaGuardServer(f, true), byParticipant+"&direction=from_person"), "a direction disables membership matching")
}

func TestMediaSearchGuardBypassesOperationGate(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	f := mediatest.NewSearchFixture(t)
	f.Match(t, "audio")
	server := newMediaGuardServer(f, false)
	f.Document(t)
	server.docbankAttachments = f.AttachmentReader()
	server.docbankAttachments.Folder = "/msgvault"

	// Hold a real SerialOperationGate to prove media search is not blocked by
	// long-running gated operations such as `msgvault activity build`.
	gate := NewSerialOperationGate()
	release, ok := gate.BeginLabeledWorkContext(t.Context(), "msgvault activity")
	require.True(ok)
	t.Cleanup(release)
	server.operationGate = gate

	status, response, raw := mediatest.Search(t, server.Router(), "q=quartz")
	require.Equal(http.StatusOK, status, raw)
	require.Len(response.Results, 1)
	require.NotNil(response.Attachments)
	require.Len(response.Attachments.Results, 2)

	// Same-origin loopback check remains enforced.
	keyless := newMediaGuardServer(f, false)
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
	limited.Header.Set("X-Api-Key", mediatest.APIKey)
	w = httptest.NewRecorder()
	server.Router().ServeHTTP(w, limited)
	assert.Equal(http.StatusTooManyRequests, w.Code, w.Body.String())
}
