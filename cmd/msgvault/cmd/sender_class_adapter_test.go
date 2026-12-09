package cmd

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/senderclass"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestMessageSenderClassUsesProductionStoreAPIAdapter(t *testing.T) {
	requirements := require.New(t)
	f := storetest.New(t)
	ownerID := f.EnsureParticipant("owner@example.test", "Owner", "example.test")
	participantID := f.EnsureParticipant("sender@example.test", "Sender", "example.test")
	sent := f.NewMessage().WithSentAt(time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)).Build()
	sent.SenderID = sql.NullInt64{Int64: ownerID, Valid: true}
	sent.IsSent = sql.NullBool{Bool: true, Valid: true}
	sent.IsFromMe = true
	_, err := f.Store.PersistMessage(&store.MessagePersistData{
		Message: sent,
		Recipients: []store.RecipientSet{
			{Type: "from", ParticipantIDs: []int64{ownerID}, EmailAddresses: []string{"owner@example.test"}},
			{Type: "to", ParticipantIDs: []int64{participantID}, EmailAddresses: []string{"sender@example.test"}},
		},
	})
	requirements.NoError(err)
	messageID, err := f.Store.PersistMessage(&store.MessagePersistData{
		Message: f.NewMessage().Build(),
		Recipients: []store.RecipientSet{{
			Type: "from", ParticipantIDs: []int64{participantID}, EmailAddresses: []string{"sender@example.test"},
		}},
	})
	requirements.NoError(err)

	cfg := &config.Config{
		HomeDir: t.TempDir(),
		Data:    config.DataConfig{DataDir: t.TempDir()},
		Server:  config.ServerConfig{APIKey: "owner"},
	}
	srv := api.NewServerWithOptions(api.ServerOptions{
		Config: cfg, Store: &storeAPIAdapter{store: f.Store}, Logger: slog.New(slog.DiscardHandler),
	})
	// Cleanup runs after t.Context() is canceled.
	t.Cleanup(func() { requirements.NoError(srv.Shutdown(context.WithoutCancel(t.Context()))) })

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, fmt.Sprintf("/api/v1/messages/%d", messageID), nil)
	req.Header.Set("Authorization", "Bearer owner")
	response := httptest.NewRecorder()
	srv.Router().ServeHTTP(response, req)
	requirements.Equal(http.StatusOK, response.Code, response.Body.String())
	var detail api.MessageDetail
	requirements.NoError(json.Unmarshal(response.Body.Bytes(), &detail))
	requirements.Equal(senderclass.RelationshipKnown, detail.SenderRelationship)
}
