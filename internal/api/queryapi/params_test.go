package queryapi

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/search"
)

func TestParseAccountScopes(t *testing.T) {
	assert := assert.New(t)
	request := func(values url.Values) *http.Request {
		return httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/messages?"+values.Encode(), nil)
	}
	source := int64(7)
	scopes, err := ParseAccountScopes(request(url.Values{
		"account_scopes": {`[{"source_id":7,"unattributed":true},{"addresses":["work@example.org"]}]`},
	}))
	require.NoError(t, err)
	assert.Equal([]search.AccountScope{
		{SourceID: &source, Unattributed: true},
		{Addresses: []string{"work@example.org"}},
	}, scopes)

	for name, tc := range map[string]struct {
		scopes, want string
	}{
		"display name": {`[{"addresses":["Name <a@example.org>"]}]`, "invalid account address"},
		// Otherwise valid, so only strict decoding can reject it.
		"unknown member": {`[{"unattributed":true,"groups":["x"]}]`, "invalid account scopes"},
	} {
		_, err := ParseAccountScopes(request(url.Values{"account_scopes": {tc.scopes}}))
		require.ErrorContains(t, err, tc.want, name)
	}
}

func TestParseAggregateOptionsInvalidSearchValues(t *testing.T) {
	for _, tc := range []struct{ text, want string }{
		{"alpha | before:invalid", "YYYY-MM-DD"},
		{"alpha before:invalid", "YYYY-MM-DD"},
		{"alpha is:unread", "see label:"},
	} {
		request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/aggregates?search_query="+url.QueryEscape(tc.text), nil)
		_, err := parseAggregateOptions(request)
		require.ErrorContains(t, err, tc.want)
	}
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/text/aggregates?search_query=after:02/05/2026", nil)
	_, err := parseTextAggregateOptions(r)
	require.ErrorContains(t, err, "search_query")
}

func TestParseMessageFilterPreservesExactListID(t *testing.T) {
	t.Parallel()
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet,
		"/api/v1/messages/filter?list_id=%3CDev_1%40Example.Test%3E", nil)
	filter, err := ParseMessageFilter(request)
	require.NoError(t, err)
	assert.Equal(t, "<Dev_1@Example.Test>", filter.ListID)
}

func TestFilterBooleans(t *testing.T) {
	t.Parallel()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/?attachments_only=True&hide_deleted=1", nil)
	filter, err := ParseMessageFilter(r)
	require.NoError(t, err)
	assert.True(t, filter.WithAttachmentsOnly)
	assert.True(t, filter.HideDeletedFromSource)

	opts, err := parseAggregateOptions(r)
	require.NoError(t, err)
	assert.True(t, opts.WithAttachmentsOnly)
	assert.True(t, opts.HideDeletedFromSource)
}
