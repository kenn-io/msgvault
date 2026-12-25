package daemonclient_test

import (
	"log/slog"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/querytest"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestMessageNotFoundThroughDaemon(t *testing.T) {
	checks := assert.New(t)
	must := require.New(t)
	f := storetest.New(t)
	direct := query.NewEngine(f.Store.DB(), f.Store.IsPostgreSQL())
	t.Cleanup(func() { checks.NoError(direct.Close()) })
	const missingID = 999999

	stored, err := f.Store.GetMessageContext(t.Context(), missingID)
	must.ErrorIs(err, store.ErrMessageNotFound)
	checks.Nil(stored)
	detail, err := direct.GetMessage(t.Context(), missingID)
	must.NoError(err)
	checks.Nil(detail)

	for _, withEngine := range []bool{false, true} {
		t.Run(map[bool]string{false: "store", true: "engine"}[withEngine], func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			var engine query.Engine
			if withEngine {
				engine = direct
			}
			client := newMessageClient(t, f.Store, engine)

			stored, err := client.GetMessageContext(t.Context(), missingID)
			require.ErrorIs(err, store.ErrMessageNotFound)
			assert.Nil(stored)
			detail, err := daemonclient.NewEngineAdapter(client).GetMessage(t.Context(), missingID)
			require.NoError(err)
			assert.Nil(detail)
		})
	}
}

func TestMessageRecipientsThroughDaemon(t *testing.T) {
	f := storetest.New(t)
	id := f.CreateMessage("named-recipients")
	want := []query.Address{{Email: "bob@example.org", Name: "Diaz, Bob"}, {Email: "carol@example.org", Name: "Carol"}, {Email: "dan@example.org", Name: "Dan"}}
	for i, role := range []string{"to", "cc", "bcc"} {
		addr := want[i]
		participant := f.EnsureParticipant(addr.Email, addr.Name, "example.org")
		require.NoError(t, f.Store.ReplaceMessageRecipients(id, role, []int64{participant}, []string{addr.Name}))
	}
	direct := query.NewEngine(f.Store.DB(), f.Store.IsPostgreSQL())
	t.Cleanup(func() { assert.NoError(t, direct.Close()) })
	client := newMessageClient(t, f.Store, direct)
	engine := daemonclient.NewEngineAdapter(client)
	list, err := engine.ListMessages(t.Context(), query.MessageFilter{})
	require.NoError(t, err)
	require.Len(t, list, 1)
	detail, err := engine.GetMessage(t.Context(), id)
	require.NoError(t, err)
	require.NotNil(t, detail)
	for i, addresses := range [][]query.Address{list[0].To, list[0].Cc, list[0].Bcc} {
		assert.Equal(t, []query.Address{want[i]}, addresses)
	}
	for i, addresses := range [][]query.Address{detail.To, detail.Cc, detail.Bcc} {
		assert.Equal(t, []query.Address{want[i]}, addresses)
	}
}

func newMessageClient(t *testing.T, st api.MessageStore, engine query.Engine) *daemonclient.Client {
	t.Helper()
	server := httptest.NewServer(api.NewServerWithOptions(api.ServerOptions{Config: &config.Config{}, Store: st, Engine: engine, Logger: slog.New(slog.DiscardHandler)}).Router())
	t.Cleanup(server.Close)
	client, err := daemonclient.New(daemonclient.Config{URL: server.URL, AllowInsecure: true, HTTPClient: server.Client()})
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, client.Close()) })
	return client
}

func TestChatSenderThroughDaemon(t *testing.T) {
	f := storetest.New(t)
	direct := &querytest.MockEngine{Messages: map[int64]*query.MessageDetail{42: {ID: 42, SourceID: f.Source.ID, MessageType: "beeper", SourceConversationID: "signal-chat", From: []query.Address{{Name: "Bo Park"}}}},
		ListResults: []query.MessageSummary{{ID: 42, SourceID: f.Source.ID, MessageType: "beeper", FromName: "Bo Park"}}}
	engine := daemonclient.NewEngineAdapter(newMessageClient(t, f.Store, direct))
	d, err := engine.GetMessage(t.Context(), 42)
	require.NoError(t, err)
	require.NotNil(t, d)
	assert.Equal(t, []query.Address{{Name: "Bo Park"}}, d.From)
	assert.Equal(t, "signal-chat", d.SourceConversationID)
	list, err := engine.ListMessages(t.Context(), query.MessageFilter{})
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Empty(t, list[0].FromEmail)
	assert.Equal(t, "Bo Park", list[0].FromName)
}
