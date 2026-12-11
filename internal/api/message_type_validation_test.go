package api

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

// newMessageTypeTestServer builds a server over a real store seeded with
// email and imessage messages, so the loud message_type validation runs
// against live rows exactly as production does.
func newMessageTypeTestServer(t *testing.T) *Server {
	t.Helper()
	f := storetest.New(t)
	f.NewMessage().WithSubject("plain email").Create(t, f.Store)
	f.NewMessage().WithMessageType("imessage").WithSubject("a text").Create(t, f.Store)

	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{},
		Store:  f.Store,
		Engine: query.NewEngine(f.Store.DB(), f.Store.IsPostgreSQL()),
		Logger: testLogger(),
	})
	t.Cleanup(func() { require.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context()))) })
	return srv
}

func TestSearchRejectsMessageTypeTheArchiveNeverHeld(t *testing.T) {
	srv := newMessageTypeTestServer(t)

	w := doGet(t.Context(), srv, "/api/v1/search?q=message_type:mms")
	require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), "unknown_message_type")
	assert.Contains(t, w.Body.String(), "mms")
	// The error teaches the archive's real vocabulary in the same breath.
	assert.Contains(t, w.Body.String(), "types present: email, imessage")
}

func TestSearchAcceptsPresentMessageType(t *testing.T) {
	srv := newMessageTypeTestServer(t)

	w := doGet(t.Context(), srv, "/api/v1/search?q=message_type:email")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
}

func TestCLISearchRejectsAbsentTypeAcrossParamsAndQuery(t *testing.T) {
	srv := newMessageTypeTestServer(t)

	for _, path := range []string{
		"/api/v1/cli/search?q=message_type:teams",
		"/api/v1/cli/search?q=invoice&message_type=teams",
	} {
		w := doGet(t.Context(), srv, path)
		require.Equal(t, http.StatusBadRequest, w.Code, "%s: %s", path, w.Body.String())
		assert.Contains(t, w.Body.String(), "types present: email, imessage", path)
	}

	w := doGet(t.Context(), srv, "/api/v1/cli/search?q=message_type:email")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
}

func TestStructuredFilterEndpointsRejectAbsentType(t *testing.T) {
	srv := newMessageTypeTestServer(t)

	for _, path := range []string{
		"/api/v1/messages/filter?message_type=mms",
		"/api/v1/search/fast?q=invoice&message_type=mms",
	} {
		w := doGet(t.Context(), srv, path)
		require.Equal(t, http.StatusBadRequest, w.Code, "%s: %s", path, w.Body.String())
		assert.Contains(t, w.Body.String(), "types present: email, imessage", path)
	}
}

func TestMessageTypeNormalizationFoldsCaseAndWhitespace(t *testing.T) {
	srv := newMessageTypeTestServer(t)

	// "Email" with whitespace is the same filter as "email": it must not
	// fail as an unknown type, and must not silently match nothing either.
	w := doGet(t.Context(), srv, "/api/v1/messages/filter?message_type=+Email")
	require.NotEqual(t, http.StatusBadRequest, w.Code, "normalized present type rejected: %s", w.Body.String())
	assert.NotContains(t, w.Body.String(), "unknown_message_type", w.Body.String())
}
