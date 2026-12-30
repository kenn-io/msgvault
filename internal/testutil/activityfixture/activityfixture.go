// Package activityfixture builds and inspects activity projections for tests
// that share the archive Store.
package activityfixture

import (
	"context"
	"database/sql"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/activityrecord"
	"go.kenn.io/msgvault/internal/store/activityrepo"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func New(
	t *testing.T,
) (*storetest.Fixture, int64) {
	t.Helper()
	return NewOn(t, storetest.New(t))
}

func NewOn(t *testing.T, f *storetest.Fixture) (*storetest.Fixture, int64) {
	t.Helper()
	participantID := f.EnsureParticipant(
		"activity-contact@example.com", "Activity Contact", "example.com")
	person, created, err := f.Store.CreatePersonFromParticipant(participantID)
	require.NoError(t, err)
	require.True(t, created)
	return f, person.ID
}

func ForMessage(
	t *testing.T,
	f *storetest.Fixture,
	messageID int64,
	personID int64,
	occurredAt time.Time,
) activityrepo.Projection {
	t.Helper()
	candidates, err := activityrepo.New(f.Store).LoadQueuedActivityCandidatesContext(t.Context(), 100)
	require.NoError(t, err)
	var candidate *activityrecord.Candidate
	for index := range candidates {
		if candidates[index].MessageID == messageID {
			candidate = &candidates[index]
			break
		}
	}
	require.NotNil(t, candidate, "message %d must have a pending candidate", messageID)
	return FromCandidate(t, *candidate, personID, occurredAt)
}

func FromCandidate(
	t *testing.T,
	candidate activityrecord.Candidate,
	personID int64,
	occurredAt time.Time,
) activityrepo.Projection {
	t.Helper()
	refKind := activityrecord.RefKindMessage
	channel := activityrecord.ChannelOther
	if activityrecord.IsMeetingMessageType(candidate.MessageType) {
		refKind = activityrecord.RefKindMeeting
		channel = activityrecord.ChannelMeeting
	} else {
		switch candidate.ConversationType {
		case "email_thread":
			channel = activityrecord.ChannelEmail
		case "group_chat", "direct_chat", "channel":
			channel = activityrecord.ChannelChat
		}
	}
	sourceID := candidate.SourceID
	event := &activityrecord.Event{
		MessageID:                        candidate.MessageID,
		RefKind:                          refKind,
		SourceID:                         sourceID,
		ConversationID:                   candidate.ConversationID,
		Channel:                          channel,
		OccurredAt:                       occurredAt,
		DateOrigin:                       "sent_at",
		DatePrecision:                    "timestamp",
		Timezone:                         "UTC",
		UTCOffsetMinutes:                 0,
		LocalDate:                        occurredAt.UTC().Format(time.DateOnly),
		Direction:                        activityrecord.DirectionInbound,
		OwnerSourceID:                    &sourceID,
		OwnerAddress:                     "owner@example.com",
		ProjectedLastModified:            candidate.LastModified,
		ProjectedIdentityRevision:        candidate.IdentityRevision,
		ProjectedAccountIdentityRevision: candidate.AccountIdentityRevision,
		Persons: []activityrecord.EventPerson{{
			PersonID: personID,
			Role:     activityrecord.RoleSender,
			Evidence: activityrecord.EvidenceDirect,
		}},
	}
	return activityrepo.Projection{
		Token: activityrepo.ProjectionToken{
			MessageID:               candidate.MessageID,
			Unsent:                  candidate.Unsent,
			SourceID:                candidate.SourceID,
			LastModified:            candidate.LastModified,
			Queue:                   candidate.Queue,
			TimezoneTransition:      candidate.TimezoneTransition,
			DirectLimitTransition:   candidate.DirectLimitTransition,
			IdentityRevision:        candidate.IdentityRevision,
			AccountIdentityRevision: candidate.AccountIdentityRevision,
			ConversationID:          candidate.ConversationID,
			ConversationType:        candidate.ConversationType,
			MessageType:             candidate.MessageType,
		},
		Event: event,
	}
}

func CleanContactStates(
	t *testing.T,
	st *store.Store,
	personIDs ...int64,
) activityrecord.Revisions {
	t.Helper()
	revisions, err := activityrepo.New(st).ContactRevisionsContext(t.Context())
	require.NoError(t, err)
	SeedReconciledEpoch(t, st, revisions)
	require.NoError(t, activityrepo.New(st).RecomputeContactStateContext(
		t.Context(), personIDs, revisions))
	return revisions
}

func ContactDirtyAt(t *testing.T, st *store.Store, personID int64) sql.NullTime {
	t.Helper()
	var dirty sql.NullTime
	require.NoError(t, QueryRow(t.Context(), st,
		`SELECT dirty_at FROM person_contact_state WHERE person_id = ?`,
		personID,
	).Scan(&dirty))
	return dirty
}

func WaitForLockWait(t *testing.T, st *store.Store, pattern string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var count int
		err := st.DB().QueryRowContext(t.Context(), `
			SELECT COUNT(*)
			FROM pg_stat_activity
			WHERE datname = current_database()
			  AND pid <> pg_backend_pid()
			  AND wait_event_type = 'Lock'
			  AND query LIKE $1
		`, pattern).Scan(&count)
		require.NoError(t, err)
		if count > 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	require.FailNow(t, "timed out waiting for PostgreSQL lock", pattern)
}

func SeedReconciledEpoch(
	t *testing.T,
	st *store.Store,
	revisions activityrecord.Revisions,
) {
	t.Helper()
	for key, revision := range map[string]int64{
		"activity_spine_reconciled_identity_revision":         revisions.IdentityRevision,
		"activity_spine_reconciled_account_identity_revision": revisions.AccountIdentityRevision,
	} {
		_, err := Exec(t.Context(), st, `
			INSERT INTO archive_metadata (key, value) VALUES (?, ?)
			ON CONFLICT(key) DO UPDATE SET value = excluded.value
		`, key, strconv.FormatInt(revision, 10))
		require.NoError(t, err)
	}
}

func QueueState(
	t *testing.T, st *store.Store, messageID int64,
) (revision int64, processedRevision int64) {
	t.Helper()
	require.NoError(t, QueryRow(t.Context(), st, `
		SELECT revision, processed_revision
		FROM activity_projection_queue
		WHERE message_id = ?
	`, messageID).Scan(&revision, &processedRevision))
	return revision, processedRevision
}

// Touch renders a metadata payload that requeues a message without
// changing its derived event. metadata is an activity input (meeting
// all_day/status), but the plain fixtures here carry neither key, so the touch
// advances the queue revision and last_modified and nothing else. Columns the
// projector never reads (subject, snippet) do not requeue at all -- see
// MessagesActivityColumns.
func Touch(marker string) string {
	return `{"touch":` + strconv.Quote(marker) + `}`
}

func Exec(ctx context.Context, st *store.Store, query string, args ...any) (sql.Result, error) {
	return st.DB().ExecContext(ctx, st.Rebind(query), args...)
}

func QueryRow(ctx context.Context, st *store.Store, query string, args ...any) *sql.Row {
	return st.DB().QueryRowContext(ctx, st.Rebind(query), args...)
}

// StoredContact is a person's saved contact summary. Coordinates are nil when
// the summary has none.
type StoredContact struct {
	InteractionCount int64
	FirstAt          *time.Time
	FirstMessageID   *int64
	LastAt           *time.Time
	LastMessageID    *int64
	LastChannel      *activityrecord.Channel
	LastSourceID     *int64
	LastOwner        *string
	InboundAt        *time.Time
	InboundID        *int64
	OutboundAt       *time.Time
	OutboundID       *int64
}

// ReadStoredContact reads the saved row itself. Store.ContactStateContext
// recalculates a stale summary from events, so it can hide a wrong saved one.
func ReadStoredContact(t *testing.T, st *store.Store, personID int64) StoredContact {
	t.Helper()
	var contact StoredContact
	require.NoError(t, QueryRow(t.Context(), st, `
		SELECT interaction_count,
		       first_contact_at, first_contact_message_id,
		       last_contact_at, last_contact_message_id,
		       last_contact_channel, last_contact_source_id, last_contact_owner,
		       last_inbound_at, last_inbound_message_id,
		       last_outbound_at, last_outbound_message_id
		FROM person_contact_state WHERE person_id = ?
	`, personID).Scan(
		&contact.InteractionCount,
		&contact.FirstAt, &contact.FirstMessageID,
		&contact.LastAt, &contact.LastMessageID,
		&contact.LastChannel, &contact.LastSourceID, &contact.LastOwner,
		&contact.InboundAt, &contact.InboundID,
		&contact.OutboundAt, &contact.OutboundID,
	), "read the saved contact summary of person %d", personID)
	for _, at := range []*time.Time{contact.FirstAt, contact.LastAt, contact.InboundAt, contact.OutboundAt} {
		if at != nil {
			*at = at.UTC()
		}
	}
	return contact
}

// OneInboundContact is the summary of a person whose only direct contact is one
// received message.
func OneInboundContact(event *activityrecord.Event) StoredContact {
	return StoredContact{
		InteractionCount: 1,
		FirstAt:          &event.OccurredAt, FirstMessageID: &event.MessageID,
		LastAt: &event.OccurredAt, LastMessageID: &event.MessageID,
		LastChannel: &event.Channel, LastSourceID: event.OwnerSourceID, LastOwner: &event.OwnerAddress,
		InboundAt: &event.OccurredAt, InboundID: &event.MessageID,
	}
}
