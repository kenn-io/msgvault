package search_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/search"
)

func parseQuery(t *testing.T, q string) *search.Query {
	t.Helper()
	parsed := search.ParseOR(q)
	require.NoError(t, parsed.Err(), "parse %q", q)
	return parsed
}

func TestValidateMessageTypes_PresentTypePasses(t *testing.T) {
	q := parseQuery(t, "invoice message_type:email")
	assert.NoError(t, q.ValidateMessageTypes([]string{"beeper", "email", "imessage"}))
}

func TestValidateMessageTypes_AbsentTypeFailsLoudly(t *testing.T) {
	q := parseQuery(t, "message_type:mms")
	err := q.ValidateMessageTypes([]string{"beeper", "calendar_event", "email", "imessage", "sms"})
	require.Error(t, err)
	msg := err.Error()
	assert.Contains(t, msg, `"mms"`)
	assert.Contains(t, msg, "no messages in this archive")
	// The error teaches the archive's real vocabulary in the same breath.
	for _, present := range []string{"beeper", "calendar_event", "email", "imessage", "sms"} {
		assert.Contains(t, msg, present)
	}
}

func TestValidateMessageTypes_MultipleUnknownValues(t *testing.T) {
	q := parseQuery(t, "message_type:mms message_type:teams")
	err := q.ValidateMessageTypes([]string{"email", "imessage"})
	require.Error(t, err)
	msg := err.Error()
	assert.Contains(t, msg, `"mms", "teams"`)
	assert.Contains(t, msg, " match ")
}

func TestValidateMessageTypes_DuplicateFiltersDeduplicatedInError(t *testing.T) {
	q := parseQuery(t, "message_type:xyzzy message_type:xyzzy")
	err := q.ValidateMessageTypes([]string{"email"})
	require.Error(t, err)
	assert.Equal(t, 1, strings.Count(err.Error(), `"xyzzy"`))
}

func TestValidateMessageTypes_NoFilterNoValidation(t *testing.T) {
	q := parseQuery(t, "just words")
	assert.NoError(t, q.ValidateMessageTypes(nil))
}

func TestValidateMessageTypes_EmptyArchiveFailsEveryType(t *testing.T) {
	q := parseQuery(t, "message_type:email")
	assert.Error(t, q.ValidateMessageTypes(nil))
}
