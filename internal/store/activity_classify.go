package store

import "slices"

const DefaultMaxDirectActivityCounterparts = 25

// ActivityClassification is the owner-relative interpretation of one native
// activity candidate. It lives in store so identity mutations can rebuild
// affected rows inside their authoritative transaction.
type ActivityClassification struct {
	RefKind       ActivityRefKind
	Channel       ActivityChannel
	Direction     ActivityDirection
	OwnerSourceID *int64
	OwnerAddress  string
	// Broadcast reports that the people on the message, counting each resolved
	// person once and leaving out the owner, outnumber the direct limit.
	Broadcast bool
	Persons   []ActivityEventPerson
}

// ClassifyActivityCandidate applies the same pure rules used by the external
// activity projector. Keeping one implementation prevents inline identity
// repairs from drifting from incremental and backstop projection.
func ClassifyActivityCandidate(
	candidate ActivityCandidate, maxDirectCounterparts int,
) ActivityClassification {
	// Call observations have their own attendance-aware summary. Ordinary
	// contact activity must not credit invitations or unsuccessful attempts.
	if candidate.MessageType == "call_record" && candidate.ConversationType == "call_history" {
		return ActivityClassification{
			RefKind: RefKindMessage, Channel: activityChannelFor(candidate.ConversationType, false), Direction: DirectionObserved,
		}
	}
	if maxDirectCounterparts <= 0 {
		maxDirectCounterparts = DefaultMaxDirectActivityCounterparts
	}
	counterparts := collapseActivityCounterparts(candidate.Counterparts)
	meeting := IsMeetingMessageType(candidate.MessageType)
	result := ActivityClassification{
		RefKind: RefKindMessage,
		Channel: activityChannelFor(candidate.ConversationType, meeting),
	}
	if meeting {
		result.RefKind = RefKindMeeting
	}

	result.Direction, result.OwnerAddress = activityDirection(candidate.SourceIsFromMe, counterparts)
	if result.Direction != DirectionObserved && candidate.SourceID > 0 {
		sourceID := candidate.SourceID
		result.OwnerSourceID = &sourceID
	}

	ownerLinked := activityOwnerLinked(counterparts)

	nonOwnerIDs := make(map[audienceKey]struct{}, len(counterparts))
	for _, counterpart := range counterparts {
		if ownerLinked(counterpart) {
			continue
		}
		nonOwnerIDs[activityAudienceKey(counterpart)] = struct{}{}
	}
	broadcast := len(nonOwnerIDs) > maxDirectCounterparts
	result.Broadcast = broadcast
	for _, counterpart := range counterparts {
		if ownerLinked(counterpart) || counterpart.PersonID == nil {
			continue
		}
		isSender := counterpart.RecipientType == recipientTypeFrom
		result.Persons = append(result.Persons, ActivityEventPerson{
			PersonID: *counterpart.PersonID,
			Role:     classifiedActivityRole(counterpart.RecipientType, isSender, meeting),
			Evidence: classifiedActivityEvidence(result.Direction, isSender, broadcast),
		})
	}
	result.Persons = strongestClassifiedActivityLinks(result.Persons)
	return result
}

// activityDirection applies owner-relative direction to counterpart evidence.
func activityDirection(sourceIsFromMe bool, counterparts []ActivityCounterpart) (direction ActivityDirection, ownerAddress string) {
	owningSenderIndex := -1
	for index, counterpart := range counterparts {
		if counterpart.RecipientType == recipientTypeFrom && counterpart.IsOwner {
			owningSenderIndex = index
			break
		}
	}
	switch {
	case sourceIsFromMe || owningSenderIndex >= 0:
		direction = DirectionOutbound
		if owningSenderIndex >= 0 {
			ownerAddress = counterparts[owningSenderIndex].OwnerAddress
		}
	case activityOwnerAmongNonSenders(counterparts):
		direction = DirectionInbound
		ownerAddress = firstActivityNonSenderOwnerAddress(counterparts)
	default:
		direction = DirectionObserved
	}
	return direction, ownerAddress
}

type audienceKey struct {
	person bool
	id     int64
}

func activityAudienceKey(counterpart ActivityCounterpart) audienceKey {
	if counterpart.PersonID != nil {
		return audienceKey{person: true, id: *counterpart.PersonID}
	}
	return audienceKey{id: counterpart.ParticipantID}
}

// activityOwnerLinked reports whether a counterpart of the message is the
// owner, or shares a participant or person with one of its owner
// counterparts, such as an alias linked to the owner's person.
func activityOwnerLinked(counterparts []ActivityCounterpart) func(ActivityCounterpart) bool {
	ownerParticipants := make(map[int64]struct{}, len(counterparts))
	ownerPersons := make(map[int64]struct{}, len(counterparts))
	for _, counterpart := range counterparts {
		if !counterpart.IsOwner {
			continue
		}
		ownerParticipants[counterpart.ParticipantID] = struct{}{}
		if counterpart.PersonID != nil {
			ownerPersons[*counterpart.PersonID] = struct{}{}
		}
	}
	return func(counterpart ActivityCounterpart) bool {
		if counterpart.IsOwner {
			return true
		}
		if _, owned := ownerParticipants[counterpart.ParticipantID]; owned {
			return true
		}
		if counterpart.PersonID == nil {
			return false
		}
		_, owned := ownerPersons[*counterpart.PersonID]
		return owned
	}
}

func collapseActivityCounterparts(counterparts []ActivityCounterpart) []ActivityCounterpart {
	if len(counterparts) < 2 {
		return counterparts
	}
	type key struct {
		participantID int64
		recipientType string
	}
	seen := make(map[key]int, len(counterparts))
	result := make([]ActivityCounterpart, 0, len(counterparts))
	for _, counterpart := range counterparts {
		k := key{participantID: counterpart.ParticipantID, recipientType: counterpart.RecipientType}
		index, found := seen[k]
		if !found {
			seen[k] = len(result)
			result = append(result, counterpart)
			continue
		}
		current := &result[index]
		if current.PersonID == nil && counterpart.PersonID != nil {
			personID := *counterpart.PersonID
			current.PersonID = &personID
		}
		if counterpart.IsOwner {
			current.IsOwner = true
			if current.OwnerAddress == "" ||
				(counterpart.OwnerAddress != "" && counterpart.OwnerAddress < current.OwnerAddress) {
				current.OwnerAddress = counterpart.OwnerAddress
			}
		}
	}
	return result
}

func activityChannelFor(conversationType string, meeting bool) ActivityChannel {
	if meeting {
		return ChannelMeeting
	}
	switch conversationType {
	case "email_thread":
		return ChannelEmail
	case "chat", "group_chat", "direct_chat", "channel":
		return ChannelChat
	default:
		return ChannelOther
	}
}

func activityOwnerAmongNonSenders(counterparts []ActivityCounterpart) bool {
	for _, counterpart := range counterparts {
		if counterpart.RecipientType != recipientTypeFrom && counterpart.IsOwner {
			return true
		}
	}
	return false
}

func firstActivityNonSenderOwnerAddress(counterparts []ActivityCounterpart) string {
	for _, counterpart := range counterparts {
		if counterpart.RecipientType != recipientTypeFrom && counterpart.IsOwner {
			return counterpart.OwnerAddress
		}
	}
	return ""
}

func classifiedActivityRole(recipientType string, sender, meeting bool) ActivityRole {
	switch {
	case sender && meeting:
		return RoleOrganizer
	case sender:
		return RoleSender
	case recipientType == "member":
		return RoleMember
	case meeting:
		return RoleAttendee
	default:
		return RoleAddressed
	}
}

func classifiedActivityEvidence(
	direction ActivityDirection, sender, broadcast bool,
) ActivityEvidence {
	switch direction {
	case DirectionOutbound:
		if !broadcast {
			return EvidenceDirect
		}
	case DirectionInbound:
		if sender {
			return EvidenceDirect
		}
	case DirectionObserved:
	}
	return EvidenceCoPresence
}

func strongestClassifiedActivityLinks(links []ActivityEventPerson) []ActivityEventPerson {
	strongest := make(map[int64]ActivityEventPerson, len(links))
	for _, link := range links {
		current, found := strongest[link.PersonID]
		if !found || strongerClassifiedActivityLink(link, current) {
			strongest[link.PersonID] = link
		}
	}
	result := make([]ActivityEventPerson, 0, len(strongest))
	for _, link := range strongest {
		result = append(result, link)
	}
	slices.SortFunc(result, func(left, right ActivityEventPerson) int {
		switch {
		case left.PersonID < right.PersonID:
			return -1
		case left.PersonID > right.PersonID:
			return 1
		default:
			return 0
		}
	})
	return result
}

func strongerClassifiedActivityLink(candidate, current ActivityEventPerson) bool {
	if candidate.Evidence != current.Evidence {
		return candidate.Evidence == EvidenceDirect
	}
	return classifiedActivityRolePriority(candidate.Role) <
		classifiedActivityRolePriority(current.Role)
}

func classifiedActivityRolePriority(role ActivityRole) int {
	switch role {
	case RoleSender:
		return 0
	case RoleOrganizer:
		return 1
	case RoleAddressed:
		return 2
	case RoleAttendee:
		return 3
	case RoleMember:
		return 4
	default:
		return 5
	}
}
