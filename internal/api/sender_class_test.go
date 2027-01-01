package api_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/senderclass"
	"go.kenn.io/msgvault/internal/sourcescope"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/hybrid"
)

func TestSenderClassHidesRelationshipFromIncomingRestrictedReads(t *testing.T) {
	requirements := require.New(t)
	f := storetest.New(t)
	owner := f.EnsureParticipant("owner@example.test", "Owner", "example.test")
	sender := f.EnsureParticipant("sender@example.test", "Sender", "example.test")
	sent := f.NewMessage().WithSentAt(time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)).Build()
	other, err := f.Store.GetOrCreateSource("gmail", "other@example.test")
	requirements.NoError(err)
	sent.SourceID = other.ID
	sent.ConversationID, err = f.Store.EnsureConversation(t.Context(), other.ID, "sent", "Sent")
	requirements.NoError(err)
	sent.IsFromMe = true
	sent.IsSent = sql.NullBool{Bool: true, Valid: true}
	sent.SenderID = sql.NullInt64{Int64: owner, Valid: true}
	_, err = f.Store.PersistMessage(&store.MessagePersistData{
		Message: sent,
		Recipients: []store.RecipientSet{
			{Type: "from", ParticipantIDs: []int64{owner}, EmailAddresses: []string{"owner@example.test"}},
			{Type: "to", ParticipantIDs: []int64{sender}, EmailAddresses: []string{"sender@example.test"}},
		},
	})
	requirements.NoError(err)
	incoming := f.NewMessage().Build()
	incoming.SenderID = sql.NullInt64{Int64: sender, Valid: true}
	id, err := f.Store.PersistMessage(&store.MessagePersistData{
		Message:    incoming,
		Recipients: []store.RecipientSet{{Type: "from", ParticipantIDs: []int64{sender}, EmailAddresses: []string{"sender@example.test"}}},
	})
	requirements.NoError(err)
	srv := api.NewServerWithOptions(api.ServerOptions{Config: &config.Config{Data: config.DataConfig{DataDir: t.TempDir()}}, Store: f.Store, Logger: slog.New(slog.DiscardHandler)})
	read := func(ctx context.Context) senderclass.Readout {
		rows := []api.MessageSummary{{ID: id, FromEmail: "sender@example.test", SourceID: f.Source.ID, MessageType: "email"}}
		api.SummarySendersForTest(srv, ctx, rows)
		return rows[0].Readout
	}
	assert.Equal(t, senderclass.RelationshipKnown, read(t.Context()).SenderRelationship)
	assert.Equal(t, senderclass.RelationshipNone, read(sourcescope.WithSourceIDs(t.Context(), []int64{f.Source.ID})).SenderRelationship)
	restricted := sourcescope.WithIncomingSenders(sourcescope.WithSourceIDs(t.Context(), []int64{f.Source.ID, other.ID}), map[int64][]string{f.Source.ID: {"sender@example.test"}})
	assert.Equal(t, senderclass.UnavailableReadout(), read(restricted),
		"an incoming-sender grant cannot learn about outgoing mail it cannot read")
}

func TestSenderClassRows(t *testing.T) {
	f := storetest.New(t)
	cfg := &config.Config{Data: config.DataConfig{DataDir: t.TempDir()}}
	cfg.SenderAuth.Sources = []config.SenderAuthSource{{SourceID: f.Source.ID, TrustedAuthservIDs: []string{"mx.example.test"}}}
	engine := query.NewEngine(f.Store.DB(), f.Store.IsPostgreSQL())
	t.Cleanup(func() { require.NoError(t, engine.Close()) })
	vc := vector.Config{Embeddings: vector.EmbeddingsConfig{Model: "fake", Dimension: 4}}
	fp := vc.GenerationFingerprint()
	backend, embedder, addHit := api.SenderBackendForTest(fp)
	search := hybrid.NewEngine(backend, nil, embedder, hybrid.Config{ExpectedFingerprint: fp, RRFK: 60, KPerSignal: 10})
	srv := api.NewServerWithOptions(api.ServerOptions{VectorCfg: vc, Backend: backend, HybridEngine: search, Config: cfg, Store: f.Store, Engine: engine, Logger: slog.New(slog.DiscardHandler)})
	t.Cleanup(func() { require.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context()))) })
	type row struct {
		senderclass.Readout

		ID   int64           `json:"id"`
		Auth json.RawMessage `json:"sender_auth"`
	}
	get := func(t *testing.T, path string, out any) {
		t.Helper()
		w := httptest.NewRecorder()
		srv.Router().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/"+path, nil))
		require.Equal(t, 200, w.Code, w.Body.String())
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), out))
	}
	want := map[int64]row{}
	var anchor, seed int64
	for _, tc := range []struct {
		address, dmarc string
		class          senderclass.Class
	}{
		{"contact@example.test", "pass", senderclass.Contact},
		{"contact@example.test", "fail", senderclass.Unverified},
		{"owner@example.test", "pass", senderclass.Self},
	} {
		pid := f.EnsureParticipant(tc.address, "Sender", "example.test")
		m := f.NewMessage().WithSubject("glacier").Build()
		m.IsFromMe = tc.class == senderclass.Self
		m.SenderID = sql.NullInt64{Int64: pid, Valid: true}
		id, err := f.Store.PersistMessage(&store.MessagePersistData{Message: m, Recipients: []store.RecipientSet{{Type: "from", ParticipantIDs: []int64{pid}, EmailAddresses: []string{tc.address}}}})
		require.NoError(t, err)
		require.NoError(t, f.Store.UpsertMessageRaw(id, []byte("From: "+tc.address+"\r\nAuthentication-Results: mx.example.test; dmarc="+tc.dmarc+" header.from=example.test\r\n\r\nglacier")))
		require.NoError(t, f.Store.UpsertMessageBody(id, sql.NullString{String: "glacier", Valid: true}, sql.NullString{}))
		require.NoError(t, f.Store.UpsertFTSContext(t.Context(), id, "glacier", "glacier", tc.address, "", ""))
		if tc.class == senderclass.Contact {
			_, _, err = f.Store.CreatePersonFromParticipant(pid)
			require.NoError(t, err)
		}
		var detail row
		get(t, fmt.Sprintf("messages/%d", id), &detail)
		require.Equal(t, tc.class, detail.SenderClass)
		require.NotEmpty(t, detail.Auth)
		if tc.dmarc == "fail" {
			anchor = id
			require.Equal(t, senderclass.RelationshipContact, detail.SenderRelationship)
		}
		want[id] = detail
		if tc.class == senderclass.Self {
			seed = id
		}
		addHit(id)
	}
	check := func(t *testing.T, path string) {
		t.Helper()
		var page struct{ Messages, Results []row }
		get(t, path, &page)
		rows := slices.Concat(page.Messages, page.Results)
		assert.ElementsMatch(t, slices.Collect(maps.Values(want)), rows, path)
	}
	for _, path := range []string{
		"messages", "messages/filter", "search?q=glacier&mode=vector", "search?q=glacier", "search/fast?q=glacier",
		"search/deep?q=glacier", "search/domains?domains=example.test", "cli/search?q=glacier",
		fmt.Sprintf("cli/message/thread?id=%d", anchor),
		fmt.Sprintf("conversations/%d?anchor=%d", f.ConvID, anchor),
	} {
		t.Run(path, func(t *testing.T) { check(t, path) })
	}
	for _, path := range []string{"cli/search?q=glacier", "search/fast?q=glacier", "search/deep?q=glacier&scope=body"} {
		t.Run(path+" grouped", func(t *testing.T) {
			var page struct {
				Conversations []struct{ Message row }
			}
			get(t, path+"&group_by=conversation", &page)
			require.Len(t, page.Conversations, 1)
			got := page.Conversations[0].Message
			require.Contains(t, want, got.ID)
			assert.Equal(t, want[got.ID], got)
		})
	}
	// Similar search excludes the seed from its results.
	delete(want, seed)
	check(t, fmt.Sprintf("search/similar?message_id=%d", seed))
	// The PostgreSQL engine does not implement the text routes.
	if f.Store.IsPostgreSQL() {
		return
	}
	source, err := f.Store.GetOrCreateSource("imessage", "owner@example.test")
	require.NoError(t, err)
	conv, err := f.Store.EnsureConversation(t.Context(), source.ID, "chat", "Chat")
	require.NoError(t, err)
	const address = "contact@example.test"
	pid := f.EnsureParticipant(address, "Sender", "example.test")
	msg := f.NewMessage().WithSnippet("glacier").Build()
	msg.SourceID, msg.ConversationID, msg.MessageType = source.ID, conv, "imessage"
	msg.SenderID = sql.NullInt64{Int64: pid, Valid: true}
	id, err := f.Store.PersistMessage(&store.MessagePersistData{
		Message:    msg,
		Recipients: []store.RecipientSet{{Type: "from", ParticipantIDs: []int64{pid}, EmailAddresses: []string{address}}},
	})
	require.NoError(t, err)
	require.NoError(t, f.Store.UpsertFTSContext(t.Context(), id, "", "glacier", address, "", ""))
	for _, path := range []string{"text/search?q=glacier", fmt.Sprintf("text/conversations/%d/messages", conv)} {
		var page struct{ Messages []row }
		get(t, path, &page)
		require.Len(t, page.Messages, 1, path)
		got := page.Messages[0]
		assert.Empty(t, got.Auth)
		assert.Equal(t, senderclass.ReadoutFor(false, senderclass.AuthNone, senderclass.RelationshipContact), got.Readout)
	}
}
