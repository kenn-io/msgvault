package search

import (
	"strings"
	"testing"
	"time"
	_ "time/tzdata"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil/ptr"
)

func TestQueryPipeORRecursiveCriteria(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	q := ParseOR("alpha | from:a@example.com")
	q.DeletionScope = DeletionScopeDeleted
	require.NoError(q.Err())
	assert.False(q.IsEmpty())
	assert.True(q.HasTextTerms())
	q = &Query{Alternatives: []*Query{{}, {}}}
	assert.True(q.IsEmpty())
	assert.False(q.HasTextTerms())
	q.Alternatives[1] = Parse("before:invalid")
	require.Error(q.Err())
}

func TestParseQuotedAddressRegression(t *testing.T) {
	t.Run("pipe inside address", func(t *testing.T) {
		q := ParseOR("from:'a | b'")
		require.NoError(t, q.Err())
		assert.Empty(t, q.Alternatives)
		assert.Equal(t, []string{"a | b"}, q.FromAddrs)
	})
	t.Run("quoted address before pipe", func(t *testing.T) {
		q := ParseOR("from:'Dana Smith' | subject:Budget")
		require.NoError(t, q.Err())
		require.Len(t, q.Alternatives, 2)
		assert.Equal(t, []string{"dana smith"}, q.Alternatives[0].FromAddrs)
		assert.Equal(t, []string{"Budget"}, q.Alternatives[1].SubjectTerms)
	})
	t.Run("negated address before subject", func(t *testing.T) {
		q := Parse("-from:'Dana Smith' subject:Minutes")
		require.NoError(t, q.Err())
		assert.Equal(t, []string{"dana smith"}, q.Exclude.FromAddrs)
		assert.Equal(t, []string{"Minutes"}, q.SubjectTerms)
	})
}

func TestParsePipeOR(t *testing.T) {
	for _, tc := range []struct {
		input       string
		branches    int
		terms       []string
		plain       []string
		branchTerms [][]string
		labels      []string
		subjects    []string
		lists       []string
		invalid     bool
		branchError string
	}{
		{input: "alpha beta | gamma", branches: 2, plain: []string{"alpha", "beta", "|", "gamma"}, branchTerms: [][]string{{"alpha", "beta"}, {"gamma"}}},
		{input: "foo\tbar", terms: []string{"foo", "bar"}, plain: []string{"foo", "bar"}},
		{input: "foo\u00a0bar", terms: []string{"foo", "bar"}, plain: []string{"foo", "bar"}},
		{input: "foo\t| bar", terms: []string{"foo", "|", "bar"}, plain: []string{"foo", "|", "bar"}},
		{input: "foo |\u00a0bar", terms: []string{"foo", "|", "bar"}, plain: []string{"foo", "|", "bar"}},
		{input: "alpha|beta", terms: []string{"alpha|beta"}},
		{input: "a | b | c | d | e | f | g | h", branches: 8},
		{input: "alpha\t|\nbeta", terms: []string{"alpha", "|", "beta"}},
		{input: "alpha\u2003|\u2003beta", terms: []string{"alpha", "|", "beta"}},
		{input: "label:a|b", labels: []string{"a|b"}},
		{input: "subject:foo|bar", subjects: []string{"foo|bar"}},
		{input: "list:a|b", lists: []string{"a|b"}},
		{input: "https://example.org/a|b", terms: []string{"https://example.org/a|b"}},
		{input: "alpha| beta", terms: []string{"alpha|", "beta"}},
		{input: "alpha |beta", terms: []string{"alpha", "|beta"}},
		{input: `"alpha"|`, terms: []string{"alpha", "|"}},
		{input: `|"alpha"`, terms: []string{"|", "alpha"}},
		{input: `"a | b"`, terms: []string{"a | b"}},
		{input: `'a | b'`, terms: []string{"a | b"}},
		{input: `subject:"a|b"`, subjects: []string{"a|b"}},
		{input: `'alpha beta'`, terms: []string{"alpha beta"}},
		{input: `alpha"beta gamma"`, terms: []string{"alpha", "beta gamma"}},
		{input: "a |", invalid: true},
		{input: "| a", invalid: true},
		{input: "a || b", terms: []string{"a", "||", "b"}},
		{input: "a | | b", invalid: true},
		{input: "a | b | c | d | e | f | g | h | i", invalid: true},
		{input: "a | before:2025-13-45", invalid: true, branchError: "before:"},
		{input: "x | account:me", invalid: true, branchError: "account:"},
		{input: "a | label:", invalid: true},
	} {
		t.Run(tc.input, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			q := ParseWithOR(tc.input, true)
			if tc.invalid {
				require.Error(q.Err())
				if tc.branchError != "" {
					require.ErrorContains(q.Err(), tc.branchError)
					assert.NotContains(q.Err().Error(), "every pipe")
				}
				return
			}
			require.NoError(q.Err())
			require.Len(q.Alternatives, tc.branches)
			for i, terms := range tc.branchTerms {
				assert.Equal(terms, q.Alternatives[i].TextTerms)
			}
			if tc.plain != nil {
				assert.Equal(tc.plain, ParseWithOR(tc.input, false).TextTerms)
			}
			assert.Equal(tc.terms, q.TextTerms)
			assert.Equal(tc.labels, q.Labels)
			assert.Equal(tc.subjects, q.SubjectTerms)
			assert.Equal(tc.lists, q.ListIDs)
		})
	}
}

func TestQuotedWhitespace(t *testing.T) {
	assert.Equal(t, []string{"annual\tplan"}, Parse(`"annual	plan"`).TextTerms)
}

func TestParse(t *testing.T) {
	type testCase struct {
		name  string
		query string
		want  Query
	}

	type testGroup struct {
		name  string
		tests []testCase
	}

	testGroups := []testGroup{
		{
			name: "BasicOperators",
			tests: []testCase{
				{
					name:  "filename values",
					query: `filename:"Budget Plan%.pdf" filename:界.csv`,
					want:  Query{Filenames: []string{"Budget Plan%.pdf", "界.csv"}},
				},
				{
					name:  "from operator",
					query: "from:alice@example.com",
					want:  Query{FromAddrs: []string{"alice@example.com"}},
				},
				{
					name:  "to operator",
					query: "to:bob@example.com",
					want:  Query{ToAddrs: []string{"bob@example.com"}},
				},
				{
					name:  "multiple from",
					query: "from:alice@example.com from:bob@example.com",
					want:  Query{FromAddrs: []string{"alice@example.com", "bob@example.com"}},
				},
				{
					name:  "bare text",
					query: "hello world",
					want:  Query{TextTerms: []string{"hello", "world"}},
				},
				{
					name:  "bare text with apostrophe",
					query: "O'Neil",
					want:  Query{TextTerms: []string{"O'Neil"}},
				},
				{
					name:  "subject with apostrophe",
					query: "subject:O'Brien",
					want:  Query{SubjectTerms: []string{"O'Brien"}},
				},
				{
					name:  "quoted phrase",
					query: `"hello world"`,
					want:  Query{TextTerms: []string{"hello world"}},
				},
				{
					name:  "mixed operators and text",
					query: "from:alice@example.com meeting notes",
					want: Query{
						FromAddrs: []string{"alice@example.com"},
						TextTerms: []string{"meeting", "notes"},
					},
				},
			},
		},
		{
			name: "QuotedValues",
			tests: []testCase{
				{
					name:  "subject with quoted phrase",
					query: `subject:"meeting notes"`,
					want:  Query{SubjectTerms: []string{"meeting notes"}},
				},
				{
					name:  "subject with quoted phrase and other terms",
					query: `subject:"project update" from:alice@example.com`,
					want: Query{
						SubjectTerms: []string{"project update"},
						FromAddrs:    []string{"alice@example.com"},
					},
				},
				{
					name:  "label with quoted value containing spaces",
					query: `label:"My Important Label"`,
					want:  Query{Labels: []string{"My Important Label"}},
				},
				{
					name:  "mixed quoted and unquoted",
					query: `subject:urgent subject:"very important" search term`,
					want: Query{
						SubjectTerms: []string{"urgent", "very important"},
						TextTerms:    []string{"search", "term"},
					},
				},
				{
					name:  "from with quoted display name style (edge case)",
					query: `from:"alice@example.com"`,
					want:  Query{FromAddrs: []string{"alice@example.com"}},
				},
				{
					name:  "from display name with apostrophe",
					query: "from:O'Neil",
					want:  Query{FromAddrs: []string{"o'neil"}},
				},
				{
					name:  "negated uppercase from display name with apostrophe",
					query: "-FROM:O'Neil",
					want:  Query{Exclude: Exclusions{FromAddrs: []string{"o'neil"}}},
				},
				{name: "to with apostrophe", query: "to:O'Neil", want: Query{ToAddrs: []string{"o'neil"}}},
				{name: "negated to with apostrophe", query: "-to:O'Neil", want: Query{Exclude: Exclusions{ToAddrs: []string{"o'neil"}}}},
				{name: "negated uppercase to with apostrophe", query: "-TO:O'Neil", want: Query{Exclude: Exclusions{ToAddrs: []string{"o'neil"}}}},
				{name: "cc with apostrophe", query: "cc:O'Neil", want: Query{CcAddrs: []string{"o'neil"}}},
				{name: "bcc with apostrophe", query: "bcc:O'Neil", want: Query{BccAddrs: []string{"o'neil"}}},
				{name: "cc with apostrophe and following filter", query: "cc:O'Neil subject:Minutes", want: Query{CcAddrs: []string{"o'neil"}, SubjectTerms: []string{"Minutes"}}},
				{name: "from with apostrophe and literal OR", query: "from:O'Neil OR from:x", want: Query{FromAddrs: []string{"o'neil", "x"}, TextTerms: []string{"OR"}}},
				{name: "from with apostrophe and following phrase", query: `from:a'b "c d"`, want: Query{FromAddrs: []string{"a'b"}, TextTerms: []string{"c d"}}},
				{
					name:  "quoted from display name with apostrophe",
					query: `from:"O'Neil"`,
					want:  Query{FromAddrs: []string{"o'neil"}},
				},
				{
					name:  "from display name with apostrophe and following filter",
					query: `from:O'Neil subject:Minutes`,
					want: Query{
						FromAddrs:    []string{"o'neil"},
						SubjectTerms: []string{"Minutes"},
					},
				},
				{
					name:  "single-quoted phrase",
					query: `'foo bar'`,
					want:  Query{TextTerms: []string{"foo bar"}},
				},
				{
					name:  "negated single-quoted phrase",
					query: `-'foo bar'`,
					want:  Query{Exclude: Exclusions{TextTerms: []string{"foo bar"}}},
				},
				{
					name:  "from address with apostrophe",
					query: `from:dana.o'neil@example.test`,
					want:  Query{FromAddrs: []string{"dana.o'neil@example.test"}},
				},
				{
					name:  "empty subject value is dropped",
					query: `subject:""`,
					want:  Query{},
				},
				{
					name:  "bare subject operator with no value is dropped",
					query: `subject:`,
					want:  Query{},
				},
				{
					name:  "punctuation-only subject value is preserved",
					query: `subject:"!!!"`,
					want:  Query{SubjectTerms: []string{"!!!"}},
				},
			},
		},
		{
			name: "QuotedPhrasesWithColons",
			tests: []testCase{
				{
					name:  "quoted phrase with colon",
					query: `"foo:bar"`,
					want:  Query{TextTerms: []string{"foo:bar"}},
				},
				{
					name:  "quoted phrase with time",
					query: `"meeting at 10:30"`,
					want:  Query{TextTerms: []string{"meeting at 10:30"}},
				},
				{
					name:  "quoted phrase with URL-like content",
					query: `"check http://example.com"`,
					want:  Query{TextTerms: []string{"check http://example.com"}},
				},
				{
					name:  "quoted phrase with multiple colons",
					query: `"a:b:c:d"`,
					want:  Query{TextTerms: []string{"a:b:c:d"}},
				},
				{
					name:  "quoted colon phrase mixed with real operator",
					query: `from:alice@example.com "subject:not an operator"`,
					want: Query{
						FromAddrs: []string{"alice@example.com"},
						TextTerms: []string{"subject:not an operator"},
					},
				},
				{
					name:  "operator followed by quoted colon phrase",
					query: `"re: meeting notes" from:bob@example.com`,
					want: Query{
						TextTerms: []string{"re: meeting notes"},
						FromAddrs: []string{"bob@example.com"},
					},
				},
			},
		},
		{
			name: "Labels",
			tests: []testCase{
				{
					name:  "multiple labels",
					query: "label:INBOX l:work",
					want:  Query{Labels: []string{"INBOX", "work"}},
				},
				{
					name:  "empty label ignored",
					query: "label:",
					want:  Query{},
				},
				{
					name:  "empty label with other terms",
					query: "label: hello",
					want:  Query{TextTerms: []string{"hello"}},
				},
			},
		},
		{
			name: "Subject",
			tests: []testCase{
				{
					name:  "simple subject",
					query: "subject:urgent",
					want:  Query{SubjectTerms: []string{"urgent"}},
				},
			},
		},
		{
			name: "MessageType",
			tests: []testCase{
				{
					name:  "colon operator",
					query: "message_type:sms lunch",
					want: Query{
						MessageTypes: []string{"sms"},
						TextTerms:    []string{"lunch"},
					},
				},
				{
					name:  "equals operator",
					query: "message_type=sms lunch",
					want: Query{
						MessageTypes: []string{"sms"},
						TextTerms:    []string{"lunch"},
					},
				},
				{
					name:  "normalizes value",
					query: "message_type:SMS",
					want:  Query{MessageTypes: []string{"sms"}},
				},
			},
		},
		{
			name: "HasAttachment",
			tests: []testCase{
				{
					name:  "has attachment",
					query: "has:attachment",
					want:  Query{HasAttachment: new(true)},
				},
			},
		},
		{
			name: "Dates",
			tests: []testCase{
				{
					name:  "after and before dates",
					query: "after:2024-01-15 before:2024-06-30",
					want: Query{
						AfterDate:  new(ptr.Date(2024, 1, 15)),
						BeforeDate: new(ptr.Date(2024, 6, 30)),
					},
				},
			},
		},
		{
			name: "Sizes",
			tests: []testCase{
				{
					name:  "larger than 5M",
					query: "larger:5M",
					want:  Query{LargerThan: new(int64(5 * 1024 * 1024))},
				},
				{
					name:  "smaller than 100K",
					query: "smaller:100K",
					want:  Query{SmallerThan: new(int64(100 * 1024))},
				},
				{
					name:  "larger than 1G",
					query: "larger:1G",
					want:  Query{LargerThan: new(int64(1024 * 1024 * 1024))},
				},
			},
		},
		{
			name: "DomainNormalization",
			tests: []testCase{
				{
					name:  "from bare domain remains ambiguous",
					query: "from:example.com",
					want:  Query{FromAddrs: []string{"example.com"}},
				},
				{
					name:  "from with @ prefix unchanged",
					query: "from:@example.com",
					want:  Query{FromAddrs: []string{"@example.com"}},
				},
				{
					name:  "from full email unchanged",
					query: "from:alice@example.com",
					want:  Query{FromAddrs: []string{"alice@example.com"}},
				},
				{
					name:  "from bare word without dot unchanged",
					query: "from:alice",
					want:  Query{FromAddrs: []string{"alice"}},
				},
				{
					name:  "from dotted local part unchanged",
					query: "from:john.doe",
					want:  Query{FromAddrs: []string{"john.doe"}},
				},
				{
					name:  "dotted local part with three segments unchanged",
					query: "to:first.middle.last",
					want:  Query{ToAddrs: []string{"first.middle.last"}},
				},
			},
		},
		{
			name: "ComplexQuery",
			tests: []testCase{
				{
					name:  "complex query",
					query: `from:alice@example.com to:bob@example.com subject:meeting has:attachment after:2024-01-01 "project report"`,
					want: Query{
						FromAddrs:     []string{"alice@example.com"},
						ToAddrs:       []string{"bob@example.com"},
						SubjectTerms:  []string{"meeting"},
						TextTerms:     []string{"project report"},
						HasAttachment: new(true),
						AfterDate:     new(ptr.Date(2024, 1, 1)),
					},
				},
			},
		},
	}

	for _, group := range testGroups {
		t.Run(group.name, func(t *testing.T) {
			for _, tt := range group.tests {
				t.Run(tt.name, func(t *testing.T) {
					got := Parse(tt.query)
					assertQueryEqual(t, *got, tt.want)
				})
			}
		})
	}
}

// TestParseListIDOperators catches the List-Id aliases being treated as
// Gmail-only text instead of ordered local structured filters.
func TestParseListIDOperators(t *testing.T) {
	cases := []struct {
		name  string
		query string
		want  []string
	}{
		{name: "list alias", query: "list:alerts.example.test", want: []string{"alerts.example.test"}},
		{name: "list id alias", query: "list-id:alerts.example.test", want: []string{"alerts.example.test"}},
		{name: "quoted value", query: `list:"alerts.example.test"`, want: []string{"alerts.example.test"}},
		{name: "repeated values retain order", query: "list:first list-id:second list:third", want: []string{"first", "second", "third"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			q := Parse(tc.query)
			assert.Equal(tc.want, q.ListIDs, "ListIDs")
			assert.Empty(q.UnsupportedOperators, "List-Id aliases must be locally supported")
			assert.Empty(q.TextTerms, "List-Id aliases must not be retained as text")
			assert.NoError(q.Err(), "List-Id aliases accept free-text values")
		})
	}
}

func TestParseListIDOperatorsRejectParenthesizedSyntax(t *testing.T) {
	q := Parse("list:(alerts.example.test)")

	require.ErrorContains(t, q.Err(), "parenthesized")
	assert.Empty(t, q.ListIDs)
}

func TestParse_RelativeDates(t *testing.T) {
	fixedNow := time.Date(2025, 6, 15, 0, 0, 0, 0, time.UTC)
	p := &Parser{Now: func() time.Time { return fixedNow }}

	tests := []struct {
		name  string
		query string
		want  Query
	}{
		{
			name:  "newer_than days",
			query: "newer_than:7d",
			want:  Query{AfterDate: new(ptr.Date(2025, 6, 8))},
		},
		{
			name:  "older_than weeks",
			query: "older_than:2w",
			want:  Query{BeforeDate: new(ptr.Date(2025, 6, 1))},
		},
		{
			name:  "newer_than months",
			query: "newer_than:1m",
			want:  Query{AfterDate: new(ptr.Date(2025, 5, 15))},
		},
		{
			name:  "older_than years",
			query: "older_than:1y",
			want:  Query{BeforeDate: new(ptr.Date(2024, 6, 15))},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := p.Parse(tt.query)
			assertQueryEqual(t, *got, tt.want)
		})
	}
}

// TestParse_InvalidOperatorValues verifies that a known operator given an
// unparseable value records an error on the Query (surfaced via Err) instead
// of silently dropping the filter and running a wider search. Each class of
// typed operator (date, relative age, size, has) is covered. The offending
// value and operator name must appear in the message.
func TestParse_InvalidOperatorValues(t *testing.T) {
	cases := []struct {
		name      string
		query     string
		wantValue string
		wantOp    string
	}{
		{"ambiguous slash date", "after:02/05/2026", "YYYY-MM-DD", "after:"},
		{"before bad date", "test before:2025-13-45", "2025-13-45", "before:"},
		{"after bad date", "after:2025-99-01", "2025-99-01", "after:"},
		{"larger bad size", "larger:5X", "5X", "larger:"},
		{"smaller bad size", "smaller:abc", "abc", "smaller:"},
		{"older_than bad age", "older_than:99q", "99q", "older_than:"},
		{"newer_than bad age", "newer_than:7z", "7z", "newer_than:"},
		{"empty from", "from:", "non-empty address", "from:"},
		{"empty to with text", `receipt to:""`, "non-empty address", "to:"},
		{"whitespace cc", `cc:"   "`, "non-empty address", "cc:"},
		{"empty bcc", "bcc:", "non-empty address", "bcc:"},
		{"empty subject with space", "subject: plan", "non-empty subject", "subject:"},
		{"empty quoted subject", `subject:""`, "non-empty subject", "subject:"},
		{"empty label with space", "label: work", "non-empty label", "label:"},
		{"empty l alias", "l:", "non-empty label", "l:"},
		{"empty filename", `filename:"   "`, "non-empty filename", "filename:"},
		{"empty list", "list:", "non-empty list", "list:"},
		{"empty list-id", `list-id:""`, "non-empty list", "list-id:"},
		{"empty message_type", "message_type:", "non-empty message type", "message_type:"},
		{"has bad value", "has:banana", "banana", "has:"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			err := Parse(tc.query).Err()
			require.Error(t, err, "Parse(%q).Err()", tc.query)
			assert.Contains(err.Error(), tc.wantValue, "error names bad value")
			assert.Contains(err.Error(), tc.wantOp, "error names operator")
		})
	}
}

// TestParse_ValidOperatorValues_NoError verifies clean queries and known
// operators with valid values never populate Err.
func TestParse_ValidOperatorValues_NoError(t *testing.T) {
	queries := []string{
		"test",
		"from:alice@example.com meeting",
		"before:2024-01-01 after:2023-01-01",
		"before:20/05/2026", "before:05/20/2026", "before:05/05/2026",
		"larger:5M smaller:1G",
		"older_than:7d newer_than:1w",
		"has:attachment",
		"has:attachments",
		`"is:unread"`,
		`-"in:spam"`,
		`is:" "`,
		"foo:bar",   // unknown operator: kept as text, not an error
		"list:name", // supported List-Id filter
	}
	for _, q := range queries {
		t.Run(q, func(t *testing.T) {
			assert.NoError(t, Parse(q).Err(), "Parse(%q).Err()", q)
		})
	}
}

// TestParse_TopLevelWrapper ensures the convenience Parse() function
// works correctly with relative date operators (verifies wiring to NewParser).
func TestParse_TopLevelWrapper(t *testing.T) {
	// Test that Parse() handles relative dates without panicking
	// and returns a non-nil AfterDate (the exact value depends on current time)
	q := Parse("newer_than:1d")
	assert.NotNil(t, q.AfterDate, "Parse(\"newer_than:1d\") should set AfterDate")

	// Also verify older_than sets BeforeDate
	q = Parse("older_than:1w")
	assert.NotNil(t, q.BeforeDate, "Parse(\"older_than:1w\") should set BeforeDate")
}

// TestParser_NilNow verifies that a Parser with nil Now function doesn't panic
// and correctly handles relative date operators by falling back to time.Now().
func TestParser_NilNow(t *testing.T) {
	assert := assert.New(t)
	p := &Parser{Now: nil}

	// Should not panic and should return a valid result
	q := p.Parse("newer_than:1d")
	require.NotNil(t, q.AfterDate, "Parser{Now: nil}.Parse(\"newer_than:1d\") should set AfterDate")

	now := time.Now().UTC()
	// AfterDate should be within a tight window around now-24h
	// Allow some tolerance for test execution time: between now-36h and now-12h
	earliestExpected := now.Add(-36 * time.Hour)
	latestExpected := now.Add(-12 * time.Hour)

	assert.False(q.AfterDate.Before(earliestExpected), "AfterDate %v is too far in the past (expected after %v)", q.AfterDate, earliestExpected)
	assert.False(q.AfterDate.After(latestExpected), "AfterDate %v is too recent (expected before %v)", q.AfterDate, latestExpected)
	assert.False(q.AfterDate.After(now), "AfterDate %v is in the future", q.AfterDate)
}

func TestQuery_IsEmpty(t *testing.T) {
	tests := []struct {
		query   string
		isEmpty bool
	}{
		{"", true},
		{"from:alice@example.com", false},
		{"list:alerts.example.test", false},
		{"hello", false},
		{"has:attachment", false},
		{`filename:"Budget Plan%.pdf" filename:界.csv`, false},
	}

	for _, tt := range tests {
		t.Run(tt.query, func(t *testing.T) {
			q := Parse(tt.query)
			assert.Equal(t, tt.isEmpty, q.IsEmpty(), "IsEmpty(%q)", tt.query)
		})
	}

	t.Run("AccountIDs only", func(t *testing.T) {
		q := &Query{}
		id := int64(42)
		q.AccountIDs = []int64{id}
		assert.False(t, q.IsEmpty(), "IsEmpty() = true for query with AccountIDs set")
	})
}

func TestParseConversationID(t *testing.T) {
	assert := assert.New(t)
	q := Parse("conversation_id:42 conversation_id:84")

	require.NoError(t, q.Err())
	assert.Equal([]int64{42, 84}, q.ConversationIDs)
	assert.False(q.IsEmpty())
	assert.True(q.HasOperators())
}

func TestQueryHasOperatorsPreservesExplicitEmptyConversationScope(t *testing.T) {
	q := &Query{ConversationIDs: []int64{}}

	assert.True(t, q.HasOperators())
	assert.False(t, q.IsEmpty())
}

func TestParseConversationIDRejectsNonPositiveAndInvalidValues(t *testing.T) {
	for _, value := range []string{"0", "-1", "abc", ""} {
		t.Run(value, func(t *testing.T) {
			q := Parse("conversation_id:" + value)

			require.Error(t, q.Err())
			assert.Empty(t, q.ConversationIDs)
			assert.Empty(t, q.TextTerms, "known invalid operator must not widen into text search")
		})
	}
}

func TestLiteralORWarnings(t *testing.T) {
	for _, tc := range []struct {
		query string
		warn  bool
	}{
		{"from:@a.example OR from:@b.example", true},
		{"OR", true},
		{"alpha | OR", true},
		{`"OR"`, false},
		{`'OR'`, false},
		{`"OR`, false},
		{"or", false},
		{"WORD", false},
		{"from:OR", false},
		{`subject:"OR"`, false},
	} {
		t.Run(tc.query, func(t *testing.T) {
			assert.Equal(t, tc.warn, len(LiteralORWarnings(tc.query)) > 0)
		})
	}
	assert.Equal(t, LiteralORWarnings("subject:(annual plan) {annual plan}"), LiteralORWarnings("subject:( annual plan ) { annual plan }"))
	assert.Empty(t, LiteralORWarnings("( ) { } annual"))
	assert.Empty(t, LiteralORWarnings(`"subject:(budget)" -"from:{alice}" :( (: () {…} (`))
	assert.Len(t, LiteralORWarnings("annual NOT plan AND AND subject:(annual plan) {{annual noodles}}"), 4)
	assert.Empty(t, LiteralORWarnings(`"NOT" 'AND' subject:"(annual)" “{plan}”`))
}

func TestParseNegation(t *testing.T) {
	fixedNow := time.Date(2025, 6, 15, 0, 0, 0, 0, time.UTC)
	p := &Parser{Now: func() time.Time { return fixedNow }}

	tests := []struct {
		name  string
		query string
		want  Query
	}{
		{
			name:  "negated word and positive terms",
			query: "quarterly report -sam",
			want: Query{
				TextTerms: []string{"quarterly", "report"},
				Exclude:   Exclusions{TextTerms: []string{"sam"}},
			},
		},
		{
			name:  "negated double-quoted phrase",
			query: `project -"weekly digest"`,
			want: Query{
				TextTerms: []string{"project"},
				Exclude:   Exclusions{TextTerms: []string{"weekly digest"}},
			},
		},
		{
			name:  "negated single-quoted phrase",
			query: `project -'weekly digest'`,
			want: Query{
				TextTerms: []string{"project"},
				Exclude:   Exclusions{TextTerms: []string{"weekly digest"}},
			},
		},
		{
			name:  "negated quoted phrase with colon stays text",
			query: `-"from:alice"`,
			want: Query{
				Exclude: Exclusions{TextTerms: []string{"from:alice"}},
			},
		},
		{
			name:  "negated quoted phrase with escaped quotes",
			query: `-"say \"hello\""`,
			want: Query{
				Exclude: Exclusions{TextTerms: []string{`say "hello"`}},
			},
		},
		{
			name:  "quoted leading dash stays positive text",
			query: `"-sam" "-label:SPAM"`,
			want: Query{
				TextTerms: []string{"-sam", "-label:SPAM"},
			},
		},
		{
			name:  "hyphenated words stay literal positive text",
			query: "co-op follow-up foo-bar-baz",
			want: Query{
				TextTerms: []string{"co-op", "follow-up", "foo-bar-baz"},
			},
		},
		{
			name:  "negated hyphenated word",
			query: "-co-op",
			want: Query{
				Exclude: Exclusions{TextTerms: []string{"co-op"}},
			},
		},
		{
			name:  "standalone dash and double dashes stay literal positive text",
			query: "hello - world -- --verbose ---",
			want: Query{
				TextTerms: []string{"hello", "-", "world", "--", "--verbose", "---"},
			},
		},
		{
			name:  "empty negated quote dropped",
			query: `hello -""`,
			want: Query{
				TextTerms: []string{"hello"},
			},
		},
		{
			name:  "negated labels and shorthand",
			query: `report -label:SPAM -l:INBOX -label:"My Label"`,
			want: Query{
				TextTerms: []string{"report"},
				Exclude:   Exclusions{Labels: []string{"SPAM", "INBOX", "My Label"}},
			},
		},
		{
			name:  "negated address operators with domain normalization",
			query: `-from:alice@example.com -from:spam.org -to:bob@example.com -cc:team.io -bcc:archive@example.com`,
			want: Query{
				Exclude: Exclusions{
					FromAddrs: []string{"alice@example.com", "spam.org"},
					ToAddrs:   []string{"bob@example.com"},
					CcAddrs:   []string{"team.io"},
					BccAddrs:  []string{"archive@example.com"},
				},
			},
		},
		{
			name:  "negated subject filename list account received",
			query: `-subject:"out of office" -filename:"draft plan.pdf" -list:digest.example.org -list-id:alerts -account:work@example.org -received:mask@example.org`,
			want: Query{
				Exclude: Exclusions{
					SubjectTerms:  []string{"out of office"},
					Filenames:     []string{"draft plan.pdf"},
					ListIDs:       []string{"digest.example.org", "alerts"},
					AccountAddrs:  []string{"work@example.org"},
					ReceivedAddrs: []string{"mask@example.org"},
				},
			},
		},
		{
			name:  "negated has dates sizes type conversation",
			query: `-has:attachment -after:2024-01-01 -before:2024-06-01 -larger:5M -smaller:100K -message_type:sms -message_type=MMS -conversation_id:42`,
			want: Query{
				Exclude: Exclusions{
					HasAttachment:   new(true),
					AfterDate:       new(ptr.Date(2024, 1, 1)),
					BeforeDate:      new(ptr.Date(2024, 6, 1)),
					LargerThan:      new(int64(5 * 1024 * 1024)),
					SmallerThan:     new(int64(100 * 1024)),
					MessageTypes:    []string{"sms", "mms"},
					ConversationIDs: []int64{42},
				},
			},
		},
		{
			name:  "negated relative dates",
			query: `-newer_than:7d -older_than:1y`,
			want: Query{
				Exclude: Exclusions{
					AfterDate:  new(ptr.Date(2025, 6, 8)),
					BeforeDate: new(ptr.Date(2024, 6, 15)),
				},
			},
		},
		{
			name:  "unknown negated operator treated as excluded text",
			query: `-foo:bar -10:30`,
			want: Query{
				Exclude: Exclusions{TextTerms: []string{"foo:bar", "10:30"}},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := p.Parse(tt.query)
			require.NoError(t, got.Err(), "Parse(%q).Err()", tt.query)
			assertQueryEqual(t, *got, tt.want)
		})
	}
}

func TestParseNegationErrors(t *testing.T) {
	cases := []struct {
		name        string
		query       string
		wantContain string
	}{
		{"negated include cold", "-include:cold", "cannot be negated"},
		{"negated empty from", "-from:", "non-empty address"},
		{"negated empty to", `-to:""`, "non-empty address"},
		{"negated empty subject", `-subject:""`, "non-empty subject"},
		{"negated empty label", "-label:", "non-empty label"},
		{"negated empty filename", "-filename:", "non-empty filename"},
		{"negated empty list", "-list:", "non-empty list"},
		{"negated empty message_type", "-message_type:", "non-empty message type"},
		{"negated bad date", "-before:2025-13-45", "before:"},
		{"negated bad size", "-larger:5X", "larger:"},
		{"negated bad has", "-has:banana", "has:"},
		{"negated bad conversation id", "-conversation_id:0", "conversation_id:"},
		{"negated sentinel conversation id", "-conversation_id:__none__", "conversation_id:"},
		{"negated bad account", "-account:not-an-email", "account:"},
		{"negated parenthesized list", "-list:(alerts)", "parenthesized"},
		{"empty negated branch in OR", `alpha | -""`, "every pipe"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			q := ParseOR(tc.query)
			require.Error(t, q.Err(), "ParseOR(%q).Err()", tc.query)
			assert.Contains(t, q.Err().Error(), tc.wantContain)
		})
	}
}

func TestParseNegationPredicatesAndOR(t *testing.T) {
	t.Run("negated-only text query", func(t *testing.T) {
		q := Parse("-sam")
		require.NoError(t, q.Err())
		assert.False(t, q.IsEmpty())
		assert.False(t, q.HasOperators())
		assert.False(t, q.HasTextTerms())
		assert.True(t, q.HasAnyTextTerms())
		assert.True(t, q.HasExclusions())
	})

	t.Run("negated-only operator query", func(t *testing.T) {
		q := Parse("-label:SPAM")
		require.NoError(t, q.Err())
		assert.False(t, q.IsEmpty())
		assert.True(t, q.HasOperators())
		assert.False(t, q.HasTextTerms())
		assert.False(t, q.HasAnyTextTerms())
		assert.True(t, q.HasExclusions())
	})

	t.Run("pipe OR with negation", func(t *testing.T) {
		q := ParseOR("report -label:SPAM | -from:bot@example.com -draft")
		require.NoError(t, q.Err())
		require.Len(t, q.Alternatives, 2)
		assert.False(t, q.IsEmpty())
		assert.True(t, q.HasExclusions())
		assert.True(t, q.HasTextTerms())
		assert.True(t, q.HasAnyTextTerms())
		assert.Equal(t, []string{"report"}, q.Alternatives[0].TextTerms)
		assert.Equal(t, []string{"SPAM"}, q.Alternatives[0].Exclude.Labels)
		assert.Equal(t, []string{"bot@example.com"}, q.Alternatives[1].Exclude.FromAddrs)
		assert.Equal(t, []string{"draft"}, q.Alternatives[1].Exclude.TextTerms)
	})
}

func TestParseNegationRepeatedBoundsOrderIndependent(t *testing.T) {
	t.Run("repeated -larger keeps smallest threshold", func(t *testing.T) {
		q1 := Parse("-larger:100 -larger:500")
		q2 := Parse("-larger:500 -larger:100")
		require.NoError(t, q1.Err())
		require.NoError(t, q2.Err())
		require.NotNil(t, q1.Exclude.LargerThan)
		require.NotNil(t, q2.Exclude.LargerThan)
		assert.Equal(t, int64(100), *q1.Exclude.LargerThan)
		assert.Equal(t, int64(100), *q2.Exclude.LargerThan)
	})

	t.Run("repeated -smaller keeps largest threshold", func(t *testing.T) {
		q1 := Parse("-smaller:100 -smaller:500")
		q2 := Parse("-smaller:500 -smaller:100")
		require.NoError(t, q1.Err())
		require.NoError(t, q2.Err())
		require.NotNil(t, q1.Exclude.SmallerThan)
		require.NotNil(t, q2.Exclude.SmallerThan)
		assert.Equal(t, int64(500), *q1.Exclude.SmallerThan)
		assert.Equal(t, int64(500), *q2.Exclude.SmallerThan)
	})

	t.Run("repeated -before keeps latest date", func(t *testing.T) {
		want := time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC)
		q1 := Parse("-before:2024-01-01 -before:2024-06-01")
		q2 := Parse("-before:2024-06-01 -before:2024-01-01")
		require.NoError(t, q1.Err())
		require.NoError(t, q2.Err())
		require.NotNil(t, q1.Exclude.BeforeDate)
		require.NotNil(t, q2.Exclude.BeforeDate)
		assert.Equal(t, want, *q1.Exclude.BeforeDate)
		assert.Equal(t, want, *q2.Exclude.BeforeDate)
	})

	t.Run("repeated -after keeps earliest date", func(t *testing.T) {
		want := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
		q1 := Parse("-after:2024-01-01 -after:2024-06-01")
		q2 := Parse("-after:2024-06-01 -after:2024-01-01")
		require.NoError(t, q1.Err())
		require.NoError(t, q2.Err())
		require.NotNil(t, q1.Exclude.AfterDate)
		require.NotNil(t, q2.Exclude.AfterDate)
		assert.Equal(t, want, *q1.Exclude.AfterDate)
		assert.Equal(t, want, *q2.Exclude.AfterDate)
	})
}

// TestParse_RelativeMonthsClampToMonthEnd covers kenn-io/msgvault#3014:
// subtracting months or years from a day the target month lacks must clamp
// to the end of that month instead of rolling forward into the next month or
// keeping now's clock, so a cutoff never moves backwards as now advances.
func TestParse_RelativeMonthsClampToMonthEnd(t *testing.T) {
	receipt := time.Date(2026, 2, 28, 12, 0, 0, 0, time.UTC)
	marchFirst := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	days := []struct {
		now        time.Time
		wantCutoff time.Time
	}{
		{time.Date(2026, 3, 28, 9, 30, 0, 0, time.UTC), time.Date(2026, 2, 28, 9, 30, 0, 0, time.UTC)},
		{time.Date(2026, 3, 28, 23, 59, 59, 0, time.UTC), time.Date(2026, 2, 28, 23, 59, 59, 0, time.UTC)},
		{time.Date(2026, 3, 30, 0, 0, 0, 0, time.UTC), marchFirst},
		{time.Date(2026, 3, 30, 18, 0, 0, 0, time.UTC), marchFirst},
		{time.Date(2026, 3, 30, 23, 0, 0, 0, time.UTC), marchFirst},
		{time.Date(2026, 3, 31, 0, 0, 0, 0, time.UTC), marchFirst},
		{time.Date(2026, 3, 31, 1, 0, 0, 0, time.UTC), marchFirst},
		{time.Date(2026, 3, 31, 9, 0, 0, 0, time.UTC), marchFirst},
		{time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC), marchFirst},
		{time.Date(2026, 4, 2, 0, 0, 0, 0, time.UTC), time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC)},
		{time.Date(2026, 4, 3, 0, 0, 0, 0, time.UTC), time.Date(2026, 3, 3, 0, 0, 0, 0, time.UTC)},
	}
	var hits []bool
	var prev time.Time
	for _, d := range days {
		p := &Parser{Now: func() time.Time { return d.now }}
		q := p.Parse("newer_than:1m")
		require.NoError(t, q.Err())
		require.NotNil(t, q.AfterDate)
		assert.Equal(t, d.wantCutoff, *q.AfterDate, "now=%s", d.now)
		assert.False(t, q.AfterDate.Before(prev), "cutoff moved backwards at now=%s", d.now)
		prev = *q.AfterDate
		hits = append(hits, !receipt.Before(*q.AfterDate))
	}
	assert.Equal(t, []bool{true, false, false, false, false, false, false, false, false, false, false}, hits)

	tests := []struct {
		name  string
		now   time.Time
		query string
		want  Query
	}{
		{
			name:  "31st into 30-day month",
			now:   time.Date(2025, 5, 31, 9, 30, 0, 0, time.UTC),
			query: "newer_than:1m",
			want:  Query{AfterDate: new(ptr.Date(2025, 5, 1))},
		},
		{
			name:  "leap day minus one year",
			now:   time.Date(2024, 2, 29, 0, 0, 0, 0, time.UTC),
			query: "older_than:1y",
			want:  Query{BeforeDate: new(ptr.Date(2023, 3, 1))},
		},
		{
			name:  "months crossing a year into leap February",
			now:   time.Date(2024, 12, 31, 0, 0, 0, 0, time.UTC),
			query: "older_than:10m",
			want:  Query{BeforeDate: new(ptr.Date(2024, 3, 1))},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &Parser{Now: func() time.Time { return tt.now }}
			got := p.Parse(tt.query)
			assertQueryEqual(t, *got, tt.want)
		})
	}
}

func TestParseUnsupportedOperators(t *testing.T) {
	for _, tc := range []struct{ input, hint string }{
		{"is:unread", ", see label:"},
		{"in:inbox party", ", see label:"},
		{"-in:spam", ", see label:"},
		{"category:updates", ", see label:"},
		{"older:2020", ", see before:/older_than:"},
		{"newer:2020", ", see after:/newer_than:"},
		{"size:10", ", see larger:"},
		{"deliveredto:alice", ", see received:"},
		{"rfc822msgid:abc", ""},
		{"header:x", ""},
		{"IS:unread", ", see label:"},
	} {
		t.Run(tc.input, func(t *testing.T) {
			q := Parse(tc.input)
			input, negated := strings.CutPrefix(tc.input, "-")
			op, _, _ := splitOperatorToken(input)
			require.Error(t, q.Err())
			assert.True(t, strings.HasSuffix(q.Err().Error(), "; "+op+": not supported"+tc.hint), q.Err())
			if negated {
				assert.Equal(t, strings.Fields(input), q.Exclude.TextTerms)
			} else {
				assert.Equal(t, strings.Fields(input), q.TextTerms)
			}
		})
	}
	require.ErrorContains(t, Parse("rfc822msgid:abc").Err(), `quote "rfc822msgid:abc" (in a shell, escape it, quotes included)`)
	require.ErrorContains(t, Parse("-in:spam").Err(), `quote -"in:spam" (in a shell, escape it, quotes included)`)
	assert.ErrorContains(t, ParseOR("party | is:unread").Err(), "see label:")
}

func TestTypographicQuotes(t *testing.T) {
	for _, phrase := range []string{"‘annual | plan’", "“annual | plan”", "”annual | plan”", "„annual | plan“", "„annual | plan”", "«annual | plan»", "»annual | plan«"} {
		assert.Equal(t, []string{"annual | plan"}, ParseOR(phrase).TextTerms, phrase)
		assert.Equal(t, []string{"annual | plan"}, ParseOR("from:"+phrase).FromAddrs, phrase)
		assert.Equal(t, []string{"annual | plan"}, ParseOR("-"+phrase).Exclude.TextTerms, phrase)
	}
}

func TestRepeatedPositiveBoundsKeepTighterCutoff(t *testing.T) {
	t.Run("before", func(t *testing.T) {
		q1 := Parse("before:2026-02-01 before:2026-04-01")
		q2 := Parse("before:2026-04-01 before:2026-02-01")
		require.NoError(t, q1.Err())
		require.NoError(t, q2.Err())
		want := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
		require.NotNil(t, q1.BeforeDate)
		require.NotNil(t, q2.BeforeDate)
		assert.Equal(t, want, *q1.BeforeDate)
		assert.Equal(t, want, *q2.BeforeDate)
	})

	t.Run("after", func(t *testing.T) {
		q1 := Parse("after:2026-02-01 after:2026-04-01")
		q2 := Parse("after:2026-04-01 after:2026-02-01")
		require.NoError(t, q1.Err())
		require.NoError(t, q2.Err())
		want := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
		require.NotNil(t, q1.AfterDate)
		require.NotNil(t, q2.AfterDate)
		assert.Equal(t, want, *q1.AfterDate)
		assert.Equal(t, want, *q2.AfterDate)
	})

	t.Run("relative dates", func(t *testing.T) {
		fixedNow := time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC)
		p := &Parser{Now: func() time.Time { return fixedNow }, Location: time.UTC}
		q1 := p.Parse("older_than:30d older_than:7d")
		q2 := p.Parse("older_than:7d older_than:30d")
		wantBefore := fixedNow.AddDate(0, 0, -30)
		require.NotNil(t, q1.BeforeDate)
		require.NotNil(t, q2.BeforeDate)
		assert.Equal(t, wantBefore, *q1.BeforeDate)
		assert.Equal(t, wantBefore, *q2.BeforeDate)

		q3 := p.Parse("newer_than:30d newer_than:7d")
		q4 := p.Parse("newer_than:7d newer_than:30d")
		wantAfter := fixedNow.AddDate(0, 0, -7)
		require.NotNil(t, q3.AfterDate)
		require.NotNil(t, q4.AfterDate)
		assert.Equal(t, wantAfter, *q3.AfterDate)
		assert.Equal(t, wantAfter, *q4.AfterDate)
	})

	t.Run("sizes", func(t *testing.T) {
		q1 := Parse("larger:1M larger:5M smaller:10M smaller:2M")
		q2 := Parse("larger:5M larger:1M smaller:2M smaller:10M")
		require.NoError(t, q1.Err())
		require.NoError(t, q2.Err())
		require.NotNil(t, q1.LargerThan)
		require.NotNil(t, q2.LargerThan)
		require.NotNil(t, q1.SmallerThan)
		require.NotNil(t, q2.SmallerThan)
		assert.Equal(t, int64(5*1024*1024), *q1.LargerThan)
		assert.Equal(t, int64(5*1024*1024), *q2.LargerThan)
		assert.Equal(t, int64(2*1024*1024), *q1.SmallerThan)
		assert.Equal(t, int64(2*1024*1024), *q2.SmallerThan)
	})
}

func TestParseInLocationUsesConfiguredZoneForPlainDates(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)

	q := ParseInLocation("after:2026-06-03 before:2026-06-04", ny)
	require.NoError(t, q.Err())
	require.NotNil(t, q.AfterDate)
	require.NotNil(t, q.BeforeDate)
	assert.True(t, time.Date(2026, 6, 3, 0, 0, 0, 0, ny).Equal(*q.AfterDate))
	assert.True(t, time.Date(2026, 6, 4, 0, 0, 0, 0, ny).Equal(*q.BeforeDate))

	// Explicit RFC3339 offsets override the configured location.
	explicit := ParseInLocation("after:2026-06-03T00:00:00Z before:2026-06-04T00:00:00+09:00", ny)
	require.NoError(t, explicit.Err())
	require.NotNil(t, explicit.AfterDate)
	require.NotNil(t, explicit.BeforeDate)
	assert.True(t, time.Date(2026, 6, 3, 0, 0, 0, 0, time.UTC).Equal(*explicit.AfterDate))
	assert.True(t, time.Date(2026, 6, 3, 15, 0, 0, 0, time.UTC).Equal(*explicit.BeforeDate))
}

func TestSingleQuoteBoundaries(t *testing.T) {
	assert.Equal(t, []string{"class of '26 | reunion"}, ParseOR("subject:'class of '26 | reunion'").SubjectTerms)
	assert.Equal(t, []string{"2026 | budget"}, ParseOR("'26 subject:'2026 | budget'").SubjectTerms)
	q := ParseOR("subject:'2026 | budget'")
	assert.Empty(t, q.Alternatives)
	assert.Equal(t, []string{"2026 | budget"}, q.SubjectTerms)
	assert.Equal(t, []string{"annual plan"}, Parse("'26 subject:'annual plan'").SubjectTerms)
	assert.Equal(t, []string{"the", "26 plan for the boys", "trip"}, Parse("the '26 plan for the boys' trip").TextTerms)
	assert.Equal(t, []string{"o’neil smith"}, Parse("-from:‘O’Neil Smith’").Exclude.FromAddrs)
	assert.Equal(t, []string{"the", "'26", "plan"}, Parse("the '26 plan").TextTerms)
	assert.Equal(t, []string{"rock", "n", "roll"}, Parse("rock 'n' roll").TextTerms)
	assert.Equal(t, []string{"o'neil smith"}, Parse("-from:'O'Neil Smith'").Exclude.FromAddrs)

	q = Parse("‘26 -from:‘Alice Smith’")
	assert.Equal(t, []string{"alice smith"}, q.Exclude.FromAddrs)
	assert.Equal(t, []string{"‘26"}, q.TextTerms)
}

func TestPastedAddresses(t *testing.T) {
	q := Parse(`from:"alice@example.com <alice@example.com>"`)
	require.NoError(t, q.Err())
	assert.Equal(t, []string{"alice@example.com"}, q.FromAddrs)
	q = Parse(`from:"alice@example.com, bob@example.com"`)
	require.NoError(t, q.Err())
	assert.Equal(t, []string{"alice@example.com, bob@example.com"}, q.FromAddrs)
	q = Parse(`from:"Example, Alice <Alice@example.com>", to:<alice@example.com> cc:alice@example.com, -bcc:"alice@example.com";`)
	assert.Empty(t, q.TextTerms)
	for _, a := range [][]string{q.FromAddrs, q.ToAddrs, q.CcAddrs, q.Exclude.BccAddrs} {
		assert.Equal(t, []string{"alice@example.com"}, a)
	}
	require.Error(t, Parse("-to:;").Err())
}
