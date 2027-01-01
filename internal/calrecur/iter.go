package calrecur

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/teambition/rrule-go"
)

type instance struct {
	Identity Identity
	// Start is the first valid instant of the identity's local civil date for
	// all-day instances, or the recurrence instant for timed instances.
	Start time.Time
}

type stream struct {
	next   func() (time.Time, bool, error)
	head   time.Time
	active bool
}

func iter(ctx context.Context, s Set, until time.Time, budgetCounter *candidateBudget, yield func(instance) bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if until.IsZero() {
		return unsupported("UNTIL", errors.New("iteration requires a horizon"))
	}
	start, err := s.start()
	if err != nil {
		return unsupported("DTSTART", err)
	}
	ruleUntil := until
	if s.AllDay {
		civilUntil := civilHorizon(until, s.location()).Format(dateLayout)
		ruleUntil, err = time.Parse(dateLayout, civilUntil)
		if err != nil {
			return unsupported("UNTIL", err)
		}
	}
	dates := []time.Time{start}
	for _, id := range s.RDates {
		if err := ctx.Err(); err != nil {
			return err
		}
		d, err := s.identityStart(id)
		if err != nil {
			return unsupported("RDATE", err)
		}
		dates = append(dates, d)
	}
	slices.SortFunc(dates, func(a, b time.Time) int { return a.Compare(b) })
	index := 0
	dateNext := func() (time.Time, bool) {
		if index == len(dates) || dates[index].After(ruleUntil) {
			return time.Time{}, false
		}
		d := dates[index]
		index++
		return d, true
	}
	streams := []stream{{next: func() (time.Time, bool, error) { return budgetCounter.pull(dateNext) }}}
	for _, opt := range s.rules {
		if err := ctx.Err(); err != nil {
			return err
		}
		rule, err := s.ruleIterator(opt, ruleUntil, budgetCounter)
		if err != nil {
			return err
		}
		streams = append(streams, stream{next: rule.next})
	}
	excluded := map[string]bool{}
	for _, id := range s.ExDates {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, err := s.identityStart(id); err != nil {
			return unsupported("EXDATE", err)
		}
		excluded[id.Key()] = true
	}
	pull := func(st *stream) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		var err error
		st.head, st.active, err = st.next()
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return nil
	}
	for i := range streams {
		if err := pull(&streams[i]); err != nil {
			return err
		}
	}
	lastKey := ""
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		selected := -1
		for i := range streams {
			if streams[i].active && (selected < 0 || streams[i].head.Before(streams[selected].head)) {
				selected = i
			}
		}
		if selected < 0 {
			return nil
		}
		d := streams[selected].head
		id := s.identity(d)
		key := id.Key()
		if key != lastKey && !excluded[key] {
			instanceStart, exists, err := s.instanceStart(d)
			if err != nil {
				return unsupported("occurrence date", err)
			}
			if exists && instanceStart.After(until) {
				return nil
			}
			if exists && !yield(instance{Identity: id, Start: instanceStart}) {
				return ctx.Err()
			}
		}
		lastKey = key
		// Advance every stream at this instant to remove duplicates before the next
		// candidate. Do this after yield so early termination avoids another scan.
		for i := range streams {
			if streams[i].active && streams[i].head.Equal(d) {
				if err := pull(&streams[i]); err != nil {
					return err
				}
			}
		}
	}
}

// HasStartOutside checks non-excluded starts outside [from, to) through the series end.
func HasStartOutside(ctx context.Context, s Set, from, to, end time.Time, budget int) (bool, int, error) {
	counter := &candidateBudget{ctx: ctx, limit: budget}
	if !end.After(to) {
		end = from.Add(-time.Nanosecond)
	}
	found := false
	err := iter(ctx, s, end, counter, func(i instance) bool {
		found = i.Start.Before(from) || !i.Start.Before(to)
		return !found
	})
	return found, counter.used, err
}

// SplitOccurrences returns the parsed rule option and every non-excluded
// occurrence before cutoff, checking at most limit occurrences (including
// cutoff). It reports whether cutoff is among those occurrences.
func (s Set) SplitOccurrences(ctx context.Context, cutoff time.Time, limit int) (rrule.ROption, []time.Time, bool, error) {
	if len(s.rules) != 1 || limit <= 0 {
		return rrule.ROption{}, nil, false, unsupported("RRULE", errors.New("split requires one rule and a positive limit"))
	}
	budget := &candidateBudget{ctx: ctx, limit: max(SeriesReadBudget, limit*2)}
	var retained []time.Time
	found := false
	err := iter(ctx, s, cutoff, budget, func(i instance) bool {
		if i.Start.Equal(cutoff) {
			found = true
			return false
		}
		retained = append(retained, i.Start)
		return len(retained) < limit
	})
	if err != nil {
		return rrule.ROption{}, nil, false, err
	}
	return s.rules[0], retained, found, nil
}

// WalkOccurrences calls yield for each non-excluded occurrence up through
// horizon, stopping early if yield returns continue=false or an error. It
// reports exceeded=true when more than limit occurrences exist up through
// horizon.
func (s Set) WalkOccurrences(ctx context.Context, horizon time.Time, limit int, yield func(time.Time) (bool, error)) (bool, error) {
	if limit <= 0 {
		return false, unsupported("RRULE", errors.New("walk requires a positive limit"))
	}
	budget := &candidateBudget{ctx: ctx, limit: max(SeriesReadBudget, limit*2)}
	count := 0
	exceeded := false
	var yieldErr error
	err := iter(ctx, s, horizon, budget, func(i instance) bool {
		if count == limit {
			exceeded = true
			return false
		}
		count++
		keepGoing, err := yield(i.Start)
		if err != nil {
			yieldErr = err
			return false
		}
		return keepGoing
	})
	if yieldErr != nil {
		return false, yieldErr
	}
	if err != nil {
		return false, err
	}
	return exceeded, nil
}
