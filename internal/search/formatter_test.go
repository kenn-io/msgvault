package search

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFormatPipeORRoundTrip(t *testing.T) {
	for _, input := range []string{"alpha beta | gamma", `from:a@example.org alpha | subject:"a|b"`, `"a | b"`, `'a | b'`} {
		t.Run(input, func(t *testing.T) {
			parsed := ParseOR(input)
			require.NoError(t, parsed.Err())
			formatted := Format(parsed)
			roundTrip := ParseOR(formatted)
			require.NoError(t, roundTrip.Err())
			assert.Equal(t, parsed, roundTrip)
		})
	}
}

func TestFormatRoundTripsRepresentableQueryFields(t *testing.T) {
	hasAttachment := true
	after := time.Date(2024, 2, 1, 0, 0, 0, 0, time.UTC)
	before := time.Date(2024, 3, 1, 0, 0, 0, 0, time.UTC)
	larger := int64(1024)
	smaller := int64(4096)
	want := Query{
		TextTerms:       []string{"plain", "meeting notes", `quoted "phrase"`, `path\segment`, "subject:not-an-operator"},
		FromAddrs:       []string{"alice@example.com", "sender name"},
		ToAddrs:         []string{"bob@example.com"},
		CcAddrs:         []string{"carol@example.com"},
		BccAddrs:        []string{"archive@example.com"},
		Filenames:       []string{"Budget Plan%.pdf", "界.csv"},
		SubjectTerms:    []string{"project update", "«budget»", "“budget”", "„budget“", "‘budget’"},
		Labels:          []string{`Important "Review"`},
		HasAttachment:   &hasAttachment,
		BeforeDate:      &before,
		AfterDate:       &after,
		LargerThan:      &larger,
		SmallerThan:     &smaller,
		MessageTypes:    []string{"meeting_transcript", "sms"},
		ConversationIDs: []int64{42, 84},
	}

	formatted := Format(&want)
	got := Parse(formatted)

	require.NoError(t, got.Err(), "formatted query parses")
	assertQueryEqual(t, *got, want)
}

func TestFormatNilQuery(t *testing.T) {
	assert.Empty(t, Format(nil))
}

func TestFormatRoundTripsExplicitEmptyConversationScope(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	want := &Query{
		TextTerms:       []string{"needle"},
		ConversationIDs: []int64{},
	}

	formatted := Format(want)
	got := Parse(formatted)

	require.NoError(got.Err())
	assert.NotNil(got.ConversationIDs)
	assert.Empty(got.ConversationIDs)
	assert.False(got.IsEmpty())
}

// TestFormatCanonicalizesListIDAliases catches a formatter that drops List-Id
// restrictions while rebuilding a canonical query for an adapter boundary.
func TestFormatCanonicalizesListIDAliases(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	parsed := Parse(`list:"alerts example.test" list-id:updates.example.test list:third.example.test`)
	require.NoError(parsed.Err(), "initial query parses")

	formatted := Format(parsed)
	assert.Equal(
		`list:"alerts example.test" list:updates.example.test list:third.example.test`,
		formatted,
		"Format uses the canonical list: alias in ListIDs order",
	)

	roundTripped := Parse(formatted)
	require.NoError(roundTripped.Err(), "formatted query parses")
	assert.Equal(
		[]string{"alerts example.test", "updates.example.test", "third.example.test"},
		roundTripped.ListIDs,
		"ListIDs survive Format/Parse",
	)
}

func TestFormatRoundTripsExactDateTimes(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	after := time.Date(2024, 2, 1, 10, 30, 15, 123456789,
		time.FixedZone("UTC-5", -5*60*60))
	before := time.Date(2024, 3, 1, 0, 0, 0, 0,
		time.FixedZone("UTC+2", 2*60*60))

	formatted := Format(&Query{AfterDate: &after, BeforeDate: &before})
	assert.Contains(formatted, "after:2024-02-01T10:30:15.123456789-05:00")
	assert.Contains(formatted, "before:2024-03-01T00:00:00+02:00")

	parsed := Parse(formatted)
	require.NoError(parsed.Err(), "formatted exact dates parse")
	require.NotNil(parsed.AfterDate)
	require.NotNil(parsed.BeforeDate)
	assert.True(after.Equal(*parsed.AfterDate), "after instant")
	assert.True(before.Equal(*parsed.BeforeDate), "before instant")
	_, wantAfterOffset := after.Zone()
	_, gotAfterOffset := parsed.AfterDate.Zone()
	_, wantBeforeOffset := before.Zone()
	_, gotBeforeOffset := parsed.BeforeDate.Zone()
	assert.Equal(wantAfterOffset, gotAfterOffset, "after timezone offset")
	assert.Equal(wantBeforeOffset, gotBeforeOffset, "before timezone offset")
}

func TestFormatUsesDateOnlyForExactUTCMidnight(t *testing.T) {
	midnightUTC := time.Date(2024, 2, 1, 0, 0, 0, 0, time.UTC)
	nonMidnightUTC := time.Date(2024, 3, 1, 0, 0, 0, 1, time.UTC)

	formatted := Format(&Query{AfterDate: &midnightUTC, BeforeDate: &nonMidnightUTC})
	assert.Contains(t, formatted, "after:2024-02-01")
	assert.Contains(t, formatted, "before:2024-03-01T00:00:00.000000001Z")
}

func TestFormatPipeORIntersectsScopes(t *testing.T) {
	for _, tc := range []struct {
		input    string
		scope    Query
		want     string
		branches int
	}{
		{"message_type:sms alpha | gamma message_type:mms", Query{MessageTypes: []string{"mms"}}, "message_type:mms gamma", 0},
		{"message_type:sms alpha | gamma message_type:mms", Query{MessageTypes: []string{"email"}}, "conversation_id:" + conversationIDMatchNone, 0},
		{"account:other@example.org | subject:invoice", Query{AccountAddrs: []string{"work@example.org"}}, "account:work@example.org subject:invoice", 0},
		{"alpha | gamma", Query{MessageTypes: []string{"sms"}, AccountAddrs: []string{"work@example.org"}}, "account:work@example.org message_type:sms alpha | account:work@example.org message_type:sms gamma", 2},
	} {
		t.Run(tc.input+Format(&tc.scope), func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			q := ParseOR(tc.input)
			q.MessageTypes, q.AccountAddrs = tc.scope.MessageTypes, tc.scope.AccountAddrs
			formatted := Format(q)
			assert.Equal(tc.want, formatted)
			roundTrip := ParseOR(formatted)
			require.NoError(roundTrip.Err())
			if tc.branches > 0 {
				require.Len(roundTrip.Alternatives, tc.branches)
				for _, alternative := range roundTrip.Alternatives {
					assert.Equal(q.MessageTypes, alternative.MessageTypes)
					assert.Equal(q.AccountAddrs, alternative.AccountAddrs)
				}
			}
		})
	}
}

func TestFormatRoundTripsExclusions(t *testing.T) {
	after := time.Date(2024, 2, 1, 0, 0, 0, 0, time.UTC)
	before := time.Date(2024, 3, 1, 0, 0, 0, 0, time.UTC)
	larger := int64(1024)
	smaller := int64(4096)
	want := Query{
		TextTerms: []string{"plain", "-literal", "-", "--flag"},
		Exclude: Exclusions{
			TextTerms:       []string{"sam", "weekly digest", "from:not-op", "-dashed", "-", "--flag"},
			FromAddrs:       []string{"alerts@example.com", "bot name"},
			ToAddrs:         []string{"list@example.com"},
			CcAddrs:         []string{"cc@example.com"},
			BccAddrs:        []string{"bcc@example.com"},
			SubjectTerms:    []string{"out of office"},
			Labels:          []string{"SPAM", `My "Custom" Label`},
			Filenames:       []string{"draft plan.pdf"},
			ListIDs:         []string{"digest.example.org"},
			AccountAddrs:    []string{"work@example.org"},
			ReceivedAddrs:   []string{"mask@example.org"},
			HasAttachment:   new(true),
			AfterDate:       &after,
			BeforeDate:      &before,
			LargerThan:      &larger,
			SmallerThan:     &smaller,
			ConversationIDs: []int64{42, 84},
			MessageTypes:    []string{"sms", "mms"},
		},
	}

	formatted := Format(&want)
	got := Parse(formatted)
	require.NoError(t, got.Err(), "formatted excluded query parses: %s", formatted)
	assertQueryEqual(t, *got, want)

	// Verify Pipe OR with exclusions also round-trips.
	orParsed := ParseOR(`report -label:SPAM -"weekly digest" | -from:bot@example.com -draft`)
	require.NoError(t, orParsed.Err())
	orRoundTrip := ParseOR(Format(orParsed))
	require.NoError(t, orRoundTrip.Err())
	assert.Equal(t, orParsed, orRoundTrip)
}
