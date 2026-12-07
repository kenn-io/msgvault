package peoplesweep

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// BriefEventState describes conversation context, never an obligation or a
// profile fact. Passage of a date cannot resolve an event.
type BriefEventState string

const (
	BriefEventUpcoming BriefEventState = "upcoming"
	BriefEventFollowUp BriefEventState = "follow_up"
	BriefEventResolved BriefEventState = "resolved"

	// briefMaxHighlights matches the frozen schema's highlights.maxItems (8)
	// and bounds both retained event memory and merged brief highlights.
	briefMaxHighlights = 8

	// briefMaxEventSources matches evidenceIDsSchema's maxItems (200) so every
	// accepted citation set remains replayable on the next run.
	briefMaxEventSources = 200

	// briefEventRefreshMinInterval bounds how often fresh activity can refresh
	// an unresolved event ahead of the normal brief min_interval.
	briefEventRefreshMinInterval = 24 * time.Hour

	// briefEventMaxEarlyRefreshes caps how many sub-min_interval refreshes one
	// unresolved event can trigger before falling back to the normal cadence.
	briefEventMaxEarlyRefreshes = 3
)

type BriefEventResolution struct {
	EvidenceID string `json:"evidence_id"`
	Quote      string `json:"quote"`
}

// BriefLifeEvent retains an explicit announcement and, when available, a later
// explicit outcome. The parser computes State independently of the provider.
type BriefLifeEvent struct {
	Date       *string               `json:"date"`
	AnchorID   string                `json:"anchor_id"`
	Quote      string                `json:"quote"`
	Question   string                `json:"question"`
	Resolution *BriefEventResolution `json:"resolution"`
	State      BriefEventState       `json:"state"`
}

// BriefEventMemory persists anchor identity, early-refresh budget usage, and
// source refs alongside the version. Eligibility restores Highlight from the
// same row's structured output by AnchorID before reuse.
type BriefEventMemory struct {
	AnchorID       string         `json:"anchor_id"`
	EarlyRefreshes int            `json:"early_refreshes,omitempty"`
	Highlight      BriefHighlight `json:"-"`
	Sources        []EvidenceRef  `json:"sources"`
}

// BriefEventContext is included only in canonical brief packets. AsOf freezes
// the clock for a paid request; AdmissionThrough is the previous watermark.
type BriefEventContext struct {
	AsOf             time.Time               `json:"as_of"`
	AdmissionThrough time.Time               `json:"admission_through"`
	Bootstrap        bool                    `json:"bootstrap,omitzero"`
	Events           []BriefHighlight        `json:"events"`
	Appreciations    []BriefThanksSuggestion `json:"appreciations,omitempty"`
}

// ErrBriefEventEvidenceChanged lets the worker commit extraction while
// deferring a brief whose mandatory source changed at final alignment.
var ErrBriefEventEvidenceChanged = errors.New("person brief event evidence changed before apply")

// ErrBriefEventMemoryChanged reports that a generated result relied on event
// memory from a predecessor brief that is no longer current at apply time.
var ErrBriefEventMemoryChanged = errors.New("person brief event memory changed before apply")

func briefLifeEventState(event BriefLifeEvent, asOf time.Time) (BriefEventState, error) {
	var day time.Time
	if event.Date != nil {
		var err error
		day, err = time.Parse(time.DateOnly, *event.Date)
		if err != nil {
			return "", fmt.Errorf("parse brief event date: %w", err)
		}
	}
	if event.Resolution != nil {
		return BriefEventResolved, nil
	}
	if !day.IsZero() && asOf.UTC().Before(day.AddDate(0, 0, 1)) {
		return BriefEventUpcoming, nil
	}
	return BriefEventFollowUp, nil
}

func normalizeBriefEvent(
	highlight BriefHighlight, evidence map[string]EvidenceItem, personID int64, asOf time.Time,
) (BriefHighlight, bool) {
	if highlight.LifeEvent == nil {
		return highlight, true
	}
	event := *highlight.LifeEvent
	for _, id := range highlight.EvidenceIDs {
		if _, exists := evidence[id]; !exists {
			return BriefHighlight{}, false
		}
	}
	anchor, ok := evidence[event.AnchorID]
	if !ok || highlight.Speaker != BriefSpeakerPerson ||
		!slices.Contains(highlight.EvidenceIDs, event.AnchorID) ||
		!briefEventQuoteSupported(anchor, event.Quote, personID) ||
		strings.TrimSpace(event.Question) == "" {
		return BriefHighlight{}, false
	}
	if event.Resolution != nil {
		resolution, exists := evidence[event.Resolution.EvidenceID]
		if !exists || !slices.Contains(highlight.EvidenceIDs, event.Resolution.EvidenceID) ||
			!briefEventQuoteSupported(resolution, event.Resolution.Quote, personID) ||
			!resolution.EventTime.After(anchor.EventTime) {
			return BriefHighlight{}, false
		}
		resolutionCopy := *event.Resolution
		event.Resolution = &resolutionCopy
	}
	state, err := briefLifeEventState(event, asOf)
	if err != nil {
		return BriefHighlight{}, false
	}
	event.State = state
	highlight.LifeEvent = &event
	return highlight, true
}

var briefQuoteReplacer = strings.NewReplacer(
	"\u2018", "'",
	"\u2019", "'",
	"\u201c", `"`,
	"\u201d", `"`,
)

func normalizeBriefQuote(text string) string {
	return strings.Join(strings.Fields(briefQuoteReplacer.Replace(text)), " ")
}

func briefEventQuoteSupported(item EvidenceItem, quote string, personID int64) bool {
	normalized := normalizeBriefQuote(quote)
	return normalized != "" && strings.Contains(normalizeBriefQuote(item.Excerpt), normalized) &&
		item.PersonID == personID && item.SubjectPersonID != nil &&
		*item.SubjectPersonID == personID && !item.Tombstone &&
		item.SourceClass == SourceConversationText
}

// mergeBriefEvents carries supported memory even when the model omits it.
// Existing active events take priority. Resolved entries can make room.
// Mapping preserves the model's original highlight indexes for follow-ups.
func mergeBriefEvents(
	candidates []BriefHighlight, context *BriefEventContext, evidence map[string]EvidenceItem,
	personID int64, fallback time.Time,
) ([]BriefHighlight, map[int]int, int) {
	asOf := fallback
	if context != nil {
		asOf = context.AsOf
	}
	kept, byAnchor := seedRetainedBriefEvents(context, evidence, personID, asOf)
	indexes := make(map[int]int)
	dropped := 0
	for _, original := range orderBriefEventCandidates(candidates, byAnchor) {
		h, ok := normalizeBriefEvent(candidates[original], evidence, personID, asOf)
		if !ok {
			dropped++
			continue
		}
		if h.LifeEvent != nil {
			event := h.LifeEvent
			if index, exists := byAnchor[event.AnchorID]; exists {
				updated, ok := mergeRetainedBriefEvent(kept[index], h, evidence, personID, asOf)
				if !ok {
					dropped++
					continue
				}
				kept[index] = updated
				indexes[original] = index
				continue
			}
			if !briefNewEventAdmitted(evidence[event.AnchorID], context, asOf) {
				dropped++
				continue
			}
			if len(kept) == briefMaxHighlights {
				if evicted, replaced := replaceResolvedBriefEvent(kept, byAnchor, indexes, h, original); replaced {
					dropped += evicted
					continue
				}
				dropped++
				continue
			}
			byAnchor[event.AnchorID] = len(kept)
		} else if len(kept) == briefMaxHighlights {
			// An ordinary candidate can reuse a resolved slot, but never
			// displaces a supported active event.
			if !slices.ContainsFunc(kept, func(item BriefHighlight) bool { return item.LifeEvent == nil }) {
				if evicted, replaced := replaceResolvedBriefEvent(kept, byAnchor, indexes, h, original); replaced {
					dropped += evicted
					continue
				}
			}
			dropped++
			continue
		}
		indexes[original] = len(kept)
		kept = append(kept, h)
	}
	return kept, indexes, dropped
}

func seedRetainedBriefEvents(
	context *BriefEventContext, evidence map[string]EvidenceItem, personID int64, asOf time.Time,
) ([]BriefHighlight, map[string]int) {
	kept := make([]BriefHighlight, 0, briefMaxHighlights)
	byAnchor := make(map[string]int)
	if context == nil {
		return kept, byAnchor
	}
	var resolved []BriefHighlight
	for _, old := range context.Events {
		h, ok := normalizeBriefEvent(old, evidence, personID, asOf)
		if !ok || h.LifeEvent == nil {
			continue
		}
		if h.LifeEvent.State == BriefEventResolved {
			resolved = append(resolved, h)
			continue
		}
		if len(kept) == briefMaxHighlights {
			continue
		}
		if _, duplicate := byAnchor[h.LifeEvent.AnchorID]; duplicate {
			continue
		}
		byAnchor[h.LifeEvent.AnchorID] = len(kept)
		kept = append(kept, h)
	}
	// Supported resolved entries are absorbing even if output reopens them.
	for _, old := range resolved {
		if len(kept) == briefMaxHighlights {
			break
		}
		if _, duplicate := byAnchor[old.LifeEvent.AnchorID]; duplicate {
			continue
		}
		byAnchor[old.LifeEvent.AnchorID] = len(kept)
		kept = append(kept, old)
	}
	return kept, byAnchor
}

// orderBriefEventCandidates processes retained updates before new announcements
// and ordinary highlights so a new announcement can use a slot freed by a
// resolution regardless of provider candidate order.
func orderBriefEventCandidates(candidates []BriefHighlight, byAnchor map[string]int) []int {
	retainedUpdates := make([]int, 0, len(candidates))
	newEvents := make([]int, 0, len(candidates))
	ordinary := make([]int, 0, len(candidates))
	for index, candidate := range candidates {
		if candidate.LifeEvent != nil {
			if _, retained := byAnchor[candidate.LifeEvent.AnchorID]; retained {
				retainedUpdates = append(retainedUpdates, index)
			} else {
				newEvents = append(newEvents, index)
			}
		} else {
			ordinary = append(ordinary, index)
		}
	}
	order := make([]int, 0, len(candidates))
	order = append(order, retainedUpdates...)
	order = append(order, newEvents...)
	order = append(order, ordinary...)
	return order
}

func mergeRetainedBriefEvent(
	existing, candidate BriefHighlight, evidence map[string]EvidenceItem, personID int64, asOf time.Time,
) (BriefHighlight, bool) {
	old := existing.LifeEvent
	if normalizeBriefQuote(old.Quote) != normalizeBriefQuote(candidate.LifeEvent.Quote) {
		return BriefHighlight{}, false
	}
	if old.State == BriefEventResolved {
		return existing, true
	}
	oldIDs := existing.EvidenceIDs
	anchor := evidence[old.AnchorID]
	newEvidence := slices.ContainsFunc(candidate.EvidenceIDs, func(id string) bool {
		item := evidence[id]
		return !slices.Contains(oldIDs, id) && item.EventTime.After(anchor.EventTime) &&
			briefEventQuoteSupported(item, item.Excerpt, personID)
	})
	if !newEvidence {
		candidate.LifeEvent.Date = old.Date
	}
	ids := slices.Clone(oldIDs)
	for _, id := range candidate.EvidenceIDs {
		if !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	if len(ids) > briefMaxEventSources {
		return BriefHighlight{}, false
	}
	candidate.LifeEvent.Quote = old.Quote
	candidate.EvidenceIDs = ids
	candidate.LifeEvent.State, _ = briefLifeEventState(*candidate.LifeEvent, asOf)
	return candidate, true
}

func briefNewEventAdmitted(anchor EvidenceItem, context *BriefEventContext, asOf time.Time) bool {
	if anchor.EventTime.After(asOf) {
		return false
	}
	if context != nil && !context.Bootstrap && !anchor.EventTime.After(context.AdmissionThrough) {
		return false
	}
	return true
}

func replaceResolvedBriefEvent(
	kept []BriefHighlight, byAnchor map[string]int, indexes map[int]int,
	replacement BriefHighlight, original int,
) (int, bool) {
	slot := slices.IndexFunc(kept, func(item BriefHighlight) bool {
		return item.LifeEvent != nil && item.LifeEvent.State == BriefEventResolved
	})
	if slot < 0 {
		return 0, false
	}
	delete(byAnchor, kept[slot].LifeEvent.AnchorID)
	evicted := 0
	for candidateIndex, mappedIndex := range indexes {
		if mappedIndex == slot {
			delete(indexes, candidateIndex)
			evicted++
		}
	}
	kept[slot] = replacement
	if replacement.LifeEvent != nil {
		byAnchor[replacement.LifeEvent.AnchorID] = slot
	}
	indexes[original] = slot
	return evicted, true
}
