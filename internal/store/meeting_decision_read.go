package store

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"

	"go.kenn.io/msgvault/internal/calendarwindow"
	"go.kenn.io/msgvault/internal/calrecur"
	"go.kenn.io/msgvault/internal/meetinglink"
)

// MeetingTranscriptGroupsContext resolves all visible transcripts in one graph.
// Cache grouping stops with an error when recurrence work exceeds the bound,
// or when the context is canceled.
func (s *Store) MeetingTranscriptGroupsContext(ctx context.Context, through int64) (map[int64]int64, error) {
	ctx, release, err := s.BeginReadSnapshotContext(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	var seeds []meetinglink.Endpoint
	groups := make(map[int64]int64)
	rows, err := s.meetingSQLReader(ctx).QueryContext(ctx, `SELECT id FROM messages WHERE message_type = 'meeting_transcript' AND deleted_at IS NULL AND sent_at IS NOT NULL AND id <= ? ORDER BY id`, through)
	if err != nil {
		return nil, err
	}
	defer rows.Close() //nolint:errcheck // read-only cursor
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		seeds = append(seeds, meetinglink.Endpoint{ID: id, Kind: meetinglink.Message})
		groups[id] = id
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(seeds) == 0 {
		return groups, nil
	}
	// Each transcript may account for one full series expansion; reuse keeps the load well inside it.
	budget := len(seeds) * calrecur.SeriesReadBudget
	graph, err := s.loadMeetingDecisionGraph(ctx, seeds, &budget, false)
	if err != nil {
		return nil, err
	}
	for _, warning := range graph.warnings {
		if warning.warning.Reason == calendarwindow.WorkLimitReason || warning.warning.Reason == calrecur.ErrBudgetExceeded.Error() {
			return nil, calendarwindow.BudgetError()
		}
	}
	root, _ := graph.Reduce()
	minimum := make(map[string]int64)
	for _, seed := range seeds {
		key := root(seed.Reference())
		if id, ok := minimum[key]; !ok || seed.ID < id {
			minimum[key] = seed.ID
		}
	}
	for _, seed := range seeds {
		groups[seed.ID] = minimum[root(seed.Reference())]
	}
	return groups, nil
}

// MeetingTranscriptGroupsSQLiteSnapshotContext resolves groups through a caller-owned SQLite snapshot.
func MeetingTranscriptGroupsSQLiteSnapshotContext(ctx context.Context, reader SQLReader, through int64) (map[int64]int64, error) {
	dialect := &SQLiteDialect{}
	// This store has no connection pool: all reads must use the supplied snapshot.
	s := &Store{db: newLoggedDB(nil, dialect.Rebind), dialect: dialect}
	ctx = WithReadSnapshotReaderContext(ctx, nil, reader)
	return s.MeetingTranscriptGroupsContext(ctx, through)
}

// meetingDecisionEdges finds choices saved on the occurrence or its exception.
func (s *Store) meetingDecisionEdges(ctx context.Context, endpoint meetinglink.Endpoint, budget *int) ([]meetinglink.Edge, error) {
	groups, err := s.meetingDecisionEdgesBatch(ctx, []meetinglink.Endpoint{endpoint}, budget)
	return groups[endpoint], err
}

// meetingChoiceBatchSize bounds the endpoints in one choice lookup.
const meetingChoiceBatchSize = 100

// meetingDecisionEdgesBatch shares copy traversal among occurrences with the same key.
func (s *Store) meetingDecisionEdgesBatch(ctx context.Context, endpoints []meetinglink.Endpoint, budget *int) (map[meetinglink.Endpoint][]meetinglink.Edge, error) {
	type key struct{ kind, occurrence string }
	groups := map[key][]meetinglink.Endpoint{}
	var keys []key
	for _, endpoint := range endpoints {
		k := key{endpoint.Kind, endpoint.Key}
		if len(groups[k]) == 0 {
			keys = append(keys, k)
		}
		groups[k] = append(groups[k], endpoint)
	}
	result := map[meetinglink.Endpoint][]meetinglink.Edge{}
	reader := s.meetingSQLReader(ctx)
	leftScope, leftArgs := sourceScopeClause(ctx, "l.source_id")
	rightScope, rightArgs := sourceScopeClause(ctx, "r.source_id")
	copyScope, copyArgs := sourceScopeClause(ctx, "m.source_id")
	parentScope, parentArgs := sourceScopeClause(ctx, "parent.source_id")
	editScope, editArgs := sourceScopeClause(ctx, "em.source_id")
	seriesScope, seriesArgs := sourceScopeClause(ctx, "sm.source_id")
	for _, k := range keys {
		args := []any{k.kind, k.occurrence, k.kind, k.occurrence}
		args = append(args, leftArgs...)
		args = append(args, rightArgs...)
		var hasChoices bool
		err := reader.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM meeting_link_decisions d JOIN messages l ON l.id=d.left_message_id JOIN messages r ON r.id=d.right_message_id WHERE ((d.left_kind=? AND (d.left_key=? OR (d.left_kind='evt' AND d.left_key=''))) OR (d.right_kind=? AND (d.right_key=? OR (d.right_kind='evt' AND d.right_key=''))))`+leftScope+rightScope+`)`, args...).Scan(&hasChoices)
		if err != nil {
			return nil, err
		}
		if !hasChoices {
			continue
		}
		var originalDate string
		var originalTime any
		if k.kind == meetinglink.Event && k.occurrence != "" {
			ref, err := groups[k][0].MeetingRef()
			if err != nil {
				return nil, err
			}
			if ref.Identity.AllDay {
				originalDate = ref.Identity.Date
			} else {
				originalTime = ref.Identity.Instant
			}
		}
		type decisionBatch struct {
			endpoints []meetinglink.Endpoint
			direct    bool
		}
		var batches []decisionBatch
		for batch := range slices.Chunk(groups[k], cmp.Or(s.meetingChoiceBatch, meetingChoiceBatchSize)) {
			if k.kind != meetinglink.Message {
				batches = append(batches, decisionBatch{endpoints: batch})
				continue
			}
			withoutCopies, withCopies, err := s.partitionMeetingNotesByCopies(ctx, batch)
			if err != nil {
				return nil, err
			}
			if len(withoutCopies) > 0 {
				batches = append(batches, decisionBatch{endpoints: withoutCopies, direct: true})
			}
			if len(withCopies) > 0 {
				batches = append(batches, decisionBatch{endpoints: withCopies})
			}
		}
		for _, item := range batches {
			batch := item.endpoints
			values := make([]string, len(batch))
			args := make([]any, 0, len(batch)*2+9)
			for i, endpoint := range batch {
				values[i] = "(CAST(? AS INTEGER), CAST(? AS BIGINT))"
				args = append(args, i, endpoint.ID)
			}
			var prefix, matches string
			if item.direct {
				prefix = `WITH inputs(idx,id) AS (VALUES ` + strings.Join(values, ",") + `)`
				matches = `i.id`
			} else {
				args = append(args, copyArgs...)
				args = append(args, originalDate, originalTime)
				args = append(args, editArgs...)
				args = append(args, seriesArgs...)
				// The series CTE precedes relations in meetingCopyGraphSQL.
				args = append(args, parentArgs...)
				series := meetingSeriesLinksSQL(` AND ((e.original_start_date<>'' AND e.original_start_date=?) OR e.original_start_at=?)` + editScope + seriesScope)
				prefix = `WITH RECURSIVE inputs(idx,id) AS (VALUES ` + strings.Join(values, ",") + `), ` + meetingCopyGraphSQL(`SELECT i.idx,m.id FROM inputs i JOIN messages m ON m.id=i.id`, copyScope, parentScope, series)
				matches = `(SELECT id FROM copies WHERE idx=i.idx)`
			}
			args = append(args, k.kind, k.occurrence, k.kind, k.occurrence)
			args = append(args, leftArgs...)
			args = append(args, rightArgs...)
			args = append(args, *budget+1)
			query := prefix + `
 SELECT i.idx,d.id,d.left_message_id,d.left_kind,d.left_key,d.right_message_id,d.right_kind,d.right_key,d.decision FROM inputs i JOIN meeting_link_decisions d ON ((d.left_message_id IN (` + matches + `) AND d.left_kind=? AND (d.left_key=? OR (d.left_kind='evt' AND d.left_key=''))) OR (d.right_message_id IN (` + matches + `) AND d.right_kind=? AND (d.right_key=? OR (d.right_kind='evt' AND d.right_key='')))) JOIN messages l ON l.id=d.left_message_id JOIN messages r ON r.id=d.right_message_id WHERE TRUE` + leftScope + rightScope + ` LIMIT ?`
			err := func() error {
				rows, err := reader.QueryContext(ctx, query, args...)
				if err != nil {
					return err
				}
				defer func() { _ = rows.Close() }()
				for rows.Next() {
					var index int
					var edge meetinglink.Edge
					if err := rows.Scan(&index, &edge.ID, &edge.Left.ID, &edge.Left.Kind, &edge.Left.Key, &edge.Right.ID, &edge.Right.Kind, &edge.Right.Key, &edge.Decision); err != nil {
						return err
					}
					result[batch[index]] = append(result[batch[index]], edge)
					*budget--
				}
				return errors.Join(rows.Err(), rows.Close())
			}()
			if err != nil {
				return nil, err
			}
			if *budget < 0 {
				return nil, calendarwindow.BudgetError()
			}
		}
	}
	return result, nil
}

// A note can only have copies if it appears at either end of copy metadata.
func (s *Store) partitionMeetingNotesByCopies(ctx context.Context, batch []meetinglink.Endpoint) (without, with []meetinglink.Endpoint, err error) {
	values := make([]string, len(batch))
	args := make([]any, 0, len(batch)*2)
	for i, endpoint := range batch {
		values[i] = "(CAST(? AS INTEGER), CAST(? AS BIGINT))"
		args = append(args, i, endpoint.ID)
	}
	query := `WITH inputs(idx,id) AS (VALUES ` + strings.Join(values, ",") + `)
 SELECT idx FROM inputs i WHERE EXISTS (SELECT 1 FROM meeting_copy_survivors c WHERE c.message_id=i.id OR c.survivor_message_id=i.id)
 OR EXISTS (SELECT 1 FROM source_merge_messages c WHERE c.message_id=i.id OR c.survivor_message_id=i.id)`
	rows, err := s.meetingSQLReader(ctx).QueryContext(ctx, query, args...)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rows.Close() }()
	indices := make(map[int]bool)
	for rows.Next() {
		var index int
		if err := rows.Scan(&index); err != nil {
			return nil, nil, err
		}
		indices[index] = true
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, nil, err
	}
	for i, endpoint := range batch {
		if indices[i] {
			with = append(with, endpoint)
		} else {
			without = append(without, endpoint)
		}
	}
	return without, with, nil
}

// MeetingRecordContext follows automatic evidence and owner choices in one snapshot.
func (s *Store) MeetingRecordContext(ctx context.Context, ref meetinglink.Ref) (MeetingRecord, error) {
	return s.meetingRecordContext(ctx, ref, false)
}

type meetingDecisionNode struct {
	endpoint meetinglink.Endpoint
	link     *MeetingLink
}

type meetingDecisionWarning struct {
	endpoint meetinglink.Endpoint
	warning  calendarwindow.CalendarUnexpandable
}

type meetingDecisionGraph struct {
	meetinglink.Graph[meetingDecisionNode]

	warnings  []meetingDecisionWarning
	automatic MeetingRecord
}

func (s *Store) meetingRecordContext(ctx context.Context, ref meetinglink.Ref, notesOnly bool) (MeetingRecord, error) {
	result := MeetingRecord{Links: []MeetingLink{}, MessageIDs: []int64{}, Unexpandable: []calendarwindow.CalendarUnexpandable{}}
	ctx, release, err := s.BeginReadSnapshotContext(ctx)
	if err != nil {
		return result, err
	}
	defer release()
	budget := calrecur.RequestReadBudget
	if err := s.validateMeetingInput(ctx, meetinglink.FromRef(ref), &budget); err != nil {
		return result, err
	}
	seed, err := s.meetingOccurrenceKey(ctx, meetinglink.FromRef(ref), &budget)
	if err != nil {
		return result, err
	}
	graph, err := s.loadMeetingDecisionGraph(ctx, []meetinglink.Endpoint{seed}, &budget, notesOnly)
	if err != nil {
		return result, err
	}
	if len(graph.Candidates) == 0 {
		return graph.automatic, nil
	}
	return graph.record(seed), nil
}

func (s *Store) loadMeetingDecisionGraph(ctx context.Context, seeds []meetinglink.Endpoint, budget *int, notesOnly bool) (*meetingDecisionGraph, error) {
	ctx = withMeetingExpansions(ctx)
	nodes := map[string]meetingDecisionNode{}
	var queue []meetinglink.Endpoint
	add := func(endpoint meetinglink.Endpoint, link *MeetingLink) {
		key := endpoint.Reference()
		if existing, ok := nodes[key]; ok {
			if existing.link == nil && link != nil {
				existing.link = link
				nodes[key] = existing
			}
			return
		}
		nodes[key] = meetingDecisionNode{endpoint, link}
		queue = append(queue, endpoint)
	}
	for _, seed := range seeds {
		add(seed, nil)
	}
	var warnings []meetingDecisionWarning
	var groups [][]meetinglink.Endpoint
	var automatic MeetingRecord
	seenDecisions := map[int64]bool{}
	var candidates []meetinglink.Edge
	resolved := map[string]bool{}
	for len(queue) > 0 {
		if err := s.meetingWarmExpansions(ctx, queue, budget); err != nil {
			return nil, err
		}
		var pending []meetinglink.Endpoint
		for len(queue) > 0 {
			endpoint := queue[0]
			queue = queue[1:]
			if !resolved[endpoint.Reference()] {
				record, err := s.meetingAutomaticRecordForEndpoint(ctx, endpoint, budget, notesOnly)
				if errors.Is(err, sql.ErrNoRows) && endpoint != seeds[0] {
					// A choice on a missing occurrence stays saved but joins nothing.
					delete(nodes, endpoint.Reference())
					candidates = slices.DeleteFunc(candidates, func(c meetinglink.Edge) bool {
						return c.Left.Reference() == endpoint.Reference() || c.Right.Reference() == endpoint.Reference()
					})
					continue
				}
				if err != nil {
					return nil, err
				}
				record, err = s.meetingResolveOccurrenceLinks(ctx, record, budget)
				if err != nil {
					return nil, err
				}
				if endpoint == seeds[0] {
					automatic = record
				}
				for _, warning := range record.Unexpandable {
					warnings = append(warnings, meetingDecisionWarning{endpoint, warning})
				}
				members := []meetinglink.Endpoint{endpoint}
				memberSet := map[string]bool{endpoint.Reference(): true}
				addMember := func(member meetinglink.Endpoint) {
					if !memberSet[member.Reference()] {
						members = append(members, member)
						memberSet[member.Reference()] = true
					}
				}
				for _, id := range record.MessageIDs {
					member := meetinglink.Endpoint{ID: id, Kind: meetinglink.Message}
					add(member, nil)
					addMember(member)
				}
				for _, link := range record.Links {
					ref, err := meetinglink.Parse(link.Ref)
					if err != nil {
						return nil, err
					}
					member, err := s.meetingOccurrenceKey(ctx, meetinglink.FromRef(ref), budget)
					if err != nil {
						return nil, err
					}
					linkCopy := link
					add(member, &linkCopy)
					addMember(member)
				}
				for _, member := range members {
					resolved[member.Reference()] = true
				}
				groups = append(groups, members)
			}
			pending = append(pending, endpoint)
		}
		choices, err := s.meetingDecisionEdgesBatch(ctx, pending, budget)
		if err != nil {
			return nil, err
		}
		for _, endpoint := range pending {
			for _, choice := range choices[endpoint] {
				if seenDecisions[choice.ID] {
					continue
				}
				a, b, ok, err := s.meetingPairKeys(ctx, choice.Left, choice.Right, budget)
				if err != nil {
					return nil, err
				}
				if !ok {
					continue
				}
				if a != endpoint && b != endpoint || a == b {
					continue
				}
				seenDecisions[choice.ID] = true
				choice.Left, choice.Right = a, b
				add(choice.Left, nil)
				add(choice.Right, nil)
				candidates = append(candidates, choice)
			}
		}
	}
	return &meetingDecisionGraph{
		Nodes: nodes, Groups: groups, Candidates: candidates,
		warnings: warnings, automatic: automatic,
	}, nil
}

// Resolve links before marking their members as discovered, including automatic links.
func (s *Store) meetingResolveOccurrenceLinks(ctx context.Context, record MeetingRecord, budget *int) (MeetingRecord, error) {
	links := make([]MeetingLink, 0, len(record.Links))
	seen := map[string]bool{}
	add := func(link MeetingLink) {
		if !seen[link.Ref] {
			links = append(links, link)
			seen[link.Ref] = true
		}
	}
	for _, link := range record.Links {
		ref, err := meetinglink.Parse(link.Ref)
		if err != nil {
			return record, err
		}
		if ref.Identity == (calrecur.Identity{}) || link.MessageID != ref.MessageID {
			add(link)
			continue
		}
		member, err := s.meetingOccurrenceKey(ctx, meetinglink.FromRef(ref), budget)
		if err != nil {
			return record, err
		}
		edits, err := s.meetingOccurrenceEdits(ctx, meetinglink.FromRef(ref), budget)
		if err != nil {
			return record, err
		}
		if member.ID == ref.MessageID && len(edits) > 1 {
			add(link)
			continue
		}
		var replacements []MeetingLink
		for _, edit := range edits {
			if member.ID != ref.MessageID && edit.MessageID != member.ID {
				continue
			}
			copyRecord, err := s.meetingAutomaticRecord(ctx, meetinglink.Ref{Kind: meetinglink.Event, MessageID: edit.MessageID}, budget, false)
			if err != nil {
				return record, err
			}
			for _, copyLink := range copyRecord.Links {
				if copyLink.MessageID == edit.MessageID {
					replacements = append(replacements, copyLink)
					record.MessageIDs = append(record.MessageIDs, copyRecord.MessageIDs...)
					record.Unexpandable = append(record.Unexpandable, copyRecord.Unexpandable...)
				}
			}
		}
		if len(replacements) == 0 {
			add(link)
		} else {
			for _, replacement := range replacements {
				add(replacement)
			}
		}
	}
	record.Links = links
	slices.Sort(record.MessageIDs)
	record.MessageIDs = slices.Compact(record.MessageIDs)
	return record, nil
}

func (g *meetingDecisionGraph) record(seed meetinglink.Endpoint) MeetingRecord {
	result := MeetingRecord{Links: []MeetingLink{}, MessageIDs: []int64{}, Unexpandable: []calendarwindow.CalendarUnexpandable{}}
	root, _ := g.Reduce()
	seedRoot := root(seed.Reference())
	visibleEvents := map[int64]bool{}
	for key, n := range g.Nodes {
		if n.endpoint.Kind == meetinglink.Event {
			visibleEvents[n.endpoint.ID] = visibleEvents[n.endpoint.ID] || root(key) == seedRoot
		}
	}
	// Keep a warning with its event when known, or with the group that found it.
	for _, entry := range g.warnings {
		visible, present := visibleEvents[entry.warning.MessageID]
		if visible || !present && root(entry.endpoint.Reference()) == seedRoot {
			result.Unexpandable = append(result.Unexpandable, entry.warning)
		}
	}
	for key, n := range g.Nodes {
		if root(key) != seedRoot {
			continue
		}
		if n.endpoint.Kind == meetinglink.Message {
			result.MessageIDs = append(result.MessageIDs, n.endpoint.ID)
		} else if n.link != nil {
			result.Links = append(result.Links, *n.link)
		}
	}
	slices.Sort(result.MessageIDs)
	result.MessageIDs = slices.Compact(result.MessageIDs)
	slices.SortFunc(result.Links, func(a, b MeetingLink) int {
		if a.Start == nil && b.Start != nil {
			return 1
		}
		if a.Start != nil && b.Start == nil {
			return -1
		}
		if a.Start != nil && b.Start != nil {
			if c := a.Start.Compare(*b.Start); c != 0 {
				return c
			}
		}
		if c := cmp.Compare(a.MessageID, b.MessageID); c != 0 {
			return c
		}
		return cmp.Compare(a.Ref, b.Ref)
	})
	slices.SortFunc(result.Unexpandable, func(a, b calendarwindow.CalendarUnexpandable) int {
		if c := cmp.Compare(a.MessageID, b.MessageID); c != 0 {
			return c
		}
		return cmp.Compare(a.Reason, b.Reason)
	})
	result.Unexpandable = slices.Compact(result.Unexpandable)
	return result
}
