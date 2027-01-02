package calevent

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseICSMultiEventMissingPRODIDVersionAndDTSTAMP(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	raw := []byte("BEGIN:VCALENDAR\r\n" +
		"BEGIN:VEVENT\r\n" +
		"UID:first@example.org\r\n" +
		"DTSTART:20270401T090000Z\r\n" +
		"DTEND:20270401T100000Z\r\n" +
		"SUMMARY:Morning sync\r\n" +
		"END:VEVENT\r\n" +
		"BEGIN:VEVENT\r\n" +
		"UID:second@example.org\r\n" +
		"DTSTART:20270402T140000Z\r\n" +
		"DTEND:20270402T150000Z\r\n" +
		"SUMMARY:Afternoon review\r\n" +
		"END:VEVENT\r\n" +
		"END:VCALENDAR\r\n")

	components, err := ParseICS(raw, "", "UTC")
	require.NoError(err)
	require.Len(components, 2)
	assert.Equal("first@example.org", components[0].UID)
	assert.Equal("Morning sync", components[0].Summary)
	assert.True(components[0].Stamp.IsZero(), "synthesized DTSTAMP for encoding must not alter parsed Stamp")
	assert.Equal("second@example.org", components[1].UID)
	assert.Equal("Afternoon review", components[1].Summary)
	assert.True(components[1].Stamp.IsZero())

	// Each retained per-event VCALENDAR must round-trip through DecodeICS.
	for i, c := range components {
		decoded, ok, err := DecodeICS(c.Raw, []byte(`{}`), "UTC")
		require.NoErrorf(err, "DecodeICS event %d", i)
		require.True(ok)
		assert.Equal(c.UID, decoded.ICalUID)
	}
}
