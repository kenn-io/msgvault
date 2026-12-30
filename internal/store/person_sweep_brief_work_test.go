package store_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
)

func TestHasPersonSweepChangesAfterReportsNewActivity(t *testing.T) {
	checks := assert.New(t)
	requirements := require.New(t)
	f := newPersonSweepJournalFixture(t, true, false)
	sentAt := time.Date(2026, 8, 30, 12, 0, 0, 0, time.UTC)
	f.insertMessage(t, "brief-activity-1", "chat", f.aliceID, sentAt)

	high, err := f.store.LatestPersonSweepChangeSequence(t.Context())
	requirements.NoError(err)
	requirements.Positive(high, "inserting a scoped message must journal a change")

	fresh, err := f.store.HasPersonSweepChangesAfter(t.Context(), f.alicePersonID, 0)
	requirements.NoError(err)
	checks.True(fresh)

	fresh, err = f.store.HasPersonSweepChangesAfter(t.Context(), f.alicePersonID, high)
	requirements.NoError(err)
	checks.False(fresh, "a brief generated through the high water sees no new activity")

	f.insertMessage(t, "brief-activity-2", "chat", f.aliceID, sentAt.Add(time.Hour))
	fresh, err = f.store.HasPersonSweepChangesAfter(t.Context(), f.alicePersonID, high)
	requirements.NoError(err)
	checks.True(fresh, "a later message is new activity past the brief's boundary")

	_, err = f.store.HasPersonSweepChangesAfter(t.Context(), 0, 0)
	requirements.Error(err)
}

// The brief's pre-call window is evaluated against the cadence the contact
// projection derives at read time from last_contact_at and the person's contact
// frequency attribute; there is no stored cadence column.
func TestPersonSweepCadenceDueAtReadsDerivedContactCadence(t *testing.T) {
	checks := assert.New(t)
	requirements := require.New(t)
	f, personID := newActivityQueryFixture(t)
	last := time.Date(2026, 7, 30, 10, 0, 0, 0, time.UTC)

	_, hasDue, err := f.Store.PersonSweepCadenceDueAt(t.Context(), personID, last)
	requirements.NoError(err)
	checks.False(hasDue, "a person with no projected activity has no cadence")

	seedProjectedActivity(t, f, personID, []time.Time{last})
	days := int64(2)
	_, err = f.Store.SetPersonAttributeValueContext(t.Context(), store.PersonAttributeValueInput{
		PersonID: personID, DefinitionSlug: store.AttributeSlugContactFrequency,
		Value:  store.AttributeValue{Type: store.AttributeValueInteger, Integer: &days},
		Source: store.ProvenanceUser,
	})
	requirements.NoError(err)

	dueAt, hasDue, err := f.Store.PersonSweepCadenceDueAt(
		t.Context(), personID, last.AddDate(0, 0, 1))
	requirements.NoError(err)
	requirements.True(hasDue)
	checks.True(last.AddDate(0, 0, 2).Equal(dueAt),
		"the due date is the last contact plus the contact frequency")

	_, _, err = f.Store.PersonSweepCadenceDueAt(t.Context(), 0, last)
	requirements.Error(err)
}
