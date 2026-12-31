package activityrecord

import "slices"

const DefaultMaxDirectCounterparts = 25

// Classification is the owner-relative interpretation of one candidate.
type Classification struct {
	RefKind       RefKind
	Channel       Channel
	Direction     Direction
	OwnerSourceID *int64
	OwnerAddress  string
	// Broadcast reports that the people on the message, counting each resolved
	// person once and leaving out the owner, outnumber the direct limit.
	Broadcast bool
	Persons   []EventPerson
}

// Classify interprets a candidate from the owner's point of view. The projector
// and the merge and split repairs share it, so a repair inside an identity
// transaction cannot drift from ordinary projection.
func Classify(
	candidate Candidate, maxDirectCounterparts int,
) Classification {
	if maxDirectCounterparts <= 0 {
		maxDirectCounterparts = DefaultMaxDirectCounterparts
	}
	counterparts := collapseCounterparts(candidate.Counterparts)
	meeting := IsMeetingMessageType(candidate.MessageType)
	result := Classification{
		RefKind: RefKindMessage,
		Channel: channelFor(candidate.ConversationType, meeting),
	}
	if meeting {
		result.RefKind = RefKindMeeting
	}

	result.Direction, result.OwnerAddress = direction(candidate.SourceIsFromMe, counterparts)
	if result.Direction != DirectionObserved && candidate.SourceID > 0 {
		sourceID := candidate.SourceID
		result.OwnerSourceID = &sourceID
	}

	ownerLinked := OwnerLinked(counterparts)

	nonOwnerIDs := make(map[audienceKey]struct{}, len(counterparts))
	for _, counterpart := range counterparts {
		if ownerLinked(counterpart) {
			continue
		}
		nonOwnerIDs[audienceKeyOf(counterpart)] = struct{}{}
	}
	broadcast := len(nonOwnerIDs) > maxDirectCounterparts
	result.Broadcast = broadcast
	for _, counterpart := range counterparts {
		if ownerLinked(counterpart) || counterpart.PersonID == nil {
			continue
		}
		isSender := counterpart.RecipientType == "from"
		result.Persons = append(result.Persons, EventPerson{
			PersonID: *counterpart.PersonID,
			Role:     classifiedRole(counterpart.RecipientType, isSender, meeting),
			Evidence: classifiedEvidence(result.Direction, isSender, broadcast),
		})
	}
	result.Persons = strongestLinks(result.Persons)
	return result
}

// direction applies owner-relative direction to counterpart evidence.
func direction(sourceIsFromMe bool, counterparts []Counterpart) (direction Direction, ownerAddress string) {
	owningSenderIndex := -1
	for index, counterpart := range counterparts {
		if counterpart.RecipientType == "from" && counterpart.IsOwner {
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
	case ownerAmongNonSenders(counterparts):
		direction = DirectionInbound
		ownerAddress = firstNonSenderOwnerAddress(counterparts)
	default:
		direction = DirectionObserved
	}
	return direction, ownerAddress
}

type audienceKey struct {
	person bool
	id     int64
}

func audienceKeyOf(counterpart Counterpart) audienceKey {
	if counterpart.PersonID != nil {
		return audienceKey{person: true, id: *counterpart.PersonID}
	}
	return audienceKey{id: counterpart.ParticipantID}
}

// OwnerLinked reports whether a counterpart of the message is the
// owner, or shares a participant or person with one of its owner
// counterparts, such as an alias linked to the owner's person.
func OwnerLinked(counterparts []Counterpart) func(Counterpart) bool {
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
	return func(counterpart Counterpart) bool {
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

func collapseCounterparts(counterparts []Counterpart) []Counterpart {
	if len(counterparts) < 2 {
		return counterparts
	}
	type key struct {
		participantID int64
		recipientType string
	}
	seen := make(map[key]int, len(counterparts))
	result := make([]Counterpart, 0, len(counterparts))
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

func channelFor(conversationType string, meeting bool) Channel {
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

func ownerAmongNonSenders(counterparts []Counterpart) bool {
	for _, counterpart := range counterparts {
		if counterpart.RecipientType != "from" && counterpart.IsOwner {
			return true
		}
	}
	return false
}

func firstNonSenderOwnerAddress(counterparts []Counterpart) string {
	for _, counterpart := range counterparts {
		if counterpart.RecipientType != "from" && counterpart.IsOwner {
			return counterpart.OwnerAddress
		}
	}
	return ""
}

func classifiedRole(recipientType string, sender, meeting bool) Role {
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

func classifiedEvidence(
	direction Direction, sender, broadcast bool,
) Evidence {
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

func strongestLinks(links []EventPerson) []EventPerson {
	strongest := make(map[int64]EventPerson, len(links))
	for _, link := range links {
		current, found := strongest[link.PersonID]
		if !found || strongerLink(link, current) {
			strongest[link.PersonID] = link
		}
	}
	result := make([]EventPerson, 0, len(strongest))
	for _, link := range strongest {
		result = append(result, link)
	}
	slices.SortFunc(result, func(left, right EventPerson) int {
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

func strongerLink(candidate, current EventPerson) bool {
	if candidate.Evidence != current.Evidence {
		return candidate.Evidence == EvidenceDirect
	}
	return rolePriority(candidate.Role) <
		rolePriority(current.Role)
}

func rolePriority(role Role) int {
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
