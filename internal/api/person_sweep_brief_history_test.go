package api_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/api/directory"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/personfacts"
	"go.kenn.io/msgvault/internal/testutil/brieftest"
)

func TestPersonSweepBriefVerifiedEmailHistory(t *testing.T) {
	ctx := t.Context()
	f, first := brieftest.SingleEmail(t)
	st, person := f.Journal.Store, f.Journal.AlicePersonID
	id := brieftest.PersistEmail(first, "alice@example.test", " Monday \n> private", brieftest.DMARCPass, f.Now)
	_, err := st.DB().ExecContext(ctx, st.Rebind("UPDATE messages SET subject = ? WHERE id = ?"), " Planning ", id)
	require.NoError(t, err)
	brieftest.RunEvent(t, f, peoplesweep.BriefModeForce)
	original, err := st.GetPersonBriefContext(ctx, person, 0)
	require.NoError(t, err)
	pointers, err := st.ListPersonBriefEvidenceContext(ctx, original.ID)
	require.NoError(t, err)
	require.Len(t, pointers, 1)
	evidence, err := st.ListPersonFactEvidenceContext(ctx, person, personfacts.EvidenceFilter{
		EvidenceID: pointers[0].EvidenceID, Limit: 1,
	})
	require.NoError(t, err)
	require.Len(t, evidence, 1)
	input := evidence[0].Input
	assert.Equal(t, "Planning\n\nMonday", input.Excerpt)
	assert.Equal(t, "verified-email/v1:5d991c47b55985a8410d4af6335fba7dcf0b83bbd0e3eae67a5246f07dc4fef7", input.SourceVersion)
	ref := fmt.Sprintf(`{"source_lane":"conversation_text","source_id":%d,"message_id":%d,"attachment_id":0,"source_message_id":"email-1","occurrence_key":"","chunk_key":"","span_start":0,"span_end":16}`, first.Source.ID, id)
	assert.Equal(t, "person-sweep/v1:"+base64.RawURLEncoding.EncodeToString([]byte(ref)), input.SourceRef)

	second := brieftest.Mailbox(t, st, "second")
	f.Worker.SenderAuthPins[second.Source.ID] = []string{"mx.example.test"}
	brieftest.PersistEmail(second, "alice@example.test", "Tuesday", brieftest.DMARCPass, f.Now.Add(time.Minute))
	brieftest.RunEvent(t, f, peoplesweep.BriefModeForce)
	current, err := st.GetPersonBriefContext(ctx, person, 0)
	require.NoError(t, err)
	require.Equal(t, 2, current.Version)
	delete(f.Worker.SenderAuthPins, first.Source.ID)
	brieftest.RunEvent(t, f, peoplesweep.BriefModeAuto)
	versions := briefEmailVersions(t, f)
	require.Len(t, versions, 2)
	for _, brief := range versions {
		require.Len(t, brief.Evidence, 1)
		assert.Equal(t, brief.Version == current.Version, brief.Evidence[0].Supported, "version %d", brief.Version)
	}
	stillCurrent, err := st.GetPersonBriefContext(ctx, person, 0)
	require.NoError(t, err)
	assert.Equal(t, current.ID, stillCurrent.ID)
	assert.Equal(t, 2, f.Runner.BriefRequests, "historical withdrawal alone needs no inference")
}

func briefEmailVersions(t *testing.T, f brieftest.Fixture) []directory.PersonBrief {
	t.Helper()
	cfg := &config.Config{}
	cfg.People.Sweep = f.Worker.Config
	for id, pins := range f.Worker.SenderAuthPins {
		cfg.SenderAuth.Sources = append(cfg.SenderAuth.Sources, config.SenderAuthSource{
			SourceID: id, TrustedAuthservIDs: pins,
		})
	}
	server := api.NewServerWithOptions(api.ServerOptions{
		Config: cfg, Store: f.Journal.Store, Logger: slog.New(slog.DiscardHandler),
	})
	t.Cleanup(func() { require.NoError(t, server.Shutdown(context.WithoutCancel(t.Context()))) })
	path := fmt.Sprintf("/api/v1/people/%d/brief/versions", f.Journal.AlicePersonID)
	response := httptest.NewRecorder()
	server.Router().ServeHTTP(response, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var history directory.PersonBriefVersionsResponse
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &history))
	return history.Versions
}

func TestPersonSweepBriefVerifiedEmailWeeklyHistory(t *testing.T) {
	t.Parallel()
	f, first := brieftest.SingleEmail(t)
	second := brieftest.Mailbox(t, f.Journal.Store, "second")
	f.Worker.SenderAuthPins[second.Source.ID] = []string{"mx.example.test"}
	now := f.Now
	f.Worker.Clock = func() time.Time { return now }
	for i := range 3 {
		mail := first
		if i == 2 {
			mail = second
		}
		brieftest.PersistEmail(mail, "alice@example.test", fmt.Sprintf("Update %d", i), brieftest.DMARCPass, now)
		brieftest.RunEvent(t, f, peoplesweep.BriefModeForce)
		now = now.AddDate(0, 0, 7)
	}
	delete(f.Worker.SenderAuthPins, first.Source.ID)
	for range 2 {
		brieftest.RunEvent(t, f, peoplesweep.BriefModeAuto)
		now = now.AddDate(0, 0, 7)
	}
	versions := briefEmailVersions(t, f)
	require.Len(t, versions, 3)
	for _, version := range versions {
		require.Len(t, version.Evidence, 1)
		assert.Equal(t, version.Version == 3, version.Evidence[0].Supported, "version %d", version.Version)
	}
	f.Worker.SenderAuthPins[first.Source.ID] = []string{"replacement.example.test"}
	assert.False(t, briefEmailVersions(t, f)[2].Evidence[0].Supported)
	f.Worker.SenderAuthPins[first.Source.ID] = []string{"MX.EXAMPLE.TEST"}
	assert.True(t, briefEmailVersions(t, f)[2].Evidence[0].Supported)
	f.Worker.Config.Brief.VerifiedEmail = false
	assert.False(t, briefEmailVersions(t, f)[2].Evidence[0].Supported)
	assert.Equal(t, 3, f.Runner.BriefRequests)
}
