package api

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/store"
)

func TestAppreciationHTTPProjectsDismissalAndPreservesHistory(t *testing.T) {
	f := newPersonBriefAPIFixture(t)
	config := peoplesweep.Config{Enabled: true, Provider: peoplesweep.ProviderSelection{Name: "default"},
		Providers: map[string]peoplesweep.ProviderConfig{"default": {
			Protocol: peoplesweep.ProtocolOpenAIChat, Endpoint: "https://api.example.test/v1", Model: "test-model",
			Auth: peoplesweep.AuthBearer, Credential: peoplesweep.CredentialEnv, CredentialEnv: "TEST_KEY",
			OutputMode: peoplesweep.OutputModeNativeJSONSchema, TokenLimitParameter: "max_completion_tokens",
			RetentionPosture: "zero_retention", TrainingPosture: "no_training", AllowSensitive: true,
			AllowedSources: []peoplesweep.SourceClass{peoplesweep.SourceConversationText}, SourceSince: "2025-01-01", RequestTimeout: time.Second,
		}}}
	config.ApplyDefaults()
	_, err := config.Profile()
	require.NoError(t, err)
	f.server.cfg.People.Sweep = config
	var participantID int64
	require.NoError(t, f.store.DB().QueryRowContext(t.Context(), f.store.Rebind(`SELECT participant_id FROM person_participants WHERE person_id = ?`), f.personID).Scan(&participantID))
	source, err := f.store.GetOrCreateSourceContext(t.Context(), "slack", "api-appreciation")
	require.NoError(t, err)
	conversationID, err := f.store.EnsureConversationWithTypeContext(t.Context(), source.ID, "room", "direct_chat", "Synthetic")
	require.NoError(t, err)
	messageID, err := f.store.UpsertMessageContext(t.Context(), &store.Message{SourceID: source.ID, ConversationID: conversationID,
		SourceMessageID: "peer-help", MessageType: "chat", SenderID: sql.NullInt64{Int64: participantID, Valid: true},
		SentAt: sql.NullTime{Time: personBriefAPINow.Add(-time.Hour), Valid: true}})
	require.NoError(t, err)
	ownerID, err := f.store.EnsureParticipantContext(t.Context(), "owner@example.test", "Owner", "example.test")
	require.NoError(t, err)
	require.NoError(t, f.store.EnsureConversationParticipantContext(t.Context(), conversationID, participantID, "member"))
	require.NoError(t, f.store.EnsureConversationParticipantContext(t.Context(), conversationID, ownerID, "member"))
	require.NoError(t, f.store.SetConversationMemberCountContext(t.Context(), conversationID, 2))
	ownerMessageID, err := f.store.UpsertMessageContext(t.Context(), &store.Message{SourceID: source.ID, ConversationID: conversationID,
		SourceMessageID: "owner-thanks", MessageType: "chat", SenderID: sql.NullInt64{Int64: ownerID, Valid: true},
		SentAt: sql.NullTime{Time: personBriefAPINow.Add(-time.Minute), Valid: true}, IsFromMe: true, IsSent: sql.NullBool{Bool: true, Valid: true}})
	require.NoError(t, err)
	const ownerBody = "Thank you for\ncarrying the boxes!\x1b[31m"
	require.NoError(t, f.store.UpsertMessageBodyContext(t.Context(), ownerMessageID, sql.NullString{String: ownerBody, Valid: true}, sql.NullString{}))
	const body = "I carried the boxes\nupstairs\x1b[31m."
	require.NoError(t, f.store.UpsertMessageBodyContext(t.Context(), messageID, sql.NullString{String: body, Valid: true}, sql.NullString{}))
	key, err := peoplesweep.AppreciationContributionKey("slack", "api-appreciation", "peer-help")
	require.NoError(t, err)
	hash := sha256.Sum256([]byte(body))
	peerItems, err := f.store.HydratePersonSweepMessages(t.Context(), f.personID, []int64{messageID}, 0)
	require.NoError(t, err)
	require.Len(t, peerItems, 1)
	evidence := f.evidence[0].Input
	anchorID := peoplesweep.PersonSweepEvidenceID(evidence.SourceRef, evidence.SourceVersion, evidence.ContentSHA256)
	suggestion := peoplesweep.BriefThanksSuggestion{Text: "carrying the boxes", AnchorID: anchorID,
		Quote: "carried the boxes\nupstairs\x1b[31m", Key: key, State: "already_thanked", PriorThanks: "evidenced",
		Thanked: &peoplesweep.BriefThanksEvidence{EvidenceID: "owner:test", Quote: ownerBody}}
	output := personBriefAPIStructure()
	output.LastMeaningfulInteraction.EvidenceID = anchorID
	output.Highlights[0].EvidenceIDs = []string{anchorID}
	output.FollowUps[0].EvidenceIDs = []string{anchorID}
	output.Uncertainties[0].EvidenceIDs = []string{anchorID}
	output.ThanksSuggestions = []peoplesweep.BriefThanksSuggestion{suggestion}
	seed := personBriefAPISeedFor(t, output, personBriefAPINow, []int64{f.evidence[0].ID})
	rendered, err := peoplesweep.RenderBrief(peoplesweep.ParsedBrief{Output: output}, peoplesweep.BriefWindow{})
	require.NoError(t, err)
	seed.rendered = rendered.Text
	ownerHash := sha256.Sum256([]byte(ownerBody))
	ownerRef := peoplesweep.EvidenceRef{SourceLane: peoplesweep.SourceConversationText, SourceID: source.ID, MessageID: ownerMessageID, SourceMessageID: "owner-thanks"}
	boundary, err := json.Marshal(peoplesweep.BriefBoundary{AppreciationMemory: []peoplesweep.BriefAppreciationMemory{{
		Suggestion: suggestion, PeerRef: peerItems[0].Ref,
		PeerRawSHA256: hex.EncodeToString(hash[:]), ConversationID: conversationID, OwnerRef: &ownerRef, OwnerRawSHA256: hex.EncodeToString(ownerHash[:]),
	}}})
	require.NoError(t, err)
	seed.boundary = string(boundary)
	f.seedBrief(t, seed)
	_, err = f.store.DB().ExecContext(t.Context(), f.store.Rebind(`UPDATE person_briefs SET program_version = ?, program_fingerprint = ?, renderer_policy = ? WHERE person_id = ?`), "v3", peoplesweep.BriefProgramFingerprint(), peoplesweep.BriefRendererPolicyV3, f.personID)
	require.NoError(t, err)
	_, err = f.store.DB().ExecContext(t.Context(), f.store.Rebind(`INSERT INTO person_appreciation_state (contribution_key, thanks_brief_id) SELECT ?, id FROM person_briefs WHERE person_id = ? AND status = 'current'`), key, f.personID)
	require.NoError(t, err)
	_, err = f.store.SetPersonBriefEnrollmentContext(t.Context(), f.personID, false, "synthetic-owner", false)
	require.NoError(t, err)
	base := fmt.Sprintf("/api/v1/people/%d/appreciations", f.personID)
	response := doRequest(t, f.server.Router(), http.MethodGet, base, nil, nil)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var listed PersonAppreciationsResponse
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &listed))
	require.Len(t, listed.Appreciations, 1)
	assert.Equal(t, "carried the boxes upstairs", listed.Appreciations[0].Suggestion.Quote)
	require.NotNil(t, listed.Appreciations[0].Suggestion.Thanked)
	assert.Equal(t, "Thank you for carrying the boxes!", listed.Appreciations[0].Suggestion.Thanked.Quote)
	response = doRequest(t, f.server.Router(), http.MethodGet, personBriefPath(f.personID, ""), nil, nil)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	assert.Contains(t, response.Body.String(), "carrying the boxes")
	var current PersonBrief
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &current))
	var currentOutput peoplesweep.BriefOutput
	require.NoError(t, json.Unmarshal(current.Structured, &currentOutput))
	require.Len(t, currentOutput.ThanksSuggestions, 1)
	assert.Equal(t, listed.Appreciations[0].Suggestion, currentOutput.ThanksSuggestions[0])
	f.server.cfg.People.Sweep.Enabled = false
	response = doRequest(t, f.server.Router(), http.MethodGet, personBriefPath(f.personID, ""), nil, nil)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	assert.NotContains(t, response.Body.String(), "carrying the boxes")
	assert.NotContains(t, response.Body.String(), key)
	assert.Contains(t, response.Body.String(), "they were preparing for a role change")
	assert.NotContains(t, response.Body.String(), "carried the boxes")
	response = doRequest(t, f.server.Router(), http.MethodGet, base, nil, nil)
	require.Equal(t, http.StatusServiceUnavailable, response.Code, response.Body.String())
	f.server.cfg.People.Sweep.Enabled = true
	response = doRequest(t, f.server.Router(), http.MethodPost, base+"/"+key+"/dismiss", nil, nil)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	response = doRequest(t, f.server.Router(), http.MethodGet, base, nil, nil)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var empty PersonAppreciationsResponse
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &empty))
	assert.Empty(t, empty.Appreciations)
	response = doRequest(t, f.server.Router(), http.MethodGet, personBriefPath(f.personID, ""), nil, nil)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	assert.NotContains(t, response.Body.String(), "carrying the boxes")
	assert.NotContains(t, response.Body.String(), key)
	// Once the final appreciation is dismissed, a brief containing no other
	// sections has no renderable current projection. The immutable history must
	// remain available below, so exercise the projection path directly by
	// reducing the current stored structure to its appreciation section.
	emptyOutput := peoplesweep.BriefOutput{ThanksSuggestions: []peoplesweep.BriefThanksSuggestion{suggestion}}
	emptyStructured, err := json.Marshal(emptyOutput)
	require.NoError(t, err)
	emptyRendered, err := peoplesweep.RenderBrief(peoplesweep.ParsedBrief{Output: emptyOutput}, peoplesweep.BriefWindow{})
	require.NoError(t, err)
	_, err = f.store.DB().ExecContext(t.Context(), f.store.Rebind(
		`UPDATE person_briefs SET structured_json = `+personBriefAPIJSONBind()+`, rendered_text = ? WHERE person_id = ? AND status = ?`),
		emptyStructured, emptyRendered.Text, f.personID, store.PersonBriefStatusCurrent)
	require.NoError(t, err)
	response = doRequest(t, f.server.Router(), http.MethodGet, personBriefPath(f.personID, ""), nil, nil)
	require.Equal(t, http.StatusNotFound, response.Code, response.Body.String())
	assert.Contains(t, response.Body.String(), "brief_not_found")
	response = doRequest(t, f.server.Router(), http.MethodGet, personBriefPath(f.personID, "/versions"), nil, nil)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	assert.Contains(t, response.Body.String(), "carrying the boxes")
	assert.Contains(t, response.Body.String(), `"historical_snapshot":true`)
	assert.Contains(t, response.Body.String(), `"appreciation_dismissal_keys":["`+key+`"]`)
	assert.NotContains(t, response.Body.String(), hex.EncodeToString(hash[:]))
	_, err = f.store.DB().ExecContext(t.Context(), f.store.Rebind(`UPDATE person_briefs SET program_version = ? WHERE person_id = ?`), "v4", f.personID)
	require.NoError(t, err)
	for _, request := range []struct{ method, path string }{
		{http.MethodGet, base}, {http.MethodPost, base + "/" + key + "/dismiss"},
	} {
		response = doRequest(t, f.server.Router(), request.method, request.path, nil, nil)
		assert.Equal(t, http.StatusServiceUnavailable, response.Code, response.Body.String())
		assert.Contains(t, response.Body.String(), "appreciations_unavailable")
	}
}
