package cmd

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/api/directory"
	configpkg "go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/sweep"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestPeopleSweepSchedulerRegistersOnlyWhenEnabled(t *testing.T) {
	for _, test := range []struct {
		name    string
		enabled bool
		want    bool
	}{
		{name: "enabled", enabled: true, want: true},
		{name: "disabled"},
	} {
		t.Run(test.name, func(t *testing.T) {
			checks, must := assert.New(t), require.New(t)
			sched := scheduler.New(nil)
			cfg := peoplesweep.Config{Enabled: test.enabled, Schedule: "15 2 * * *"}
			must.NoError(addPeopleSweepJob(sched, cfg, func(context.Context) error { return nil }))
			checks.Equal(test.want, sched.IsJobScheduled(peopleSweepJobName))
			if test.want {
				must.Len(sched.JobStatus(), 1)
				checks.Equal("15 2 * * *", sched.JobStatus()[0].Schedule)
			}
		})
	}
}

// TestProductionPersonSweepCodexUsesReleasedIsolationGate catches scheduled
// and manual worker construction passing nil launch dependencies for Codex.
func TestProductionPersonSweepCodexUsesReleasedIsolationGate(t *testing.T) {
	checks := assert.New(t)
	must := require.New(t)
	var marker string
	var executable string
	if runtime.GOOS == "windows" {
		var err error
		executable, err = os.Executable()
		must.NoError(err)
	} else {
		marker = filepath.Join(t.TempDir(), "app-server-started")
		executable = filepath.Join(t.TempDir(), "codex-production-fixture")
		must.NoError(os.WriteFile(executable, []byte(
			"#!/bin/sh\nif test \"$1\" = '--version'; then printf 'codex-cli 0.149.0\\n'; exit 0; fi\n"+
				"printf started > '"+marker+"'\n",
		), 0o700))
	}
	config := commandCodexConfig()
	mutateConfiguredPersonProvider(&config, func(provider *peoplesweep.ProviderConfig) {
		provider.Executable = executable
	})
	fullConfig := configpkg.NewDefaultConfig()
	fullConfig.Data.DataDir = t.TempDir()
	fullConfig.People.Sweep = config
	st := testutil.NewTestStore(t)

	worker, err := newProductionPersonSweepWorker(fullConfig, st, os.LookupEnv)
	must.ErrorIs(err, peoplesweep.ErrCodexIsolationUnreleased)
	checks.Nil(worker)
	checks.NoDirExists(fullConfig.TokensDir())
	if marker != "" {
		checks.NoFileExists(marker)
	}

	err = newPeopleSweepScheduledRun(fullConfig, st, nil)(t.Context())
	must.ErrorIs(err, peoplesweep.ErrCodexIsolationUnreleased)
	if marker != "" {
		checks.NoFileExists(marker)
	}
}

func TestProductionPersonSweepConstructsEveryHTTPProtocolAndCredentialSource(t *testing.T) {
	tests := []struct {
		name       string
		provider   peoplesweep.ProviderConfig
		credential peoplesweep.Credential
	}{
		{
			name: "OpenAI Chat environment",
			provider: productionPersonSweepProvider(
				peoplesweep.ProtocolOpenAIChat, peoplesweep.AuthBearer,
				peoplesweep.CredentialEnv, peoplesweep.OutputModeNativeJSONSchema,
			),
		},
		{
			name: "OpenAI Responses stored",
			provider: productionPersonSweepProvider(
				peoplesweep.ProtocolOpenAIResponses, peoplesweep.AuthBearer,
				peoplesweep.CredentialStored, peoplesweep.OutputModeNativeJSONSchema,
			),
			credential: peoplesweep.NewCredential(peoplesweep.AuthBearer, "stored-test-value"),
		},
		{
			name: "Anthropic Messages environment",
			provider: productionPersonSweepProvider(
				peoplesweep.ProtocolAnthropicMessages, peoplesweep.AuthXAPIKey,
				peoplesweep.CredentialEnv, peoplesweep.OutputModePromptJSON,
			),
		},
		{
			name: "Google Generate Content environment",
			provider: productionPersonSweepProvider(
				peoplesweep.ProtocolGoogleGenerateContent, peoplesweep.AuthGoogleAPIKey,
				peoplesweep.CredentialEnv, peoplesweep.OutputModePromptJSON,
			),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			must := require.New(t)
			checks := assert.New(t)
			st := testutil.NewTestStore(t)
			fullConfig := configpkg.NewDefaultConfig()
			fullConfig.Data.DataDir = t.TempDir()
			fullConfig.People.Sweep = productionPersonSweepConfig(test.provider)
			if test.provider.Credential == peoplesweep.CredentialEnv {
				t.Setenv(test.provider.CredentialEnv, "environment-test-value")
			}
			if test.provider.Credential == peoplesweep.CredentialStored {
				savePeopleCredentialForTest(t, peoplesweep.NewStoredCredentials(fullConfig.TokensDir()),
					"production", test.provider.Endpoint, test.credential.Value())
			}

			runner, err := newProductionStructuredRunner(fullConfig, st, os.LookupEnv)
			must.NoError(err)
			profile, err := fullConfig.People.Sweep.Profile()
			must.NoError(err)
			_, err = st.EnsurePersonInferenceProfile(t.Context(), profile)
			must.NoError(err)
			must.NoError(st.RecordPersonInferenceCheck(t.Context(), store.PersonInferenceCheck{
				ProfileFingerprint: profile.Fingerprint,
				CheckedAt:          time.Date(2026, 8, 26, 10, 0, 0, 0, time.UTC),
				DriverVersion:      profile.DriverVersion,
				OutputMode:         profile.OutputMode,
				ModelVersion:       "production-test-model",
			}))
			_, _, err = st.GrantPersonInferenceConsent(t.Context(), profile.Fingerprint, "production-test")
			must.NoError(err)
			prepared, err := runner.PrepareStructured(t.Context(), peoplesweep.StructuredRequest{
				ProgramID: "production-construction", ProgramVersion: "1",
				InputText: "Synthetic input only.", SchemaName: "production_construction",
				JSONSchema:      json.RawMessage(`{"type":"object","properties":{"ok":{"type":"boolean"}},"required":["ok"],"additionalProperties":false}`),
				MaxOutputTokens: 16,
				Sources: []peoplesweep.SourceDescriptor{{
					Class: peoplesweep.SourceConversationText, ObservedOn: "2026-08-26",
				}},
			})
			must.NoError(err)
			session, err := runner.BeginStructuredExecution(t.Context(), prepared)
			must.NoError(err)
			checks.NotNil(session)
			if test.provider.Credential != peoplesweep.CredentialStored {
				checks.NoDirExists(fullConfig.TokensDir())
			}
		})
	}
}

func productionPersonSweepConfig(provider peoplesweep.ProviderConfig) peoplesweep.Config {
	config := peoplesweep.Config{
		Enabled:   true,
		Provider:  peoplesweep.ProviderSelection{Name: "production"},
		Providers: map[string]peoplesweep.ProviderConfig{"production": provider},
	}
	config.ApplyDefaults()
	return config
}

func productionPersonSweepProvider(
	protocol peoplesweep.Protocol,
	auth peoplesweep.AuthScheme,
	credential peoplesweep.CredentialSource,
	mode peoplesweep.OutputMode,
) peoplesweep.ProviderConfig {
	credentialEnv := ""
	if credential == peoplesweep.CredentialEnv {
		credentialEnv = "PRODUCTION_SWEEP_TEST_KEY"
	}
	tokenLimitParameter := ""
	if protocol == peoplesweep.ProtocolOpenAIChat {
		tokenLimitParameter = "max_completion_tokens"
	}
	return peoplesweep.ProviderConfig{
		Protocol: protocol, Endpoint: "https://provider.example.test/v1", Model: "test-model",
		Auth: auth, Credential: credential, CredentialEnv: credentialEnv, OutputMode: mode,
		TokenLimitParameter: tokenLimitParameter,
		RetentionPosture:    "zero_retention", TrainingPosture: "no_training",
		AllowedSources: []peoplesweep.SourceClass{peoplesweep.SourceConversationText},
		SourceSince:    "2026-01-01", RequestTimeout: time.Second,
	}
}

func TestPeopleSweepSchedulerRejectsInvalidCron(t *testing.T) {
	sched := scheduler.New(nil)
	err := addPeopleSweepJob(sched, peoplesweep.Config{
		Enabled: true, Schedule: "not a cron",
	}, func(context.Context) error { return nil })
	require.ErrorContains(t, err, "invalid cron expression")
	assert.False(t, sched.IsJobScheduled(peopleSweepJobName))
}

func TestProductionPersonSweepBriefPins(t *testing.T) {
	st, _, sweep := newPersonSweepCommandStore(t, true)
	cfg := configpkg.NewDefaultConfig()
	cfg.HomeDir = t.TempDir()
	cfg.Data.DataDir = cfg.HomeDir
	cfg.People.Sweep = sweep
	cfg.People.Sweep.Brief.VerifiedEmail = true
	cfg.SenderAuth.Sources = []configpkg.SenderAuthSource{
		{SourceID: 7, TrustedAuthservIDs: []string{"mx.example.test"}},
	}

	worker, err := newProductionPersonSweepWorker(cfg, st, os.LookupEnv)
	require.NoError(t, err)
	cfg.SenderAuth.Sources[0].TrustedAuthservIDs[0] = "replacement.example.test"
	assert.Equal(t, []string{"mx.example.test"}, worker.SenderAuthPins[7])
}

func TestPeopleSweepSchedulerRecoversJournalGap(t *testing.T) {
	must := require.New(t)
	st, personID, config := newPersonSweepCommandStore(t, true)
	catalog, err := st.BuildPersonFactCatalogContext(t.Context(), false)
	must.NoError(err)
	profile, err := config.Profile()
	must.NoError(err)
	_, err = st.EnsurePersonInferenceProfile(t.Context(), profile)
	must.NoError(err)
	_, err = sweep.New(st).EnsurePersonSweepCursors(t.Context(), []peoplesweep.CursorKey{{
		PersonID: personID, SourceLane: profile.AllowedSources[0],
		ProgramFingerprint: peoplesweep.ProgramFingerprint(), CatalogFingerprint: catalog.Fingerprint,
	}})
	must.NoError(err)
	tx, err := st.DB().BeginTx(t.Context(), nil)
	must.NoError(err)
	t.Cleanup(func() { _ = tx.Rollback() })
	var journalSequence int64
	err = tx.QueryRowContext(t.Context(), `
		UPDATE person_sweep_change_clock
		SET sequence = sequence + 1
		WHERE singleton = TRUE AND enabled = TRUE
		RETURNING sequence`).Scan(&journalSequence)
	must.NoError(err)
	_, err = tx.ExecContext(t.Context(), st.Rebind(`
		INSERT INTO person_sweep_changes
			(sequence, person_id, source_lane, change_kind, evidence_effect, recorded_at)
		VALUES (?, ?, ?, 'upsert', '', CURRENT_TIMESTAMP)`),
		journalSequence, personID, profile.AllowedSources[0])
	must.NoError(err)
	must.NoError(tx.Commit())
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`
		DELETE FROM person_sweep_work WHERE person_id = ?`), personID)
	must.NoError(err)
	var journalHighWater int64
	must.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT MAX(sequence) FROM person_sweep_changes WHERE person_id = ?`), personID).
		Scan(&journalHighWater))

	fullConfig := configpkg.NewDefaultConfig()
	fullConfig.Data.DataDir = t.TempDir()
	fullConfig.People.Sweep = config
	run := newPeopleSweepScheduledRun(fullConfig, st, nil)
	must.NoError(run(t.Context()))
	var cursorHighWater int64
	must.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT optimistic_sequence FROM person_sweep_cursors
		WHERE person_id = ? AND source_lane = ? AND program_fingerprint = ?
		  AND catalog_fingerprint = ?`), personID, profile.AllowedSources[0],
		peoplesweep.ProgramFingerprint(), catalog.Fingerprint).Scan(&cursorHighWater))
	assert.Equal(t, journalHighWater, cursorHighWater)
}

// TestPersonBriefManualRunResultReportsThePersonsAttempt pins the mapping the
// daemon's brief route returns: the run ID from the run and the attempt ID,
// stored version, and failure class from that person's own result.
func TestPersonBriefManualRunResultReportsThePersonsAttempt(t *testing.T) {
	for _, test := range []struct {
		name   string
		result peoplesweep.RunResult
		want   directory.PersonBriefRun
	}{
		{
			name: "stored version",
			result: peoplesweep.RunResult{RunID: "run-1", People: []peoplesweep.PersonRunResult{
				{PersonID: 7, AttemptID: "attempt-1", BriefVersion: 3},
			}},
			want: directory.PersonBriefRun{RunID: "run-1", AttemptID: "attempt-1", BriefVersion: 3},
		},
		{
			name: "deferred brief",
			result: peoplesweep.RunResult{RunID: "run-2", People: []peoplesweep.PersonRunResult{
				{PersonID: 7, AttemptID: "attempt-2", BriefFailureClass: peoplesweep.FailureBudget},
			}},
			want: directory.PersonBriefRun{RunID: "run-2", AttemptID: "attempt-2",
				BriefFailureClass: string(peoplesweep.FailureBudget)},
		},
		{
			name: "another person's attempt is never reported",
			result: peoplesweep.RunResult{RunID: "run-3", People: []peoplesweep.PersonRunResult{
				{PersonID: 9, AttemptID: "attempt-9", BriefVersion: 1},
			}},
			want: directory.PersonBriefRun{RunID: "run-3"},
		},
		{
			name:   "no attempt claimed",
			result: peoplesweep.RunResult{RunID: "run-4"},
			want:   directory.PersonBriefRun{RunID: "run-4"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.want, personBriefRunResult(7, test.result))
		})
	}
}

func TestProductionSharedRunnerReadsCurrentOffer(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := io.WriteString(w, `{"model":"model","choices":[{"message":{"content":"{\"claims\":[]}"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
		assert.NoError(t, err)
	}))
	t.Cleanup(server.Close)
	path := filepath.Join(t.TempDir(), "config.toml")
	content := "[people.sweep.shared]\nlabel='App'\nendpoint='" + server.URL + "/v1'\nmodel='model'\n"
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	full, err := configpkg.Load(path, t.TempDir())
	require.NoError(t, err)
	offer := full.People.Sweep.Shared
	config := personProviderTestConfig()
	mutateConfiguredPersonProvider(&config, func(p *peoplesweep.ProviderConfig) {
		supplied := offer.ProviderConfig()
		p.PresetID, p.SupplierLabel, p.Endpoint, p.Model = supplied.PresetID, supplied.SupplierLabel, supplied.Endpoint, supplied.Model
		p.Auth, p.Credential, p.CredentialEnv = supplied.Auth, supplied.Credential, ""
	})
	full.People.Sweep = config
	st := testutil.NewTestStore(t)
	runner, err := newProductionStructuredRunner(full, st, os.LookupEnv)
	require.NoError(t, err)
	_, err = runner.Check(t.Context())
	require.NoError(t, err)
	deps := defaultPersonProviderCommandDeps()
	checker, err := deps.newChecker(config, st, personProviderSetupDeps{sharedOffer: configpkg.SharedOfferReader(path)})
	require.NoError(t, err)
	_, err = checker.Check(t.Context())
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, nil, 0o600))
	_, err = checker.Check(t.Context())
	require.ErrorIs(t, err, peoplesweep.ErrSharedOfferUnavailable)
	_, err = runner.Check(t.Context())
	require.ErrorIs(t, err, peoplesweep.ErrSharedOfferUnavailable)
	restarted, err := newProductionStructuredRunner(full, st, os.LookupEnv)
	require.NoError(t, err)
	_, err = restarted.Check(t.Context())
	require.ErrorIs(t, err, peoplesweep.ErrSharedOfferUnavailable)
}

func TestPeopleSweepScheduledRunAllowsSavesAndRejectsChangedSource(t *testing.T) {
	must := require.New(t)
	inProvider := make(chan struct{})
	releaseProvider := make(chan struct{})
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(inProvider)
		<-releaseProvider
		w.Header().Set("Content-Type", "application/json")
		_, err := io.WriteString(w, `{"id":"resp-1","model":"test-model","choices":[{"message":{"content":"{\"claims\":[]}"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":4}}`)
		assert.NoError(t, err)
	}))
	t.Cleanup(provider.Close)

	st, _, sweepCfg := newPersonSweepCommandStore(t, true)
	mutateConfiguredPersonProvider(&sweepCfg, func(p *peoplesweep.ProviderConfig) {
		p.Endpoint = provider.URL + "/v1"
		p.Model = "test-model"
		p.AllowSensitive = true
		p.RequestTimeout = 10 * time.Second
	})
	sweepCfg.ApplyDefaults()
	profile, err := sweepCfg.Profile()
	must.NoError(err)
	_, err = st.EnsurePersonInferenceProfile(t.Context(), profile)
	must.NoError(err)
	must.NoError(st.RecordPersonInferenceCheck(t.Context(), store.PersonInferenceCheck{
		ProfileFingerprint: profile.Fingerprint,
		CheckedAt:          time.Date(2026, 8, 26, 10, 0, 0, 0, time.UTC),
		DriverVersion:      profile.DriverVersion,
		OutputMode:         profile.OutputMode,
		ModelVersion:       "test-model",
	}))
	_, _, err = st.GrantPersonInferenceConsent(t.Context(), profile.Fingerprint, "test-owner")
	must.NoError(err)
	t.Setenv(sweepCfg.Providers[sweepCfg.Provider.Name].CredentialEnv, "test-key")

	// Insert an eligible chat message authored by the tracked person so the
	// scheduled sweep sends a real extraction call to the fake provider.
	participantID, err := st.EnsureParticipant("sweep@example.test", "Sweep Person", "example.test")
	must.NoError(err)
	source, err := st.GetOrCreateSource("slack", "sweep-gate-fixture")
	must.NoError(err)
	convID, err := st.EnsureConversationWithType(source.ID, "sweep-gate-chat", "direct_chat", "Direct chat")
	must.NoError(err)
	msgID, err := st.UpsertMessage(&store.Message{
		SourceID: source.ID, SourceMessageID: "sweep-gate-msg-1",
		ConversationID: convID, MessageType: "chat",
		SenderID: sql.NullInt64{Int64: participantID, Valid: true},
		SentAt:   sql.NullTime{Time: time.Date(2027, 1, 2, 9, 0, 0, 0, time.UTC), Valid: true},
	})
	must.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(
		`INSERT INTO message_bodies (message_id, body_text) VALUES (?, ?)`),
		msgID, "I work at Example Corp in Chicago.")
	must.NoError(err)

	fullConfig := configpkg.NewDefaultConfig()
	fullConfig.Data.DataDir = t.TempDir()
	fullConfig.People.Sweep = sweepCfg
	gate := api.NewSerialOperationGate()

	runErr := make(chan error, 1)
	go func() {
		runErr <- newPeopleSweepScheduledRun(fullConfig, st, gate)(t.Context())
	}()

	select {
	case <-inProvider:
	case err := <-runErr:
		must.Failf("scheduled sweep exited before calling provider", "err=%v", err)
	}
	// While the scheduled sweep waits on the provider, another mutating request
	// must acquire the operation gate immediately and edit the source message.
	waitCtx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	done, ok := gate.BeginRequestWorkContext(waitCtx, "concurrent save")
	must.True(ok, "other saves must acquire the operation gate while scheduled people sweep waits on provider")
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(
		`UPDATE message_bodies SET body_text = ? WHERE message_id = ?`),
		"I actually moved to Denver.", msgID)
	must.NoError(err)
	done()

	close(releaseProvider)
	err = <-runErr
	must.ErrorIs(err, peoplesweep.ErrPersonSweepSourceChanged,
		"sweep must not save stale extraction after the sent message changed during the provider call")
}
