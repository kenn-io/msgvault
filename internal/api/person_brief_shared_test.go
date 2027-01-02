package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/api/directory"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/brieftest"
)

func TestPersonBriefGenerateHTTPExplainsSharedProviderRecovery(t *testing.T) {
	for _, test := range []struct{ name, model string }{
		{name: "changed", model: "new-model"},
		{name: "withdrawn"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var calls atomic.Int32
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				w.WriteHeader(http.StatusInternalServerError)
			}))
			t.Cleanup(provider.Close)
			path := filepath.Join(t.TempDir(), "config.toml")
			writeOffer := func(model string) {
				t.Helper()
				offer := ""
				if model != "" {
					offer = fmt.Sprintf("[people.sweep.shared]\nlabel = 'Local app'\nendpoint = '%s/v1'\nmodel = '%s'\n", provider.URL, model)
				}
				require.NoError(t, os.WriteFile(path, []byte(offer), 0o600))
			}
			writeOffer("model")

			f := brieftest.New(t, "shared-provider")
			st, person := f.Journal.Store, f.Journal.AlicePersonID
			readOffer := config.SharedOfferReader(path)
			offer, err := readOffer()
			require.NoError(t, err)
			sweep := f.Worker.Config
			original := sweep.Providers["default"]
			shared := offer.ProviderConfig()
			shared.RetentionPosture, shared.TrainingPosture = original.RetentionPosture, original.TrainingPosture
			shared.AllowedSources, shared.SourceSince = original.AllowedSources, original.SourceSince
			shared.AllowSensitive, shared.RequestTimeout = true, original.RequestTimeout
			sweep.Providers = map[string]peoplesweep.ProviderConfig{"default": shared}
			sweep.ApplyDefaults()
			profile, err := sweep.Profile()
			require.NoError(t, err)
			_, err = st.EnsurePersonInferenceProfile(t.Context(), profile)
			require.NoError(t, err)
			require.NoError(t, st.RecordPersonInferenceCheck(t.Context(), store.PersonInferenceCheck{
				ProfileFingerprint: profile.Fingerprint, CheckedAt: f.Now, DriverVersion: profile.DriverVersion, OutputMode: profile.OutputMode, ModelVersion: "model",
			}))
			_, _, err = st.GrantPersonInferenceConsent(t.Context(), profile.Fingerprint, "test-owner")
			require.NoError(t, err)

			registry, err := peoplesweep.NewDriverRegistryWithCodexAuthHome(http.DefaultClient,
				peoplesweep.NewCodexCommandStarter(), peoplesweep.NewReleasedCodexIsolationGate(), t.TempDir())
			require.NoError(t, err)
			runner, err := peoplesweep.NewRunner(sweep, st, registry,
				peoplesweep.NewCredentialResolver(nil, os.LookupEnv), peoplesweep.WithSharedOffer(readOffer))
			require.NoError(t, err)
			worker := f.Worker
			worker.Config, worker.Runner = sweep, runner
			server := api.NewServerWithOptions(api.ServerOptions{
				Config: &config.Config{}, Store: st, Logger: slog.New(slog.DiscardHandler),
			})
			t.Cleanup(func() { require.NoError(t, server.Shutdown(context.WithoutCancel(t.Context()))) })
			server.SetPersonBriefGenerator(func(ctx context.Context, personID int64) (directory.PersonBriefRun, error) {
				_, err := worker.Run(ctx, peoplesweep.RunRequest{
					Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental,
					PersonID: personID, Limit: 1, Brief: peoplesweep.BriefModeForce,
				})
				return directory.PersonBriefRun{}, err
			})

			writeOffer(test.model)
			response := httptest.NewRecorder()
			server.Router().ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodPost,
				fmt.Sprintf("/api/v1/people/%d/brief/generate", person), nil))
			require.Equal(t, http.StatusConflict, response.Code, response.Body.String())
			var body struct {
				Error   string `json:"error"`
				Message string `json:"message"`
			}
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
			assert.Equal(t, "person_brief_consent_required", body.Error)
			assert.Equal(t, "Run `msgvault person provider consent` to review the provider disclosure, then rerun it with `--yes` to grant consent; if you changed the provider since the daemon started, also run `msgvault daemon restart`. If another app supplies the provider and has changed it, add a new profile for it in People settings, check it, grant consent, click Select and enable, then restart the daemon. If the app no longer offers it, choose another provider and follow the same steps", body.Message)
			active, err := st.HasActivePersonInferenceConsent(t.Context(), profile.Fingerprint)
			require.NoError(t, err)
			assert.False(t, active, "generation must reach the shared offer check")
			assert.Zero(t, calls.Load(), "nothing is sent to the old provider")
		})
	}
}

func TestPersonBriefGenerateAllowsConcurrentSavesWhileWaitingOnProvider(t *testing.T) {
	restore := api.SetOperationGateWaitLimitForTest(200 * time.Millisecond)
	t.Cleanup(restore)

	f := brieftest.New(t, "brief-concurrent-save")
	st, person := f.Journal.Store, f.Journal.AlicePersonID
	gate := api.NewSerialOperationGate()
	server := api.NewServerWithOptions(api.ServerOptions{
		Config: &config.Config{}, Store: st, Logger: slog.New(slog.DiscardHandler),
		OperationGate: gate,
	})
	t.Cleanup(func() { require.NoError(t, server.Shutdown(context.WithoutCancel(t.Context()))) })

	inProvider := make(chan struct{})
	releaseProvider := make(chan struct{})
	server.SetPersonBriefGenerator(func(ctx context.Context, personID int64) (directory.PersonBriefRun, error) {
		close(inProvider)
		select {
		case <-releaseProvider:
			return directory.PersonBriefRun{RunID: "run-1", AttemptID: "attempt-1", BriefVersion: 1}, nil
		case <-ctx.Done():
			return directory.PersonBriefRun{}, ctx.Err()
		}
	})

	briefDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		rec := httptest.NewRecorder()
		server.Router().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost,
			fmt.Sprintf("/api/v1/people/%d/brief/generate", person), nil))
		briefDone <- rec
	}()

	<-inProvider
	getRec := httptest.NewRecorder()
	server.Router().ServeHTTP(getRec, httptest.NewRequestWithContext(t.Context(), http.MethodGet,
		fmt.Sprintf("/api/v1/people/%d", person), nil))
	require.Equal(t, http.StatusOK, getRec.Code, getRec.Body.String())
	etag := getRec.Header().Get("ETag")
	require.NotEmpty(t, etag)

	// While brief generation waits on the provider, another mutating request
	// must acquire the operation gate and succeed instead of failing with 503.
	saveRec := httptest.NewRecorder()
	saveReq := httptest.NewRequestWithContext(t.Context(), http.MethodPatch,
		fmt.Sprintf("/api/v1/people/%d", person),
		bytes.NewBufferString(`{"display_name":"Alice Updated"}`))
	saveReq.Header.Set("Content-Type", "application/json")
	saveReq.Header.Set("If-Match", etag)
	server.Router().ServeHTTP(saveRec, saveReq)
	require.Equal(t, http.StatusOK, saveRec.Code, saveRec.Body.String())

	close(releaseProvider)
	briefRec := <-briefDone
	require.Equal(t, http.StatusOK, briefRec.Code, briefRec.Body.String())
}

func TestPersonBriefGenerateReturns503WhenOperationGateBusy(t *testing.T) {
	f := brieftest.New(t, "brief-gate-busy")
	st, person := f.Journal.Store, f.Journal.AlicePersonID
	server := api.NewServerWithOptions(api.ServerOptions{
		Config: &config.Config{}, Store: st, Logger: slog.New(slog.DiscardHandler),
		OperationGate: api.NewSerialOperationGate(),
	})
	t.Cleanup(func() { require.NoError(t, server.Shutdown(context.WithoutCancel(t.Context()))) })
	server.SetPersonBriefGenerator(func(context.Context, int64) (directory.PersonBriefRun, error) {
		return directory.PersonBriefRun{}, peoplesweep.ErrOperationGateBusy
	})

	rec := httptest.NewRecorder()
	server.Router().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost,
		fmt.Sprintf("/api/v1/people/%d/brief/generate", person), nil))
	require.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
	var body struct {
		Error string `json:"error"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	assert.Equal(t, "operation_in_progress", body.Error)
}
