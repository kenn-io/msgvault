package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/agentgrant"
	"go.kenn.io/msgvault/internal/apiprotocol"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/pkg/client/generated"
)

const personChangesPath = "/api/v1/people/changes"

func getPersonChanges(t *testing.T, srv *Server, query string) generated.PersonChangesResponse {
	t.Helper()
	w := doGet(t.Context(), srv, personChangesPath+query)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var page generated.PersonChangesResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &page))
	require.NoError(t, page.Validate())
	assert.NotNil(t, page.Changes)
	assert.Equal(t, int64(len(page.Changes)), page.Count)
	assert.NotEmpty(t, page.NextCursor)
	return page
}

func TestPersonChangesPagingAndStartNow(t *testing.T) {
	srv, st := newChangesServer(t)
	ctx := t.Context()
	empty := getPersonChanges(t, srv, "")
	assert.Empty(t, empty.Changes)
	assert.False(t, empty.HasMore)
	assert.Equal(t, empty, getPersonChanges(t, srv, "?start=now"))
	assert.Equal(t, empty, getPersonChanges(t, srv, "?cursor="+empty.NextCursor))

	first, err := st.CreateStandalonePersonContext(ctx, store.PersonCreateInput{Name: "First"})
	require.NoError(t, err)
	second, err := st.CreateStandalonePersonContext(ctx, store.PersonCreateInput{Name: "Second"})
	require.NoError(t, err)
	now := getPersonChanges(t, srv, "?start=now")
	assert.Empty(t, now.Changes)
	assert.False(t, now.HasMore)
	assert.NotEqual(t, empty.NextCursor, now.NextCursor)

	_, err = st.MergePersonsContext(ctx, store.PersonMergeRequest{
		SurvivorID: first.ID, AbsorbedID: second.ID, Actor: "test", IdempotencyKey: "feed",
		ExpectedSurvivorRevision: first.Revision, ExpectedAbsorbedRevision: second.Revision,
	})
	require.NoError(t, err)

	page := getPersonChanges(t, srv, "?limit=2&cursor="+empty.NextCursor)
	require.Len(t, page.Changes, 2)
	assert.True(t, page.HasMore)
	assert.Equal(t, now.NextCursor, page.NextCursor)
	assert.Equal(t, page, getPersonChanges(t, srv, "?limit=2&cursor="))
	assert.Equal(t, first.ID, page.Changes[0].PersonID)
	assert.Equal(t, first.VCardUID, page.Changes[0].VcardUID)
	assert.Equal(t, "created", string(page.Changes[0].ChangeKind))
	assert.Equal(t, second.ID, page.Changes[1].PersonID)
	assert.Nil(t, page.Changes[0].SurvivingPersonID)

	last := getPersonChanges(t, srv, "?limit=2&cursor="+now.NextCursor)
	require.Len(t, last.Changes, 2)
	assert.False(t, last.HasMore)
	assert.Equal(t, second.ID, last.Changes[0].PersonID)
	assert.Equal(t, int64(3), last.Changes[0].Sequence)
	assert.Equal(t, "merged", string(last.Changes[0].ChangeKind))
	assert.Equal(t, &first.ID, last.Changes[0].SurvivingPersonID)
	assert.Equal(t, first.ID, last.Changes[1].PersonID)
	assert.Equal(t, "updated", string(last.Changes[1].ChangeKind))
	caughtUp := getPersonChanges(t, srv, "?cursor="+last.NextCursor)
	assert.Empty(t, caughtUp.Changes)
	assert.False(t, caughtUp.HasMore)
	assert.Equal(t, last.NextCursor, caughtUp.NextCursor)
}

type recordingPersonChangeLister struct {
	*store.Store

	limit int
}

func (s *recordingPersonChangeLister) ListPersonChangesContext(ctx context.Context, after int64, limit int) (store.PersonChangePage, error) {
	s.limit = limit
	return s.Store.ListPersonChangesContext(ctx, after, limit)
}

func TestPersonChangesLimits(t *testing.T) {
	srv, st := newChangesServer(t)
	_, err := st.CreateStandalonePersonContext(t.Context(), store.PersonCreateInput{Name: "First"})
	require.NoError(t, err)
	lister := &recordingPersonChangeLister{Store: st}
	srv.store = lister

	// Both the default and capped pages need one extra row to detect has_more.
	assert.Len(t, getPersonChanges(t, srv, "").Changes, 1)
	assert.Equal(t, 101, lister.limit)
	assert.Len(t, getPersonChanges(t, srv, "?limit=999").Changes, 1)
	assert.Equal(t, 501, lister.limit)
}

func TestPersonChangesRejectsInvalidParameters(t *testing.T) {
	srv, st := newChangesServer(t)
	uid, err := st.ArchiveUIDContext(t.Context())
	require.NoError(t, err)
	valid := getPersonChanges(t, srv, "").NextCursor
	for _, tc := range []struct{ query, code string }{
		{"start=now&cursor=%ZZ", "invalid_query"},
		{"cursor=&cursor=" + valid, "invalid_cursor"},
		{"cursor=" + valid + "%0A", "invalid_cursor"},
		// IB decodes to a trailing JSON space like IA, but has nonzero padding bits.
		{"cursor=" + valid + "IB", "invalid_cursor"},
		{"cursor=bad", "invalid_cursor"},
		{"cursor=1.!", "invalid_cursor"},
		{"cursor=2." + valid[2:], "invalid_cursor"},
		{"cursor=" + encodeChangesCursor(uid, store.ChangedMessagesFrom(time.Unix(1, 0)), ""), "invalid_cursor"},
		{"cursor=" + encodePersonChangesCursor("another-archive", 0), "invalid_cursor"},
		{"cursor=" + encodePersonChangesCursor(uid, -1), "invalid_cursor"},
		{"cursor=" + encodePersonChangesCursor(uid, 1), "invalid_cursor"},
		{"start=then", "invalid_start"},
		{"start=now&cursor=", "invalid_start"},
		{"limit=one", "invalid_limit"},
	} {
		t.Run(tc.query, func(t *testing.T) {
			w := doGet(t.Context(), srv, personChangesPath+"?"+tc.query)
			require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
			assert.Equal(t, tc.code, decodeErrorEnvelope(t, w).Error)
		})
	}
}

func TestPersonChangesRequiresArchiveIdentity(t *testing.T) {
	srv, st := newChangesServer(t)
	// A corrupt but readable value must not produce an unbound cursor.
	_, err := st.DB().ExecContext(t.Context(), "UPDATE archive_metadata SET value = '' WHERE key = 'archive_uid'")
	require.NoError(t, err)
	w := doGet(t.Context(), srv, personChangesPath+"?start=now")
	require.Equal(t, http.StatusInternalServerError, w.Code, w.Body.String())
	assert.Equal(t, "person_profile_failed", decodeErrorEnvelope(t, w).Error)
	assert.NotContains(t, w.Body.String(), `"next_cursor"`)
}

func TestPersonChangesRejectsAgentGrant(t *testing.T) {
	srv, registry := newAgentTokenTestServer(t)
	t.Cleanup(func() { require.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context()))) })
	_, token, _, err := registry.Issue("synthetic-reader", []agentgrant.Permission{agentgrant.PermissionSearchRead},
		[]agentgrant.SourceRef{{ID: 1, Type: "imap", Identifier: "alice@example.com"}}, time.Time{})
	require.NoError(t, err)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, personChangesPath, nil)
	req.Header.Set(apiprotocol.AgentTokenHeader, token)
	require.Equal(t, AuthModeDelegated, srv.requestAuthentication(req).Mode)
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)
	assert.Equal(t, http.StatusUnauthorized, w.Code)
}
