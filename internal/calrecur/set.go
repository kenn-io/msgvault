package calrecur

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"cloud.google.com/go/civil"
	"github.com/teambition/rrule-go"
	"go.kenn.io/kit/civiltime"
)

var (
	ErrUnsupportedRecurrence = errors.New("unsupported recurrence")
	ErrBudgetExceeded        = errors.New("recurrence generation budget exceeded")
)

const SeriesReadBudget, RequestReadBudget = 50000, 500000

const (
	// maxRuleBytes is longer than any rule that lists each selector once.
	maxRuleBytes = 4096
	// maxRuleInterval steps past year 9999 in days, the shortest supported unit,
	// so a longer interval never reaches a second date. rrule-go adds the
	// interval to an int date field, which overflows for very large values.
	maxRuleInterval = 9999 * 366
)

// ParseRule reads one RRULE line and rejects rules that rrule-go cannot step
// through safely. Its iterator has no cancellation, and it can scan every
// second of a year for a sub-daily rule that matches nothing.
func ParseRule(line string, loc *time.Location) (*rrule.ROption, error) {
	if len(line) > maxRuleBytes {
		return nil, fmt.Errorf("%w: RRULE is longer than %d bytes", ErrUnsupportedRecurrence, maxRuleBytes)
	}
	opt, err := rrule.StrToROptionInLocation(strings.TrimPrefix(line, "RRULE:"), loc)
	if err != nil {
		return nil, unsupported(line, err)
	}
	if opt.Interval > maxRuleInterval {
		return nil, unsupported(line, fmt.Errorf("INTERVAL is greater than %d", maxRuleInterval))
	}
	if opt.Freq > rrule.DAILY {
		return nil, unsupported(line, errors.New("only daily, weekly, monthly and yearly recurrence is supported"))
	}
	return opt, nil
}

type Set struct {
	DTStart         time.Time
	AllDay          bool
	StartDate       string
	Zone            *time.Location
	rules           []rrule.ROption
	RDates, ExDates []Identity
}

func (s Set) location() *time.Location {
	if s.Zone != nil {
		return s.Zone
	}
	return time.UTC
}

func (s Set) start() (time.Time, error) {
	if s.AllDay {
		date, err := time.Parse(dateLayout, s.StartDate)
		if err != nil {
			return time.Time{}, fmt.Errorf("parse DTSTART date: %w", err)
		}
		return date, nil
	}
	if s.DTStart.IsZero() {
		return time.Time{}, errors.New("missing DTSTART")
	}
	if s.DTStart.Nanosecond() != 0 {
		return time.Time{}, errors.New("DTSTART must have whole-second precision")
	}
	return s.DTStart.In(s.location()), nil
}

func (s Set) identity(start time.Time) Identity {
	if s.AllDay {
		return Identity{Date: start.UTC().Format(dateLayout), AllDay: true}
	}
	return Identity{Instant: start.UTC()}
}

func (s Set) identityStart(id Identity) (time.Time, error) {
	if id.AllDay != s.AllDay {
		return time.Time{}, errors.New("recurrence value type differs from DTSTART")
	}
	if id.AllDay {
		date, err := time.Parse(dateLayout, id.Date)
		if err != nil {
			return time.Time{}, fmt.Errorf("parse recurrence date: %w", err)
		}
		return date, nil
	}
	if id.Instant.IsZero() {
		return time.Time{}, errors.New("missing recurrence instant")
	}
	if id.Instant.Nanosecond() != 0 {
		return time.Time{}, errors.New("recurrence instant must have whole-second precision")
	}
	return id.Instant.In(s.location()), nil
}

// CivilDateBoundary resolves a civil date to its first existing local instant.
// A skipped midnight can return a later clock time with exists=true. A skipped
// whole date returns the next existing boundary with exists=false and no error.
// A nil location means UTC. Malformed dates return an error.
//
// Selectors apply to civil dates before resolution. A skipped date has no
// instants: generated RRULE, DTSTART, and RDATE values produce no occurrence
// and consume no COUNT, even when DTSTART does not match the selectors.
// EXDATE and exception originals on skipped dates match nothing. Exception
// targets keep their requested civil dates and use the returned next boundary
// for their instants, as do exclusive end dates.
func CivilDateBoundary(date string, loc *time.Location) (time.Time, bool, error) {
	day, err := civil.ParseDate(date)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("parse civil date boundary: %w", err)
	}
	start, _, exists := civiltime.DayBounds(day, loc)
	return start, exists, nil
}

func addCivilDays(date string, days int) (string, error) {
	civil, err := time.Parse(dateLayout, date)
	if err != nil {
		return "", fmt.Errorf("parse civil date for arithmetic: %w", err)
	}
	return civil.AddDate(0, 0, days).Format(dateLayout), nil
}

func (s Set) instanceStart(anchor time.Time) (time.Time, bool, error) {
	if !s.AllDay {
		return anchor, true, nil
	}
	return CivilDateBoundary(anchor.UTC().Format(dateLayout), s.location())
}

func unsupported(line string, err error) error {
	return fmt.Errorf("%w: %q: %w", ErrUnsupportedRecurrence, line, err)
}

func (s Set) parseRule(line string) (*rrule.ROption, error) {
	if len(line) <= maxRuleBytes && (!strings.HasPrefix(line, "RRULE:") || strings.ContainsAny(line, "\r\n")) {
		return nil, unsupported(line, errors.New("expected RRULE"))
	}
	loc := s.location()
	if s.AllDay {
		loc = time.UTC
	}
	opt, err := ParseRule(line, loc)
	if err != nil {
		return nil, err
	}
	start, err := s.start()
	if err != nil {
		return nil, unsupported(line, err)
	}
	seen := map[string]bool{}
	untilValue := ""
	for part := range strings.SplitSeq(strings.TrimPrefix(line, "RRULE:"), ";") {
		key, value, ok := strings.Cut(part, "=")
		if key == "UNTIL" {
			untilValue = value
		}
		if !ok || seen[key] || key == "DTSTART" || key == "BYEASTER" {
			return nil, unsupported(line, errors.New("invalid or repeated rule parameter"))
		}
		seen[key] = true
	}
	if seen["COUNT"] && opt.Count <= 0 || seen["INTERVAL"] && opt.Interval <= 0 {
		return nil, unsupported(line, errors.New("COUNT and INTERVAL must be positive"))
	}
	if err := supportedRule(opt, seen, start); err != nil {
		return nil, unsupported(line, err)
	}
	// A date-only UNTIL on a timed rule includes that whole local date, as
	// Google's own end-of-day UNTIL values do.
	if !s.AllDay && len(untilValue) == len(keyDateLayout) {
		until, err := time.Parse(keyDateLayout, untilValue)
		if err != nil {
			return nil, unsupported(line, err)
		}
		next, _, err := CivilDateBoundary(until.AddDate(0, 0, 1).Format(dateLayout), loc)
		if err != nil {
			return nil, unsupported(line, err)
		}
		opt.Until = next.Add(-time.Second)
	}
	opt.Dtstart = start
	return opt, nil
}

// ParseFallbackRuleSet builds a single-RRULE Set using ParseRule's broader
// grammar (allowing parameters outside ParseSet's strict archive subset such
// as DAILY WKST/BYHOUR or YEARLY BYSETPOS) so callers share the exact same
// DST, civil-date, COUNT, and date-only UNTIL expansion semantics as ParseSet.
func ParseFallbackRuleSet(dtstart time.Time, allDay bool, startDate string, zone *time.Location, line string) (Set, error) {
	s := Set{DTStart: dtstart, AllDay: allDay, StartDate: startDate, Zone: zone}
	start, err := s.start()
	if err != nil {
		return Set{}, unsupported("DTSTART", err)
	}
	if len(line) <= maxRuleBytes && (!strings.HasPrefix(line, "RRULE:") || strings.ContainsAny(line, "\r\n")) {
		return Set{}, unsupported(line, errors.New("expected RRULE"))
	}
	loc := s.location()
	parseLoc := loc
	if s.AllDay {
		parseLoc = time.UTC
	}
	opt, err := ParseRule(line, parseLoc)
	if err != nil {
		return Set{}, err
	}
	untilValue := ""
	hasCount := false
	for part := range strings.SplitSeq(strings.TrimPrefix(line, "RRULE:"), ";") {
		key, value, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		switch key {
		case "UNTIL":
			untilValue = value
		case "COUNT":
			hasCount = true
		}
	}
	if hasCount && opt.Count <= 0 {
		return Set{}, unsupported(line, errors.New("COUNT must be positive"))
	}
	if !s.AllDay && len(untilValue) == len(keyDateLayout) {
		until, err := time.Parse(keyDateLayout, untilValue)
		if err != nil {
			return Set{}, unsupported(line, err)
		}
		next, _, err := CivilDateBoundary(until.AddDate(0, 0, 1).Format(dateLayout), loc)
		if err != nil {
			return Set{}, unsupported(line, err)
		}
		opt.Until = next.Add(-time.Second)
	}
	opt.Dtstart = start
	s.rules = []rrule.ROption{*opt}
	return s, nil
}

// UNTIL is checked only after rrule-go finds a matching date. Verify that
// selector and interval combinations can reach a date before building an
// iterator, so Next cannot scan to the library's maximum year without
// returning to Iter's budget and cancellation checks. A reachable date repeats
// within one Gregorian cycle: at most 146097 daily, 4800 monthly, or 400 yearly
// periods. Every active weekly period contains a selected weekday.
func supportedRule(opt *rrule.ROption, seen map[string]bool, start time.Time) error {
	for key := range seen {
		allowed := false
		switch key {
		case "FREQ", "COUNT", "UNTIL", "INTERVAL", "BYDAY":
			allowed = true
		case "BYMONTH":
			allowed = opt.Freq == rrule.DAILY || opt.Freq == rrule.YEARLY
		case "BYMONTHDAY":
			allowed = opt.Freq == rrule.MONTHLY || opt.Freq == rrule.YEARLY
		case "BYSETPOS":
			allowed = opt.Freq == rrule.MONTHLY
		case "WKST":
			allowed = opt.Freq == rrule.WEEKLY
		}
		if !allowed {
			return fmt.Errorf("rule parameter %s is not supported for this frequency", key)
		}
	}
	if opt.Freq == rrule.MONTHLY && (seen["BYMONTHDAY"] && seen["BYDAY"] || seen["BYSETPOS"] && !seen["BYDAY"] && !seen["BYMONTHDAY"]) {
		return errors.New("monthly recurrence requires BYMONTHDAY or BYDAY, each with optional BYSETPOS")
	}
	if opt.Freq == rrule.YEARLY && (seen["BYMONTHDAY"] || seen["BYDAY"]) &&
		(!seen["BYMONTH"] || seen["BYMONTHDAY"] && seen["BYDAY"]) {
		return errors.New("yearly day selectors require BYMONTH with either BYMONTHDAY or BYDAY")
	}
	hasPlain, hasOrdinal := false, false
	for _, day := range opt.Byweekday {
		if opt.Freq >= rrule.WEEKLY && day.N() != 0 {
			return errors.New("weekday ordinals require monthly or yearly recurrence")
		}
		if day.N() == 0 {
			hasPlain = true
		} else {
			hasOrdinal = true
		}
	}
	if hasPlain && hasOrdinal {
		return errors.New("mixed plain and ordinal BYDAY selectors are not supported")
	}
	if !hasReachableDate(opt, start) {
		return errors.New("selectors and interval do not reach a recurrence date")
	}
	return nil
}

const (
	gregorianCycleDays   = 146097
	gregorianCycleMonths = 4800
	gregorianCycleYears  = 400
)

func hasReachableDate(opt *rrule.ROption, start time.Time) bool {
	interval := opt.Interval
	if interval <= 0 {
		interval = 1
	}
	switch opt.Freq {
	case rrule.DAILY:
		return dailyCycleHasDate(opt, start, interval)
	case rrule.MONTHLY:
		return monthlyCycleHasDate(opt, start, interval)
	case rrule.YEARLY:
		return yearlyCycleHasDate(opt, start, interval)
	default:
		return true
	}
}

func dailyCycleHasDate(opt *rrule.ROption, start time.Time, interval int) bool {
	year, month, day := start.Date()
	base := time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
	step := interval % gregorianCycleDays
	periods := gregorianCycleDays / greatestCommonDivisor(step, gregorianCycleDays)
	offset := 0
	for range periods {
		date := base.AddDate(0, 0, offset)
		if (len(opt.Bymonth) == 0 || slices.Contains(opt.Bymonth, int(date.Month()))) &&
			ruleWeekdayMatches(opt, date.Year(), date.Month(), date.Day()) {
			return true
		}
		offset = (offset + step) % gregorianCycleDays
	}
	return false
}

func monthlyCycleHasDate(opt *rrule.ROption, start time.Time, interval int) bool {
	step := interval % gregorianCycleMonths
	periods := gregorianCycleMonths / greatestCommonDivisor(step, gregorianCycleMonths)
	offset := 0
	for range periods {
		first := time.Date(start.Year(), start.Month()+time.Month(offset), 1, 0, 0, 0, 0, time.UTC)
		if monthHasRuleDate(opt, start, first.Year(), first.Month()) {
			return true
		}
		offset = (offset + step) % gregorianCycleMonths
	}
	return false
}

func yearlyCycleHasDate(opt *rrule.ROption, start time.Time, interval int) bool {
	step := interval % gregorianCycleYears
	periods := gregorianCycleYears / greatestCommonDivisor(step, gregorianCycleYears)
	offset := 0
	for range periods {
		year := start.Year() + offset
		for month := time.January; month <= time.December; month++ {
			if len(opt.Bymonth) > 0 && !slices.Contains(opt.Bymonth, int(month)) {
				continue
			}
			if monthHasRuleDate(opt, start, year, month) {
				return true
			}
		}
		offset = (offset + step) % gregorianCycleYears
	}
	return false
}

func monthHasRuleDate(opt *rrule.ROption, start time.Time, year int, month time.Month) bool {
	monthDays := time.Date(year, month+1, 0, 0, 0, 0, 0, time.UTC).Day()
	var matchingDays []int
	for day := 1; day <= monthDays; day++ {
		if len(opt.Bymonthday) > 0 && !monthDayMatches(opt.Bymonthday, day, monthDays) {
			continue
		}
		if len(opt.Bymonthday) == 0 && len(opt.Byweekday) == 0 {
			if opt.Freq == rrule.MONTHLY && day != start.Day() ||
				opt.Freq == rrule.YEARLY && (len(opt.Bymonth) == 0 && month != start.Month() || day != start.Day()) {
				continue
			}
		}
		if len(opt.Byweekday) > 0 && !ruleWeekdayMatches(opt, year, month, day) {
			continue
		}
		matchingDays = append(matchingDays, day)
	}
	if len(opt.Bysetpos) == 0 {
		return len(matchingDays) > 0
	}
	for _, position := range opt.Bysetpos {
		index := position - 1
		if position < 0 {
			index = len(matchingDays) + position
		}
		if index >= 0 && index < len(matchingDays) {
			return true
		}
	}
	return false
}

func monthDayMatches(values []int, day, monthDays int) bool {
	for _, value := range values {
		if value > 0 && value == day || value < 0 && monthDays+value+1 == day {
			return true
		}
	}
	return false
}

func ruleWeekdayMatches(opt *rrule.ROption, year int, month time.Month, day int) bool {
	weekday := (int(time.Date(year, month, day, 0, 0, 0, 0, time.UTC).Weekday()) + 6) % 7
	hasPlain, matchesPlain := false, false
	hasOrdinal, matchesOrdinal := false, false
	for _, selector := range opt.Byweekday {
		if selector.N() == 0 || opt.Freq > rrule.MONTHLY {
			hasPlain = true
			if selector.Day() == weekday {
				matchesPlain = true
			}
			continue
		}
		hasOrdinal = true
		if selector.Day() == weekday && nthWeekdayMatches(year, month, day, selector.Day(), selector.N()) {
			matchesOrdinal = true
		}
	}
	return (!hasPlain || matchesPlain) && (!hasOrdinal || matchesOrdinal)
}

func nthWeekdayMatches(year int, month time.Month, day, weekday, ordinal int) bool {
	monthDays := time.Date(year, month+1, 0, 0, 0, 0, 0, time.UTC).Day()
	if ordinal > 0 {
		firstWeekday := (int(time.Date(year, month, 1, 0, 0, 0, 0, time.UTC).Weekday()) + 6) % 7
		first := 1 + (weekday-firstWeekday+7)%7
		return first+(ordinal-1)*7 == day
	}
	lastWeekday := (int(time.Date(year, month, monthDays, 0, 0, 0, 0, time.UTC).Weekday()) + 6) % 7
	last := monthDays - (lastWeekday-weekday+7)%7
	return last+(ordinal+1)*7 == day
}

func greatestCommonDivisor(a, b int) int {
	for b != 0 {
		a, b = b, a%b
	}
	return a
}

func ParseSet(dtstart time.Time, allDay bool, startDate string, zone *time.Location, lines []string) (Set, error) {
	s := Set{DTStart: dtstart, AllDay: allDay, StartDate: startDate, Zone: zone}
	if _, err := s.start(); err != nil {
		return Set{}, unsupported("DTSTART", err)
	}
	for _, line := range lines {
		if strings.HasPrefix(line, "RRULE:") {
			opt, err := s.parseRule(line)
			if err != nil {
				return Set{}, err
			}
			s.rules = append(s.rules, *opt)
			continue
		}
		ids, property, err := s.parseDates(line)
		if err != nil {
			return Set{}, unsupported(line, err)
		}
		if property == "RDATE" {
			s.RDates = append(s.RDates, ids...)
		} else {
			s.ExDates = append(s.ExDates, ids...)
		}
	}
	return s, nil
}

func (s Set) parseDates(line string) ([]Identity, string, error) {
	head, value, ok := strings.Cut(line, ":")
	if !ok || strings.ContainsAny(line, "\r\n") {
		return nil, "", errors.New("invalid property")
	}
	parts := strings.Split(head, ";")
	property := parts[0]
	if property != "RDATE" && property != "EXDATE" {
		return nil, "", errors.New("unknown property")
	}
	loc := s.location()
	dateValue := false
	seen := map[string]bool{}
	for _, param := range parts[1:] {
		name, val, ok := strings.Cut(param, "=")
		if !ok || seen[name] || name == "TZID" && val == "Local" {
			return nil, "", errors.New("invalid parameter")
		}
		seen[name] = true
		switch name {
		case "VALUE":
			switch val {
			case "DATE":
				dateValue = true
			case "DATE-TIME":
			default:
				return nil, "", errors.New("unsupported value type")
			}
		case "TZID":
			var err error
			loc, err = time.LoadLocation(val)
			if err != nil {
				return nil, "", fmt.Errorf("load recurrence time zone: %w", err)
			}
		default:
			return nil, "", errors.New("unknown parameter")
		}
	}
	if dateValue && seen["TZID"] {
		return nil, "", errors.New("DATE cannot have TZID")
	}
	if dateValue != s.AllDay {
		return nil, "", errors.New("recurrence value type differs from DTSTART")
	}
	var ids []Identity
	for v := range strings.SplitSeq(value, ",") {
		valueLoc := loc
		layout := "20060102T150405"
		if dateValue {
			layout = keyDateLayout
			valueLoc = time.UTC
		} else if strings.HasSuffix(v, "Z") {
			if seen["TZID"] {
				return nil, "", errors.New("UTC value cannot have TZID")
			}
			layout = keyInstantLayout
			valueLoc = time.UTC
		}
		var d time.Time
		var err error
		if dateValue || strings.HasSuffix(v, "Z") {
			d, err = time.Parse(layout, v)
		} else {
			d, err = ParseLocalDateTime(layout, v, valueLoc)
		}
		if err != nil {
			return nil, "", fmt.Errorf("parse recurrence value: %w", err)
		}
		if dateValue {
			ids = append(ids, Identity{Date: d.Format(dateLayout), AllDay: true})
		} else {
			if d.Nanosecond() != 0 {
				return nil, "", errors.New("recurrence instant must have whole-second precision")
			}
			ids = append(ids, Identity{Instant: d.UTC()})
		}
	}
	return ids, property, nil
}

// ParseLocalDateTime resolves an explicit RFC 5545 local time. Folds use the
// first occurrence; gaps use the offset before the transition.
func ParseLocalDateTime(layout, value string, loc *time.Location) (time.Time, error) {
	anchor, err := time.Parse(layout, value)
	if err != nil {
		return time.Time{}, fmt.Errorf("parse local recurrence time: %w", err)
	}
	if instant, exists := firstLocalWallTime(anchor, loc); exists {
		return instant, nil
	}
	// Explicit gap values use the offset before the forward transition.
	for cursor := anchor.Add(-72 * time.Hour).In(loc); cursor.Before(anchor.Add(72 * time.Hour)); {
		_, end := cursor.ZoneBounds()
		if end.IsZero() {
			break
		}
		_, before := end.Add(-time.Second).In(loc).Zone()
		_, after := end.In(loc).Zone()
		gapStart := end.UTC().Add(time.Duration(before) * time.Second)
		gapEnd := end.UTC().Add(time.Duration(after) * time.Second)
		if after > before && !anchor.Before(gapStart) && anchor.Before(gapEnd) {
			return anchor.Add(-time.Duration(before) * time.Second).In(loc), nil
		}
		cursor = end.In(loc)
	}
	return time.Time{}, errors.New("cannot resolve local recurrence time")
}
