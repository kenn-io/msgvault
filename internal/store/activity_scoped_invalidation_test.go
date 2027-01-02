package store_test

import (
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/activity"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/activityrepo"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestScopedPersonCreateAndDeleteKeepUnrelatedDueDatesFresh(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	lastContact := now.AddDate(0, 0, -90)
	cadenceDays := int64(60)
	wantDueAt := lastContact.AddDate(0, 0, int(cadenceDays))

	setupArchive := func(t *testing.T, maxDirect int) (*storetest.Fixture, int64, int64) {
		t.Helper()
		require := require.New(t)
		f := storetest.New(t)
		owner := f.EnsureParticipant("owner@example.com", "Owner", "example.com")
		require.NoError(f.Store.AddAccountIdentity(f.Source.ID, "owner@example.com", "manual"))

		averyParticipant := f.EnsureParticipant("avery@example.com", "Avery", "example.com")
		avery, created, err := f.Store.CreatePersonFromParticipant(averyParticipant)
		require.NoError(err)
		require.True(created)

		msgID := f.NewMessage().
			WithSourceMessageID("avery-overdue-msg").
			WithSentAt(lastContact).
			Create(t, f.Store)
		require.NoError(f.Store.ReplaceMessageRecipients(msgID, "from", []int64{owner}, []string{"Owner"}))
		require.NoError(f.Store.ReplaceMessageRecipients(msgID, "to", []int64{averyParticipant}, []string{"Avery"}))

		_, err = f.Store.SetPersonAttributeValueContext(t.Context(), store.PersonAttributeValueInput{
			PersonID:       avery.ID,
			DefinitionSlug: store.AttributeSlugContactFrequency,
			Value:          store.AttributeValue{Type: store.AttributeValueInteger, Integer: &cadenceDays},
			Source:         store.ProvenanceUser,
		})
		require.NoError(err)

		opts := activity.Options{Timezone: "UTC", BatchSize: 50}
		if maxDirect > 0 {
			opts.MaxDirectCounterparts = maxDirect
		}
		projector, err := activity.NewProjector(activityrepo.New(f.Store), opts)
		require.NoError(err)
		_, err = projector.RunOnce(t.Context())
		require.NoError(err)

		return f, owner, avery.ID
	}

	assertAveryOverdue := func(t *testing.T, st *store.Store, averyID int64) {
		t.Helper()
		assert := assert.New(t)
		require := require.New(t)

		state, err := st.ContactStateContext(t.Context(), averyID, now)
		require.NoError(err)
		assert.False(state.Stale)
		assert.Equal(store.CadenceOverdue, state.CadenceStatus)
		require.NotNil(state.CadenceDueAt)
		assert.Equal(wantDueAt, *state.CadenceDueAt)

		page, err := st.DirectoryPeoplePageContext(t.Context(), store.DirectoryPeopleQuery{
			Cadence: "overdue",
			Sort:    "most_overdue",
		})
		require.NoError(err)
		var found *store.DirectoryPersonSummary
		for i := range page.People {
			if page.People[i].ID == averyID {
				found = &page.People[i]
				break
			}
		}
		require.NotNil(found, "Avery must remain on the overdue list")
		assert.False(found.Cadence.Stale)
		assert.Equal(store.CadenceOverdue, found.Cadence.Status)
		require.NotNil(found.Cadence.DueAt)
		assert.Equal(wantDueAt, *found.Cadence.DueAt)

		pending, err := activityrepo.New(st).ScanForActivityProjectionContext(t.Context(), 0, 100)
		require.NoError(err)
		assert.Empty(pending)
		stale, err := activityrepo.New(st).StaleContactStatePersonsContext(t.Context(), 100)
		require.NoError(err)
		assert.Empty(stale)
	}

	t.Run("standalone person create", func(t *testing.T) {
		f, _, averyID := setupArchive(t, 0)
		assertAveryOverdue(t, f.Store, averyID)

		_, err := f.Store.CreateStandalonePersonContext(t.Context(), store.PersonCreateInput{
			Name:   "Bob Standalone",
			Emails: []store.PersonCreateContact{{Value: "bob-standalone@example.com"}},
		})
		require.NoError(t, err)

		assertAveryOverdue(t, f.Store, averyID)
	})

	t.Run("promote participant with existing email and direct chat", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		f, owner, averyID := setupArchive(t, 0)

		bobParticipant := f.EnsureParticipant("bob@example.com", "Bob", "example.com")
		emailAt := now.AddDate(0, 0, -10)
		emailID := f.NewMessage().
			WithSourceMessageID("bob-email").
			WithSentAt(emailAt).
			Create(t, f.Store)
		require.NoError(f.Store.ReplaceMessageRecipients(emailID, "from", []int64{owner}, []string{"Owner"}))
		require.NoError(f.Store.ReplaceMessageRecipients(emailID, "to", []int64{bobParticipant}, []string{"Bob"}))

		chatAt := now.AddDate(0, 0, -5)
		chatRoom, err := f.Store.EnsureConversationWithType(f.Source.ID, "bob-dm", "direct_chat", "Bob DM")
		require.NoError(err)
		require.NoError(f.Store.EnsureConversationParticipant(chatRoom, owner, "member"))
		require.NoError(f.Store.EnsureConversationParticipant(chatRoom, bobParticipant, "member"))
		chatMsg := f.NewMessage().
			WithSourceMessageID("bob-chat").
			WithSentAt(chatAt).
			WithIsFromMe(true).
			Build()
		chatMsg.ConversationID = chatRoom
		chatMsg.SenderID = sql.NullInt64{Int64: owner, Valid: true}
		chatID, err := f.Store.UpsertMessage(chatMsg)
		require.NoError(err)
		require.NoError(f.Store.ReplaceMessageRecipients(chatID, "from", []int64{owner}, []string{"Owner"}))

		projector, err := activity.NewProjector(activityrepo.New(f.Store), activity.Options{Timezone: "UTC", BatchSize: 50})
		require.NoError(err)
		_, err = projector.RunOnce(t.Context())
		require.NoError(err)
		assertAveryOverdue(t, f.Store, averyID)

		bob, created, err := f.Store.CreatePersonFromParticipant(bobParticipant)
		require.NoError(err)
		require.True(created)

		assertAveryOverdue(t, f.Store, averyID)

		bobState, err := f.Store.ContactStateContext(t.Context(), bob.ID, now)
		require.NoError(err)
		assert.False(bobState.Stale)
		assert.Equal(int64(2), bobState.InteractionCount)
		require.NotNil(bobState.LastContactAt)
		assert.Equal(chatAt, *bobState.LastContactAt)
	})

	t.Run("delete single-participant person", func(t *testing.T) {
		require := require.New(t)
		f, owner, averyID := setupArchive(t, 0)

		bobParticipant := f.EnsureParticipant("bob-delete@example.com", "Bob Delete", "example.com")
		bob, created, err := f.Store.CreatePersonFromParticipant(bobParticipant)
		require.NoError(err)
		require.True(created)

		msgID := f.NewMessage().
			WithSourceMessageID("bob-delete-msg").
			WithSentAt(now.AddDate(0, 0, -3)).
			Create(t, f.Store)
		require.NoError(f.Store.ReplaceMessageRecipients(msgID, "from", []int64{owner}, []string{"Owner"}))
		require.NoError(f.Store.ReplaceMessageRecipients(msgID, "to", []int64{bobParticipant}, []string{"Bob Delete"}))

		projector, err := activity.NewProjector(activityrepo.New(f.Store), activity.Options{Timezone: "UTC", BatchSize: 50})
		require.NoError(err)
		_, err = projector.RunOnce(t.Context())
		require.NoError(err)
		assertAveryOverdue(t, f.Store, averyID)

		bob, err = f.Store.GetPerson(bob.ID)
		require.NoError(err)
		require.NoError(f.Store.DeletePersonContext(t.Context(), bob.ID, bob.Revision))

		assertAveryOverdue(t, f.Store, averyID)
	})

	t.Run("delete multi-participant person updates affected threshold message without staling others", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		f, owner, averyID := setupArchive(t, 2)

		// Charlie shares an outbound message with two linked aliases of Bob.
		// While Bob collapses those two aliases into one person, the non-owner
		// audience is 2 (== maxDirectCounterparts), so Charlie gets direct
		// evidence. Deleting Bob expands the audience to 3 (> 2), turning
		// Charlie's link into co_presence while Avery stays completely fresh.
		charlieParticipant := f.EnsureParticipant("charlie@example.com", "Charlie", "example.com")
		charlie, created, err := f.Store.CreatePersonFromParticipant(charlieParticipant)
		require.NoError(err)
		require.True(created)

		bob1 := f.EnsureParticipant("bob-1@example.com", "Bob One", "example.com")
		bob2 := f.EnsureParticipant("bob-2@example.com", "Bob Two", "example.com")
		_, err = f.Store.LinkParticipants(bob1, bob2)
		require.NoError(err)
		bob, created, err := f.Store.CreatePersonFromParticipant(bob1)
		require.NoError(err)
		require.True(created)

		msgID := f.NewMessage().
			WithSourceMessageID("threshold-group-msg").
			WithSentAt(now.AddDate(0, 0, -2)).
			Create(t, f.Store)
		require.NoError(f.Store.ReplaceMessageRecipients(msgID, "from", []int64{owner}, []string{"Owner"}))
		require.NoError(f.Store.ReplaceMessageRecipients(
			msgID, "to", []int64{charlieParticipant, bob1, bob2}, []string{"Charlie", "Bob One", "Bob Two"},
		))

		projector, err := activity.NewProjector(activityrepo.New(f.Store), activity.Options{
			Timezone:              "UTC",
			BatchSize:             50,
			MaxDirectCounterparts: 2,
		})
		require.NoError(err)
		_, err = projector.RunOnce(t.Context())
		require.NoError(err)

		charlieBefore, err := f.Store.ContactStateContext(t.Context(), charlie.ID, now)
		require.NoError(err)
		assert.False(charlieBefore.Stale)
		assert.Equal(int64(1), charlieBefore.InteractionCount)
		assertAveryOverdue(t, f.Store, averyID)

		bob, err = f.Store.GetPerson(bob.ID)
		require.NoError(err)
		require.NoError(f.Store.DeletePersonContext(t.Context(), bob.ID, bob.Revision))

		assertAveryOverdue(t, f.Store, averyID)

		charlieAfter, err := f.Store.ContactStateContext(t.Context(), charlie.ID, now)
		require.NoError(err)
		assert.False(charlieAfter.Stale)
		assert.Zero(charlieAfter.InteractionCount)
	})
}
