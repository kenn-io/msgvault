package store_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestMessageSenderEvidenceContext(t *testing.T) {
	relationship := func(name string, seen bool) *store.SenderRelationshipEvidence {
		return &store.SenderRelationshipEvidence{Relationship: name, SeenInArchive: seen}
	}
	for _, tt := range []struct {
		name  string
		setup func(t *testing.T, f *storetest.Fixture) int64
		want  store.MessageSenderEvidence
	}{
		{"unrelated sender", func(t *testing.T, f *storetest.Fixture) int64 {
			t.Helper()
			return senderRelationshipMessage(t, f, false, "to", "stranger@example.com")
		}, store.MessageSenderEvidence{Address: "stranger@example.com", Relationship: relationship("none", true)}},
		{"lowercase Unicode sender", func(t *testing.T, f *storetest.Fixture) int64 {
			t.Helper()
			return senderRelationshipMessage(t, f, false, "to", "ä@example.test")
		}, store.MessageSenderEvidence{Address: "ä@example.test", Relationship: relationship("none", true)}},
		{"owner sent to sender", func(t *testing.T, f *storetest.Fixture) int64 {
			t.Helper()
			senderRelationshipMessage(t, f, true, "to", "known@example.com")
			return senderRelationshipMessage(t, f, false, "to", "known@example.com")
		}, store.MessageSenderEvidence{Address: "known@example.com", Relationship: relationship("known", true)}},
		{"saved contact", func(t *testing.T, f *storetest.Fixture) int64 {
			t.Helper()
			id := senderRelationshipMessage(t, f, false, "to", "contact@example.com")
			_, _, err := f.Store.CreatePersonFromParticipant(f.EnsureParticipant("contact@example.com", "Sender", "example.com"))
			require.NoError(t, err)
			return id
		}, store.MessageSenderEvidence{Address: "contact@example.com", Relationship: relationship("contact", true)}},
		{"source-native owner send", func(t *testing.T, f *storetest.Fixture) int64 {
			t.Helper()
			return senderRelationshipMessage(t, f, true, "to", "someone@example.com")
		}, store.MessageSenderEvidence{Address: "owner@example.com", SourceIsFromMe: true}},
		{"ambiguous from envelope", func(t *testing.T, f *storetest.Fixture) int64 {
			t.Helper()
			id := senderRelationshipMessage(t, f, false, "to", "first@example.com")
			_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(
				`INSERT INTO message_recipients (message_id, participant_id, recipient_type, email_address) VALUES (?, ?, 'from', ?)`),
				id, f.EnsureParticipant("second@example.com", "Second", "example.com"), "second@example.com")
			require.NoError(t, err)
			return id
		}, store.MessageSenderEvidence{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := storetest.New(t)
			id := tt.setup(t, f)
			got, err := f.Store.MessageSenderEvidenceContext(t.Context(), id, nil)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestMessageSenderEvidenceContextUppercaseUnicode(t *testing.T) {
	relationship := func(name string, seen bool) *store.SenderRelationshipEvidence {
		return &store.SenderRelationshipEvidence{Relationship: name, SeenInArchive: seen}
	}
	f := storetest.New(t)
	id := senderRelationshipMessage(t, f, false, "to", "Ä@example.test")
	got, err := f.Store.MessageSenderEvidenceContext(t.Context(), id, nil)
	require.NoError(t, err)
	if f.Store.IsPostgreSQL() {
		// PostgreSQL LOWER folds Unicode.
		assert.Equal(t, store.MessageSenderEvidence{Address: "ä@example.test", Relationship: relationship("none", true)}, got)
	} else {
		// SQLite LOWER folds ASCII only.
		assert.Equal(t, store.MessageSenderEvidence{Address: "Ä@example.test"}, got)
	}
}

func TestMessageSenderEvidenceContextHonorsSourceScope(t *testing.T) {
	f := storetest.New(t)
	id := senderRelationshipMessage(t, f, false, "to", "sender@example.com")
	other, err := f.Store.GetOrCreateSource("gmail", "second@example.com")
	require.NoError(t, err)
	_, err = f.Store.MessageSenderEvidenceContext(t.Context(), id, []int64{other.ID})
	require.ErrorContains(t, err, "message sender not readable")
	_, err = f.Store.MessageSenderEvidenceContext(t.Context(), id, []int64{})
	require.ErrorContains(t, err, "requires a message and readable sources")
	got, err := f.Store.MessageSenderEvidenceContext(t.Context(), id, []int64{f.Source.ID})
	require.NoError(t, err)
	assert.Equal(t, "sender@example.com", got.Address)
}
