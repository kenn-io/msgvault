package tui

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/tui/actions"
)

// Key names matched against tea.KeyPressMsg.String() in the key-handling switches.
const (
	keyNameEnter     = "enter"
	keyNameEsc       = "esc"
	keyNameCtrlC     = "ctrl+c"
	keyNameUp        = "up"
	keyNameDown      = "down"
	keyNameCtrlN     = "ctrl+n"
	keyNameCtrlP     = "ctrl+p"
	keyNameTab       = "tab"
	keyNameBackspace = "backspace"
	keyNameCtrlU     = "ctrl+u"
	keyNameCtrlD     = "ctrl+d"
	keyNameRight     = "right"
	keyNameLeft      = "left"
	keyNamePageUp    = "pgup"
	keyNamePageDown  = "pgdown"
	keyNameHome      = "home"
	keyNameEnd       = "end"

	listIndicatorBlank = "   "
	helpLabelHelp      = "? help"
	helpLabelVertical  = "↑/↓"
	helpLabelUp        = "↑/k"
	helpLabelDown      = "↓/j"
	helpLabelBack      = "Esc back"
	helpLabelEsc       = "Esc"
	helpLabelEnter     = "Enter"
	helpLabelMode      = "m mode"
	sourceTypeWhatsApp = "whatsapp"
)

// handleInlineSearchKeys handles keys when inline search bar is active.
func (m Model) handleInlineSearchKeys(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case keyNameEnter:
		return m.commitInlineSearch()

	case keyNameEsc:
		return m.cancelInlineSearch()

	case keyNameCtrlC:
		m.quitting = true
		return m, tea.Quit

	case keyNameUp:
		return m.navigateInlineSearchHistory(-1)

	case keyNameDown:
		return m.navigateInlineSearchHistory(1)

	case keyNameTab:
		// Toggle search mode — only meaningful at message list level
		// where Fast (Parquet metadata) and Deep (FTS5 body) differ.
		// At aggregate level, both modes run the same query.
		if m.level != levelMessageList {
			return m, nil
		}
		m.searchMode = m.nextSearchMode()
		m.syncSearchScope()
		m.searchInput.Placeholder = m.searchPlaceholder()
		m.inlineSearchDebounce++
		if query := m.searchInput.Value(); query != "" {
			if err := m.searchInputValidationError(query); err != nil {
				m.invalidateInlineSearchRequests()
				m.inlineSearchLoading = false
				m.inlineSearchError = err.Error()
				return m, nil
			}
			m.inlineSearchError = ""
			m.searchQuery = query
			m.inlineSearchLoading = true
			spinCmd := m.startSpinner()
			m.invalidateInlineSearchRequests()
			m.prepareSearchReplacement()
			return m, tea.Batch(spinCmd, m.loadSearch(query))
		}
		return m, nil

	default:
		// Pass key to text input
		previousQuery := m.searchInput.Value()
		var cmd tea.Cmd
		m.searchInput, cmd = m.searchInput.Update(msg)
		if m.searchHistoryIndex >= 0 && m.searchInput.Value() != previousQuery {
			m.resetInlineSearchHistoryNavigation()
		}
		return m.scheduleInlineSearch(cmd)
	}
}

func (m Model) navigateInlineSearchHistory(direction int) (tea.Model, tea.Cmd) {
	if len(m.searchHistory) == 0 {
		return m, nil
	}

	if m.searchHistoryIndex < 0 {
		if direction > 0 {
			return m, nil
		}
		m.searchHistoryDraft = m.searchInput.Value()
		m.searchHistoryIndex = len(m.searchHistory)
	}

	if direction < 0 && m.searchHistoryIndex > 0 {
		m.searchHistoryIndex--
		m.searchInput.SetValue(m.searchHistory[m.searchHistoryIndex])
	} else if direction > 0 {
		if m.searchHistoryIndex < len(m.searchHistory)-1 {
			m.searchHistoryIndex++
			m.searchInput.SetValue(m.searchHistory[m.searchHistoryIndex])
		} else {
			m.searchInput.SetValue(m.searchHistoryDraft)
			m.resetInlineSearchHistoryNavigation()
		}
	}

	return m.scheduleInlineSearch(nil)
}

func (m Model) scheduleInlineSearch(inputCmd tea.Cmd) (tea.Model, tea.Cmd) {
	query := m.searchInput.Value()
	if query != m.searchQuery {
		m.invalidateInlineSearchRequests()
	}
	m.inlineSearchError = ""
	m.inlineSearchDebounce++
	debounceID := m.inlineSearchDebounce

	delay := inlineSearchDebounceDelay
	if m.searchMode != actions.SearchModeFast {
		delay = deepSearchDebounceDelay
	}

	var spinCmd tea.Cmd
	if query != "" {
		m.inlineSearchLoading = true
		spinCmd = m.startSpinner()
	} else {
		m.inlineSearchLoading = false
	}

	debounceCmd := tea.Tick(delay, func(time.Time) tea.Msg {
		return searchDebounceMsg{query: query, debounceID: debounceID}
	})
	return m, tea.Batch(inputCmd, spinCmd, debounceCmd)
}

func (m *Model) invalidateInlineSearchRequests() {
	if m.level == levelMessageList {
		m.searchRequestID++
		m.loadRequestID++
		return
	}
	m.aggregateRequestID++
}

func (m Model) currentSearchFilter() query.MessageFilter {
	filter := m.drillFilter
	m.sourceScope.apply(&filter)
	filter.WithAttachmentsOnly = m.filters.attachmentsOnly
	filter.HideDeletedFromSource = m.filters.hideDeletedFromSource
	return filter
}

func (m Model) semanticSearchAvailable() bool {
	return m.semanticSearch != nil &&
		query.SemanticMessageSearchSupportsFilter(m.currentSearchFilter())
}

func (m Model) deepSearchAvailable() bool {
	filter := m.currentSearchFilter()
	return filter.SourceIDs == nil || len(filter.SourceIDs) == 1
}

func (m *Model) syncSearchScope() {
	m.searchFilter = m.currentSearchFilter()
	if (m.searchMode == actions.SearchModeDeep && !m.deepSearchAvailable()) ||
		(m.searchMode == actions.SearchModeSemantic && !m.semanticSearchAvailable()) {
		m.searchMode = actions.SearchModeFast
	}
}

func (m Model) nextSearchMode() actions.SearchMode {
	switch m.searchMode {
	case actions.SearchModeFast:
		if !m.deepSearchAvailable() {
			return actions.SearchModeFast
		}
		return actions.SearchModeDeep
	case actions.SearchModeDeep:
		if m.semanticSearchAvailable() {
			return actions.SearchModeSemantic
		}
		return actions.SearchModeFast
	default:
		return actions.SearchModeFast
	}
}

func (m Model) searchPlaceholder() string {
	switch m.searchMode {
	case actions.SearchModeFast:
		return "search (Tab: deep)"
	case actions.SearchModeDeep:
		if m.semanticSearchAvailable() {
			return "search (Tab: semantic)"
		}
		return "search (Tab: fast)"
	default:
		return "search (Tab: fast)"
	}
}

// handleGlobalKeys handles keys common to all views (quit, help, mode toggle).
// Returns (model, cmd, true) if the key was handled, or (model, nil, false) otherwise.
func (m Model) handleGlobalKeys(msg tea.KeyPressMsg) (Model, tea.Cmd, bool) {
	switch msg.String() {
	case "q":
		m.modal = modalQuitConfirm
		return m, nil, true
	case keyNameCtrlC:
		m.quitting = true
		return m, tea.Quit, true
	case "?":
		m.modal = modalHelp
		return m, nil, true
	case "m":
		leavingPeople := m.mode == modePeople
		if leavingPeople {
			m.settlePeopleDirectoryLoad()
			m.swapPeopleMeetingState()
			m.swapPeopleTextState()
		}
		next := nextMode(m.mode, m.textEngine != nil, m.peopleBackend != nil, m.timelineBackend != nil)
		if m.mode == modeTimeline {
			m.cancelTimelineRequest()
		}
		m.switchMessageReaderState(next)
		m.presentationGeneration++
		m.mode = next
		// A frozen view and the email search loading flags describe the mode
		// being left. Do not let them obscure or animate the destination mode.
		m.transitionBuffer, m.submittedQuery = "", ""
		m.inlineSearchLoading = false
		m.searchLoadingMore = false
		switch m.mode {
		case modeTimeline:
			cmd := m.activateTimeline()
			if cmd == nil {
				return m, nil, true
			}
			return m, tea.Batch(m.startSpinner(), cmd), true
		case modeTexts:
			return m, m.activateTextPresentation(), true
		case modeMeetings:
			m.meetingState.listLoading = false
			m.meetingState.searchLoading = false
			m.meetingState.detailLoading = false
			if m.meetingState.initialized {
				m.loading = false
				return m, nil, true
			}
			m.loading = true
			m.meetingState.requestID++
			m.meetingState.listLoading = true
			m.meetingState.preSearch = nil
			m.meetingState.searchSnapshotInvalid = true
			spinCmd := m.startSpinner()
			return m, tea.Batch(spinCmd, m.loadMeetingMessages()), true
		case modePeople:
			m.swapPeopleMeetingState()
			m.swapPeopleTextState()
			m.peopleState.directory.Loading = false
			m.peopleState.directory.LoadingMore = false
			m.peopleState.contactLoading = false
			if m.peopleState.level != peopleLevelDirectory {
				if m.peopleState.contact != nil {
					if m.peopleState.level == peopleLevelMeetingDetail &&
						m.meetingState.detail == nil &&
						m.peopleState.selectedContentMessage > 0 {
						m.peopleState.requestID++
						m.peopleState.meetingsErr = nil
						m.meetingState.detailLoading = true
						m.loading = true
						return m, tea.Batch(
							m.startSpinner(),
							m.loadPeopleMeeting(m.peopleState.selectedContentMessage),
						), true
					}
					if m.peopleState.level == peopleLevelActivityMessage &&
						m.messageDetail == nil &&
						m.peopleState.selectedContentMessage > 0 {
						m.peopleState.requestID++
						m.peopleState.activityErr = nil
						m.peopleState.messageLoading = true
						m.loading = true
						return m, tea.Batch(
							m.startSpinner(),
							m.loadPeopleActivityMessage(m.peopleState.selectedContentMessage),
						), true
					}
					if m.peopleState.level == peopleLevelContact &&
						m.peopleState.tab == peopleTabOverview &&
						m.peopleState.relationship.Calendar == nil {
						m.peopleState.requestID++
						if cmd := m.beginPeopleRelationshipLoad(); cmd != nil {
							m.loading = true
							return m, tea.Batch(m.startSpinner(), cmd), true
						}
					}
					if (m.peopleState.tab == peopleTabMeetings &&
						!m.peopleState.meetingsLoaded) ||
						(m.peopleState.tab == peopleTabFiles &&
							!m.peopleState.filesLoaded) ||
						(m.peopleState.tab == peopleTabActivity &&
							!m.peopleState.activityLoaded) {
						updated, cmd := m.activatePeopleTab(m.peopleState.tab)
						return updated, cmd, true
					}
					m.loading = false
					return m, nil, true
				}
				m.peopleState.requestID++
				m.peopleState.err = nil
				m.peopleState.contactLoading = true
				m.loading = true
				spinCmd := m.startSpinner()
				return m, tea.Batch(
					spinCmd,
					m.loadPeopleContact(m.peopleState.participantID),
				), true
			}
			if m.peopleState.directory.Initialized {
				m.loading = false
				return m, nil, true
			}
			m.peopleState.requestID++
			m.peopleState.directory.PaginationRestarted = false
			m.peopleState.err = nil
			m.peopleState.directory.Loading = true
			m.loading = true
			spinCmd := m.startSpinner()
			return m, tea.Batch(spinCmd, m.loadPeopleDirectory("", false)), true
		default:
			m.loading = true
			m.aggregateRequestID++
			statsCmd := m.refreshStats()
			spinCmd := m.startSpinner()
			return m, tea.Batch(spinCmd, m.loadData(), statsCmd), true
		}
	}
	return m, nil, false
}

func (m *Model) activateTextPresentation() tea.Cmd {
	loadCmd := m.textPresentationLoadCmd()
	if loadCmd == nil {
		m.loading = false
		return nil
	}
	m.loading = true
	return tea.Batch(m.startSpinner(), loadCmd)
}

// handleAggregateKeys handles keys in the aggregate and sub-aggregate views.
func (m Model) handleAggregateKeys(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	isSub := m.level == levelDrillDown

	// Handle global keys (quit, help)
	if m2, cmd, handled := m.handleGlobalKeys(msg); handled {
		return m2, cmd
	}

	// Handle list navigation
	if m.navigateList(msg.String(), len(m.rows)) {
		return m, nil
	}

	switch msg.String() {
	// Esc: sub-agg tries goBack() first; top-level clears search
	case keyNameEsc:
		if isSub {
			if len(m.breadcrumbs) > 0 {
				return m.goBack()
			}
			if m.searchQuery != "" {
				return m.clearAggregateSearch()
			}
			return m.goBack()
		}
		// Top-level: clear search filter
		if m.searchQuery != "" {
			return m.clearAggregateSearch()
		}

	// Account selector
	case "A":
		m.openAccountSelector()
		return m, nil

	// Attachment filter
	case "f":
		m.openFilterModal()
		return m, nil

	// Search - activate inline search bar
	case "/":
		return m, m.activateInlineSearch("search")

	// Selection and staging
	case "space", "S", "x", "d":
		return m.handleAggregateSelectionKeys(msg)

	case "a": // Jump to all messages view
		m.transitionBuffer = m.renderView() // Freeze screen until data loads
		m.pushBreadcrumb()
		m.clearAllSelections() // Picked groups are not on the message list.
		// Top-level: allMessages=true (no filter); sub-agg: allMessages=false (preserve drill filter)
		m.allMessages = !isSub
		if !isSub {
			m.filterKey = ""
		}
		m.level = levelMessageList
		m.cursor = 0
		m.scrollOffset = 0
		m.messages = nil // Clear stale messages from previous view
		m.msgListOffset = 0
		m.msgListLoadingMore = false
		m.msgListComplete = false
		m.loading = true
		m.err = nil

		// If there's an active search query, show search results instead of all messages
		if m.searchQuery != "" {
			m.syncSearchScope()
			m.loadRequestID++ // Invalidate stale loadMessages responses
			m.searchRequestID++
			return m, m.loadSearch(m.searchQuery)
		}
		m.loadRequestID++
		return m, m.loadMessages()

	case "D": // Stage every message in the current aggregate row.
		if m.loading || m.inlineSearchLoading {
			return m, nil
		}
		if len(m.rows) == 0 || m.cursor >= len(m.rows) {
			return m, nil
		}
		dctx := m.deletionContext(true)
		dctx.AggregateViewType = m.viewType
		key := m.rows[m.cursor].Key
		dctx.AggregateMatchKey = &key
		dctx.MatchFilter = m.actions.BuildFilterForAggregate(key, dctx)
		return m.stageAllMatchesForDeletionContext(dctx)

	// Drill down - go to message list for selected aggregate
	case keyNameEnter:
		if !m.rowsPending() && len(m.rows) > 0 && m.cursor < len(m.rows) {
			return m.enterDrillDown(m.rows[m.cursor])
		}

	// View switching - 'g' cycles through groupings, Tab also works
	// Sub-agg skips the groupings that can't narrow the list
	case "g", keyNameTab:
		m.cycleViewType(true)
		m.resetViewState()
		m.loading = true
		m.aggregateRequestID++
		return m, m.loadData()

	case "shift+tab":
		m.cycleViewType(false)
		m.resetViewState()
		m.loading = true
		m.aggregateRequestID++
		return m, m.loadData()

	// Lists view: jump directly to List ID aggregates.
	case "l":
		if m.drillFilterKey(query.ViewLists) != "" {
			// Can't sub-aggregate by a dimension that already filters the list.
			return m, nil
		}
		m.viewType = query.ViewLists
		m.resetViewState()
		m.loading = true
		m.aggregateRequestID++
		return m, m.loadData()

	// Time view: jump to Time view, or cycle granularity if already there
	case "t":
		if m.viewType == query.ViewTime {
			m.timeGranularity = (m.timeGranularity + 1) % query.TimeGranularityCount
		} else if !m.canGroupBy(query.ViewTime) {
			return m, nil
		} else {
			m.viewType = query.ViewTime
			m.resetViewState()
		}
		m.loading = true
		m.aggregateRequestID++
		return m, m.loadData()

	// Sorting
	case "s":
		m.sortField = (m.sortField + 1) % 4
		m.loading = true
		m.aggregateRequestID++
		return m, m.loadData()

	case "r", "v":
		if m.sortDirection == query.SortDesc {
			m.sortDirection = query.SortAsc
		} else {
			m.sortDirection = query.SortDesc
		}
		m.loading = true
		m.aggregateRequestID++
		return m, m.loadData()
	}

	return m, nil
}

// rowsPending reports that a load is about to replace the rows on screen, so
// picking or staging from them would act on something the user is leaving.
func (m Model) rowsPending() bool {
	return m.loading || m.inlineSearchLoading
}

// handleAggregateSelectionKeys picks and stages rows in grouped views.
func (m Model) handleAggregateSelectionKeys(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if msg.String() == "x" { // Clear selection
		m.clearAllSelections()
		return m, nil
	}
	if m.rowsPending() {
		return m, nil
	}
	switch msg.String() {
	case "space": // Space to toggle selection
		m.toggleAggregateSelection()
	case "S": // Select all visible
		m.selectVisibleAggregates()
	case "d": // Stage selected aggregates, or the current row.
		if !m.hasSelection() && m.cursor < m.visibleEnd(len(m.rows)) {
			// No selection - select current row first
			m.selection.aggregateKeys[m.rows[m.cursor].Key] = true
		}
		return m.stageForDeletion()
	}
	return m, nil
}

// handleMessageSelectionKeys picks and stages messages in the message list.
func (m Model) handleMessageSelectionKeys(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if msg.String() == "x" { // Clear selection
		m.clearAllSelections()
		return m, nil
	}
	if m.rowsPending() {
		return m, nil
	}
	switch msg.String() {
	case "space": // Space to toggle selection
		if m.cursor < m.visibleEnd(len(m.messages)) {
			id := m.messages[m.cursor].ID
			if m.selection.messageIDs[id] {
				delete(m.selection.messageIDs, id)
			} else {
				m.selection.messageIDs[id] = true
			}
		}
	case "S": // Select all visible (only on-screen items)
		endRow := m.visibleEnd(len(m.messages))
		for i := m.scrollOffset; i < endRow; i++ {
			m.selection.messageIDs[m.messages[i].ID] = true
		}
	case "d": // Stage selected messages, or the current row.
		if !m.hasSelection() && m.cursor < m.visibleEnd(len(m.messages)) {
			// No selection - select current row first
			m.selection.messageIDs[m.messages[m.cursor].ID] = true
		}
		return m.stageForDeletion()
	}
	return m, nil
}

// nextSubGroupView returns the next logical sub-group view type, stepping past
// groupings that can't narrow the list. ok is false when none can.
func (m Model) nextSubGroupView(current query.ViewType) (view query.ViewType, ok bool) {
	return m.openGrouping(defaultSubGroupView(current), 1)
}

// openGrouping returns the first grouping, from view in steps of step, that can
// only narrow the list. ok is false when none can.
func (m Model) openGrouping(view, step query.ViewType) (query.ViewType, bool) {
	for range query.ViewTypeCount {
		if m.canGroupBy(view) {
			return view, true
		}
		view = (view + step) % query.ViewTypeCount
	}
	return view, false
}

// canGroupBy reports whether the list is still unfiltered by view.
func (m Model) canGroupBy(view query.ViewType) bool {
	return m.drillFilterKey(view) == ""
}

// defaultSubGroupView returns the grouping that usually follows current.
// Skips the "Name" variant when drilling from the corresponding email view,
// since an email address almost always maps to exactly one display name.
// The reverse (Name → email) is kept because one name can have multiple emails.
func defaultSubGroupView(current query.ViewType) query.ViewType {
	switch current {
	case query.ViewSenders:
		return query.ViewRecipients // skip SenderNames (redundant from email drill)
	case query.ViewSenderNames:
		return query.ViewRecipients
	case query.ViewRecipients:
		return query.ViewDomains // skip RecipientNames (redundant from email drill)
	case query.ViewRecipientNames:
		return query.ViewDomains
	case query.ViewDomains:
		return query.ViewLabels
	case query.ViewLabels:
		return query.ViewLists
	case query.ViewLists:
		return query.ViewTime
	case query.ViewTime:
		return query.ViewSenders
	default:
		return query.ViewRecipients
	}
}

// handleMessageListKeys handles keys in the message list view.
func (m Model) handleMessageListKeys(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	// Handle global keys (quit, help)
	if m2, cmd, handled := m.handleGlobalKeys(msg); handled {
		return m2, cmd
	}

	// Handle list navigation.
	// NOTE: Unlike handleAggregateKeys, we check for search pagination
	// between navigation and the early return. This is because navigation keys
	// (even when cursor is clamped at the boundary) may need to trigger loading
	// more search results. navigateList only returns true for navigation keys
	// (up/down/j/k/ctrl+n/ctrl+p/pgup/pgdown/home/end/G), so handled=true is safe to use
	// as the gate for pagination checks.
	handled := m.navigateList(msg.String(), len(m.messages))

	// Check if we need to load more deep search results after pgdown
	key := msg.String()
	if (key == keyNamePageDown || key == keyNameCtrlD) &&
		m.searchQuery != "" && m.searchMode == actions.SearchModeDeep &&
		(m.searchTotalCount < 0 || int64(len(m.messages)) < m.searchTotalCount) &&
		!m.searchLoadingMore && !m.loading &&
		m.cursor >= len(m.messages)-1 && len(m.messages) > 0 {
		m.searchLoadingMore = true
		m.searchRequestID++
		spinCmd := m.startSpinner()
		return m, tea.Batch(spinCmd, m.loadSearchWithOffset(m.searchQuery, m.searchOffset, true))
	}

	if handled {
		// Check if navigation requires loading more results (search or list).
		// This fires even when cursor is clamped at the boundary (e.g., pressing
		// down at the last loaded item) so pagination can still trigger.
		if cmd := m.maybeLoadMoreSearchResults(); cmd != nil {
			return m, cmd
		}
		if cmd := m.maybeLoadMoreMessages(); cmd != nil {
			return m, cmd
		}
		return m, nil
	}

	switch msg.String() {
	// Back - clear inner search first, then navigate back
	case keyNameEsc:
		// Clear search only if it was initiated at this level. A valid snapshot
		// restores immediately; an invalidated one reloads the current scope.
		// Inherited search has neither marker, so goBack restores the parent.
		if m.searchQuery != "" && (m.preSearchMessages != nil || m.preSearchSnapshotInvalid) {
			return m.clearMessageListSearch()
		}
		// Invalidate in-flight search responses so they don't write
		// stale message data into the restored parent view.
		m.searchRequestID++
		return m.goBack()

	// Selection and staging
	case "space", "S", "x", "d":
		return m.handleMessageSelectionKeys(msg)

	case "D": // Stage every message matching the current filter/search.
		return m.stageAllMatchesForDeletion()

	// Attachment filter
	case "f":
		m.openFilterModal()
		return m, nil

	// Search - activate inline search bar
	case "/":
		return m, m.activateInlineSearch("search (Tab: deep)")

	// Sub-grouping: switch to aggregate breakdown within current filter
	case keyNameTab:
		if m.hasActiveSemanticSearch() {
			return m, nil
		}
		if m.hasDrillFilter() {
			view, ok := m.nextSubGroupView(m.drillViewType)
			if !ok {
				return m, nil
			}
			m.transitionBuffer = m.renderView() // Freeze screen until data loads

			// Save current state to breadcrumb (including viewType for proper restoration)
			m.pushBreadcrumb()

			// Switch to sub-aggregate view
			m.level = levelDrillDown
			m.viewType = view
			m.cursor = 0
			m.scrollOffset = 0
			m.rows = nil // Clear stale rows from previous view
			m.loading = true
			m.err = nil
			m.clearAllSelections()
			m.selection.aggregateViewType = m.viewType
			m.aggregateRequestID++
			return m, m.loadData()
		}

	// Drill down to message detail
	case keyNameEnter:
		if !m.rowsPending() && len(m.messages) > 0 && m.cursor < len(m.messages) {
			m.transitionBuffer = m.renderView() // Freeze screen until data loads

			// Save current state (include all fields for proper restoration)
			m.pushBreadcrumb()

			// Store pending subject for breadcrumb while loading
			m.pendingDetailSubject = m.messages[m.cursor].Subject
			m.detailMessageIndex = m.cursor // Track which message we're viewing
			m.detailFromThread = false      // Navigate within list messages
			m.messageDetail = nil           // Clear stale detail
			m.detailLineCount = 0           // Reset line count to avoid stale N/M display
			m.detailScroll = 0              // Reset scroll position
			m.level = levelMessageDetail
			m.loading = true
			m.err = nil         // Clear any previous error
			m.detailRequestID++ // Increment to invalidate stale responses
			return m, m.loadMessageDetail(m.messages[m.cursor].ID)
		}

	// Lists sub-grouping: jump directly to sub-aggregate List IDs.
	case "l":
		if m.hasActiveSemanticSearch() {
			return m, nil
		}
		if m.hasDrillFilter() && m.drillFilterKey(query.ViewLists) == "" {
			m.transitionBuffer = m.renderView()
			m.pushBreadcrumb()
			m.level = levelDrillDown
			m.viewType = query.ViewLists
			m.cursor = 0
			m.scrollOffset = 0
			m.rows = nil
			m.loading = true
			m.err = nil
			m.clearAllSelections()
			m.selection.aggregateViewType = m.viewType
			m.aggregateRequestID++
			return m, m.loadData()
		}

	// Time sub-grouping: jump directly to sub-aggregate Time view
	case "t":
		if m.hasActiveSemanticSearch() {
			return m, nil
		}
		if m.hasDrillFilter() && m.canGroupBy(query.ViewTime) {
			m.transitionBuffer = m.renderView()
			m.pushBreadcrumb()
			m.level = levelDrillDown
			m.viewType = query.ViewTime
			m.cursor = 0
			m.scrollOffset = 0
			m.rows = nil
			m.loading = true
			m.err = nil
			m.clearAllSelections()
			m.selection.aggregateViewType = m.viewType
			m.aggregateRequestID++
			return m, m.loadData()
		}

	// Sub-grouping: 'g' switches to aggregate breakdown within current filter (like tab)
	case "g":
		if m.hasActiveSemanticSearch() {
			return m, nil
		}
		view, ok := m.nextSubGroupView(m.drillViewType)
		if m.hasDrillFilter() && !ok {
			return m, nil
		}
		m.transitionBuffer = m.renderView() // Freeze screen until data loads
		if m.hasDrillFilter() {
			// Save current state to breadcrumb (including viewType for proper restoration)
			m.pushBreadcrumb()

			// Switch to sub-aggregate view
			m.level = levelDrillDown
			m.viewType = view
			m.cursor = 0
			m.scrollOffset = 0
			m.rows = nil // Clear stale rows from previous view
			m.loading = true
			m.err = nil
			m.clearAllSelections()
			m.selection.aggregateViewType = m.viewType
			m.aggregateRequestID++
			return m, m.loadData()
		}
		// No drill filter (e.g., All Messages or search results) - go back to aggregate view
		// Clear search state (mirroring goBack behavior)
		m.searchQuery = ""
		m.searchFilter = query.MessageFilter{}
		m.clearAllSelections()
		m.contextStats = nil
		m.level = levelAggregates
		m.cursor = 0
		m.scrollOffset = 0
		m.rows = nil // Clear stale rows from previous view
		m.loading = true
		m.err = nil
		m.aggregateRequestID++
		return m, m.loadData()

	// Sorting - use explicit field list to avoid hidden coupling
	case "s":
		if m.hasActiveSemanticSearch() {
			return m, nil
		}
		msgSortFields := []query.MessageSortField{
			query.MessageSortByDate,
			query.MessageSortBySize,
			query.MessageSortBySubject,
		}
		for i, f := range msgSortFields {
			if f == m.msgSortField {
				m.msgSortField = msgSortFields[(i+1)%len(msgSortFields)]
				break
			}
		}
		return m.reloadSortedMessageList()

	case "r", "v":
		if m.hasActiveSemanticSearch() {
			return m, nil
		}
		if m.msgSortDirection == query.SortDesc {
			m.msgSortDirection = query.SortAsc
		} else {
			m.msgSortDirection = query.SortDesc
		}
		return m.reloadSortedMessageList()

	// View thread
	case "T":
		if !m.rowsPending() && len(m.messages) > 0 && m.cursor < len(m.messages) {
			convID := m.messages[m.cursor].ConversationID
			if convID > 0 {
				m.transitionBuffer = m.renderView() // Freeze screen until data loads

				// Save current state
				m.pushBreadcrumb()

				m.threadConversationID = convID
				m.threadMessages = nil
				m.threadCursor = 0
				m.threadScrollOffset = 0
				m.level = levelThreadView
				m.loading = true
				m.err = nil
				m.loadRequestID++
				return m, m.loadThreadMessages(convID)
			}
		}
	}

	// Check if we should load more search results
	if cmd := m.maybeLoadMoreSearchResults(); cmd != nil {
		return m, cmd
	}

	return m, nil
}

// maybeLoadMoreSearchResults checks if we're near the end of search results and should load more.
func (m *Model) maybeLoadMoreSearchResults() tea.Cmd {
	// Deep search paginates only when the user explicitly reaches the bottom.
	if m.searchQuery == "" || m.searchMode == actions.SearchModeDeep {
		return nil
	}

	// Don't load more if already loading or no more results
	if m.searchLoadingMore || m.loading {
		return nil
	}

	// Don't load more if we have no messages (empty results)
	if len(m.messages) == 0 {
		return nil
	}

	// Check if total count is known and we have all results
	// Note: searchTotalCount == 0 means no results, so we should not load more
	if m.searchTotalCount >= 0 && int64(len(m.messages)) >= m.searchTotalCount {
		return nil
	}

	// Load more when cursor is within 20 rows of the end
	threshold := 20
	if m.cursor >= len(m.messages)-threshold {
		m.searchLoadingMore = true
		m.searchRequestID++
		return m.loadSearchWithOffset(m.searchQuery, m.searchOffset, true)
	}

	return nil
}

// maybeLoadMoreMessages checks if we're near the end of the loaded message list and should load more.
// This enables infinite-scroll pagination for non-search message lists.
func (m *Model) maybeLoadMoreMessages() tea.Cmd {
	// Don't paginate during search — search has its own pagination
	if m.searchQuery != "" {
		return nil
	}

	// Don't load more if already loading
	if m.msgListLoadingMore || m.loading {
		return nil
	}

	// Don't load more if we have no messages (empty results)
	if len(m.messages) == 0 {
		return nil
	}

	// Don't load more if we already know all data has been loaded
	if m.msgListComplete {
		return nil
	}

	// If total loaded messages isn't a multiple of the page size,
	// the last page was short — we've reached the end of the data.
	if len(m.messages)%m.messagePageSize() != 0 {
		return nil
	}

	// Check if contextStats tells us we have all results
	if m.contextStats != nil && m.contextStats.MessageCount > 0 &&
		int64(len(m.messages)) >= m.contextStats.MessageCount {
		return nil
	}
	if m.allMessages && m.stats != nil && m.stats.MessageCount > 0 &&
		int64(len(m.messages)) >= m.stats.MessageCount {
		return nil
	}

	// Load more when cursor is within 20 rows of the end
	threshold := 20
	if m.cursor >= len(m.messages)-threshold {
		m.msgListLoadingMore = true
		m.loadRequestID++
		return m.loadMessagesWithOffset(m.msgListOffset, true)
	}

	return nil
}

// handleMessageDetailKeys handles keys in the message detail view.
func (m Model) handleMessageDetailKeys(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	// When detail search input is active, route keys there first
	if m.detailSearchActive {
		switch msg.String() {
		case keyNameEnter:
			m.detailSearchActive = false
			m.detailSearchQuery = m.detailSearchInput.Value()
			m.findDetailMatches()
			if len(m.detailSearchMatches) > 0 {
				m.detailSearchMatchIndex = 0
				m.scrollToDetailMatch()
			}
			return m, nil
		case keyNameEsc:
			m.detailSearchActive = false
			m.detailSearchInput.SetValue("")
			return m, nil
		default:
			var cmd tea.Cmd
			m.detailSearchInput, cmd = m.detailSearchInput.Update(msg)
			return m, cmd
		}
	}

	// Handle global keys (quit, help) but not when detail search is active
	if !m.detailSearchActive {
		if m2, cmd, handled := m.handleGlobalKeys(msg); handled {
			return m2, cmd
		}
	}

	switch msg.String() {
	// Back to message list or clear detail search
	case keyNameEsc:
		if m.detailSearchQuery != "" {
			m.detailSearchQuery = ""
			m.detailSearchMatches = nil
			m.detailSearchMatchIndex = 0
			return m, nil
		}
		return m.goBack()

	// Detail search
	case "/":
		m.detailSearchActive = true
		m.detailSearchInput = textinput.New()
		m.detailSearchInput.Placeholder = "find in message..."
		m.detailSearchInput.CharLimit = 200
		m.detailSearchInput.SetWidth(50)
		if m.detailSearchQuery != "" {
			m.detailSearchInput.SetValue(m.detailSearchQuery)
		}
		m.detailSearchInput.Focus()
		return m, textinput.Blink

	// Next match
	case "n":
		if m.detailSearchQuery != "" && len(m.detailSearchMatches) > 0 {
			m.detailSearchMatchIndex = (m.detailSearchMatchIndex + 1) % len(m.detailSearchMatches)
			m.scrollToDetailMatch()
		}
		return m, nil

	// Previous match
	case "N":
		if m.detailSearchQuery != "" && len(m.detailSearchMatches) > 0 {
			m.detailSearchMatchIndex--
			if m.detailSearchMatchIndex < 0 {
				m.detailSearchMatchIndex = len(m.detailSearchMatches) - 1
			}
			m.scrollToDetailMatch()
		}
		return m, nil

	// Navigate to previous message in list (left = towards first)
	case "left", "h":
		return m.navigateDetailPrev()

	// Navigate to next message in list (right = towards last)
	case keyNameRight, "l":
		return m.navigateDetailNext()

	// Scroll content
	case "up", "k", keyNameCtrlP:
		// Clamp first in case scroll is out of range after resize
		m.clampDetailScroll()
		if m.detailScroll > 0 {
			m.detailScroll--
		} else {
			return m.showFlash("At top")
		}
	case keyNameDown, "j", keyNameCtrlN:
		// Clamp first in case scroll is out of range after resize
		m.clampDetailScroll()
		maxScroll := max(m.detailLineCount-m.detailPageSize(), 0)
		if m.detailScroll < maxScroll {
			m.detailScroll++
		} else {
			return m.showFlash("At bottom")
		}
	case keyNamePageUp, keyNameCtrlU:
		// Clamp first in case scroll is out of range after resize
		m.clampDetailScroll()
		if m.detailScroll == 0 {
			return m.showFlash("At top")
		}
		m.detailScroll -= m.detailPageSize()
		if m.detailScroll < 0 {
			m.detailScroll = 0
		}
	case keyNamePageDown, keyNameCtrlD:
		// Clamp first in case scroll is out of range after resize
		m.clampDetailScroll()
		maxScroll := max(m.detailLineCount-m.detailPageSize(), 0)
		if m.detailScroll >= maxScroll {
			return m.showFlash("At bottom")
		}
		m.detailScroll += m.detailPageSize()
		m.clampDetailScroll()
	case keyNameHome, "g":
		m.detailScroll = 0
	case keyNameEnd, "G":
		m.detailScroll = max(m.detailLineCount-m.detailPageSize(), 0)

	// View thread
	case "T":
		if m.messageDetail != nil && m.messageDetail.ConversationID > 0 {
			m.transitionBuffer = m.renderView() // Freeze screen until data loads

			// Save current state
			m.pushBreadcrumb()

			m.threadConversationID = m.messageDetail.ConversationID
			m.threadMessages = nil
			m.threadCursor = 0
			m.threadScrollOffset = 0
			m.level = levelThreadView
			m.loading = true
			m.err = nil
			m.loadRequestID++
			return m, m.loadThreadMessages(m.messageDetail.ConversationID)
		}

	// Save the current email to the TUI process's working directory.
	case "s":
		if m.loading || m.savingMessage {
			return m, nil
		}
		if m.messageDetail == nil {
			return m.showFlash("No message to save")
		}
		m.savingMessage = true
		return m, m.actions.SaveMessage(m.messageDetail)

	// Export attachments
	case "e":
		if m.messageDetail != nil && len(m.messageDetail.Attachments) > 0 {
			m.modal = modalExportAttachments
			m.modalCursor = 0
			// Initialize selection: all attachments selected by default
			m.exportSelection = make(map[int]bool)
			for i := range m.messageDetail.Attachments {
				m.exportSelection[i] = true
			}
			m.exportCursor = 0
		} else {
			return m.showFlash("No attachments to export")
		}
	}

	return m, nil
}

// handleThreadViewKeys handles keys in the thread view.
func (m Model) handleThreadViewKeys(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	// Handle global keys (quit, help)
	if m2, cmd, handled := m.handleGlobalKeys(msg); handled {
		return m2, cmd
	}

	switch msg.String() {
	// Back to previous view
	case keyNameEsc:
		return m.goBack()

	// Navigation
	case "up", "k", keyNameCtrlP:
		if m.threadCursor > 0 {
			m.threadCursor--
			m.ensureThreadCursorVisible()
		}
	case keyNameDown, "j", keyNameCtrlN:
		if m.threadCursor < len(m.threadMessages)-1 {
			m.threadCursor++
			m.ensureThreadCursorVisible()
		}
	case keyNamePageUp, keyNameCtrlU:
		step := m.visibleRows()
		m.threadCursor -= step
		m.threadScrollOffset -= step
		if m.threadCursor < 0 {
			m.threadCursor = 0
		}
		if m.threadScrollOffset < 0 {
			m.threadScrollOffset = 0
		}
	case keyNamePageDown, keyNameCtrlD:
		step := m.visibleRows()
		itemCount := len(m.threadMessages)
		m.threadCursor += step
		m.threadScrollOffset += step
		if m.threadCursor >= itemCount {
			m.threadCursor = itemCount - 1
		}
		if m.threadCursor < 0 {
			m.threadCursor = 0
		}
		maxScroll := max(itemCount-m.visibleRows(), 0)
		if m.threadScrollOffset > maxScroll {
			m.threadScrollOffset = maxScroll
		}
	case keyNameHome:
		m.threadCursor = 0
		m.threadScrollOffset = 0
	case keyNameEnd, "G":
		m.threadCursor = max(len(m.threadMessages)-1, 0)
		m.ensureThreadCursorVisible()

	// View message detail
	case keyNameEnter:
		if len(m.threadMessages) > 0 && m.threadCursor < len(m.threadMessages) {
			m.transitionBuffer = m.renderView() // Freeze screen until data loads

			// Save current thread view state
			m.pushBreadcrumb()

			// Load message detail
			m.pendingDetailSubject = m.threadMessages[m.threadCursor].Subject
			m.detailMessageIndex = m.threadCursor
			m.detailFromThread = true // Navigate within thread messages
			m.messageDetail = nil
			m.detailLineCount = 0
			m.detailScroll = 0
			m.level = levelMessageDetail
			m.loading = true
			m.err = nil
			m.detailRequestID++
			return m, m.loadMessageDetail(m.threadMessages[m.threadCursor].ID)
		}
	}

	return m, nil
}

func (m Model) handleModalKeys(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch m.modal {
	case modalDeleteConfirm:
		return m.handleDeleteConfirmKeys(msg)
	case modalDeleteResult:
		return m.handleDeleteResultKeys(msg)
	case modalQuitConfirm:
		return m.handleQuitConfirmKeys(msg)
	case modalAccountSelector:
		return m.handleAccountSelectorKeys(msg)
	case modalFilterToggle:
		return m.handleFilterToggleKeys(msg)
	case modalExportAttachments:
		return m.handleExportAttachmentsKeys(msg)
	case modalExportResult:
		return m.handleExportResultKeys(msg)
	case modalError:
		return m.handleErrorKeys(msg)
	case modalHelp:
		return m.handleHelpKeys(msg)
	case modalNone:
		// no modal active; fall through to nil return
	}
	return m, nil
}

func (m Model) handleDeleteConfirmKeys(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "y", "Y":
		return m.confirmDeletion()
	case "n", "N", keyNameEsc:
		m.modal = modalNone
		m.pendingManifest = nil
	}
	return m, nil
}

// retryModal closes the open box and repeats what failed when r is pressed on
// a box that offers it.
func (m Model) retryModal(msg tea.KeyPressMsg) (Model, tea.Cmd, bool) {
	retry := m.modalRetry
	if retry == nil || msg.String() != "r" {
		return m, nil, false
	}
	m.modal = modalNone
	m.modalRetry = nil
	m.modalResultTitle = ""
	m.modalResult = ""
	m.err = nil
	cmd := retry(&m)
	return m, cmd, true
}

func (m Model) handleDeleteResultKeys(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if updated, cmd, ok := m.retryModal(msg); ok {
		return updated, cmd
	}
	// Any other key dismisses the result
	m.modal = modalNone
	m.modalResult = ""
	return m, nil
}

func (m Model) handleQuitConfirmKeys(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "y", "Y", keyNameEnter:
		m.quitting = true
		return m, tea.Quit
	case "n", "N", keyNameEsc, "q":
		m.modal = modalNone
	}
	return m, nil
}

func (m Model) handleAccountSelectorKeys(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	options := m.selectorOptions()
	maxIdx := len(options) - 1
	switch msg.String() {
	case "up", "k", keyNameCtrlP:
		if m.modalCursor > 0 {
			m.modalCursor--
		}
	case keyNameDown, "j", keyNameCtrlN:
		if m.modalCursor < maxIdx {
			m.modalCursor++
		}
	case keyNameEnter:
		// Apply selection with bounds check
		if m.modalCursor < 0 || m.modalCursor > maxIdx {
			m.modalCursor = 0
		}
		selected := options[m.modalCursor]
		switch m.mode {
		case modeMeetings:
			m.meetingState.sourceID = selected.accountID
		case modeTexts:
			m.textState.sourceID = selected.accountID
			m.nextTextRequestID()
		case modeEmail:
			previous := m.sourceScope
			switch selected.kind {
			case scopeOptionAll:
				m.sourceScope = allSourceScope()
			case scopeOptionVirtual:
				m.sourceScope = virtualSourceScope(*selected.virtualAccount)
			case scopeOptionAccount:
				m.sourceScope = accountSourceScope(selected.accountID)
			case scopeOptionCollection:
				m.sourceScope = collectionSourceScope(selected.collection)
			}
			if !previous.matches(selected) {
				m.invalidateSourceScope()
			}
		case modePeople, modeTimeline, modeCount:
		}
		m.modal = modalNone
		m.loading = true
		if m.mode == modeMeetings {
			m.meetingState.requestID++
			m.meetingState.searchRequestID++
			m.meetingState.listOffset = 0
			m.meetingState.listComplete = false
			m.meetingState.listLoadingMore = false
			m.meetingState.listLoading = false
			m.meetingState.searchLoading = false
			m.meetingState.searchOffset = 0
			m.meetingState.searchComplete = false
			m.meetingState.cursor = 0
			m.meetingState.scrollOffset = 0
			// A pre-search snapshot belongs to the previous source and must
			// never be restored after the source changes.
			m.meetingState.preSearch = nil
			if m.meetingState.searchQuery != "" {
				m.meetingState.searchSnapshotInvalid = true
				m.meetingState.searchLoading = true
				spinCmd := m.startSpinner()
				return m, tea.Batch(
					spinCmd,
					m.loadMeetingSearch(m.meetingState.searchQuery, 0, false),
				)
			}
			m.meetingState.searchSnapshotInvalid = true
			m.meetingState.listLoading = true
			return m, m.loadMeetingMessages()
		}
		if m.mode == modeTexts {
			return m, m.activateTextPresentation()
		}
		m.aggregateRequestID++
		statsCmd := m.refreshStats()
		return m, tea.Batch(m.loadData(), statsCmd)
	case keyNameEsc:
		m.modal = modalNone
	}
	return m, nil
}

// filterOptionCount is the number of toggleable options in the filter modal.
const filterOptionCount = 2

func (m Model) handleFilterToggleKeys(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "up", "k", keyNameCtrlP:
		if m.modalCursor > 0 {
			m.modalCursor--
		}
	case keyNameDown, "j", keyNameCtrlN:
		if m.modalCursor < filterOptionCount-1 {
			m.modalCursor++
		}
	case "space", "x":
		// Toggle the checkbox at current cursor
		switch m.modalCursor {
		case 0:
			m.filters.attachmentsOnly = !m.filters.attachmentsOnly
		case 1:
			m.filters.hideDeletedFromSource = !m.filters.hideDeletedFromSource
		}
	case keyNameEnter, keyNameEsc:
		return m.applyFilters()
	}
	return m, nil
}

// applyFilters closes the filter modal and reloads the view. Unchanged filters
// leave search results on screen, along with the picks among them.
func (m Model) applyFilters() (tea.Model, tea.Cmd) {
	m.modal = modalNone
	if m.level == levelMessageList && m.searchQuery != "" &&
		m.searchFilter.WithAttachmentsOnly == m.filters.attachmentsOnly &&
		m.searchFilter.HideDeletedFromSource == m.filters.hideDeletedFromSource {
		statsCmd := m.refreshStats()
		return m, statsCmd
	}
	m.loading = true

	if m.level == levelMessageList || m.level == levelDrillDown {
		m.syncDrillCheckboxes()
	}

	if m.level == levelMessageList {
		if m.searchQuery != "" {
			m.invalidatePreSearchSnapshot()
			m.syncSearchScope()
			m.searchLoadingMore = false
			m.loadRequestID++ // Invalidate normal list loads before replacing ranked results.
			m.searchRequestID++
			m.prepareSearchReplacement()
			statsCmd := m.refreshStats()
			return m, tea.Batch(m.loadSearch(m.searchQuery), statsCmd)
		}
		m.loadRequestID++
		statsCmd := m.refreshStats()
		return m, tea.Batch(m.loadMessages(), statsCmd)
	}
	m.aggregateRequestID++
	statsCmd := m.refreshStats()
	return m, tea.Batch(m.loadData(), statsCmd)
}

// syncDrillCheckboxes keeps drillFilter in step with the global checkboxes so
// drill-down and sub-aggregate reloads use them. Rows and picks made under other
// values are dropped, so a failed reload leaves nothing to stage.
func (m *Model) syncDrillCheckboxes() {
	if m.drillFilter.WithAttachmentsOnly != m.filters.attachmentsOnly ||
		m.drillFilter.HideDeletedFromSource != m.filters.hideDeletedFromSource {
		m.rows, m.messages = nil, nil
		m.contextStats = nil // The reload counts again.
		m.clearAllSelections()
	}
	m.drillFilter.WithAttachmentsOnly = m.filters.attachmentsOnly
	m.drillFilter.HideDeletedFromSource = m.filters.hideDeletedFromSource
}

func (m Model) handleExportAttachmentsKeys(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if m.messageDetail == nil || len(m.messageDetail.Attachments) == 0 {
		m.modal = modalNone
		return m, nil
	}
	maxIdx := len(m.messageDetail.Attachments) - 1
	switch msg.String() {
	case "up", "k", keyNameCtrlP:
		if m.exportCursor > 0 {
			m.exportCursor--
		}
	case keyNameDown, "j", keyNameCtrlN:
		if m.exportCursor < maxIdx {
			m.exportCursor++
		}
	case "space": // Space toggles selection
		m.exportSelection[m.exportCursor] = !m.exportSelection[m.exportCursor]
	case "a": // Select all
		for i := range m.messageDetail.Attachments {
			m.exportSelection[i] = true
		}
	case "n": // Select none
		for i := range m.messageDetail.Attachments {
			m.exportSelection[i] = false
		}
	case keyNameEnter:
		return m.exportAttachments()
	case "d":
		return m.startAttachmentAction(m.actions.DownloadAttachment(m.messageDetail.Attachments[m.exportCursor]))
	case "o":
		return m.startAttachmentAction(m.actions.OpenAttachment(m.messageDetail.Attachments[m.exportCursor]))
	case keyNameEsc:
		m.modal = modalNone
		m.exportSelection = nil
	}
	return m, nil
}

func (m Model) startAttachmentAction(cmd tea.Cmd) (tea.Model, tea.Cmd) {
	m.modal = modalNone
	m.loading = true
	m.exportSelection = nil
	return m, cmd
}

func (m Model) handleExportResultKeys(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if updated, cmd, ok := m.retryModal(msg); ok {
		return updated, cmd
	}
	// Any other key closes the result modal
	m.modal = modalNone
	m.modalResultTitle = ""
	m.modalResult = ""
	return m, nil
}

func (m Model) handleErrorKeys(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if updated, cmd, ok := m.retryModal(msg); ok {
		return updated, cmd
	}
	// Any other key dismisses the error modal
	m.modal = modalNone
	m.modalResult = ""
	m.err = nil
	return m, nil
}

func (m Model) handleHelpKeys(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case keyNameDown, "j", keyNameCtrlN:
		m.helpScroll++
	case "up", "k", keyNameCtrlP:
		if m.helpScroll > 0 {
			m.helpScroll--
		}
	case keyNamePageDown:
		m.helpScroll += 10
	case keyNamePageUp:
		m.helpScroll -= 10
		if m.helpScroll < 0 {
			m.helpScroll = 0
		}
	default:
		// Any other key closes help
		m.modal = modalNone
		m.helpScroll = 0
		return m, nil
	}
	// Clamp scroll to prevent overscroll
	if maxScroll := len(m.activeHelpLines()) - m.helpMaxVisible(); maxScroll > 0 {
		if m.helpScroll > maxScroll {
			m.helpScroll = maxScroll
		}
	} else {
		m.helpScroll = 0
	}
	return m, nil
}

// cycleViewType cycles the view type forward or backward through the groupings
// that can narrow the list.
func (m *Model) cycleViewType(forward bool) {
	step := query.ViewType(1)
	if !forward {
		step = query.ViewTypeCount - 1
	}
	m.viewType, _ = m.openGrouping((m.viewType+step)%query.ViewTypeCount, step)
}

// resetViewState resets cursor and selection state after a view type change.
func (m *Model) resetViewState() {
	m.selection.aggregateKeys = make(map[string]bool)
	m.selection.aggregateViewType = m.viewType
	m.cursor = 0
	m.scrollOffset = 0
}

// setDrillFilterForView sets the appropriate filter field on drillFilter based on the current viewType.
func (m *Model) setDrillFilterForView(key string) {
	switch m.viewType {
	case query.ViewNoStats:
		return // This sentinel is not an aggregate view to drill into.
	case query.ViewSenders:
		m.drillFilter.Sender = key
		if key == "" {
			m.drillFilter.SetEmptyTarget(query.ViewSenders)
		}
	case query.ViewSenderNames:
		m.drillFilter.SenderName = key
		if key == "" {
			m.drillFilter.SetEmptyTarget(query.ViewSenderNames)
		}
	case query.ViewRecipients:
		m.drillFilter.Recipient = key
		if key == "" {
			m.drillFilter.SetEmptyTarget(query.ViewRecipients)
		}
	case query.ViewRecipientNames:
		m.drillFilter.RecipientName = key
		if key == "" {
			m.drillFilter.SetEmptyTarget(query.ViewRecipientNames)
		}
	case query.ViewDomains:
		m.drillFilter.Domain = key
		if key == "" {
			m.drillFilter.SetEmptyTarget(query.ViewDomains)
		}
	case query.ViewLabels:
		m.drillFilter.Label = key
		if key == "" {
			m.drillFilter.SetEmptyTarget(query.ViewLabels)
		}
	case query.ViewLists:
		m.drillFilter.ListID = key
	case query.ViewTime:
		m.drillFilter.TimeRange.Period = key
		m.drillFilter.TimeRange.Granularity = m.timeGranularity
	case query.ViewTypeCount:
		// Sentinel for enum length; not a real view.
	}
}

// enterDrillDown handles the drill-down from aggregate view to message list.
func (m Model) enterDrillDown(row query.AggregateRow) (tea.Model, tea.Cmd) {
	isSub := m.level == levelDrillDown

	m.transitionBuffer = m.renderView() // Freeze screen until data loads
	m.pushBreadcrumb()
	m.clearPreSearchSnapshot()

	m.contextStats = &query.TotalStats{
		MessageCount:    row.Count,
		TotalSize:       row.TotalSize,
		AttachmentSize:  row.AttachmentSize,
		AttachmentCount: row.AttachmentCount,
	}

	if !isSub {
		// Top-level: create fresh drill filter
		m.drillViewType = m.viewType
		m.drillFilter = query.MessageFilter{
			WithAttachmentsOnly:   m.filters.attachmentsOnly,
			HideDeletedFromSource: m.filters.hideDeletedFromSource,
			TimeRange:             query.TimeRange{Granularity: m.timeGranularity},
		}
		m.sourceScope.apply(&m.drillFilter)
	}

	// Set filter field on drillFilter (accumulates for sub-agg)
	m.setDrillFilterForView(row.Key)

	m.filterKey = row.Key
	m.allMessages = false
	m.level = levelMessageList
	m.cursor, m.scrollOffset = 0, 0
	m.messages = nil // Clear stale messages from previous drill-down
	m.msgListOffset = 0
	m.msgListLoadingMore = false
	m.msgListComplete = false
	m.loading = true
	m.err = nil

	m.clearAllSelections() // The parent view's picks stay in its breadcrumb.

	// Invalidate in-flight search responses from the aggregate level.
	m.searchRequestID++

	// Preserve search query through drill-down so the message list
	// shows only messages matching both the drill filter and the search.
	if m.searchQuery != "" {
		m.syncSearchScope()
		m.loadRequestID++ // Invalidate stale loadMessages responses
		m.searchRequestID++
		return m, m.loadSearch(m.searchQuery)
	}

	m.loadRequestID++
	return m, m.loadMessages()
}

func (m *Model) openAccountSelector() {
	m.modal = modalAccountSelector
	m.modalCursor = 0 // Default to "All Accounts" / "All Sources"
	options := m.selectorOptions()
	for i, option := range options {
		if m.mode == modeEmail {
			if m.sourceScope.matches(option) {
				m.modalCursor = i
				break
			}
		} else if option.kind == scopeOptionAll && m.mode == modeMeetings && m.meetingState.sourceID == nil {
			m.modalCursor = i
		} else if option.kind == scopeOptionAll && m.mode == modeTexts && m.textState.sourceID == nil {
			m.modalCursor = i
		} else if option.accountID != nil {
			selectedID := m.textState.sourceID
			if m.mode == modeMeetings {
				selectedID = m.meetingState.sourceID
			}
			if selectedID != nil && *selectedID == *option.accountID {
				m.modalCursor = i
				break
			}
		}
	}
	// Clamp to valid range in case accounts list changed
	if m.modalCursor >= len(options) {
		m.modalCursor = 0
	}
}

func (m *Model) invalidateSourceScope() {
	m.deletionRequestID++
	m.finishDeletionResolution()
	m.aggregateRequestID++
	m.statsRequestID++
	m.loadRequestID++
	m.detailRequestID++
	m.searchRequestID++
	m.presentationGeneration++
	m.invalidatePreSearchSnapshot()
	m.resetEmailNavigation()
}

// resetEmailNavigation returns Email to its root while retaining display preferences.
func (m *Model) resetEmailNavigation() {
	m.viewState = viewState{
		viewType:         m.viewType,
		timeGranularity:  m.timeGranularity,
		sortField:        m.sortField,
		sortDirection:    m.sortDirection,
		msgSortField:     m.msgSortField,
		msgSortDirection: m.msgSortDirection,
		selection: selectionState{
			aggregateKeys:     make(map[string]bool),
			aggregateViewType: m.viewType,
			messageIDs:        make(map[int64]bool),
		},
	}
	m.breadcrumbs = nil
	m.stats = nil
	m.parkedMessageReaders[modeEmail] = messageReaderState{}
	m.restorePosition = false
}

func (m *Model) openFilterModal() {
	m.modal = modalFilterToggle
	m.modalCursor = 0
}

// exitInlineSearchMode resets inline search UI state without changing filter state.
func (m *Model) exitInlineSearchMode() {
	m.inlineSearchActive = false
	m.inlineSearchLoading = false
	m.inlineSearchError = ""
	m.resetInlineSearchHistoryNavigation()
}

func (m *Model) resetInlineSearchHistoryNavigation() {
	m.searchHistoryIndex = -1
	m.searchHistoryDraft = ""
}

func (m *Model) recordInlineSearch(queryStr string) {
	if queryStr == "" || len(m.searchHistory) > 0 && m.searchHistory[len(m.searchHistory)-1] == queryStr {
		return
	}
	m.searchHistory = append(m.searchHistory, queryStr)
	if len(m.searchHistory) > inlineSearchHistoryLimit {
		m.searchHistory = append([]string(nil), m.searchHistory[len(m.searchHistory)-inlineSearchHistoryLimit:]...)
	}
}

// clearSearchState clears search query and invalidates pending requests.
// Leaving a search also drops selections made among its results.
func (m *Model) clearSearchState() {
	if m.searchQuery != "" {
		m.clearAllSelections()
	}
	m.searchQuery = ""
	m.searchRequestID++
	m.contextStats = nil
}

// prepareSearchReplacement removes results and presentation state tied to the
// previous search mode or filter before a non-append search starts. Selections
// go too, so "d" cannot stage something the new results do not show as picked.
func (m *Model) prepareSearchReplacement() {
	m.clearAllSelections()
	m.messages = nil
	m.contextStats = nil
	m.cursor = 0
	m.scrollOffset = 0
	m.searchOffset, m.searchTotalCount = 0, 0
	m.searchLoadingMore, m.searchFailed = false, false
}

// reloadSortedMessageList reloads the message list after its sort changes.
func (m Model) reloadSortedMessageList() (tea.Model, tea.Cmd) {
	m.loading = true
	m.err = nil       // Clear any previous error
	m.loadRequestID++ // Invalidate stale loadMessages responses
	if m.searchQuery == "" {
		return m, m.loadMessages()
	}
	// The list saved before a search is in the old order. A search carried in
	// from a grouped view saved none, and Esc must still go back from it.
	if m.preSearchMessages != nil {
		m.invalidatePreSearchSnapshot()
	}
	m.searchRequestID++
	spinCmd := m.startSpinner()
	// If the load fails, old rows left behind would take pages in the new order.
	m.prepareSearchReplacement()
	return m, tea.Batch(spinCmd, m.loadSearch(m.searchQuery))
}

// reloadCurrentView triggers a data reload based on the current level.
func (m Model) reloadCurrentView() (tea.Model, tea.Cmd) {
	m.loading = true
	if m.level == levelMessageList {
		m.loadRequestID++
		return m, m.loadMessages()
	}
	m.aggregateRequestID++
	return m, m.loadData()
}

// clearAggregateSearch drops a grouped view's search and reloads its groups.
func (m Model) clearAggregateSearch() (tea.Model, tea.Cmd) {
	m.searchQuery = ""
	m.clearAllSelections()
	m.contextStats = nil
	m.searchInput.SetValue("")
	return m.reloadCurrentView()
}

// commitInlineSearch finalizes the search and exits inline mode.
func (m Model) commitInlineSearch() (tea.Model, tea.Cmd) {
	queryStr := m.searchInput.Value()
	if err := m.searchInputValidationError(queryStr); err != nil {
		m.inlineSearchLoading = false
		m.inlineSearchError = err.Error()
		return m, m.reportActionCmd("error_shown", "kind", "search")
	}
	aggregateReloadNeeded := (m.level == levelAggregates || m.level == levelDrillDown) &&
		(queryStr != m.searchQuery || m.inlineSearchLoading)
	m.recordInlineSearch(queryStr)
	m.exitInlineSearchMode()

	if queryStr == "" {
		// Empty search clears filter - restore from snapshot if available
		m.clearSearchState()
		if m.level == levelMessageList && !m.preSearchSnapshotInvalid && m.preSearchMessages != nil {
			m.restorePreSearchSnapshot()
			return m, nil
		}
		return m.reloadPreSearchView()
	}

	m.submittedQuery = queryStr
	m.searchQuery = queryStr
	// In message list view, execute search to show results
	if m.level == levelMessageList {
		m.syncSearchScope()
		m.searchRequestID++
		m.loading = true
		spinCmd := m.startSpinner()
		m.prepareSearchReplacement()
		return m, tea.Batch(spinCmd, m.loadSearch(queryStr))
	}
	if aggregateReloadNeeded {
		m.clearAllSelections()
		m.aggregateRequestID++
		m.inlineSearchLoading = true
		spinCmd := m.startSpinner()
		return m, tea.Batch(spinCmd, m.loadData())
	}
	// Aggregate rows already match the committed debounced search.
	m.submittedQuery = ""
	if !m.aggregateLoadFailed && len(m.rows) == 0 && strings.TrimSpace(queryStr) != "" {
		return m, m.reportActionCmd("search_empty", "search_type", "text")
	}
	return m, nil
}

func (m Model) searchInputValidationError(queryStr string) error {
	if queryStr == "" {
		return nil
	}
	parsed := search.ParseWithOR(queryStr, m.searchMode != actions.SearchModeSemantic)
	if err := parsed.Err(); err != nil {
		return fmt.Errorf("invalid search query: %w", err)
	}
	if m.searchMode == actions.SearchModeSemantic && len(parsed.TextTerms) == 0 {
		return errors.New("semantic search requires free text")
	}
	return nil
}

// cancelInlineSearch cancels the search and restores previous state.
func (m Model) cancelInlineSearch() (tea.Model, tea.Cmd) {
	m.exitInlineSearchMode()
	m.searchInput.SetValue("")
	m.clearSearchState()

	if m.level == levelMessageList && !m.preSearchSnapshotInvalid && m.preSearchMessages != nil {
		m.restorePreSearchSnapshot()
		return m, nil
	}
	return m.reloadPreSearchView()
}

// clearMessageListSearch clears an active search in message list view and restores previous state.
func (m Model) clearMessageListSearch() (tea.Model, tea.Cmd) {
	m.clearSearchState()
	m.searchFilter = query.MessageFilter{}
	m.searchInput.SetValue("")

	if !m.preSearchSnapshotInvalid && m.preSearchMessages != nil {
		m.restorePreSearchSnapshot()
		return m, nil
	}
	return m.reloadPreSearchView()
}

// reloadPreSearchView loads the view again when no saved rows can be restored.
// A message list opened from searched groups runs the group's search again.
func (m Model) reloadPreSearchView() (tea.Model, tea.Cmd) {
	inheritedQuery, inheritedMode := m.preSearchQuery, m.preSearchMode
	m.clearPreSearchSnapshot()
	if m.level != levelMessageList || inheritedQuery == "" {
		return m.reloadCurrentView()
	}
	m.searchQuery, m.searchMode = inheritedQuery, inheritedMode
	m.syncSearchScope()
	m.prepareSearchReplacement()
	return m.reloadIfPending(true)
}

// restorePreSearchSnapshot restores the cached message list state from before
// the search began, avoiding a re-query. No async work is needed, so callers
// pair it with a nil command.
func (m *Model) restorePreSearchSnapshot() {
	m.messages = m.preSearchMessages
	m.cursor = m.preSearchCursor
	m.scrollOffset = m.preSearchScrollOffset
	m.contextStats = m.preSearchContextStats
	m.loading = false
	m.searchLoadingMore = false
	m.inlineSearchLoading = false
	m.searchOffset = 0
	m.searchTotalCount = 0
	m.searchQuery = m.preSearchQuery
	m.searchMode = m.preSearchMode
	if m.searchQuery != "" {
		// The saved rows are matches carried in from a grouped view, so
		// sorting and later pages must search for them again.
		m.syncSearchScope()
		m.searchOffset = len(m.messages)
		m.searchTotalCount = m.preSearchTotalCount
	}
	m.clearPreSearchSnapshot()
}

func (m *Model) invalidatePreSearchSnapshot() {
	m.preSearchMessages = nil
	m.preSearchContextStats = nil
	m.preSearchSnapshotInvalid = true
}

func (m *Model) clearPreSearchSnapshot() {
	m.preSearchMessages, m.preSearchContextStats = nil, nil
	m.preSearchQuery, m.preSearchMode, m.preSearchTotalCount = "", actions.SearchModeFast, 0
	m.preSearchSnapshotInvalid = false
}

func (m *Model) activateInlineSearch(placeholder string) tea.Cmd {
	m.submittedQuery = ""
	// Snapshot current message list so Esc can restore instantly.
	// Only take a snapshot if we don't already have one (re-searches
	// keep the original snapshot). This also handles inherited search
	// from aggregate drill-down: the first local / captures the
	// inherited results so Esc can restore them.
	if m.level == levelMessageList && !m.preSearchSnapshotInvalid && m.preSearchMessages == nil {
		m.preSearchMessages = m.messages
		m.preSearchCursor = m.cursor
		m.preSearchScrollOffset = m.scrollOffset
		m.preSearchQuery = m.searchQuery
		m.preSearchMode = m.searchMode
		m.preSearchTotalCount = m.searchTotalCount
		// Deep copy stats to avoid aliasing with mutations during search
		if m.contextStats != nil {
			tmp := *m.contextStats
			m.preSearchContextStats = &tmp
		} else {
			m.preSearchContextStats = nil
		}
	}
	m.inlineSearchActive = true
	m.searchMode = actions.SearchModeFast
	if m.mode == modeEmail && m.level == levelMessageList {
		m.searchInput.Placeholder = m.searchPlaceholder()
	} else {
		m.searchInput.Placeholder = placeholder
	}
	m.searchInput.SetValue("") // Clear previous search
	m.resetInlineSearchHistoryNavigation()
	m.searchInput.Focus()
	return textinput.Blink
}

func (m *Model) toggleAggregateSelection() {
	if m.cursor < m.visibleEnd(len(m.rows)) {
		key := m.rows[m.cursor].Key
		if m.selection.aggregateKeys[key] {
			delete(m.selection.aggregateKeys, key)
		} else {
			m.selection.aggregateKeys[key] = true
		}
	}
}

func (m *Model) selectVisibleAggregates() {
	endRow := m.visibleEnd(len(m.rows))
	for i := m.scrollOffset; i < endRow; i++ {
		m.selection.aggregateKeys[m.rows[i].Key] = true
	}
}

func (m *Model) clearAllSelections() {
	m.selection.aggregateKeys = make(map[string]bool)
	m.selection.messageIDs = make(map[int64]bool)
}
