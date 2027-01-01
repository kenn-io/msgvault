package activityrecord

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/store/dbcore"
)

var ErrInvalid = errors.New("invalid activity")

type Direction string

const (
	DirectionInbound  Direction = "inbound"
	DirectionOutbound Direction = "outbound"
	DirectionObserved Direction = "observed"
)

func (value Direction) Valid() bool {
	switch value {
	case DirectionInbound, DirectionOutbound, DirectionObserved:
		return true
	default:
		return false
	}
}

type Channel string

const (
	ChannelEmail   Channel = "email"
	ChannelChat    Channel = "chat"
	ChannelMeeting Channel = "meeting"
	ChannelOther   Channel = "other"
)

func (value Channel) Valid() bool {
	switch value {
	case ChannelEmail, ChannelChat, ChannelMeeting, ChannelOther:
		return true
	default:
		return false
	}
}

type Role string

const (
	RoleSender    Role = "sender"
	RoleAddressed Role = "addressed"
	RoleOrganizer Role = "organizer"
	RoleAttendee  Role = "attendee"
	RoleMember    Role = "member"
)

func (value Role) Valid() bool {
	switch value {
	case RoleSender, RoleAddressed, RoleOrganizer, RoleAttendee, RoleMember:
		return true
	default:
		return false
	}
}

type Evidence string

const (
	EvidenceDirect     Evidence = "direct"
	EvidenceCoPresence Evidence = "co_presence"
)

func (value Evidence) Valid() bool {
	switch value {
	case EvidenceDirect, EvidenceCoPresence:
		return true
	default:
		return false
	}
}

type RefKind string

const (
	RefKindMessage RefKind = "message"
	RefKindMeeting RefKind = "meeting"
)

func (value RefKind) Valid() bool {
	switch value {
	case RefKindMessage, RefKindMeeting:
		return true
	default:
		return false
	}
}

// IsMeetingMessageType reports whether a messages.message_type value is
// meeting evidence for activity classification: calendar events (gcal) and
// imported meeting transcripts (Granola, Circleback, generic meeting import).
// Classification and projection-token validation must share this predicate —
// they independently derive RefKind/Channel from the same inputs, and any
// disagreement makes the authoritative write reject the projection as stale.
func IsMeetingMessageType(messageType string) bool {
	return messageType == "calendar_event" || messageType == "meeting_transcript"
}

type EventPerson struct {
	PersonID int64
	Role     Role
	Evidence Evidence
}

func (link EventPerson) Validate() error {
	switch {
	case link.PersonID <= 0:
		return fmt.Errorf("%w: person id must be positive", ErrInvalid)
	case !link.Role.Valid():
		return fmt.Errorf("%w: unknown role %q", ErrInvalid, link.Role)
	case !link.Evidence.Valid():
		return fmt.Errorf("%w: unknown evidence %q", ErrInvalid, link.Evidence)
	default:
		return nil
	}
}

type Event struct {
	MessageID                        int64
	RefKind                          RefKind
	SourceID                         int64
	ConversationID                   *int64
	Channel                          Channel
	OccurredAt                       time.Time
	DateOrigin                       string
	DatePrecision                    string
	Timezone                         string
	UTCOffsetMinutes                 int
	LocalDate                        string
	Direction                        Direction
	OwnerSourceID                    *int64
	OwnerAddress                     string
	ProjectedLastModified            time.Time
	ProjectedIdentityRevision        int64
	ProjectedAccountIdentityRevision int64
	Persons                          []EventPerson
}

func (event Event) Validate() error {
	switch {
	case event.MessageID <= 0:
		return fmt.Errorf("%w: message id must be positive", ErrInvalid)
	case !event.RefKind.Valid():
		return fmt.Errorf("%w: unknown reference kind %q", ErrInvalid, event.RefKind)
	case event.SourceID <= 0:
		return fmt.Errorf("%w: source id must be positive", ErrInvalid)
	case !event.Channel.Valid():
		return fmt.Errorf("%w: unknown channel %q", ErrInvalid, event.Channel)
	case event.OccurredAt.IsZero():
		return fmt.Errorf("%w: occurred at is required", ErrInvalid)
	case event.DateOrigin != "sent_at" &&
		event.DateOrigin != "received_at" &&
		event.DateOrigin != "internal_date":
		return fmt.Errorf("%w: unknown date origin %q", ErrInvalid, event.DateOrigin)
	case event.DatePrecision != "timestamp" && event.DatePrecision != "day":
		return fmt.Errorf("%w: unknown date precision %q", ErrInvalid, event.DatePrecision)
	case strings.TrimSpace(event.Timezone) == "":
		return fmt.Errorf("%w: timezone is required", ErrInvalid)
	case event.UTCOffsetMinutes < -840 || event.UTCOffsetMinutes > 840:
		return fmt.Errorf("%w: UTC offset is outside supported range", ErrInvalid)
	case !validDate(event.LocalDate):
		return fmt.Errorf("%w: local date %q is invalid", ErrInvalid, event.LocalDate)
	case !event.Direction.Valid():
		return fmt.Errorf("%w: unknown direction %q", ErrInvalid, event.Direction)
	case event.ProjectedLastModified.IsZero():
		return fmt.Errorf("%w: projected last modified is required", ErrInvalid)
	case event.ProjectedIdentityRevision < 0:
		return fmt.Errorf("%w: identity revision must be non-negative", ErrInvalid)
	case event.ProjectedAccountIdentityRevision < 0:
		return fmt.Errorf("%w: account identity revision must be non-negative", ErrInvalid)
	}
	seen := make(map[int64]struct{}, len(event.Persons))
	for _, link := range event.Persons {
		if err := link.Validate(); err != nil {
			return err
		}
		if _, duplicate := seen[link.PersonID]; duplicate {
			return fmt.Errorf("%w: duplicate person id %d", ErrInvalid, link.PersonID)
		}
		seen[link.PersonID] = struct{}{}
	}
	return nil
}

func validDate(value string) bool {
	parsed, err := time.Parse(time.DateOnly, value)
	return err == nil && parsed.Format(time.DateOnly) == value
}

func SortedPersons(persons []EventPerson) []EventPerson {
	result := append([]EventPerson(nil), persons...)
	sort.Slice(result, func(i, j int) bool {
		return result[i].PersonID < result[j].PersonID
	})
	return result
}

func LoadEvent(
	ctx context.Context,
	tx dbcore.BoundTx,
	messageID int64,
) (*Event, error) {
	var (
		event          Event
		refKind        string
		channel        string
		direction      string
		conversationID sql.NullInt64
		ownerSourceID  sql.NullInt64
	)
	err := tx.QueryRowContext(ctx, `
		SELECT message_id, ref_kind, source_id, conversation_id, channel,
		       occurred_at, date_origin, date_precision, timezone,
		       utc_offset_minutes, local_date, direction, owner_source_id,
		       owner_address, projected_last_modified,
		       projected_identity_revision, projected_account_identity_revision
		FROM activity_events
		WHERE message_id = ?
	`, messageID).Scan(
		&event.MessageID, &refKind, &event.SourceID, &conversationID, &channel,
		&event.OccurredAt, &event.DateOrigin, &event.DatePrecision,
		&event.Timezone, &event.UTCOffsetMinutes, &event.LocalDate, &direction,
		&ownerSourceID, &event.OwnerAddress, &event.ProjectedLastModified,
		&event.ProjectedIdentityRevision,
		&event.ProjectedAccountIdentityRevision,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil //nolint:nilnil // Absence means this projection is an insertion.
	}
	if err != nil {
		return nil, fmt.Errorf("read activity event %d: %w", messageID, err)
	}
	event.RefKind = RefKind(refKind)
	event.Channel = Channel(channel)
	event.Direction = Direction(direction)
	event.ConversationID = dbcore.NullInt64(conversationID)
	event.OwnerSourceID = dbcore.NullInt64(ownerSourceID)

	rows, err := tx.QueryContext(ctx, `
		SELECT person_id, role, evidence
		FROM activity_event_persons
		WHERE message_id = ?
		ORDER BY person_id
	`, messageID)
	if err != nil {
		return nil, fmt.Errorf("read activity links %d: %w", messageID, err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var link EventPerson
		var role, evidence string
		if err := rows.Scan(&link.PersonID, &role, &evidence); err != nil {
			return nil, fmt.Errorf("scan activity link %d: %w", messageID, err)
		}
		link.Role = Role(role)
		link.Evidence = Evidence(evidence)
		event.Persons = append(event.Persons, link)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate activity links %d: %w", messageID, err)
	}
	return &event, nil
}

func EventsEqual(left, right *Event) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	if left.MessageID != right.MessageID ||
		left.RefKind != right.RefKind ||
		left.SourceID != right.SourceID ||
		!dbcore.EqualOptionalInt64(left.ConversationID, right.ConversationID) ||
		left.Channel != right.Channel ||
		!left.OccurredAt.Equal(right.OccurredAt) ||
		left.DateOrigin != right.DateOrigin ||
		left.DatePrecision != right.DatePrecision ||
		left.Timezone != right.Timezone ||
		left.UTCOffsetMinutes != right.UTCOffsetMinutes ||
		left.LocalDate != right.LocalDate ||
		left.Direction != right.Direction ||
		!dbcore.EqualOptionalInt64(left.OwnerSourceID, right.OwnerSourceID) ||
		left.OwnerAddress != right.OwnerAddress ||
		!left.ProjectedLastModified.Equal(right.ProjectedLastModified) ||
		left.ProjectedIdentityRevision != right.ProjectedIdentityRevision ||
		left.ProjectedAccountIdentityRevision !=
			right.ProjectedAccountIdentityRevision {
		return false
	}
	leftPersons := SortedPersons(left.Persons)
	rightPersons := SortedPersons(right.Persons)
	if len(leftPersons) != len(rightPersons) {
		return false
	}
	for index := range leftPersons {
		if leftPersons[index] != rightPersons[index] {
			return false
		}
	}
	return true
}

func DirectPersons(event *Event) []int64 {
	if event == nil {
		return nil
	}
	var result []int64
	for _, link := range event.Persons {
		if link.Evidence == EvidenceDirect {
			result = append(result, link.PersonID)
		}
	}
	slices.Sort(result)
	return result
}

func ReplaceEvent(
	ctx context.Context,
	tx dbcore.BoundTx,
	event Event,
) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO activity_events (
			message_id, ref_kind, source_id, conversation_id, channel,
			occurred_at, date_origin, date_precision, timezone,
			utc_offset_minutes, local_date, direction, owner_source_id,
			owner_address, projected_last_modified,
			projected_identity_revision, projected_account_identity_revision
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(message_id) DO UPDATE SET
			ref_kind = excluded.ref_kind,
			source_id = excluded.source_id,
			conversation_id = excluded.conversation_id,
			channel = excluded.channel,
			occurred_at = excluded.occurred_at,
			date_origin = excluded.date_origin,
			date_precision = excluded.date_precision,
			timezone = excluded.timezone,
			utc_offset_minutes = excluded.utc_offset_minutes,
			local_date = excluded.local_date,
			direction = excluded.direction,
			owner_source_id = excluded.owner_source_id,
			owner_address = excluded.owner_address,
			projected_last_modified = excluded.projected_last_modified,
			projected_identity_revision = excluded.projected_identity_revision,
			projected_account_identity_revision =
				excluded.projected_account_identity_revision
	`,
		event.MessageID, string(event.RefKind), event.SourceID,
		event.ConversationID, string(event.Channel), event.OccurredAt.UTC(),
		event.DateOrigin, event.DatePrecision, event.Timezone,
		event.UTCOffsetMinutes, event.LocalDate, string(event.Direction),
		event.OwnerSourceID, event.OwnerAddress,
		event.ProjectedLastModified.UTC(), event.ProjectedIdentityRevision,
		event.ProjectedAccountIdentityRevision,
	)
	if err != nil {
		return fmt.Errorf("write activity event %d: %w", event.MessageID, err)
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM activity_event_persons WHERE message_id = ?`,
		event.MessageID); err != nil {
		return fmt.Errorf("replace activity links %d: %w", event.MessageID, err)
	}
	for _, link := range event.Persons {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO activity_event_persons
				(message_id, person_id, role, evidence, local_date)
			VALUES (?, ?, ?, ?, ?)
		`, event.MessageID, link.PersonID, string(link.Role),
			string(link.Evidence), event.LocalDate); err != nil {
			return fmt.Errorf("write activity link for message %d person %d: %w",
				event.MessageID, link.PersonID, err)
		}
	}
	return nil
}

func EventClassificationEqual(left, right *Event) bool {
	if left.RefKind != right.RefKind || left.Channel != right.Channel ||
		left.Direction != right.Direction ||
		!dbcore.EqualOptionalInt64(left.OwnerSourceID, right.OwnerSourceID) ||
		left.OwnerAddress != right.OwnerAddress {
		return false
	}
	return slices.Equal(SortedPersons(left.Persons), SortedPersons(right.Persons))
}
