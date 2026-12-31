package activityrecord

const maxIntroCounterparts = 4

// FirstContactKind describes the evidence for a person's first appearance.
type FirstContactKind string

const (
	FirstContactEmailIntro FirstContactKind = "email_intro"
	FirstContactObserved   FirstContactKind = "observed"
)

// FirstContactIntroducer identifies the sender of an introduction email.
type FirstContactIntroducer struct {
	ParticipantID int64  `json:"participant_id"`
	DisplayName   string `json:"display_name"`
	PersonID      *int64 `json:"person_id,omitzero" nullable:"false"`
}

// ClassifyFirstContact describes a person's earliest linked event using current identities.
func ClassifyFirstContact(candidate Candidate, personID, envelopeSenderID int64) (FirstContactKind, *FirstContactIntroducer) {
	direction, _ := direction(candidate.SourceIsFromMe, candidate.Counterparts)
	if IsMeetingMessageType(candidate.MessageType) || candidate.ConversationType != "email_thread" || direction != DirectionInbound || envelopeSenderID == 0 {
		return FirstContactObserved, nil
	}
	ownerLinked := OwnerLinked(candidate.Counterparts)
	var sender *Counterpart
	addressed := false
	others := map[audienceKey]struct{}{}
	for i := range candidate.Counterparts {
		c := &candidate.Counterparts[i]
		isTarget := c.PersonID != nil && *c.PersonID == personID
		if c.RecipientType == "from" {
			if envelopeSenderID == c.ParticipantID {
				sender = c
			}
			continue
		}
		if isTarget && (c.RecipientType == "to" || c.RecipientType == "cc") {
			addressed = true
		}
		if (c.RecipientType == "to" || c.RecipientType == "cc" || c.RecipientType == "bcc") && !isTarget && !ownerLinked(*c) {
			others[audienceKeyOf(*c)] = struct{}{}
		}
	}
	if sender != nil && !ownerLinked(*sender) && (sender.PersonID == nil || *sender.PersonID != personID) && addressed && len(others) <= maxIntroCounterparts {
		return FirstContactEmailIntro, &FirstContactIntroducer{ParticipantID: sender.ParticipantID, PersonID: sender.PersonID}
	}
	return FirstContactObserved, nil
}
