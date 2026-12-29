package mediatest

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/api/mediasearch"
	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/mediadelivery"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
}

func (rf *recordingFixture) options(consent bool) api.ServerOptions {
	return api.ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIKey: APIKey}},
		Store:  rf.Archive.Store, Logger: testLogger(), MessageRecordings: rf.Reader(consent),
	}
}

func (rf *recordingFixture) server(consent bool) *api.Server {
	return api.NewServerWithOptions(rf.options(consent))
}

func getRecordings(t *testing.T, srv *api.Server, messageID string) (int, mediasearch.MessageRecordingsResponse, string) {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/messages/"+messageID+"/recordings", nil)
	req.Header.Set("X-Api-Key", APIKey)
	req.RemoteAddr = "127.0.0.1:1"
	response := httptest.NewRecorder()
	srv.Router().ServeHTTP(response, req)
	var body mediasearch.MessageRecordingsResponse
	if response.Code == http.StatusOK {
		require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
	}
	return response.Code, body, response.Body.String()
}

func recordingsFor(t *testing.T, srv *api.Server, messageID int64) []mediasearch.MessageRecording {
	t.Helper()
	status, body, raw := getRecordings(t, srv, strconv.FormatInt(messageID, 10))
	require.Equal(t, http.StatusOK, status, raw)
	require.Equal(t, messageID, body.MessageID)
	return body.Recordings
}

func readyEvidence(origin, completeness string, units ...map[string]any) map[string]any {
	list := make([]any, 0, len(units))
	for _, unit := range units {
		list = append(list, unit)
	}
	return map[string]any{
		"origin": origin, "completeness": completeness, "truncated": false, "has_omissions": false, "units": list,
	}
}

func TestMessageRecordingsStates(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	rf := newRecordingFixture(t)
	srv := rf.server(true)
	noConsent := rf.server(false)

	supplied := rf.retained(t, "supplied")
	rf.docbank.evidence(t, supplied, "vault", "ready", "succeeded", readyEvidence("supplied", "complete",
		map[string]any{"text": "synthetic transcript", "time_span": map[string]any{"start_ms": 0, "end_ms": 1500}, "speaker": "alice"},
		map[string]any{"text": "no timing"}))
	recordings := recordingsFor(t, srv, supplied.MessageID)
	require.Len(recordings, 1)
	assert.Equal(mediasearch.MessageRecording{
		AttachmentID: supplied.attachmentID, Filename: "voice.wav", SizeBytes: 44, State: "ready",
		Transcript: &mediasearch.MessageTranscript{Origin: "supplied", Units: []mediasearch.MessageTranscriptUnit{
			{Text: "synthetic transcript", StartMS: new(int64(0)), EndMS: new(int64(1500)), Speaker: "alice"},
			{Text: "no timing"},
		}},
	}, recordings[0])
	_, _, raw := getRecordings(t, srv, strconv.FormatInt(supplied.MessageID, 10))
	assert.Contains(raw, `{"text":"no timing"}`, "absent timing and speaker are omitted")

	generated := rf.retained(t, "generated")
	rf.docbank.evidence(t, generated, "vault", "ready", "succeeded", readyEvidence("generated", "partial",
		map[string]any{"text": "synthetic transcript"}))
	recordings = recordingsFor(t, srv, generated.MessageID)
	require.Len(recordings, 1)
	require.NotNil(recordings[0].Transcript)
	assert.Equal("generated", recordings[0].Transcript.Origin)
	assert.True(recordings[0].Transcript.Partial)

	empty := rf.retained(t, "empty")
	rf.docbank.evidence(t, empty, "vault", "ready", "succeeded", readyEvidence("supplied", "complete"))
	_, _, raw = getRecordings(t, srv, strconv.FormatInt(empty.MessageID, 10))
	assert.Contains(raw, `"units":[]`)

	cases := []struct {
		name          string
		seed          func() Seed
		evidenceState string
		operation     string
		vault         string
		want          string
		wantNoConsent string
		deliveryPhase string
		deliveryState string
	}{
		{name: "docbank pending", evidenceState: "pending", operation: "running", want: "processing", wantNoConsent: "processing"},
		{name: "missing", evidenceState: "unavailable", operation: "succeeded", want: "missing", wantNoConsent: "missing"},
		{name: "failed", evidenceState: "unavailable", operation: "failed", want: "failed", wantNoConsent: "failed"},
		{name: "cancelled", evidenceState: "unavailable", operation: "cancelled", want: "failed", wantNoConsent: "failed"},
		{name: "queued after older failure", evidenceState: "unavailable", operation: "failed", deliveryPhase: "pending-process",
			want: "processing", wantNoConsent: "unavailable"},
		{name: "refused before admission", evidenceState: "unavailable", operation: "succeeded", deliveryPhase: "blocked",
			want: "unavailable", wantNoConsent: "unavailable"},
		{name: "refused after older failure", evidenceState: "unavailable", operation: "failed", deliveryPhase: "blocked",
			want: "unavailable", wantNoConsent: "unavailable"},
		{name: "blocked admitted failure", evidenceState: "unavailable", operation: "failed", deliveryPhase: "blocked", deliveryState: "running",
			want: "failed", wantNoConsent: "failed"},
		{name: "stale", evidenceState: "stale", operation: "succeeded", want: "unavailable", wantNoConsent: "unavailable"},
		{name: "unknown", evidenceState: "archived", operation: "succeeded", want: "unavailable", wantNoConsent: "unavailable"},
		{name: "vault mismatch", evidenceState: "unavailable", operation: "succeeded", vault: "other-vault",
			want: "unavailable", wantNoConsent: "unavailable"},
		{name: "queued delivery", evidenceState: "unavailable", operation: "succeeded",
			want: "processing", wantNoConsent: "unavailable", seed: func() Seed {
				messageID := rf.message(t, "queued")
				return rf.audio(t, messageID, "queued", "", "delivery-key", &mediadelivery.Result{VaultUID: "vault"})
			}},
	}
	for i, tc := range cases {
		var seed Seed
		if tc.seed != nil {
			seed = tc.seed()
		} else {
			seed = rf.retained(t, fmt.Sprintf("case-%d", i))
		}
		if tc.deliveryPhase != "" {
			_, err := rf.Archive.Store.DB().ExecContext(t.Context(), rf.Archive.Store.Rebind(`UPDATE beeper_media_deliveries SET phase = ?, operation_state = ? WHERE processing_key = ?`),
				tc.deliveryPhase, tc.deliveryState, "delivery-"+fmt.Sprintf("case-%d", i))
			require.NoError(err)
		}
		vault := tc.vault
		if vault == "" {
			vault = "vault"
		}
		rf.docbank.evidence(t, seed, vault, tc.evidenceState, tc.operation, nil)
		recordings = recordingsFor(t, srv, seed.MessageID)
		require.Len(recordings, 1, tc.name)
		assert.Equal(tc.want, recordings[0].State, tc.name)
		assert.Nil(recordings[0].Transcript, tc.name)
		recordings = recordingsFor(t, noConsent, seed.MessageID)
		require.Len(recordings, 1, tc.name)
		assert.Equal(tc.wantNoConsent, recordings[0].State, tc.name+" without consent")
	}

	// Local states never call Docbank.
	before := rf.docbank.requestCount()

	// Unmapped captured audio has no established processing work.
	awaitingMessage := rf.message(t, "awaiting")
	rf.storedAudio(t, awaitingMessage, "awaiting", "")
	assert.Equal("unavailable", recordingsFor(t, srv, awaitingMessage)[0].State)
	assert.Equal("unavailable", recordingsFor(t, noConsent, awaitingMessage)[0].State)
	rf.audio(t, awaitingMessage, "awaiting", "", "", nil)
	assert.Equal("unavailable", recordingsFor(t, srv, awaitingMessage)[0].State, "retention alone does not establish transcription work")

	unsupportedMessage := rf.message(t, "unsupported")
	rf.audio(t, unsupportedMessage, "unsupported", "", "", &mediadelivery.Result{ErrorCode: "unsupported_media"})
	assert.Equal("unsupported", recordingsFor(t, srv, unsupportedMessage)[0].State)

	for _, code := range []string{"", "source_unavailable", "source_changed"} {
		for _, profile := range []string{"", "supplied-transcript", "custom-asr"} {
			name := "source-missing-" + code + "-" + profile
			messageID := rf.message(t, name)
			key, want := "", "unavailable"
			if profile != "" {
				key, want = "delivery-"+name, "processing"
			}
			var result *mediadelivery.Result
			if code != "" {
				result = &mediadelivery.Result{SourceUnavailable: true, ErrorCode: code}
			}
			rf.audio(t, messageID, name, "", key, result)
			if profile != "" {
				_, err := rf.Archive.Store.DB().ExecContext(t.Context(), rf.Archive.Store.Rebind(`UPDATE beeper_media_deliveries SET profile = ? WHERE processing_key = ?`), profile, key)
				require.NoError(err)
			}
			assert.Equal(want, recordingsFor(t, srv, messageID)[0].State, name)
			assert.Equal("unavailable", recordingsFor(t, noConsent, messageID)[0].State, name)
		}
	}

	for _, source := range []string{"invalid raw", "missing part"} {
		name := "invalid-source-" + source
		messageID := rf.message(t, name)
		rf.audio(t, messageID, name, "", "delivery-"+name, nil)
		if source == "invalid raw" {
			require.NoError(rf.Archive.Store.UpsertMessageRawWithFormat(messageID, []byte("invalid"), "beeper_json"))
		} else {
			rf.parts[name] = nil
			rf.writeRaw(t, messageID, name)
		}
		assert.Equal("unavailable", recordingsFor(t, srv, messageID)[0].State, source)
		assert.Equal("unavailable", recordingsFor(t, noConsent, messageID)[0].State, source)
	}

	uncapturedMessage := rf.message(t, "uncaptured")
	require.NoError(rf.Archive.Store.UpsertAttachmentRecord(t.Context(), uncapturedMessage, store.AttachmentWrite{
		Filename: "late.ogg", MIMEType: "audio/ogg", Size: 12, SourceAttachmentID: "beeper:late",
		SourcePartKey: "beeper:late", MediaType: "voice_note", State: attachmentpolicy.StateFailed,
		SkipReason: attachmentpolicy.SkipFetchFailure, Role: store.AttachmentRoleStandalone,
		RoleSource: store.AttachmentRoleSourceImporterSemantics,
	}))
	recordings = recordingsFor(t, srv, uncapturedMessage)
	require.Len(recordings, 1)
	assert.Equal("late.ogg", recordings[0].Filename)
	assert.Equal("media_missing", recordings[0].State)
	assert.Equal(before, rf.docbank.requestCount())
}

func TestMessageRecordingsDocbankBudget(t *testing.T) {
	rf := newRecordingFixture(t)
	messageID := rf.message(t, "blocked")
	blocked := rf.audio(t, messageID, "blocked", "-a", "", &mediadelivery.Result{VaultUID: "vault"})
	rf.audio(t, messageID, "blocked", "-b", "", &mediadelivery.Result{ErrorCode: "unsupported_media"})
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	rf.docbank.set(blocked.ContentVersionID, func(http.ResponseWriter) { <-release })
	for _, tc := range []struct {
		name    string
		budget  time.Duration
		timeout time.Duration
	}{
		{"Docbank budget", time.Second, 0},
		{"request deadline", 0, 2 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := rf.options(true)
			opts.RequestTimeout = tc.timeout
			opts.MessageRecordings.ReadBudget = tc.budget
			recordings := recordingsFor(t, api.NewServerWithOptions(opts), messageID)
			require.Len(t, recordings, 2)
			assert.Equal(t, "unavailable", recordings[0].State)
			assert.Equal(t, "unsupported", recordings[1].State)
		})
	}
	t.Run("concurrent reads", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		opts := rf.options(true)
		opts.MessageRecordings.ReadBudget = 10 * time.Second
		srv := api.NewServerWithOptions(opts)
		messageID := rf.message(t, "pair")
		seeds := []Seed{
			rf.audio(t, messageID, "pair", "-a", "", &mediadelivery.Result{VaultUID: "vault"}),
			rf.audio(t, messageID, "pair", "-b", "", &mediadelivery.Result{VaultUID: "vault"}),
		}
		// Cleanup releases a held read so the fake server can close if reads run in turn.
		both := make(chan struct{})
		release := sync.OnceFunc(func() { close(both) })
		t.Cleanup(release)
		var arrivals atomic.Int32
		for _, seed := range seeds {
			ready := evidenceResponse(t, seed, "vault", "ready", "succeeded", readyEvidence("generated", "complete",
				map[string]any{"text": "synthetic transcript"}))
			rf.docbank.set(seed.ContentVersionID, func(w http.ResponseWriter) {
				if arrivals.Add(1) == int32(len(seeds)) {
					release()
				}
				<-both
				ready(w)
			})
		}

		recordings := recordingsFor(t, srv, messageID)
		require.Len(recordings, 2)
		for _, recording := range recordings {
			assert.Equal("ready", recording.State)
		}
	})
	t.Run("one warning", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		var logs strings.Builder
		var logMu sync.Mutex
		opts := rf.options(true)
		opts.Logger = slog.New(slog.NewTextHandler(lockedWriter{mu: &logMu, w: &logs}, nil))
		srv := api.NewServerWithOptions(opts)
		messageID := rf.message(t, "down")
		for _, part := range []string{"-a", "-b", "-c"} {
			seed := rf.audio(t, messageID, "down", part, "", &mediadelivery.Result{VaultUID: "vault"})
			rf.docbank.set(seed.ContentVersionID, func(w http.ResponseWriter) { w.WriteHeader(http.StatusServiceUnavailable) })
		}

		recordings := recordingsFor(t, srv, messageID)
		require.Len(recordings, 3)
		logMu.Lock()
		defer logMu.Unlock()
		warnings := strings.Count(logs.String(), "read Docbank transcripts")
		assert.Equal(1, warnings, logs.String())
		assert.Contains(logs.String(), "failed=3")
	})
	t.Run("failure isolation", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		// One recording's Docbank failure never hides another.
		isolatedMessage := rf.message(t, "isolated")
		failing := rf.audio(t, isolatedMessage, "isolated", "-a", "", &mediadelivery.Result{VaultUID: "vault"})
		working := rf.audio(t, isolatedMessage, "isolated", "-b", "delivery-isolated-b", &mediadelivery.Result{VaultUID: "vault"})
		rf.deliver(t, "delivery-isolated-b", "succeeded")
		rf.docbank.evidence(t, working, "vault", "ready", "succeeded", readyEvidence("supplied", "complete",
			map[string]any{"text": "synthetic transcript"}))
		rf.docbank.set(failing.ContentVersionID, func(w http.ResponseWriter) { w.WriteHeader(http.StatusServiceUnavailable) })
		recordings := recordingsFor(t, rf.server(true), isolatedMessage)
		require.Len(recordings, 2)
		assert.Equal("unavailable", recordings[0].State)
		assert.Equal("ready", recordings[1].State)
		require.NotNil(recordings[1].Transcript)
		assert.Equal("synthetic transcript", recordings[1].Transcript.Units[0].Text)
	})
}

type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

func TestMessageRecordingsVisibility(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	rf := newRecordingFixture(t)
	srv := rf.server(true)
	const secret = "synthetic transcript hidden mid-read"

	survivor := rf.message(t, "survivor")
	hidden := rf.retained(t, "hidden")
	ready := evidenceResponse(t, hidden, "vault", "ready", "succeeded", readyEvidence("generated", "complete",
		map[string]any{"text": secret}))
	var mergeErr error
	rf.docbank.set(hidden.ContentVersionID, func(w http.ResponseWriter) {
		// The message is hidden as a duplicate while its transcript is being read.
		_, mergeErr = rf.Archive.Store.MergeDuplicates(t.Context(), survivor, []int64{hidden.MessageID}, "batch")
		ready(w)
	})
	status, body, raw := getRecordings(t, srv, strconv.FormatInt(hidden.MessageID, 10))
	require.NoError(mergeErr)
	require.Equal(http.StatusOK, status)
	assert.Empty(body.Recordings)
	assert.Contains(raw, `"recordings":[]`)
	assert.NotContains(raw, secret)
}

func TestMessageRecordingsProviderTranscriptEdit(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	rf := newRecordingFixture(t)
	srv := rf.server(true)
	noConsent := rf.server(false)
	const obsolete = "synthetic transcript before the edit"
	const replacement = "synthetic transcript after the edit"

	seed := func(sourceMessageID string) Seed {
		rf.transcripts[sourceMessageID] = obsolete
		return rf.retained(t, sourceMessageID)
	}
	edit := func(r Seed, sourceMessageID string) {
		rf.transcripts[sourceMessageID] = "synthetic transcript after the edit"
		rf.writeRaw(t, r.MessageID, sourceMessageID)
	}
	supplied := func(r Seed) func(http.ResponseWriter) {
		return evidenceResponse(t, r, "vault", "ready", "succeeded", readyEvidence("supplied", "complete",
			map[string]any{"text": obsolete}))
	}

	before := seed("before")
	rf.docbank.set(before.ContentVersionID, supplied(before))
	recordings := recordingsFor(t, srv, before.MessageID)
	require.Len(recordings, 1)
	assert.Equal("ready", recordings[0].State, "an unedited provider transcript shows")

	// Editing the provider transcript keeps the audio, so only the revision tells.
	edit(before, "before")
	for server, want := range map[*api.Server]string{srv: "unavailable", noConsent: "unavailable"} {
		status, body, raw := getRecordings(t, server, strconv.FormatInt(before.MessageID, 10))
		require.Equal(http.StatusOK, status, raw)
		require.Len(body.Recordings, 1)
		assert.Equal(want, body.Recordings[0].State)
		assert.NotContains(raw, obsolete)
	}

	// Discovery revokes the old revision and retention reuses Docbank's IDs.
	after := rf.audio(t, before.MessageID, "before", "", "delivery-after", &mediadelivery.Result{
		VaultUID: "vault", DocbankSourceID: before.sourceID, ContentVersionID: before.ContentVersionID,
	})
	require.Equal(before.ContentVersionID, after.ContentVersionID)
	for server, want := range map[*api.Server]string{srv: "processing", noConsent: "unavailable"} {
		status, body, raw := getRecordings(t, server, strconv.FormatInt(before.MessageID, 10))
		require.Equal(http.StatusOK, status, raw)
		require.Len(body.Recordings, 1)
		assert.Equal(want, body.Recordings[0].State)
		assert.NotContains(raw, obsolete)
	}

	rf.deliver(t, "delivery-after", "failed")
	_, replacementBody, replacementRaw := getRecordings(t, srv, strconv.FormatInt(before.MessageID, 10))
	require.Len(replacementBody.Recordings, 1)
	assert.Equal("failed", replacementBody.Recordings[0].State, "a failed replacement never falls back to the old text")
	assert.NotContains(replacementRaw, obsolete)

	rf.deliver(t, "delivery-after", "succeeded")
	rf.docbank.evidence(t, after, "vault", "ready", "succeeded", readyEvidence("supplied", "complete",
		map[string]any{"text": replacement}))
	recordings = recordingsFor(t, srv, before.MessageID)
	require.Len(recordings, 1)
	assert.Equal("ready", recordings[0].State)
	require.NotNil(recordings[0].Transcript)
	assert.Equal(replacement, recordings[0].Transcript.Units[0].Text)

	during := seed("during")
	respond := supplied(during)
	rf.docbank.set(during.ContentVersionID, func(w http.ResponseWriter) {
		edit(during, "during")
		respond(w)
	})
	_, _, raw := getRecordings(t, srv, strconv.FormatInt(during.MessageID, 10))
	assert.Contains(raw, `"state":"unavailable"`)
	assert.NotContains(raw, obsolete)

	// An edit during a later recording's read still withholds the earlier one.
	pairMessage := rf.message(t, "pair")
	rf.transcripts["pair"] = obsolete
	first := rf.audio(t, pairMessage, "pair", "-a", "delivery-pair-a", &mediadelivery.Result{VaultUID: "vault"})
	rf.deliver(t, "delivery-pair-a", "succeeded")
	second := rf.audio(t, pairMessage, "pair", "-b", "", &mediadelivery.Result{VaultUID: "vault"})
	rf.docbank.set(first.ContentVersionID, supplied(first))
	respondSecond := evidenceResponse(t, second, "vault", "pending", "running", nil)
	rf.docbank.set(second.ContentVersionID, func(w http.ResponseWriter) {
		edit(first, "pair")
		respondSecond(w)
	})
	_, body, raw := getRecordings(t, srv, strconv.FormatInt(pairMessage, 10))
	require.Len(body.Recordings, 2)
	assert.Equal("unavailable", body.Recordings[0].State)
	assert.Nil(body.Recordings[0].Transcript)
	assert.NotContains(raw, obsolete)

	for _, evidence := range []string{"unavailable", "pending", "supplied mismatch"} {
		for _, timing := range []string{"before", "during"} {
			name := "erased-" + evidence + "-" + timing
			erased := seed(name)
			_, err := rf.Archive.Store.DB().ExecContext(t.Context(), rf.Archive.Store.Rebind(`UPDATE beeper_media_deliveries SET phase = 'pending-process' WHERE processing_key = ?`), "delivery-"+name)
			require.NoError(err)
			state, operation := evidence, "running"
			var transcript map[string]any
			if evidence == "supplied mismatch" {
				state = "ready"
				transcript = readyEvidence("supplied", "complete", map[string]any{"text": obsolete})
				transcript["supplied_input_id"] = "other-input"
			}
			respond := evidenceResponse(t, erased, "vault", state, operation, transcript)
			rf.docbank.set(erased.ContentVersionID, respond)
			assert.Equal("processing", recordingsFor(t, srv, erased.MessageID)[0].State, "unchanged source: "+name)
			erase := func() {
				rf.transcripts[name] = ""
				rf.writeRaw(t, erased.MessageID, name)
			}
			if timing == "before" {
				erase()
			} else {
				rf.docbank.set(erased.ContentVersionID, func(w http.ResponseWriter) {
					erase()
					respond(w)
				})
			}
			for _, server := range []*api.Server{srv, noConsent} {
				recordings = recordingsFor(t, server, erased.MessageID)
				require.Len(recordings, 1)
				assert.Equal("unavailable", recordings[0].State, name)
				assert.Nil(recordings[0].Transcript, name)
			}
		}
	}

	// A generated transcript comes from the audio, which the edit left alone.
	generated := seed("generated-edit")
	rf.docbank.evidence(t, generated, "vault", "ready", "succeeded", readyEvidence("generated", "complete",
		map[string]any{"text": "synthetic generated transcript"}))
	edit(generated, "generated-edit")
	recordings = recordingsFor(t, srv, generated.MessageID)
	require.Len(recordings, 1)
	assert.Equal("ready", recordings[0].State)
}

func TestMessageRecordingsExactProviderInput(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	rf := newRecordingFixture(t)
	srv := rf.server(true)
	first := rf.retained(t, "first")
	rf.sameAudio["second"] = "first"
	secondMessage := rf.message(t, "second")
	second := rf.audio(t, secondMessage, "second", "", "delivery-second", &mediadelivery.Result{
		VaultUID: "vault", DocbankSourceID: first.sourceID, ContentVersionID: first.ContentVersionID,
	})
	rf.docbank.evidence(t, second, "vault", "ready", "succeeded", readyEvidence("supplied", "complete",
		map[string]any{"text": "second transcript"}))
	got := recordingsFor(t, srv, first.MessageID)
	require.Len(got, 1)
	assert.Equal("unavailable", got[0].State)
	assert.Nil(got[0].Transcript)
	// A blocked remote job can finish after credentials recover, before polling.
	for _, phase := range []string{"blocked", "observing"} {
		_, err := rf.Archive.Store.DB().ExecContext(t.Context(), rf.Archive.Store.Rebind(`UPDATE beeper_media_deliveries
			SET phase = ? WHERE processing_key = 'delivery-second'`), phase)
		require.NoError(err)
		got = recordingsFor(t, srv, second.MessageID)
		require.Len(got, 1)
		assert.Equal("ready", got[0].State)
		require.NotNil(got[0].Transcript)
		assert.Equal("second transcript", got[0].Transcript.Units[0].Text)
	}
	evidence := readyEvidence("supplied", "complete", map[string]any{"text": "returned text"})
	evidence["supplied_input_id"] = ""
	rf.docbank.evidence(t, first, "vault", "ready", "succeeded", evidence)
	got = recordingsFor(t, srv, first.MessageID)
	require.Len(got, 1)
	assert.Equal("unavailable", got[0].State)
	assert.Nil(got[0].Transcript)
}

func TestMessageRecordingsLocalOnly(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	rf := newRecordingFixture(t)
	opts := rf.options(false)
	opts.MessageRecordings = &mediasearch.MessageRecordingReader{Store: rf.Archive.Store}
	srv := api.NewServerWithOptions(opts)
	retained := rf.retained(t, "retained-local")
	got := recordingsFor(t, srv, retained.MessageID)
	require.Len(got, 1)
	assert.Equal("unavailable", got[0].State)
	assert.Nil(got[0].Transcript)
	require.NoError(rf.Archive.Store.UpsertAttachmentRecord(t.Context(), retained.MessageID, store.AttachmentWrite{
		Filename: "missing.ogg", MIMEType: "audio/ogg", SourceAttachmentID: "missing",
		SourcePartKey: "missing", State: attachmentpolicy.StateSkipped,
		SkipReason: attachmentpolicy.SkipSizeCap, Role: store.AttachmentRoleStandalone,
		RoleSource: store.AttachmentRoleSourceImporterSemantics,
	}))
	got = recordingsFor(t, srv, retained.MessageID)
	require.Len(got, 2)
	assert.Equal("unavailable", got[1].State)
	assert.Zero(rf.docbank.requestCount())
}

func TestMessageRecordingsOptOut(t *testing.T) {
	assert := assert.New(t)
	f := storetest.New(t)
	srv := api.NewServerWithOptions(api.ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIKey: APIKey}},
		Store:  f.Store,
		Logger: testLogger(),
	})
	messageID := f.CreateMessage("plain")
	status, _, raw := getRecordings(t, srv, strconv.FormatInt(messageID, 10))
	assert.Equal(http.StatusOK, status)
	assert.JSONEq(fmt.Sprintf(`{"message_id":%d,"recordings":[]}`, messageID), raw)
	for _, id := range []string{"0", "abc"} {
		status, _, raw = getRecordings(t, srv, id)
		assert.Equal(http.StatusBadRequest, status, id)
		assert.Contains(raw, "invalid_id", id)
	}
}

func TestMessageRecordingsOpenAPIContract(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	doc := api.OpenAPIDocument()
	path := doc.Paths["/api/v1/messages/{id}/recordings"]
	assert.Equal("listMessageRecordings", path.Get.OperationID)
	require.Len(path.Get.Parameters, 1)
	assert.Equal("id", path.Get.Parameters[0].Name)

	recording := doc.Components.Schemas.Map()["MessageRecording"]
	require.NotNil(recording)
	assert.Equal([]any{"ready", "processing", "missing", "failed", "unsupported", "media_missing", "unavailable"},
		recording.Properties["state"].Enum)
	transcript := doc.Components.Schemas.Map()["MessageTranscript"]
	require.NotNil(transcript)
	assert.Equal([]any{"supplied", "generated"}, transcript.Properties["origin"].Enum)
	unit := doc.Components.Schemas.Map()["MessageTranscriptUnit"]
	require.NotNil(unit)
	assert.Equal([]string{"text"}, unit.Required)
}
