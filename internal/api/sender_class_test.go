package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/senderauth"
	"go.kenn.io/msgvault/internal/senderclass"
	"go.kenn.io/msgvault/internal/sourcescope"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestSenderClassHidesRelationshipFromIncomingRestrictedReads(t *testing.T) {
	requirements := require.New(t)
	f := storetest.New(t)
	owner := f.EnsureParticipant("owner@example.test", "Owner", "example.test")
	sender := f.EnsureParticipant("sender@example.test", "Sender", "example.test")
	sent := f.NewMessage().WithSentAt(time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)).Build()
	sent.IsFromMe = true
	sent.IsSent = sql.NullBool{Bool: true, Valid: true}
	sent.SenderID = sql.NullInt64{Int64: owner, Valid: true}
	_, err := f.Store.PersistMessage(&store.MessagePersistData{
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
	srv := NewServerWithOptions(ServerOptions{Config: &config.Config{Data: config.DataConfig{DataDir: t.TempDir()}}, Store: f.Store, Logger: testLogger()})
	verified := &senderauth.Verdict{Verified: true, DMARC: "pass"}

	assert.Equal(t, senderclass.Readout{SenderClass: senderclass.Known, SenderClassBasis: senderclass.OwnerSentTo, SenderRelationship: senderclass.RelationshipKnown},
		srv.senderClass(t.Context(), id, "sender@example.test", verified))
	restricted := sourcescope.WithIncomingSenders(sourcescope.WithSourceIDs(t.Context(), []int64{f.Source.ID}), map[int64][]string{f.Source.ID: {"sender@example.test"}})
	assert.Equal(t, senderclass.UnavailableReadout(), srv.senderClass(restricted, id, "sender@example.test", verified),
		"an incoming-sender grant cannot learn about outgoing mail it cannot read")
}

type countingSenderEvidenceStore struct {
	*store.Store

	calls atomic.Int64
}

func (s *countingSenderEvidenceStore) MessageSenderEvidenceContext(ctx context.Context, messageID int64, sourceIDs []int64) (store.MessageSenderEvidence, error) {
	s.calls.Add(1)
	return s.Store.MessageSenderEvidenceContext(ctx, messageID, sourceIDs)
}

func TestHandleCLIMessageIncludeSenderClassOption(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	f := storetest.New(t)
	sender := f.EnsureParticipant("sender@example.test", "Sender", "example.test")
	msg := f.NewMessage().Build()
	msg.SenderID = sql.NullInt64{Int64: sender, Valid: true}
	id, err := f.Store.PersistMessage(&store.MessagePersistData{
		Message:    msg,
		Recipients: []store.RecipientSet{{Type: "from", ParticipantIDs: []int64{sender}, EmailAddresses: []string{"sender@example.test"}}},
	})
	requirements.NoError(err)

	counted := &countingSenderEvidenceStore{Store: f.Store}
	engine := query.NewEngine(f.Store.DB(), f.Store.IsPostgreSQL())
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Data: config.DataConfig{DataDir: t.TempDir()}},
		Store:  counted,
		Engine: engine,
		Logger: testLogger(),
	})

	idParam := strconv.FormatInt(id, 10)

	// include_sender_class=false skips sender evidence lookup entirely.
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/cli/message?id="+idParam+"&include_sender_class=false", nil)
	rec := httptest.NewRecorder()
	srv.handleCLIMessage(rec, req)
	requirements.Equal(http.StatusOK, rec.Code)
	assertions.Zero(counted.calls.Load(), "include_sender_class=false must not query sender evidence")
	var withoutMeta map[string]any
	requirements.NoError(json.Unmarshal(rec.Body.Bytes(), &withoutMeta))
	assertions.NotContains(withoutMeta, "sender_class")

	// Default (omitted) includes sender class metadata.
	req = httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/cli/message?id="+idParam, nil)
	rec = httptest.NewRecorder()
	srv.handleCLIMessage(rec, req)
	requirements.Equal(http.StatusOK, rec.Code)
	assertions.Equal(int64(1), counted.calls.Load(), "default request must query sender evidence")
	var withMeta map[string]any
	requirements.NoError(json.Unmarshal(rec.Body.Bytes(), &withMeta))
	assertions.NotEmpty(withMeta["sender_class"])

	// Invalid boolean value returns 400.
	req = httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/cli/message?id="+idParam+"&include_sender_class=maybe", nil)
	rec = httptest.NewRecorder()
	srv.handleCLIMessage(rec, req)
	assertions.Equal(http.StatusBadRequest, rec.Code)
}
