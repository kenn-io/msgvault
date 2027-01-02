package carddav

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProjectConflictContactAllowListsNormalizesAndBoundsFields(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	long := strings.Repeat("界", 90)
	raw := "BEGIN:VCARD\r\nVERSION:4.0\r\n" +
		"UID:private-uid\r\nURL:https://dav.invalid/private\r\n" +
		"NOTE:Authorization: Bearer private-token\r\nX-API-KEY:private-key\r\n" +
		"FN:\t Alice\u0001   Example \r\nFN:Ignored Second Name\r\n" +
		"EMAIL:MAILTO:alice@example.test\r\nEMAIL:alice@example.test\r\n" +
		"EMAIL:" + long + "\r\n" +
		"EMAIL:e2@example.test\r\nEMAIL:e3@example.test\r\nEMAIL:e4@example.test\r\n" +
		"EMAIL:e5@example.test\r\nEMAIL:e6@example.test\r\nEMAIL:e7@example.test\r\nEMAIL:e8@example.test\r\n" +
		"TEL:TEL:+1  555  0100;ext=42\r\nTEL:TEL:+1 555 0100;ext=42\r\nTEL:+1 555 0100\r\nEND:VCARD\r\n"

	got := projectConflictContact([]byte(raw), false)
	require.Equal(ConflictSidePresent, got.State)
	assert.Equal("Alice Example", got.DisplayName)
	require.Len(got.Emails, 8)
	assert.Equal("alice@example.test", got.Emails[0])
	assert.Equal([]string{"+1 555 0100;ext=42", "+1 555 0100"}, got.Phones)
	assert.True(got.Truncated)
	assert.LessOrEqual(len(got.Emails[1]), 256)
	assert.True(utf8.ValidString(got.Emails[1]))

	encoded, err := json.Marshal(got)
	require.NoError(err)
	text := string(encoded)
	for _, forbidden := range []string{"private-uid", "dav.invalid", "Authorization", "private-token", "private-key", "X-API-KEY", "Ignored Second Name"} {
		assert.NotContains(text, forbidden)
	}
}

func TestProjectConflictContactTombstoneAndMalformedAreFixed(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	deleted := projectConflictContact([]byte("credential=private-secret"), true)
	assert.Equal(ContactSummary{State: ConflictSideDeleted, Emails: []string{}, Phones: []string{}}, deleted)

	unavailable := projectConflictContact([]byte("not a vcard private-parser-marker"), false)
	assert.Equal(ContactSummary{State: ConflictSideUnavailable, Emails: []string{}, Phones: []string{}}, unavailable)
	encoded, err := json.Marshal(unavailable)
	require.NoError(t, err)
	assert.NotContains(string(encoded), "private-parser-marker")
}

func TestProjectConflictContactPreservesWhitespaceSeparatorsAndExactDeduplication(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	prefix := strings.Repeat("a", 256)
	raw := "BEGIN:VCARD\r\nVERSION:4.0\r\n" +
		"FN:Alice\\nExample\tPerson\r\n" +
		"EMAIL:" + prefix + "x@example.test\r\n" +
		"EMAIL:" + prefix + "y@example.test\r\n" +
		"EMAIL:" + prefix + "x@example.test\r\n" +
		"END:VCARD\r\n"

	got := projectConflictContact([]byte(raw), false)
	assert.Equal("Alice Example Person", got.DisplayName)
	require.Len(t, got.Emails, 2, "distinct normalized values sharing a clipped prefix are not duplicates")
	assert.Equal(got.Emails[0], got.Emails[1])
	assert.Len(got.Emails[0], 256)
	assert.True(got.Truncated)
}

func TestProjectConflictContactIgnoresLaterFNWithoutReportingTruncation(t *testing.T) {
	t.Parallel()
	raw := "BEGIN:VCARD\r\nVERSION:4.0\r\nFN:First Name\r\nFN:" +
		strings.Repeat("private-later-name", 40) + "\r\nEND:VCARD\r\n"
	got := projectConflictContact([]byte(raw), false)
	assert.Equal(t, "First Name", got.DisplayName)
	assert.False(t, got.Truncated)
}

func TestProjectConflictContactStructuredName(t *testing.T) {
	t.Parallel()
	got := projectConflictContact([]byte("BEGIN:VCARD\r\nVERSION:4.0\r\nN:Diaz;Ann\r\nEND:VCARD\r\n"), false)
	assert.Equal(t, "Ann Diaz", got.DisplayName)
}

func TestProjectConflictContactDecodesLegacyValues(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	raw := "BEGIN:VCARD\r\nVERSION:2.1\r\n" +
		"FN;CHARSET=UTF-8;ENCODING=QUOTED-PRINTABLE:=D0=90=D0=BD=D0=BD=D0=B0\r\n" +
		"EMAIL;ENCODING=QUOTED-PRINTABLE:alex=40example.test\r\n" +
		"EMAIL;CHARSET=X-UNKNOWN:skipped@example.test\r\n" +
		"TEL;ENCODING=QUOTED-PRINTABLE:+1=20202=20555=200100\r\nEND:VCARD\r\n"
	got := projectConflictContact([]byte(raw), false)
	assert.Equal(ConflictSidePresent, got.State)
	assert.Equal("Анна", got.DisplayName)
	assert.Equal([]string{"alex@example.test"}, got.Emails)
	assert.Equal([]string{"+1 202 555 0100"}, got.Phones)
}

func TestProjectConflictDifferencesDistinguishesGroupAndExplicitValueType(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	localGroup := []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Alice\r\nitem1.EMAIL:alice@example.test\r\nEND:VCARD\r\n")
	remoteGroup := []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Alice\r\nitem2.EMAIL:alice@example.test\r\nEND:VCARD\r\n")
	groupDiffs := projectConflictDifferences(localGroup, false, remoteGroup, false)
	require.Len(groupDiffs, 1)
	assert.Equal("EMAIL", groupDiffs[0].Property)
	assert.NotEqual(groupDiffs[0].Local, groupDiffs[0].Remote)

	localDate := []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Alice\r\nBDAY;VALUE=date:19900514\r\nEND:VCARD\r\n")
	remoteText := []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Alice\r\nBDAY;VALUE=text:19900514\r\nEND:VCARD\r\n")
	valueDiffs := projectConflictDifferences(localDate, false, remoteText, false)
	require.Len(valueDiffs, 1)
	assert.Equal("BDAY", valueDiffs[0].Property)
	assert.NotEqual(valueDiffs[0].Local, valueDiffs[0].Remote)

	// Difference after the 8th occurrence must still produce distinct sides.
	var sharedNotes strings.Builder
	for i := range 8 {
		sharedNotes.WriteString("NOTE:Shared note ")
		sharedNotes.WriteByte(byte('1' + i))
		sharedNotes.WriteString("\r\n")
	}
	localNine := []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Alice\r\n" + sharedNotes.String() + "NOTE:Local ninth\r\nEND:VCARD\r\n")
	remoteNine := []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Alice\r\n" + sharedNotes.String() + "NOTE:Remote ninth\r\nEND:VCARD\r\n")
	nineDiffs := projectConflictDifferences(localNine, false, remoteNine, false)
	require.Len(nineDiffs, 1)
	assert.Equal([]string{"Local ninth"}, nineDiffs[0].Local)
	assert.Equal([]string{"Remote ninth"}, nineDiffs[0].Remote)

	// Difference past byte 256 must still produce distinct bounded excerpts.
	longPrefix := strings.Repeat("a", 280)
	localLong := []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Alice\r\nNOTE:" + longPrefix + "local-tail\r\nEND:VCARD\r\n")
	remoteLong := []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Alice\r\nNOTE:" + longPrefix + "remote-tail\r\nEND:VCARD\r\n")
	longDiffs := projectConflictDifferences(localLong, false, remoteLong, false)
	require.Len(longDiffs, 1)
	assert.NotEqual(longDiffs[0].Local, longDiffs[0].Remote)
	require.Len(longDiffs[0].Local, 1)
	require.Len(longDiffs[0].Remote, 1)
	assert.Contains(longDiffs[0].Local[0], "local-tail")
	assert.Contains(longDiffs[0].Remote[0], "remote-tail")

	// Whitespace-only differences must still produce distinct displayed values.
	localWS := []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Alice\r\nNOTE:Hello  world\r\nEND:VCARD\r\n")
	remoteWS := []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Alice\r\nNOTE:Hello world\r\nEND:VCARD\r\n")
	wsDiffs := projectConflictDifferences(localWS, false, remoteWS, false)
	require.Len(wsDiffs, 1)
	assert.Equal("NOTE", wsDiffs[0].Property)
	assert.NotEqual(wsDiffs[0].Local, wsDiffs[0].Remote)

	// Implicit value-type differences across vCard 3 and 4 must remain visible.
	localV3 := []byte("BEGIN:VCARD\r\nVERSION:3.0\r\nUID:urn:uuid:1234\r\nFN:Alice\r\nN:;Alice;;;\r\nEND:VCARD\r\n")
	remoteV4 := []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:urn:uuid:1234\r\nFN:Alice\r\nN:;Alice;;;\r\nEND:VCARD\r\n")
	versionDiffs := projectConflictDifferences(localV3, false, remoteV4, false)
	for _, diff := range versionDiffs {
		assert.NotEqual(diff.Local, diff.Remote, "effective value-type diff for %s must show distinct sides", diff.Property)
	}
}
