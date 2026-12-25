package slack

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
)

const (
	// sweepLagMargin keeps certification behind real time so a sweep cannot
	// certify an instant whose messages may not be indexed yet.
	sweepLagMargin = 10 * time.Minute
	// sweepTruncationCeiling is search.messages' reachable-result ceiling
	// per query (count 100 × page cap 100). A single-day total beyond it
	// fails the run: results past the ceiling cannot be reached by paging,
	// and re-querying the same day serves the same first 10k (ascending
	// order is stable), so no amount of retrying drains it. Recovery is
	// `--full` (backfill's inline thread fetches need no search); per-scope
	// `in:`-batch narrowing is the specified (unbuilt) sweep-native escape
	// hatch — see docs/internal/slack-reply-sweep-design.md.
	sweepTruncationCeiling = searchPageLimit * maxSearchPages
	// canonicalThreadAuditInterval keeps a recently completed canonical walk
	// from being selected again immediately. Search remains the cheap
	// discovery path; oldest-due canonical walks provide eventual
	// completeness across continued scheduled runs.
	canonicalThreadAuditInterval = 7 * 24 * time.Hour
)

// sweepTarget is a done conversation eligible for reply archiving.
type sweepTarget struct {
	retention    conversationpolicy.Tier
	convID       int64
	title        string
	toRecipients []messageRecipient
}

// sweepBudget bounds a limited run's sweep work (limit 0 = unlimited).
// Uncertified days searched and canonically fetched messages both charge it:
// fetches are the message work, and the per-day charge keeps a long catch-up
// from paging through months of queries on a run that promised to be small.
// Already-certified overlap days remain free so the next uncertified day can
// make progress. Exhaustion parks certification at the last safe boundary
// WITHOUT failing the run — per-day commits are durable, so repeated limited
// runs converge.
type sweepBudget struct{ limit, used int }

func (b *sweepBudget) exhausted() bool { return b.limit > 0 && b.used >= b.limit }

// sweepReplies discovers thread replies created since each conversation's
// certification stamp via search.messages (threads:replies) and archives
// them through canonical conversations.replies fetches.
//
// Certification is per conversation (ConvState.SweptThrough) with the
// workspace watermark (SweepWatermark) tracking the current target set as a
// whole. A conversation that re-enters the target set behind the watermark —
// it was excluded, gone, or filtered while sweeps advanced — first recovers
// its gap with a channel-scoped sweep; then one workspace-wide sweep runs
// from the watermark. Certification derives only from fully-searched
// intervals, never from fetched content (a canonical fetch returns whole
// threads, including replies newer than the search index horizon).
func (imp *Importer) sweepReplies(ctx context.Context, syncID int64, targets map[string]sweepTarget, state *SyncState, sum *ImportSummary) error {
	if len(targets) == 0 {
		return nil
	}
	// Date modifiers evaluate in the user's CURRENT profile timezone at
	// query time (probed live, including retroactive re-filing after a tz
	// change) using the IANA zone's HISTORICAL DST rules (probed live
	// against a corpus spanning DST transitions: a January day boundary
	// follows the winter offset even when queried in summer, and the
	// transition day itself is served as a 23-hour day). Day arithmetic
	// must therefore use the zone read this run, not a fixed offset.
	loc := imp.res.tzLocation(imp.opts.UserID)
	offset := imp.res.tzOffset(imp.opts.UserID)
	budget := &sweepBudget{limit: imp.opts.Limit}
	now := imp.now().UTC()
	// The sweep's boundary is its own PIN (this run's start instant). Every
	// floor overlaps back by the lag margin to absorb normal index delay;
	// the periodic canonical audit covers the unbounded case where search
	// never serves a reply. One boundary per run is shared with the window
	// walks.
	pin := tsFormat(now)

	ids := make([]string, 0, len(targets))
	for cid := range targets {
		ids = append(ids, cid)
	}
	sort.Strings(ids)

	// A stamp-less done conversation has an UNKNOWABLE coverage start:
	// threaded initial walks stamp themselves at completion, so reaching
	// here means legacy state or a pre-stamping blob — and Cursor cannot
	// serve as the boundary (it advances with every window walk; a run
	// that died before its sweep phase leaves days of replies between the
	// real coverage edge and the current pin). Conservative recovery
	// mirrors the non-C gap fallback: flag a catch-up walk (re-reading
	// history at ITS OWN time recovers every reply below its fresh pin)
	// and stamp forward to this sweep's pin, whose trailing margin the
	// next sweep re-covers.
	for _, cid := range ids {
		cs := state.EnsureConv(cid)
		if cs.SweptThrough != "" {
			continue
		}
		cs.ThreadsPending = true
		cs.CatchUpCursor, cs.CatchUpLatest = "", ""
		cs.SweptThrough = pin
	}

	if imp.opts.ChannelIDs != nil {
		start := sort.Search(len(ids), func(i int) bool { return ids[i] > state.ScopedSweepAfter })
		for i := range ids {
			if budget.exhausted() {
				break
			}
			cid := ids[(start+i)%len(ids)]
			if !strings.HasPrefix(cid, "C") {
				// These conversations use the importer's canonical-walk
				// scheduler, which leaves room for incremental history.
				continue
			}
			state.ScopedSweepAfter = cid
			cs := state.Conversations[cid]
			if err := imp.sweepRange(ctx, syncID, cid, cs.SweptThrough, now, pin,
				map[string]sweepTarget{cid: targets[cid]}, loc, budget, state, sum,
				func(certified string) { cs.SweptThrough = certified }); err != nil {
				return err
			}
		}
		imp.scheduleCanonicalThreadAudit(targets, state, now)
		return nil
	}
	// Gap recovery: a target certified behind the workspace watermark
	// missed sweeps while absent from the target set.
	for _, cid := range ids {
		cs := state.Conversations[cid]
		if state.SweepWatermark == "" || !tsLess(cs.SweptThrough, state.SweepWatermark) {
			continue
		}
		if !strings.HasPrefix(cid, "C") {
			// in:<#ID> scoping is only probed reliable for channel IDs.
			// DMs and group DMs recover through the thread catch-up walk
			// instead (fetches every thread, so the gap's bounds are moot);
			// the flag persists until a clean pass, so stamping forward
			// here cannot lose the debt.
			cs.ThreadsPending = true
			// An in-flight catch-up walk was pinned BEFORE the gap: roots
			// created between its pin and the absence would never be
			// anchored, while the stamp below claims them covered. Reset
			// the walk so it re-pins at its own start (re-walking resolves
			// into idempotent upserts).
			cs.CatchUpCursor, cs.CatchUpLatest = "", ""
			cs.SweptThrough = state.SweepWatermark
			continue
		}
		err := imp.sweepRange(ctx, syncID, cid, cs.SweptThrough, tsTime(state.SweepWatermark), state.SweepWatermark,
			map[string]sweepTarget{cid: targets[cid]}, loc, budget, state, sum,
			func(certified string) { cs.SweptThrough = certified })
		if err != nil {
			return err
		}
	}

	// Workspace-wide sweep from the watermark (first sweep: from the
	// earliest certification among targets).
	floor := state.SweepWatermark
	if floor == "" {
		for _, cid := range ids {
			st := state.Conversations[cid].SweptThrough
			if st == "" {
				continue
			}
			if floor == "" || tsLess(st, floor) {
				floor = st
			}
		}
	}
	if floor == "" {
		return nil // nothing backfilled yet; backfill owns all replies so far
	}
	// Hits above the pin (created after this sweep started) are acted on
	// too when the index serves them early — harmless upserts; the next
	// sweep's window re-covers them by construction.
	if err := imp.sweepRange(ctx, syncID, "", floor, now, pin, targets, loc, budget, state, sum,
		func(certified string) {
			state.SweepWatermark, state.SweepOffset = certified, offset
			for _, cid := range ids {
				cs := state.Conversations[cid]
				// Only a conversation already certified through the sweep's
				// floor is contiguously covered to the new boundary; one
				// parked behind (a failed gap sweep) keeps its stamp so the
				// gap is retried next run.
				if !tsLess(cs.SweptThrough, floor) && tsLess(cs.SweptThrough, certified) {
					cs.SweptThrough = certified
				}
			}
		}); err != nil {
		return err
	}
	imp.scheduleCanonicalThreadAudit(targets, state, now)
	return nil
}

// scheduleCanonicalThreadAudit records one bounded unit of canonical
// completeness work per run. Oldest-due first makes every active
// conversation converge without turning each scheduled sync into a full
// workspace history walk.
func (imp *Importer) scheduleCanonicalThreadAudit(targets map[string]sweepTarget, state *SyncState, now time.Time) {
	cutoff := tsFormat(now.Add(-canonicalThreadAuditInterval))
	selected := ""
	selectedStamp := ""
	for cid := range targets {
		cs := state.EnsureConv(cid)
		if cs.ThreadsPending || cs.AuditPending || len(cs.PendingThreads) > 0 ||
			cs.CatchUpCursor != "" || cs.CatchUpLatest != "" {
			continue
		}
		stamp := cs.auditSettledAt()
		if stamp != "" && tsLess(cutoff, stamp) {
			continue
		}
		candidateOlder := stamp == "" && selectedStamp != ""
		sameMissingStamp := stamp == "" && selectedStamp == ""
		sameKnownStamp := stamp != "" && stamp == selectedStamp
		if selected == "" || candidateOlder ||
			(stamp != "" && selectedStamp != "" && tsLess(stamp, selectedStamp)) ||
			((sameMissingStamp || sameKnownStamp) && cid < selected) {
			selected = cid
			selectedStamp = stamp
		}
	}
	if selected == "" {
		return
	}
	cs := state.EnsureConv(selected)
	cs.ThreadsPending = true
	cs.AuditPending = true
	cs.CatchUpCursor, cs.CatchUpLatest = "", ""
}

// sweepRange drains the threads:replies search for one scope ("" =
// workspace-wide; a channel ID = in:<#ID>-scoped), day by day in the user's
// current timezone. floor is the stored boundary (a pin); the query and hit
// filter OVERLAP back by the lag margin so normally delayed search results
// are re-covered (into idempotent upserts).
// commit is invoked with each newly advanced boundary — end of a completed
// day, capped at ceiling and never regressing below floor — so multi-day
// catch-ups checkpoint per day. Discovery and fetch failures are recorded,
// the boundary parks at the last safe point, and the sweep stops; only
// store/context failures return an error.
func (imp *Importer) sweepRange(ctx context.Context, syncID int64, scope, floor string, searchEnd time.Time, ceiling string, targets map[string]sweepTarget, loc *time.Location, budget *sweepBudget, state *SyncState, sum *ImportSummary, commit func(certified string)) error {
	queryFloor := overlapFloor(floor)
	startedWithCapacity := !budget.exhausted()
	// The boundary only ever advances: overlap-region parks and yesterday's
	// day-end sit below the stored floor and must not regress it.
	advance := func(v string) {
		if c := minTS(v, ceiling); tsLess(floor, c) {
			commit(c)
		}
	}
	day := tsTime(queryFloor).In(loc)
	day = dayStart(day.Year(), day.Month(), day.Day(), loc)
	end := searchEnd.In(loc)
	for !day.After(end) {
		nextDay := nextDayStart(day, loc)
		nextBoundary := tsFormat(nextDay.UTC())
		if truncatedSweepCovered(targets, state, nextBoundary) {
			// This exact scope/day already failed closed by converting its
			// unreachable tail into a canonical catch-up walk. The overlap
			// is normally re-searched for late indexing, but re-running a
			// known truncation cannot discover its tail; under --limit 1 it
			// would instead consume every run's budget and reset the walk
			// before it could advance. Certification is safe because the
			// persisted catch-up debt covers every in-scope thread.
			advance(nextBoundary)
			if err := imp.checkpoint(ctx, syncID, state, sum); err != nil {
				return err
			}
			day = nextDay
			continue
		}
		// The budget is shared by every gap range and the workspace range. A
		// range that starts exhausted may skip already-converted truncations
		// above, but must not turn its nominally free overlap into unbounded
		// search work for each remaining channel.
		if !startedWithCapacity {
			return nil
		}
		// Re-search a fully certified overlap day for late indexing without
		// charging it as forward work. Otherwise a --limit 1 run whose floor
		// is at or shortly after midnight spends every run on that same day
		// and can never reach uncertified coverage.
		chargeDay := tsLess(floor, nextBoundary)
		if chargeDay && budget.exhausted() {
			return nil // certification stays at the last committed boundary
		}
		if chargeDay {
			budget.used++
		}
		dayStr := day.Format("2006-01-02")
		item := dayStr
		if scope != "" {
			item = scope + ":" + dayStr
		}
		hits, truncated, err := imp.sweepDay(ctx, syncID, scope, dayStr, targets)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// Charge a failed free-overlap attempt so the shared budget cannot
			// repeat the same failing search once per lagging channel. A
			// chargeable day already spent its unit before the request.
			if !chargeDay && budget.limit > 0 {
				budget.used++
			}
			// Discovery failure: nothing this day was processed;
			// certification stays where the last complete day left it.
			imp.recordItem(ctx, syncID, item, "sweep", store.SyncRunItemStatusError, "slack_search_error", err)
			sum.FetchErrors++
			sum.Errors++
			return nil
		}
		// Reserve one unit from a free overlap day for the first uncertified
		// day's charge. At --limit 1 this suppresses the immediate drain, so an
		// overlap hit cannot park the floor. Larger limits can still defer the
		// day once if a drain pays its bounded missing-parent overshoot, but the
		// recorded debt remains finite and later limited runs converge.
		debtBudget := budget
		reservedDayCharge := !chargeDay && budget.limit > 0 && !budget.exhausted()
		var overlapBudget sweepBudget
		if reservedDayCharge {
			overlapBudget = *budget
			overlapBudget.used++
			debtBudget = &overlapBudget
		}
		debtErr := imp.recordSweepDebt(ctx, syncID, hits, queryFloor, targets, debtBudget, state, sum)
		if reservedDayCharge {
			budget.used = debtBudget.used - 1
		}
		if debtErr != nil {
			return debtErr // store/context failure: fatal for the run
		}
		if truncated {
			// The rest of the day is unreachable to search, so it is
			// converted into durable WALK debt instead of parking the
			// boundary forever: the missed tail is thread replies in
			// unknowable threads among the targets, and the catch-up walk
			// re-fetches EVERY thread's replies, so flagging every in-scope
			// target covers it regardless of where it landed (non-channel
			// IDs included). With the debt recorded, the boundary advances
			// past the day — the sweep's own invariant — so this failure
			// happens ONCE and later runs converge by paying the flags,
			// instead of re-truncating on the same day forever (which also
			// wedged RepairPending sessions permanently: they demand a
			// clean pass, while --full refuses to reset one in flight).
			for cid := range targets {
				cs := state.EnsureConv(cid)
				cs.ThreadsPending = true
				// Preserve an in-flight catch-up: its cursor is valid only
				// against its persisted pin. The through marker queues a
				// follow-up walk when that pin predates this day boundary.
				cs.recordTruncatedSweep(nextBoundary)
			}
			imp.recordItem(ctx, syncID, item, "sweep", store.SyncRunItemStatusError, "slack_sweep_truncated",
				fmt.Errorf("day %s exceeds the %d reachable results per query; the unreachable tail is recorded as thread catch-up debt and recovers on subsequent runs (see the sweep design doc)", dayStr, sweepTruncationCeiling))
			sum.FetchErrors++
			sum.Errors++
		}
		advance(nextBoundary)
		if err := imp.checkpoint(ctx, syncID, state, sum); err != nil {
			return err
		}
		day = nextDay
	}
	return nil
}

func truncatedSweepCovered(targets map[string]sweepTarget, state *SyncState, boundary string) bool {
	for cid := range targets {
		through := state.EnsureConv(cid).TruncatedSweepThrough
		if through == "" || tsLess(through, boundary) {
			return false
		}
	}
	return len(targets) > 0
}

// sweepDay runs the paged threads:replies query for one user-tz day,
// returning hits filtered to sweep targets (ascending by ts) and whether
// the day's total exceeds the reachable-result ceiling.
func (imp *Importer) sweepDay(ctx context.Context, syncID int64, scope, day string, targets map[string]sweepTarget) ([]SearchMatch, bool, error) {
	var hits []SearchMatch
	truncated := false
	complete := false
	query := imp.sweepQuery(scope, day, syncID)
	for page := 1; page <= maxSearchPages; page++ {
		sp, err := imp.client.SearchMessagesPage(ctx, query, page)
		if err != nil {
			return nil, false, err
		}
		// Past-the-ceiling requests are silently CLAMPED to page 1 (probed
		// live): a mismatched echo means the walk must stop, not loop.
		if sp.Page != page {
			break
		}
		for _, m := range sp.Matches {
			if _, ok := targets[m.ChannelID]; ok {
				hits = append(hits, m)
			}
		}
		if page == 1 && sp.Total > sweepTruncationCeiling {
			// The reported total already exceeds what paging can reach —
			// flagged even when the claimed page count fits the walk.
			truncated = true
		}
		if page >= sp.Pages {
			complete = true
			break
		}
	}
	// Certification derives from CONSUMPTION, never from an inferred
	// ceiling: the day is complete only when the walk exited by exhausting
	// the server's claimed pages. Every other exit — the page bound with
	// pages still claimed (the server may serve smaller pages than
	// requested, putting a sub-10k day past 100 pages), a clamp-echo
	// mismatch, or empty pages that never advance to the claimed count —
	// leaves unserved results and must be treated as truncation, feeding
	// the recorded-debt recovery instead of certifying past unseen replies.
	if !complete {
		truncated = true
	}
	sort.Slice(hits, func(i, j int) bool { return tsLess(hits[i].TS, hits[j].TS) })
	return hits, truncated, nil
}

// sweepQuery builds one day's query. The negated nonce term is semantically
// inert and makes every query string unique: search results are cached by
// query string (probed live — a cached result can serve stale day filings
// and miss recently indexed messages).
func (imp *Importer) sweepQuery(scope, day string, syncID int64) string {
	// One nonce per ATTEMPT, stable across the walk's pages. Search
	// responses are cached BY QUERY STRING (probed live), and that cuts
	// both ways: stale results across attempts — why the nonce exists —
	// and a consistent result-set snapshot WITHIN one walk — why the page
	// number must never vary the string. A per-page nonce makes every
	// page a fresh index query; a deletion between pages then shifts the
	// ascending offsets down and drops a hit into an already-consumed
	// page, while the walk still exhausts the claimed pages and certifies
	// the day complete. syncID is fresh per run, and no (scope, day) pair
	// is queried twice within one run, so per-attempt uniqueness holds.
	q := fmt.Sprintf(`threads:replies on:%s -"zqsweep%d"`, day, syncID)
	if scope != "" {
		q = fmt.Sprintf("in:<#%s> ", scope) + q
	}
	return q
}

// recordSweepDebt converts discovered hits into per-conversation drain
// debt — one entry per thread, seeded to resume just before the group's
// earliest hit — then drains each affected conversation with the sweep
// budget threaded through. Hits at or below queryFloor (the overlapped
// floor: stored boundary − lag margin) were handled by an earlier search
// interval and are skipped; canonical audits backstop search omissions.
//
// Recording is never budget-gated: the recorded entry IS the durable
// progress that lets the day's boundary advance (the walks' "cursor past
// page means debt recorded" invariant, applied to the sweep), so the
// guaranteed-first-unit rule holds structurally — a run whose budget is
// gone still converts its discoveries into debt that the next run's
// drain-first step pays. Fetching is entirely the drain's job:
// budget-sized pages, reply-granular resume, gone-thread churn handling,
// and the guarded parent skip all come with it.
func (imp *Importer) recordSweepDebt(ctx context.Context, syncID int64, hits []SearchMatch, queryFloor string, targets map[string]sweepTarget, budget *sweepBudget, state *SyncState, sum *ImportSummary) (retErr error) {
	type group struct {
		channelID string
		anchorTS  string // any ts within the thread; replies resolves it
		minHit    string
	}
	var groups []group
	index := map[string]int{}
	for _, h := range hits {
		if !tsLess(queryFloor, h.TS) {
			continue // at/below the overlapped floor: already archived
		}
		key := h.ChannelID + ":" + h.RootTS
		if h.RootTS == "" {
			key = h.ChannelID + ":solo:" + h.TS // unparseable permalink: per-hit entry
		}
		if i, ok := index[key]; ok {
			if tsLess(h.TS, groups[i].minHit) {
				groups[i].minHit = h.TS
			}
			continue
		}
		index[key] = len(groups)
		// Anchor at the parsed root when available: an anchor is the ts the
		// drain's replies call resolves the thread by, and a hit REPLY can
		// be deleted between discovery and drain — a dead anchor would drop
		// the whole entry as thread-gone, losing its sibling hits below the
		// already-advanced watermark. Roots are the stable choice (and they
		// dedupe against walk-recorded entries for the same thread).
		anchor := h.RootTS
		if anchor == "" {
			anchor = h.TS
		}
		groups = append(groups, group{channelID: h.ChannelID, anchorTS: anchor, minHit: h.TS})
	}

	touched := map[string]bool{}
	for _, g := range groups {
		state.EnsureConv(g.channelID).RecordPendingThreadTail(g.anchorTS, tsMinusMicro(g.minHit))
		touched[g.channelID] = true
	}
	ids := make([]string, 0, len(touched))
	for cid := range touched {
		ids = append(ids, cid)
	}
	sort.Strings(ids)
	// Refresh only the rooms whose canonical drain this batch actually attempts.
	// Sweep replies arrive after syncConversation's finalizer has already run.
	var conversationIDs []int64
	defer func() {
		if ctx.Err() != nil {
			return
		}
		_, refreshErr := imp.store.RefreshConversationPolicyIfNeeded(ctx, conversationIDs, imp.now())
		retErr = errors.Join(retErr, refreshErr)
		if refreshErr == nil {
			for _, id := range conversationIDs {
				retErr = errors.Join(retErr, imp.replayRoster(ctx, id))
			}
		}
	}()
	for _, cid := range ids {
		if err := ctx.Err(); err != nil {
			return err
		}
		// The drain gates on actuals; seeding from the sweep budget makes
		// the workspace budget bound this phase's fetch work, and reading
		// it back carries the spend across conversations and days.
		target := targets[cid]
		conversationIDs = append(conversationIDs, target.convID)
		cc := &convScope{
			channelID: cid, title: target.title, convID: target.convID, sourceID: imp.sourceID,
			syncID: syncID, opts: imp.opts, cs: state.Conversations[cid],
			retention: target.retention, toRecipients: target.toRecipients, budgetUsed: budget.used,
		}
		if err := imp.drainPendingThreads(ctx, cc, sum); err != nil {
			return err
		}
		budget.used = cc.budgetUsed
	}
	return nil
}

// nextDayStart returns the start of the calendar day after day in loc,
// honoring the zone's historical DST rules: a transition day is 23 or 25
// hours long, and a day without a midnight starts at the clock change. This
// boundary is load-bearing for certification — search files messages by the
// zone's civil day (probed live), so a fixed-offset boundary could certify
// an hour the day's query never served.
func nextDayStart(day time.Time, loc *time.Location) time.Time {
	return dayStart(day.Year(), day.Month(), day.Day()+1, loc)
}

// dayStart returns the first instant of a calendar day in loc.
func dayStart(year int, month time.Month, day int, loc *time.Location) time.Time {
	start := time.Date(year, month, day, 0, 0, 0, 0, loc)
	// Where the clock skips midnight, time.Date can return an instant that is
	// still on the day before. The new day then starts at the clock change.
	if want := time.Date(year, month, day, 0, 0, 0, 0, time.UTC); start.Day() != want.Day() {
		if _, change := start.ZoneBounds(); !change.IsZero() {
			return change
		}
	}
	return start
}

// overlapFloor returns the boundary minus the lag margin: the instant from
// which queries and hit filters resume, re-covering replies the search
// index may not have served when the boundary was written.
func overlapFloor(boundary string) string {
	return tsFormat(tsTime(boundary).Add(-sweepLagMargin))
}

// tsFormat renders a UTC instant as a Slack ts string (microsecond fraction).
func tsFormat(t time.Time) string {
	return fmt.Sprintf("%d.%06d", t.Unix(), t.Nanosecond()/1000)
}

// minTS returns the earlier of two Slack ts strings.
func minTS(a, b string) string {
	if tsLess(b, a) {
		return b
	}
	return a
}

// tsMinusMicro returns the ts one microsecond earlier (Slack ts strings have
// microsecond resolution), for exclusive-bound arithmetic.
func tsMinusMicro(ts string) string {
	if !strings.Contains(ts, ".") {
		return ts
	}
	t := tsTime(ts).Add(-time.Microsecond)
	return tsFormat(t)
}
