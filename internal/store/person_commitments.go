package store

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/personfacts"
	"go.kenn.io/msgvault/internal/vector/preprocess"
)

// PersonCommitment is one cited promise and its mutable owner decision.
type PersonCommitment struct {
	ID              int64                       `json:"id"`
	PersonID        int64                       `json:"person_id"`
	TargetKey       string                      `json:"target_key"`
	AnchorMessageID int64                       `json:"anchor_message_id"`
	Direction       string                      `json:"direction"`
	Quote           string                      `json:"quote"`
	Start           int64                       `json:"quote_start"`
	End             int64                       `json:"quote_end"`
	Summary         string                      `json:"summary"`
	DueOn           *string                     `json:"due_on,omitempty"`
	PromisedAt      time.Time                   `json:"promised_at"`
	Freshness       personfacts.FreshnessStatus `json:"freshness"`
	State           string                      `json:"state"`
	SnoozedUntil    *time.Time                  `json:"snoozed_until,omitempty"`

	recordedAt time.Time
	bodySHA256 string
}

const commitmentColumns = `id, person_id, target_key, message_id, direction, quote, quote_start, quote_end, summary, due_on, promised_at, recorded_at, body_sha256, owner_state, snoozed_until`

func scanPersonCommitment(row scanner) (PersonCommitment, error) {
	var c PersonCommitment
	var dueOn sql.NullString
	var promisedAt, recordedAt requiredTimestamp
	var snooze nullableTimestamp
	err := row.Scan(
		&c.ID, &c.PersonID, &c.TargetKey, &c.AnchorMessageID, &c.Direction,
		&c.Quote, &c.Start, &c.End, &c.Summary, &dueOn,
		&promisedAt, &recordedAt, &c.bodySHA256, &c.State, &snooze,
	)
	if err != nil {
		return PersonCommitment{}, err
	}
	c.PromisedAt = promisedAt.Time.UTC()
	c.recordedAt = recordedAt.Time.UTC()
	if dueOn.Valid {
		c.DueOn = &dueOn.String
	}
	if snooze.Valid {
		t := snooze.Time.UTC()
		c.SnoozedUntil = &t
	}
	return c, nil
}

func sameCommitmentInstant(a, b time.Time) bool {
	return a.UTC().Truncate(time.Millisecond).Equal(b.UTC().Truncate(time.Millisecond))
}

func normalizedCommitmentWindow(window time.Duration) time.Duration {
	if window <= 0 {
		return peoplesweep.DefaultCommitmentWindow
	}
	return window
}

func commitmentWindowSeconds(window time.Duration) int64 {
	return int64(normalizedCommitmentWindow(window) / time.Second)
}

func normalizedCommitmentMaxBytes(maxBytes int) int {
	if maxBytes <= 0 {
		return peoplesweep.DefaultCommitmentMaxBytes
	}
	return maxBytes
}

func sortStaleCommitments(stale []PersonCommitment, today string) {
	slices.SortFunc(stale, func(a, b PersonCommitment) int {
		if aOver, bOver := a.DueOn != nil && *a.DueOn < today, b.DueOn != nil && *b.DueOn < today; aOver != bOver {
			if aOver {
				return -1
			}
			return 1
		}
		if order := a.PromisedAt.Compare(b.PromisedAt); order != 0 {
			return order
		}
		return cmp.Compare(a.ID, b.ID)
	})
}

// ListPersonCommitmentsContext returns open (and expired-snoozed) cited promises
// ordered fresh before stale, overdue first within each group, then oldest first.
// Hidden and excluded-policy rows are filtered in SQL, owner identities are
// loaded once, and scanning stops as soon as limit fresh promises (or enough
// ordered age-stale rows to fill the remaining slots) are found.
func (s *Store) ListPersonCommitmentsContext(ctx context.Context, personID int64, now time.Time, window time.Duration, limit int) ([]PersonCommitment, error) {
	if personID < 0 || limit < 1 {
		return nil, ErrInvalidActivityRequest
	}
	window = normalizedCommitmentWindow(window)
	owners, err := s.loopOwnerIdentities(ctx)
	if err != nil {
		return nil, err
	}
	nowParam := s.dialect.TimestampParam(now)
	freshCutoff := s.dialect.TimestampParam(now.Add(-window))
	today := now.Format(time.DateOnly)

	const pcColumns = `pc.id, pc.person_id, pc.target_key, pc.message_id, pc.direction, pc.quote, pc.quote_start, pc.quote_end, pc.summary, pc.due_on, pc.promised_at, pc.recorded_at, pc.body_sha256, pc.owner_state, pc.snoozed_until`
	bucketExpr := `CASE WHEN ` + s.loopTimeKey("pc.promised_at") + ` > ` + s.loopTimeKey("?") +
		` AND ` + s.loopTimeKey("pc.promised_at") + ` <= ` + s.loopTimeKey("?") + ` THEN 0 ELSE 1 END`
	where := `(pc.owner_state = 'open' OR (pc.owner_state = 'snoozed' AND ` + s.loopTimeKey("pc.snoozed_until") + ` <= ` + s.loopTimeKey("?") + `))` +
		` AND c.conversation_type IN ('email_thread', 'direct_chat')` +
		` AND (msg.list_id IS NULL OR msg.list_id = '')` +
		` AND ` + FullMessageWhere("msg") +
		` AND ` + s.loopLiveMessageSQL("msg", "s")
	baseArgs := []any{freshCutoff, nowParam, nowParam}
	if personID > 0 {
		where += ` AND pc.person_id = ?`
		baseArgs = append(baseArgs, personID)
	}
	orderBy := `freshness_bucket, ` +
		`CASE WHEN pc.due_on IS NOT NULL AND pc.due_on < ? THEN 0 ELSE 1 END, ` +
		s.loopTimeKey("pc.promised_at") + ` ASC, pc.id ASC`
	query := `SELECT ` + pcColumns + `, ` + bucketExpr + ` AS freshness_bucket
		FROM person_commitments pc
		JOIN messages msg ON msg.id = pc.message_id
		JOIN conversations c ON c.id = msg.conversation_id
		JOIN sources s ON s.id = msg.source_id
		WHERE ` + where + ` ORDER BY ` + orderBy + ` LIMIT ? OFFSET ?`

	type commitmentPageRow struct {
		commitment  PersonCommitment
		staleBucket bool
	}
	pageSize := max(limit, 32)
	fresh := make([]PersonCommitment, 0, limit)
	var stale []PersonCommitment
	bucket1Stale := 0
	for offset, done := 0, false; !done && len(fresh) < limit; offset += pageSize {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		args := make([]any, 0, len(baseArgs)+3)
		args = append(args, baseArgs...)
		args = append(args, today, pageSize, offset)
		rows, err := s.db.QueryContext(ctx, s.Rebind(query), args...)
		if err != nil {
			return nil, err
		}
		var page []commitmentPageRow
		for rows.Next() {
			var c PersonCommitment
			var dueOn sql.NullString
			var promisedAt, recordedAt requiredTimestamp
			var snooze nullableTimestamp
			var bucket int
			if scanErr := rows.Scan(
				&c.ID, &c.PersonID, &c.TargetKey, &c.AnchorMessageID, &c.Direction,
				&c.Quote, &c.Start, &c.End, &c.Summary, &dueOn,
				&promisedAt, &recordedAt, &c.bodySHA256, &c.State, &snooze, &bucket,
			); scanErr != nil {
				_ = rows.Close()
				return nil, scanErr
			}
			c.PromisedAt = promisedAt.Time.UTC()
			c.recordedAt = recordedAt.Time.UTC()
			if dueOn.Valid {
				c.DueOn = &dueOn.String
			}
			if snooze.Valid {
				t := snooze.Time.UTC()
				c.SnoozedUntil = &t
			}
			page = append(page, commitmentPageRow{commitment: c, staleBucket: bucket != 0})
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return nil, err
		}
		for _, candidate := range page {
			c, ok, err := s.hydrateCommitment(ctx, candidate.commitment, now, window, owners)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
			if c.Freshness == personfacts.StatusFresh {
				fresh = append(fresh, c)
				if len(fresh) >= limit {
					done = true
					break
				}
			} else {
				stale = append(stale, c)
				if candidate.staleBucket {
					bucket1Stale++
					if bucket1Stale >= limit-len(fresh) {
						done = true
						break
					}
				}
			}
		}
		if len(stale) > limit {
			sortStaleCommitments(stale, today)
			stale = stale[:limit]
		}
		if len(page) < pageSize {
			break
		}
	}
	if len(fresh) >= limit {
		return fresh[:limit], nil
	}
	sortStaleCommitments(stale, today)
	need := min(len(stale), limit-len(fresh))
	return append(fresh, stale[:need]...), nil
}

func (s *Store) hydrateCommitment(ctx context.Context, c PersonCommitment, now time.Time, window time.Duration, owners loopOwners) (PersonCommitment, bool, error) {
	source, live, err := s.loadCommitmentSource(ctx, c.PersonID, c.AnchorMessageID, false, now, owners)
	if err != nil || !live || source.Direction != c.Direction || !sameCommitmentInstant(source.RecordedTime, c.recordedAt) {
		return c, false, err
	}
	c.Freshness = commitmentFreshness(source, c, now, window)
	if c.State == LoopStateSnoozed && c.SnoozedUntil != nil && !c.SnoozedUntil.After(now) {
		c.State, c.SnoozedUntil = LoopStateOpen, nil
	}
	return c, true, nil
}

func commitmentFreshness(source peoplesweep.CommitmentSource, c PersonCommitment, now time.Time, window time.Duration) personfacts.FreshnessStatus {
	if source.ContentSHA256 != c.bodySHA256 || !sameCommitmentInstant(source.EventTime, c.PromisedAt) || !source.MatchesQuote(c.Quote, c.Start, c.End) {
		return personfacts.StatusStale
	}
	if c.PromisedAt.After(now) || now.Sub(c.PromisedAt) >= normalizedCommitmentWindow(window) {
		return personfacts.StatusStale
	}
	return personfacts.StatusFresh
}

// DecidePersonCommitmentContext updates a visible commitment's owner decision.
func (s *Store) DecidePersonCommitmentContext(ctx context.Context, id int64, state string, until *time.Time, now time.Time) (PersonCommitment, error) {
	if id <= 0 || (state != LoopStateDone && state != LoopStateSnoozed && state != LoopStateOpen) ||
		(state == LoopStateSnoozed && (until == nil || !until.After(now))) ||
		(state != LoopStateSnoozed && until != nil) {
		return PersonCommitment{}, ErrInvalidActivityRequest
	}
	candidate, err := scanPersonCommitment(s.db.QueryRowContext(ctx, s.Rebind(`SELECT `+commitmentColumns+` FROM person_commitments WHERE id = ?`), id))
	if err != nil {
		return PersonCommitment{}, err
	}
	owners, err := s.loopOwnerIdentities(ctx)
	if err != nil {
		return PersonCommitment{}, err
	}
	current, visible, err := s.hydrateCommitment(ctx, candidate, now, peoplesweep.DefaultCommitmentWindow, owners)
	if err != nil {
		return PersonCommitment{}, err
	}
	if !visible {
		return PersonCommitment{}, sql.ErrNoRows
	}
	var deadline any
	if until != nil {
		deadline = s.dialect.TimestampParam(*until)
	}
	var updated PersonCommitment
	err = s.withTxContext(ctx, func(tx *loggedTx) error {
		if err := s.lockSyncMaintenanceGate(ctx, tx); err != nil {
			return err
		}
		var err error
		updated, err = scanPersonCommitment(tx.QueryRowContext(ctx,
			`UPDATE person_commitments SET owner_state = ?, snoozed_until = ? WHERE id = ? RETURNING `+commitmentColumns,
			state, deadline, id))
		return err
	})
	if err != nil {
		return PersonCommitment{}, err
	}
	current.State, current.SnoozedUntil = updated.State, updated.SnoozedUntil
	return current, nil
}

func commitmentDateRangeWidened(saved, current string) bool {
	if saved == current {
		return false
	}
	savedSince, savedUntil, ok := strings.Cut(saved, "|")
	if !ok || savedSince == "" {
		return true
	}
	curSince, curUntil, _ := strings.Cut(current, "|")
	if curSince < savedSince {
		return true
	}
	return savedUntil != "" && (curUntil == "" || curUntil > savedUntil)
}

func commitmentScopeWidened(savedRange, currentRange string, savedWindowSec, currentWindowSec int64, savedMaxBytes, currentMaxBytes int) bool {
	return commitmentDateRangeWidened(savedRange, currentRange) ||
		(currentWindowSec > 0 && savedWindowSec < currentWindowSec) ||
		(currentMaxBytes > 0 && savedMaxBytes < currentMaxBytes)
}

// PersonCommitmentsDue reports whether personID needs a commitment discovery pass.
func (s *Store) PersonCommitmentsDue(ctx context.Context, personID int64, now time.Time, interval, window time.Duration, maxBytes int, sourceDateRange string) (bool, error) {
	var seq, backfill, savedWindowSec int64
	var savedMaxBytes int
	var processedAt requiredTimestamp
	var savedRange string
	err := s.db.QueryRowContext(ctx, s.Rebind(`SELECT through_sequence, processed_at, backfill_message_id, source_date_range, window_seconds, max_bytes
		FROM person_commitment_frontiers WHERE person_id = ?`), personID).Scan(&seq, &processedAt, &backfill, &savedRange, &savedWindowSec, &savedMaxBytes)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if backfill != -1 || commitmentScopeWidened(savedRange, sourceDateRange, savedWindowSec, commitmentWindowSeconds(window), savedMaxBytes, normalizedCommitmentMaxBytes(maxBytes)) {
		return true, nil
	}
	if processedAt.Time.Add(interval).After(now) {
		return false, nil
	}
	var hasChanges bool
	err = s.db.QueryRowContext(ctx, s.Rebind(`SELECT EXISTS (SELECT 1 FROM person_sweep_changes
		WHERE person_id = ? AND source_lane = ? AND sequence > ?)`),
		personID, peoplesweep.SourceConversationText, seq).Scan(&hasChanges)
	return hasChanges, err
}

// LoadPersonCommitmentWindow collects eligible direct-conversation messages for
// commitment extraction within the configured window and byte/item limits.
func (s *Store) LoadPersonCommitmentWindow(ctx context.Context, personID int64, profile peoplesweep.ProviderProfile, cfg peoplesweep.CommitmentConfig, now time.Time) (peoplesweep.CommitmentWindow, error) {
	cfg.Window = normalizedCommitmentWindow(cfg.Window)
	cfg.MaxBytes = normalizedCommitmentMaxBytes(cfg.MaxBytes)
	dateRange := profile.SourceSince + "|" + profile.SourceUntil
	window := peoplesweep.CommitmentWindow{
		PersonID:        personID,
		Now:             now,
		Timezone:        cfg.Timezone,
		Sources:         []peoplesweep.CommitmentSource{},
		SourceDateRange: dateRange,
		Window:          cfg.Window,
		MaxBytes:        cfg.MaxBytes,
	}
	if !profile.AllowSensitive || !slices.Contains(profile.AllowedSources, peoplesweep.SourceConversationText) {
		return window, nil
	}
	through, err := s.LatestPersonSweepChangeSequence(ctx)
	if err != nil {
		return window, err
	}
	var previous, savedWindowSec int64
	var savedMaxBytes int
	var savedRange string
	err = s.db.QueryRowContext(ctx, s.Rebind(`SELECT through_sequence, backfill_message_id, source_date_range, window_seconds, max_bytes, frontier_version
		FROM person_commitment_frontiers WHERE person_id = ?`), personID).
		Scan(&previous, &window.BackfillMessageID, &savedRange, &savedWindowSec, &savedMaxBytes, &window.FrontierVersion)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return window, err
	}
	if err == nil && commitmentScopeWidened(savedRange, dateRange, savedWindowSec, commitmentWindowSeconds(cfg.Window), savedMaxBytes, cfg.MaxBytes) {
		window.BackfillMessageID = 0
	}
	window.SnapshotSequence, window.ThroughSequence = through, through
	inProfile := func(at time.Time) bool {
		day := at.UTC().Format(time.DateOnly)
		return day >= profile.SourceSince && (profile.SourceUntil == "" || day <= profile.SourceUntil)
	}
	owners, err := s.loopOwnerIdentities(ctx)
	if err != nil {
		return window, err
	}
	err = s.loadCommitmentSources(ctx, &window, cfg, previous, inProfile, owners)
	return window, err
}

func (s *Store) loadCommitmentSources(ctx context.Context, window *peoplesweep.CommitmentWindow, cfg peoplesweep.CommitmentConfig, previous int64, inProfile func(time.Time) bool, owners loopOwners) error {
	seen := make(map[int64]bool)
	used := 0
	add := func(source peoplesweep.CommitmentSource) (bool, error) {
		if len(window.Sources) >= cfg.MaxItems {
			return false, nil
		}
		sourceBytes, err := peoplesweep.CommitmentSourceBytes(source.Text)
		if err != nil {
			return false, err
		}
		if sourceBytes > cfg.MaxBytes {
			// Skip oversized individual message so scanning keeps advancing.
			seen[source.MessageID] = true
			return true, nil
		}
		if len(window.Sources) > 0 && used+sourceBytes > cfg.MaxBytes {
			return false, nil
		}
		window.Sources = append(window.Sources, source)
		fits, err := peoplesweep.CommitmentInputFits(*window)
		if err != nil || !fits {
			window.Sources = window.Sources[:len(window.Sources)-1]
			if err != nil {
				return false, err
			}
			if len(window.Sources) == 0 {
				// Message doesn't fit even alone: skip it so scanning advances.
				seen[source.MessageID] = true
				return true, nil
			}
			return false, nil
		}
		seen[source.MessageID] = true
		used += sourceBytes
		return true, nil
	}

	changes, pageEnd, hitLimit, err := s.scanCommitmentChanges(ctx, window.PersonID, previous, window.SnapshotSequence, maxPersonSweepChangeScan)
	if err != nil {
		return err
	}
	if hitLimit {
		window.ThroughSequence = min(window.SnapshotSequence, pageEnd)
	}
	cutoff := window.Now.Add(-cfg.Window)
	for _, change := range changes {
		if change.Sequence > window.ThroughSequence {
			break
		}
		if change.SourceLane != peoplesweep.SourceConversationText || change.MessageID == 0 || seen[change.MessageID] {
			continue
		}
		source, ok, err := s.loadCommitmentSource(ctx, window.PersonID, change.MessageID, true, window.Now, owners)
		if err != nil {
			return err
		}
		if !ok || !inProfile(source.EventTime) || !commitmentInWindow(source, !change.RecordedAt.Before(cutoff), cutoff) {
			continue
		}
		added, err := add(source)
		if err != nil {
			return err
		}
		if !added {
			window.ThroughSequence = change.Sequence - 1
			return nil
		}
	}
	if window.ThroughSequence < window.SnapshotSequence || window.BackfillMessageID < 0 {
		return nil
	}
	const backfillPage = 256
	ids, err := s.commitmentBackfillMessages(ctx, window.PersonID, window.BackfillMessageID, cutoff, backfillPage)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if !seen[id] {
			source, ok, err := s.loadCommitmentSource(ctx, window.PersonID, id, true, window.Now, owners)
			if err != nil {
				return err
			}
			if ok && inProfile(source.EventTime) {
				added, err := add(source)
				if err != nil || !added {
					return err
				}
			}
		}
		window.BackfillMessageID = id
	}
	if len(ids) < backfillPage {
		window.BackfillMessageID = -1
	}
	return nil
}

// scanCommitmentChanges reads one bounded raw page of change-journal rows and
// deduplicates messages within that page, returning the raw page high water and
// whether the page hit limit so superseded rows never mask later changes.
func (s *Store) scanCommitmentChanges(ctx context.Context, personID, previous, through int64, limit int) ([]peoplesweep.ArchiveChange, int64, bool, error) {
	rows, err := s.db.QueryContext(ctx, s.Rebind(`SELECT sequence, source_lane, COALESCE(message_id, 0), recorded_at
		FROM person_sweep_changes
		WHERE person_id = ? AND sequence > ? AND sequence <= ?
		ORDER BY sequence LIMIT ?`), personID, previous, through, limit)
	if err != nil {
		return nil, 0, false, err
	}
	defer func() { _ = rows.Close() }()
	var raw []peoplesweep.ArchiveChange
	for rows.Next() {
		var c peoplesweep.ArchiveChange
		var lane string
		var recorded requiredTimestamp
		if err := rows.Scan(&c.Sequence, &lane, &c.MessageID, &recorded); err != nil {
			return nil, 0, false, err
		}
		c.SourceLane = peoplesweep.SourceClass(lane)
		c.RecordedAt = recorded.Time.UTC()
		raw = append(raw, c)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, false, err
	}
	if len(raw) == 0 {
		return nil, previous, false, nil
	}
	pageEnd := raw[len(raw)-1].Sequence
	hitLimit := len(raw) == limit
	type dedupKey struct {
		lane      peoplesweep.SourceClass
		messageID int64
	}
	latest := make(map[dedupKey]int64, len(raw))
	for _, c := range raw {
		if c.MessageID != 0 {
			latest[dedupKey{lane: c.SourceLane, messageID: c.MessageID}] = c.Sequence
		}
	}
	changes := make([]peoplesweep.ArchiveChange, 0, len(raw))
	for _, c := range raw {
		if c.MessageID == 0 || latest[dedupKey{lane: c.SourceLane, messageID: c.MessageID}] == c.Sequence {
			changes = append(changes, c)
		}
	}
	return changes, pageEnd, hitLimit, nil
}

func (s *Store) commitmentBackfillMessages(ctx context.Context, personID, after int64, cutoff time.Time, limit int) ([]int64, error) {
	scoped, args := s.loopConversationQuery(LoopQuery{PersonID: personID})
	at := s.dialect.TimestampParam(cutoff)
	args = append(args, after, at, at, limit)
	query := `WITH scoped AS (` + scoped + `)
		SELECT m.id FROM messages m JOIN scoped c ON c.conversation_id = m.conversation_id
		JOIN sources src ON src.id = m.source_id
		WHERE m.id > ? AND ` + s.loopLiveMessageSQL("m", "src") + `
		AND (` + s.loopTimeKey("m.sent_at") + ` >= ` + s.loopTimeKey("?") + `
			OR ` + s.loopTimeKey("m.archived_at") + ` >= ` + s.loopTimeKey("?") + `)
		ORDER BY m.id LIMIT ?`
	rows, err := s.db.QueryContext(ctx, s.Rebind(query), args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	return scanInt64Rows(rows)
}

func commitmentInWindow(source peoplesweep.CommitmentSource, journalRecent bool, cutoff time.Time) bool {
	return journalRecent || !source.EventTime.Before(cutoff) || !source.RecordedTime.Before(cutoff)
}

func (s *Store) loadCommitmentSource(ctx context.Context, personID, messageID int64, requireAuthoredText bool, now time.Time, owners loopOwners) (peoplesweep.CommitmentSource, bool, error) {
	var convID int64
	var convType string
	var recorded requiredTimestamp
	var room conversationPolicyActivityRoom
	err := s.db.QueryRowContext(ctx, s.Rebind(`SELECT msg.conversation_id, c.conversation_type, msg.archived_at,
			c.source_id, s.source_type, s.identifier, COALESCE(c.source_conversation_id, ''),
			COALESCE(CAST(c.metadata AS TEXT), ''), COALESCE(srf.failure, '')
		FROM messages msg
		JOIN conversations c ON c.id = msg.conversation_id
		JOIN sources s ON s.id = msg.source_id
		LEFT JOIN source_messaging_route_failures srf ON srf.source_id = c.source_id
		WHERE msg.id = ? AND c.conversation_type IN ('email_thread', 'direct_chat')
			AND (msg.list_id IS NULL OR msg.list_id = '')
			AND `+FullMessageWhere("msg")+`
			AND `+s.loopLiveMessageSQL("msg", "s")), messageID).Scan(
		&convID, &convType, &recorded,
		&room.sourceID, &room.sourceType, &room.identifier, &room.providerID, &room.metadata, &room.failure,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return peoplesweep.CommitmentSource{}, false, nil
	}
	if err != nil {
		return peoplesweep.CommitmentSource{}, false, err
	}
	room.id, room.conversationType = convID, convType
	if _, ownerSelf := owners.persons[personID]; ownerSelf {
		return peoplesweep.CommitmentSource{}, false, nil
	}
	roomSelf := roomSelfProofIDs(room, now)
	if len(roomSelf) > 0 {
		marks, binds := sortedIDPlaceholders(roomSelf)
		args := append([]any{personID}, binds...)
		var selfPerson bool
		if err := s.db.QueryRowContext(ctx, s.Rebind(`SELECT EXISTS(SELECT 1 FROM person_participants
			WHERE person_id = ? AND participant_id IN (`+marks+`))`), args...).Scan(&selfPerson); err != nil {
			return peoplesweep.CommitmentSource{}, false, err
		}
		if selfPerson {
			return peoplesweep.CommitmentSource{}, false, nil
		}
	}
	msgs, err := s.loopMessages(ctx, []int64{messageID}, owners)
	if err != nil || len(msgs) != 1 {
		return peoplesweep.CommitmentSource{}, false, err
	}
	m := msgs[0]
	isOwner := func(participantID, pID int64) bool {
		if _, ok := owners.participants[participantID]; participantID != 0 && ok {
			return true
		}
		if _, ok := owners.persons[pID]; pID != 0 && ok {
			return true
		}
		if participantID != 0 && slices.Contains(roomSelf, participantID) {
			return true
		}
		if m.Sender.IsOwner && ((m.Sender.ParticipantID != 0 && participantID == m.Sender.ParticipantID) ||
			(m.Sender.PersonID != 0 && pID == m.Sender.PersonID)) {
			return true
		}
		for _, r := range m.Recipients {
			if r.IsOwner && ((r.ParticipantID != 0 && participantID == r.ParticipantID) ||
				(r.PersonID != 0 && pID == r.PersonID)) {
				return true
			}
		}
		return false
	}
	if isOwner(0, personID) {
		return peoplesweep.CommitmentSource{}, false, nil
	}
	senderIsOwner := m.Sender.IsOwner || isOwner(m.Sender.ParticipantID, m.Sender.PersonID) ||
		(convType == string(MessageExportConversationDirectChat) && m.Direction == DirectionOutbound && m.Sender.ParticipantID == 0)
	var direction string
	switch {
	case senderIsOwner:
		direction = peoplesweep.CommitmentOwedBy
	case m.Sender.PersonID == personID:
		direction = peoplesweep.CommitmentOwedTo
	default:
		return peoplesweep.CommitmentSource{}, false, nil
	}
	hasOwner, hasPerson := senderIsOwner, m.Sender.PersonID == personID
	for _, recipient := range m.Recipients {
		if recipient.Type == "mention" {
			continue
		}
		if recipient.IsOwner || isOwner(recipient.ParticipantID, recipient.PersonID) {
			hasOwner = true
		} else if recipient.PersonID == personID {
			hasPerson = true
		} else if recipient.Type == "to" || convType == string(MessageExportConversationDirectChat) {
			return peoplesweep.CommitmentSource{}, false, nil
		}
	}
	if convType == string(MessageExportConversationDirectChat) {
		hasOwner, hasPerson, err = s.commitmentChatMembers(ctx, convID, personID, hasOwner, hasPerson, isOwner)
		if err != nil {
			return peoplesweep.CommitmentSource{}, false, err
		}
	}
	if !hasOwner || !hasPerson {
		return peoplesweep.CommitmentSource{}, false, nil
	}
	if convType == "email_thread" {
		allowed, err := s.commitmentEmailAuthorsAllowed(ctx, m.ID, personID, isOwner)
		if err != nil || !allowed {
			return peoplesweep.CommitmentSource{}, false, err
		}
		authored, err := s.commitmentEmailAuthored(ctx, m.ID, direction)
		if err != nil || !authored {
			return peoplesweep.CommitmentSource{}, false, err
		}
		signals, _, unreadable, err := s.LoopOriginalEvidenceContext(ctx, m.ID)
		if err != nil {
			return peoplesweep.CommitmentSource{}, false, err
		}
		if unreadable || signals.AutoSubmitted || signals.PrecedenceBulk || signals.ListID || signals.ListUnsubscribe || signals.CalendarPart || signals.ReplyToNoReply {
			return peoplesweep.CommitmentSource{}, false, nil
		}
	}
	body, err := s.GetMessageBodyText(ctx, m.ID)
	if err != nil {
		return peoplesweep.CommitmentSource{}, false, err
	}
	digest := sha256.Sum256([]byte(body))
	hash := hex.EncodeToString(digest[:])
	if strings.TrimSpace(body) == "" {
		if requireAuthoredText {
			return peoplesweep.CommitmentSource{}, false, nil
		}
		return peoplesweep.CommitmentSource{
			ID: fmt.Sprintf("m%d", m.ID), MessageID: m.ID, Direction: direction,
			EventTime: m.OccurredAt.UTC(), RecordedTime: recorded.Time.UTC(), ContentSHA256: hash,
		}, true, nil
	}
	runes := []rune(body)
	if convType == "email_thread" {
		runes = commitmentEmailRunes(body)
	}
	first := 0
	for first < len(runes) && (runes[first] == peoplesweep.CommitmentQuoteMask || unicode.IsSpace(runes[first])) {
		first++
	}
	if first == len(runes) {
		if requireAuthoredText {
			return peoplesweep.CommitmentSource{}, false, nil
		}
		return peoplesweep.CommitmentSource{
			ID: fmt.Sprintf("m%d", m.ID), MessageID: m.ID, Direction: direction,
			EventTime: m.OccurredAt.UTC(), RecordedTime: recorded.Time.UTC(), ContentSHA256: hash,
		}, true, nil
	}
	last := len(runes)
	for last > first && (runes[last-1] == peoplesweep.CommitmentQuoteMask || unicode.IsSpace(runes[last-1])) {
		last--
	}
	return peoplesweep.CommitmentSource{
		ID:            fmt.Sprintf("m%d", m.ID),
		MessageID:     m.ID,
		Direction:     direction,
		Text:          string(runes[first:last]),
		Start:         int64(first),
		EventTime:     m.OccurredAt.UTC(),
		RecordedTime:  recorded.Time.UTC(),
		ContentSHA256: hash,
	}, true, nil
}

// commitmentEmailAuthoredSQL matches messages with retained IMAP Sent origin or
// a provider Sent folder / Gmail SENT label (including labels transferred from
// another source during duplicate merges).
func (s *Store) commitmentEmailAuthoredSQL() string {
	return `SELECT EXISTS (SELECT 1 FROM messages m
		JOIN sources src ON src.id = m.source_id
		WHERE m.id = ? AND (` + sentConfirmedSQL(s.dialect, "", "m", "src") + `
			OR EXISTS (SELECT 1 FROM message_labels ml
				JOIN labels l ON l.id = ml.label_id
				JOIN sources lsrc ON lsrc.id = l.source_id
				WHERE ml.message_id = m.id
				  AND (` + sentFolderLabelSQL("l") + ` OR ` + sentGmailLabelSQL("l", "lsrc") + `))))`
}

// commitmentEmailAuthored confirms owner authorship via retained IMAP Sent
// origin, provider Sent folder, or Gmail SENT label. Promises owed to the owner
// never pass on email because From headers can be forged.
func (s *Store) commitmentEmailAuthored(ctx context.Context, messageID int64, direction string) (bool, error) {
	if direction != peoplesweep.CommitmentOwedBy {
		return false, nil
	}
	var sent bool
	err := s.db.QueryRowContext(ctx, s.Rebind(s.commitmentEmailAuthoredSQL()), messageID).Scan(&sent)
	return sent, err
}

func (s *Store) commitmentEmailAuthorsAllowed(ctx context.Context, messageID, personID int64, isOwner func(participantID, personID int64) bool) (bool, error) {
	rows, err := s.db.QueryContext(ctx, s.Rebind(`SELECT mr.participant_id, pp.person_id
		FROM message_recipients mr
		LEFT JOIN person_participants pp ON pp.participant_id = mr.participant_id
		WHERE mr.message_id = ? AND mr.recipient_type = 'from'`), messageID)
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var participantID int64
		var linked sql.NullInt64
		if err := rows.Scan(&participantID, &linked); err != nil {
			return false, err
		}
		if isOwner(participantID, linked.Int64) || (linked.Valid && linked.Int64 == personID) {
			continue
		}
		return false, nil
	}
	return true, rows.Err()
}

func commitmentEmailRunes(body string) []rune {
	masked := preprocess.MaskReplyQuotes(body)
	runes := make([]rune, 0, utf8.RuneCountInString(body))
	for offset, r := range body {
		_, width := utf8.DecodeRuneInString(body[offset:])
		if body[offset:offset+width] != masked[offset:offset+width] {
			r = peoplesweep.CommitmentQuoteMask
		}
		runes = append(runes, r)
	}
	return runes
}

func (s *Store) commitmentChatMembers(ctx context.Context, conversationID, personID int64, owner, person bool, isOwner func(participantID, personID int64) bool) (bool, bool, error) {
	rows, err := s.db.QueryContext(ctx, s.Rebind(`SELECT cp.participant_id, COALESCE(pp.person_id, 0)
		FROM conversation_participants cp LEFT JOIN person_participants pp ON pp.participant_id = cp.participant_id
		WHERE cp.conversation_id = ?`), conversationID)
	if err != nil {
		return false, false, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var participant, id int64
		if err := rows.Scan(&participant, &id); err != nil {
			return false, false, err
		}
		switch {
		case isOwner(participant, id):
			owner = true
		case id == personID:
			person = true
		default:
			return false, false, nil
		}
	}
	return owner, person, rows.Err()
}

// commitmentPrepareError fails only the optional commitment lane so ordinary
// extraction still commits and commitments retry on the next pass.
type commitmentPrepareError peoplesweep.FailureClass

func (f commitmentPrepareError) Error() string { return "commitment lane failed: " + string(f) }

const errCommitmentWindowChanged = commitmentPrepareError(peoplesweep.FailureArchiveGap)

type preparedCommitmentRow struct {
	promise peoplesweep.CommitmentPromise
	source  peoplesweep.CommitmentSource
}

type preparedCommitmentSweep struct {
	rows              []preparedCommitmentRow
	through           int64
	snapshot          int64
	backfillMessageID int64
}

func (s *Store) prepareCommitmentSweep(request peoplesweep.ApplyRequest) (*preparedCommitmentSweep, error) {
	result := request.Commitment
	window := result.Window
	prepared := &preparedCommitmentSweep{
		through:           window.ThroughSequence,
		snapshot:          window.SnapshotSequence,
		backfillMessageID: window.BackfillMessageID,
	}
	if len(window.Sources) == 0 {
		return prepared, nil
	}
	sources := make(map[string]peoplesweep.CommitmentSource, len(window.Sources))
	for _, source := range window.Sources {
		sources[source.ID] = source
	}
	for _, promise := range result.Output.Promises {
		source, ok := sources[promise.SourceID]
		if !ok || promise.Direction != source.Direction || !source.MatchesQuote(promise.Quote, promise.Start, promise.End) {
			return nil, errCommitmentWindowChanged
		}
		prepared.rows = append(prepared.rows, preparedCommitmentRow{promise: promise, source: source})
	}
	return prepared, nil
}

func (s *Store) commitmentWindowCurrentTx(ctx context.Context, tx *loggedTx, request peoplesweep.ApplyRequest, prepared *preparedCommitmentSweep) (bool, error) {
	var latest int64
	if err := tx.QueryRowContext(ctx, `SELECT sequence FROM person_sweep_change_clock WHERE singleton = TRUE`).Scan(&latest); err != nil || prepared.snapshot > latest {
		return false, err
	}
	var liveVersion int64
	err := tx.QueryRowContext(ctx, `SELECT frontier_version FROM person_commitment_frontiers WHERE person_id = ?`, request.Lease.PersonID).Scan(&liveVersion)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	if liveVersion != request.Commitment.Window.FrontierVersion {
		return false, nil
	}
	sources := request.Commitment.Window.Sources
	if len(sources) == 0 {
		return true, nil
	}
	ids := make([]int64, 0, len(sources))
	for _, source := range sources {
		ids = append(ids, source.MessageID)
	}
	marks, binds := sortedIDPlaceholders(ids)
	var changed bool
	args := append([]any{request.Lease.PersonID, prepared.snapshot, peoplesweep.SourceConversationText}, binds...)
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM person_sweep_changes
		WHERE person_id = ? AND sequence > ? AND source_lane = ?
		AND (message_id IS NULL OR message_id IN (`+marks+`)))`, args...).Scan(&changed); err != nil {
		return false, err
	}
	if changed {
		return false, nil
	}
	// Verify each cited source message is still live with the same archived_at
	// and body SHA-256 without re-parsing MIME.
	for _, source := range sources {
		var archived requiredTimestamp
		var deleted nullableTimestamp
		err := tx.QueryRowContext(ctx, `SELECT archived_at, deleted_at FROM messages WHERE id = ?`, source.MessageID).Scan(&archived, &deleted)
		if errors.Is(err, sql.ErrNoRows) || deleted.Valid {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if !sameCommitmentInstant(archived.Time, source.RecordedTime) {
			return false, nil
		}
		var bodyText sql.NullString
		err = tx.QueryRowContext(ctx, `SELECT body_text FROM message_bodies WHERE message_id = ?`, source.MessageID).Scan(&bodyText)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		digest := sha256.Sum256([]byte(bodyText.String))
		if hex.EncodeToString(digest[:]) != source.ContentSHA256 {
			return false, nil
		}
	}
	return true, nil
}

func (s *Store) applyCommitmentSweepTx(ctx context.Context, tx *loggedTx, request peoplesweep.ApplyRequest, prepared *preparedCommitmentSweep) (bool, error) {
	personID := request.Lease.PersonID
	windowSec := commitmentWindowSeconds(request.Commitment.Window.Window)
	if request.Commitment.Window.Window == 0 && request.Commitment.Config.Window > 0 {
		windowSec = commitmentWindowSeconds(request.Commitment.Config.Window)
	}
	maxBytes := request.Commitment.Window.MaxBytes
	if maxBytes <= 0 {
		maxBytes = normalizedCommitmentMaxBytes(request.Commitment.Config.MaxBytes)
	}
	expectedVersion := request.Commitment.Window.FrontierVersion
	completedAt := s.dialect.TimestampParam(request.CompletedAt)
	// Perform the version-checked frontier CAS before writing promises so a
	// concurrent direct-chat restart under PostgreSQL READ COMMITTED cannot be
	// overwritten after commitmentWindowCurrentTx returned.
	var res sql.Result
	var err error
	if expectedVersion == 0 {
		res, err = tx.ExecContext(ctx, `INSERT INTO person_commitment_frontiers
			(person_id, through_sequence, processed_at, backfill_message_id, source_date_range, window_seconds, max_bytes, frontier_version)
			VALUES (?, ?, ?, ?, ?, ?, ?, 0)
			ON CONFLICT (person_id) DO UPDATE SET
				through_sequence = excluded.through_sequence,
				processed_at = excluded.processed_at,
				backfill_message_id = excluded.backfill_message_id,
				source_date_range = excluded.source_date_range,
				window_seconds = excluded.window_seconds,
				max_bytes = excluded.max_bytes
			WHERE person_commitment_frontiers.frontier_version = 0`,
			personID, prepared.through, completedAt, prepared.backfillMessageID,
			request.Commitment.Window.SourceDateRange, windowSec, maxBytes)
	} else {
		res, err = tx.ExecContext(ctx, `UPDATE person_commitment_frontiers SET
			through_sequence = ?,
			processed_at = ?,
			backfill_message_id = ?,
			source_date_range = ?,
			window_seconds = ?,
			max_bytes = ?
			WHERE person_id = ? AND frontier_version = ?`,
			prepared.through, completedAt, prepared.backfillMessageID,
			request.Commitment.Window.SourceDateRange, windowSec, maxBytes,
			personID, expectedVersion)
	}
	if err != nil {
		return false, fmt.Errorf("upsert person commitment frontier: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("check person commitment frontier update: %w", err)
	}
	if affected == 0 {
		return false, nil
	}
	for _, row := range prepared.rows {
		var due any
		if row.promise.DueOn != nil {
			due = *row.promise.DueOn
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO person_commitments
			(person_id, target_key, message_id, direction, quote, quote_start, quote_end, summary, due_on, promised_at, recorded_at, body_sha256)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (person_id, target_key) DO UPDATE SET
				message_id = excluded.message_id,
				direction = excluded.direction,
				quote = excluded.quote,
				quote_start = excluded.quote_start,
				quote_end = excluded.quote_end,
				summary = excluded.summary,
				due_on = excluded.due_on,
				promised_at = excluded.promised_at,
				recorded_at = excluded.recorded_at,
				body_sha256 = excluded.body_sha256`,
			personID, row.promise.TargetKey, row.source.MessageID, row.promise.Direction,
			row.promise.Quote, row.promise.Start, row.promise.End, row.promise.Summary, due,
			s.dialect.TimestampParam(row.source.EventTime), s.dialect.TimestampParam(row.source.RecordedTime),
			row.source.ContentSHA256); err != nil {
			return false, fmt.Errorf("upsert person commitment: %w", err)
		}
	}
	return true, nil
}

// resetCommitmentBackfillForDirectChatsTx filters conversationIDs to direct_chat
// rooms before resetting commitment backfills for their tracked contacts.
func (s *Store) resetCommitmentBackfillForDirectChatsTx(ctx context.Context, tx *loggedTx, conversationIDs []int64) error {
	if len(conversationIDs) == 0 {
		return nil
	}
	var anyTracked bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM person_tracking)`).Scan(&anyTracked); err != nil || !anyTracked {
		return err
	}
	var directIDs []int64
	if err := queryInChunksContext(ctx, tx, conversationIDs, []any{string(MessageExportConversationDirectChat)},
		`SELECT id FROM conversations WHERE conversation_type = ? AND id IN (%s) ORDER BY id`,
		func(rows *loggedRows) error {
			var id int64
			if err := rows.Scan(&id); err != nil {
				return err
			}
			directIDs = append(directIDs, id)
			return nil
		}); err != nil {
		return fmt.Errorf("find direct chats for commitment backfill reset: %w", err)
	}
	return s.resetCommitmentBackfillForConversationsTx(ctx, tx, directIDs)
}

// resetCommitmentBackfillForSourceDirectChatsTx restarts commitment backfills
// for tracked people with direct_chat conversations belonging to sourceID.
func (s *Store) resetCommitmentBackfillForSourceDirectChatsTx(ctx context.Context, tx *loggedTx, sourceID int64) error {
	var anyTracked bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM person_tracking)`).Scan(&anyTracked); err != nil || !anyTracked {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT id FROM conversations WHERE source_id = ? AND conversation_type = ? ORDER BY id`,
		sourceID, string(MessageExportConversationDirectChat))
	if err != nil {
		return fmt.Errorf("find source direct chats for commitment backfill reset: %w", err)
	}
	directIDs, err := scanInt64Rows(rows)
	_ = rows.Close()
	if err != nil {
		return err
	}
	return s.resetCommitmentBackfillForConversationsTx(ctx, tx, directIDs)
}

// resetCommitmentBackfillForConversationsTx restarts completed or in-progress
// commitment history scans only for tracked people linked to conversationIDs,
// bumping frontier_version so an in-flight scan cannot overwrite the restart.
func (s *Store) resetCommitmentBackfillForConversationsTx(ctx context.Context, tx *loggedTx, conversationIDs []int64) error {
	if len(conversationIDs) == 0 {
		return nil
	}
	var anyTracked bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM person_tracking)`).Scan(&anyTracked); err != nil || !anyTracked {
		return err
	}
	personSet := make(map[int64]struct{})
	scanPerson := func(rows *loggedRows) error {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return err
		}
		personSet[id] = struct{}{}
		return nil
	}
	for _, query := range []string{
		`SELECT pp.person_id FROM conversation_participants cp
			JOIN person_participants pp ON pp.participant_id = cp.participant_id
			JOIN person_tracking pt ON pt.person_id = pp.person_id
			WHERE cp.conversation_id IN (%s) GROUP BY pp.person_id`,
		`SELECT pp.person_id FROM messages m
			JOIN person_participants pp ON pp.participant_id = m.sender_id
			JOIN person_tracking pt ON pt.person_id = pp.person_id
			WHERE m.conversation_id IN (%s) GROUP BY pp.person_id`,
		`SELECT pp.person_id FROM messages m
			JOIN message_recipients mr ON mr.message_id = m.id
			JOIN person_participants pp ON pp.participant_id = mr.participant_id
			JOIN person_tracking pt ON pt.person_id = pp.person_id
			WHERE m.conversation_id IN (%s) AND mr.recipient_type <> 'mention' GROUP BY pp.person_id`,
	} {
		if err := queryInChunksContext(ctx, tx, conversationIDs, nil, query, scanPerson); err != nil {
			return fmt.Errorf("find people for commitment backfill reset: %w", err)
		}
	}
	if len(personSet) == 0 {
		return nil
	}
	personIDs := slices.Collect(maps.Keys(personSet))
	slices.Sort(personIDs)
	epoch := s.dialect.TimestampParam(time.Unix(0, 0).UTC())
	for chunk := range slices.Chunk(personIDs, identityConfirmationChunkSize) {
		marks, binds := sortedIDPlaceholders(chunk)
		args := append([]any{epoch}, binds...)
		if _, err := tx.ExecContext(ctx, `INSERT INTO person_commitment_frontiers
			(person_id, through_sequence, processed_at, backfill_message_id, source_date_range, window_seconds, frontier_version)
			SELECT pt.person_id, 0, ?, 0, '', 0, 1
			FROM person_tracking pt
			WHERE pt.person_id IN (`+marks+`)
			ON CONFLICT (person_id) DO UPDATE SET
				backfill_message_id = 0,
				frontier_version = person_commitment_frontiers.frontier_version + 1`, args...); err != nil {
			return fmt.Errorf("reset commitment backfill frontiers: %w", err)
		}
	}
	return nil
}

// resetCommitmentBackfillForParticipantsTx restarts commitment history scans
// only for tracked people who share a conversation with participantIDs.
func (s *Store) resetCommitmentBackfillForParticipantsTx(ctx context.Context, tx *loggedTx, participantIDs []int64) error {
	if len(participantIDs) == 0 {
		return nil
	}
	var anyTracked bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM person_tracking)`).Scan(&anyTracked); err != nil || !anyTracked {
		return err
	}
	convSet := make(map[int64]struct{})
	scanConv := func(rows *loggedRows) error {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return err
		}
		convSet[id] = struct{}{}
		return nil
	}
	for _, query := range []string{
		`SELECT conversation_id FROM messages WHERE conversation_id IS NOT NULL AND sender_id IN (%s) GROUP BY conversation_id`,
		`SELECT m.conversation_id FROM message_recipients mr
			JOIN messages m ON m.id = mr.message_id
			WHERE m.conversation_id IS NOT NULL AND mr.participant_id IN (%s) GROUP BY m.conversation_id`,
		`SELECT conversation_id FROM conversation_participants WHERE participant_id IN (%s) GROUP BY conversation_id`,
	} {
		if err := queryInChunksContext(ctx, tx, participantIDs, nil, query, scanConv); err != nil {
			return fmt.Errorf("find conversations for owner commitment reset: %w", err)
		}
	}
	if len(convSet) == 0 {
		return nil
	}
	convIDs := slices.Collect(maps.Keys(convSet))
	slices.Sort(convIDs)
	return s.resetCommitmentBackfillForConversationsTx(ctx, tx, convIDs)
}

func (s *Store) isOwnerPersonTx(ctx context.Context, tx *loggedTx, personID int64) (bool, error) {
	var owner bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM person_participants pp
		JOIN participants p ON p.id = pp.participant_id
		JOIN account_identities ai ON `+ownerEmailMatch("p.email_address", "ai.address")+`
		WHERE pp.person_id = ?
		UNION ALL
		SELECT 1 FROM person_participants pp
		JOIN participant_identifiers pi ON pi.participant_id = pp.participant_id
		JOIN account_identities ai ON `+ownerIdentifierMatch("pi.identifier_type", "pi.identifier_value", "ai.address", identifierWithoutPrimaryEmail)+`
		WHERE pp.person_id = ?
	)`, personID, personID).Scan(&owner)
	return owner, err
}

// resetCommitmentBackfillIfOwnerPersonTx restarts commitment backfills for
// contacts sharing conversations with participants that just gained owner
// status on personID, preserving unrelated frontiers and saved decisions. When
// adding a confirmed owner participant turns an existing alias profile into an
// owner, every participant on personID gains owner status and is included.
func (s *Store) resetCommitmentBackfillIfOwnerPersonTx(ctx context.Context, tx *loggedTx, personID int64, addedParticipants []int64) error {
	if len(addedParticipants) == 0 {
		return nil
	}
	var anyTracked bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM person_tracking)`).Scan(&anyTracked); err != nil || !anyTracked {
		return err
	}
	isOwner, err := s.isOwnerPersonTx(ctx, tx, personID)
	if err != nil || !isOwner {
		return err
	}
	marks, binds := sortedIDPlaceholders(addedParticipants)
	args := make([]any, 0, 2+2*len(binds))
	args = append(args, personID)
	args = append(args, binds...)
	args = append(args, personID)
	args = append(args, binds...)
	var alreadyOwner bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM person_participants pp
		JOIN participants p ON p.id = pp.participant_id
		JOIN account_identities ai ON `+ownerEmailMatch("p.email_address", "ai.address")+`
		WHERE pp.person_id = ? AND pp.participant_id NOT IN (`+marks+`)
		UNION ALL
		SELECT 1 FROM person_participants pp
		JOIN participant_identifiers pi ON pi.participant_id = pp.participant_id
		JOIN account_identities ai ON `+ownerIdentifierMatch("pi.identifier_type", "pi.identifier_value", "ai.address", identifierWithoutPrimaryEmail)+`
		WHERE pp.person_id = ? AND pp.participant_id NOT IN (`+marks+`)
	)`, args...).Scan(&alreadyOwner); err != nil {
		return fmt.Errorf("check prior owner status for commitment reset: %w", err)
	}
	if alreadyOwner {
		return s.resetCommitmentBackfillForParticipantsTx(ctx, tx, addedParticipants)
	}
	rows, err := tx.QueryContext(ctx, `SELECT participant_id FROM person_participants WHERE person_id = ? ORDER BY participant_id`, personID)
	if err != nil {
		return fmt.Errorf("load new owner participants for commitment reset: %w", err)
	}
	allPIDs, err := scanInt64Rows(rows)
	_ = rows.Close()
	if err != nil {
		return err
	}
	return s.resetCommitmentBackfillForParticipantsTx(ctx, tx, allPIDs)
}

// resetCommitmentBackfillIfOwnerParticipantTx restarts commitment backfills for
// contacts sharing conversations with participantID (and its bound person's
// participants, if any) when participantID or personID is an owner identity.
func (s *Store) resetCommitmentBackfillIfOwnerParticipantTx(ctx context.Context, tx *loggedTx, participantID, personID int64) error {
	var anyTracked bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM person_tracking)`).Scan(&anyTracked); err != nil || !anyTracked {
		return err
	}
	var isOwner bool
	if personID != 0 {
		var err error
		isOwner, err = s.isOwnerPersonTx(ctx, tx, personID)
		if err != nil {
			return err
		}
	}
	if !isOwner {
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM participants p
			JOIN account_identities ai ON `+ownerEmailMatch("p.email_address", "ai.address")+`
			WHERE p.id = ?
			UNION ALL
			SELECT 1 FROM participant_identifiers pi
			JOIN account_identities ai ON `+ownerIdentifierMatch("pi.identifier_type", "pi.identifier_value", "ai.address", identifierWithoutPrimaryEmail)+`
			WHERE pi.participant_id = ?
		)`, participantID, participantID).Scan(&isOwner); err != nil {
			return err
		}
	}
	if !isOwner {
		return nil
	}
	pids := []int64{participantID}
	if personID != 0 {
		rows, err := tx.QueryContext(ctx, `SELECT participant_id FROM person_participants WHERE person_id = ? ORDER BY participant_id`, personID)
		if err != nil {
			return fmt.Errorf("load merged owner participant profile: %w", err)
		}
		personPIDs, err := scanInt64Rows(rows)
		_ = rows.Close()
		if err != nil {
			return err
		}
		if len(personPIDs) > 0 {
			pids = personPIDs
		}
	}
	return s.resetCommitmentBackfillForParticipantsTx(ctx, tx, pids)
}

// resetCommitmentBackfillForAddressesTx restarts commitment history scans only
// for people who share a conversation with participants matching newly added
// owner addresses, preserving saved decisions and unrelated people's frontiers.
func (s *Store) resetCommitmentBackfillForAddressesTx(ctx context.Context, tx *loggedTx, addresses []string) error {
	if len(addresses) == 0 {
		return nil
	}
	var anyTracked bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM person_tracking)`).Scan(&anyTracked); err != nil || !anyTracked {
		return err
	}
	pids, err := participantIDsForAddressesContext(ctx, tx, addresses)
	if err != nil || len(pids) == 0 {
		return err
	}
	pidSet := make(map[int64]struct{}, len(pids))
	for _, id := range pids {
		pidSet[id] = struct{}{}
	}
	if err := queryInChunksContext(ctx, tx, pids, nil,
		`SELECT pp2.participant_id FROM person_participants pp1
			JOIN person_participants pp2 ON pp2.person_id = pp1.person_id
			WHERE pp1.participant_id IN (%s) GROUP BY pp2.participant_id`,
		func(rows *loggedRows) error {
			var id int64
			if err := rows.Scan(&id); err != nil {
				return err
			}
			pidSet[id] = struct{}{}
			return nil
		}); err != nil {
		return fmt.Errorf("expand owner participants for commitment reset: %w", err)
	}
	allPIDs := slices.Collect(maps.Keys(pidSet))
	slices.Sort(allPIDs)
	return s.resetCommitmentBackfillForParticipantsTx(ctx, tx, allPIDs)
}

func (s *Store) commitmentMergeConflictSQL() string {
	return `ON CONFLICT (person_id, target_key) DO UPDATE SET
		owner_state = CASE
			WHEN person_commitments.owner_state = 'done' OR excluded.owner_state = 'done' THEN 'done'
			WHEN person_commitments.owner_state = 'snoozed' OR excluded.owner_state = 'snoozed' THEN 'snoozed'
			ELSE 'open'
		END,
		snoozed_until = CASE
			WHEN person_commitments.owner_state = 'done' OR excluded.owner_state = 'done' THEN NULL
			WHEN person_commitments.snoozed_until IS NULL THEN excluded.snoozed_until
			WHEN excluded.snoozed_until IS NULL THEN person_commitments.snoozed_until
			WHEN ` + s.loopTimeKey("person_commitments.snoozed_until") + ` > ` + s.loopTimeKey("excluded.snoozed_until") + ` THEN person_commitments.snoozed_until
			ELSE excluded.snoozed_until
		END`
}

// reconcileMergedPersonCommitmentsTx transfers saved commitments and owner
// decisions from an absorbed person to the survivor and resets only the
// survivor's frontier so newly attached participants are scanned.
func (s *Store) reconcileMergedPersonCommitmentsTx(ctx context.Context, tx *loggedTx, survivorID, absorbedID int64) error {
	// Merge decisions only for rows whose target_key already exists on survivorID,
	// then reassign remaining rows in place so saved commitment IDs stay valid.
	if _, err := tx.ExecContext(ctx, `INSERT INTO person_commitments
		(person_id, target_key, message_id, direction, quote, quote_start, quote_end, summary, due_on, promised_at, recorded_at, body_sha256, owner_state, snoozed_until)
		SELECT ?, src.target_key, src.message_id, src.direction, src.quote, src.quote_start, src.quote_end, src.summary, src.due_on, src.promised_at, src.recorded_at, src.body_sha256, src.owner_state, src.snoozed_until
		FROM person_commitments src
		WHERE src.person_id = ?
		  AND EXISTS (SELECT 1 FROM person_commitments dst WHERE dst.person_id = ? AND dst.target_key = src.target_key)
		`+s.commitmentMergeConflictSQL(), survivorID, absorbedID, survivorID); err != nil {
		return fmt.Errorf("merge conflicting absorbed person commitments: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM person_commitments
		WHERE person_id = ?
		  AND EXISTS (SELECT 1 FROM person_commitments dst WHERE dst.person_id = ? AND dst.target_key = person_commitments.target_key)`,
		absorbedID, survivorID); err != nil {
		return fmt.Errorf("delete merged absorbed person commitments: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE person_commitments SET person_id = ? WHERE person_id = ?`, survivorID, absorbedID); err != nil {
		return fmt.Errorf("reassign absorbed person commitments: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO person_commitment_frontiers
		(person_id, through_sequence, processed_at, backfill_message_id, source_date_range, window_seconds, frontier_version)
		SELECT pt.person_id, 0, ?, 0, '', 0, 1
		FROM person_tracking pt WHERE pt.person_id = ?
		ON CONFLICT (person_id) DO UPDATE SET
			through_sequence = 0,
			backfill_message_id = 0,
			frontier_version = person_commitment_frontiers.frontier_version + 1`,
		s.dialect.TimestampParam(time.Unix(0, 0).UTC()), survivorID); err != nil {
		return fmt.Errorf("reset survivor commitment frontier: %w", err)
	}
	survivorOwner, err := s.isOwnerPersonTx(ctx, tx, survivorID)
	if err != nil {
		return err
	}
	absorbedOwner, err := s.isOwnerPersonTx(ctx, tx, absorbedID)
	if err != nil {
		return err
	}
	if survivorOwner != absorbedOwner {
		addedFrom := absorbedID
		if absorbedOwner {
			addedFrom = survivorID
		}
		rows, err := tx.QueryContext(ctx, `SELECT participant_id FROM person_participants WHERE person_id = ? ORDER BY participant_id`, addedFrom)
		if err != nil {
			return fmt.Errorf("load merged owner participants: %w", err)
		}
		pids, err := scanInt64Rows(rows)
		_ = rows.Close()
		if err != nil {
			return err
		}
		if err := s.resetCommitmentBackfillForParticipantsTx(ctx, tx, pids); err != nil {
			return err
		}
	}
	return nil
}

// reconcileSplitPersonCommitmentsTx resets affected commitment backfills when a
// split changes owner identity membership and moves commitments belonging
// exclusively to the split-off person's participants back to newPersonID
// without snapshotting quotes into merge history.
func (s *Store) reconcileSplitPersonCommitmentsTx(ctx context.Context, tx *loggedTx, sourcePersonID, newPersonID int64) error {
	newIsOwner, err := s.isOwnerPersonTx(ctx, tx, newPersonID)
	if err != nil {
		return err
	}
	sourceIsOwner, err := s.isOwnerPersonTx(ctx, tx, sourcePersonID)
	if err != nil {
		return err
	}
	if sourceIsOwner != newIsOwner {
		nonOwnerID := sourcePersonID
		if sourceIsOwner {
			nonOwnerID = newPersonID
		}
		rows, err := tx.QueryContext(ctx, `SELECT participant_id FROM person_participants WHERE person_id = ? ORDER BY participant_id`, nonOwnerID)
		if err != nil {
			return fmt.Errorf("load split non-owner participants: %w", err)
		}
		pids, err := scanInt64Rows(rows)
		_ = rows.Close()
		if err != nil {
			return err
		}
		if err := s.resetCommitmentBackfillForParticipantsTx(ctx, tx, pids); err != nil {
			return err
		}
	}
	if newIsOwner {
		return nil
	}
	var hasCommitments bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM person_commitments WHERE person_id = ?)`, sourcePersonID).Scan(&hasCommitments); err != nil || !hasCommitments {
		return err
	}
	ownerPIDs, err := s.ownerParticipantIDsTx(ctx, tx)
	if err != nil {
		return err
	}
	notOwnerTo := ""
	var ownerBinds []any
	if len(ownerPIDs) > 0 {
		marks, binds := sortedIDPlaceholders(ownerPIDs)
		notOwnerTo = ` AND other_to.participant_id NOT IN (` + marks + `)`
		ownerBinds = binds
	}
	personMatchesMessage := `SELECT 1 FROM messages m
		JOIN conversations c ON c.id = m.conversation_id
		JOIN person_participants pp ON pp.person_id = ?
		WHERE m.id = person_commitments.message_id
		  AND (m.sender_id = pp.participant_id
			OR EXISTS (SELECT 1 FROM message_recipients mr
				WHERE mr.message_id = m.id AND mr.participant_id = pp.participant_id
				  AND mr.recipient_type <> 'mention')
			OR (c.conversation_type <> 'email_thread'
				AND EXISTS (SELECT 1 FROM conversation_participants cp
					WHERE cp.conversation_id = m.conversation_id AND cp.participant_id = pp.participant_id)))
		  AND (c.conversation_type <> 'email_thread'
			OR NOT EXISTS (SELECT 1 FROM message_recipients other_to
				WHERE other_to.message_id = m.id AND other_to.recipient_type = 'to'
				  AND NOT EXISTS (SELECT 1 FROM person_participants pp2
					WHERE pp2.person_id = pp.person_id AND pp2.participant_id = other_to.participant_id)` + notOwnerTo + `))`
	if !sourceIsOwner {
		// Copy decisions for messages that remain eligible for both profiles
		// (for example, a Sent email addressed to the owner with both contacts
		// on Cc) so splitting does not drop the decision for newPersonID.
		copyArgs := make([]any, 0, 4+2*len(ownerBinds))
		copyArgs = append(copyArgs, newPersonID, sourcePersonID, newPersonID)
		copyArgs = append(copyArgs, ownerBinds...)
		copyArgs = append(copyArgs, sourcePersonID)
		copyArgs = append(copyArgs, ownerBinds...)
		if _, err := tx.ExecContext(ctx, `INSERT INTO person_commitments
			(person_id, target_key, message_id, direction, quote, quote_start, quote_end, summary, due_on, promised_at, recorded_at, body_sha256, owner_state, snoozed_until)
			SELECT ?, target_key, message_id, direction, quote, quote_start, quote_end, summary, due_on, promised_at, recorded_at, body_sha256, owner_state, snoozed_until
			FROM person_commitments
			WHERE person_id = ?
			  AND EXISTS (`+personMatchesMessage+`)
			  AND EXISTS (`+personMatchesMessage+`)
			`+s.commitmentMergeConflictSQL(), copyArgs...); err != nil {
			return fmt.Errorf("copy shared split person commitments: %w", err)
		}
	}
	query := `UPDATE person_commitments
		SET person_id = ?
		WHERE person_id = ?
		  AND EXISTS (` + personMatchesMessage + `)`
	args := make([]any, 0, 4+2*len(ownerBinds))
	args = append(args, newPersonID, sourcePersonID, newPersonID)
	args = append(args, ownerBinds...)
	if !sourceIsOwner {
		query += ` AND NOT EXISTS (` + personMatchesMessage + `)`
		args = append(args, sourcePersonID)
		args = append(args, ownerBinds...)
	}
	_, err = tx.ExecContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("reassign split person commitments: %w", err)
	}
	return nil
}

func (s *Store) ownerParticipantIDsTx(ctx context.Context, tx *loggedTx) ([]int64, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT p.id FROM account_identities ai
		JOIN participants p ON `+ownerEmailMatch("p.email_address", "ai.address")+`
		UNION ALL
		SELECT pi.participant_id FROM account_identities ai
		JOIN participant_identifiers pi ON `+ownerIdentifierMatch("pi.identifier_type", "pi.identifier_value", "ai.address", identifierWithoutPrimaryEmail))
	if err != nil {
		return nil, fmt.Errorf("load owner participants: %w", err)
	}
	direct, err := scanInt64Rows(rows)
	_ = rows.Close()
	if err != nil || len(direct) == 0 {
		return direct, err
	}
	pidSet := make(map[int64]struct{}, len(direct))
	for _, id := range direct {
		pidSet[id] = struct{}{}
	}
	if err := queryInChunksContext(ctx, tx, direct, nil,
		`SELECT pp2.participant_id FROM person_participants pp1
			JOIN person_participants pp2 ON pp2.person_id = pp1.person_id
			WHERE pp1.participant_id IN (%s) GROUP BY pp2.participant_id`,
		func(rows *loggedRows) error {
			var id int64
			if err := rows.Scan(&id); err != nil {
				return err
			}
			pidSet[id] = struct{}{}
			return nil
		}); err != nil {
		return nil, fmt.Errorf("expand owner participants: %w", err)
	}
	ids := slices.Collect(maps.Keys(pidSet))
	slices.Sort(ids)
	return ids, nil
}

// preserveCommitmentSentOriginTx carries verified Sent origin onto intoMsgID
// when a merged losing copy had verified Sent evidence (for example retained
// imap_content_origin or a source-merge Sent label) that intoMsgID lacks.
func (s *Store) preserveCommitmentSentOriginTx(ctx context.Context, tx *loggedTx, fromMsgID, intoMsgID int64) error {
	var fromSent, intoSent bool
	if err := tx.QueryRowContext(ctx, s.commitmentEmailAuthoredSQL(), fromMsgID).Scan(&fromSent); err != nil || !fromSent {
		return err
	}
	// Check sentConfirmedSQL (not commitmentEmailAuthoredSQL) for the survivor:
	// loopLiveMessageSQL requires same-source Sent labels or imap_content_origin='sent'
	// to override draft markers, so a foreign-source label transferred by dedup
	// is not sufficient on its own.
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM messages m
		JOIN sources src ON src.id = m.source_id
		WHERE m.id = ? AND `+sentConfirmedSQL(s.dialect, "", "m", "src")+`)`, intoMsgID).Scan(&intoSent); err != nil || intoSent {
		return err
	}
	var raw string
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(CAST(metadata AS TEXT), '') FROM messages WHERE id = ?`, intoMsgID).Scan(&raw); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return fmt.Errorf("read survivor metadata for commitment sent origin: %w", err)
	}
	meta := make(map[string]any)
	if strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &meta)
	}
	meta["imap_content_origin"] = "sent"
	encoded, err := json.Marshal(meta, json.Deterministic(true))
	if err != nil {
		return fmt.Errorf("marshal survivor commitment sent origin metadata: %w", err)
	}
	return setMessageMetadataWith(boundQuerier{ctx: ctx, q: tx}, s.dialect, intoMsgID, sql.NullString{String: string(encoded), Valid: true})
}

// copyPersonCommitmentsTx transfers commitments and owner decisions from a
// losing duplicate message to its survivor during duplicate or source merges.
func (s *Store) copyPersonCommitmentsTx(ctx context.Context, tx *loggedTx, fromMsgID, intoMsgID int64) error {
	if fromMsgID == intoMsgID {
		return nil
	}
	// Preserve verified Sent origin before checking saved commitments so
	// cross-source merges run prior to the first commitment sweep keep Sent
	// authorship on the survivor.
	if err := s.preserveCommitmentSentOriginTx(ctx, tx, fromMsgID, intoMsgID); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT `+commitmentColumns+` FROM person_commitments WHERE message_id = ? ORDER BY id`, fromMsgID)
	if err != nil {
		return fmt.Errorf("load commitments for merged message: %w", err)
	}
	var items []PersonCommitment
	for rows.Next() {
		c, scanErr := scanPersonCommitment(rows)
		if scanErr != nil {
			_ = rows.Close()
			return fmt.Errorf("scan commitment for merged message: %w", scanErr)
		}
		items = append(items, c)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil || len(items) == 0 {
		return err
	}
	var survivorArchived requiredTimestamp
	if err := tx.QueryRowContext(ctx, `SELECT archived_at FROM messages WHERE id = ?`, intoMsgID).Scan(&survivorArchived); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return fmt.Errorf("read survivor archived_at for commitments: %w", err)
	}
	for _, item := range items {
		targetKey := peoplesweep.CommitmentTargetKey(intoMsgID, item.Direction)
		var exists bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM person_commitments WHERE person_id = ? AND target_key = ?)`, item.PersonID, targetKey).Scan(&exists); err != nil {
			return fmt.Errorf("check survivor commitment conflict: %w", err)
		}
		if !exists {
			if _, err := tx.ExecContext(ctx, `UPDATE person_commitments
				SET target_key = ?, message_id = ?, recorded_at = ?
				WHERE id = ?`,
				targetKey, intoMsgID, s.dialect.TimestampParam(survivorArchived.Time), item.ID); err != nil {
				return fmt.Errorf("move commitment to merged survivor: %w", err)
			}
			continue
		}
		var due, snooze any
		if item.DueOn != nil {
			due = *item.DueOn
		}
		if item.SnoozedUntil != nil {
			snooze = s.dialect.TimestampParam(*item.SnoozedUntil)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO person_commitments
			(person_id, target_key, message_id, direction, quote, quote_start, quote_end, summary, due_on, promised_at, recorded_at, body_sha256, owner_state, snoozed_until)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			`+s.commitmentMergeConflictSQL(),
			item.PersonID, targetKey, intoMsgID, item.Direction,
			item.Quote, item.Start, item.End, item.Summary, due,
			s.dialect.TimestampParam(item.PromisedAt), s.dialect.TimestampParam(survivorArchived.Time),
			item.bodySHA256, item.State, snooze); err != nil {
			return fmt.Errorf("copy commitment to merged survivor: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM person_commitments WHERE id = ?`, item.ID); err != nil {
			return fmt.Errorf("delete merged duplicate commitment: %w", err)
		}
	}
	return nil
}

func validatePersonSweepApplyCommitment(request peoplesweep.ApplyRequest) error {
	hasCall := false
	for _, batch := range request.Batches {
		hasCall = hasCall || batch.Purpose == peoplesweep.ProviderCallPurposeCommitment
	}
	if request.CommitmentFailureClass != "" {
		if !validPersonSweepFailureClass(request.CommitmentFailureClass) || request.Commitment != nil {
			return errors.New("invalid failed commitment result")
		}
	}
	result := request.Commitment
	if result == nil {
		if hasCall && request.CommitmentFailureClass == "" {
			return errors.New("completed commitment call requires a result or failure")
		}
		return nil
	}
	window := result.Window
	if !request.Generation.Policy.AllowSensitive || !result.Config.Enabled ||
		window.PersonID != request.Lease.PersonID || !window.Now.Equal(request.Generation.ResolvedAt) ||
		window.ThroughSequence < 0 || window.SnapshotSequence < window.ThroughSequence ||
		len(window.Sources) > result.Config.MaxItems {
		return errors.New("commitment result does not match the attempt")
	}
	if hasCall == (len(window.Sources) == 0) || (!hasCall && len(result.Output.Promises) != 0) {
		return errors.New("commitment result does not match its provider call")
	}
	return result.Config.Validate(request.Budget)
}
