package analytics

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/query/parquettest"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
)

func TestDuckDBLivePolicyRevisionRejectsUnchangedCache(t *testing.T) {
	requirements := require.New(t)

	s, openErr := store.OpenForTest(t.Context(), filepath.Join(t.TempDir(), "archive.db"))
	requirements.NoError(openErr)
	requirements.NoError(s.InitSchema())
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	source, err := s.GetOrCreateSource("beeper", "cache-policy-account")
	requirements.NoError(err)
	_, err = s.EnsureConversation(t.Context(), source.ID, "room", "Synthetic room")
	requirements.NoError(err)
	requirements.NoError(s.SetConversationPolicyOverride(t.Context(), source.ID, "room", conversationpolicy.Full))
	dir, cleanup := parquettest.Standard(t).Build()
	t.Cleanup(cleanup)
	state, err := cachepub.ReadCacheSyncState(dir)
	requirements.NoError(err)
	state.ConversationPolicyRevision, err = s.ConversationPolicyRevision(t.Context())
	requirements.NoError(err)
	parquettest.WritePolicyCacheState(t, dir, state)
	opts := query.DuckDBOptions{PolicyStore: s, ConversationPolicyRevision: s.ConversationPolicyRevision}
	for _, restricted := range []bool{false, true} {
		t.Run(map[bool]string{false: "ordinary", true: "restricted"}[restricted], func(t *testing.T) {
			requirements := require.New(t)

			var e *Engine
			if restricted {
				var raw *query.DuckDBEngine
				raw, err = query.NewArchiveDuckDBEngine(t.Context(), dir, opts)
				e = &Engine{DuckDBEngine: raw}
			} else {
				e, err = Open(t.Context(), dir, "", nil, opts)
			}
			requirements.NoError(err)
			t.Cleanup(func() { require.NoError(t, e.Close()) })
			_, err = e.QuerySQL(t.Context(), "SELECT COUNT(*) FROM messages")
			requirements.NoError(err)
			requirements.NoError(s.SetConversationPolicyOverride(t.Context(), source.ID, "room", conversationpolicy.Cold))
			for range 2 {
				_, err = e.QuerySQL(t.Context(), "SELECT COUNT(*) FROM messages")
				requirements.ErrorIs(err, cachepub.ErrCacheUnavailable)
				var unavailable *cachepub.CacheUnavailableError
				requirements.ErrorAs(err, &unavailable)
				assert.Equal(t, cachepub.CacheDrifted, unavailable.Readiness)
			}
			readers := map[string]func() error{
				"aggregate": func() error {
					_, err := e.Aggregate(t.Context(), query.ViewSenders, query.DefaultAggregateOptions())
					return err
				},
				"explore":       func() error { _, err := e.Explore(t.Context(), query.ExploreRequest{}); return err },
				"files":         func() error { _, err := e.SearchFiles(t.Context(), query.FileSearchRequest{}); return err },
				"relationships": func() error { _, err := e.Relationships(t.Context(), query.RelationshipsRequest{}); return err },
				"people":        func() error { _, err := e.SearchPeople(t.Context(), query.PersonSearchRequest{}); return err },
				"domains":       func() error { _, err := e.SearchDomains(t.Context(), query.DomainSearchRequest{}); return err },
				"pagination": func() error {
					_, err := e.SearchFastWithStats(t.Context(), search.Parse("hello"), "hello", query.MessageFilter{}, query.ViewSenders, 10, 1)
					return err
				},
			}
			for name, read := range readers {
				t.Run(name, func(t *testing.T) { require.ErrorIs(t, read(), cachepub.ErrCacheUnavailable) })
			}
			requirements.NoError(s.SetConversationPolicyOverride(t.Context(), source.ID, "room", conversationpolicy.Full))
			state.ConversationPolicyRevision, err = s.ConversationPolicyRevision(t.Context())
			requirements.NoError(err)
			parquettest.WritePolicyCacheState(t, dir, state)
		})
	}
}
