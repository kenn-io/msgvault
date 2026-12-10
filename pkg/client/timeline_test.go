package client_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/pkg/client"
	"go.kenn.io/msgvault/pkg/client/generated"
)

func TestClientGetTimelineJSONAndMarkdown(t *testing.T) {
	t.Parallel()
	const largeID = "9007199254740993"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/timeline", r.URL.Path)
		if r.URL.Query().Get("format") == "markdown" {
			w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
			_, _ = w.Write([]byte("# Timeline 2026-10-22 (UTC)\n\n## 2026-10-22\n- 14:00 [email] Alice — Ready (msg:1)\n"))
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = w.Write([]byte(`{
			"mode": "day",
			"timezone": "UTC",
			"timezone_is_default": true,
			"window": {"from": "2026-10-22", "to": "2026-10-22"},
			"now": "2026-10-22T15:00:00Z",
			"days": [{
				"date": "2026-10-22",
				"bursts": [{
					"kind": "burst",
					"ref": "conv:7",
					"anchor_ref": "msg:` + largeID + `",
					"time": "2026-10-22T14:00:00Z",
					"open": [
						{"tool": "get_message", "args": {"id": ` + largeID + `}},
						{"tool": "get_meeting_record", "args": {"ref": "evt:42"}}
					]
				}]
			}]
		}`))
	}))
	defer srv.Close()

	c, err := client.New(srv.URL)
	require.NoError(t, err)

	t.Run("GetTimeline and GetTimelineWithResponse decode JSON scalar and 64-bit open args", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		date := "2026-10-22"
		opts := &generated.GetTimelineRequestOptions{Query: &generated.GetTimelineQuery{Date: &date}}

		out, err := c.GetTimeline(t.Context(), opts)
		require.NoError(err)
		require.NotNil(out.Timeline)
		assert.Empty(out.Markdown)
		require.Len(out.Timeline.Days, 1)
		day := out.Timeline.Days[0]
		require.Len(day.Bursts, 1)
		open := day.Bursts[0].Open
		require.Len(open, 2)
		assert.Equal(largeID, string(open[0].Args["id"]))
		assert.Equal(`"evt:42"`, string(open[1].Args["ref"]))

		resp, err := c.GetTimelineWithResponse(t.Context(), opts)
		require.NoError(err)
		assert.Equal(http.StatusOK, resp.StatusCode)
		require.NotNil(resp.JSON200)
		assert.Empty(resp.Markdown)
		assert.Equal(largeID, string(resp.JSON200.Days[0].Bursts[0].Open[0].Args["id"]))
	})

	t.Run("GetTimeline and GetTimelineWithResponse return Markdown without JSON decode error", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		format := "markdown"
		opts := &generated.GetTimelineRequestOptions{Query: &generated.GetTimelineQuery{Format: &format}}

		out, err := c.GetTimeline(t.Context(), opts)
		require.NoError(err)
		assert.Nil(out.Timeline)
		assert.Contains(out.Markdown, "# Timeline 2026-10-22")

		resp, err := c.GetTimelineWithResponse(t.Context(), opts)
		require.NoError(err)
		assert.Equal(http.StatusOK, resp.StatusCode)
		assert.Nil(resp.JSON200)
		assert.Contains(resp.Markdown, "# Timeline 2026-10-22")
	})
}
