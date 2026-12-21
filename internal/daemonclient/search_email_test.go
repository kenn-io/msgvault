package daemonclient_test

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestEngineSearchFastWithStatsEmailOnChatOnlyArchive(t *testing.T) {
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("chat", "owner@example.test")
	require.NoError(t, err)
	room, err := st.EnsureConversation(t.Context(), src.ID, "room", "room")
	require.NoError(t, err)
	_, err = st.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: room, SourceMessageID: "sms", MessageType: "sms", Subject: sql.NullString{String: "hello", Valid: true}})
	require.NoError(t, err)
	srv := api.NewServerWithOptions(api.ServerOptions{
		Config: &config.Config{HomeDir: t.TempDir(), Data: config.DataConfig{DataDir: t.TempDir()}, Server: config.ServerConfig{APIKey: "key"}},
		Store:  st, Engine: query.NewEngine(st.DB(), st.IsPostgreSQL()), Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	t.Cleanup(func() { require.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context()))) })
	httpServer := httptest.NewServer(srv.Router())
	t.Cleanup(httpServer.Close)
	client, err := daemonclient.New(daemonclient.Config{URL: httpServer.URL, APIKey: "key", AllowInsecure: true, HTTPClient: httpServer.Client()})
	require.NoError(t, err)
	engine := daemonclient.NewEngineAdapter(client)
	for _, text := range []string{"hello", ""} {
		for _, typ := range []string{"email", "sms"} {
			t.Run(text+"/"+typ, func(t *testing.T) {
				q := search.Parse(text)
				filter := query.MessageFilter{MessageType: typ}
				result, err := engine.SearchFastWithStats(t.Context(), q, text, filter, query.ViewSenders, 10, 0)
				require.NoError(t, err)
				want := int64(0)
				if typ == "sms" {
					want = 1
				}
				assert.Equal(t, want, result.TotalCount)
				require.NotNil(t, result.Stats)
				assert.Equal(t, want, result.Stats.MessageCount)
				assert.Len(t, result.Messages, int(want))
				assert.Empty(t, q.MessageTypes)
				count, err := engine.SearchFastCount(t.Context(), q, filter)
				require.NoError(t, err)
				assert.Equal(t, want, count)
			})
		}
	}
	_, err = engine.SearchFastWithStats(t.Context(), search.Parse("message_type:email"), "message_type:email", query.MessageFilter{}, query.ViewNoStats, 10, 0)
	require.Error(t, err)
	var apiErr *daemonclient.APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, "unknown_message_type", apiErr.Code)
}
