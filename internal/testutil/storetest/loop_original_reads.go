package storetest

import (
	"strconv"
	"time"
)

// PersistLoopOriginalReadFixture creates a current question and older acknowledgements.
func PersistLoopOriginalReadFixture(f *Fixture, acknowledgements int, now time.Time) {
	f.PersistEmail(EmailSpec{Thread: "question", Subject: "Can you send the contract?", From: "alex@example.test", To: []string{OwnerAddress}, Body: "Can you send the contract?", SentAt: now.Add(-2 * 24 * time.Hour)})
	for i := range acknowledgements {
		f.PersistEmail(EmailSpec{Thread: "ack-" + strconv.Itoa(i), From: "alex@example.test", To: []string{OwnerAddress}, Body: "Thanks!", SentAt: now.Add(-3 * 24 * time.Hour)})
	}
}

// PersistOpenLoops creates a question that waits on the owner and one that waits
// on someone else. It returns the message that anchors the first.
func PersistOpenLoops(f *Fixture, now time.Time) int64 {
	const owner, alex, sam = OwnerAddress, "alex@example.test", "sam@example.test"
	f.PersistEmail(EmailSpec{Thread: "owed", From: owner, To: []string{alex}, Body: "Hello", SentAt: now.Add(-10 * 24 * time.Hour)})
	owed := f.PersistEmail(EmailSpec{Thread: "owed", From: alex, To: []string{owner}, Subject: "Contract draft", Body: "Can you send the contract?", SentAt: now.Add(-5 * 24 * time.Hour)})
	f.PersistEmail(EmailSpec{Thread: "asked", From: owner, To: []string{sam}, Subject: "Lunch Friday?", Body: "Are you free?", SentAt: now.Add(-20 * 24 * time.Hour)})
	return owed
}
