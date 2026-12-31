package activityrecord

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClassifyFirstContact(t *testing.T) {
	target, sender, ownerPerson := int64(10), int64(11), int64(13)
	owner := Counterpart{ParticipantID: 1, PersonID: &ownerPerson, RecipientType: "to", IsOwner: true}
	from := Counterpart{ParticipantID: 2, PersonID: &sender, RecipientType: "from"}
	addressed := Counterpart{ParticipantID: 3, PersonID: &target, RecipientType: "to"}
	email := Candidate{ConversationType: "email_thread", Counterparts: []Counterpart{owner, from, addressed}}
	ownerID := int64(11)
	targetRecipient := Counterpart{ParticipantID: 10, PersonID: &target, RecipientType: "cc"}
	ownerRecipient := Counterpart{ParticipantID: 11, PersonID: &ownerID, RecipientType: "to", IsOwner: true}
	unsavedSender := Counterpart{ParticipantID: 12, RecipientType: "from"}
	type testCase struct {
		name             string
		candidate        Candidate
		envelopeSenderID int64
		want             FirstContactKind
		introducer       int64
		person           *int64
	}
	tests := []testCase{
		{"introduction", email, 2, FirstContactEmailIntro, 2, &sender},
		{"group", Candidate{ConversationType: "group_chat", Counterparts: email.Counterparts}, 2, FirstContactObserved, 0, nil},
		{"inbound sender", Candidate{ConversationType: "email_thread", Counterparts: []Counterpart{owner, {ParticipantID: 3, PersonID: &target, RecipientType: "from"}, addressed}}, 3, FirstContactObserved, 0, nil},
		{"outbound email", Candidate{ConversationType: "email_thread", SourceIsFromMe: true, Counterparts: email.Counterparts}, 2, FirstContactObserved, 0, nil},
		{"bcc target", Candidate{ConversationType: "email_thread", Counterparts: []Counterpart{owner, from, {ParticipantID: 3, PersonID: &target, RecipientType: "bcc"}}}, 2, FirstContactObserved, 0, nil},
		{"unsaved sender", Candidate{ConversationType: "email_thread", Counterparts: []Counterpart{unsavedSender, ownerRecipient, targetRecipient}}, 12, FirstContactEmailIntro, 12, nil},
	}
	for _, n := range []int{maxIntroCounterparts, maxIntroCounterparts + 1} {
		c := email
		c.Counterparts = append([]Counterpart(nil), email.Counterparts...)
		for i := range n {
			id := int64(100 + i)
			c.Counterparts = append(c.Counterparts, Counterpart{ParticipantID: id, PersonID: &id, RecipientType: "cc"})
		}
		alias := int64(100)
		c.Counterparts = append(c.Counterparts, Counterpart{ParticipantID: 999, PersonID: &alias, RecipientType: "bcc"})
		want, intro, person := FirstContactEmailIntro, int64(2), &sender
		if n > maxIntroCounterparts {
			want, intro, person = FirstContactObserved, 0, nil
		}
		tests = append(tests, testCase{fmt.Sprintf("%d other recipients", n), c, 2, want, intro, person})
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			kind, intro := ClassifyFirstContact(tc.candidate, target, tc.envelopeSenderID)
			assert.Equal(tc.want, kind)
			if tc.introducer == 0 {
				assert.Nil(intro)
			} else if assert.NotNil(intro) {
				assert.Equal(tc.introducer, intro.ParticipantID)
				if tc.person == nil {
					assert.Nil(intro.PersonID)
				} else {
					require.NotNil(t, intro.PersonID)
					assert.Equal(*tc.person, *intro.PersonID)
				}
			}
		})
	}
}
