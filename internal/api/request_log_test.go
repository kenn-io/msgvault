package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestRequestIDFromCallerIsLimited(t *testing.T) {
	for _, tc := range []struct {
		name, id string
		kept     bool
	}{
		{"ordinary", "3f1c-example", true},
		{"longest", strings.Repeat("a", 128), true},
		{"too long", strings.Repeat("a", 129), false},
		{"spaces", "a b", false},
		{"not ASCII", "é", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var seen string
			handler := requestIDMiddleware(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { seen = requestIDFromContext(r.Context()) }))
			request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
			request.Header.Set("X-Request-ID", tc.id)
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, request)
			assert.Equal(t, tc.kept, seen == tc.id)
			assert.NotEmpty(t, seen)
			assert.Equal(t, seen, response.Header().Get("X-Request-ID"))
		})
	}
}

func TestLoggedPathIsLimited(t *testing.T) {
	short := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/stats", nil)
	assert.Equal(t, "/api/v1/stats", loggedPath(short))
	long := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/"+strings.Repeat("a", 600), nil)
	assert.Equal(t, "/"+strings.Repeat("a", 511)+"…", loggedPath(long))
}
