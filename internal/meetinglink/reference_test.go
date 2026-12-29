package meetinglink

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/calrecur"
)

func TestParseMeetingLinkRef(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	for _, tc := range []struct {
		input string
		want  Ref
	}{
		{"msg:5", Ref{Kind: "msg", MessageID: 5}},
		{"evt:9@20270314", Ref{Kind: "evt", MessageID: 9, Identity: calrecur.Identity{Date: "2027-03-14", AllDay: true}}},
		{"evt:10@20270314T100000Z", Ref{Kind: "evt", MessageID: 10, Identity: calrecur.Identity{Instant: time.Date(2027, 3, 14, 10, 0, 0, 0, time.UTC)}}},
	} {
		ref, err := Parse(tc.input)
		require.NoError(err)
		assert.Equal(tc.want, ref)
	}
	for _, input := range []string{"msg:5@20270314", "evt:9@", "evt:9@20270230", "evt:0", "other:5"} {
		_, err := Parse(input)
		require.Error(err, input)
	}
}

func TestMeetingReferencePreservesFractionalSeconds(t *testing.T) {
	first, err := Parse("evt:1@20270314T100000.1Z")
	require.NoError(t, err)
	second, err := Parse("evt:1@20270314T100000.9Z")
	require.NoError(t, err)
	assert.Equal(t, "evt:1@20270314T100000.1Z", FormatOccurrence(first.OccurrenceRef))
	assert.Equal(t, "evt:1@20270314T100000.9Z", FormatOccurrence(second.OccurrenceRef))
}
