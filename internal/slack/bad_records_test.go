package slack

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"
	_ "time/tzdata" // trimmed test builds cannot read the toolchain copy

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClientKeepsPageWithUnexpectedRecords(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true,"messages":[
			{"ts":"1.000001","text":"half an emoji \ud83d here"},
			{"type":["message"],"ts":"2.000002","text":"kept","reply_count":"many",
			 "files":[{"id":{},"name":"no-id.txt"},{"id":"F1","name":"a.txt","size":"big"}],
			 "blocks":[{"type":"section","text":{"text":"block text"},"rows":7}],
			 "attachments":["odd",{"text":"card text","fields":[{"title":"Count","value":3}]}]},
			{"ts":"3.000003","text":"ordinary"}]}`))
	}))
	t.Cleanup(srv.Close)
	client := NewClient(srv.URL, "xoxp-test")
	client.disableRateLimits()

	var page struct {
		Messages []Message `json:"messages"`
	}
	require.NoError(client.call(t.Context(), "conversations.history", url.Values{}, &page))
	require.Len(page.Messages, 3)
	assert.Equal("half an emoji \ufffd here", page.Messages[0].Text)
	odd := page.Messages[1]
	assert.Equal("kept", odd.Text)
	assert.Equal("message", odd.Type)
	require.Len(odd.Files, 2)
	assert.Empty(odd.Files[0].ID)
	assert.Equal("a.txt", odd.Files[1].Name)
	require.Len(odd.Blocks, 1)
	require.NotNil(odd.Blocks[0].Text)
	assert.Equal("block text", odd.Blocks[0].Text.Text)
	require.Len(odd.Attachments, 2)
	assert.Equal("card text", odd.Attachments[1].Text)
	assert.Contains(string(odd.Raw), `"value":3`, "the archived copy keeps what the types cannot hold")
	assert.Equal("ordinary", page.Messages[2].Text)
}

func TestRecordWithoutReadableIdentityIsRefused(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true,"messages":[{"ts":{"odd":true},"text":"no identity"}]}`))
	}))
	t.Cleanup(srv.Close)
	client := NewClient(srv.URL, "xoxp-test")
	client.disableRateLimits()
	var page struct {
		Messages []Message `json:"messages"`
	}
	require.ErrorContains(t, client.call(t.Context(), "conversations.history", url.Values{}, &page), "decode response")
}

func TestNextDayStartAdvancesOnEveryDay(t *testing.T) {
	t.Parallel()
	for _, zone := range []string{
		"America/Santiago", "America/Havana", "America/Asuncion", // clocks skip midnight, west of UTC
		"Asia/Beirut", "America/New_York", "UTC",
	} {
		t.Run(zone, func(t *testing.T) {
			loc, err := time.LoadLocation(zone)
			require.NoError(t, err)
			day := dayStart(2024, time.January, 1, loc)
			for date := time.Date(2024, time.January, 1, 0, 0, 0, 0, time.UTC); date.Year() < 2026; date = date.AddDate(0, 0, 1) {
				require.Equal(t, date.Format(time.DateOnly), day.Format(time.DateOnly))
				require.NotEqual(t, day.Day(), day.Add(-time.Second).Day(), "%s is not the first instant of its day", day)
				day = nextDayStart(day, loc)
			}
		})
	}
}

func TestUserKeepsReadableProfileFields(t *testing.T) {
	t.Parallel()
	var user User
	require.NoError(t, json.Unmarshal([]byte(
		`{"id":"U1","is_bot":"no","profile":{"email":"user@example.com","real_name":7,"display_name":"Sample"}}`), &user))
	assert.Equal(t, "U1", user.ID)
	assert.Equal(t, "user@example.com", user.Profile.Email)
	assert.Equal(t, "Sample", user.DisplayName())
}
