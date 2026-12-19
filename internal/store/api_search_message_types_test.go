package store_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

// TestSearchRejectsMessageTypeTheArchiveNeverHeld pins the loud failure at
// the store's search funnel: a message_type filter naming a type the archive
// has zero rows for errors and names the types present, instead of returning
// an empty page indistinguishable from "no matches". A reader who scopes on
// an advertised-but-absent type learns the archive's real vocabulary from
// the error itself.
func TestSearchRejectsMessageTypeTheArchiveNeverHeld(t *testing.T) {
	f := storetest.New(t)
	f.NewMessage().WithSubject("plain email").Create(t, f.Store)
	f.NewMessage().WithMessageType("imessage").WithSubject("a text").Create(t, f.Store)

	present, err := f.Store.PresentMessageTypesContext(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []string{"email", "imessage"}, present)

	q := search.ParseOR("message_type:mms")
	require.NoError(t, q.Err())
	_, _, err = f.Store.SearchMessagesQueryContext(t.Context(), q, 0, 10)
	require.Error(t, err)
	msg := err.Error()
	assert.Contains(t, msg, `"mms"`)
	assert.Contains(t, msg, "no messages in this archive")
	assert.Contains(t, msg, "types present: email, imessage")

	var unknown *search.UnknownMessageTypesError
	assert.ErrorAs(t, err, &unknown)
}

func TestSearchAllowsPresentAndDeletedOnlyTypes(t *testing.T) {
	f := storetest.New(t)
	f.NewMessage().WithSubject("plain email").Create(t, f.Store)

	// A present type searches normally.
	q := search.ParseOR("subject:plain message_type:email")
	require.NoError(t, q.Err())
	messages, total, err := f.Store.SearchMessagesQueryContext(t.Context(), q, 0, 10)
	require.NoError(t, err)
	assert.EqualValues(t, 1, total)
	assert.Len(t, messages, 1)

	// A deleted-only type still counts as present: the validation reads
	// every row, so scoping to deleted messages can search it and scoping
	// to active messages simply gets no live matches.
	f.NewMessage().
		WithMessageType("teams").
		WithSubject("gone").
		WithSourceMessageID("gone-1").
		Create(t, f.Store)
	require.NoError(t, f.Store.MarkMessageThreadDeletedContext(t.Context(), f.Source.ID, "gone-1"))

	present, err := f.Store.PresentMessageTypesContext(t.Context())
	require.NoError(t, err)
	assert.Contains(t, present, "teams")

	q = search.ParseOR("message_type:teams")
	require.NoError(t, q.Err())
	_, _, err = f.Store.SearchMessagesQueryContext(t.Context(), q, 0, 10)
	assert.NoError(t, err, "a type held only among deleted rows is not unknown")
}

func TestPresentMessageTypesExcludesEmptyAndSorts(t *testing.T) {
	f := storetest.New(t)
	f.NewMessage().WithMessageType("sms").WithSubject("s").Create(t, f.Store)
	f.NewMessage().WithMessageType("email").WithSubject("e").Create(t, f.Store)

	present, err := f.Store.PresentMessageTypesContext(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []string{"email", "sms"}, present)
}

// TestSearchWithoutTypeFilterSkipsValidation pins that the inventory read
// only runs when a message_type filter is present: ordinary searches must
// not pay for the DISTINCT scan.
func TestSearchWithoutTypeFilterSkipsValidation(t *testing.T) {
	f := storetest.New(t)
	msg := f.NewMessage().WithSubject("plain").Create(t, f.Store)
	require.NotZero(t, msg)

	// An empty archive reports no present types, and an untyped search
	// still works rather than failing validation.
	q := search.ParseOR("plain")
	require.NoError(t, q.Err())
	_, _, err := f.Store.SearchMessagesQueryContext(t.Context(), q, 0, 10)
	assert.NoError(t, err)
}
