package slack

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testClient(t *testing.T, f *fakeSlack) *Client {
	t.Helper()
	srv := f.serve()
	c := NewClient(srv.URL, "xoxp-test")
	c.http.Transport = srv.Client().Transport
	c.disableRateLimits()
	return c
}

func TestClientRetriesOn429(t *testing.T) {
	t.Parallel()
	f := newFakeSlack(t)
	f.rateLimit429s = 2
	c := testClient(t, f)

	auth, err := c.AuthTest(t.Context())
	require.NoError(t, err, "429s with Retry-After must be retried, not surfaced")
	assert.Equal(t, "T01", auth.TeamID)
	assert.Equal(t, "UME", auth.UserID)
}

func TestClientErrorMapping(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		apiError string
		want     error
	}{
		{"not found", "channel_not_found", ErrNotFound},
		{"not in channel", "not_in_channel", ErrNotInChannel},
		{"auth", "invalid_auth", ErrAuth},
		{"missing scope", "missing_scope", ErrAuth},
		{"invalid cursor", "invalid_cursor", ErrInvalidCursor},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := apiError("conversations.history", &apiResponse{Error: tt.apiError})
			assert.ErrorIs(t, err, tt.want)
		})
	}
	err := apiError("conversations.history", &apiResponse{Error: "fatal_error"})
	require.NotErrorIs(t, err, ErrNotFound)
	require.NotErrorIs(t, err, ErrAuth)
	require.NotErrorIs(t, err, ErrInvalidCursor)
}

func TestClientRejectsUnallowlistedMethods(t *testing.T) {
	t.Parallel()
	f := newFakeSlack(t)
	c := testClient(t, f)

	err := c.call(t.Context(), "chat.postMessage", nil, nil)
	require.ErrorContains(t, err, "not allowlisted",
		"the client must refuse methods outside its read-only allowlist before any request is made")
}

func TestSearchMessagesPageDecodesChannelIDs(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, err := w.Write([]byte(`{
			"ok": true,
			"messages": {
				"total": 2,
				"paging": {"page": 1, "pages": 1},
				"matches": [{
					"channel_id": "C_REAL",
					"channel": {"id": "C_STALE"},
					"ts": "1700000001.000100",
					"permalink": "https://example.slack.com/archives/C_REAL/p1700000001000100?thread_ts=1700000000.000100"
				}, {
					"channel": {"id": "C_LEGACY"},
					"ts": "1700000011.000100",
					"permalink": "https://example.slack.com/archives/C_LEGACY/p1700000011000100?thread_ts=1700000010.000100"
				}]
			}
		}`))
		assert.NoError(err)
	}))
	t.Cleanup(srv.Close)
	client := NewClient(srv.URL, "xoxp-test")
	client.disableRateLimits()

	page, err := client.SearchMessagesPage(t.Context(), "threads:replies", 1)
	require.NoError(err)
	require.Len(page.Matches, 2)
	assert.Equal("C_REAL", page.Matches[0].ChannelID)
	assert.Equal("1700000000.000100", page.Matches[0].RootTS)
	assert.Equal("C_LEGACY", page.Matches[1].ChannelID)
}

func TestClientPagination(t *testing.T) {
	t.Parallel()
	f := newFakeSlack(t)
	f.users = []map[string]any{
		{"id": "U1"}, {"id": "U2"}, {"id": "U3"}, {"id": "U4"}, {"id": "U5"},
	}
	c := testClient(t, f) // fake pageSize is 3: forces two pages

	var ids []string
	require.NoError(t, c.AllUsers(t.Context(), func(u User) error {
		ids = append(ids, u.ID)
		return nil
	}))
	assert.Equal(t, []string{"U1", "U2", "U3", "U4", "U5"}, ids)
}

func TestClientRequiresMessagesArray(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, body string
		valid      bool
	}{
		{"missing", `{"ok":true}`, false},
		{"null", `{"ok":true,"messages":null}`, false},
		{"empty", `{"ok":true,"messages":[]}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, err := w.Write([]byte(tc.body))
				assert.NoError(t, err)
			}))
			t.Cleanup(srv.Close)
			client := NewClient(srv.URL, "xoxp-test")
			client.disableRateLimits()

			history, historyErr := client.HistoryPage(t.Context(), HistoryParams{ChannelID: "C01"})
			replies, repliesErr := client.RepliesPage(t.Context(), "C01", "123.000100", "", "")
			if tc.valid {
				require.NoError(t, historyErr)
				require.NoError(t, repliesErr)
				require.Empty(t, history.Messages)
				require.Empty(t, replies.Messages)
				return
			}
			require.ErrorContains(t, historyErr, "conversations.history returned no messages array")
			require.ErrorContains(t, repliesErr, "conversations.replies returned no messages array")
		})
	}
}

func TestClientRejectsHasMoreWithoutNextCursor(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, err := w.Write([]byte(`{
			"ok": true,
			"messages": [],
			"has_more": true,
			"response_metadata": {"next_cursor": ""}
		}`))
		assert.NoError(t, err)
	}))
	t.Cleanup(srv.Close)
	client := NewClient(srv.URL, "xoxp-test")
	client.disableRateLimits()

	_, err := client.HistoryPage(t.Context(), HistoryParams{ChannelID: "C01"})
	require.ErrorContains(t, err, "has_more without next_cursor")

	_, err = client.RepliesPage(t.Context(), "C01", "123.000100", "", "")
	require.ErrorContains(t, err, "has_more without next_cursor")
}

func TestClientRejectsRepeatedNextCursor(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, err := w.Write([]byte(`{
			"ok": true,
			"messages": [],
			"has_more": true,
			"response_metadata": {"next_cursor": "same"}
		}`))
		assert.NoError(t, err)
	}))
	t.Cleanup(srv.Close)
	client := NewClient(srv.URL, "xoxp-test")
	client.disableRateLimits()

	_, err := client.HistoryPage(t.Context(), HistoryParams{ChannelID: "C01", Cursor: "same"})
	require.ErrorContains(t, err, "repeated next_cursor")

	_, err = client.RepliesPage(t.Context(), "C01", "123.000100", "same", "")
	require.ErrorContains(t, err, "repeated next_cursor")
}
