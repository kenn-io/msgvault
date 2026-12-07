package api

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/peoplesweep"
)

func TestPersonBriefHTTPEventAndLegacyHistoryRemainReadable(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := newPersonBriefAPIFixture(t)
	legacy := personBriefAPISeedFor(t, personBriefAPIStructure(), personBriefAPINow, []int64{f.evidence[0].ID})
	f.seedBrief(t, legacy)
	// A v1 saved version stays readable after a current v2 event version.
	_, err := f.store.DB().ExecContext(t.Context(), f.store.Rebind(`UPDATE person_briefs
		SET program_version = 'v1', renderer_policy = ? WHERE person_id = ? AND version = 1`),
		peoplesweep.BriefRendererPolicyV1, f.personID)
	require.NoError(err)
	input := f.evidence[0].Input
	evidenceID := peoplesweep.PersonSweepEvidenceID(input.SourceRef, input.SourceVersion, input.ContentSHA256)
	output := peoplesweep.BriefOutput{Highlights: []peoplesweep.BriefHighlight{{
		Text: "their interview", Speaker: peoplesweep.BriefSpeakerPerson,
		EvidenceIDs: []string{evidenceID},
		LifeEvent: &peoplesweep.BriefLifeEvent{AnchorID: evidenceID, Quote: "I have an interview.",
			Question: "How did the interview go?", State: peoplesweep.BriefEventFollowUp},
	}}}
	rendered, err := peoplesweep.RenderBrief(peoplesweep.ParsedBrief{Output: output}, peoplesweep.BriefWindow{})
	require.NoError(err)
	structured, err := json.Marshal(output)
	require.NoError(err)
	f.seedBrief(t, personBriefAPISeed{structured: string(structured), rendered: rendered.Text,
		boundary: `{}`, generatedAt: personBriefAPINow.Add(time.Hour),
		evidenceIDs: []int64{f.evidence[0].ID}})
	_, err = f.store.DB().ExecContext(t.Context(), f.store.Rebind(`UPDATE person_briefs
		SET renderer_policy = ? WHERE person_id = ? AND status = 'current'`),
		peoplesweep.BriefRendererPolicyV2, f.personID)
	require.NoError(err)
	response := doRequest(t, f.server.Router(), http.MethodGet, personBriefPath(f.personID, ""), nil, nil)
	require.Equal(http.StatusOK, response.Code, response.Body.String())
	var brief PersonBrief
	require.NoError(json.Unmarshal(response.Body.Bytes(), &brief))
	assert.Equal(rendered.Text, brief.RenderedText)
	require.Len(brief.Sentences, 1)
	assert.Equal(rendered.Text, brief.Sentences[0].Text)
	response = doRequest(t, f.server.Router(), http.MethodGet, personBriefPath(f.personID, "/versions"), nil, nil)
	require.Equal(http.StatusOK, response.Code)
	var versions PersonBriefVersionsResponse
	require.NoError(json.Unmarshal(response.Body.Bytes(), &versions))
	require.Len(versions.Versions, 2)
	assert.Equal("v1", versions.Versions[1].ProgramVersion)
	assert.Equal(peoplesweep.BriefRendererPolicyV1, versions.Versions[1].RendererPolicy)
	assert.Equal(legacy.rendered, versions.Versions[1].RenderedText)
	require.Len(versions.Versions[1].Sentences, 4)
	for _, sentence := range versions.Versions[1].Sentences {
		assert.Equal([]int{0}, sentence.EvidenceOrdinals)
	}
}

func TestPersonBriefHTTPEventCitationSurvivesMissingOrdinaryPointer(t *testing.T) {
	f := newPersonBriefAPIFixture(t)
	input := f.evidence[0].Input
	evidenceID := peoplesweep.PersonSweepEvidenceID(input.SourceRef, input.SourceVersion, input.ContentSHA256)
	output := peoplesweep.BriefOutput{Highlights: []peoplesweep.BriefHighlight{
		{Text: "an ordinary update", Speaker: peoplesweep.BriefSpeakerPerson,
			EvidenceIDs: []string{"evidence:missing"}},
		{Text: "their interview", Speaker: peoplesweep.BriefSpeakerPerson,
			EvidenceIDs: []string{evidenceID},
			LifeEvent: &peoplesweep.BriefLifeEvent{AnchorID: evidenceID, Quote: "I have an interview.",
				Question: "How did the interview go?", State: peoplesweep.BriefEventFollowUp}},
	}}
	rendered, err := peoplesweep.RenderBrief(peoplesweep.ParsedBrief{Output: output}, peoplesweep.BriefWindow{})
	require.NoError(t, err)
	structured, err := json.Marshal(output)
	require.NoError(t, err)
	// Final alignment kept only the event pointer; ordinary prose is unchanged.
	f.seedBrief(t, personBriefAPISeed{structured: string(structured), rendered: rendered.Text,
		boundary: `{}`, generatedAt: personBriefAPINow, evidenceIDs: []int64{f.evidence[0].ID}})
	_, err = f.store.DB().ExecContext(t.Context(), f.store.Rebind(`UPDATE person_briefs
		SET program_version = 'v3', renderer_policy = ? WHERE person_id = ?`), peoplesweep.BriefRendererPolicyV3, f.personID)
	require.NoError(t, err)
	response := doRequest(t, f.server.Router(), http.MethodGet, personBriefPath(f.personID, ""), nil, nil)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var brief PersonBrief
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &brief))
	require.Len(t, brief.Sentences, 2)
	assert.Empty(t, brief.Sentences[0].EvidenceOrdinals)
	assert.Equal(t, []int{0}, brief.Sentences[1].EvidenceOrdinals)
	assert.Contains(t, brief.Sentences[1].Text, "How did the interview go?")
}
