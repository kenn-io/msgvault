package store_test

import (
	"fmt"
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
			rows, err := f.Store.MessageSenderEvidenceContext(t.Context(), []int64{id}, nil)
			require.NoError(t, err)
			assert.Equal(t, tt.want, rows[id])
		})
	}
}

func TestMessageSenderEvidenceContextUppercaseUnicode(t *testing.T) {
	relationship := func(name string, seen bool) *store.SenderRelationshipEvidence {
		return &store.SenderRelationshipEvidence{Relationship: name, SeenInArchive: seen}
	}
	f := storetest.New(t)
	id := senderRelationshipMessage(t, f, false, "to", "Ä@example.test")
	rows, err := f.Store.MessageSenderEvidenceContext(t.Context(), []int64{id}, nil)
	require.NoError(t, err)
	if f.Store.IsPostgreSQL() {
		// PostgreSQL LOWER folds Unicode.
		assert.Equal(t, store.MessageSenderEvidence{Address: "ä@example.test", Relationship: relationship("none", true)}, rows[id])
	} else {
		// SQLite LOWER folds ASCII only.
		assert.Equal(t, store.MessageSenderEvidence{Address: "Ä@example.test"}, rows[id])
	}
}

func TestMessageSenderEvidenceContextHonorsSourceScope(t *testing.T) {
	f := storetest.New(t)
	id := senderRelationshipMessage(t, f, false, "to", "sender@example.com")
	other, err := f.Store.GetOrCreateSource("gmail", "second@example.com")
	require.NoError(t, err)
	rows, err := f.Store.MessageSenderEvidenceContext(t.Context(), []int64{id}, []int64{other.ID})
	require.NoError(t, err)
	assert.Empty(t, rows)
	rows, err = f.Store.MessageSenderEvidenceContext(t.Context(), []int64{id}, []int64{})
	require.NoError(t, err)
	assert.Empty(t, rows)
	rows, err = f.Store.MessageSenderEvidenceContext(t.Context(), []int64{id}, []int64{f.Source.ID})
	require.NoError(t, err)
	assert.Equal(t, "sender@example.com", rows[id].Address)
}

func TestMessageSenderEvidenceContextBatches(t *testing.T) {
	f := storetest.New(t)
	own := senderRelationshipMessage(t, f, true, "to", "a000@example.com")
	missingID := senderRelationshipMessage(t, f, true, "to", "unknown@example.com")
	_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind("UPDATE messages SET source_message_id=NULL WHERE id=?"), missingID)
	require.NoError(t, err)
	ids := []int64{own}
	for i := 0; i <= store.MaxSenderRelationshipAddresses; i++ {
		ids = append(ids, senderRelationshipMessage(t, f, false, "to", fmt.Sprintf("a%03d@example.com", i)))
	}
	rows, err := f.Store.MessageSenderEvidenceContext(t.Context(), append(ids, missingID), nil)
	require.NoError(t, err)
	require.Contains(t, rows, missingID)
	assert.False(t, rows[missingID].SourceIsFromMe)
	for _, id := range ids[1:] {
		require.NotNil(t, rows[id].Relationship)
	}
	senderRelationshipMessage(t, f, true, "to", "a001@example.com")
	// An undated candidate consumes the budget before the older qualifying send.
	newest := senderRelationshipMessage(t, f, true, "to", "a000@example.com")
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind("UPDATE messages SET sent_at=NULL WHERE id=?"), newest)
	require.NoError(t, err)
	f.Store.SetMaxSenderRelationshipMessagesForTest(1)
	rows, err = f.Store.MessageSenderEvidenceContext(t.Context(), ids, nil)
	require.NoError(t, err)
	assert.True(t, rows[own].SourceIsFromMe)
	assert.Nil(t, rows[ids[1]].Relationship)
	require.NotNil(t, rows[ids[2]].Relationship)
	assert.Equal(t, "known", rows[ids[2]].Relationship.Relationship)
	for _, id := range ids[3:] {
		require.NotNil(t, rows[id].Relationship)
		assert.Equal(t, "none", rows[id].Relationship.Relationship)
	}
}
