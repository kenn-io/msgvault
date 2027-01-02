package tui

import (
	"slices"

	"go.kenn.io/msgvault/internal/query"
)

// tuiMode represents the top-level content mode.
type tuiMode int

const (
	modeEmail tuiMode = iota
	modeTexts
	modeMeetings
	modePeople
	modeTimeline
	modeCount
)

// nextMode advances through the available content modes. Meetings uses the
// primary query engine, so it remains available when the optional text engine
// is not configured.
func nextMode(current tuiMode, textsAvailable, peopleAvailable, timelineAvailable bool) tuiMode {
	switch current {
	case modeEmail:
		if textsAvailable {
			return modeTexts
		}
		return modeMeetings
	case modeTexts:
		return modeMeetings
	case modeMeetings:
		if peopleAvailable {
			return modePeople
		}
		if timelineAvailable {
			return modeTimeline
		}
		return modeEmail
	case modePeople:
		if timelineAvailable {
			return modeTimeline
		}
		return modeEmail
	case modeTimeline:
		return modeEmail
	default:
		return modeEmail
	}
}

// textViewLevel represents the navigation depth within Texts mode.
type textViewLevel int

const (
	textLevelConversations      textViewLevel = iota // Top-level conversation list
	textLevelAggregate                               // Aggregate view (contacts, sources, etc.)
	textLevelDrillConversations                      // Conversations filtered by aggregate drill-down
	textLevelTimeline                                // Message timeline within a conversation
	textLevelDetail                                  // Full detail for one immutable message ID
)

// textState holds all state for the Texts mode TUI.
type textState struct {
	sourceID      *int64 // Account selector; independent of Email and navigation snapshots.
	viewType      query.TextViewType
	level         textViewLevel
	conversations []query.ConversationRow
	aggregateRows []query.AggregateRow

	conversationsLoadingMore bool // A next page is in flight
	conversationsComplete    bool // The loaded list has no further page

	messagesLoadingMore bool // A next timeline page is in flight
	messagesComplete    bool // The loaded timeline has no further page

	messages             []query.MessageSummary
	cursor               int
	scrollOffset         int
	selectedConvID       int64
	selectedMessageID    int64
	filter               query.TextFilter
	stats                *query.TotalStats
	breadcrumbs          []textNavSnapshot
	globalSearchTimeline bool

	// unfilteredMessages holds the original timeline messages before
	// search filtering. Repeated searches always filter from this
	// snapshot to prevent stacking breadcrumbs and narrowing results.
	unfilteredMessages         []query.MessageSummary
	unfilteredMessagesComplete bool
}

// textNavSnapshot stores state for text mode navigation history.
type textNavSnapshot struct {
	level                textViewLevel
	viewType             query.TextViewType
	cursor               int
	scrollOffset         int
	filter               query.TextFilter
	selectedConvID       int64
	selectedMessageID    int64
	globalSearchTimeline bool
}

// replaceConversationsKeepingSelection swaps in a reread list and moves the
// cursor with the highlighted chat, keeping it on the same screen row.
func (ts *textState) replaceConversationsKeepingSelection(rows []query.ConversationRow) {
	if ts.cursor < len(ts.conversations) {
		id := ts.conversations[ts.cursor].ConversationID
		i := slices.IndexFunc(rows, func(row query.ConversationRow) bool {
			return row.ConversationID == id
		})
		if i >= 0 {
			ts.scrollOffset = max(ts.scrollOffset+i-ts.cursor, 0)
			ts.cursor = i
		}
	}
	ts.conversations = rows
}

// clampCursorToConversations ensures cursor and scrollOffset
// are within valid bounds after conversation data changes.
func (ts *textState) clampCursorToConversations() {
	n := len(ts.conversations)
	if ts.cursor >= n {
		ts.cursor = max(n-1, 0)
	}
	if ts.scrollOffset > ts.cursor {
		ts.scrollOffset = ts.cursor
	}
}

// replaceMessagesKeepingSelection swaps in a reread timeline and keeps the
// cursor on the highlighted message.
func (ts *textState) replaceMessagesKeepingSelection(rows []query.MessageSummary) {
	if ts.cursor < len(ts.messages) {
		id := ts.messages[ts.cursor].ID
		i := slices.IndexFunc(rows, func(row query.MessageSummary) bool {
			return row.ID == id
		})
		if i >= 0 {
			ts.cursor = i
		}
	}
	ts.messages = rows
}

// clampCursorToMessages ensures cursor and scrollOffset
// are within valid bounds after timeline data changes.
func (ts *textState) clampCursorToMessages() {
	n := len(ts.messages)
	if ts.cursor >= n {
		ts.cursor = max(n-1, 0)
	}
	if ts.scrollOffset < 0 {
		ts.scrollOffset = 0
	}
}

// clampCursorToAggregates ensures cursor and scrollOffset
// are within valid bounds after aggregate data changes.
func (ts *textState) clampCursorToAggregates() {
	n := len(ts.aggregateRows)
	if ts.cursor >= n {
		ts.cursor = max(n-1, 0)
	}
	if ts.scrollOffset > ts.cursor {
		ts.scrollOffset = ts.cursor
	}
}
