package activity

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/msgvault/internal/store/activityrecord"
)

func TestClassifyDirectionRolesAndEvidence(t *testing.T) {
	tests := []struct {
		name          string
		candidate     activityrecord.Candidate
		maxDirect     int
		wantRefKind   activityrecord.RefKind
		wantChannel   activityrecord.Channel
		wantDirection activityrecord.Direction
		wantOwner     string
		wantPersons   []activityrecord.EventPerson
	}{
		{
			name: "inbound email credits only the sender",
			candidate: activityrecord.Candidate{
				MessageID:        1,
				SourceID:         7,
				MessageType:      "email",
				ConversationType: "email_thread",
				Counterparts: []activityrecord.Counterpart{
					{ParticipantID: 10, PersonID: new(int64(100)), RecipientType: "from"},
					{ParticipantID: 11, RecipientType: "to", IsOwner: true, OwnerAddress: "me@example.com"},
					{ParticipantID: 12, PersonID: new(int64(101)), RecipientType: "cc"},
				},
			},
			maxDirect:     25,
			wantRefKind:   activityrecord.RefKindMessage,
			wantChannel:   activityrecord.ChannelEmail,
			wantDirection: activityrecord.DirectionInbound,
			wantOwner:     "me@example.com",
			wantPersons: []activityrecord.EventPerson{
				{PersonID: 100, Role: activityrecord.RoleSender, Evidence: activityrecord.EvidenceDirect},
				{PersonID: 101, Role: activityrecord.RoleAddressed, Evidence: activityrecord.EvidenceCoPresence},
			},
		},
		{
			name: "outbound email treats to cc and bcc alike below threshold",
			candidate: activityrecord.Candidate{
				MessageID:        2,
				SourceID:         7,
				MessageType:      "email",
				ConversationType: "email_thread",
				Counterparts: []activityrecord.Counterpart{
					{ParticipantID: 11, RecipientType: "from", IsOwner: true, OwnerAddress: "me@example.com"},
					{ParticipantID: 12, PersonID: new(int64(101)), RecipientType: "to"},
					{ParticipantID: 13, PersonID: new(int64(102)), RecipientType: "cc"},
					{ParticipantID: 14, PersonID: new(int64(103)), RecipientType: "bcc"},
				},
			},
			maxDirect:     3,
			wantRefKind:   activityrecord.RefKindMessage,
			wantChannel:   activityrecord.ChannelEmail,
			wantDirection: activityrecord.DirectionOutbound,
			wantOwner:     "me@example.com",
			wantPersons: []activityrecord.EventPerson{
				{PersonID: 101, Role: activityrecord.RoleAddressed, Evidence: activityrecord.EvidenceDirect},
				{PersonID: 102, Role: activityrecord.RoleAddressed, Evidence: activityrecord.EvidenceDirect},
				{PersonID: 103, Role: activityrecord.RoleAddressed, Evidence: activityrecord.EvidenceDirect},
			},
		},
		{
			name: "outbound broadcast above threshold is co-presence",
			candidate: activityrecord.Candidate{
				MessageID:        3,
				MessageType:      "chat",
				ConversationType: "group_chat",
				Counterparts: []activityrecord.Counterpart{
					{ParticipantID: 11, RecipientType: "from", IsOwner: true},
					{ParticipantID: 12, PersonID: new(int64(101)), RecipientType: "member"},
					{ParticipantID: 13, PersonID: new(int64(102)), RecipientType: "member"},
				},
			},
			maxDirect:     1,
			wantRefKind:   activityrecord.RefKindMessage,
			wantChannel:   activityrecord.ChannelChat,
			wantDirection: activityrecord.DirectionOutbound,
			wantPersons: []activityrecord.EventPerson{
				{PersonID: 101, Role: activityrecord.RoleMember, Evidence: activityrecord.EvidenceCoPresence},
				{PersonID: 102, Role: activityrecord.RoleMember, Evidence: activityrecord.EvidenceCoPresence},
			},
		},
		{
			name: "observed chat is co-presence",
			candidate: activityrecord.Candidate{
				MessageID:        4,
				MessageType:      "chat",
				ConversationType: "direct_chat",
				Counterparts: []activityrecord.Counterpart{
					{ParticipantID: 20, PersonID: new(int64(200)), RecipientType: "from"},
					{ParticipantID: 21, PersonID: new(int64(201)), RecipientType: "member"},
				},
			},
			maxDirect:     25,
			wantRefKind:   activityrecord.RefKindMessage,
			wantChannel:   activityrecord.ChannelChat,
			wantDirection: activityrecord.DirectionObserved,
			wantPersons: []activityrecord.EventPerson{
				{PersonID: 200, Role: activityrecord.RoleSender, Evidence: activityrecord.EvidenceCoPresence},
				{PersonID: 201, Role: activityrecord.RoleMember, Evidence: activityrecord.EvidenceCoPresence},
			},
		},
		{
			name: "owner-organized meeting credits attendees",
			candidate: activityrecord.Candidate{
				MessageID:   5,
				SourceID:    8,
				MessageType: "calendar_event",
				Counterparts: []activityrecord.Counterpart{
					{ParticipantID: 30, RecipientType: "from", IsOwner: true, OwnerAddress: "owner@example.com"},
					{ParticipantID: 31, PersonID: new(int64(300)), RecipientType: "to"},
				},
			},
			maxDirect:     25,
			wantRefKind:   activityrecord.RefKindMeeting,
			wantChannel:   activityrecord.ChannelMeeting,
			wantDirection: activityrecord.DirectionOutbound,
			wantOwner:     "owner@example.com",
			wantPersons: []activityrecord.EventPerson{
				{PersonID: 300, Role: activityrecord.RoleAttendee, Evidence: activityrecord.EvidenceDirect},
			},
		},
		{
			name: "counterpart-organized meeting credits only organizer",
			candidate: activityrecord.Candidate{
				MessageID:   6,
				SourceID:    8,
				MessageType: "calendar_event",
				Counterparts: []activityrecord.Counterpart{
					{ParticipantID: 30, PersonID: new(int64(300)), RecipientType: "from"},
					{ParticipantID: 31, RecipientType: "to", IsOwner: true, OwnerAddress: "owner@example.com"},
					{ParticipantID: 32, PersonID: new(int64(301)), RecipientType: "to"},
				},
			},
			maxDirect:     25,
			wantRefKind:   activityrecord.RefKindMeeting,
			wantChannel:   activityrecord.ChannelMeeting,
			wantDirection: activityrecord.DirectionInbound,
			wantOwner:     "owner@example.com",
			wantPersons: []activityrecord.EventPerson{
				{PersonID: 300, Role: activityrecord.RoleOrganizer, Evidence: activityrecord.EvidenceDirect},
				{PersonID: 301, Role: activityrecord.RoleAttendee, Evidence: activityrecord.EvidenceCoPresence},
			},
		},
		{
			// Two distinct authors co-sign one message. The owner is the
			// second From counterpart, so participant-ID order must not
			// classify the message as inbound off the first author.
			name: "outbound when any co-author is the owner",
			candidate: activityrecord.Candidate{
				MessageID:        11,
				SourceID:         9,
				MessageType:      "email",
				ConversationType: "email_thread",
				Counterparts: []activityrecord.Counterpart{
					{ParticipantID: 40, PersonID: new(int64(400)), RecipientType: "from"},
					{ParticipantID: 41, RecipientType: "from", IsOwner: true, OwnerAddress: "me@example.com"},
					{ParticipantID: 42, PersonID: new(int64(401)), RecipientType: "to"},
				},
			},
			maxDirect:     25,
			wantRefKind:   activityrecord.RefKindMessage,
			wantChannel:   activityrecord.ChannelEmail,
			wantDirection: activityrecord.DirectionOutbound,
			wantOwner:     "me@example.com",
			wantPersons: []activityrecord.EventPerson{
				{PersonID: 400, Role: activityrecord.RoleSender, Evidence: activityrecord.EvidenceDirect},
				{PersonID: 401, Role: activityrecord.RoleAddressed, Evidence: activityrecord.EvidenceDirect},
			},
		},
		{
			// The owner authored nothing here: another person's co-authored
			// message stays inbound only because ownership appears among the
			// non-author counterparts.
			name: "inbound requires ownership outside the author set",
			candidate: activityrecord.Candidate{
				MessageID:        12,
				SourceID:         9,
				MessageType:      "email",
				ConversationType: "email_thread",
				Counterparts: []activityrecord.Counterpart{
					{ParticipantID: 50, PersonID: new(int64(500)), RecipientType: "from"},
					{ParticipantID: 51, PersonID: new(int64(501)), RecipientType: "from"},
					{ParticipantID: 52, RecipientType: "to", IsOwner: true, OwnerAddress: "me@example.com"},
				},
			},
			maxDirect:     25,
			wantRefKind:   activityrecord.RefKindMessage,
			wantChannel:   activityrecord.ChannelEmail,
			wantDirection: activityrecord.DirectionInbound,
			wantOwner:     "me@example.com",
			wantPersons: []activityrecord.EventPerson{
				{PersonID: 500, Role: activityrecord.RoleSender, Evidence: activityrecord.EvidenceDirect},
				{PersonID: 501, Role: activityrecord.RoleSender, Evidence: activityrecord.EvidenceDirect},
			},
		},
		{
			// Imported meeting transcripts (Granola, Circleback, generic
			// meeting import) store meeting_transcript in a 'meeting'
			// conversation — they are meeting evidence with organizer and
			// attendee roles, not channel-other messages.
			name: "imported meeting transcript classifies as a meeting",
			candidate: activityrecord.Candidate{
				MessageID:        17,
				SourceID:         8,
				MessageType:      "meeting_transcript",
				ConversationType: "meeting",
				Counterparts: []activityrecord.Counterpart{
					{ParticipantID: 30, RecipientType: "from", IsOwner: true, OwnerAddress: "owner@example.com"},
					{ParticipantID: 31, PersonID: new(int64(300)), RecipientType: "to"},
				},
			},
			maxDirect:     25,
			wantRefKind:   activityrecord.RefKindMeeting,
			wantChannel:   activityrecord.ChannelMeeting,
			wantDirection: activityrecord.DirectionOutbound,
			wantOwner:     "owner@example.com",
			wantPersons: []activityrecord.EventPerson{
				{PersonID: 300, Role: activityrecord.RoleAttendee, Evidence: activityrecord.EvidenceDirect},
			},
		},
		{
			// A source-native outgoing message may have no resolved author
			// counterpart at all (sender participant unknown). The source's
			// own ownership flag is authoritative for direction.
			name: "source-native ownership is outbound without a resolved author",
			candidate: activityrecord.Candidate{
				MessageID:        13,
				SourceID:         9,
				MessageType:      "chat",
				ConversationType: "direct_chat",
				SourceIsFromMe:   true,
				Counterparts: []activityrecord.Counterpart{
					{ParticipantID: 60, PersonID: new(int64(600)), RecipientType: "to"},
				},
			},
			maxDirect:     25,
			wantRefKind:   activityrecord.RefKindMessage,
			wantChannel:   activityrecord.ChannelChat,
			wantDirection: activityrecord.DirectionOutbound,
			wantOwner:     "",
			wantPersons: []activityrecord.EventPerson{
				{PersonID: 600, Role: activityrecord.RoleAddressed, Evidence: activityrecord.EvidenceDirect},
			},
		},
		{
			// A source-native chat sender is also a conversation member. Only
			// the 'from' row carries source-derived ownership, so the member
			// row must not count toward the broadcast threshold (maxDirect 1
			// with one real counterpart stays direct) or emit contact
			// evidence between the owner and their own person.
			name: "source-native sender's member row is not a counterpart",
			candidate: activityrecord.Candidate{
				MessageID:        14,
				SourceID:         9,
				MessageType:      "chat",
				ConversationType: "group_chat",
				SourceIsFromMe:   true,
				Counterparts: []activityrecord.Counterpart{
					{ParticipantID: 70, PersonID: new(int64(700)), RecipientType: "from", IsOwner: true},
					{ParticipantID: 70, PersonID: new(int64(700)), RecipientType: "member"},
					{ParticipantID: 71, PersonID: new(int64(701)), RecipientType: "member"},
				},
			},
			maxDirect:     1,
			wantRefKind:   activityrecord.RefKindMessage,
			wantChannel:   activityrecord.ChannelChat,
			wantDirection: activityrecord.DirectionOutbound,
			wantOwner:     "",
			wantPersons: []activityrecord.EventPerson{
				{PersonID: 701, Role: activityrecord.RoleMember, Evidence: activityrecord.EvidenceDirect},
			},
		},
		{
			// The owner's person can be reachable through a second participant
			// (an unconfirmed alias bound to the same curated person). Person
			// links are owner-relative, so that row is not contact evidence
			// either.
			name: "owner person linked via second participant is not a counterpart",
			candidate: activityrecord.Candidate{
				MessageID:        15,
				SourceID:         9,
				MessageType:      "chat",
				ConversationType: "group_chat",
				Counterparts: []activityrecord.Counterpart{
					{ParticipantID: 80, PersonID: new(int64(800)), RecipientType: "from", IsOwner: true, OwnerAddress: "me@example.com"},
					{ParticipantID: 81, PersonID: new(int64(800)), RecipientType: "member"},
					{ParticipantID: 82, PersonID: new(int64(801)), RecipientType: "member"},
				},
			},
			maxDirect:     25,
			wantRefKind:   activityrecord.RefKindMessage,
			wantChannel:   activityrecord.ChannelChat,
			wantDirection: activityrecord.DirectionOutbound,
			wantOwner:     "me@example.com",
			wantPersons: []activityrecord.EventPerson{
				{PersonID: 801, Role: activityrecord.RoleMember, Evidence: activityrecord.EvidenceDirect},
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			assert := assert.New(t)
			got := activityrecord.Classify(test.candidate, test.maxDirect)
			assert.Equal(test.wantRefKind, got.RefKind)
			assert.Equal(test.wantChannel, got.Channel)
			assert.Equal(test.wantDirection, got.Direction)
			assert.Equal(test.wantOwner, got.OwnerAddress)
			assert.Equal(test.wantPersons, got.Persons)
			if test.wantDirection == activityrecord.DirectionObserved {
				assert.Nil(got.OwnerSourceID)
			} else {
				requireSourceID := test.candidate.SourceID
				if requireSourceID == 0 {
					assert.Nil(got.OwnerSourceID)
				} else if assert.NotNil(got.OwnerSourceID) {
					assert.Equal(requireSourceID, *got.OwnerSourceID)
				}
			}
		})
	}
}
func TestClassifyKeepsOneStrongestDeterministicLinkPerPerson(t *testing.T) {
	got := activityrecord.Classify(activityrecord.Candidate{
		MessageID:        7,
		MessageType:      "email",
		ConversationType: "email_thread",
		Counterparts: []activityrecord.Counterpart{
			{ParticipantID: 40, PersonID: new(int64(400)), RecipientType: "from"},
			{ParticipantID: 41, RecipientType: "to", IsOwner: true},
			{ParticipantID: 42, PersonID: new(int64(400)), RecipientType: "cc"},
			{ParticipantID: 43, PersonID: new(int64(401)), RecipientType: "member"},
			{ParticipantID: 44, PersonID: new(int64(401)), RecipientType: "to"},
			{ParticipantID: 45, PersonID: new(int64(999)), RecipientType: "to", IsOwner: true},
		},
	}, 25)

	assert.Equal(t, []activityrecord.EventPerson{
		{PersonID: 400, Role: activityrecord.RoleSender, Evidence: activityrecord.EvidenceDirect},
		{PersonID: 401, Role: activityrecord.RoleAddressed, Evidence: activityrecord.EvidenceCoPresence},
	}, got.Persons)
}

func TestClassifyDefaultsInvalidThresholdAndOtherChannel(t *testing.T) {
	counterparts := []activityrecord.Counterpart{
		{ParticipantID: 1, RecipientType: "from", IsOwner: true},
	}
	for id := int64(2); id <= DefaultMaxDirectCounterparts+1; id++ {
		counterparts = append(counterparts, activityrecord.Counterpart{
			ParticipantID: id,
			PersonID:      new(id),
			RecipientType: "to",
		})
	}

	got := activityrecord.Classify(activityrecord.Candidate{
		MessageID:        8,
		MessageType:      "unknown",
		ConversationType: "unknown",
		Counterparts:     counterparts,
	}, 0)

	assert.Equal(t, activityrecord.ChannelOther, got.Channel)
	assert.Len(t, got.Persons, DefaultMaxDirectCounterparts)
	for _, link := range got.Persons {
		assert.Equal(t, activityrecord.EvidenceDirect, link.Evidence)
	}
}

func TestClassifyDoesNotReverseOnDuplicateSenderAliases(t *testing.T) {
	sender := int64(500)
	recipient := int64(501)

	got := activityrecord.Classify(activityrecord.Candidate{
		MessageID:        9,
		MessageType:      "email",
		ConversationType: "email_thread",
		Counterparts: []activityrecord.Counterpart{
			// One merged participant can have multiple immutable envelope
			// aliases. The duplicate rows must not let iteration order turn
			// an outbound message into an inbound one.
			{ParticipantID: sender, PersonID: &sender, RecipientType: "from"},
			{ParticipantID: sender, PersonID: &sender, RecipientType: "from", IsOwner: true, OwnerAddress: "me@example.test"},
			{ParticipantID: recipient, PersonID: &recipient, RecipientType: "to"},
		},
	}, 25)

	assert.Equal(t, activityrecord.DirectionOutbound, got.Direction)
	assert.Equal(t, "me@example.test", got.OwnerAddress)
}

// TestClassifyCountsAliasParticipantsOncePerPerson pins person-relative
// audience counting: several alias participants bound to one curated person
// are one counterpart, so an alias-heavy direct message stays below the
// broadcast threshold and keeps direct evidence.
func TestClassifyCountsAliasParticipantsOncePerPerson(t *testing.T) {
	contact := int64(700)
	other := int64(701)

	got := activityrecord.Classify(activityrecord.Candidate{
		MessageID:        16,
		SourceID:         9,
		MessageType:      "email",
		ConversationType: "email_thread",
		Counterparts: []activityrecord.Counterpart{
			{ParticipantID: 90, RecipientType: "from", IsOwner: true, OwnerAddress: "me@example.com"},
			// Three alias participants of the same curated person.
			{ParticipantID: 91, PersonID: &contact, RecipientType: "to"},
			{ParticipantID: 92, PersonID: &contact, RecipientType: "to"},
			{ParticipantID: 93, PersonID: &contact, RecipientType: "cc"},
			{ParticipantID: 94, PersonID: &other, RecipientType: "to"},
		},
	}, 2)

	assert.Equal(t, activityrecord.DirectionOutbound, got.Direction)
	assert.Equal(t, []activityrecord.EventPerson{
		{PersonID: contact, Role: activityrecord.RoleAddressed, Evidence: activityrecord.EvidenceDirect},
		{PersonID: other, Role: activityrecord.RoleAddressed, Evidence: activityrecord.EvidenceDirect},
	}, got.Persons,
		"two persons at the threshold stay direct despite four participant rows")
}

func TestClassifyCountsDuplicateAliasesOnceForBroadcasts(t *testing.T) {
	sender := int64(510)
	first := int64(511)
	second := int64(512)

	got := activityrecord.Classify(activityrecord.Candidate{
		MessageID:        10,
		MessageType:      "email",
		ConversationType: "email_thread",
		Counterparts: []activityrecord.Counterpart{
			{ParticipantID: sender, PersonID: &sender, RecipientType: "from", IsOwner: true},
			{ParticipantID: first, PersonID: &first, RecipientType: "to"},
			{ParticipantID: first, PersonID: &first, RecipientType: "to"},
			{ParticipantID: second, PersonID: &second, RecipientType: "to"},
		},
	}, 2)

	assert.Equal(t, activityrecord.DirectionOutbound, got.Direction)
	assert.Len(t, got.Persons, 2)
	for _, person := range got.Persons {
		assert.Equal(t, activityrecord.EvidenceDirect, person.Evidence,
			"two distinct recipients at the threshold are still direct")
	}
}
