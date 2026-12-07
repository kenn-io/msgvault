package api

import (
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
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
