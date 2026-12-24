package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/personfacts"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

type recordingPersonSweepRunner struct {
	requests []peoplesweep.RunRequest
}

func (r *recordingPersonSweepRunner) Run(
	_ context.Context, request peoplesweep.RunRequest,
) (peoplesweep.RunResult, error) {
	r.requests = append(r.requests, request)
	return peoplesweep.RunResult{RunID: "manual-run", PeopleAttempted: request.Limit}, nil
}

func newPersonSweepCommandStore(
	t *testing.T, tracked bool,
) (*store.Store, int64, peoplesweep.Config) {
	t.Helper()
	st := testutil.NewTestStore(t)
	participantID, err := st.EnsureParticipant("sweep@example.test", "Sweep Person", "example.test")
	require.NoError(t, err)
	person, _, err := st.CreatePersonFromParticipant(participantID)
	require.NoError(t, err)
	if tracked {
		_, err = st.SetPersonTrackingContext(t.Context(), person.ID, true)
		require.NoError(t, err)
	}
	config := personProviderTestConfig()
	mutateConfiguredPersonProvider(&config, func(provider *peoplesweep.ProviderConfig) {
		provider.AllowedSources = []peoplesweep.SourceClass{peoplesweep.SourceConversationText}
		provider.SourceSince = "2027-01-01"
		provider.SourceUntil = ""
	})
	return st, person.ID, config
}

func executePersonSweepCommand(
	t *testing.T, deps personSweepCommandDeps, args ...string,
) (string, error) {
	t.Helper()
	root := &cobra.Command{Use: "msgvault", SilenceUsage: true, SilenceErrors: true}
	person := &cobra.Command{Use: "person"}
	person.AddCommand(newPersonSweepCommand(deps))
	root.AddCommand(person)
	root.SetArgs(append([]string{"person", "sweep"}, args...))
	var output bytes.Buffer
	root.SetOut(&output)
	root.SetErr(&output)
	err := root.ExecuteContext(t.Context())
	return output.String(), err
}

func TestPersonSweepRunRejectsUntrackedPerson(t *testing.T) {
	st, personID, config := newPersonSweepCommandStore(t, false)
	constructed := 0
	deps := localPersonSweepCommandDeps(config, st)
	deps.newRunner = func(peoplesweep.Config, personSweepCommandStore) (personSweepRunner, error) {
		constructed++
		return &recordingPersonSweepRunner{}, nil
	}
	_, err := executePersonSweepCommand(t, deps, "run", "--person", strconv.FormatInt(personID, 10))
	require.ErrorContains(t, err, "not tracked")
	assert.Zero(t, constructed, "provider construction must happen after durable tracking validation")
}

func TestPersonSweepRunRejectsExplicitZeroPersonBeforeGlobalWork(t *testing.T) {
	t.Run("daemon", func(t *testing.T) {
		checks, must := assert.New(t), require.New(t)
		st, _, config := newPersonSweepCommandStore(t, true)
		runner := &recordingPersonSweepRunner{}
		opened, constructed := 0, 0
		deps := localPersonSweepCommandDeps(config, st)
		deps.openStore = func() (personSweepCommandStore, func(), error) {
			opened++
			return st, func() {}, nil
		}
		deps.newRunner = func(peoplesweep.Config, personSweepCommandStore) (personSweepRunner, error) {
			constructed++
			return runner, nil
		}

		_, err := executePersonSweepCommand(t, deps, "run", "--person", "0")
		must.ErrorContains(err, "positive")
		checks.Zero(opened, "invalid target must fail before opening the writer store")
		checks.Zero(constructed, "invalid target must fail before provider construction")
		checks.Empty(runner.requests, "invalid target must never become a global worker request")
	})

	t.Run("frontend", func(t *testing.T) {
		checks, must := assert.New(t), require.New(t)
		config := personProviderTestConfig()
		credentialLookups, proxies := 0, 0
		deps := personSweepCommandDeps{
			config: configCopy(config), isDaemonSubprocess: func() bool { return false },
			lookupEnv: func(string) (string, bool) {
				credentialLookups++
				return "credential-value", true
			},
			proxy: func(*cobra.Command, []string, map[string]string) error {
				proxies++
				return nil
			},
		}

		_, err := executePersonSweepCommand(t, deps, "run", "--person", "0")
		must.ErrorContains(err, "positive")
		checks.Zero(credentialLookups, "invalid target must not read provider credentials")
		checks.Zero(proxies, "invalid target must not reach the daemon writer")
	})
}

func TestPersonSweepRunSelectsBackstopMode(t *testing.T) {
	checks, must := assert.New(t), require.New(t)
	st, _, config := newPersonSweepCommandStore(t, true)
	runner := &recordingPersonSweepRunner{}
	deps := localPersonSweepCommandDeps(config, st)
	deps.newRunner = func(peoplesweep.Config, personSweepCommandStore) (personSweepRunner, error) {
		return runner, nil
	}
	output, err := executePersonSweepCommand(t, deps, "run", "--backstop", "--limit", "7", "--json")
	must.NoError(err)
	must.Len(runner.requests, 1)
	checks.Equal(peoplesweep.RunManual, runner.requests[0].Kind)
	checks.Equal(peoplesweep.RunBackstop, runner.requests[0].Mode)
	checks.Equal(7, runner.requests[0].Limit)
	checks.JSONEq(`{"run_id":"manual-run","people_attempted":7,"people_succeeded":0,"projected_writes":0,"usage":{"requests":0,"input_tokens":0,"output_tokens":0,"estimated_cost_microusd":0}}`, output)
}

func TestPersonSweepRunDefaultsLimitToConfiguredBound(t *testing.T) {
	st, _, config := newPersonSweepCommandStore(t, true)
	config.WorkBatchSize = 5
	runner := &recordingPersonSweepRunner{}
	deps := localPersonSweepCommandDeps(config, st)
	deps.newRunner = func(peoplesweep.Config, personSweepCommandStore) (personSweepRunner, error) {
		return runner, nil
	}
	_, err := executePersonSweepCommand(t, deps, "run")
	require.NoError(t, err)
	require.Len(t, runner.requests, 1)
	assert.Equal(t, 5, runner.requests[0].Limit)
}

func TestPersonSweepStatusReportsRedactedOperationalState(t *testing.T) {
	checks, must := assert.New(t), require.New(t)
	st, personID, config := newPersonSweepCommandStore(t, true)
	now := time.Date(2026, 8, 23, 12, 0, 0, 0, time.UTC)
	_, err := st.StartPersonSweepRun(t.Context(), peoplesweep.StartRun{
		ID: "status-run", Kind: peoplesweep.RunScheduled, Mode: peoplesweep.RunIncremental,
		ProgramFingerprint: "program-safe", CatalogFingerprint: "catalog-safe",
		ProviderFingerprint: "provider-safe", StartedAt: now,
	})
	must.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`
		INSERT INTO person_sweep_attempts
			(id, run_id, person_id, lease_fence, mode, status, failure_class,
			 cursor_envelope_json, envelope_hash, program_fingerprint,
			 catalog_fingerprint, provider_fingerprint, started_at, completed_at)
		VALUES (?, ?, ?, 1, 'incremental', 'failed', 'invalid_output',
			 '[]', 'envelope-safe', 'program-safe', 'catalog-safe', 'provider-safe', ?, ?)`),
		"status-attempt", "status-run", personID, now, now.Add(time.Second))
	must.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `DELETE FROM person_sweep_work`)
	must.NoError(err)
	output, err := executePersonSweepCommand(
		t, localPersonSweepCommandDeps(config, st), "status", "--json",
	)
	must.NoError(err)
	var status personSweepStatusOutput
	must.NoError(json.Unmarshal([]byte(output), &status))
	checks.True(status.Enabled)
	checks.Equal("15 2 * * *", status.Schedule)
	checks.Zero(status.DirtyCount)
	checks.Equal(string(peoplesweep.FailureInvalidOutput), status.LastFailure)
	checks.NotEmpty(status.ProgramFingerprint)
	checks.NotEmpty(status.CatalogFingerprint)
	checks.NotEmpty(status.ProviderFingerprint)
	checks.NotContains(output, "credential-value")
	checks.NotContains(output, "evidence")
}

func TestPersonSweepStatusTableIncludesOldestDirtyTime(t *testing.T) {
	st, _, config := newPersonSweepCommandStore(t, true)
	output, err := executePersonSweepCommand(t, localPersonSweepCommandDeps(config, st), "status")
	require.NoError(t, err)
	assert.Contains(t, output, "Oldest dirty:")
}

func TestPersonSweepHistoryNeverPrintsEvidence(t *testing.T) {
	checks, must := assert.New(t), require.New(t)
	st, personID, config := newPersonSweepCommandStore(t, true)
	now := time.Date(2026, 8, 23, 12, 0, 0, 0, time.UTC)
	_, err := st.StartPersonSweepRun(t.Context(), peoplesweep.StartRun{
		ID: "history-run", Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental,
		ProgramFingerprint: "program-safe", CatalogFingerprint: "catalog-safe",
		ProviderFingerprint: "provider-safe", StartedAt: now,
	})
	must.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`
		INSERT INTO person_sweep_attempts
			(id, run_id, person_id, lease_fence, mode, status, failure_class,
			 cursor_envelope_json, envelope_hash, program_fingerprint,
			 catalog_fingerprint, provider_fingerprint, generation_key,
			 provider_request_id, started_at, completed_at)
		VALUES (?, ?, ?, 1, 'incremental', 'failed', 'invalid_output',
			 '[]', 'envelope-safe', 'program-safe', 'catalog-safe', 'provider-safe',
			 'literal-secret-evidence', 'literal-secret-response-text', ?, ?)`),
		"history-attempt", "history-run", personID, now, now.Add(time.Second))
	must.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`
		UPDATE person_sweep_runs SET status = 'failed', attempt_count = 1,
			failure_count = 1, completed_at = ? WHERE id = ?`), now.Add(time.Second), "history-run")
	must.NoError(err)
	deps := localPersonSweepCommandDeps(config, st)
	for _, args := range [][]string{{"history", "--person", strconv.FormatInt(personID, 10)}, {"history", "--person", strconv.FormatInt(personID, 10), "--json"}} {
		output, runErr := executePersonSweepCommand(t, deps, args...)
		must.NoError(runErr)
		checks.Contains(output, "invalid_output")
		checks.NotContains(output, "literal-secret-evidence")
		checks.NotContains(output, "literal-secret-response-text")
		checks.Contains(output, "history-attempt")
		checks.Contains(output, "history-run")
		checks.Contains(output, "2026-08-23T12:00:00Z")
		checks.Contains(output, "2026-08-23T12:00:01Z")
		if args[len(args)-1] == "--json" {
			var history struct {
				Runs     []personSweepTimelineRun     `json:"runs"`
				Attempts []personSweepTimelineAttempt `json:"attempts"`
			}
			must.NoError(json.Unmarshal([]byte(output), &history))
			must.Len(history.Runs, 1)
			must.Len(history.Attempts, 1)
			checks.Equal("history-run", history.Runs[0].ID)
			checks.Equal("history-attempt", history.Attempts[0].ID)
			checks.Equal(history.Runs[0].ID, history.Attempts[0].RunID)
			checks.Equal(now, history.Runs[0].StartedAt)
			checks.Equal(now, history.Attempts[0].StartedAt)
			checks.Equal(new(now.Add(time.Second)), history.Runs[0].CompletedAt)
			checks.Equal(history.Runs[0].CompletedAt, history.Attempts[0].CompletedAt)
		}
	}
	provider, err := executePersonProviderCommand(t, localPersonProviderDeps(config, st, nil), "history", "--json")
	must.NoError(err)
	checks.NotContains(provider, "history-run")
	checks.NotContains(provider, "history-attempt")
	checks.NotContains(provider, "started_at")
	checks.NotContains(provider, "literal-secret")
	checks.Contains(provider, "invalid_output")
}

func TestPersonSweepCommandsUseDaemonWriter(t *testing.T) {
	config := personProviderTestConfig()
	var got [][]string
	deps := personSweepCommandDeps{
		config: configCopy(config), isDaemonSubprocess: func() bool { return false },
		lookupEnv: func(string) (string, bool) { return "key", true },
		proxy: func(command *cobra.Command, args []string, env map[string]string) error {
			if command.Name() == "show" {
				assert.Empty(t, env)
			}
			forwarded, err := daemonCLIArgsFromCobra(command, args)
			require.NoError(t, err)
			got = append(got, forwarded)
			return nil
		},
	}
	for _, args := range [][]string{{"run", "--limit", "3"}, {"status", "--json"}, {"history", "--limit", "4"}, {"show", "attempt-1", "--json"}, {"show", " --help "}} {
		_, err := executePersonSweepCommand(t, deps, args...)
		require.NoError(t, err)
	}
	assert.Equal(t, [][]string{
		{"person", "sweep", "run", "--limit=3"},
		{"person", "sweep", "status", "--json"},
		{"person", "sweep", "history", "--limit=4"},
		{"person", "sweep", "show", "--json", "attempt-1"},
		{"person", "sweep", "show", " --help "},
	}, got)
}

func TestPersonSweepDaemonForwardsOnlyConfiguredOpenAIKey(t *testing.T) {
	for _, test := range []struct {
		name     string
		protocol peoplesweep.Protocol
		key      string
		want     map[string]string
	}{
		{name: "OpenAI configured key", protocol: peoplesweep.ProtocolOpenAIChat,
			key: "OPENAI_SWEEP_ONLY", want: map[string]string{"OPENAI_SWEEP_ONLY": "credential-value"}},
		{name: "Codex forwards none", protocol: peoplesweep.ProtocolCodexAppServer},
	} {
		t.Run(test.name, func(t *testing.T) {
			checks, must := assert.New(t), require.New(t)
			config := personProviderTestConfig()
			mutateConfiguredPersonProvider(&config, func(provider *peoplesweep.ProviderConfig) {
				provider.Protocol = test.protocol
				provider.CredentialEnv = test.key
				if test.protocol == peoplesweep.ProtocolCodexAppServer {
					provider.Auth = peoplesweep.AuthNone
					provider.Credential = peoplesweep.CredentialNone
				}
			})
			var got map[string]string
			deps := personSweepCommandDeps{
				config: configCopy(config), isDaemonSubprocess: func() bool { return false },
				lookupEnv: func(name string) (string, bool) {
					checks.Equal(test.key, name)
					return "credential-value", true
				},
				proxy: func(_ *cobra.Command, _ []string, env map[string]string) error {
					got = env
					return nil
				},
			}
			_, err := executePersonSweepCommand(t, deps, "run")
			must.NoError(err)
			checks.Equal(test.want, got)
		})
	}
}

func localPersonSweepCommandDeps(config peoplesweep.Config, st *store.Store) personSweepCommandDeps {
	return personSweepCommandDeps{
		config:             configCopy(config),
		openStore:          func() (personSweepCommandStore, func(), error) { return st, func() {}, nil },
		openReadStore:      func(context.Context) (personSweepCommandStore, func(), error) { return st, func() {}, nil },
		isDaemonSubprocess: func() bool { return true },
	}
}

func configCopy(config peoplesweep.Config) func() peoplesweep.Config {
	return func() peoplesweep.Config { return config }
}

func TestPersonSweepShow(t *testing.T) {
	checks, must := assert.New(t), require.New(t)
	st, id, cfg := newPersonSweepCommandStore(t, true)
	deps := localPersonSweepCommandDeps(cfg, st)
	for _, args := range [][]string{{"show"}, {"show", " "}, {"show", "a", "b"}, {"show", "unknown"}} {
		_, err := executePersonSweepCommand(t, deps, args...)
		must.Error(err)
	}

	now := time.Date(2026, 8, 23, 12, 0, 0, 0, time.UTC)
	catalog, err := st.BuildPersonFactCatalogContext(t.Context(), false)
	must.NoError(err)
	var target personfacts.TargetDescriptor
	for _, item := range catalog.Targets {
		if item.Slug == store.AttributeSlugPrimaryChannel {
			target = item
		}
	}
	must.NotEmpty(target.Key)
	const excerpt = "Use \x1b[31mchat\x1b[0m\nplease"
	generation, err := st.ApplyPersonFactGenerationContext(t.Context(), personfacts.GenerationInput{
		PersonID: id, SourceCursors: []personfacts.SourceCursor{{Lane: "fixture", Start: "start", End: "end"}},
		ProgramID: "fixture", ProgramVersion: "v1", ProgramFingerprint: strings.Repeat("a", 64),
		CatalogFingerprint: catalog.Fingerprint, Provider: "fixture", ProviderVersion: "v1",
		Model: "fixture", ModelVersion: "v1", ResolvedAt: now,
		Policy: personfacts.PolicyContext{ProviderPolicyFingerprint: "fixture"},
		Claims: []personfacts.ProposedClaim{{
			Target: target, Relation: personfacts.RelationSupport, SubmittedValue: json.RawMessage(`"  chat  "`),
			Origin: personfacts.OriginExtraction, Confidence: personfacts.ConfidenceInputs{ReportedScore: 900},
			Evidence: []personfacts.EvidenceInput{{
				PersonID: id, SourceClass: personfacts.EvidencePublic, Directness: personfacts.DirectSelf,
				Authority: personfacts.AuthorityAuthoritative, SourceURL: "https://example.test/public",
				SubjectPersonID: &id, SubjectRef: "synthetic", Excerpt: excerpt,
				SourceVersion: "v1", EventTime: now, RecordedTime: now, IdentityScore: 990,
			}},
		}},
	}, nil)
	must.NoError(err)
	_, err = st.StartPersonSweepRun(t.Context(), peoplesweep.StartRun{
		ID: "run-1", Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental,
		ProgramFingerprint: "program", CatalogFingerprint: "catalog", ProviderFingerprint: "provider", StartedAt: now,
	})
	must.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO person_sweep_attempts
		(id, run_id, person_id, lease_fence, mode, status, failure_class, cursor_envelope_json, envelope_hash,
		 program_fingerprint, catalog_fingerprint, provider_fingerprint, generation_id, started_at, completed_at)
		VALUES ('attempt-1', 'run-1', ?, 1, 'incremental', 'succeeded', '', '[]', 'hash',
		 'program', 'catalog', 'provider', ?, ?, ?),
		('attempt-2', 'run-1', ?, 2, 'incremental', 'failed', 'invalid_output', '[]', 'hash',
		 'program', 'catalog', 'provider', NULL, ?, ?)`),
		id, generation.GenerationID, now, now.Add(time.Second),
		id, now.Add(time.Second), now.Add(2*time.Second))
	must.NoError(err)

	output, err := executePersonSweepCommand(t, deps, "show", " attempt-1 ")
	must.NoError(err)
	checks.Contains(output, "Attempt attempt-1  Run run-1")
	checks.Contains(output, "\nPrimary channel\n")
	checks.NotContains(output, target.Key)
	checks.Contains(output, `decision: applied "chat"  submitted: "  chat  "`)
	checks.Contains(output, "supported now: true")
	checks.NotContains(output, "replaced:")
	checks.NotContains(output, "superseded by:")
	checks.NotContains(output, "Status-only phase:")
	checks.Contains(output, "Use chat please")
	checks.NotContains(output, "\x1b")
	output, err = executePersonSweepCommand(t, deps, "show", "attempt-1", "--json")
	must.NoError(err)
	var changes struct {
		Generation struct {
			ID int64 `json:"id"`
		} `json:"generation"`
		Targets []struct {
			Decisions []struct {
				Value           string `json:"value"`
				NormalizedValue string `json:"normalized_value"`
				Evidence        []struct {
					Excerpt string `json:"excerpt"`
				} `json:"evidence"`
			} `json:"decisions"`
		} `json:"targets"`
	}
	must.NoError(json.Unmarshal([]byte(output), &changes))
	checks.Equal(generation.GenerationID, changes.Generation.ID)
	must.Len(changes.Targets, 1)
	must.Len(changes.Targets[0].Decisions, 1)
	decision := changes.Targets[0].Decisions[0]
	checks.Equal(`"  chat  "`, decision.Value)
	checks.Equal(`"chat"`, decision.NormalizedValue)
	must.Len(decision.Evidence, 1)
	checks.Equal(excerpt, decision.Evidence[0].Excerpt)

	output, err = executePersonSweepCommand(t, deps, "show", "attempt-2")
	must.NoError(err)
	checks.Contains(output, "Generation: none (no generation bound)")
	checks.Contains(output, "Failure: invalid_output")
}

func TestPersonSweepShowTextRetirement(t *testing.T) {
	retired := personfacts.OutcomeValueRetired
	const job = `{"organization":{"name":"Example"},"title":"Engineer"}`
	decision := func(kind, value, replaced string) peoplesweep.AttemptDecision {
		return peoplesweep.AttemptDecision{
			Value: value, NormalizedValue: value, Replaced: replaced,
			Action: personfacts.DecisionApplied, Outcome: &retired,
			Projection: &peoplesweep.AttemptProjection{
				ProjectionRef: personfacts.ProjectionRef{Kind: kind, RowID: 1}, State: "current",
			},
		}
	}
	render := func(d peoplesweep.AttemptDecision) string {
		t.Helper()
		var out bytes.Buffer
		require.NoError(t, writePersonSweepChanges(&out, &peoplesweep.AttemptChanges{
			Targets: []peoplesweep.AttemptTarget{{Decisions: []peoplesweep.AttemptDecision{d}}},
		}))
		return out.String()
	}

	ended := render(decision("employment", job, job))
	assert.Contains(t, ended, "    this sweep ended this job\n    employment row 1: still ended\n")
	assert.NotContains(t, ended, "replaced:")
	removed := render(decision("person_attribute", `"chat"`, `"chat"`))
	assert.Contains(t, removed, "    this sweep removed this value\n    person_attribute row 1: still removed\n")
	assert.NotContains(t, removed, "replaced:")
	earlier := render(decision("employment", job, `{"organization":{"name":"Example"},"title":"Analyst"}`))
	assert.Contains(t, earlier, `replaced: {"organization":{"name":"Example"},"title":"Analyst"}`)
}
