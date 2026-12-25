package query

import (
	"slices"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/search"
)

// ApplyLexicalFilterPushdown intersects supported filters with query operators
// before the lexical and vector candidate caps. All filters still apply in
// the analytical query. An empty intersection lets us skip the index.
func ApplyLexicalFilterPushdown(parsed *search.Query, filters Context) bool {
	if len(filters.ParticipantIDs) > 0 {
		parsed.ParticipantGroups = append(parsed.ParticipantGroups, filters.ParticipantIDs)
	}
	parsed.ParticipantGroups = append(parsed.ParticipantGroups, filters.AdditionalParticipantGroups...)
	for _, group := range append([][]string{filters.Domains}, filters.AdditionalDomainGroups...) {
		if len(group) > 0 {
			parsed.DomainGroups = append(parsed.DomainGroups, group)
		}
	}
	parsed.AccountScopes = append(parsed.AccountScopes, search.CloneAccountScopes(filters.AccountScopes)...)
	if len(filters.SourceIDs) > 0 {
		if len(parsed.AccountIDs) == 0 {
			parsed.AccountIDs = slices.Clone(filters.SourceIDs)
		} else {
			parsed.AccountIDs = slices.DeleteFunc(slices.Clone(parsed.AccountIDs), func(id int64) bool {
				return !slices.Contains(filters.SourceIDs, id)
			})
			if len(parsed.AccountIDs) == 0 {
				return false
			}
		}
	}
	parsed.ConversationScope = filters.ConversationScope
	if len(filters.MessageTypes) > 0 {
		// The parser lowercases message_type: values and stored types are
		// lowercase, so lowercased filter values intersect exactly.
		types := make([]string, 0, len(filters.MessageTypes))
		for _, messageType := range filters.MessageTypes {
			types = append(types, strings.ToLower(messageType))
		}
		types, noMatches := search.IntersectValues(parsed.MessageTypes, types)
		if noMatches {
			return false
		}
		parsed.MessageTypes = types
	}
	appendListGroup := func(values []string) {
		if len(values) > 0 {
			parsed.ListIDExactGroups = append(parsed.ListIDExactGroups, slices.Clone(values))
		}
	}
	appendListGroup(filters.MailingLists)
	for _, group := range filters.AdditionalMailingListGroups {
		appendListGroup(group)
	}
	applyLexicalDateBounds(parsed, filters)
	return true
}

func applyLexicalDateBounds(parsed *search.Query, filters Context) {
	if filters.Timezone != "" && filters.Timezone != "UTC" {
		parsed.TimedAfterDate, parsed.TimedBeforeDate = intersectSearchDates(parsed, filters)
		allDaySearchDates(&filters)
	}
	parsed.AfterDate, parsed.BeforeDate = intersectSearchDates(parsed, filters)
}

func intersectSearchDates(parsed *search.Query, filters Context) (*time.Time, *time.Time) {
	after, before := parsed.AfterDate, parsed.BeforeDate
	if filters.After != nil && (after == nil || filters.After.After(*after)) {
		after = filters.After
	}
	if filters.Before != nil && (before == nil || filters.Before.Before(*before)) {
		before = filters.Before
	}
	return after, before
}

// All-day events are stored at UTC midnight on their calendar date.
func allDaySearchDates(filters *Context) {
	loc, err := time.LoadLocation(filters.Timezone)
	if err != nil {
		return
	}
	midnight := func(t time.Time) time.Time {
		y, m, d := t.In(loc).Date()
		return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	}
	if filters.After != nil {
		filters.After = new(midnight(filters.After.Add(-time.Nanosecond)).AddDate(0, 0, 1))
	}
	if filters.Before != nil {
		filters.Before = new(midnight(filters.Before.Add(-time.Nanosecond)).AddDate(0, 0, 1))
	}
}
