package messages

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/mcp/mcptest"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/querydialect"
	"go.kenn.io/msgvault/internal/query/querytest"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestSearchMetadataFindsMailByReceivingAccount(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	require.NoError(f.Store.AddAccountIdentity(f.Source.ID, "work@example.org", "manual"))
	forwarded := f.NewMessage().WithSourceMessageID("forwarded").WithSubject("forwarded").Create(t, f.Store)
	require.NoError(f.Store.UpsertMessageRaw(forwarded, []byte("X-Delivered-To: work@example.org\r\nTo: list@example.com\r\n\r\nbody")))
	f.NewMessage().WithSourceMessageID("other").WithSubject("other").Create(t, f.Store)

	engine := query.NewSQLiteEngine(f.Store.DB())
	if f.Store.IsPostgreSQL() {
		engine = query.NewEngineWithDialect(f.Store.DB(), querydialect.PostgreSQL{})
	}
	resp := mcptest.RunTool[mcptest.PaginatedSearchMessages](t, "search_metadata", newTestHandlers(engine).SearchMetadata,
		map[string]any{"query": "received:work@example.org"})
	require.Len(resp.Data, 1)
	assert.Equal(forwarded, resp.Data[0].ID)
}

func TestAccountArgumentSelectsVirtualAccounts(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	require.NoError(f.Store.AddAccountIdentity(f.Source.ID, "work@example.org", "manual"))
	forwarded := f.NewMessage().WithSourceMessageID("forwarded").WithSubject("invoice").Create(t, f.Store)
	require.NoError(f.Store.UpsertMessageRaw(forwarded, []byte("X-Delivered-To: work@example.org\r\n\r\nbody")))
	conflict := f.NewMessage().WithSourceMessageID("conflict").WithSubject("invoice").Create(t, f.Store)
	require.NoError(f.Store.AddAccountIdentity(f.Source.ID, "other@example.org", "manual"))
	require.NoError(f.Store.UpsertMessageRaw(conflict, []byte("X-Original-To: work@example.org, other@example.org\r\n\r\nbody")))

	engine := query.NewSQLiteEngine(f.Store.DB())
	if f.Store.IsPostgreSQL() {
		engine = query.NewEngineWithDialect(f.Store.DB(), querydialect.PostgreSQL{})
	}
	h := newTestHandlers(engine)
	ids := func(account string) []int64 {
		resp := mcptest.RunTool[mcptest.PaginatedSearchMessages](t, "search_metadata", h.SearchMetadata,
			map[string]any{"query": "subject:invoice", "account": account})
		out := make([]int64, 0, len(resp.Data))
		for _, row := range resp.Data {
			out = append(out, row.ID)
		}
		return out
	}
	assert.Equal([]int64{forwarded}, ids(store.VirtualIdentityKey(f.Source.ID, "work@example.org")))
	assert.Equal([]int64{conflict}, ids(store.VirtualUnattributedKey(f.Source.ID)))
	assert.Equal([]int64{forwarded}, ids("work@example.org"), "an exact address selects its account on every source")
	_, err := h.ResolveAccount(t.Context(), "wrok@example.org")
	require.ErrorContains(err, "account not found", "a mistyped address keeps the old error")
	assert.ElementsMatch([]int64{forwarded, conflict}, ids(f.Source.Identifier), "a source identifier keeps its old meaning")

	stats := mcptest.RunTool[GetStatsResponse](t, "get_stats", h.GetStats, map[string]any{})
	require.Len(stats.Accounts, 1)
	keys := make([]string, 0, len(stats.Accounts[0].VirtualAccounts))
	for _, v := range stats.Accounts[0].VirtualAccounts {
		keys = append(keys, v.Key)
	}
	assert.Contains(keys, store.VirtualIdentityKey(f.Source.ID, "work@example.org"))
	assert.Contains(keys, store.VirtualUnattributedKey(f.Source.ID))
}

func TestForwardedAccountResolvesAddressesAndKeys(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	engine := &querytest.MockEngine{
		Accounts:        []query.AccountInfo{{ID: 1, Identifier: "alice@example.com"}},
		VirtualAccounts: map[int64][]store.VirtualAccount{1: {{SourceID: 1, AccountAddress: "work@example.org"}}},
	}
	h := &Handlers{Engine: engine}
	source := int64(1)
	for account, want := range map[string]struct {
		name   string
		scopes []search.AccountScope
	}{
		"alice@example.com": {name: "alice@example.com"},
		"work@example.org":  {scopes: []search.AccountScope{{Addresses: []string{"work@example.org"}}}},
		store.VirtualIdentityKey(1, "work@example.org"): {scopes: []search.AccountScope{{SourceID: &source, Addresses: []string{"work@example.org"}}}},
	} {
		name, scopes, err := h.resolveForwardedAccount(t.Context(), account)
		require.NoError(err, account)
		assert.Equal(want.name, name, account)
		assert.Equal(want.scopes, scopes, account)
	}
}

func TestAccountSelectionIntersectsQueryAccounts(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	selection := AccountSelection{Scope: &search.AccountScope{Addresses: []string{"work@example.org"}}}
	q := search.Parse("invoice account:work@example.org account:other@example.org")
	require.NoError(selection.ApplyToQuery(q))
	assert.Equal([]string{"work@example.org"}, q.AccountAddrs)
	require.ErrorIs(selection.ApplyToQuery(search.Parse("invoice account:other@example.org")), errAccountSelectionConflict)

	q = search.Parse("invoice received:work@example.org received:other@example.org")
	require.NoError(selection.ApplyToQuery(q))
	assert.Equal([]string{"work@example.org"}, q.ReceivedAddrs)
	require.ErrorIs(selection.ApplyToQuery(search.Parse("received:other@example.org")), errAccountSelectionConflict)

	source := int64(1)
	unattributed := AccountSelection{SourceID: &source, Scope: &search.AccountScope{SourceID: &source, Unattributed: true}}
	for _, text := range []string{"account:work@example.org", "received:work@example.org"} {
		assert.ErrorIs(unattributed.ApplyToQuery(search.Parse(text)), errAccountSelectionConflict,
			"unattributed mail has no address for %s to match", text)
	}
}

func TestResolveAccountIgnoresSourceLetterCase(t *testing.T) {
	require := require.New(t)
	h := &Handlers{Engine: &querytest.MockEngine{
		Accounts: []query.AccountInfo{{ID: 1, Identifier: "alice@example.com", SourceType: "gmail"}},
	}}
	for _, account := range []string{"alice@example.com", "Alice@Example.com"} {
		selection, err := h.ResolveAccount(t.Context(), account)
		require.NoError(err, account)
		require.NotNil(selection.SourceID, account)
		assert.Equal(t, int64(1), *selection.SourceID, account)
		assert.Nil(t, selection.Scope, "%s selects the whole source", account)
	}
}

// unavailableCatalogEngine reports the virtual account catalog unavailable,
// while its account list still carries the daemon's last known children.
type unavailableCatalogEngine struct {
	*querytest.MockEngine
}

func (unavailableCatalogEngine) ListVirtualAccounts(context.Context) (map[int64][]store.VirtualAccount, error) {
	return nil, errors.New("virtual account catalog unavailable")
}

func TestGetStatsKeepsLastKnownVirtualAccounts(t *testing.T) {
	known := []store.VirtualAccount{{Key: store.VirtualIdentityKey(1, "work@example.org"), SourceID: 1, AccountAddress: "work@example.org"}}
	h := &Handlers{Engine: unavailableCatalogEngine{MockEngine: &querytest.MockEngine{
		Accounts: []query.AccountInfo{{ID: 1, Identifier: "alice@example.com", VirtualAccounts: known}},
	}}}
	resp := mcptest.RunTool[GetStatsResponse](t, ToolGetStats, h.GetStats, map[string]any{})
	require.Len(t, resp.Accounts, 1)
	assert.Equal(t, known, resp.Accounts[0].VirtualAccounts)
}

func TestForwardedAccountKeepsDaemonNameResolution(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	h := &Handlers{Engine: &querytest.MockEngine{
		Accounts: []query.AccountInfo{{ID: 1, Identifier: "alice@example.com", DisplayName: "Work Inbox", SourceType: "gmail"}},
	}}
	// The daemon resolves display names and account families; MCP passes a
	// name it cannot place through unchanged.
	name, scopes, err := h.resolveForwardedAccount(t.Context(), "Work Inbox")
	require.NoError(err)
	assert.Equal("Work Inbox", name)
	assert.Empty(scopes)

	_, _, err = h.resolveForwardedAccount(t.Context(), store.VirtualIdentityKey(9, "x@example.org"))
	require.Error(err, "an unknown virtual account key is rejected before the daemon")
	assert.Contains(err.Error(), "account not found")
}

func TestAccountNamedBySourceDisplayNameSelectsTheSource(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	// An IMAP source's identifier is its connection URL, and its display
	// name is the mailbox address, which is also a confirmed identity.
	imap := query.AccountInfo{ID: 1, Identifier: "imaps://me%40example.com@imap.example.com:993", DisplayName: "me@example.com", SourceType: "imap"}
	engine := &querytest.MockEngine{
		Accounts: []query.AccountInfo{imap},
		VirtualAccounts: map[int64][]store.VirtualAccount{1: {
			{Key: store.VirtualIdentityKey(1, "me@example.com"), SourceID: 1, AccountAddress: "me@example.com"},
		}},
	}
	h := &Handlers{Engine: engine}

	name, scopes, err := h.resolveForwardedAccount(t.Context(), "Me@Example.com")
	require.NoError(err)
	assert.Equal("Me@Example.com", name, "the daemon resolves a source name itself")
	assert.Empty(scopes, "a source name never becomes an address scope")

	selection, err := h.ResolveAccount(t.Context(), "me@example.com")
	require.NoError(err)
	require.NotNil(selection.SourceID)
	assert.Equal(int64(1), *selection.SourceID)
	assert.Nil(selection.Scope, "the whole source, not the address on every source")

	engine.Accounts = append(engine.Accounts, query.AccountInfo{ID: 2, Identifier: "imaps://other@imap.example.com:993", DisplayName: "me@example.com", SourceType: "imap"})
	_, _, err = h.resolveForwardedAccount(t.Context(), "me@example.com")
	require.ErrorContains(err, "source_id")
	_, err = h.ResolveAccount(t.Context(), "me@example.com")
	require.Error(err)
	assert.Contains(err.Error(), "matches multiple sources")
}

func TestAccountSharedByImports(t *testing.T) {
	h := &Handlers{Engine: &querytest.MockEngine{Accounts: []query.AccountInfo{
		{ID: 3, Identifier: "me@example.com", SourceType: "takeout"},
		{ID: 7, Identifier: "me@example.com", SourceType: "gmail"},
	}}}
	r := mcptest.RunToolExpectError(t, ToolSearchMessages, h.SearchMessages, map[string]any{"query": "plan", "account": "me@example.com"})
	assert.Contains(t, mcptest.ResultText(t, r), "takeout (ID 3)")
	assert.Contains(t, mcptest.ResultText(t, r), "gmail (ID 7)")
}
