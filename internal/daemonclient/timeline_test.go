package daemonclient

import (
	"encoding/json/jsontext"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/timeline"
)

func TestClientTimelineQueryAndDecoding(t *testing.T) {
	t.Parallel()

	var lastQuery string
	const largeID = "9007199254740993"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/timeline", r.URL.Path)
		lastQuery = r.URL.RawQuery
		if r.URL.Query().Get("with") == "Alice" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":"ambiguous_reference","message":"Choose a person","candidates":[{"person_id":7,"display_name":"Alice North","address":"alice@example.test"}]}`))
			return
		}
		if r.URL.Query().Get("format") == "markdown" {
			w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
			_, _ = w.Write([]byte("# Timeline 2026-10-22\n"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"mode":"anchor","history":[{"kind":"message","anchor_ref":"msg:` + largeID + `","open":[{"tool":"get_message","args":{"id":` + largeID + `}}]}]}`))
	}))
	defer srv.Close()

	client, err := New(Config{URL: srv.URL, AllowInsecure: true})
	require.NoError(t, err)

	t.Run("markdown default and explicit zero before/after", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		res, md, err := client.Timeline(t.Context(), timeline.Request{
			Around:    "msg:42",
			Before:    0,
			BeforeSet: true,
			After:     0,
			AfterSet:  true,
		})
		require.NoError(err)
		assert.Nil(res)
		assert.Equal("# Timeline 2026-10-22\n", md)
		assert.Contains(lastQuery, "before=0")
		assert.Contains(lastQuery, "after=0")
		assert.Contains(lastQuery, "format=markdown")
	})

	t.Run("json decoding preserves 64-bit integer open args", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		res, md, err := client.Timeline(t.Context(), timeline.Request{
			Around: "msg:" + largeID,
			Format: "json",
		})
		require.NoError(err)
		assert.Empty(md)
		require.NotNil(res)
		require.Len(res.History, 1)
		require.Len(res.History[0].Open, 1)
		num, ok := res.History[0].Open[0].Args["id"].(jsontext.Value)
		require.True(ok, "expected jsontext.Value, got %T", res.History[0].Open[0].Args["id"])
		assert.Equal(largeID, string(num))
	})

	t.Run("409 ambiguity decodes to ErrAmbiguousReference", func(t *testing.T) {
		require, assert := require.New(t), assert.New(t)
		_, _, err := client.Timeline(t.Context(), timeline.Request{With: "Alice"})
		require.Error(err)
		var ambiguous *timeline.ErrAmbiguousReference
		require.ErrorAs(err, &ambiguous)
		require.Len(ambiguous.Candidates, 1)
		assert.Equal(int64(7), ambiguous.Candidates[0].PersonID)
		assert.Equal("Alice North", ambiguous.Candidates[0].DisplayName)
	})
}
