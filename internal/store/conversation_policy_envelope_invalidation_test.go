package store_test

import (
	"database/sql"
	"errors"
	"io"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestConversationPolicyEnvelopeWithdrawalInvalidatesSharedContext(t *testing.T) {
	for _, operation := range []string{"recipient replacement", "recipient name replacement", "recipient replay", "reader rollback", "persist recipients", "tombstone", "batch tombstone", "reader tombstone", "snapshot tombstone", "compatibility tombstone", "compatibility batch", "dedup", "move envelope", "migrate envelope"} {
		t.Run(operation, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			s := testutil.NewTestStore(t)
			_, policyErr := s.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), time.Now())
			require.NoError(policyErr)
			source, err := s.GetOrCreateSource("beeper", "envelope-invalidation")
			require.NoError(err)
			support, err := s.EnsureConversation(t.Context(), source.ID, "support", "Support")
			require.NoError(err)
			target, err := s.EnsureConversation(t.Context(), source.ID, "target", "Target")
			require.NoError(err)
			for _, room := range []string{"support", "target"} {
				require.NoError(s.SetConversationPolicyOverride(t.Context(), source.ID, room, conversationpolicy.Full))
			}
			pid, err := s.EnsureParticipantByIdentifier("beeper", "shared", "Envelope Name")
			require.NoError(err)
			// Tracking makes the person eligible for enrichment, whose in-flight
			// requests must be rejected once a value they carry loses support.
			person, _, err := s.CreatePersonFromParticipant(pid)
			require.NoError(err)
			_, err = s.SetPersonTrackingContext(t.Context(), person.ID, true)
			require.NoError(err)
			envelope := &store.Message{SourceID: source.ID, ConversationID: support, SourceMessageID: "envelope", MessageType: "beeper"}
			envelopeID, err := s.UpsertMessage(envelope)
			require.NoError(err)
			require.NoError(s.ReplaceMessageRecipients(envelopeID, "from", []int64{pid}, []string{"Envelope Name"}))
			targetID, err := s.UpsertMessage(&store.Message{SourceID: source.ID, ConversationID: target, SourceMessageID: "target", MessageType: "beeper", SenderID: sql.NullInt64{Int64: pid, Valid: true}})
			require.NoError(err)
			// No current roster membership: historical senders still enter blocks.
			require.NoError(s.SetEmbedGen(t.Context(), []int64{targetID}, 73))
			var before int64
			require.NoError(s.DB().QueryRowContext(t.Context(), s.Rebind(`SELECT embedding_revision FROM messages WHERE id=?`), targetID).Scan(&before))
			var eligible bool
			require.NoError(s.DB().QueryRowContext(t.Context(), s.Rebind(`SELECT `+store.FullParticipantNameWhere("p.id", "p.display_name")+` FROM participants p WHERE id=?`), pid).Scan(&eligible))
			require.True(eligible)
			tracked, err := s.GetPersonContext(t.Context(), person.ID)
			require.NoError(err)
			unchanged := operation == "recipient replay" || operation == "reader rollback"
			switch operation {
			case "recipient name replacement":
				err = s.ReplaceMessageRecipients(envelopeID, "from", []int64{pid}, []string{"Replacement Name"})
			case "recipient replay":
				err = s.ReplaceMessageRecipients(envelopeID, "from", []int64{pid}, []string{"Envelope Name"})
			case "reader rollback":
				err = s.MarkMessagesDeletedFromReader(source.ID, io.MultiReader(strings.NewReader("envelope\n"), iotest.ErrReader(errors.New("reader failed"))), 1)
			case "recipient replacement":
				err = s.ReplaceMessageRecipients(envelopeID, "from", nil, nil)
			case "persist recipients":
				_, err = s.PersistMessageContext(t.Context(), &store.MessagePersistData{Message: envelope, Recipients: []store.RecipientSet{{Type: "from"}}})
			case "tombstone":
				err = s.MarkMessageDeleted(source.ID, "envelope")
			case "batch tombstone":
				err = s.MarkMessagesDeletedBatch(t.Context(), source.ID, []string{"envelope"})
			case "reader tombstone":
				err = s.MarkMessagesDeletedFromReader(source.ID, strings.NewReader("envelope\n"), 1)
			case "snapshot tombstone":
				_, err = s.ReconcileSourceMessageSnapshot(t.Context(), source.ID, map[string]struct{}{"target": {}})
			case "compatibility tombstone":
				err = s.MarkMessageDeletedBySourceMessageID(t.Context(), 0, false, "envelope")
			case "compatibility batch":
				err = s.MarkMessagesDeletedBySourceMessageIDBatch(t.Context(), 0, []string{"envelope"})
			case "move envelope":
				cold, createErr := s.EnsureConversation(t.Context(), source.ID, "cold", "Cold")
				require.NoError(createErr)
				envelope.ConversationID = cold
				_, err = s.UpsertMessage(envelope)
			case "migrate envelope":
				_, err = s.MigrateSourceMessageID(t.Context(), source.ID, support, "envelope", "target")
			case "dedup":
				_, err = s.MergeDuplicates(t.Context(), targetID, []int64{envelopeID}, "envelope-test")
			}
			if operation == "reader rollback" {
				require.ErrorContains(err, "reader failed")
			} else {
				require.NoError(err)
			}
			require.NoError(s.DB().QueryRowContext(t.Context(), s.Rebind(`SELECT `+store.FullParticipantNameWhere("p.id", "p.display_name")+` FROM participants p WHERE id=?`), pid).Scan(&eligible))
			assert.Equal(unchanged, eligible)
			var gen sql.NullInt64
			var revision int64
			require.NoError(s.DB().QueryRowContext(t.Context(), s.Rebind(`SELECT embed_gen,embedding_revision FROM messages WHERE id=?`), targetID).Scan(&gen, &revision))
			after, err := s.GetPersonContext(t.Context(), person.ID)
			require.NoError(err)
			if unchanged {
				assert.Equal(sql.NullInt64{Int64: 73, Valid: true}, gen)
				assert.Equal(before, revision)
				assert.Equal(tracked.Revision, after.Revision)
			} else {
				assert.False(gen.Valid, "a context carrying a withdrawn name must be rebuilt")
				assert.Greater(revision, before, "stale vectors must fail message revision visibility")
				assert.Greater(after.Revision, tracked.Revision, "in-flight enrichment must not keep a withdrawn value")
			}
		})
	}
}

// Restoring a hidden or source-deleted envelope supports the shared name
// again, so contexts rebuilt while it was absent must be rebuilt once more.
func TestConversationPolicyEnvelopeRestoreInvalidatesSharedContext(t *testing.T) {
	for _, operation := range []string{"clear source deletion", "undo dedup"} {
		t.Run(operation, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			s := testutil.NewTestStore(t)
			_, err := s.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), time.Now())
			require.NoError(err)
			source, err := s.GetOrCreateSource("beeper", "envelope-restore")
			require.NoError(err)
			support, err := s.EnsureConversation(t.Context(), source.ID, "support", "Support")
			require.NoError(err)
			target, err := s.EnsureConversation(t.Context(), source.ID, "target", "Target")
			require.NoError(err)
			for _, room := range []string{"support", "target"} {
				require.NoError(s.SetConversationPolicyOverride(t.Context(), source.ID, room, conversationpolicy.Full))
			}
			pid, err := s.EnsureParticipantByIdentifier("beeper", "shared", "Envelope Name")
			require.NoError(err)
			envelopeID, err := s.UpsertMessage(&store.Message{SourceID: source.ID, ConversationID: support, SourceMessageID: "envelope", MessageType: "beeper"})
			require.NoError(err)
			require.NoError(s.ReplaceMessageRecipients(envelopeID, "from", []int64{pid}, []string{"Envelope Name"}))
			targetID, err := s.UpsertMessage(&store.Message{SourceID: source.ID, ConversationID: target, SourceMessageID: "target", MessageType: "beeper", SenderID: sql.NullInt64{Int64: pid, Valid: true}})
			require.NoError(err)
			batch := ""
			switch operation {
			case "clear source deletion":
				require.NoError(s.MarkMessageDeleted(source.ID, "envelope"))
			case "undo dedup":
				batch = "restore-test"
				_, err = s.MergeDuplicates(t.Context(), targetID, []int64{envelopeID}, batch)
				require.NoError(err)
			}
			// The context is rebuilt while the name has no support.
			require.NoError(s.SetEmbedGen(t.Context(), []int64{targetID}, 73))
			var before int64
			require.NoError(s.DB().QueryRowContext(t.Context(), s.Rebind(`SELECT embedding_revision FROM messages WHERE id=?`), targetID).Scan(&before))

			switch operation {
			case "clear source deletion":
				require.NoError(s.ClearMessageDeletedFromSourceContext(t.Context(), source.ID, "envelope"))
			case "undo dedup":
				_, err = s.UndoDedup(t.Context(), batch)
				require.NoError(err)
			}
			var eligible bool
			require.NoError(s.DB().QueryRowContext(t.Context(), s.Rebind(`SELECT `+store.FullParticipantNameWhere("p.id", "p.display_name")+` FROM participants p WHERE id=?`), pid).Scan(&eligible))
			require.True(eligible, "the restored envelope supports the name again")
			var gen sql.NullInt64
			var revision int64
			require.NoError(s.DB().QueryRowContext(t.Context(), s.Rebind(`SELECT embed_gen,embedding_revision FROM messages WHERE id=?`), targetID).Scan(&gen, &revision))
			assert.False(gen.Valid, "a context built without the restored name must be rebuilt")
			assert.Greater(revision, before)
		})
	}
}

func TestConversationPolicyRecipientAdditionInvalidatesSharedContext(t *testing.T) {
	for _, recipientType := range []string{"from", "to"} {
		for _, recipientCount := range []int{1, 301} {
			name := "one recipient"
			if recipientCount > 1 {
				name = "large recipient set"
			}
			t.Run(recipientType+"/"+name, func(t *testing.T) {
				assertions := assert.New(t)
				requirements := require.New(t)

				s := testutil.NewTestStore(t)
				source, err := s.GetOrCreateSource("beeper", "recipient-addition-context")
				requirements.NoError(err)
				supportRoom, err := s.EnsureConversation(t.Context(), source.ID, "support", "Support")
				requirements.NoError(err)
				targetRoom, err := s.EnsureConversation(t.Context(), source.ID, "target", "Target")
				requirements.NoError(err)
				requirements.NoError(s.SetConversationPolicyOverride(t.Context(), source.ID, "support", conversationpolicy.Full))
				requirements.NoError(s.SetConversationPolicyOverride(t.Context(), source.ID, "target", conversationpolicy.Full))

				participantID, err := s.EnsureParticipantByIdentifier(
					"beeper", "synthetic:shared-recipient", "Synthetic Shared Recipient")
				requirements.NoError(err)
				requirements.NoError(s.EnsureConversationParticipantContext(t.Context(), targetRoom, participantID, "member"))

				supportMessageID, err := s.UpsertMessage(&store.Message{
					SourceID: source.ID, ConversationID: supportRoom,
					SourceMessageID: "support-envelope", MessageType: "beeper",
				})
				requirements.NoError(err)
				targetMessageID, err := s.UpsertMessage(&store.Message{
					SourceID: source.ID, ConversationID: targetRoom,
					SourceMessageID: "target-context", MessageType: "beeper",
				})
				requirements.NoError(err)
				requirements.NoError(s.SetEmbedGen(t.Context(), []int64{targetMessageID}, 73))

				var eligible bool
				requirements.NoError(s.DB().QueryRowContext(t.Context(), s.Rebind(`SELECT `+
					store.FullParticipantNameWhere("p.id", "p.display_name")+
					` FROM participants p WHERE p.id=?`), participantID).Scan(&eligible))
				assertions.False(eligible, "the name has no Full envelope support yet")
				var beforeRevision int64
				requirements.NoError(s.DB().QueryRowContext(t.Context(), s.Rebind(
					`SELECT embedding_revision FROM messages WHERE id=?`), targetMessageID).Scan(&beforeRevision))

				// Put the checked recipient last, so invalidating only the
				// first recipients or the first chunk cannot pass.
				var participantIDs []int64
				var displayNames []string
				for i := 1; i < recipientCount; i++ {
					fillerID, err := s.EnsureParticipantByIdentifier(
						"beeper", "synthetic:shared-recipient-"+strconv.Itoa(i), "Synthetic Filler")
					requirements.NoError(err)
					participantIDs = append(participantIDs, fillerID)
					displayNames = append(displayNames, "Synthetic Filler")
				}
				participantIDs = append(participantIDs, participantID)
				displayNames = append(displayNames, "Synthetic Shared Recipient")
				requirements.NoError(s.ReplaceMessageRecipients(
					supportMessageID, recipientType, participantIDs, displayNames))

				requirements.NoError(s.DB().QueryRowContext(t.Context(), s.Rebind(`SELECT `+
					store.FullParticipantNameWhere("p.id", "p.display_name")+
					` FROM participants p WHERE p.id=?`), participantID).Scan(&eligible))
				assertions.True(eligible, "the first Full envelope now supports the name")
				var afterGen sql.NullInt64
				var afterRevision int64
				requirements.NoError(s.DB().QueryRowContext(t.Context(), s.Rebind(
					`SELECT embed_gen,embedding_revision FROM messages WHERE id=?`), targetMessageID).Scan(&afterGen, &afterRevision))
				assertions.False(afterGen.Valid, "context that can now contain the newly eligible name must be rebuilt")
				assertions.Greater(afterRevision, beforeRevision, "in-flight contextual publication must fail its revision check")
			})
		}
	}
}

// Nameless, addressless mentions cannot change which participant details are
// supported, so importing them must not reset semantic search data. When a
// recipient change does alter supported details, only the affected room's
// newest context block resets so older history stays searchable.
func TestConversationPolicyRecipientMentionsPreserveOlderContextBlocks(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	ctx := t.Context()
	s := testutil.NewTestStore(t)
	source, err := s.GetOrCreateSource("beeper", "mention-context-scope")
	requirements.NoError(err)
	supportRoom, err := s.EnsureConversation(ctx, source.ID, "support", "Support")
	requirements.NoError(err)
	targetRoom, err := s.EnsureConversation(ctx, source.ID, "target", "Target")
	requirements.NoError(err)
	requirements.NoError(s.SetConversationPolicyOverride(ctx, source.ID, "support", conversationpolicy.Full))
	requirements.NoError(s.SetConversationPolicyOverride(ctx, source.ID, "target", conversationpolicy.Full))

	participantID, err := s.EnsureParticipantByIdentifier("beeper", "synthetic:mentioned-peer", "Mentioned Peer")
	requirements.NoError(err)
	requirements.NoError(s.EnsureConversationParticipantContext(ctx, targetRoom, participantID, "member"))

	var ids []int64
	for i := range store.ChatContextBlockMessages + 8 {
		id, err := s.UpsertMessageContext(ctx, &store.Message{
			SourceID: source.ID, ConversationID: targetRoom, MessageType: "beeper",
			SourceMessageID: "history-" + strconv.Itoa(i),
			SenderID:        sql.NullInt64{Int64: participantID, Valid: true},
		})
		requirements.NoError(err)
		requirements.NoError(s.UpsertMessageBodyContext(ctx, id, sql.NullString{String: "chat text", Valid: true}, sql.NullString{}))
		ids = append(ids, id)
	}
	requirements.NoError(s.SetEmbedGen(ctx, ids, 73))
	newest := ids[len(ids)-1]
	blockStart := (newest-1)/store.ChatContextBlockMessages*store.ChatContextBlockMessages + 1
	requirements.Less(ids[0], blockStart, "the room spans more than one context block")

	readStamp := func(id int64) (sql.NullInt64, int64) {
		var gen sql.NullInt64
		var rev int64
		requirements.NoError(s.DB().QueryRowContext(ctx, s.Rebind(`SELECT embed_gen,embedding_revision FROM messages WHERE id=?`), id).Scan(&gen, &rev))
		return gen, rev
	}
	olderID := ids[0]
	_, olderBefore := readStamp(olderID)
	_, newestBefore := readStamp(newest)

	// Importing a new Beeper mention with blank display name and email must
	// leave both old and newest blocks stamped and at the same revision.
	_, err = s.PersistMessageContext(ctx, &store.MessagePersistData{
		Message: &store.Message{
			SourceID: source.ID, ConversationID: supportRoom, MessageType: "beeper",
			SourceMessageID: "nameless-mention",
		},
		Recipients: []store.RecipientSet{{
			Type:           "mention",
			ParticipantIDs: []int64{participantID},
			DisplayNames:   []string{""},
		}},
	})
	requirements.NoError(err)
	olderGen, olderAfterMention := readStamp(olderID)
	newestGen, newestAfterMention := readStamp(newest)
	assertions.Equal(sql.NullInt64{Int64: 73, Valid: true}, olderGen, "nameless mention must not reset older block")
	assertions.Equal(olderBefore, olderAfterMention)
	assertions.Equal(sql.NullInt64{Int64: 73, Valid: true}, newestGen, "nameless mention must not reset newest block")
	assertions.Equal(newestBefore, newestAfterMention)

	// Adding a supporting display name resets only the newest block; older
	// messages stay searchable.
	supportMsgID, err := s.UpsertMessageContext(ctx, &store.Message{
		SourceID: source.ID, ConversationID: supportRoom, MessageType: "beeper",
		SourceMessageID: "named-envelope",
	})
	requirements.NoError(err)
	requirements.NoError(s.ReplaceMessageRecipients(supportMsgID, "from", []int64{participantID}, []string{"Mentioned Peer"}))

	olderGen, olderAfterName := readStamp(olderID)
	newestGen, newestAfterName := readStamp(newest)
	assertions.Equal(sql.NullInt64{Int64: 73, Valid: true}, olderGen, "older block renders senders by ID and stays stamped")
	assertions.Equal(olderBefore, olderAfterName, "older block keeps its embedding revision")
	assertions.False(newestGen.Valid, "newest block must rebuild for the newly supported name")
	assertions.Greater(newestAfterName, newestBefore, "newest block must advance its embedding revision")
}
