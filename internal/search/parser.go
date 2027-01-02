// Package search provides Gmail-like search query parsing.
package search

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Query represents a parsed search query with all supported filters.
type Query struct {
	IncludeCold bool // explicit lexical access to retained cold conversations

	// Match any value within each group and require every group.
	ParticipantGroups [][]int64
	DomainGroups      [][]string
	// AccountScopes carries picker and API account selections into the
	// engines. Only MergeFilterIntoQuery and engine code set it; the query
	// syntax never parses or formats it, so a client must send scopes in
	// its filter rather than in the query text.
	AccountScopes     []AccountScope
	ConversationScope ConversationScope

	TextTerms       []string   // Full-text search terms
	FromAddrs       []string   // from: filters
	ToAddrs         []string   // to: filters
	CcAddrs         []string   // cc: filters
	BccAddrs        []string   // bcc: filters
	SubjectTerms    []string   // subject: filters
	Labels          []string   // label: filters
	Filenames       []string   // filename: literal attachment-name filters
	ListIDs         []string   // list: or list-id: filters
	AccountAddrs    []string   // account: exact attributed account address
	ReceivedAddrs   []string   // received: exact address that received the message
	HasAttachment   *bool      // has:attachment
	BeforeDate      *time.Time // before: filter
	AfterDate       *time.Time // after: filter
	LargerThan      *int64     // larger: filter (bytes)
	SmallerThan     *int64     // smaller: filter (bytes)
	AccountIDs      []int64    // in: account filter (one or more source IDs)
	ConversationIDs []int64    // conversation_id: local conversation filter
	MessageTypes    []string   // message_type filter (e.g. sms, mms, whatsapp, teams)
	HideDeleted     bool       // exclude messages where deleted_from_source_at IS NOT NULL

	// Exclude holds negated criteria from leading '-' tokens (e.g. -label:SPAM,
	// -from:alice@example.com, -word, -"exact phrase"). Every entry is an
	// independent NOT predicate ANDed with the rest of the query.
	Exclude Exclusions

	// Alternatives holds parsed terms; parent criteria apply to every alternative.
	Alternatives []*Query `json:",omitempty"`

	// When set, these bounds replace the corresponding date bounds for
	// everything except all-day calendar events.
	TimedAfterDate  *time.Time `json:",omitempty"`
	TimedBeforeDate *time.Time `json:",omitempty"`

	// ListIDExactGroups carries structured exact List-Id filters. Values in
	// each group are OR'd; groups are AND'd. The parser never populates it.
	ListIDExactGroups [][]string

	// ExactLabels carries structured label selections that each require a
	// case-insensitive exact label name. Only MergeFilterIntoQuery sets it;
	// the parser never populates it and typed label: operators stay
	// substring filters in Labels.
	ExactLabels []string

	// DeletionScope selects which messages the Store and query-engine
	// lexical search paths cover relative to source deletion
	// (messages.deleted_from_source_at). It is caller-set context — the
	// parser never populates it — and an explicit scope wins over
	// HideDeleted. The zero value keeps each path's historical behavior
	// (active-only on the Store path, HideDeleted-driven on the engine
	// Search path), so callers that never set it are unaffected.
	// SearchFast is an analytical path and keeps honoring its separate
	// MessageFilter deletion context.
	DeletionScope DeletionScope

	// SortRelevance requests ranked keyword results when a text index is available.
	SortRelevance bool `json:",omitempty"`

	// UnsupportedOperators identifies Gmail filters rejected by Err.
	// Their tokens remain text terms for callers that skip validation.
	UnsupportedOperators []UnsupportedOperator

	// parseErrs accumulates validation errors for known operators that
	// were given unparseable values (e.g. before:2025-13-45, larger:5X).
	// Err combines these with unsupported operators and branch errors.
	parseErrs []error
}

// Exclusions holds negated search criteria from leading '-' tokens.
// Each populated entry is an independent NOT predicate ANDed with the query.
type Exclusions struct {
	TextTerms       []string   // -word / -"phrase" full-text exclusions
	FromAddrs       []string   // -from: exclusions
	ToAddrs         []string   // -to: exclusions
	CcAddrs         []string   // -cc: exclusions
	BccAddrs        []string   // -bcc: exclusions
	SubjectTerms    []string   // -subject: exclusions
	Labels          []string   // -label: / -l: exclusions
	Filenames       []string   // -filename: exclusions
	ListIDs         []string   // -list: / -list-id: exclusions
	AccountAddrs    []string   // -account: exclusions
	ReceivedAddrs   []string   // -received: exclusions
	HasAttachment   *bool      // -has:attachment
	BeforeDate      *time.Time // -before: / -older_than: exclusions
	AfterDate       *time.Time // -after: / -newer_than: exclusions
	LargerThan      *int64     // -larger: exclusions (bytes)
	SmallerThan     *int64     // -smaller: exclusions (bytes)
	ConversationIDs []int64    // -conversation_id: exclusions
	MessageTypes    []string   // -message_type: exclusions
}

// IsEmpty reports whether no exclusions are set.
func (e Exclusions) IsEmpty() bool {
	return len(e.TextTerms) == 0 && !e.HasOperators()
}

// HasOperators reports whether any structured exclusion operator is set.
func (e Exclusions) HasOperators() bool {
	return len(e.FromAddrs) > 0 ||
		len(e.ToAddrs) > 0 ||
		len(e.CcAddrs) > 0 ||
		len(e.BccAddrs) > 0 ||
		len(e.SubjectTerms) > 0 ||
		len(e.Labels) > 0 ||
		len(e.Filenames) > 0 ||
		len(e.ListIDs) > 0 ||
		len(e.AccountAddrs) > 0 ||
		len(e.ReceivedAddrs) > 0 ||
		e.HasAttachment != nil ||
		e.BeforeDate != nil ||
		e.AfterDate != nil ||
		e.LargerThan != nil ||
		e.SmallerThan != nil ||
		len(e.ConversationIDs) > 0 ||
		len(e.MessageTypes) > 0
}

// Clone returns a deep copy of e so callers can mutate slices safely.
func (e Exclusions) Clone() Exclusions {
	out := Exclusions{
		TextTerms:       slices.Clone(e.TextTerms),
		FromAddrs:       slices.Clone(e.FromAddrs),
		ToAddrs:         slices.Clone(e.ToAddrs),
		CcAddrs:         slices.Clone(e.CcAddrs),
		BccAddrs:        slices.Clone(e.BccAddrs),
		SubjectTerms:    slices.Clone(e.SubjectTerms),
		Labels:          slices.Clone(e.Labels),
		Filenames:       slices.Clone(e.Filenames),
		ListIDs:         slices.Clone(e.ListIDs),
		AccountAddrs:    slices.Clone(e.AccountAddrs),
		ReceivedAddrs:   slices.Clone(e.ReceivedAddrs),
		ConversationIDs: slices.Clone(e.ConversationIDs),
		MessageTypes:    slices.Clone(e.MessageTypes),
	}
	if e.HasAttachment != nil {
		out.HasAttachment = new(*e.HasAttachment)
	}
	if e.BeforeDate != nil {
		out.BeforeDate = new(*e.BeforeDate)
	}
	if e.AfterDate != nil {
		out.AfterDate = new(*e.AfterDate)
	}
	if e.LargerThan != nil {
		out.LargerThan = new(*e.LargerThan)
	}
	if e.SmallerThan != nil {
		out.SmallerThan = new(*e.SmallerThan)
	}
	return out
}

// DeletionScope selects which messages a search covers relative to
// upstream deletion (messages.deleted_from_source_at). Dedup-hidden rows
// (deleted_at IS NOT NULL) are always excluded regardless of scope.
type DeletionScope string

const (
	// DeletionScopeActive matches live messages only. It is distinct from
	// the zero value so search paths can tell an explicit active request
	// apart from a caller that never chose a scope.
	DeletionScopeActive DeletionScope = "active"
	// DeletionScopeDeleted matches archived messages that were deleted
	// from their source account.
	DeletionScopeDeleted DeletionScope = "deleted"
	// DeletionScopeAny matches both live and source-deleted messages.
	DeletionScopeAny DeletionScope = "any"
)

// ParseDeletionScope converts the public active|deleted|any spelling into
// the internal scope. Empty input is the active-only default.
func ParseDeletionScope(value string) (DeletionScope, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "active":
		return DeletionScopeActive, nil
	case "deleted":
		return DeletionScopeDeleted, nil
	case "any":
		return DeletionScopeAny, nil
	default:
		return DeletionScopeActive, fmt.Errorf("invalid deletion scope %q (want active, deleted, or any)", value)
	}
}

// Err reports invalid operators and alternatives.
func (q *Query) Err() error {
	if q == nil {
		return nil
	}
	errs := append([]error(nil), q.parseErrs...)
	for _, op := range q.UnsupportedOperators {
		errs = append(errs, op.validationError())
	}
	for _, branch := range q.Alternatives {
		errs = append(errs, branch.Err())
	}
	return errors.Join(errs...)
}

// operatorValueError builds the uniform message used when a known operator
// receives a value it cannot parse.
func operatorValueError(op, value, expected string) error {
	return fmt.Errorf("invalid value %q for %s: — %s", value, op, expected)
}

// UnsupportedOperator describes a parsed operator that is known to be Gmail
// syntax but is not supported by msgvault's local search engine.
type UnsupportedOperator struct {
	Name  string
	Token string
}

var unsupportedHints = map[string]string{
	"is":          ", see label:",
	"in":          ", see label:",
	"category":    ", see label:",
	"older":       ", see before:/older_than:",
	"newer":       ", see after:/newer_than:",
	"size":        ", see larger:",
	"deliveredto": ", see received:",
	"rfc822msgid": "",
	"header":      "",
}

func (q *Query) recordUnsupported(op, value, token string) {
	if _, ok := unsupportedHints[op]; ok && strings.TrimSpace(value) != "" {
		q.UnsupportedOperators = append(q.UnsupportedOperators, UnsupportedOperator{Name: op, Token: token})
	}
}

func (op UnsupportedOperator) validationError() error {
	token, negated := strings.CutPrefix(op.Token, "-")
	literal := formatSearchValue(token, true)
	if negated {
		literal = "-" + literal
	}
	return fmt.Errorf("to search for that text, quote %s (in a shell, escape it, quotes included); %s: not supported%s", literal, op.Name, unsupportedHints[op.Name])
}

// IsEmpty returns true if the query has no search criteria.
func (q *Query) IsEmpty() bool {
	if q == nil {
		return true
	}
	if len(q.Alternatives) > 0 {
		for _, branch := range q.Alternatives {
			if !branch.IsEmpty() {
				return false
			}
		}
	}
	return len(q.ConversationScope) == 0 && len(q.ParticipantGroups) == 0 && len(q.DomainGroups) == 0 && len(q.AccountScopes) == 0 && len(q.TextTerms) == 0 &&
		len(q.FromAddrs) == 0 &&
		len(q.ToAddrs) == 0 &&
		len(q.CcAddrs) == 0 &&
		len(q.BccAddrs) == 0 &&
		len(q.SubjectTerms) == 0 &&
		len(q.Labels) == 0 &&
		len(q.Filenames) == 0 &&
		len(q.ListIDs) == 0 &&
		len(q.AccountAddrs) == 0 &&
		len(q.ReceivedAddrs) == 0 &&
		len(q.ListIDExactGroups) == 0 &&
		len(q.ExactLabels) == 0 &&
		q.HasAttachment == nil &&
		q.BeforeDate == nil &&
		q.AfterDate == nil &&
		q.LargerThan == nil &&
		q.SmallerThan == nil &&
		len(q.AccountIDs) == 0 &&
		q.ConversationIDs == nil &&
		len(q.MessageTypes) == 0 &&
		q.Exclude.IsEmpty()
}

// HasOR reports whether the query contains multiple complete alternatives.
func (q *Query) HasOR() bool {
	return q != nil && len(q.Alternatives) > 0
}

// HasExclusions reports whether the query or an alternative contains any '-' exclusions.
func (q *Query) HasExclusions() bool {
	if q == nil {
		return false
	}
	if !q.Exclude.IsEmpty() {
		return true
	}
	for _, alternative := range q.Alternatives {
		if alternative.HasExclusions() {
			return true
		}
	}
	return false
}

// HasTextTerms reports whether the query or an alternative contains positive free text.
func (q *Query) HasTextTerms() bool {
	if q == nil {
		return false
	}
	if len(q.TextTerms) > 0 {
		return true
	}
	for _, alternative := range q.Alternatives {
		if alternative.HasTextTerms() {
			return true
		}
	}
	return false
}

// HasAnyTextTerms reports whether the query or an alternative contains positive
// or excluded free text.
func (q *Query) HasAnyTextTerms() bool {
	if q == nil {
		return false
	}
	if len(q.TextTerms) > 0 || len(q.Exclude.TextTerms) > 0 {
		return true
	}
	for _, alternative := range q.Alternatives {
		if alternative.HasAnyTextTerms() {
			return true
		}
	}
	return false
}

// TestsContent reports whether the query or an alternative matches or excludes
// messages by their text, subject, or attachment names.
func (q *Query) TestsContent() bool {
	if q == nil {
		return false
	}
	if q.HasAnyTextTerms() || len(q.SubjectTerms) > 0 || len(q.Exclude.SubjectTerms) > 0 ||
		len(q.Filenames) > 0 || len(q.Exclude.Filenames) > 0 {
		return true
	}
	return slices.ContainsFunc(q.Alternatives, (*Query).TestsContent)
}

// operatorFn handles a parsed operator:value pair by applying it to the query.
// It returns a non-nil error when the value is invalid for a known operator
// (e.g. an unparseable date or size); Parse records the error on the Query.
type operatorFn func(q *Query, value string, now time.Time, loc *time.Location) error

const conversationIDMatchNone = "__none__"

func cleanAddress(op, value string) (string, error) {
	value = strings.TrimSpace(strings.TrimRight(strings.TrimSpace(value), ",;"))
	if value == "" {
		return "", operatorValueError(op, value, "expected a non-empty address filter")
	}
	name, mailbox, bracketed := strings.Cut(value, "<")
	if bracketed && strings.HasSuffix(mailbox, ">") && !strings.Contains(mailbox, "<") {
		// A display name can itself be an address or a handle.
		if sep := strings.LastIndexAny(name, ",;"); sep < 0 || !strings.Contains(name[:sep], "@") {
			if address, err := ParseAccountAddress(strings.TrimSuffix(mailbox, ">")); err == nil {
				return address, nil
			}
		}
	}
	return value, nil
}

func normalizeAddr(v string) string { return strings.ToLower(v) }

// looksLikeDomain returns true if v appears to be a bare domain name
// rather than a dotted local part. The value is treated as a domain
// only when its suffix (after the last dot) is a recognized TLD.
func looksLikeDomain(v string) bool {
	dot := strings.LastIndex(v, ".")
	if dot == -1 || dot == 0 || dot == len(v)-1 {
		return false
	}
	return isKnownTLD(v[dot+1:])
}

// knownGTLDs contains common generic top-level domains (3+ chars).
// Two-letter ccTLDs are handled separately by length check.
// For unlisted TLDs, use the explicit @ prefix (e.g. from:@brand.pizza).
var knownGTLDs = map[string]bool{
	// Original gTLDs
	"com": true, "org": true, "net": true,
	"edu": true, "gov": true, "mil": true, "int": true,
	// Early generic
	"info": true, "biz": true, "name": true, "mobi": true,
	// Popular new gTLDs (by registration volume)
	"top": true, "xyz": true, "app": true, "dev": true,
	"shop": true, "online": true, "site": true, "store": true,
	"tech": true, "cloud": true, "blog": true, "space": true,
	"click": true, "vip": true, "cfd": true,
	// Business / professional
	"agency": true, "business": true, "center": true,
	"company": true, "digital": true, "email": true,
	"media": true, "network": true, "services": true,
	"solutions": true, "studio": true, "team": true,
	"work": true, "world": true, "zone": true,
	// Industry
	"design": true, "events": true, "expert": true,
	"finance": true, "health": true, "host": true,
	"legal": true, "live": true, "marketing": true,
	"news": true, "support": true, "trade": true, "web": true,
	// Regional
	"asia": true,
}

// isKnownTLD returns true if s matches a recognized top-level domain.
// All 2-letter alphabetic strings are accepted as ccTLDs; longer
// strings are checked against knownGTLDs.
func isKnownTLD(s string) bool {
	if len(s) == 2 {
		return s[0] >= 'a' && s[0] <= 'z' &&
			s[1] >= 'a' && s[1] <= 'z'
	}
	return knownGTLDs[s]
}

// operators maps operator names to their handler functions.
// dateFormatHint and friends describe the accepted value syntax in the
// uniform "invalid value ..." error emitted for a bad operator value.
const (
	dateFormatHint           = "expected a date like YYYY-MM-DD"
	ageFormatHint            = "expected a relative age like 7d, 2w, 1m, or 1y"
	sizeFormatHint           = "expected a size like 5M, 100K, or 1G"
	hasFormatHint            = "expected attachment"
	conversationIDFormatHint = "expected a positive integer"
)

var operators = map[string]operatorFn{
	"include": func(q *Query, v string, _ time.Time, _ *time.Location) error {
		if strings.ToLower(v) != "cold" {
			return operatorValueError("include", v, "want cold")
		}
		q.IncludeCold = true
		return nil
	},
	"from": func(q *Query, v string, _ time.Time, _ *time.Location) error {
		q.FromAddrs = append(q.FromAddrs, normalizeAddr(v))
		return nil
	},
	"to": func(q *Query, v string, _ time.Time, _ *time.Location) error {
		q.ToAddrs = append(q.ToAddrs, normalizeAddr(v))
		return nil
	},
	"cc": func(q *Query, v string, _ time.Time, _ *time.Location) error {
		q.CcAddrs = append(q.CcAddrs, normalizeAddr(v))
		return nil
	},
	"bcc": func(q *Query, v string, _ time.Time, _ *time.Location) error {
		q.BccAddrs = append(q.BccAddrs, normalizeAddr(v))
		return nil
	},
	"subject": func(q *Query, v string, _ time.Time, _ *time.Location) error {
		v = strings.TrimSpace(v)
		if v == "" {
			return operatorValueError("subject", v, "expected a non-empty subject filter")
		}
		q.SubjectTerms = append(q.SubjectTerms, v)
		return nil
	},
	"filename": func(q *Query, v string, _ time.Time, _ *time.Location) error {
		v = strings.TrimSpace(v)
		if v == "" {
			return operatorValueError("filename", v, "expected a non-empty filename filter")
		}
		q.Filenames = append(q.Filenames, v)
		return nil
	},
	"label": func(q *Query, v string, _ time.Time, _ *time.Location) error {
		v = strings.TrimSpace(v)
		if v == "" {
			return operatorValueError("label", v, "expected a non-empty label filter")
		}
		q.Labels = append(q.Labels, v)
		return nil
	},
	"l": func(q *Query, v string, _ time.Time, _ *time.Location) error {
		v = strings.TrimSpace(v)
		if v == "" {
			return operatorValueError("l", v, "expected a non-empty label filter")
		}
		q.Labels = append(q.Labels, v)
		return nil
	},
	"list":     listIDOperator("list"),
	"list-id":  listIDOperator("list-id"),
	"account":  accountAddressOperator("account", func(q *Query) *[]string { return &q.AccountAddrs }),
	"received": accountAddressOperator("received", func(q *Query) *[]string { return &q.ReceivedAddrs }),
	"has": func(q *Query, v string, _ time.Time, _ *time.Location) error {
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "attachment", "attachments":
			b := true
			q.HasAttachment = &b
			return nil
		default:
			return operatorValueError("has", v, hasFormatHint)
		}
	},
	"before": func(q *Query, v string, _ time.Time, loc *time.Location) error {
		t := parseDate(v, loc)
		if t == nil {
			return operatorValueError("before", v, dateFormatHint)
		}
		if q.BeforeDate == nil || t.Before(*q.BeforeDate) {
			q.BeforeDate = t
		}
		return nil
	},
	"after": func(q *Query, v string, _ time.Time, loc *time.Location) error {
		t := parseDate(v, loc)
		if t == nil {
			return operatorValueError("after", v, dateFormatHint)
		}
		if q.AfterDate == nil || t.After(*q.AfterDate) {
			q.AfterDate = t
		}
		return nil
	},
	"older_than": func(q *Query, v string, now time.Time, _ *time.Location) error {
		t := parseRelativeDate(v, now)
		if t == nil {
			return operatorValueError("older_than", v, ageFormatHint)
		}
		if q.BeforeDate == nil || t.Before(*q.BeforeDate) {
			q.BeforeDate = t
		}
		return nil
	},
	"newer_than": func(q *Query, v string, now time.Time, _ *time.Location) error {
		t := parseRelativeDate(v, now)
		if t == nil {
			return operatorValueError("newer_than", v, ageFormatHint)
		}
		if q.AfterDate == nil || t.After(*q.AfterDate) {
			q.AfterDate = t
		}
		return nil
	},
	"larger": func(q *Query, v string, _ time.Time, _ *time.Location) error {
		size := parseSize(v)
		if size == nil {
			return operatorValueError("larger", v, sizeFormatHint)
		}
		if q.LargerThan == nil || *size > *q.LargerThan {
			q.LargerThan = size
		}
		return nil
	},
	"smaller": func(q *Query, v string, _ time.Time, _ *time.Location) error {
		size := parseSize(v)
		if size == nil {
			return operatorValueError("smaller", v, sizeFormatHint)
		}
		if q.SmallerThan == nil || *size < *q.SmallerThan {
			q.SmallerThan = size
		}
		return nil
	},
	"message_type": func(q *Query, v string, _ time.Time, _ *time.Location) error {
		v = strings.TrimSpace(strings.ToLower(v))
		if v == "" {
			return operatorValueError("message_type", v, "expected a non-empty message type")
		}
		q.MessageTypes = append(q.MessageTypes, v)
		return nil
	},
	"conversation_id": func(q *Query, v string, _ time.Time, _ *time.Location) error {
		value := strings.TrimSpace(v)
		if value == conversationIDMatchNone {
			if q.ConversationIDs == nil {
				q.ConversationIDs = []int64{}
			}
			return nil
		}
		id, err := strconv.ParseInt(value, 10, 64)
		if err != nil || id <= 0 {
			return operatorValueError("conversation_id", v, conversationIDFormatHint)
		}
		q.ConversationIDs = append(q.ConversationIDs, id)
		return nil
	},
}

func listIDOperator(name string) operatorFn {
	return func(q *Query, value string, _ time.Time, _ *time.Location) error {
		value = strings.TrimSpace(value)
		if value == "" {
			return operatorValueError(name, value, "expected a non-empty list filter")
		}
		if strings.HasPrefix(value, "(") || strings.HasSuffix(value, ")") {
			return operatorValueError(name, value,
				"parenthesized values are not supported; repeat the operator for multiple values")
		}
		q.ListIDs = append(q.ListIDs, value)
		return nil
	}
}

// accountAddressOperator accepts one exact email address, lowercased.
func accountAddressOperator(name string, field func(*Query) *[]string) operatorFn {
	return func(q *Query, value string, _ time.Time, _ *time.Location) error {
		address, err := ParseAccountAddress(value)
		if err != nil {
			return operatorValueError(name, strings.ToLower(strings.TrimSpace(value)), err.Error())
		}
		*field(q) = append(*field(q), address)
		return nil
	}
}

// Parser holds configuration for query parsing.
type Parser struct {
	Now      func() time.Time // Time source (mockable for testing)
	Location *time.Location   // Zone for date-only before:/after: bounds (nil defaults to UTC)
}

// MaxORBranches limits the number of alternatives in a message search.
const MaxORBranches = 8

// NewParser creates a Parser with default settings.
func NewParser() *Parser {
	return NewParserInLocation(time.UTC)
}

// NewParserInLocation creates a Parser whose date-only bounds use loc (nil defaults to UTC).
func NewParserInLocation(loc *time.Location) *Parser {
	if loc == nil {
		loc = time.UTC
	}
	return &Parser{
		Now:      func() time.Time { return time.Now().In(loc) },
		Location: loc,
	}
}

// Parse parses a Gmail-like search query string into a Query object.
//
// Supported operators:
//   - from:, to:, cc:, bcc: - address filters
//   - subject: - subject text search
//   - label: or l: - label filter
//   - list: or list-id: - mailing list identifier filter
//   - account: - exact address of the account a message belongs to
//   - received: - exact address of the account that received a message
//   - has:attachment - attachment filter
//   - before:, after: - date filters (YYYY-MM-DD)
//   - older_than:, newer_than: - relative date filters (e.g., 7d, 2w, 1m, 1y)
//   - larger:, smaller: - size filters (e.g., 5M, 100K)
//   - message_type: or message_type= - message type filter (e.g., sms)
//   - Bare words and "quoted phrases" - full-text search
func (p *Parser) Parse(queryStr string) *Query {
	return p.parse(queryStr, false)
}

// ParseOR parses pipe alternatives for message search.
func (p *Parser) ParseOR(queryStr string) *Query {
	return p.parse(queryStr, true)
}

func (p *Parser) parse(queryStr string, pipeOR bool) *Query {
	loc := p.Location
	if loc == nil {
		loc = time.UTC
	}
	now := time.Now().In(loc)
	if p.Now != nil {
		now = p.Now()
	}
	tokens, pipes, _ := tokenize(queryStr, pipeOR)
	if !pipeOR {
		return parseConjunction(tokens, now, loc)
	}
	var groups [][]string
	start := 0
	for _, i := range pipes {
		groups = append(groups, tokens[start:i])
		start = i + 1
	}
	if len(groups) == 0 {
		return parseConjunction(tokens, now, loc)
	}
	groups = append(groups, tokens[start:])
	q := &Query{}
	if len(groups) > MaxORBranches {
		q.parseErrs = append(q.parseErrs, fmt.Errorf("invalid OR query: at most %d alternatives are allowed", MaxORBranches))
	}
	for _, tokens := range groups {
		branch := parseConjunction(tokens, now, loc)
		if branch.IsEmpty() && branch.Err() == nil {
			branch.parseErrs = append(branch.parseErrs, errors.New("invalid OR query: every pipe must separate two non-empty searches"))
		}
		q.IncludeCold = q.IncludeCold || branch.IncludeCold
		branch.IncludeCold = false
		q.Alternatives = append(q.Alternatives, branch)
	}
	return q
}

func parseConjunction(tokens []string, now time.Time, loc *time.Location) *Query {
	q := &Query{}
	for _, token := range tokens {
		if isQuotedPhrase(token) {
			q.TextTerms = append(q.TextTerms, unquote(token))
			continue
		}

		// Leading single '-' negates the following operator or text term.
		// Bare "-", "--", and "--flag" stay literal text terms.
		if len(token) > 1 && token[0] == '-' && token[1] != '-' {
			parseNegatedToken(q, token[1:], now, loc)
			continue
		}

		if op, value, ok := splitOperatorToken(token); ok {
			value = unquote(value)

			// Empty address filters would become LIKE '%%' in store searches.
			// Reject the query instead of silently widening its match set.
			switch op {
			case "from", "to", "cc", "bcc":
				var err error
				value, err = cleanAddress(op, value)
				if err != nil {
					q.parseErrs = append(q.parseErrs, err)
					continue
				}
			}
			if handler, ok := operators[op]; ok {
				if err := handler(q, value, now, loc); err != nil {
					q.parseErrs = append(q.parseErrs, err)
				}
			} else {
				q.recordUnsupported(op, value, token)
				q.TextTerms = append(q.TextTerms, token)
			}
			continue
		}

		q.TextTerms = append(q.TextTerms, token)
	}

	return q
}

func parseNegatedToken(q *Query, body string, now time.Time, loc *time.Location) {
	if isQuotedPhrase(body) {
		q.Exclude.TextTerms = append(q.Exclude.TextTerms, unquote(body))
		return
	}

	if op, value, ok := splitOperatorToken(body); ok {
		value = unquote(value)
		if op == "include" {
			q.parseErrs = append(q.parseErrs, errors.New("include:cold cannot be negated"))
			return
		}
		switch op {
		case "from", "to", "cc", "bcc":
			var err error
			value, err = cleanAddress("-"+op, value)
			if err != nil {
				q.parseErrs = append(q.parseErrs, err)
				return
			}
		case "conversation_id":
			if strings.TrimSpace(value) == conversationIDMatchNone {
				q.parseErrs = append(q.parseErrs, operatorValueError(op, value, conversationIDFormatHint))
				return
			}
		}
		if handler, ok := operators[op]; ok {
			var scratch Query
			if err := handler(&scratch, value, now, loc); err != nil {
				q.parseErrs = append(q.parseErrs, err)
				return
			}
			mergeIntoExclusions(&q.Exclude, &scratch)
			return
		}
		q.recordUnsupported(op, value, "-"+body)
		q.Exclude.TextTerms = append(q.Exclude.TextTerms, body)
		return
	}

	q.Exclude.TextTerms = append(q.Exclude.TextTerms, body)
}

func mergeIntoExclusions(dst *Exclusions, src *Query) {
	dst.FromAddrs = append(dst.FromAddrs, src.FromAddrs...)
	dst.ToAddrs = append(dst.ToAddrs, src.ToAddrs...)
	dst.CcAddrs = append(dst.CcAddrs, src.CcAddrs...)
	dst.BccAddrs = append(dst.BccAddrs, src.BccAddrs...)
	dst.SubjectTerms = append(dst.SubjectTerms, src.SubjectTerms...)
	dst.Labels = append(dst.Labels, src.Labels...)
	dst.Filenames = append(dst.Filenames, src.Filenames...)
	dst.ListIDs = append(dst.ListIDs, src.ListIDs...)
	dst.AccountAddrs = append(dst.AccountAddrs, src.AccountAddrs...)
	dst.ReceivedAddrs = append(dst.ReceivedAddrs, src.ReceivedAddrs...)
	if src.HasAttachment != nil {
		dst.HasAttachment = src.HasAttachment
	}
	if src.BeforeDate != nil {
		// -before:T excludes sent_at < T (keeps sent_at >= T); repeating
		// requires every bound, which tightens to the latest cutoff.
		if dst.BeforeDate == nil || src.BeforeDate.After(*dst.BeforeDate) {
			dst.BeforeDate = src.BeforeDate
		}
	}
	if src.AfterDate != nil {
		// -after:T excludes sent_at >= T (keeps sent_at < T); repeating
		// requires every bound, which tightens to the earliest cutoff.
		if dst.AfterDate == nil || src.AfterDate.Before(*dst.AfterDate) {
			dst.AfterDate = src.AfterDate
		}
	}
	if src.LargerThan != nil {
		// -larger:N excludes size > N (keeps size <= N); repeating
		// requires every bound, which tightens to the smallest threshold.
		if dst.LargerThan == nil || *src.LargerThan < *dst.LargerThan {
			dst.LargerThan = src.LargerThan
		}
	}
	if src.SmallerThan != nil {
		// -smaller:N excludes size < N (keeps size >= N); repeating
		// requires every bound, which tightens to the largest threshold.
		if dst.SmallerThan == nil || *src.SmallerThan > *dst.SmallerThan {
			dst.SmallerThan = src.SmallerThan
		}
	}
	dst.ConversationIDs = append(dst.ConversationIDs, src.ConversationIDs...)
	dst.MessageTypes = append(dst.MessageTypes, src.MessageTypes...)
}

// Parse is a convenience function that parses using default settings.
func Parse(queryStr string) *Query {
	return NewParser().Parse(queryStr)
}

// ParseInLocation parses queryStr using loc for date-only before:/after: bounds.
func ParseInLocation(queryStr string, loc *time.Location) *Query {
	return NewParserInLocation(loc).Parse(queryStr)
}

// ParseOR parses pipe alternatives for message search.
func ParseOR(queryStr string) *Query {
	return NewParser().ParseOR(queryStr)
}

// ParseORInLocation parses pipe alternatives using loc for date-only bounds.
func ParseORInLocation(queryStr string, loc *time.Location) *Query {
	return NewParserInLocation(loc).ParseOR(queryStr)
}

// ParseWithOR enables pipe alternatives when allowOR is true.
func ParseWithOR(queryStr string, allowOR bool) *Query {
	return ParseWithORInLocation(queryStr, allowOR, time.UTC)
}

// ParseWithORInLocation enables pipe alternatives when allowOR is true and uses
// loc for date-only before:/after: bounds.
func ParseWithORInLocation(queryStr string, allowOR bool, loc *time.Location) *Query {
	if allowOR {
		return ParseORInLocation(queryStr, loc)
	}
	return ParseInLocation(queryStr, loc)
}

// BodySearchWarnings reports alternatives that body search treats as text.
func BodySearchWarnings(query string) []string {
	_, pipes, literalOR := tokenize(query, true)
	if literalOR || len(pipes) > 0 {
		return []string{"Body search treats OR and | as text and requires every word, so it misses messages that contain only one alternative. Run one search for each alternative."}
	}
	return nil
}

// LiteralORWarnings reports unquoted OR, AND, NOT, parentheses, and braces,
// which are searched as text.
func LiteralORWarnings(query string) []string {
	tokens, _, found := tokenize(query, true)
	var warnings []string
	if found {
		warnings = append(warnings, `OR was matched as a literal word; use " | " between alternatives.`)
	}
	for i, token := range tokens {
		var warning string
		switch token {
		case "AND":
			warning = "AND was matched as a literal word; leave it out, because every word must match already."
		case "NOT":
			warning = "NOT was matched as a literal word; use -word to exclude a word."
		default:
			value := strings.TrimPrefix(token, "-")
			if op, v, ok := splitOperatorToken(value); ok && operators[op] != nil {
				value = v
			}
			if !strings.HasPrefix(value, "(") && !strings.HasPrefix(value, "{") {
				continue
			}
			if !groupHasWords(value, tokens[i+1:]) {
				continue
			}
			switch value[0] {
			case '(':
				warning = `Parentheses don't group words; repeat the filter, as in subject:annual subject:plan, or use " | " between alternatives.`
			case '{':
				warning = `Braces don't group words; use " | " between alternatives.`
			}
		}
		if warning != "" && !slices.Contains(warnings, warning) {
			warnings = append(warnings, warning)
		}
	}
	return warnings
}

func groupHasWords(value string, rest []string) bool {
	closeChar := ')'
	if value[0] == '{' {
		closeChar = '}'
	}
	for {
		for _, r := range value {
			if r == closeChar {
				return false
			}
			if unicode.IsLetter(r) || unicode.IsDigit(r) {
				return true
			}
		}
		if len(rest) == 0 {
			return false
		}
		value, rest = rest[0], rest[1:]
	}
}

// splitOperatorToken recognizes Gmail-style operator:value tokens and the
// message_type=value form used by HTTP callers that mirror the API parameter.
func splitOperatorToken(token string) (op, value string, ok bool) {
	if before, after, found := strings.Cut(token, ":"); found {
		return strings.ToLower(before), after, true
	}
	if before, after, found := strings.Cut(token, "="); found && strings.EqualFold(before, "message_type") {
		return "message_type", after, true
	}
	return "", "", false
}

// unquote removes surrounding double quotes from a string if present.
func unquote(s string) string {
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		return unescapeQuotedValue(s[1 : len(s)-1])
	}
	return s
}

func unescapeQuotedValue(s string) string {
	var result strings.Builder
	escaped := false
	for _, char := range s {
		if escaped {
			switch char {
			case '\\', '"':
				result.WriteRune(char)
			default:
				result.WriteRune('\\')
				result.WriteRune(char)
			}
			escaped = false
			continue
		}
		if char == '\\' {
			escaped = true
			continue
		}
		result.WriteRune(char)
	}
	if escaped {
		result.WriteRune('\\')
	}
	return result.String()
}

// isQuotedPhrase returns true if the token is a double-quoted phrase.
func isQuotedPhrase(token string) bool {
	return len(token) > 2 && token[0] == '"' && token[len(token)-1] == '"'
}

// IsStandalonePipe reports whether the byte at i is a pipe with plain-space or string-edge boundaries.
func IsStandalonePipe(query string, i int) bool {
	return query[i] == '|' && (i == 0 || query[i-1] == ' ') && (i+1 == len(query) || query[i+1] == ' ')
}

func singleQuoteEnd(s string, openQuote, closeQuote rune, afterColon bool) int {
	escaped := false
	for i, r := range s {
		if !escaped && (r == openQuote || r == closeQuote) {
			next, _ := utf8.DecodeRuneInString(s[i+utf8.RuneLen(r):])
			if r == closeQuote && !unicode.IsLetter(next) && !unicode.IsDigit(next) {
				return i
			}
			prev, _ := utf8.DecodeLastRuneInString(s[:i])
			abbreviatedYear := afterColon && unicode.IsSpace(prev) && unicode.IsDigit(next)
			if !unicode.IsLetter(prev) && !unicode.IsDigit(prev) && !abbreviatedYear {
				return -1
			}
		}
		escaped = !escaped && r == '\\'
	}
	return -1
}

// tokenize splits a query string, preserving quoted phrases and operator:value pairs.
// Handles cases like subject:"foo bar" where the operator and quoted value should stay together.
func tokenize(queryStr string, pipeOR bool) ([]string, []int, bool) {
	literalOR := false
	var tokens []string
	var pipes []int
	var current strings.Builder
	skipSeparators := false
	inQuotes := false
	quoteChar := rune(0)
	singleEnd := -1
	// Track if we just saw a colon (for op:"value" handling)
	afterColon := false
	// Track if this quoted section started as op:"value" (quote immediately after colon)
	opQuoted := false
	// Track if this quoted section started as -"phrase" / -'phrase'
	negQuoted := false
	escaped := false

	for i, char := range queryStr {
		if skipSeparators && (char == ',' || char == ';') {
			continue
		}
		skipSeparators = false
		if inQuotes && escaped {
			current.WriteRune(char)
			escaped = false
		} else if inQuotes && char == '\\' {
			current.WriteRune(char)
			escaped = true
		} else if !inQuotes && (strings.ContainsRune(`"“”„«»‘`, char) || char == '\'') {
			currentToken := current.String()
			if char == '\'' && !afterColon && currentToken != "" && currentToken != "-" {
				current.WriteRune(char)
				continue
			}
			quoteChar = char
			switch char {
			case '‘':
				quoteChar = '’'
			case '“':
				quoteChar = '”'
			case '«':
				quoteChar = '»'
			case '»':
				quoteChar = '«'
			}
			if char == '\'' || char == '‘' {
				start := i + utf8.RuneLen(char)
				end := singleQuoteEnd(queryStr[start:], char, quoteChar, afterColon)
				if end < 0 {
					current.WriteRune(char)
					afterColon = false
					continue
				}
				singleEnd = start + end
			}
			// Start of quoted section
			inQuotes = true
			// If we just saw a colon, this is an op:"value" case
			opQuoted = afterColon
			// A lone leading '-' before a quote starts a negated phrase (-"phrase")
			negQuoted = !afterColon && currentToken == "-"
			// Keep building the same token for op:"value" and -"phrase"; flush otherwise
			if !afterColon && !negQuoted && current.Len() > 0 {
				literalOR = literalOR || current.String() == "OR"
				tokens = append(tokens, current.String())
				current.Reset()
			}
			// Include the quote in the token for op:"value" case
			if afterColon {
				current.WriteByte('"')
			}
			afterColon = false
		} else if inQuotes && (char == quoteChar && (singleEnd < 0 || i == singleEnd) || quoteChar == '„' && (char == '“' || char == '”')) {
			// End of quoted section
			inQuotes = false
			// Check if this was an op:"value" case (quote started after colon)
			if opQuoted {
				op, _, _ := splitOperatorToken(strings.TrimPrefix(current.String(), "-"))
				switch op {
				case "from", "to", "cc", "bcc":
					skipSeparators = true
				}
				// Include the closing quote and save the whole token
				current.WriteByte('"')
				tokens = append(tokens, current.String())
				current.Reset()
			} else if negQuoted {
				if body := current.String()[1:]; body != "" {
					tokens = append(tokens, `-"`+body+`"`)
				}
				current.Reset()
			} else if current.Len() > 0 {
				// Standalone quoted phrase (may contain colons, but not op:"value")
				tokens = append(tokens, "\""+current.String()+"\"")
				current.Reset()
			}
			quoteChar = 0
			singleEnd = -1
			opQuoted = false
			negQuoted = false
		} else if pipeOR && !inQuotes && IsStandalonePipe(queryStr, i) {
			if current.Len() > 0 {
				literalOR = literalOR || current.String() == "OR"
				tokens = append(tokens, current.String())
				current.Reset()
			}
			pipes = append(pipes, len(tokens))
			tokens = append(tokens, "|")
			afterColon = false
		} else if unicode.IsSpace(char) && !inQuotes {
			if current.Len() > 0 {
				literalOR = literalOR || current.String() == "OR"
				tokens = append(tokens, current.String())
				current.Reset()
			}
			afterColon = false
		} else {
			current.WriteRune(char)
			afterColon = (char == ':')
		}
	}

	if current.Len() > 0 {
		literalOR = literalOR || (!inQuotes && current.String() == "OR")
		// If we're still inside an unterminated quote, emit what we have
		// as a plain token so the user's input is not silently dropped.
		tokens = append(tokens, current.String())
	}

	return tokens, pipes, literalOR
}

// parseDate parses exact RFC3339 timestamps and date-only forms in loc.
func parseDate(value string, loc *time.Location) *time.Time {
	if loc == nil {
		loc = time.UTC
	}
	exactFormats := []string{
		time.RFC3339Nano,
		time.RFC3339,
	}
	dateFormats := []string{
		"2006-01-02",
		"2006/01/02",
		"01/02/2006",
		"02/01/2006",
	}

	value = strings.TrimSpace(value)
	for _, format := range exactFormats {
		if t, err := time.Parse(format, value); err == nil {
			return &t
		}
	}
	var result *time.Time
	for _, format := range dateFormats {
		if t, err := time.ParseInLocation(format, value, loc); err == nil {
			if result != nil && !result.Equal(t) {
				return nil
			}
			result = &t
		}
	}
	return result
}

// parseRelativeDate parses relative dates like 7d, 2w, 1m, 1y relative to now.
func parseRelativeDate(value string, now time.Time) *time.Time {
	value = strings.TrimSpace(strings.ToLower(value))
	re := regexp.MustCompile(`^(\d+)([dwmy])$`)
	match := re.FindStringSubmatch(value)
	if match == nil {
		return nil
	}

	amount, _ := strconv.Atoi(match[1])
	unit := match[2]

	var result time.Time
	switch unit {
	case "d":
		result = now.AddDate(0, 0, -amount)
	case "w":
		result = now.AddDate(0, 0, -amount*7)
	case "m":
		result = subtractMonths(now, amount)
	case "y":
		result = subtractMonths(now, amount*12)
	default:
		return nil
	}

	return &result
}

// subtractMonths moves now back by months. When the target month lacks now's
// day, the result is the end of the target month, expressed as midnight on the
// first of the following month: time.AddDate would normalize March 31 minus one
// month to March 3, and keeping now's clock on a clamped day would move the
// cutoff backwards across midnight (March 30 23:00 to March 31 01:00). Midnight
// is exact in Go, SQLite, PostgreSQL, and DuckDB comparisons, unlike a
// nanosecond before it.
func subtractMonths(now time.Time, months int) time.Time {
	target := time.Date(now.Year(), now.Month()-time.Month(months), 1, 0, 0, 0, 0, now.Location())
	next := target.AddDate(0, 1, 0)
	if now.Day() > next.AddDate(0, 0, -1).Day() {
		return next
	}
	return time.Date(target.Year(), target.Month(), now.Day(),
		now.Hour(), now.Minute(), now.Second(), now.Nanosecond(), now.Location())
}

// HasOperators returns true if the query contains any structured
// operators beyond plain text terms.
func (q *Query) HasOperators() bool {
	return q.IncludeCold || len(q.ConversationScope) > 0 || len(q.ParticipantGroups) > 0 || len(q.DomainGroups) > 0 || len(q.AccountScopes) > 0 || len(q.FromAddrs) > 0 ||
		len(q.ToAddrs) > 0 ||
		len(q.CcAddrs) > 0 ||
		len(q.BccAddrs) > 0 ||
		len(q.SubjectTerms) > 0 ||
		len(q.Labels) > 0 ||
		len(q.ExactLabels) > 0 ||
		len(q.Filenames) > 0 ||
		len(q.ListIDs) > 0 ||
		len(q.AccountAddrs) > 0 ||
		len(q.ReceivedAddrs) > 0 ||
		q.HasAttachment != nil ||
		q.BeforeDate != nil ||
		q.AfterDate != nil ||
		q.LargerThan != nil ||
		q.SmallerThan != nil ||
		q.ConversationIDs != nil ||
		len(q.MessageTypes) > 0 ||
		q.Exclude.HasOperators()
}

// parseSize parses size strings like 5M, 100K, 1G into bytes.
func parseSize(value string) *int64 {
	value = strings.TrimSpace(strings.ToUpper(value))
	multipliers := map[string]int64{
		"K":  1024,
		"KB": 1024,
		"M":  1024 * 1024,
		"MB": 1024 * 1024,
		"G":  1024 * 1024 * 1024,
		"GB": 1024 * 1024 * 1024,
	}

	for suffix, mult := range multipliers {
		if strings.HasSuffix(value, suffix) {
			numStr := value[:len(value)-len(suffix)]
			if num, err := strconv.ParseFloat(numStr, 64); err == nil {
				result := int64(num * float64(mult))
				return &result
			}
			return nil
		}
	}

	// Plain number (bytes)
	if num, err := strconv.ParseInt(value, 10, 64); err == nil {
		return &num
	}
	return nil
}
