package mcp

import (
	"context"
	"errors"
	"go.kenn.io/msgvault/internal/mcp/messages"
	"log/slog"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

type catalogStoreBackend interface {
	api.MessageStore
	api.CtxMessageStore
	api.MessageIdentityStore
	api.CLIStore
	api.ContextCLIStore
	api.SourceStatusStore
	api.SourceIdentityCatalogStore
	ListVirtualAccountsContext(ctx context.Context) (map[int64][]store.VirtualAccount, error)
	AccountCatalogRevisionContext(ctx context.Context) (int64, error)
}

// catalogStore lets a test fail the daemon's virtual account
// catalog refresh while everything else reads the real archive.
type catalogStore struct {
	catalogStoreBackend

	fail atomic.Bool
}

func (s *catalogStore) ListVirtualAccountsContext(ctx context.Context) (map[int64][]store.VirtualAccount, error) {
	if s.fail.Load() {
		return nil, errors.New("synthetic catalog failure")
	}
	return s.catalogStoreBackend.ListVirtualAccountsContext(ctx)
}

func TestStaleAccountCatalogNeverRejectsConfirmedAlias(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewSQLiteTestStore(t)
	src, err := st.GetOrCreateSource("gmail", "owner@example.com")
	require.NoError(err)
	conv, err := st.EnsureConversation(t.Context(), src.ID, "thread", "")
	require.NoError(err)
	require.NoError(st.AddAccountIdentity(src.ID, "work@example.org", "manual"))
	_, err = st.PersistMessageContext(t.Context(), &store.MessagePersistData{
		Message: &store.Message{SourceID: src.ID, ConversationID: conv, SourceMessageID: "work", MessageType: "email"},
		RawMIME: []byte("X-Delivered-To: work@example.org\r\n\r\nbody"),
	})
	require.NoError(err)

	catalog := &catalogStore{catalogStoreBackend: st}
	cfg := &config.Config{}
	cfg.Data.DataDir = t.TempDir()
	router := api.NewServerWithOptions(api.ServerOptions{Config: cfg, Store: catalog, Logger: slog.New(slog.DiscardHandler)}).Router()
	daemon := httptest.NewServer(router)
	t.Cleanup(daemon.Close)
	client, err := daemonclient.New(daemonclient.Config{URL: daemon.URL, AllowInsecure: true, HTTPClient: daemon.Client()})
	require.NoError(err)
	t.Cleanup(func() { _ = client.Close() })
	adapter := daemonclient.NewEngineAdapter(client)
	h := &handlers{Handlers: messages.Handlers{Engine: adapter}}

	_, err = h.ResolveAccount(t.Context(), "work@example.org")
	require.NoError(err, "the warm catalog knows work@")
	require.NoError(st.AddAccountIdentity(src.ID, "alias@example.org", "manual"))

	workChild := func() bool {
		t.Helper()
		accounts, err := adapter.ListAccounts(t.Context())
		require.NoError(err)
		require.Len(accounts, 1)
		for _, v := range accounts[0].VirtualAccounts {
			if v.AccountAddress == "work@example.org" {
				return true
			}
		}
		return false
	}

	catalog.fail.Store(true)
	_, err = adapter.ListVirtualAccounts(t.Context())
	require.Error(err, "the stale catalog is flagged unavailable")
	assert.True(workChild(), "the last known children stay on the accounts")
	_, err = h.ResolveAccount(t.Context(), "alias@example.org")
	require.Error(err)
	assert.NotContains(err.Error(), "account not found", "a stale catalog never claims the alias is unknown")

	catalog.fail.Store(false)
	require.Eventually(func() bool {
		selection, err := h.ResolveAccount(t.Context(), "alias@example.org")
		return err == nil && selection.Scope != nil
	}, 10*time.Second, 100*time.Millisecond, "the refreshed catalog resolves the alias")
}
