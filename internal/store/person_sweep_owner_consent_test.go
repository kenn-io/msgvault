package store_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/store"
)

type ownerConsentTransport struct {
	t          *testing.T
	calls      int
	ownerCalls int
}

func (p *ownerConsentTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	p.calls++
	raw, err := io.ReadAll(request.Body)
	require.NoError(p.t, err)
	var wire struct {
		Messages []struct {
			Content string `json:"content"`
		} `json:"messages"`
		ResponseFormat struct {
			JSONSchema struct {
				Name string `json:"name"`
			} `json:"json_schema"`
		} `json:"response_format"`
	}
	require.NoError(p.t, json.Unmarshal(raw, &wire))
	output := json.RawMessage(`{"claims":[]}`)
	if wire.ResponseFormat.JSONSchema.Name == peoplesweep.BriefSchemaName {
		require.NotEmpty(p.t, wire.Messages)
		input := wire.Messages[len(wire.Messages)-1].Content
		packet := decodeBriefPacket(p.t, input)
		if strings.Contains(input, "Thank you for helping me move.") {
			p.ownerCalls++
		}
		output = briefCandidateForPacket(p.t, packet)
	}
	body, err := json.Marshal(map[string]any{"id": "synthetic-request", "model": "gpt-test", "choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": string(output)}}}, "usage": map[string]int{"prompt_tokens": 20, "completion_tokens": 10, "total_tokens": 30}})
	require.NoError(p.t, err)
	return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(string(body))), Request: request}, nil
}

func TestPersonSweepOwnerContextRequiresRenewedConsent(t *testing.T) {
	for _, kind := range []peoplesweep.RunKind{peoplesweep.RunScheduled, peoplesweep.RunManual} {
		for _, phase := range []string{"old-grant", "fresh-verification", "renewed-grant"} {
			t.Run(string(kind)+"/"+phase, func(t *testing.T) {
				f := newBriefWorkerEndToEndFixture(t, "owner-consent")
				st := f.journal.store
				current, err := f.config.Profile()
				require.NoError(t, err)
				// Reconstruct the released peer-only policy, independently of new disclosure defaults.
				old := current
				old.ProgramFingerprint = "c9f200223106e7ae9ec07d3407fecf3fcd094cf183273c187a0e75b9aebecb43"
				old.PacketRendererPolicy = "person-sweep-packet-v1"
				old.DisclosedPacketFields = []string{"person_id", "program_identity", "catalog", "current_projection", "unresolved_claims", "seed_evidence", "retrieved_context"}
				old.Fingerprint = ""
				encoded, err := json.Marshal(old)
				require.NoError(t, err)
				old.PolicyJSON = []byte(strings.Replace(string(encoded), `"fingerprint":"",`, "", 1))
				digest := sha256.Sum256(old.PolicyJSON)
				old.Fingerprint = hex.EncodeToString(digest[:])
				old, err = peoplesweep.CanonicalStoredProviderProfile(old)
				require.NoError(t, err)
				// Seed an upgrade snapshot using the same historical-profile pattern as the store audit tests.
				_, err = st.DB().ExecContext(t.Context(), st.Rebind(`DELETE FROM provider_consents WHERE purpose = 'people_inference' AND fingerprint = ?`), current.Fingerprint)
				require.NoError(t, err)
				fields, err := json.Marshal(old.DisclosedPacketFields)
				require.NoError(t, err)
				_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE person_inference_profiles SET fingerprint = ?, program_fingerprint = ?, packet_renderer_policy = ?, disclosed_packet_fields = ?, policy_json = ? WHERE fingerprint = ?`), old.Fingerprint, old.ProgramFingerprint, old.PacketRendererPolicy, string(fields), string(old.PolicyJSON), current.Fingerprint)
				require.NoError(t, err)
				require.NoError(t, st.RecordPersonInferenceCheck(t.Context(), store.PersonInferenceCheck{ProfileFingerprint: old.Fingerprint, CheckedAt: f.now, DriverVersion: old.DriverVersion, OutputMode: old.OutputMode, ModelVersion: "synthetic-model"}))
				_, _, err = st.GrantPersonInferenceConsent(t.Context(), old.Fingerprint, "synthetic-owner")
				require.NoError(t, err)
				if phase != "old-grant" {
					_, err = st.EnsurePersonInferenceProfile(t.Context(), current)
					require.NoError(t, err)
					require.NoError(t, st.RecordPersonInferenceCheck(t.Context(), store.PersonInferenceCheck{ProfileFingerprint: current.Fingerprint, CheckedAt: f.now, DriverVersion: current.DriverVersion, OutputMode: current.OutputMode, ModelVersion: "synthetic-model"}))
				}
				if phase == "renewed-grant" {
					_, _, err = st.GrantPersonInferenceConsent(t.Context(), current.Fingerprint, "synthetic-owner-renewal")
					require.NoError(t, err)
				}
				require.NoError(t, st.EnsureConversationParticipantContext(t.Context(), f.journal.conversationID, f.journal.aliceID, "member"))
				require.NoError(t, st.EnsureConversationParticipantContext(t.Context(), f.journal.conversationID, f.journal.bobID, "member"))
				require.NoError(t, st.SetConversationMemberCountContext(t.Context(), f.journal.conversationID, 2))
				ownerID := f.journal.insertMessage(t, "owner-thanks", "chat", f.journal.bobID, f.now.Add(-time.Hour))
				addSweepBody(t, f.journal, ownerID, "Thank you for helping me move.")
				_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET source_is_from_me = TRUE, is_sent = TRUE WHERE id = ?`), ownerID)
				require.NoError(t, err)
				transport := &ownerConsentTransport{t: t}
				registry, err := peoplesweep.NewDriverRegistry(&http.Client{Transport: transport}, nil, nil)
				require.NoError(t, err)
				runner, err := peoplesweep.NewRunner(f.config, st, registry, peoplesweep.NewCredentialResolver(nil, func(string) (string, bool) { return "synthetic-key", true }))
				require.NoError(t, err)
				f.worker.Runner = runner
				mode := peoplesweep.BriefModeAuto
				if kind == peoplesweep.RunManual {
					mode = peoplesweep.BriefModeForce
				}
				verified, err := st.HasSuccessfulPersonInferenceCheck(t.Context(), current.Fingerprint)
				require.NoError(t, err)
				assert.Equal(t, phase != "old-grant", verified, "verification must match the current disclosure")
				active, err := st.HasActivePersonInferenceConsent(t.Context(), current.Fingerprint)
				require.NoError(t, err)
				assert.Equal(t, phase == "renewed-grant", active, "only explicit renewal authorizes the current disclosure")
				result, runErr := f.worker.Run(t.Context(), peoplesweep.RunRequest{Kind: kind, Mode: peoplesweep.RunIncremental, PersonID: f.journal.alicePersonID, Limit: 1, Brief: mode})
				t.Logf("generation calls=%d owner-bearing calls=%d", transport.calls, transport.ownerCalls)
				if phase == "renewed-grant" {
					require.NoError(t, runErr)
					assert.Equal(t, 1, result.PeopleSucceeded)
					assert.Positive(t, transport.ownerCalls, "renewal permits the eligible bounded owner context")
				} else {
					assert.Zero(t, transport.calls, "older peer-only authorization must not permit generation egress")
				}
				profiles, err := st.ListPersonInferenceProfiles(t.Context())
				require.NoError(t, err)
				found := false
				for _, profile := range profiles {
					if profile.Fingerprint == old.Fingerprint {
						found = true
						assert.Equal(t, string(old.PolicyJSON), string(profile.PolicyJSON))
					}
				}
				assert.True(t, found, "historical canonical policy survives")
				consent, err := st.GetPersonInferenceConsentStatus(t.Context(), old.Fingerprint)
				require.NoError(t, err)
				assert.True(t, consent.Active, "historical grant remains available for audit")
			})
		}
	}
}
