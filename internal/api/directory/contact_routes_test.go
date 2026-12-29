package directory_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api/apitest"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestContactRoutesHTTPReadsAndErrors(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)

	t.Parallel()
	srv, st := newOrganizationTestServerWithStore(t)
	pid := apitest.MustParticipant(t, st, "contact-http@example.test", "Avery Example", "example.test")
	p, _, err := st.CreatePersonFromParticipant(pid)
	requirements.NoError(err)
	paths := []struct {
		path string
		want int
	}{
		{"/api/v1/people/contact-candidates?query=Avery", http.StatusOK},
		{"/api/v1/people/messaging-routes?person_uid=" + p.VCardUID, http.StatusOK},
		{"/api/v1/people/contact-candidates?query=%25_", http.StatusOK},
		{"/api/v1/people/contact-candidates?query=", http.StatusBadRequest},
		{"/api/v1/people/contact-candidates?query=Avery&query=Other", http.StatusBadRequest},
		{"/api/v1/people/messaging-routes?person_uid=" + p.VCardUID + "&person_uid=other", http.StatusBadRequest},
		{"/api/v1/people/messaging-routes?person_uid=" + p.VCardUID + "&network=whatsapp&network=matrix", http.StatusBadRequest},
		{"/api/v1/people/contact-candidates?query=Avery&limit=101", http.StatusBadRequest},
		{"/api/v1/people/contact-candidates?query=Avery&after_id=-1", http.StatusBadRequest},
		{"/api/v1/people/contact-candidates?query=Avery&limit=garbage", http.StatusBadRequest},
		{"/api/v1/people/messaging-routes?person_uid=unknown", http.StatusNotFound},
		{"/api/v1/people/messaging-routes?person_uid=" + p.VCardUID + "&after_observation_id=-1", http.StatusBadRequest},
	}
	for _, tt := range paths {
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, tt.path, nil))
		assertions.Equal(tt.want, w.Code, tt.path+" "+w.Body.String())
		if tt.want == http.StatusOK {
			assertions.Equal("no-store", w.Header().Get("Cache-Control"))
		}
	}
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, paths[0].path, nil))
	var page store.ContactCandidatePage
	requirements.NoError(json.Unmarshal(w.Body.Bytes(), &page))
	requirements.Len(page.Candidates, 1)
	assertions.Equal(p.VCardUID, page.Candidates[0].PersonUID)
	testutil.InsertPersonUIDAlias(t, st, "http-gone", nil, "deleted")
	gone := httptest.NewRecorder()
	srv.Router().ServeHTTP(gone, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/people/messaging-routes?person_uid=http-gone", nil))
	assertions.Equal(http.StatusGone, gone.Code)
}

func TestContactRoutesHTTPDatabaseFailureIsNotNoMatches(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)

	srv, st := newOrganizationTestServerWithStore(t)
	requirements.NoError(st.Close())
	for _, path := range []string{"/api/v1/people/contact-candidates?query=Avery", "/api/v1/people/messaging-routes?person_uid=synthetic"} {
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, path, nil))
		assertions.Equal(http.StatusServiceUnavailable, w.Code)
		assertions.Contains(w.Body.String(), "contact_lookup_unavailable")
	}
}
