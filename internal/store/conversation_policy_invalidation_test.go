package store_test

import (
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/activityrepo"
	"go.kenn.io/msgvault/internal/testutil/activityfixture"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestConversationPolicyTransitionDoesNotRewriteDirtyContactState(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	f := storetest.New(t)
	s := f.Store
	source, err := s.GetOrCreateSource("beeper", "contact-invalidation")
	requirements.NoError(err)
	room, err := s.EnsureConversation(t.Context(), source.ID, "room", "Room")
	requirements.NoError(err)
	first := storetest.MustPromotedPerson(t.Context(), t, s, "first@example.com", "First Contact")
	second := storetest.MustPromotedPerson(t.Context(), t, s, "second@example.com", "Second Contact")
	requirements.NoError(s.SetConversationPolicyOverride(t.Context(), source.ID, "room", conversationpolicy.Full))
	message, err := s.UpsertMessage(&store.Message{SourceID: source.ID, ConversationID: room, SourceMessageID: "one", MessageType: "beeper"})
	requirements.NoError(err)
	projection := activityfixture.ForMessage(t, f, message, first.ID, time.Now().UTC())
	_, err = activityrepo.New(s).ProjectActivityBatchContext(t.Context(), []activityrepo.Projection{projection})
	requirements.NoError(err)
	for _, id := range []int64{first.ID, second.ID} {
		_, err = s.DB().ExecContext(t.Context(), s.Rebind(`INSERT INTO person_contact_state(person_id,dirty_at) VALUES(?,NULL) ON CONFLICT(person_id) DO UPDATE SET dirty_at=NULL`), id)
		requirements.NoError(err)
	}
	// Observe real row UPDATEs, including value-identical writes. The audit
	// trigger exists only in this scratch archive, with no production seam.
	_, err = s.DB().ExecContext(t.Context(), `CREATE TABLE policy_contact_updates(person_id BIGINT NOT NULL)`)
	requirements.NoError(err)
	if s.IsPostgreSQL() {
		_, err = s.DB().ExecContext(t.Context(), `CREATE FUNCTION audit_policy_contact_update() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN INSERT INTO policy_contact_updates(person_id) VALUES(NEW.person_id); RETURN NEW; END; $$;
CREATE TRIGGER audit_policy_contact_update AFTER UPDATE ON person_contact_state FOR EACH ROW EXECUTE FUNCTION audit_policy_contact_update()`)
	} else {
		_, err = s.DB().ExecContext(t.Context(), `CREATE TRIGGER audit_policy_contact_update AFTER UPDATE ON person_contact_state BEGIN INSERT INTO policy_contact_updates(person_id) VALUES(NEW.person_id); END`)
	}
	requirements.NoError(err)
	updates := func() []int64 {
		rows, err := s.DB().QueryContext(t.Context(), `SELECT person_id FROM policy_contact_updates ORDER BY person_id`)
		require.NoError(t, err)
		defer func() { require.NoError(t, rows.Close()) }()
		var ids []int64
		for rows.Next() {
			var id int64
			require.NoError(t, rows.Scan(&id))
			ids = append(ids, id)
		}
		require.NoError(t, rows.Err())
		return ids
	}
	dirtyAt := func(id int64) sql.NullTime {
		var value sql.NullTime
		require.NoError(t, s.DB().QueryRowContext(t.Context(), s.Rebind(`SELECT dirty_at FROM person_contact_state WHERE person_id=?`), id).Scan(&value))
		return value
	}
	before, err := s.ConversationPolicyRevision(t.Context())
	requirements.NoError(err)
	requirements.NoError(s.SetConversationPolicyOverride(t.Context(), source.ID, "room", conversationpolicy.Cold))
	firstRevision, err := s.ConversationPolicyRevision(t.Context())
	requirements.NoError(err)
	assertions.Greater(firstRevision, before)
	assertions.ElementsMatch([]int64{first.ID}, updates())
	firstDirty, secondDirty := dirtyAt(first.ID), dirtyAt(second.ID)
	requirements.True(firstDirty.Valid)
	requirements.False(secondDirty.Valid, "the other person has no activity in this room")
	_, err = s.DB().ExecContext(t.Context(), `DELETE FROM policy_contact_updates`)
	requirements.NoError(err)
	requirements.NoError(s.SetConversationPolicyOverride(t.Context(), source.ID, "room", conversationpolicy.Full))
	secondRevision, err := s.ConversationPolicyRevision(t.Context())
	requirements.NoError(err)
	assertions.Greater(secondRevision, firstRevision)
	assertions.Empty(updates(), "a second transition must not UPDATE already-dirty rows")
	assertions.Equal(firstDirty, dirtyAt(first.ID))
	assertions.Equal(secondDirty, dirtyAt(second.ID))
	// Missing legacy policy state still requires invalidation: clean
	// derived contact state must be dirtied when that policy row is initialized.
	_, err = s.DB().ExecContext(t.Context(), s.Rebind(`DELETE FROM conversation_policy WHERE conversation_id=?`), room)
	requirements.NoError(err)
	_, err = s.DB().ExecContext(t.Context(), s.Rebind(`UPDATE person_contact_state SET dirty_at=NULL WHERE person_id=?`), first.ID)
	requirements.NoError(err)
	_, err = s.DB().ExecContext(t.Context(), `DELETE FROM policy_contact_updates`)
	requirements.NoError(err)
	derived, err := s.DerivedDataRevisionContext(t.Context())
	requirements.NoError(err)
	refreshed, err := s.RefreshConversationPolicy(t.Context(), []int64{room}, time.Now())
	requirements.NoError(err)
	assertions.Equal([]int64{room}, refreshed.ChangedConversationIDs)
	assertions.Greater(refreshed.Revision, secondRevision)
	assertions.Equal([]int64{first.ID}, updates())
	assertions.True(dirtyAt(first.ID).Valid)
	assertions.Equal(secondDirty, dirtyAt(second.ID))
	afterDerived, err := s.DerivedDataRevisionContext(t.Context())
	requirements.NoError(err)
	assertions.Greater(afterDerived, derived)
	_, pending, err := s.ConversationPolicyCleanupPending(t.Context())
	requirements.NoError(err)
	assertions.True(pending, "a tier change leaves derived data to clean up")
}
