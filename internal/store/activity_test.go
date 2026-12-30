package store_test

import (
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/activity"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/activityrecord"
	"go.kenn.io/msgvault/internal/store/activityrepo"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/activityfixture"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

var activityTableColumns = map[string][]string{
	"activity_events": {
		"message_id", "ref_kind", "source_id", "conversation_id", "channel",
		"occurred_at", "date_origin", "date_precision", "timezone",
		"utc_offset_minutes", "local_date", "direction", "owner_source_id",
		"owner_address", "projected_last_modified", "projected_identity_revision",
		"projected_account_identity_revision", "created_at",
	},
	"activity_event_persons": {
		"message_id", "person_id", "role", "evidence", "local_date",
	},
	"person_contact_state": {
		"person_id", "first_contact_at", "first_contact_message_id",
		"last_contact_at", "last_contact_message_id", "last_contact_channel",
		"last_contact_source_id", "last_contact_owner", "last_inbound_at",
		"last_inbound_message_id", "last_outbound_at", "last_outbound_message_id",
		"interaction_count", "identity_revision", "account_identity_revision",
		"dirty_at", "computed_at",
	},
	"activity_projection_queue": {
		"message_id", "revision", "processed_revision", "queued_at",
	},
}

func TestActivitySchemaHasPortableColumns(t *testing.T) {
	st := testutil.NewTestStore(t)

	for table, want := range activityTableColumns {
		t.Run(table, func(t *testing.T) {
			got := activityColumns(t, st, table)
			assert.Equal(t, want, got)
		})
	}
}

func TestMessageMutationsDurablyQueueProjection(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	messageID := f.CreateMessage("queue-message")
	initial := activityQueueRevision(t, f.Store, messageID)
	require.Positive(initial)

	_, err := activityfixture.Exec(t.Context(), f.Store,
		`UPDATE messages SET metadata = ? WHERE id = ?`, activityfixture.Touch("changed"), messageID)
	require.NoError(err)
	assert.Greater(activityQueueRevision(t, f.Store, messageID), initial)

	items, err := activityrepo.New(f.Store).ListActivityProjectionQueueContext(t.Context(), 10)
	require.NoError(err)
	require.Len(items, 1)
	assert.Equal(messageID, items[0].MessageID)
	assert.Equal(activityQueueRevision(t, f.Store, messageID), items[0].Revision)
}

func TestExistingMessageMutationQueuesBelowWatermark(t *testing.T) {
	f := storetest.New(t)
	messageID := f.CreateMessage("queue-below-watermark")
	require.NoError(t, activityrepo.New(f.Store).SetActivityWatermarkContext(t.Context(), messageID+1000))

	_, err := activityfixture.Exec(t.Context(), f.Store,
		`UPDATE messages SET metadata = ? WHERE id = ?`, activityfixture.Touch("repaired"), messageID)
	require.NoError(t, err)
	assert.Positive(t, activityQueueRevision(t, f.Store, messageID))
}

func TestActivitySchemaReinitKeepsQueueTriggers(t *testing.T) {
	f := storetest.New(t)
	messageID := f.CreateMessage("queue-after-reinit")
	before := activityQueueRevision(t, f.Store, messageID)

	require.NoError(t, f.Store.InitSchema())
	_, err := activityfixture.Exec(
		t.Context(),
		f.Store, `UPDATE messages SET metadata = ? WHERE id = ?`, activityfixture.Touch("after reinit"), messageID)
	require.NoError(t, err)
	assert.Greater(t, activityQueueRevision(t, f.Store, messageID), before)
}

func TestRecipientMutationsQueueOldAndNewMessages(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	firstMessageID := f.CreateMessage("queue-recipient-first")
	secondMessageID := f.CreateMessage("queue-recipient-second")
	participantID := f.EnsureParticipant("alice@example.com", "Alice", "example.com")
	firstBefore := activityQueueRevision(t, f.Store, firstMessageID)
	secondBefore := activityQueueRevision(t, f.Store, secondMessageID)

	require.NoError(f.Store.ReplaceMessageRecipients(
		firstMessageID, "to", []int64{participantID}, []string{"Alice"}))
	firstAfterInsert := activityQueueRevision(t, f.Store, firstMessageID)
	assert.Greater(firstAfterInsert, firstBefore)

	_, err := activityfixture.Exec(t.Context(), f.Store, `
		UPDATE message_recipients SET message_id = ? WHERE message_id = ? AND participant_id = ?
	`, secondMessageID, firstMessageID, participantID)
	require.NoError(err)
	assert.Greater(activityQueueRevision(t, f.Store, firstMessageID), firstAfterInsert)
	assert.Greater(activityQueueRevision(t, f.Store, secondMessageID), secondBefore)

	secondAfterMove := activityQueueRevision(t, f.Store, secondMessageID)
	require.NoError(f.Store.ReplaceMessageRecipients(secondMessageID, "to", nil, nil))
	assert.Greater(activityQueueRevision(t, f.Store, secondMessageID), secondAfterMove)
}

func TestConversationMemberMutationsQueueEveryAffectedMessage(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	firstMessageID := f.CreateMessage("queue-member-first")
	secondMessageID := f.CreateMessage("queue-member-second")
	otherConversationID, err := f.Store.EnsureConversation(
		t.Context(),
		f.Source.ID, "other-thread", "Other Thread")
	require.NoError(err)
	otherMessageID, err := f.Store.UpsertMessage(&store.Message{
		ConversationID:  otherConversationID,
		SourceID:        f.Source.ID,
		SourceMessageID: "queue-member-other",
		MessageType:     "email",
	})
	require.NoError(err)
	participantID := f.EnsureParticipant("bob@example.com", "Bob", "example.com")

	firstBefore := activityQueueRevision(t, f.Store, firstMessageID)
	secondBefore := activityQueueRevision(t, f.Store, secondMessageID)
	otherBefore := activityQueueRevision(t, f.Store, otherMessageID)
	require.NoError(f.Store.EnsureConversationParticipant(
		f.ConvID, participantID, "member"))
	expandActivityConversations(t, f.Store)
	firstAfterInsert := activityQueueRevision(t, f.Store, firstMessageID)
	secondAfterInsert := activityQueueRevision(t, f.Store, secondMessageID)
	assert.Greater(firstAfterInsert, firstBefore)
	assert.Greater(secondAfterInsert, secondBefore)

	_, err = activityfixture.Exec(t.Context(), f.Store, `
		UPDATE conversation_participants SET conversation_id = ?
		WHERE conversation_id = ? AND participant_id = ?
	`, otherConversationID, f.ConvID, participantID)
	require.NoError(err)
	expandActivityConversations(t, f.Store)
	assert.Greater(activityQueueRevision(t, f.Store, firstMessageID), firstAfterInsert)
	assert.Greater(activityQueueRevision(t, f.Store, secondMessageID), secondAfterInsert)
	assert.Greater(activityQueueRevision(t, f.Store, otherMessageID), otherBefore)

	otherAfterMove := activityQueueRevision(t, f.Store, otherMessageID)
	_, err = activityfixture.Exec(t.Context(), f.Store, `
		DELETE FROM conversation_participants
		WHERE conversation_id = ? AND participant_id = ?
	`, otherConversationID, participantID)
	require.NoError(err)
	expandActivityConversations(t, f.Store)
	assert.Greater(activityQueueRevision(t, f.Store, otherMessageID), otherAfterMove)
}

func TestConversationTypeMutationReopensEveryAffectedActivityCandidate(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	sent := time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC)
	first := f.NewMessage().
		WithSourceMessageID("queue-conversation-type-first").
		WithSentAt(sent).
		Create(t, f.Store)
	second := f.NewMessage().
		WithSourceMessageID("queue-conversation-type-second").
		WithSentAt(sent).
		Create(t, f.Store)
	for _, messageID := range []int64{first, second} {
		_, err := activityfixture.Exec(t.Context(), f.Store, `
			UPDATE activity_projection_queue SET processed_revision = revision
			WHERE message_id = ?
		`, messageID)
		require.NoError(err)
	}

	conversationID, err := f.Store.EnsureConversationWithType(
		f.Source.ID, "default-thread", "group_chat", "Default Thread")
	require.NoError(err)
	assert.Equal(f.ConvID, conversationID)

	candidates, err := activityrepo.New(f.Store).LoadQueuedActivityCandidatesContext(t.Context(), 10)
	require.NoError(err)
	require.Len(candidates, 2)
	assert.Equal([]int64{first, second},
		[]int64{candidates[0].MessageID, candidates[1].MessageID})
	for _, candidate := range candidates {
		require.NotNil(candidate.ConversationID)
		assert.Equal(f.ConvID, *candidate.ConversationID)
		assert.Equal("group_chat", candidate.ConversationType)
		assert.Equal(activityrecord.ChannelChat, activityrecord.Classify(candidate, 25).Channel)
		assert.Greater(candidate.Queue.Revision, candidate.Queue.ProcessedRevision)
	}
}

func TestGmailChatConversationProjectsChatActivity(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f, personID := activityfixture.New(t)
	occurredAt := time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC)
	conversationID, err := f.Store.EnsureConversationWithType(
		f.Source.ID, "default-thread", "chat", "Default Thread")
	require.NoError(err)
	require.Equal(f.ConvID, conversationID)
	messageID := f.NewMessage().
		WithSourceMessageID("gmail-chat-activity").
		WithSentAt(occurredAt).
		Create(t, f.Store)

	candidates, err := activityrepo.New(f.Store).LoadQueuedActivityCandidatesContext(t.Context(), 10)
	require.NoError(err)
	require.Len(candidates, 1)
	assert.Equal(messageID, candidates[0].MessageID)
	assert.Equal("chat", candidates[0].ConversationType)
	classification := activityrecord.Classify(candidates[0], 25)
	assert.Equal(activityrecord.ChannelChat, classification.Channel)

	projection := activityfixture.FromCandidate(
		t, candidates[0], personID, occurredAt)
	projection.Event.Channel = activityrecord.ChannelChat
	_, err = activityrepo.New(f.Store).ProjectActivityBatchContext(
		t.Context(), []activityrepo.Projection{projection})
	require.NoError(err)
	state, err := f.Store.ContactStateContext(t.Context(), personID, occurredAt)
	require.NoError(err)
	assert.Equal(activityrecord.ChannelChat, state.LastContactChannel)
}

func TestProcessedActivityQueueRowsReopenWithoutRevisionABA(t *testing.T) {
	t.Run("message mutation", func(t *testing.T) {
		f := storetest.New(t)
		messageID := f.CreateMessage("queue-processed-message")
		assertActivityQueueReopensAfterProcessed(t, f.Store, messageID, func() error {
			_, err := activityfixture.Exec(t.Context(), f.Store,
				`UPDATE messages SET metadata = ? WHERE id = ?`, activityfixture.Touch("changed"), messageID)
			return err
		})
	})

	t.Run("recipient mutation", func(t *testing.T) {
		f := storetest.New(t)
		messageID := f.CreateMessage("queue-processed-recipient")
		participantID := f.EnsureParticipant(
			"processed-recipient@example.com", "Processed Recipient", "example.com")
		assertActivityQueueReopensAfterProcessed(t, f.Store, messageID, func() error {
			return f.Store.ReplaceMessageRecipients(
				messageID, "to", []int64{participantID}, []string{"Processed Recipient"})
		})
	})

	t.Run("conversation member mutation", func(t *testing.T) {
		f := storetest.New(t)
		messageID := f.CreateMessage("queue-processed-member")
		participantID := f.EnsureParticipant(
			"processed-member@example.com", "Processed Member", "example.com")
		assertActivityQueueReopensAfterProcessed(t, f.Store, messageID, func() error {
			if err := f.Store.EnsureConversationParticipant(f.ConvID, participantID, "member"); err != nil {
				return err
			}
			expandActivityConversations(t, f.Store)
			return nil
		})
	})
}

func TestActivityProjectionQueueRejectsInvalidProcessedRevision(t *testing.T) {
	f := storetest.New(t)
	messageID := f.CreateMessage("queue-invalid-processed-revision")

	_, err := activityfixture.Exec(t.Context(), f.Store, `
		UPDATE activity_projection_queue SET processed_revision = -1
		WHERE message_id = ?
	`, messageID)
	require.Error(t, err)

	_, err = activityfixture.Exec(t.Context(), f.Store, `
		UPDATE activity_projection_queue SET processed_revision = revision + 1
		WHERE message_id = ?
	`, messageID)
	require.Error(t, err)
}

func TestHardMessageDeleteCascadesProjectionQueue(t *testing.T) {
	f := storetest.New(t)
	messageID := f.CreateMessage("queue-cascade")
	require.Positive(t, activityQueueRevision(t, f.Store, messageID))

	_, err := activityfixture.Exec(t.Context(), f.Store, `DELETE FROM messages WHERE id = ?`, messageID)
	require.NoError(t, err)
	assert.Zero(t, activityQueueRows(t, f.Store, messageID))
}

func TestDirectActivityLinkHardCascadeMarksExistingContactStateDirty(t *testing.T) {
	f, personID, messageID := activityLinkFixture(t, activityrecord.EvidenceDirect)

	_, err := activityfixture.Exec(t.Context(), f.Store,
		`DELETE FROM messages WHERE id = ?`, messageID)
	require.NoError(t, err)

	var dirtyAt sql.NullTime
	require.NoError(t, activityfixture.QueryRow(t.Context(), f.Store,
		`SELECT dirty_at FROM person_contact_state WHERE person_id = ?`, personID,
	).Scan(&dirtyAt))
	assert.True(t, dirtyAt.Valid)
}

func TestCoPresenceActivityLinkDeleteDoesNotDirtyContactState(t *testing.T) {
	f, personID, messageID := activityLinkFixture(t, activityrecord.EvidenceCoPresence)

	_, err := activityfixture.Exec(t.Context(), f.Store,
		`DELETE FROM activity_event_persons WHERE message_id = ? AND person_id = ?`,
		messageID, personID)
	require.NoError(t, err)

	var dirtyAt sql.NullTime
	require.NoError(t, activityfixture.QueryRow(t.Context(), f.Store,
		`SELECT dirty_at FROM person_contact_state WHERE person_id = ?`, personID,
	).Scan(&dirtyAt))
	assert.False(t, dirtyAt.Valid)
}

func TestDirectLinkCascadeDoesNotResurrectContactStateDuringPersonDelete(t *testing.T) {
	require := require.New(t)
	f, personID, _ := activityLinkFixture(t, activityrecord.EvidenceDirect)
	_, err := activityfixture.Exec(
		t.Context(),
		f.Store, `DELETE FROM person_contact_state WHERE person_id = ?`, personID)
	require.NoError(err)

	_, err = activityfixture.Exec(t.Context(), f.Store, `DELETE FROM persons WHERE id = ?`, personID)
	require.NoError(err)

	var rows int
	require.NoError(activityfixture.QueryRow(t.Context(), f.Store,
		`SELECT COUNT(*) FROM person_contact_state WHERE person_id = ?`, personID,
	).Scan(&rows))
	assert.Zero(t, rows)
}

func TestActivityEventPersonAllowsOnlyOneStablePersonReference(t *testing.T) {
	f, personID, messageID := activityLinkFixture(t, activityrecord.EvidenceDirect)

	_, err := activityfixture.Exec(t.Context(), f.Store, `
		INSERT INTO activity_event_persons (message_id, person_id, role, evidence, local_date)
		VALUES (?, ?, ?, ?, ?)
	`, messageID, personID, activityrecord.RoleAddressed, activityrecord.EvidenceDirect, "2026-07-30")
	require.Error(t, err)
}

func TestActivitySchemaRejectsInvalidEnumAndDateValues(t *testing.T) {
	tests := []struct {
		name      string
		refKind   string
		channel   string
		origin    string
		precision string
		timezone  string
		offset    int
		localDate string
		direction string
	}{
		{
			name: "ref kind", refKind: "note", channel: "email",
			origin: "sent_at", precision: "timestamp", timezone: "UTC",
			localDate: "2026-07-30", direction: "inbound",
		},
		{
			name: "channel", refKind: "message", channel: "fax",
			origin: "sent_at", precision: "timestamp", timezone: "UTC",
			localDate: "2026-07-30", direction: "inbound",
		},
		{
			name: "origin", refKind: "message", channel: "email",
			origin: "edited_at", precision: "timestamp", timezone: "UTC",
			localDate: "2026-07-30", direction: "inbound",
		},
		{
			name: "precision", refKind: "message", channel: "email",
			origin: "sent_at", precision: "minute", timezone: "UTC",
			localDate: "2026-07-30", direction: "inbound",
		},
		{
			name: "empty timezone", refKind: "message", channel: "email",
			origin: "sent_at", precision: "timestamp",
			localDate: "2026-07-30", direction: "inbound",
		},
		{
			name: "offset", refKind: "message", channel: "email",
			origin: "sent_at", precision: "timestamp", timezone: "UTC",
			offset: 841, localDate: "2026-07-30", direction: "inbound",
		},
		{
			name: "date shape", refKind: "message", channel: "email",
			origin: "sent_at", precision: "timestamp", timezone: "UTC",
			localDate: "20260730", direction: "inbound",
		},
		{
			name: "direction", refKind: "message", channel: "email",
			origin: "sent_at", precision: "timestamp", timezone: "UTC",
			localDate: "2026-07-30", direction: "sideways",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			f := storetest.New(t)
			messageID := f.CreateMessage("invalid-" + test.name)
			_, err := activityfixture.Exec(t.Context(), f.Store, `
				INSERT INTO activity_events (
					message_id, ref_kind, source_id, channel, occurred_at,
					date_origin, date_precision, timezone, utc_offset_minutes,
					local_date, direction, owner_address, projected_last_modified,
					projected_identity_revision, projected_account_identity_revision
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', ?, 1, 1)
			`, messageID, test.refKind, f.Source.ID, test.channel,
				time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC),
				test.origin, test.precision, test.timezone, test.offset,
				test.localDate, test.direction,
				time.Date(2026, 7, 30, 13, 0, 0, 0, time.UTC))
			require.Error(t, err)
		})
	}
}

func TestActivitySchemaRejectsInvalidRoleAndEvidence(t *testing.T) {
	tests := []struct {
		name     string
		role     string
		evidence string
	}{
		{name: "role", role: "spectator", evidence: "direct"},
		{name: "evidence", role: "sender", evidence: "hearsay"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			f, personID, messageID := activityLinkFixture(t, activityrecord.EvidenceDirect)
			_, err := activityfixture.Exec(t.Context(), f.Store, `
				UPDATE activity_event_persons SET role = ?, evidence = ?
				WHERE message_id = ? AND person_id = ?
			`, test.role, test.evidence, messageID, personID)
			require.Error(t, err)
		})
	}
}

func TestActivitySchemaRejectsNonDigitLocalDates(t *testing.T) {
	t.Run("activity event", func(t *testing.T) {
		f := storetest.New(t)
		messageID := f.CreateMessage("invalid-event-date-digits")
		now := time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC)

		_, err := activityfixture.Exec(t.Context(), f.Store, `
			INSERT INTO activity_events (
				message_id, ref_kind, source_id, channel, occurred_at, date_origin,
				date_precision, timezone, utc_offset_minutes, local_date, direction,
				owner_address, projected_last_modified, projected_identity_revision,
				projected_account_identity_revision
			) VALUES (?, 'message', ?, 'email', ?, 'sent_at', 'timestamp',
				'UTC', 0, 'nope-no-pe', 'inbound', '', ?, 1, 1)
		`, messageID, f.Source.ID, now, now)
		require.Error(t, err)
	})

	t.Run("activity event person", func(t *testing.T) {
		f, personID, messageID := activityLinkFixture(t, activityrecord.EvidenceDirect)

		_, err := activityfixture.Exec(t.Context(), f.Store, `
			UPDATE activity_event_persons SET local_date = ?
			WHERE message_id = ? AND person_id = ?
		`, "nope-no-pe", messageID, personID)
		require.Error(t, err)
	})
}

func activityColumns(t *testing.T, st *store.Store, table string) []string {
	t.Helper()
	var (
		rows *sql.Rows
		err  error
	)
	if st.IsPostgreSQL() {
		rows, err = st.DB().QueryContext(t.Context(), st.Rebind(`
			SELECT column_name
			FROM information_schema.columns
			WHERE table_schema = current_schema() AND table_name = ?
			ORDER BY ordinal_position
		`), table)
	} else {
		rows, err = st.DB().QueryContext(
			t.Context(),
			fmt.Sprintf(`SELECT name FROM pragma_table_info('%s') ORDER BY cid`, table))
	}
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()

	var columns []string
	for rows.Next() {
		var column string
		require.NoError(t, rows.Scan(&column))
		columns = append(columns, column)
	}
	require.NoError(t, rows.Err())
	return columns
}

func activityQueueRevision(t *testing.T, st *store.Store, messageID int64) int64 {
	t.Helper()
	var revision int64
	require.NoError(t, activityfixture.QueryRow(t.Context(), st,
		`SELECT revision FROM activity_projection_queue WHERE message_id = ?`, messageID,
	).Scan(&revision))
	return revision
}

func activityQueueRows(t *testing.T, st *store.Store, messageID int64) int {
	t.Helper()
	var count int
	require.NoError(t, activityfixture.QueryRow(t.Context(), st,
		`SELECT COUNT(*) FROM activity_projection_queue WHERE message_id = ?`, messageID,
	).Scan(&count))
	return count
}

func assertActivityQueueReopensAfterProcessed(
	t *testing.T, st *store.Store, messageID int64, mutate func() error,
) {
	t.Helper()
	assert := assert.New(t)
	require := require.New(t)
	ctx := t.Context()

	oldToken := activityQueueRevision(t, st, messageID)
	_, err := activityfixture.Exec(t.Context(), st, `
		UPDATE activity_projection_queue SET processed_revision = revision
		WHERE message_id = ?
	`, messageID)
	require.NoError(err)

	items, err := activityrepo.New(st).ListActivityProjectionQueueContext(ctx, 10)
	require.NoError(err)
	assert.Empty(items)

	require.NoError(mutate())
	revision, processedRevision := activityfixture.QueueState(t, st, messageID)
	assert.Equal(oldToken, processedRevision)
	assert.Greater(revision, processedRevision)
	assert.NotEqual(oldToken, revision)

	items, err = activityrepo.New(st).ListActivityProjectionQueueContext(ctx, 10)
	require.NoError(err)
	require.Len(items, 1)
	assert.Equal(messageID, items[0].MessageID)
	assert.Equal(revision, items[0].Revision)
}

func activityLinkFixture(
	t *testing.T, evidence activityrecord.Evidence,
) (*storetest.Fixture, int64, int64) {
	t.Helper()
	f := storetest.New(t)
	participantID := f.EnsureParticipant("carol@example.com", "Carol", "example.com")
	person, created, err := f.Store.CreatePersonFromParticipant(participantID)
	require.NoError(t, err)
	require.True(t, created)
	messageID := f.CreateMessage("activity-link")
	now := time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC)
	_, err = activityfixture.Exec(t.Context(), f.Store, `
		INSERT INTO activity_events (
			message_id, ref_kind, source_id, channel, occurred_at, date_origin,
			date_precision, timezone, utc_offset_minutes, local_date, direction,
			owner_address, projected_last_modified, projected_identity_revision,
			projected_account_identity_revision
		) VALUES (?, 'message', ?, 'email', ?, 'sent_at', 'timestamp',
			'UTC', 0, '2026-07-30', 'inbound', '', ?, 1, 1)
	`, messageID, f.Source.ID, now, now)
	require.NoError(t, err)
	_, err = activityfixture.Exec(t.Context(), f.Store, `
		INSERT INTO activity_event_persons (message_id, person_id, role, evidence, local_date)
		VALUES (?, ?, 'sender', ?, '2026-07-30')
	`, messageID, person.ID, evidence)
	require.NoError(t, err)
	_, err = activityfixture.Exec(t.Context(), f.Store, `
		INSERT INTO person_contact_state (person_id, interaction_count)
		VALUES (?, 1)
	`, person.ID)
	require.NoError(t, err)
	return f, person.ID, messageID
}

func TestLoadActivityCandidateResolvesSourceOwnersWithoutDuplicateCounterparts(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	sent := time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC)

	sender := f.EnsureParticipant("sender@example.com", "Sender", "example.com")
	person, created, err := f.Store.CreatePersonFromParticipant(sender)
	require.NoError(err)
	require.True(created)
	owner := f.EnsureParticipant("owner@example.com", "Owner", "example.com")
	require.NoError(f.Store.SetParticipantIdentifier(owner, "email", "owner-alias@example.com"))
	require.NoError(f.Store.AddAccountIdentity(f.Source.ID, "owner@example.com", "manual"))
	require.NoError(f.Store.AddAccountIdentity(f.Source.ID, "owner-alias@example.com", "manual"))

	otherSource, err := f.Store.GetOrCreateSource("gmail", "other-source@example.com")
	require.NoError(err)
	otherSourceOwner := f.EnsureParticipant("other-owner@example.com", "Other", "example.com")
	require.NoError(f.Store.AddAccountIdentity(otherSource.ID, "other-owner@example.com", "manual"))

	messageID := f.NewMessage().
		WithSourceMessageID("candidate-owner-resolution").
		WithSentAt(sent).
		Create(t, f.Store)
	require.NoError(f.Store.ReplaceMessageRecipients(
		messageID, "from", []int64{sender}, []string{"Sender"}))
	require.NoError(f.Store.ReplaceMessageRecipients(
		messageID, "to", []int64{owner, otherSourceOwner}, []string{"Owner", "Other"}))

	candidates, err := activityrepo.New(f.Store).LoadQueuedActivityCandidatesContext(t.Context(), 10)
	require.NoError(err)
	require.Len(candidates, 1)
	got := candidates[0]
	require.Len(got.Counterparts, 3, "multiple matching account identities must not duplicate a participant")

	byParticipant := make(map[int64]activityrecord.Counterpart, len(got.Counterparts))
	for _, counterpart := range got.Counterparts {
		byParticipant[counterpart.ParticipantID] = counterpart
	}
	require.NotNil(byParticipant[sender].PersonID)
	assert.Equal(person.ID, *byParticipant[sender].PersonID)
	assert.True(byParticipant[owner].IsOwner)
	assert.Equal("owner@example.com", byParticipant[owner].OwnerAddress,
		"fallback attribution uses the participant's primary email when present")
	assert.False(byParticipant[otherSourceOwner].IsOwner,
		"an identity confirmed for another source cannot make this message outbound")

	identityRevision, err := f.Store.IdentityRevision()
	require.NoError(err)
	accountIdentityRevision, err := f.Store.AccountIdentityRevision()
	require.NoError(err)
	assert.Equal(identityRevision, got.IdentityRevision)
	assert.Equal(accountIdentityRevision, got.AccountIdentityRevision)
}

func TestActivityAttributionMatchesCanonicalMessageIdentityRules(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	sent := time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC)

	persist := func(sourceMessageID string, sender, recipient int64, envelopes []string) int64 {
		t.Helper()
		message := f.NewMessage().
			WithSourceMessageID(sourceMessageID).
			WithSentAt(sent).
			Build()
		message.SenderID = sql.NullInt64{Int64: sender, Valid: true}
		fromNames := make([]string, len(envelopes))
		messageID, err := f.Store.PersistMessage(&store.MessagePersistData{
			Message: message,
			Recipients: []store.RecipientSet{
				{
					Type:           "from",
					ParticipantIDs: slices.Repeat([]int64{sender}, len(envelopes)),
					DisplayNames:   fromNames,
					EmailAddresses: envelopes,
				},
				{
					Type:           "to",
					ParticipantIDs: []int64{recipient},
					DisplayNames:   []string{"Recipient"},
				},
			},
		})
		require.NoError(err)
		return messageID
	}
	counterpart := func(candidate activityrecord.Candidate, recipientType string, participantID int64) activityrecord.Counterpart {
		t.Helper()
		for _, value := range candidate.Counterparts {
			if value.RecipientType == recipientType && value.ParticipantID == participantID {
				return value
			}
		}
		require.Failf("missing counterpart", "missing %s counterpart for participant %d",
			recipientType, participantID)
		return activityrecord.Counterpart{}
	}

	owner := f.EnsureParticipant("owner@example.test", "Owner", "example.test")
	recipient := f.EnsureParticipant("recipient@example.test", "Recipient", "example.test")
	require.NoError(f.Store.AddAccountIdentity(f.Source.ID, "owner@example.test", "manual"))

	// A non-empty envelope is authoritative. The current participant email
	// must not turn a message sent from another address into an outbound event.
	envelopeID := persist("activity-envelope-authority", owner, recipient,
		[]string{"outside@example.test"})
	candidates, err := activityrepo.New(f.Store).LoadActivityCandidatesByIDContext(t.Context(), []int64{envelopeID})
	require.NoError(err)
	require.Len(candidates, 1)
	sender := counterpart(candidates[0], "from", owner)
	assert.False(sender.IsOwner)
	assert.Equal(activityrecord.DirectionObserved,
		activityrecord.Classify(candidates[0], 25).Direction)

	// An email-typed identifier is a legacy fallback only when the
	// participant has no primary email address.
	emailOnly, err := f.Store.EnsureParticipantByIdentifier(
		"email", "send-as@example.test", "Send As")
	require.NoError(err)
	require.NoError(f.Store.AddAccountIdentity(
		f.Source.ID, "SEND-AS@EXAMPLE.TEST", "manual"))
	emailID := persist("activity-email-identifier", emailOnly, recipient, []string{""})
	candidates, err = activityrepo.New(f.Store).LoadActivityCandidatesByIDContext(t.Context(), []int64{emailID})
	require.NoError(err)
	require.Len(candidates, 1)
	assert.True(counterpart(candidates[0], "from", emailOnly).IsOwner)

	// Non-email identifiers keep exact comparison semantics, including their
	// service/scope-shaped values.
	matrix, err := f.Store.EnsureParticipantByIdentifier(
		"matrix", "@owner:example.test", "Matrix Owner")
	require.NoError(err)
	require.NoError(f.Store.AddAccountIdentity(
		f.Source.ID, "@owner:example.test", "manual"))
	matrixID := persist("activity-scoped-identifier", matrix, recipient, []string{""})
	candidates, err = activityrepo.New(f.Store).LoadActivityCandidatesByIDContext(t.Context(), []int64{matrixID})
	require.NoError(err)
	require.Len(candidates, 1)
	assert.True(counterpart(candidates[0], "from", matrix).IsOwner)

	// Multiple envelope aliases for one participant collapse before the
	// activity classifier sees them. Matching one alias still gives one owner
	// counterpart and therefore cannot reverse direction or inflate audience.
	duplicateID := persist("activity-duplicate-envelope", owner, recipient,
		[]string{"outside@example.test", "owner@example.test"})
	candidates, err = activityrepo.New(f.Store).LoadActivityCandidatesByIDContext(t.Context(), []int64{duplicateID})
	require.NoError(err)
	require.Len(candidates, 1)
	assert.Len(candidates[0].Counterparts, 2)
	assert.True(counterpart(candidates[0], "from", owner).IsOwner)
	assert.Equal(activityrecord.DirectionOutbound,
		activityrecord.Classify(candidates[0], 1).Direction)
}

func TestLoadActivityCandidateUsesRecipientsBeforeConversationMembers(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	sent := time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC)
	recipient := f.EnsureParticipant("recipient@example.com", "Recipient", "example.com")
	member := f.EnsureParticipant("member@example.com", "Member", "example.com")
	messageID := f.NewMessage().WithSentAt(sent).Create(t, f.Store)
	require.NoError(f.Store.EnsureConversationParticipant(f.ConvID, member, "member"))
	require.NoError(f.Store.ReplaceMessageRecipients(
		messageID, "to", []int64{recipient}, []string{"Recipient"}))

	candidates, err := activityrepo.New(f.Store).LoadQueuedActivityCandidatesContext(t.Context(), 10)
	require.NoError(err)
	require.Len(candidates, 1)
	require.Len(candidates[0].Counterparts, 1)
	assert.Equal(recipient, candidates[0].Counterparts[0].ParticipantID)
	assert.Equal("to", candidates[0].Counterparts[0].RecipientType)
}

func TestLoadActivityCandidateFallsBackToConversationMembers(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	sent := time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC)
	member := f.EnsureParticipant("member@example.com", "Member", "example.com")
	person, created, err := f.Store.CreatePersonFromParticipant(member)
	require.NoError(err)
	require.True(created)
	messageID := f.NewMessage().WithSentAt(sent).Create(t, f.Store)
	require.NoError(f.Store.EnsureConversationParticipant(f.ConvID, member, "member"))

	candidates, err := activityrepo.New(f.Store).LoadQueuedActivityCandidatesContext(t.Context(), 10)
	require.NoError(err)
	require.Len(candidates, 1)
	require.Len(candidates[0].Counterparts, 1)
	got := candidates[0].Counterparts[0]
	assert.Equal(messageID, candidates[0].MessageID)
	assert.Equal(member, got.ParticipantID)
	assert.Equal("member", got.RecipientType)
	require.NotNil(got.PersonID)
	assert.Equal(person.ID, *got.PersonID)
}

func TestLoadActivityCandidateSynthesizesSenderWithoutFromRecipient(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	sent := time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC)
	sender := f.EnsureParticipant("sender-only@example.com", "Sender Only", "example.com")
	person, created, err := f.Store.CreatePersonFromParticipant(sender)
	require.NoError(err)
	require.True(created)

	message := f.NewMessage().WithSentAt(sent).Build()
	message.SenderID = sql.NullInt64{Int64: sender, Valid: true}
	messageID, err := f.Store.PersistMessage(&store.MessagePersistData{
		Message: message,
	})
	require.NoError(err)

	candidates, err := activityrepo.New(f.Store).LoadActivityCandidatesByIDContext(
		t.Context(), []int64{messageID})
	require.NoError(err)
	require.Len(candidates, 1)
	require.Len(candidates[0].Counterparts, 1)
	got := candidates[0].Counterparts[0]
	assert.Equal(sender, got.ParticipantID)
	assert.Equal("from", got.RecipientType)
	require.NotNil(got.PersonID)
	assert.Equal(person.ID, *got.PersonID)
}

func TestLoadActivityCandidateKeepsConversationFallbackWithSenderMention(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	sent := time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC)
	sender := f.EnsureParticipant("sender-mention@example.com", "Sender Mention", "example.com")
	member := f.EnsureParticipant("conversation-member@example.com", "Conversation Member", "example.com")
	memberPerson, created, err := f.Store.CreatePersonFromParticipant(member)
	require.NoError(err)
	require.True(created)
	mention := f.EnsureParticipant("mentioned@example.com", "Mentioned", "example.com")
	require.NoError(f.Store.EnsureConversationParticipant(f.ConvID, member, "member"))

	message := f.NewMessage().WithSentAt(sent).Build()
	message.SenderID = sql.NullInt64{Int64: sender, Valid: true}
	messageID, err := f.Store.PersistMessage(&store.MessagePersistData{
		Message: message,
		Recipients: []store.RecipientSet{
			{Type: "mention", ParticipantIDs: []int64{mention}},
		},
	})
	require.NoError(err)

	candidates, err := activityrepo.New(f.Store).LoadActivityCandidatesByIDContext(
		t.Context(), []int64{messageID})
	require.NoError(err)
	require.Len(candidates, 1)
	byType := make(map[string]activityrecord.Counterpart, len(candidates[0].Counterparts))
	for _, counterpart := range candidates[0].Counterparts {
		byType[counterpart.RecipientType] = counterpart
	}
	require.Contains(byType, "from")
	assert.Equal(sender, byType["from"].ParticipantID)
	require.Contains(byType, "mention")
	assert.Equal(mention, byType["mention"].ParticipantID)
	require.Contains(byType, "member")
	assert.Equal(member, byType["member"].ParticipantID)
	require.NotNil(byType["member"].PersonID)
	assert.Equal(memberPerson.ID, *byType["member"].PersonID)
}

func TestLoadActivityCandidatePreservesBakedSenderOwnerFallback(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	sent := time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC)
	sender := f.EnsureParticipant("legacy-owner@example.com", "Owner", "example.com")
	messageID := f.NewMessage().
		WithSentAt(sent).
		WithIsFromMe(true).
		Create(t, f.Store)
	require.NoError(f.Store.ReplaceMessageRecipients(
		messageID, "from", []int64{sender}, []string{"Owner"}))

	candidates, err := activityrepo.New(f.Store).LoadQueuedActivityCandidatesContext(t.Context(), 10)
	require.NoError(err)
	require.Len(candidates, 1)
	require.Len(candidates[0].Counterparts, 1)
	assert.True(candidates[0].Counterparts[0].IsOwner,
		"is_from_me remains an owner signal when no account identity row exists")
}

func TestQueuedActivityCandidateEligibilitySupportsRetractionAndRestoration(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(t *testing.T, f *storetest.Fixture, messageID int64)
	}{
		{
			name: "dedup soft delete",
			mutate: func(t *testing.T, f *storetest.Fixture, messageID int64) {
				t.Helper()
				_, err := activityfixture.Exec(t.Context(), f.Store,
					`UPDATE messages SET deleted_at = CURRENT_TIMESTAMP WHERE id = ?`, messageID)
				require.NoError(t, err)
			},
		},
		{
			name: "source soft delete",
			mutate: func(t *testing.T, f *storetest.Fixture, messageID int64) {
				t.Helper()
				_, err := activityfixture.Exec(t.Context(), f.Store,
					`UPDATE messages SET deleted_from_source_at = CURRENT_TIMESTAMP WHERE id = ?`, messageID)
				require.NoError(t, err)
			},
		},
		{
			name: "cancelled calendar event",
			mutate: func(t *testing.T, f *storetest.Fixture, messageID int64) {
				t.Helper()
				_, err := activityfixture.Exec(t.Context(), f.Store,
					`UPDATE messages SET message_type = 'calendar_event' WHERE id = ?`, messageID)
				require.NoError(t, err)
				require.NoError(t, f.Store.SetMessageMetadata(messageID,
					sql.NullString{String: `{"status":"cancelled"}`, Valid: true}))
			},
		},
		{
			name: "missing timestamp",
			mutate: func(t *testing.T, f *storetest.Fixture, messageID int64) {
				t.Helper()
				_, err := activityfixture.Exec(t.Context(), f.Store, `
					UPDATE messages SET sent_at = NULL, received_at = NULL, internal_date = NULL
					WHERE id = ?
				`, messageID)
				require.NoError(t, err)
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			f := storetest.New(t)
			sent := time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC)
			messageID := f.NewMessage().WithSentAt(sent).Create(t, f.Store)
			_, err := activityfixture.Exec(t.Context(), f.Store, `
				UPDATE activity_projection_queue SET processed_revision = revision
				WHERE message_id = ?
			`, messageID)
			require.NoError(err)

			test.mutate(t, f, messageID)
			retraction, err := activityrepo.New(f.Store).LoadQueuedActivityCandidatesContext(t.Context(), 10)
			require.NoError(err)
			require.Len(retraction, 1)
			assert.False(retraction[0].Eligible)
			deletedRevision := retraction[0].Queue.Revision

			_, err = activityfixture.Exec(t.Context(), f.Store, `
				UPDATE messages
				SET deleted_at = NULL, deleted_from_source_at = NULL,
				    sent_at = ?, message_type = 'email', metadata = NULL
				WHERE id = ?
			`, sent, messageID)
			require.NoError(err)
			restored, err := activityrepo.New(f.Store).LoadQueuedActivityCandidatesContext(t.Context(), 10)
			require.NoError(err)
			require.Len(restored, 1)
			assert.True(restored[0].Eligible)
			assert.Greater(restored[0].Queue.Revision, deletedRevision)
		})
	}
}

func TestActivityCandidateDateOnlyRequiresExplicitAllDayMetadata(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	midnight := time.Date(2026, 7, 30, 0, 0, 0, 0, time.UTC)
	ordinary := f.NewMessage().
		WithSourceMessageID("candidate-midnight").
		WithSentAt(midnight).
		Create(t, f.Store)
	allDayMessage := f.NewMessage().
		WithSourceMessageID("candidate-all-day").
		WithSentAt(midnight).
		Build()
	allDayMessage.MessageType = "calendar_event"
	allDay, err := f.Store.UpsertMessage(allDayMessage)
	require.NoError(err)
	require.NoError(f.Store.SetMessageMetadata(allDay,
		sql.NullString{String: `{"all_day":true}`, Valid: true}))

	candidates, err := activityrepo.New(f.Store).LoadQueuedActivityCandidatesContext(t.Context(), 10)
	require.NoError(err)
	require.Len(candidates, 2)
	byID := make(map[int64]activityrecord.Candidate, len(candidates))
	for _, candidate := range candidates {
		byID[candidate.MessageID] = candidate
	}
	assert.False(byID[ordinary].DateOnly, "midnight alone is still timestamp precision")
	assert.True(byID[allDay].DateOnly)
}

func TestScanForActivityProjectionFindsForwardAndRevisionMismatchBelowWatermark(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	sent := time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC)
	staleID := f.NewMessage().
		WithSourceMessageID("candidate-stale").
		WithSentAt(sent).
		Create(t, f.Store)
	forwardID := f.NewMessage().
		WithSourceMessageID("candidate-forward").
		WithSentAt(sent).
		Create(t, f.Store)
	identityRevision, err := f.Store.IdentityRevision()
	require.NoError(err)
	accountRevision, err := f.Store.AccountIdentityRevision()
	require.NoError(err)
	_, err = activityfixture.Exec(t.Context(), f.Store, `
		INSERT INTO activity_events (
			message_id, ref_kind, source_id, channel, occurred_at, date_origin,
			date_precision, timezone, utc_offset_minutes, local_date, direction,
			owner_address, projected_last_modified, projected_identity_revision,
			projected_account_identity_revision
		)
		SELECT id, 'message', source_id, 'email', sent_at, 'sent_at', 'timestamp',
		       'UTC', 0, '2026-07-30', 'observed', '', last_modified, ?, ?
		FROM messages WHERE id = ?
	`, identityRevision, accountRevision, staleID)
	require.NoError(err)
	_, err = activityfixture.Exec(t.Context(), f.Store, `
		UPDATE activity_projection_queue SET processed_revision = revision
		WHERE message_id = ?
	`, staleID)
	require.NoError(err)
	_, err = activityfixture.Exec(t.Context(), f.Store,
		`DELETE FROM activity_projection_queue WHERE message_id = ?`, forwardID)
	require.NoError(err)
	require.NoError(f.Store.AddAccountIdentity(
		f.Source.ID, "new-owner@example.com", "manual"))
	require.NoError(activityrepo.New(f.Store).SetActivityWatermarkContext(t.Context(), forwardID+100))

	candidates, err := activityrepo.New(f.Store).ScanForActivityProjectionContext(t.Context(), 0, 10)
	require.NoError(err)
	require.Len(candidates, 2)
	assert.Equal([]int64{staleID, forwardID},
		[]int64{candidates[0].MessageID, candidates[1].MessageID})
	assert.True(candidates[0].Queue.Exists, "backstop observes retained queue rows")
	assert.Equal(candidates[0].Queue.Revision, candidates[0].Queue.ProcessedRevision,
		"the exact drained generation is part of the historical token")
	assert.False(candidates[1].Queue.Exists,
		"an absent legacy queue row remains distinguishable from revision zero")
	assert.Zero(candidates[1].Queue.Revision)
	assert.Zero(candidates[1].Queue.ProcessedRevision)
	assert.Greater(candidates[0].AccountIdentityRevision, accountRevision)

	afterStale, err := activityrepo.New(f.Store).ScanForActivityProjectionContext(t.Context(), staleID, 1)
	require.NoError(err)
	require.Len(afterStale, 1)
	assert.Equal(forwardID, afterStale[0].MessageID)
}

func TestScanForActivityProjectionSkipsDrainedEventlessIneligibleRows(t *testing.T) {
	require := require.New(t)
	f := storetest.New(t)
	sent := time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC)

	missingTimestamp := f.CreateMessage("candidate-drained-missing-timestamp")
	cancelledMessage := f.NewMessage().
		WithSourceMessageID("candidate-drained-cancelled").
		WithSentAt(sent).
		Build()
	cancelledMessage.MessageType = "calendar_event"
	cancelled, err := f.Store.UpsertMessage(cancelledMessage)
	require.NoError(err)
	require.NoError(f.Store.SetMessageMetadata(cancelled,
		sql.NullString{String: `{"status":"cancelled"}`, Valid: true}))
	deleted := f.NewMessage().
		WithSourceMessageID("candidate-drained-deleted").
		WithSentAt(sent).
		Create(t, f.Store)
	_, err = activityfixture.Exec(t.Context(), f.Store,
		`UPDATE messages SET deleted_at = CURRENT_TIMESTAMP WHERE id = ?`, deleted)
	require.NoError(err)

	for _, messageID := range []int64{missingTimestamp, cancelled, deleted} {
		_, err = activityfixture.Exec(t.Context(), f.Store, `
			UPDATE activity_projection_queue SET processed_revision = revision
			WHERE message_id = ?
		`, messageID)
		require.NoError(err)
	}

	candidates, err := activityrepo.New(f.Store).ScanForActivityProjectionContext(t.Context(), 0, 1)
	require.NoError(err)
	require.Empty(candidates,
		"drained eventless retractions are reconciled absence and cannot starve later work")

	later := f.NewMessage().
		WithSourceMessageID("candidate-after-drained-ineligible").
		WithSentAt(sent).
		Create(t, f.Store)
	candidates, err = activityrepo.New(f.Store).ScanForActivityProjectionContext(t.Context(), 0, 1)
	require.NoError(err)
	require.Len(candidates, 1)
	require.Equal(later, candidates[0].MessageID,
		"SQL must discard reconciled absences before applying the batch limit")
}

func TestScanForActivityProjectionReopensEventlessCandidateAfterRestoration(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	messageID := f.CreateMessage("candidate-restored-eventless")

	pending, err := activityrepo.New(f.Store).ScanForActivityProjectionContext(t.Context(), 0, 10)
	require.NoError(err)
	require.Len(pending, 1)
	assert.Equal(messageID, pending[0].MessageID)
	assert.False(pending[0].Eligible)

	_, err = activityfixture.Exec(t.Context(), f.Store, `
		UPDATE activity_projection_queue SET processed_revision = revision
		WHERE message_id = ?
	`, messageID)
	require.NoError(err)
	drained, err := activityrepo.New(f.Store).ScanForActivityProjectionContext(t.Context(), 0, 10)
	require.NoError(err)
	assert.Empty(drained)

	sent := time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC)
	_, err = activityfixture.Exec(t.Context(), f.Store,
		`UPDATE messages SET sent_at = ? WHERE id = ?`, sent, messageID)
	require.NoError(err)
	restored, err := activityrepo.New(f.Store).ScanForActivityProjectionContext(t.Context(), 0, 10)
	require.NoError(err)
	require.Len(restored, 1)
	assert.Equal(messageID, restored[0].MessageID)
	assert.True(restored[0].Eligible)
	assert.Greater(restored[0].Queue.Revision, restored[0].Queue.ProcessedRevision)
}

func TestLoadQueuedActivityCandidatesKeepsProjectedIneligibleRetractionDiscoverable(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	sent := time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC)
	messageID := f.NewMessage().
		WithSourceMessageID("candidate-projected-retraction").
		WithSentAt(sent).
		Create(t, f.Store)
	identityRevision, err := f.Store.IdentityRevision()
	require.NoError(err)
	accountRevision, err := f.Store.AccountIdentityRevision()
	require.NoError(err)
	_, err = activityfixture.Exec(t.Context(), f.Store, `
		INSERT INTO activity_events (
			message_id, ref_kind, source_id, channel, occurred_at, date_origin,
			date_precision, timezone, utc_offset_minutes, local_date, direction,
			owner_address, projected_last_modified, projected_identity_revision,
			projected_account_identity_revision
		)
		SELECT id, 'message', source_id, 'email', sent_at, 'sent_at', 'timestamp',
		       'UTC', 0, '2026-07-30', 'observed', '', last_modified, ?, ?
		FROM messages WHERE id = ?
	`, identityRevision, accountRevision, messageID)
	require.NoError(err)
	_, err = activityfixture.Exec(t.Context(), f.Store, `
		UPDATE activity_projection_queue SET processed_revision = revision
		WHERE message_id = ?
	`, messageID)
	require.NoError(err)
	_, err = activityfixture.Exec(t.Context(), f.Store,
		`UPDATE messages SET deleted_from_source_at = CURRENT_TIMESTAMP WHERE id = ?`, messageID)
	require.NoError(err)

	candidates, err := activityrepo.New(f.Store).LoadQueuedActivityCandidatesContext(t.Context(), 10)
	require.NoError(err)
	require.Len(candidates, 1)
	assert.Equal(messageID, candidates[0].MessageID)
	assert.False(candidates[0].Eligible)
	assert.Greater(candidates[0].Queue.Revision, candidates[0].Queue.ProcessedRevision)
}

func TestActivityDraftFlipRejectsLoadedProjection(t *testing.T) {
	for _, tc := range []struct {
		name string
		scan bool
	}{
		{name: "scan_rejects_stale_write", scan: true},
		{name: "requeue_on_draft_add_and_send_flip"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scan := tc.scan
			require := require.New(t)
			assert := assert.New(t)
			f, personID := activityfixture.New(t)
			at := time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC)
			id := f.NewMessage().WithSentAt(at).Create(t, f.Store)
			labels := f.EnsureLabels(map[string]string{"DRAFT": "Drafts", "SENT": "Sent"}, "system")
			if scan {
				require.NoError(f.Store.AddMessageLabels(t.Context(), id, []int64{labels["DRAFT"]}))
				require.NoError(f.Store.RemoveMessageLabels(t.Context(), id, []int64{labels["DRAFT"]}))
			}
			initial := activityfixture.ForMessage(t, f, id, personID, at)
			if scan {
				initial.Event = nil
			}
			_, err := activityrepo.New(f.Store).ProjectActivityBatchContext(t.Context(), []activityrepo.Projection{initial})
			require.NoError(err)
			var candidates []activityrecord.Candidate
			if scan {
				candidates, err = activityrepo.New(f.Store).ScanAllActivityCandidatesContext(t.Context(), 0, 10)
			} else {
				require.NoError(f.Store.AddMessageLabels(t.Context(), id, []int64{labels["DRAFT"]}))
				candidates, err = activityrepo.New(f.Store).LoadQueuedActivityCandidatesContext(t.Context(), 10)
			}
			require.NoError(err)
			require.Len(candidates, 1)
			old := activityfixture.FromCandidate(t, candidates[0], personID, at)
			if scan {
				require.Equal(candidates[0].Queue.Revision, candidates[0].Queue.ProcessedRevision)
				require.NoError(f.Store.AddMessageLabels(t.Context(), id, []int64{labels["DRAFT"]}))
			} else {
				require.False(candidates[0].Eligible)
				old.Event = nil
				_, err = f.Store.ReconcileMessageLabels(t.Context(), id, []int64{labels["SENT"]}, true)
				require.NoError(err)
			}
			if scan {
				_, err = activityrepo.New(f.Store).ProjectActivityBatchContext(t.Context(), []activityrepo.Projection{old})
				var stale *activityrepo.ErrProjectionStale
				require.ErrorAs(err, &stale)
			}
			if scan {
				candidates, err = activityrepo.New(f.Store).LoadActivityCandidatesByIDContext(t.Context(), []int64{id})
			} else {
				candidates, err = activityrepo.New(f.Store).LoadQueuedActivityCandidatesContext(t.Context(), 10)
			}
			require.NoError(err)
			require.Len(candidates, 1)
			assert.Equal(!scan, candidates[0].Eligible)
			if scan {
				assert.Equal(old.Token.Queue, candidates[0].Queue)
				assert.True(old.Token.LastModified.Equal(candidates[0].LastModified))
			}
			fresh := activityfixture.FromCandidate(t, candidates[0], personID, at)
			if scan {
				fresh.Event = nil
			}
			_, err = activityrepo.New(f.Store).ProjectActivityBatchContext(t.Context(), []activityrepo.Projection{fresh})
			require.NoError(err)
			if scan {
				var count int
				require.NoError(activityfixture.QueryRow(t.Context(), f.Store, `SELECT COUNT(*) FROM activity_events WHERE message_id = ?`, id).Scan(&count))
				assert.Zero(count)
			}
		})
	}
}

func TestActivityCandidateUsesLiveUnsentEvidence(t *testing.T) {
	for _, tc := range []struct {
		name            string
		sourceType      string
		labels          []string
		extraSQL        string
		metadata        string
		sqliteOnly      bool
		draftMembership bool
		unsent          bool
	}{
		{name: "draft", sourceType: "gmail", labels: []string{"DRAFT"}, unsent: true},
		{name: "draft_and_sent", sourceType: "gmail", labels: []string{"DRAFT", "SENT"}},
		{name: "gmail_record_and_sent", sourceType: "gmail", labels: []string{"SENT"}, extraSQL: `INSERT INTO gmail_drafts
			(draft_id, source_id, gmail_draft_id, current_message_id, current_gmail_message_id, thread_id, revision)
			SELECT 'draft', source_id, 'draft', id, 'message', 'thread', 1 FROM messages WHERE id = ?`},
		{name: "draft_and_imap_sent_origin", sourceType: "imap", labels: []string{"DRAFT"}, metadata: `{"imap_content_origin":"sent"}`, draftMembership: true},
		{name: "is_sent_false_with_imap_sent_origin", sourceType: "imap", labels: []string{"DRAFT"}, metadata: `{"imap_content_origin":"sent"}`, draftMembership: true, extraSQL: `UPDATE messages SET is_sent = FALSE WHERE id = ?`, unsent: true},
		{name: "former_draft", sourceType: "gmail", extraSQL: `UPDATE messages SET draft_authored = TRUE WHERE id = ?`},
		{name: "imap_flag", sourceType: "imap", draftMembership: true, unsent: true},
		{name: "is_sent_false", sourceType: "gmail", extraSQL: `UPDATE messages SET is_sent = FALSE WHERE id = ?`, unsent: true},
		{name: "malformed_metadata", sourceType: "gmail", labels: []string{"DRAFT"}, metadata: "invalid JSON", sqliteOnly: true, unsent: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.sqliteOnly {
				testutil.SkipIfPostgres(t, "PostgreSQL metadata rejects malformed JSON on write")
			}
			require := require.New(t)
			f, _ := activityfixture.New(t)
			_, err := activityfixture.Exec(t.Context(), f.Store, `UPDATE sources SET source_type = ? WHERE id = ?`, tc.sourceType, f.Source.ID)
			require.NoError(err)
			id := f.NewMessage().WithSentAt(time.Now()).Create(t, f.Store)
			var labels map[string]int64
			if tc.sourceType == "imap" {
				labels, err = f.Store.EnsureLabelsBatch(t.Context(), f.Source.ID, map[string]store.LabelInfo{
					"DRAFT": {Name: "Drafts", Type: "system", SystemRole: store.LabelSystemRoleDrafts},
					"SENT":  {Name: "Sent", Type: "system", SystemRole: store.LabelSystemRoleSent},
				})
				require.NoError(err)
			} else {
				labels = f.EnsureLabels(map[string]string{"DRAFT": "Drafts", "SENT": "Sent"}, "system")
			}
			for _, label := range tc.labels {
				require.NoError(f.Store.AddMessageLabels(t.Context(), id, []int64{labels[label]}))
			}
			if tc.draftMembership {
				_, err = activityfixture.Exec(t.Context(), f.Store, `INSERT INTO imap_message_memberships
					(source_id, mailbox, uidvalidity, uid, message_id, flags)
					VALUES (?, 'Drafts', 1, 1, ?, ?)`, f.Source.ID, id, `["\\Draft"]`)
				require.NoError(err)
			}
			if tc.extraSQL != "" {
				_, err = activityfixture.Exec(t.Context(), f.Store, tc.extraSQL, id)
				require.NoError(err)
			}
			if tc.metadata != "" {
				require.NoError(f.Store.SetMessageMetadata(id, sql.NullString{String: tc.metadata, Valid: true}))
			}
			candidates, err := activityrepo.New(f.Store).LoadQueuedActivityCandidatesContext(t.Context(), 10)
			require.NoError(err)
			require.Len(candidates, 1)
			assert.Equal(t, tc.unsent, candidates[0].Unsent)
			assert.Equal(t, !tc.unsent, candidates[0].Eligible)
		})
	}
}

func TestActivityFlagReplayKeepsFormerDraftQueueDrained(t *testing.T) {
	shared := testutil.NewTestStore(t)
	for _, tc := range []struct {
		name     string
		update   string
		args     []any
		eligible bool
	}{
		{name: "projected-with-event", eligible: true},
		{name: "missing timestamp", update: "sent_at = NULL, received_at = NULL, internal_date = NULL"},
		{name: "zero timestamp", update: "sent_at = ?, received_at = NULL, internal_date = NULL", args: []any{time.Time{}}},
		{name: "deleted", update: "deleted_at = ?", args: []any{time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC)}},
	} {
		for _, hook := range []string{"flags", "attribution"} {
			t.Run(tc.name+"/"+hook, func(t *testing.T) {
				require := require.New(t)
				f, personID := activityfixture.NewOn(t, emptiedFixture(t, shared))
				occurredAt := time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC)
				messageID := f.NewMessage().WithSourceMessageID("former-draft").WithSentAt(occurredAt).Create(t, f.Store)
				_, err := activityfixture.Exec(t.Context(), f.Store, `UPDATE sources SET source_type = 'imap' WHERE id = ?`, f.Source.ID)
				require.NoError(err)
				labels, err := f.Store.EnsureLabelsBatch(t.Context(), f.Source.ID, map[string]store.LabelInfo{
					"DRAFT": {Name: "Drafts", Type: "system", SystemRole: store.LabelSystemRoleDrafts},
					"SENT":  {Name: "Sent", Type: "system", SystemRole: store.LabelSystemRoleSent},
				})
				require.NoError(err)
				require.NoError(f.Store.ReplaceMessageLabels(messageID, []int64{labels["DRAFT"]}))
				require.NoError(f.Store.ReplaceMessageLabels(messageID, []int64{labels["SENT"]}))
				deltas := []store.IMAPMailboxDelta{{
					Mailbox: "SENT",
					State:   store.IMAPFolderState{Mailbox: "SENT", UIDValidity: 1, UIDNext: 2},
					Memberships: []store.IMAPMembershipObservation{{
						Mailbox: "SENT", UIDValidity: 1, UID: 1, SourceMessageID: "former-draft", Flags: []string{"\\Seen"},
					}},
				}}
				require.NoError(f.Store.ApplyIMAPMailboxDeltas(f.Source.ID, deltas))
				if tc.update != "" {
					args := tc.args
					args = append(args, messageID)
					_, err = activityfixture.Exec(t.Context(), f.Store, `UPDATE messages SET `+tc.update+` WHERE id = ?`, args...)
					require.NoError(err)
				}
				candidates, err := activityrepo.New(f.Store).LoadQueuedActivityCandidatesContext(t.Context(), 10)
				require.NoError(err)
				require.Len(candidates, 1)
				require.False(candidates[0].Unsent)
				require.Equal(tc.eligible, candidates[0].Eligible)
				projection := activityfixture.FromCandidate(t, candidates[0], personID, occurredAt)
				if !tc.eligible {
					projection.Event = nil
				}
				_, err = activityrepo.New(f.Store).ProjectActivityBatchContext(t.Context(), []activityrepo.Projection{projection})
				require.NoError(err)
				queued, err := activityrepo.New(f.Store).ListActivityProjectionQueueContext(t.Context(), 10)
				require.NoError(err)
				require.Empty(queued)
				activityfixture.CleanContactStates(t, f.Store, personID)

				if hook == "flags" {
					require.NoError(f.Store.ApplyIMAPMailboxDeltas(f.Source.ID, deltas))
				} else {
					require.NoError(f.Store.RefreshAccountAttributionForTest(t.Context(), messageID))
				}
				queued, err = activityrepo.New(f.Store).ListActivityProjectionQueueContext(t.Context(), 10)
				require.NoError(err)
				assert.Empty(t, queued)
			})
		}
	}
}

func TestUnsentCandidatePredicateParity(t *testing.T) {
	testutil.SkipIfPostgres(t, "analytics candidate SQL is SQLite-only")
	shared := testutil.NewTestStore(t)
	for _, tc := range []struct {
		name       string
		sourceType string
		evidence   string
		pending    bool
	}{
		{name: "folder_role", sourceType: "imap", evidence: `INSERT INTO labels (source_id, source_label_id, name, system_role)
			SELECT source_id, 'custom-drafts', 'Drafts', 'drafts' FROM messages WHERE id = ?;
			INSERT INTO message_labels SELECT ?, last_insert_rowid()`},
		{name: "gmail_draft_label", sourceType: "gmail", evidence: `INSERT INTO labels (source_id, source_label_id, name)
			SELECT source_id, 'DRAFT', 'Drafts' FROM messages WHERE id = ?;
			INSERT INTO message_labels SELECT ?, last_insert_rowid()`},
		{name: "imap_draft_flag", sourceType: "imap", evidence: `INSERT INTO imap_message_memberships
			(source_id, mailbox, uidvalidity, uid, message_id, flags)
			SELECT source_id, 'Drafts', 1, 1, id, '["\\Draft"]' FROM messages WHERE id = ?`},
		{name: "is_sent_false", sourceType: "gmail", evidence: `UPDATE messages SET is_sent = FALSE WHERE id = ?`},
		{name: "imap_current", sourceType: "imap", evidence: `INSERT INTO imap_drafts
			(draft_id, source_id, current_message_id, current_mailbox, current_uidvalidity, current_uid, revision)
			SELECT 'draft', source_id, id, 'Drafts', 1, 1, 1 FROM messages WHERE id = ?`},
		{name: "imap_pending", sourceType: "imap", pending: true, evidence: `INSERT INTO imap_drafts
			(draft_id, source_id, current_message_id, current_mailbox, current_uidvalidity, current_uid, revision,
			pending_operation, pending_original_message_id, pending_original_mailbox, pending_original_uidvalidity, pending_original_uid,
			pending_raw, pending_replacement_mailbox, pending_replacement_uidvalidity, pending_replacement_uid, pending_code)
			SELECT 'draft', source_id, (SELECT MIN(id) FROM messages), 'Drafts', 1, 2, 2,
			'edit', id, 'Drafts', 1, 1, x'726177', 'Drafts', 1, 2, 'cleanup_pending' FROM messages WHERE id = ?`},
		{name: "gmail_current", sourceType: "gmail", evidence: `INSERT INTO gmail_drafts
			(draft_id, source_id, gmail_draft_id, current_message_id, current_gmail_message_id, thread_id, revision)
			SELECT 'draft', source_id, 'provider-draft', id, 'message', 'thread', 1 FROM messages WHERE id = ?`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			f := emptiedFixture(t, shared)
			_, err := f.Store.DB().ExecContext(t.Context(), `UPDATE sources SET source_type = ? WHERE id = ?`, tc.sourceType, f.Source.ID)
			require.NoError(err)
			replacement := f.NewMessage().WithSourceMessageID("replacement").WithSentAt(time.Now()).Create(t, f.Store)
			id := f.NewMessage().WithSourceMessageID("target").WithSentAt(time.Now()).Create(t, f.Store)
			args := make([]any, strings.Count(tc.evidence, "?"))
			for i := range args {
				args[i] = id
			}
			_, err = f.Store.DB().ExecContext(t.Context(), tc.evidence, args...)
			require.NoError(err)
			predicate := `SELECT m.id FROM messages m JOIN sources src ON src.id = m.source_id WHERE ` + store.UnsentMessageSQL()
			sets := make([][]int64, 2)
			for i, query := range []string{predicate, predicate + ` AND m.id IN (` + store.UnsentCandidateMessageIDsSQL() + `)`} {
				func() {
					rows, err := f.Store.DB().QueryContext(t.Context(), query+` ORDER BY m.id`)
					require.NoError(err)
					defer func() { require.NoError(rows.Close()) }()
					for rows.Next() {
						var candidate int64
						require.NoError(rows.Scan(&candidate))
						sets[i] = append(sets[i], candidate)
					}
					require.NoError(rows.Err())
				}()
			}
			want := []int64{id}
			if tc.pending {
				want = []int64{replacement, id}
			}
			assert.Equal(t, want, sets[1], "the evidence must select its current and pending snapshots")
			assert.Equal(t, sets[0], sets[1], "candidate filtering must preserve every authoritative unsent ID")
		})
	}
}

func TestActivityDraftSendFlipRequeuesProjection(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f, personID := activityfixture.New(t)
	at := time.Date(2026, 7, 20, 12, 0, 0, 0, time.UTC)
	id := f.NewMessage().WithSentAt(at).Create(t, f.Store)
	labels := f.EnsureLabels(map[string]string{"DRAFT": "Drafts", "SENT": "Sent"}, "system")
	initial := activityfixture.ForMessage(t, f, id, personID, at)
	_, err := activityrepo.New(f.Store).ProjectActivityBatchContext(t.Context(), []activityrepo.Projection{initial})
	require.NoError(err)
	require.NoError(f.Store.AddMessageLabels(t.Context(), id, []int64{labels["DRAFT"]}))
	candidates, err := activityrepo.New(f.Store).LoadQueuedActivityCandidatesContext(t.Context(), 10)
	require.NoError(err)
	require.Len(candidates, 1)
	old := activityfixture.FromCandidate(t, candidates[0], personID, at)
	require.False(candidates[0].Eligible)
	old.Event = nil
	_, err = activityrepo.New(f.Store).ProjectActivityBatchContext(t.Context(), []activityrepo.Projection{old})
	require.NoError(err)
	queued, err := activityrepo.New(f.Store).LoadQueuedActivityCandidatesContext(t.Context(), 10)
	require.NoError(err)
	require.Empty(queued)
	_, err = f.Store.ReconcileMessageLabels(t.Context(), id, []int64{labels["SENT"]}, true)
	require.NoError(err)
	candidates, err = activityrepo.New(f.Store).LoadQueuedActivityCandidatesContext(t.Context(), 10)
	require.NoError(err)
	require.Len(candidates, 1)
	assert.True(candidates[0].Eligible)
	assert.Greater(candidates[0].Queue.Revision, candidates[0].Queue.ProcessedRevision)
	fresh := activityfixture.FromCandidate(t, candidates[0], personID, at)
	_, err = activityrepo.New(f.Store).ProjectActivityBatchContext(t.Context(), []activityrepo.Projection{fresh})
	require.NoError(err)
	var count int
	require.NoError(activityfixture.QueryRow(t.Context(), f.Store, `SELECT COUNT(*) FROM activity_events WHERE message_id = ?`, id).Scan(&count))
	assert.Equal(1, count)
}

// emptiedFixture is storetest.New on an emptied shared store.
func emptiedFixture(t *testing.T, st *store.Store) *storetest.Fixture {
	t.Helper()
	store.EmptyArchiveForTest(t, st)
	return storetest.NewOn(t, st)
}

func TestPersonBindingChangesMarkExistingContactStateDirty(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	t.Run("link adds binding", func(t *testing.T) {
		f := storetest.New(t)
		participantID := f.EnsureParticipant(
			"dirty-link@example.com", "Dirty Link", "example.com")
		aliasID := f.EnsureParticipant(
			"dirty-link-alias@example.com", "Dirty Link Alias", "example.com")
		person, created, err := f.Store.CreatePersonFromParticipant(participantID)
		require.NoError(err)
		require.True(created)
		activityfixture.CleanContactStates(t, f.Store, person.ID)

		_, err = f.Store.LinkParticipants(participantID, aliasID)
		require.NoError(err)
		assert.True(activityfixture.ContactDirtyAt(t, f.Store, person.ID).Valid)
	})

	t.Run("merge removes absorbed binding", func(t *testing.T) {
		f := storetest.New(t)
		winnerID := f.EnsureParticipant(
			"dirty-merge-winner@example.com", "Dirty Merge Winner", "example.com")
		absorbedID := f.EnsureParticipant(
			"dirty-merge-absorbed@example.com", "Dirty Merge Absorbed", "example.com")
		_, err := f.Store.LinkParticipants(winnerID, absorbedID)
		require.NoError(err)
		person, created, err := f.Store.CreatePersonFromParticipant(absorbedID)
		require.NoError(err)
		require.True(created)
		activityfixture.CleanContactStates(t, f.Store, person.ID)

		require.NoError(f.Store.MergeParticipants(absorbedID, winnerID))
		assert.True(activityfixture.ContactDirtyAt(t, f.Store, person.ID).Valid)
	})
}

func TestDeletePersonCascadesContactLinksButPreservesActivityEvent(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f, personID := activityfixture.New(t)
	person, err := f.Store.GetPerson(personID)
	require.NoError(err)
	occurredAt := time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC)
	messageID := f.NewMessage().
		WithSourceMessageID("delete-person-activity").
		WithSentAt(occurredAt).
		Create(t, f.Store)
	projection := activityfixture.ForMessage(
		t, f, messageID, personID, occurredAt)
	_, err = activityrepo.New(f.Store).ProjectActivityBatchContext(
		t.Context(), []activityrepo.Projection{projection})
	require.NoError(err)
	revisionBefore, err := f.Store.IdentityRevision()
	require.NoError(err)

	require.NoError(f.Store.DeletePersonContext(
		t.Context(), personID, person.Revision))
	revisionAfter, err := f.Store.IdentityRevision()
	require.NoError(err)
	assert.Equal(revisionBefore+1, revisionAfter)

	for _, check := range []struct {
		query string
		arg   int64
		want  int64
	}{
		{`SELECT COUNT(*) FROM activity_events WHERE message_id = ?`, messageID, 1},
		{`SELECT COUNT(*) FROM activity_event_persons WHERE message_id = ?`, messageID, 0},
		{`SELECT COUNT(*) FROM person_contact_state WHERE person_id = ?`, personID, 0},
	} {
		var got int64
		require.NoError(activityfixture.QueryRow(t.Context(), f.Store, check.query, check.arg).Scan(&got))
		assert.Equal(check.want, got, check.query)
	}
}

func TestFirstSeenOrder(t *testing.T) {
	f, personID := activityfixture.New(t)
	local := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	times := []time.Time{local.Add(35*time.Hour + 59*time.Minute), local.Add(34 * time.Hour)}
	dates := []string{"2026-07-01", "2026-07-03"}
	offsets := []int{-720, 840}
	zones := []string{"Etc/GMT+12", "Pacific/Kiritimati"}
	var projections []activityrepo.Projection
	var winner int64
	for i, at := range times {
		id := f.NewMessage().WithSourceMessageID(fmt.Sprintf("first-seen-%d", i)).WithSentAt(at).Create(t, f.Store)
		if i == 1 {
			winner = id
		}
		projection := activityfixture.ForMessage(t, f, id, personID, at)
		projection.Event.LocalDate = dates[i]
		projection.Event.UTCOffsetMinutes = offsets[i]
		projection.Event.Timezone = zones[i]
		projections = append(projections, projection)
	}
	_, err := activityrepo.New(f.Store).ProjectActivityBatchContext(t.Context(), projections)
	require.NoError(t, err)
	state, err := f.Store.ContactStateContext(t.Context(), personID, times[0])
	require.NoError(t, err)
	assert.Equal(t, fmt.Sprintf("message:%d", winner), state.FirstSeenRef)
}

func TestFirstAppearanceRequiresUnambiguousFromEnvelope(t *testing.T) {
	shared := testutil.NewTestStore(t)
	for _, tc := range []struct {
		name                  string
		addresses             []string
		otherRecordedSender   bool
		missingRecordedSender bool
		relayed               bool
		want                  activityrecord.FirstContactKind
	}{
		{"introduction", []string{"sender@example.test"}, false, false, false, activityrecord.FirstContactEmailIntro},
		{"synthetic sender", nil, false, false, false, activityrecord.FirstContactObserved},
		{"two addresses for sender", []string{"sender@example.test", "alias@example.test"}, false, false, false, activityrecord.FirstContactObserved},
		{"conflicting recorded sender", []string{"sender@example.test"}, true, false, false, activityrecord.FirstContactObserved},
		{"blank From address", []string{""}, false, false, false, activityrecord.FirstContactObserved},
		{"no recorded sender", []string{"sender@example.test"}, false, true, false, activityrecord.FirstContactEmailIntro},
		{"relayed sender", []string{"sender@example.test"}, false, false, true, activityrecord.FirstContactObserved},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := require.New(t)
			check := assert.New(t)
			f := emptiedFixture(t, shared)
			req.NoError(f.Store.AddAccountIdentity(f.Source.ID, "owner@example.test", "manual"))
			owner := f.EnsureParticipant("owner@example.test", "Owner", "example.test")
			sender := f.EnsureParticipant("sender@example.test", "Sender", "example.test")
			senderPerson, _, err := f.Store.CreatePersonFromParticipant(sender)
			req.NoError(err)
			_, err = f.Store.UpdatePersonDisplayNameContext(t.Context(), senderPerson.ID, senderPerson.Revision, new("Saved Sender"))
			req.NoError(err)
			target := f.EnsureParticipant("target@example.test", "Target", "example.test")
			person, _, err := f.Store.CreatePersonFromParticipant(target)
			req.NoError(err)
			at := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
			message := f.NewMessage().WithSourceMessageID("intro-evidence").WithSentAt(at).Build()
			recordedSender := sender
			if tc.otherRecordedSender {
				recordedSender = owner
			}
			message.SenderID = sql.NullInt64{Int64: recordedSender, Valid: !tc.missingRecordedSender}
			recipients := []store.RecipientSet{{Type: "to", ParticipantIDs: []int64{owner, target}, EmailAddresses: []string{"owner@example.test", "target@example.test"}}}
			if len(tc.addresses) > 0 {
				ids := make([]int64, len(tc.addresses))
				for i := range ids {
					ids[i] = sender
					if i > 0 {
						ids[i] = f.EnsureParticipant(tc.addresses[i], "Other sender", "example.test")
					}
				}
				recipients = append(recipients, store.RecipientSet{Type: "from", ParticipantIDs: ids, EmailAddresses: tc.addresses, IsRelayed: tc.relayed})
			}
			id, err := f.Store.PersistMessage(&store.MessagePersistData{Message: message, Recipients: recipients})
			req.NoError(err)
			projector, err := activity.NewProjector(activityrepo.New(f.Store), activity.Options{Timezone: "UTC", BatchSize: 10, MaxDirectCounterparts: 25})
			req.NoError(err)
			_, err = projector.RunOnce(t.Context())
			req.NoError(err)
			state, err := f.Store.ContactStateContext(t.Context(), person.ID, at)
			req.NoError(err)
			check.Equal(fmt.Sprintf("message:%d", id), state.FirstSeenRef)
			check.Equal(tc.want, state.FirstContactKind)
			if tc.want == activityrecord.FirstContactEmailIntro {
				req.NotNil(state.Introducer)
				check.Equal(sender, state.Introducer.ParticipantID)
				check.Equal("Saved Sender", state.Introducer.DisplayName)
				req.NotNil(state.Introducer.PersonID)
				check.Equal(senderPerson.ID, *state.Introducer.PersonID)
			} else {
				check.Nil(state.Introducer)
			}
		})
	}
}

func TestFirstAppearanceRosterEvidence(t *testing.T) {
	shared := testutil.NewTestStore(t)
	for _, tc := range []struct {
		name, conversationType string
		meeting, explicit      bool
	}{
		{"direct chat roster", "direct_chat", false, false},
		{"meeting roster", "direct_chat", true, false},
		{"meeting attendee", "direct_chat", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := require.New(t)
			check := assert.New(t)
			f := emptiedFixture(t, shared)
			target := f.EnsureParticipant("customer@example.test", "Customer", "example.test")
			person, _, err := f.Store.CreatePersonFromParticipant(target)
			req.NoError(err)
			conversation, err := f.Store.EnsureConversationWithType(f.Source.ID, "chatwoot-conversation", tc.conversationType, "Chat")
			req.NoError(err)
			at := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
			system := f.NewMessage().WithSourceMessageID("chatwoot-system").WithSentAt(at).Build()
			system.ConversationID = conversation
			system.MessageType = "chatwoot"
			if tc.meeting {
				system.MessageType = "calendar_event"
			}
			data := &store.MessagePersistData{Message: system}
			if tc.explicit {
				data.Recipients = []store.RecipientSet{{Type: "to", ParticipantIDs: []int64{target}}}
			}
			systemID, err := f.Store.PersistMessage(data)
			req.NoError(err)
			projector, err := activity.NewProjector(activityrepo.New(f.Store), activity.Options{Timezone: "UTC", BatchSize: 10, MaxDirectCounterparts: 25})
			req.NoError(err)
			req.NoError(f.Store.EnsureConversationParticipant(conversation, target, "member"))
			rosterOnly := f.EnsureParticipant("roster@example.test", "Roster", "example.test")
			rosterPerson, _, err := f.Store.CreatePersonFromParticipant(rosterOnly)
			req.NoError(err)
			req.NoError(f.Store.EnsureConversationParticipant(conversation, rosterOnly, "member"))
			_, err = projector.RunOnce(t.Context())
			req.NoError(err)
			later := at.Add(72 * time.Hour)
			message := f.NewMessage().WithSourceMessageID("chatwoot-customer").WithSentAt(later).Build()
			message.ConversationID = conversation
			message.MessageType = "chatwoot"
			message.SenderID = sql.NullInt64{Int64: target, Valid: true}
			id, err := f.Store.PersistMessage(&store.MessagePersistData{Message: message, Recipients: []store.RecipientSet{{Type: "from", ParticipantIDs: []int64{target}, EmailAddresses: []string{"customer@example.test"}}}})
			req.NoError(err)
			_, err = projector.RunOnce(t.Context())
			req.NoError(err)
			state, err := f.Store.ContactStateContext(t.Context(), person.ID, later)
			req.NoError(err)
			wantRef := fmt.Sprintf("message:%d", id)
			wantTime := later
			if tc.explicit {
				wantRef, wantTime = fmt.Sprintf("meeting:%d", systemID), at
			}
			check.Equal(wantRef, state.FirstSeenRef)
			req.NotNil(state.FirstSeenAt)
			check.Equal(wantTime, state.FirstSeenAt.UTC())
			rosterState, err := f.Store.ContactStateContext(t.Context(), rosterPerson.ID, later)
			req.NoError(err)
			check.Nil(rosterState.FirstSeenAt)
		})
	}
}

func TestTextDraftMarks(t *testing.T) {
	f := storetest.New(t)
	for _, tc := range []struct {
		source, kind, raw string
		label, labelType  string // a label stands in for the unsent flag
		draft             bool
	}{
		{source: "synctech_sms", kind: "sms", raw: `{"Type":3}`, draft: true},
		{source: "synctech_sms", kind: "sms", raw: `{"Type":4}`},
		{source: "synctech_sms", kind: "mms", raw: `{"MessageBox":3}`, draft: true},
		{source: "synctech_sms", kind: "mms", raw: `{"MessageBox":5}`},
		{source: "signal", kind: "signal"},
		{source: "linkedin", kind: "linkedin", draft: true},
		{source: "maildir", kind: "email", label: "DRAFT", labelType: "system", draft: true},
		{source: "maildir", kind: "email", label: ".DRAFT", labelType: "user"},
	} {
		t.Run(tc.kind+tc.raw+tc.label, func(t *testing.T) {
			id := f.NewMessage().WithSentAt(time.Now()).Create(t, f.Store)
			_, err := activityfixture.Exec(t.Context(), f.Store, `UPDATE sources SET source_type = ? WHERE id = ?`, tc.source, f.Source.ID)
			require.NoError(t, err)
			_, err = activityfixture.Exec(t.Context(), f.Store, `UPDATE messages SET message_type = ? WHERE id = ?`, tc.kind, id)
			require.NoError(t, err)
			if tc.label == "" {
				_, err = activityfixture.Exec(t.Context(), f.Store, `UPDATE messages SET is_sent = FALSE WHERE id = ?`, id)
				require.NoError(t, err)
			} else {
				labels := f.EnsureLabels(map[string]string{tc.label: tc.label}, tc.labelType)
				require.NoError(t, f.Store.AddMessageLabels(t.Context(), id, []int64{labels[tc.label]}))
			}
			if tc.raw != "" {
				require.NoError(t, f.Store.UpsertMessageRawWithFormatContext(t.Context(), id, []byte(tc.raw), "synctech_sms_xml_json"))
			}
			metadata, err := f.Store.LoadMessageMarks(t.Context(), []int64{id})
			require.NoError(t, err)
			assert.Equal(t, tc.draft, metadata[id].IsDraft)
		})
	}
}

func TestArchivedOutgoingDraftMark(t *testing.T) {
	f := storetest.New(t)
	ctx := t.Context()
	_, err := activityfixture.Exec(ctx, f.Store, "UPDATE sources SET source_type = 'imap' WHERE id = ?", f.Source.ID)
	require.NoError(t, err)
	labels, err := f.Store.EnsureLabelsBatch(ctx, f.Source.ID, map[string]store.LabelInfo{
		"DRAFT":   {Name: "Drafts", Type: "system", SystemRole: store.LabelSystemRoleDrafts},
		"Archive": {Name: "Archive", Type: "user"},
	})
	require.NoError(t, err)
	id := f.NewMessage().WithSentAt(time.Now()).Create(t, f.Store)
	require.NoError(t, f.Store.ReplaceMessageLabels(id, []int64{labels["DRAFT"]}))
	require.NoError(t, f.Store.ReplaceMessageLabels(id, []int64{labels["Archive"]}))
	require.NoError(t, f.Store.SetMessageMetadata(id, sql.NullString{String: `{"imap_content_origin":"outgoing"}`, Valid: true}))
	require.NoError(t, f.Store.SetMessagesDeletedFromSourceByID(ctx, []int64{id}, true))
	marks, err := f.Store.LoadMessageMarks(ctx, []int64{id})
	require.NoError(t, err)
	assert.False(t, marks[id].IsDraft)
}
