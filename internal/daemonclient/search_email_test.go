package daemonclient_test

import (
	"context"
	"database/sql"
	"fmt"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/hybrid"
	"go.kenn.io/msgvault/internal/vector/sqlitevec"
	"io"
	"log/slog"
	"net/http/httptest"
	"path/filepath"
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

func TestEngineSearchEmailValidationAcrossModes(t *testing.T) {
	for _, both := range []bool{false, true} {
		t.Run(fmt.Sprint(both), func(t *testing.T) {
			mainPath := filepath.Join(t.TempDir(), "archive.db")
			st := testutil.NewSQLiteTestStoreAt(t, mainPath)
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
			_, err = st.RebuildFTSContext(t.Context(), nil)
			require.NoError(t, err)
			backend, err := sqlitevec.Open(t.Context(), sqlitevec.Options{Path: filepath.Join(t.TempDir(), "vectors.db"), Dimension: 2, MainDB: st.DB(), MainPath: mainPath, PolicyStore: st})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, backend.Close()) })
			gen, err := backend.CreateGeneration(t.Context(), "test", 2, "test:2")
			require.NoError(t, err)
			require.NoError(t, backend.ActivateGeneration(t.Context(), gen, true))
			srv.SetVectorFeatures(hybrid.NewEngine(backend, st.DB(), emailSearchEmbedder{}, hybrid.Config{ExpectedFingerprint: "test:2", RRFK: 60, KPerSignal: 10}), nil, backend, vector.Config{})
			t.Cleanup(func() { require.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context()))) })
			httpServer := httptest.NewServer(srv.Router())
			t.Cleanup(httpServer.Close)
			client, err := daemonclient.New(daemonclient.Config{URL: httpServer.URL, APIKey: "key", AllowInsecure: true, HTTPClient: httpServer.Client()})
			require.NoError(t, err)
			engine := daemonclient.NewEngineAdapter(client)

			if both {
				for _, typ := range []string{"email", "whatsapp"} {
					_, err := st.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: room, SourceMessageID: typ, MessageType: typ, Subject: sql.NullString{String: "meeting notes", Valid: true}})
					require.NoError(t, err)
				}
			}
			_, err = st.RebuildFTSContext(t.Context(), nil)
			require.NoError(t, err)
			for _, mode := range []string{"fast", "deep", "semantic"} {
				t.Run(mode, func(t *testing.T) {
					text := "message_type:whatsapp meeting notes"
					filter := query.MessageFilter{MessageType: "email"}
					var err error
					switch mode {
					case "fast":
						var result *query.SearchFastResult
						result, err = engine.SearchFastWithStats(t.Context(), search.Parse(text), text, filter, query.ViewNoStats, 10, 0)
						if err == nil {
							assert.Empty(t, result.Messages)
						}
					case "deep":
						var result *query.SearchFastResult
						result, err = engine.SearchDeepWithStats(t.Context(), search.Parse(text), filter, 10, 0)
						if err == nil {
							assert.Empty(t, result.Messages)
						}
					case "semantic":
						var result *query.SemanticMessageSearchResult
						result, err = engine.SearchSemanticMessages(t.Context(), query.SemanticMessageSearchRequest{Query: text, Filter: filter})
						if err == nil {
							assert.Empty(t, result.Messages)
						}
					}
					if both {
						require.NoError(t, err)
					} else {
						var apiErr *daemonclient.APIError
						require.ErrorAs(t, err, &apiErr)
						assert.Equal(t, "unknown_message_type", apiErr.Code)
					}
				})
			}
			if !both {
				for _, view := range []string{"", "email"} {
					_, err := engine.SearchSemanticMessages(t.Context(), query.SemanticMessageSearchRequest{Query: "message_type:email meeting notes", Filter: query.MessageFilter{MessageType: view}})
					var apiErr *daemonclient.APIError
					require.ErrorAs(t, err, &apiErr)
					assert.Equal(t, "unknown_message_type", apiErr.Code)
				}
				result, err := engine.SearchSemanticMessages(t.Context(), query.SemanticMessageSearchRequest{Query: "meeting notes", Filter: query.MessageFilter{MessageType: "email"}})
				require.NoError(t, err)
				assert.Empty(t, result.Messages)
			}
		})
	}
}

type emailSearchEmbedder struct{}

func (emailSearchEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	result := make([][]float32, len(texts))
	for i := range result {
		result[i] = []float32{1, 0}
	}
	return result, nil
}
