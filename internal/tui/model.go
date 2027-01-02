// Package tui provides a terminal user interface for msgvault.
package tui

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"slices"
	"strings"
	"time"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"go.kenn.io/msgvault/internal/deletion"
	"go.kenn.io/msgvault/internal/peoplebrowser"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/tui/actions"
	"go.kenn.io/msgvault/internal/tui/contactform"
	"go.kenn.io/msgvault/internal/tui/directory"
	"go.kenn.io/msgvault/internal/tui/render"
	"go.kenn.io/msgvault/internal/tui/settings"
	"go.kenn.io/msgvault/internal/update"
	"go.kenn.io/msgvault/internal/vector"
)

// defaultAggregateLimit is the maximum number of aggregate rows to load for display.
// The true total count is obtained via TotalUnique (COUNT(*) OVER()), so the
// footer can show "N of M" even when M exceeds this limit. This limit only
// affects how many rows are available for scrolling in the UI.
const defaultAggregateLimit = 50000

// safeCmdWithPanic wraps an async operation with panic recovery.
// The errMsg function converts a panic value into the appropriate message type.
// This eliminates boilerplate panic recovery code in all async data loading commands.
func safeCmdWithPanic(fn func() tea.Msg, errMsg func(any) tea.Msg) tea.Cmd {
	return func() (msg tea.Msg) {
		defer func() {
			if r := recover(); r != nil {
				msg = errMsg(r)
			}
		}()
		return fn()
	}
}

// defaultThreadMessageLimit is the maximum number of messages to load in a thread view.
const defaultThreadMessageLimit = 1000

// Options configuration for TUI.
type Options struct {
	// ReportScreen posts a fixed screen name through the selected daemon.
	ReportScreen func(context.Context, string) error
	// ReportAction posts fixed action properties through the selected daemon.
	ReportAction func(context.Context, string, string, string) error
	DataDir      string
	ExportDir    string
	Version      string
	// Distribution names who distributes the binary. When a package manager
	// owns it, the update notice points at that package manager.
	Distribution string

	// AggregateLimit overrides the maximum number of aggregate rows to load.
	// Zero uses the default (50,000).
	AggregateLimit int

	// ThreadMessageLimit overrides the maximum number of messages in a thread view.
	// Zero uses the default (1,000).
	ThreadMessageLimit int

	// TextEngine provides text message query operations.
	// When non-nil, Texts participates in the top-level mode cycle.
	TextEngine query.TextEngine

	// PeopleBackend provides the People directory and contact workspace.
	// When nil, the People mode is skipped.
	PeopleBackend peoplebrowser.Backend

	// LocalTimezone is the IANA name of the system zone that Go reports as
	// "Local"; empty when unknown.
	LocalTimezone string

	// DisplayLocation is the zone for message and People dates; nil shows stored times.
	DisplayLocation *time.Location

	// Timeline enables the daemon-composed Timeline mode when available.
	Timeline TimelineBackend

	// ManifestSaver saves staged deletion manifests. When nil, manifests are
	// saved under DataDir for tests or direct embedding.
	ManifestSaver actions.DeletionManifestSaver

	// AttachmentReader opens attachment content streams. When nil, exports read
	// from DataDir/attachments for tests or direct embedding.
	AttachmentReader actions.AttachmentReader

	// SemanticSearch enables the third TUI search mode. Callers should only set
	// it after the daemon reports that vector search is configured.
	SemanticSearch query.SemanticMessageSearcher

	// RemoteDaemon marks a TUI attached to a configured remote daemon, whose
	// configuration commands must run on the daemon host.
	RemoteDaemon bool

	// AnalyticsNotice, when non-empty, is shown on the info line while
	// aggregate views load. It explains slow first queries (for example,
	// the daemon falling back to live SQL because no analytics cache is
	// built for the archive).
	AnalyticsNotice string

	// SettingsBackend reads and writes the same daemon-owned settings catalog
	// used by the Web UI. When nil, the Settings surface reports unavailable.
	SettingsBackend settings.Backend

	// CollectionScopeLister optionally supplies named Email source scopes. The
	// command root gates this capability on the daemon API schema version.
	CollectionScopeLister query.CollectionScopeLister
}

type sourceScopeKind uint8

const (
	sourceScopeAll sourceScopeKind = iota
	sourceScopeAccount
	sourceScopeCollection
	sourceScopeVirtual
)

type sourceScope struct {
	virtualAccount *store.VirtualAccount

	kind           sourceScopeKind
	accountID      *int64
	collectionName string
	sourceIDs      []int64
}

type scopeOptionKind uint8

const (
	scopeOptionAll scopeOptionKind = iota
	scopeOptionAccount
	scopeOptionCollection
	scopeOptionVirtual
)

type scopeOption struct {
	virtualAccount *store.VirtualAccount

	kind       scopeOptionKind
	label      string
	accountID  *int64
	collection query.CollectionScope
}

func allSourceScope() sourceScope { return sourceScope{} }

func accountSourceScope(id *int64) sourceScope {
	if id == nil {
		return allSourceScope()
	}
	idCopy := *id
	return sourceScope{kind: sourceScopeAccount, accountID: &idCopy}
}

func virtualSourceScope(v store.VirtualAccount) sourceScope {
	id := v.SourceID
	return sourceScope{kind: sourceScopeVirtual, accountID: &id, virtualAccount: &v}
}

func virtualAccountLabel(v store.VirtualAccount) string {
	if !v.Unattributed {
		return v.AccountAddress
	}
	if v.PendingCount > 0 {
		return fmt.Sprintf("Unattributed (%d awaiting repair)", v.PendingCount)
	}
	return "Unattributed"
}

// showVirtualChildren reports whether a source's picker entry should list
// its identities and unattributed rows: when they divide its mail, or when
// some of it has no confirmed account or is still waiting for repair.
func showVirtualChildren(account query.AccountInfo) bool {
	named := 0
	for _, v := range account.VirtualAccounts {
		switch {
		case v.Unattributed:
			if v.MessageCount+v.SourceDeletedCount > 0 || v.PendingCount > 0 {
				return true
			}
		case !strings.EqualFold(v.AccountAddress, sourceMailbox(account.Identifier)):
			return true
		default:
			named++
		}
	}
	return named > 1
}

// sourceMailbox returns the mailbox of a source identifier, reading the
// username of an "imaps://user@host" identifier.
func sourceMailbox(identifier string) string {
	_, rest, ok := strings.Cut(identifier, "://")
	if !ok {
		return identifier
	}
	at := strings.LastIndex(rest, "@")
	if at <= 0 {
		return identifier
	}
	if user, err := url.PathUnescape(rest[:at]); err == nil {
		return user
	}
	return rest[:at]
}

func collectionSourceScope(collection query.CollectionScope) sourceScope {
	return sourceScope{
		kind:           sourceScopeCollection,
		collectionName: collection.Name,
		sourceIDs:      copySourceIDs(collection.SourceIDs),
	}
}

func (s sourceScope) title(accounts []query.AccountInfo) string {
	if s.virtualAccount != nil {
		return virtualAccountLabel(*s.virtualAccount)
	}
	if s.kind == sourceScopeCollection {
		return "Collection: " + s.collectionName
	}
	if s.accountID == nil {
		return "All Accounts"
	}
	for _, account := range accounts {
		if account.ID == *s.accountID {
			return account.Identifier
		}
	}
	return "All Accounts"
}

func (s sourceScope) apply(filter *query.MessageFilter) {
	filter.SourceID = nil
	filter.SourceIDs = nil
	filter.AccountScopes = nil
	switch s.kind {
	case sourceScopeAll:
		return
	case sourceScopeVirtual:
		if s.virtualAccount != nil {
			id := s.virtualAccount.SourceID
			filter.SourceID = &id
			scope := search.AccountScope{SourceID: &id, Unattributed: s.virtualAccount.Unattributed}
			if !s.virtualAccount.Unattributed {
				scope.Addresses = []string{s.virtualAccount.AccountAddress}
			}
			filter.AccountScopes = []search.AccountScope{scope}
		}
	case sourceScopeAccount:
		if s.accountID != nil {
			id := *s.accountID
			filter.SourceID = &id
		}
	case sourceScopeCollection:
		filter.SourceIDs = copySourceIDs(s.sourceIDs)
	}
}

func copySourceIDs(ids []int64) []int64 {
	if ids == nil {
		return nil
	}
	return append(make([]int64, 0, len(ids)), ids...)
}

func (m Model) scopeTitle() string {
	if m.mode != modeEmail {
		return accountSourceScope(m.textState.sourceID).title(m.accounts)
	}
	return m.sourceScope.title(m.accounts)
}

func (m Model) scopeOptions() []scopeOption {
	options := []scopeOption{{kind: scopeOptionAll, label: "All Accounts"}}
	for _, account := range m.accounts {
		id := account.ID
		options = append(options, scopeOption{kind: scopeOptionAccount, label: account.Identifier, accountID: &id})
		if showVirtualChildren(account) {
			for _, v := range account.VirtualAccounts {
				child := v
				options = append(options, scopeOption{
					kind: scopeOptionVirtual, label: "  " + virtualAccountLabel(v), virtualAccount: &child, accountID: &id,
				})
			}
		}
	}
	for _, collection := range m.collectionScopes {
		options = append(options, scopeOption{kind: scopeOptionCollection, label: collection.Name,
			collection: query.CollectionScope{Name: collection.Name, SourceIDs: copySourceIDs(collection.SourceIDs)}})
	}
	return options
}

func (m Model) selectorOptions() []scopeOption {
	if m.mode == modeEmail {
		return m.scopeOptions()
	}
	options := []scopeOption{{kind: scopeOptionAll}}
	for _, account := range m.selectableAccounts() {
		id := account.ID
		options = append(options, scopeOption{kind: scopeOptionAccount, label: account.Identifier, accountID: &id})
	}
	return options
}

func (s sourceScope) matches(option scopeOption) bool {
	switch option.kind {
	case scopeOptionAll:
		return s.kind == sourceScopeAll
	case scopeOptionVirtual:
		return s.kind == sourceScopeVirtual && s.virtualAccount != nil && option.virtualAccount != nil &&
			s.virtualAccount.Key == option.virtualAccount.Key
	case scopeOptionAccount:
		return s.kind == sourceScopeAccount && s.accountID != nil && option.accountID != nil && *s.accountID == *option.accountID
	case scopeOptionCollection:
		return s.kind == sourceScopeCollection && s.collectionName == option.collection.Name
	default:
		return false
	}
}

// modalType represents the type of modal dialog.
type modalType int

const (
	modalNone modalType = iota
	modalDeleteConfirm
	modalDeleteResult
	modalAccountSelector
	modalFilterToggle
	modalExportAttachments
	modalExportResult
	modalQuitConfirm
	modalHelp
	modalError
)

func (m Model) hasActiveSemanticSearch() bool {
	return m.searchMode == actions.SearchModeSemantic && m.searchQuery != ""
}

// selectionState tracks selected items for batch operations.
type selectionState struct {
	// Selected aggregate keys (sender emails, domains, labels, etc.)
	// Keys are scoped to the current ViewType to prevent collisions.
	aggregateKeys map[string]bool

	// ViewType that the aggregateKeys belong to
	aggregateViewType query.ViewType

	// Selected message IDs
	messageIDs map[int64]bool
}

// Model is the main TUI model following the Elm architecture.
//
// The receiver mix below is intentional: tea.Model (Init/Update/View) uses
// value receivers so each update returns a modified copy, while the in-place
// mutation helpers (toggleAggregateSelection, pushBreadcrumb, etc.) use pointer
// receivers to mutate that copy. Converting either set would break the TUI.
//
//nolint:recvcheck // intentional value/pointer mix required by tea.Model semantics
type Model struct {
	viewState // Embedded state

	reportScreen   func(context.Context, string) error
	reportedScreen string
	reportedDay    string
	contentScreen  string

	reportAction       func(context.Context, string, string, string) error
	visibleDetailID    int64
	messageReportedDay string

	// Top-level mode: Email or Texts
	mode tuiMode

	// Query engine for data access
	engine query.Engine

	// Text message query engine (nil if no text data available)
	textEngine query.TextEngine

	// Texts mode state (separate from email viewState)
	textState textState

	// Shared message-detail rendering has independent state per top-level mode.
	// messageReaderState in viewState is the active mode's instance.
	parkedMessageReaders [modeCount]messageReaderState

	// Meetings mode state (separate from email and text navigation state)
	meetingState meetingState

	// People mode dependencies and state remain separate from every other mode.
	peopleBackend   peoplebrowser.Backend
	peopleState     peopleState
	localTimezone   string
	displayLocation *time.Location

	timelineBackend TimelineBackend
	timelineState   timelineState

	// Settings is a global shell surface, deliberately separate from the
	// content-mode cycle so opening it cannot disturb content navigation.
	settings settings.Model

	// Version info for title bar
	version      string
	distribution string

	// Notice shown on the info line while aggregate data loads (e.g. the
	// daemon is running live SQL because no analytics cache is built).
	analyticsNotice string
	remoteDaemon    bool

	// Terminal-dependent styles
	styles        render.Styles
	markdownCache *render.MarkdownCache

	// Update notification
	updateAvailable  string // Latest version if update available
	updateIsDevBuild bool   // True if running a dev build

	// Configurable limits
	aggregateLimit     int
	threadMessageLimit int

	// Navigation
	breadcrumbs []navigationSnapshot

	// Global Stats (not view specific)
	stats                 *query.TotalStats // Global stats
	accounts              []query.AccountInfo
	accountsLoaded        bool
	collectionScopeLister query.CollectionScopeLister
	collectionScopes      []query.CollectionScope
	sourceScope           sourceScope

	// accountCatalogRetries counts catalog rereads after the daemon reported
	// the virtual account catalog unavailable.
	accountCatalogRetries int

	// Content filters
	filters contentFilters

	// Pagination config
	pageSize         int // Rows visible per page
	searchBatchSize  int // Search results per request, zero uses searchPageSize.
	messageBatchSize int // Messages per request, zero uses messageListPageSize.

	// Modal state
	modal            modalType
	modalCursor      int                // Cursor position within modal (for selector modals)
	modalResultTitle string             // Optional title for action-result modals
	modalResult      string             // Result message to display
	helpScroll       int                // Scroll offset for help modal
	pendingManifest  *deletion.Manifest // Manifest being confirmed

	// modalRetry repeats what the open result or error box reports as failed.
	// Nil means the box can only be dismissed.
	modalRetry func(*Model) tea.Cmd

	// Action controller (deletion, export)
	actions *actions.Controller

	// Terminal dimensions
	width  int
	height int

	// Loading state
	loading         bool
	savingMessage   bool
	deletionLoading bool // True while resolving every message matching the current filter
	deletionCancel  context.CancelFunc
	err             error
	spinnerFrame    int  // Current frame index into spinnerFrames
	spinnerActive   bool // True when spinner tick is running

	// Request tracking to ignore stale async results
	aggregateRequestID     uint64 // Current request ID for aggregate data
	statsRequestID         uint64 // Current request ID for total statistics
	loadRequestID          uint64 // Current request ID for message list
	detailRequestID        uint64 // Current request ID for message detail
	searchRequestID        uint64 // Current request ID for search results
	deletionRequestID      uint64 // Current request ID for bulk deletion target resolution
	presentationGeneration uint64 // Mode activation owning shared presentation
	textRequestID          uint64 // Latest Text navigation/data request

	// Search state
	searchMode        actions.SearchMode // Fast metadata, deep FTS, or semantic hybrid
	semanticSearch    query.SemanticMessageSearcher
	searchInput       textinput.Model // Text input for search query
	searchTotalCount  int64           // Total matching messages (for pagination display)
	searchOffset      int             // Current offset for pagination
	searchLoadingMore bool            // True when loading additional results
	searchFailed      bool            // True when the last search errored, so empty results mean "failed", not "no matches"

	// Navigation restoration state
	restorePosition bool // When true, don't reset cursor/scroll on data load (used by goBack)

	// Inline search state (vim-like search bar on info line)
	submittedQuery       string
	aggregateLoadFailed  bool
	inlineSearchActive   bool   // True when inline search bar is active
	inlineSearchDebounce uint64 // Increment to cancel pending debounce timers
	inlineSearchLoading  bool   // True when a debounced search query is in-flight
	inlineSearchError    string // Non-modal validation feedback for incomplete/invalid input
	searchHistory        []string
	searchHistoryIndex   int
	searchHistoryDraft   string

	// transitionBuffer holds the last rendered view during level transitions.
	// When non-empty, View() returns this string instead of rendering fresh content.
	// This prevents visual flashing during async data loads on screen transitions.
	transitionBuffer string

	// Flash message (temporary notification)
	flashMessage   string    // Message to display
	flashExpiresAt time.Time // When the flash message expires

	// Export attachments state
	exportSelection map[int]bool // Selected attachment indices for export
	exportCursor    int          // Cursor position in export modal

	// Quit flag
	quitting bool
}

// New creates a new TUI model with the given options.
func New(engine query.Engine, opts Options) Model {
	ti := textinput.New()
	ti.Placeholder = "search (Tab: deep)"
	ti.CharLimit = 200
	ti.SetWidth(50)
	meetingInput := textinput.New()
	meetingInput.Placeholder = "search meetings and transcripts"
	meetingInput.CharLimit = 200
	meetingInput.SetWidth(50)
	meetingDetailInput := textinput.New()
	meetingDetailInput.Placeholder = "find in transcript"
	meetingDetailInput.CharLimit = 200
	meetingDetailInput.SetWidth(40)
	peopleMeetingDetailInput := textinput.New()
	peopleMeetingDetailInput.Placeholder = "find in transcript"
	peopleMeetingDetailInput.CharLimit = 200
	peopleMeetingDetailInput.SetWidth(40)
	timelineMeetingDetailInput := textinput.New()
	timelineMeetingDetailInput.Placeholder = "find in transcript"
	timelineMeetingDetailInput.CharLimit = 200
	timelineMeetingDetailInput.SetWidth(40)

	aggLimit := opts.AggregateLimit
	if aggLimit == 0 {
		aggLimit = defaultAggregateLimit
	}
	threadLimit := opts.ThreadMessageLimit
	if threadLimit == 0 {
		threadLimit = defaultThreadMessageLimit
	}

	textEngine := opts.TextEngine
	if textEngine == nil {
		// Try type assertion as fallback
		if te, ok := engine.(query.TextEngine); ok {
			textEngine = te
		}
	}

	styles := render.NewStyles(false)
	return Model{
		reportScreen:          opts.ReportScreen,
		reportAction:          opts.ReportAction,
		contentScreen:         "email",
		engine:                engine,
		textEngine:            textEngine,
		collectionScopeLister: opts.CollectionScopeLister,
		sourceScope:           allSourceScope(),
		peopleBackend:         opts.PeopleBackend,
		localTimezone:         opts.LocalTimezone,
		displayLocation:       opts.DisplayLocation,
		timelineBackend:       opts.Timeline,
		settings:              settings.New(opts.SettingsBackend, &styles),
		actions: actions.NewControllerWithOptions(engine, actions.Options{
			DataDir:             opts.DataDir,
			AttachmentOutputDir: opts.ExportDir,
			ManifestSaver:       opts.ManifestSaver,
			AttachmentReader:    opts.AttachmentReader,
		}),
		semanticSearch:     opts.SemanticSearch,
		version:            opts.Version,
		distribution:       opts.Distribution,
		analyticsNotice:    opts.AnalyticsNotice,
		remoteDaemon:       opts.RemoteDaemon,
		aggregateLimit:     aggLimit,
		threadMessageLimit: threadLimit,
		level:              levelAggregates,
		viewType:           query.ViewSenders,
		timeGranularity:    query.TimeMonth,
		sortField:          query.SortByCount,
		sortDirection:      query.SortDesc,
		msgSortField:       query.MessageSortByDate,
		msgSortDirection:   query.SortDesc,
		selection: selectionState{
			aggregateKeys:     make(map[string]bool),
			aggregateViewType: query.ViewSenders, // Match initial viewType
			messageIDs:        make(map[int64]bool),
		},
		meetingState: meetingState{
			searchInput:       meetingInput,
			detailSearchInput: meetingDetailInput,
		},
		timelineState: timelineState{meeting: meetingState{detailSearchInput: timelineMeetingDetailInput}},
		peopleState: peopleState{
			directory: directory.New(), location: opts.DisplayLocation,
			parkedMeetingState: meetingState{detailSearchInput: peopleMeetingDetailInput},
		},
		pageSize:      20,
		loading:       true,
		spinnerActive: true,
		styles:        styles,
		markdownCache: render.NewMarkdownCache(false, render.NoColorRequested()),
		searchInput:   ti,
		searchMode:    actions.SearchModeFast,
	}
}

// Init implements tea.Model.
func (m Model) Init() tea.Cmd {
	return tea.Batch(
		tea.RequestBackgroundColor,
		m.loadData(),
		m.loadStats(),
		m.loadAccounts(),
		m.loadCollectionScopes(),
		m.checkForUpdate(),
		spinnerTick(), // Start spinner for initial load
	)
}

// checkForUpdate runs a background update check using the cached version info.
func (m Model) checkForUpdate() tea.Cmd {
	version := m.version
	return func() tea.Msg {
		info, err := update.CheckForUpdate(version, false)
		if err != nil || info == nil {
			return updateCheckMsg{}
		}
		return updateCheckMsg{version: info.LatestVersion, isDevBuild: info.IsDevBuild}
	}
}

// dataLoadedMsg is sent when aggregate data is loaded.
type dataLoadedMsg struct {
	rows                   []query.AggregateRow
	filteredStats          *query.TotalStats // distinct message stats when search is active
	searchQuery            string
	err                    error
	requestID              uint64 // To detect stale responses
	presentationGeneration uint64
	retry                  tea.Cmd
}

// statsLoadedMsg is sent when stats are loaded.
type statsLoadedMsg struct {
	stats                  *query.TotalStats
	err                    error
	requestID              uint64
	presentationGeneration uint64
}

// accountsLoadedMsg is sent when accounts are loaded. catalogUnavailable
// reports that the virtual account catalog could not be read, so accounts
// carry no receiving-address children.
type accountsLoadedMsg struct {
	accounts           []query.AccountInfo
	catalogUnavailable bool
	err                error
}

// accountCatalogRetryMsg rereads accounts after an unavailable catalog.
type accountCatalogRetryMsg struct{}

// accountCatalogRetryDelays spaces catalog rereads, so receiving addresses
// appear once a slow first catalog read finishes.
var accountCatalogRetryDelays = []time.Duration{
	2 * time.Second, 5 * time.Second, 10 * time.Second, 20 * time.Second, 30 * time.Second,
}

type collectionScopesLoadedMsg struct {
	scopes []query.CollectionScope
	err    error
}

// scopeLabelForLog returns a short, stable string describing the
// current account scope so it can be attached to log records.
// Uses "filtered" rather than the account identifier to avoid
// persisting email addresses in the log file.
func (m Model) scopeLabelForLog() string {
	if m.sourceScope.kind != sourceScopeAll {
		return "filtered"
	}
	return "all"
}

// updateCheckMsg is sent when the background update check completes.
type updateCheckMsg struct {
	version    string // Latest version if available
	isDevBuild bool
}

// AnalyticsNoticeMsg replaces the analytics notice shown while aggregate
// data loads. The command layer sends an empty notice after a background
// cache initialization switches the daemon from live SQL to DuckDB.
type AnalyticsNoticeMsg struct {
	Notice string
}

// contentFilters are the Filter checkboxes.
type contentFilters struct {
	attachmentsOnly       bool // show only messages with attachments
	hideDeletedFromSource bool // exclude messages deleted from source
}

// drillStats counts the messages a drill filter matches, for the header. It
// returns nil when they can't be counted.
func (m Model) drillStats(ctx context.Context, filter query.MessageFilter) *query.TotalStats {
	stats, err := m.engine.GetTotalStats(ctx, query.StatsOptions{Filter: &filter})
	if err != nil {
		slog.Warn("tui drill stats failed", "scope", m.scopeLabelForLog(), "error", err.Error())
		return nil
	}
	return stats
}

// loadData fetches aggregate data based on current view settings.
func (m Model) loadData() tea.Cmd {
	requestID := m.aggregateRequestID
	presentationGeneration := m.presentationGeneration
	scopeLabel := m.scopeLabelForLog()
	viewLabel := m.viewType.String()
	searchTerm := m.searchQuery
	var load tea.Cmd
	load = safeCmdWithPanic(
		func() tea.Msg {
			opts := query.AggregateOptions{
				SortField:             m.sortField,
				SortDirection:         m.sortDirection,
				Limit:                 m.aggregateLimit,
				TimeGranularity:       m.timeGranularity,
				WithAttachmentsOnly:   m.filters.attachmentsOnly,
				HideDeletedFromSource: m.filters.hideDeletedFromSource,
				SearchQuery:           m.searchQuery,
			}
			scope := m.sourceScope
			opts.SourceID = scope.accountID
			opts.SourceIDs = copySourceIDs(scope.sourceIDs)

			start := time.Now()
			ctx := context.Background()
			var rows []query.AggregateRow
			var err error

			// Use an explicitly email-scoped filter at every aggregate level.
			// SubAggregate is also valid without drill criteria and, unlike the
			// generic Aggregate call, lets the TUI's mode constraint intersect
			// an explicit message_type search instead of being overridden by it.
			aggregateFilter := actions.EmailScopedMessageFilter(m.drillFilter)
			m.sourceScope.apply(&aggregateFilter)
			aggregateFilter.WithAttachmentsOnly = m.filters.attachmentsOnly
			aggregateFilter.HideDeletedFromSource = m.filters.hideDeletedFromSource
			rows, err = m.engine.SubAggregate(ctx, aggregateFilter, m.viewType, opts)
			if err != nil {
				slog.Warn("tui loadData failed",
					"view", viewLabel,
					"scope", scopeLabel,
					"has_search", searchTerm != "",
					"error", err.Error(),
					"duration_ms", time.Since(start).Milliseconds(),
				)
			} else {
				slog.Info("tui loadData ok",
					"view", viewLabel,
					"scope", scopeLabel,
					"has_search", searchTerm != "",
					"rows", len(rows),
					"duration_ms", time.Since(start).Milliseconds(),
				)
			}

			// When search is active, compute distinct message stats separately.
			// Summing row.Count across groups overcounts for 1:N views (Recipients, Labels)
			// where a message appears in multiple groups.
			// A sub-group without a row's count, such as after a filter change,
			// counts its messages here too.
			var filteredStats *query.TotalStats
			if err == nil && opts.SearchQuery == "" && m.level == levelDrillDown && m.contextStats == nil {
				filteredStats = m.drillStats(ctx, aggregateFilter)
			}
			if err == nil && opts.SearchQuery != "" {
				scopedQuery, noMatches := emailScopedSearchQuery(opts.SearchQuery)
				if noMatches {
					filteredStats = &query.TotalStats{}
				} else {
					statsOpts := query.StatsOptions{
						Filter:                &aggregateFilter,
						WithAttachmentsOnly:   m.filters.attachmentsOnly,
						HideDeletedFromSource: m.filters.hideDeletedFromSource,
						SearchQuery:           scopedQuery,
						SearchScope:           true,
						GroupBy:               m.viewType,
					}
					statsOpts.SourceID = m.sourceScope.accountID
					statsOpts.SourceIDs = copySourceIDs(m.sourceScope.sourceIDs)
					filteredStats, _ = m.engine.GetTotalStats(ctx, statsOpts)
				}
			}

			return dataLoadedMsg{
				retry: retryIfFailed(err, load),
				rows:  rows, filteredStats: filteredStats, searchQuery: searchTerm, err: err, requestID: requestID,
				presentationGeneration: presentationGeneration,
			}
		},
		func(r any) tea.Msg {
			return dataLoadedMsg{
				retry: load,
				err:   fmt.Errorf("query panic: %v", r), requestID: requestID,
				presentationGeneration: presentationGeneration,
			}
		},
	)
	return load
}

// refreshStats supersedes previous totals whenever a new statistics read is scheduled.
func (m *Model) refreshStats() tea.Cmd {
	m.statsRequestID++
	return m.loadStats()
}

// loadStats fetches total statistics.
func (m Model) loadStats() tea.Cmd {
	requestID := m.statsRequestID
	presentationGeneration := m.presentationGeneration
	return safeCmdWithPanic(
		func() tea.Msg {
			opts := query.StatsOptions{
				WithAttachmentsOnly:   m.filters.attachmentsOnly,
				HideDeletedFromSource: m.filters.hideDeletedFromSource,
			}
			opts.SourceID = m.sourceScope.accountID
			opts.SourceIDs = copySourceIDs(m.sourceScope.sourceIDs)
			if m.sourceScope.virtualAccount != nil {
				filter := actions.EmailScopedMessageFilter(query.MessageFilter{})
				m.sourceScope.apply(&filter)
				opts.Filter = &filter
			}
			stats, err := m.engine.GetTotalStats(context.Background(), opts)
			return statsLoadedMsg{stats: stats, err: err, requestID: requestID, presentationGeneration: presentationGeneration}
		},
		func(r any) tea.Msg {
			return statsLoadedMsg{err: fmt.Errorf("stats panic: %v", r), requestID: requestID, presentationGeneration: presentationGeneration}
		},
	)
}

// loadAccounts fetches the list of accounts.
func (m Model) loadAccounts() tea.Cmd {
	return safeCmdWithPanic(
		func() tea.Msg {
			ctx := context.Background()
			accounts, err := m.engine.ListAccounts(ctx)
			if err != nil {
				slog.Warn("tui loadAccounts: ListAccounts failed",
					"error", err)
				return accountsLoadedMsg{err: err}
			}
			catalogUnavailable := false
			if lister, ok := m.engine.(query.VirtualAccountLister); ok {
				// The picker still works without children when the catalog fails.
				if virtual, err := lister.ListVirtualAccounts(ctx); err != nil {
					slog.Warn("tui loadAccounts: ListVirtualAccounts failed", "error", err)
					catalogUnavailable = true
				} else {
					for i := range accounts {
						accounts[i].VirtualAccounts = virtual[accounts[i].ID]
					}
				}
			}
			slog.Info("tui loadAccounts ok",
				"accounts", len(accounts))
			return accountsLoadedMsg{accounts: accounts, catalogUnavailable: catalogUnavailable}
		},
		func(r any) tea.Msg {
			return accountsLoadedMsg{err: fmt.Errorf("accounts panic: %v", r)}
		},
	)
}

func (m Model) loadCollectionScopes() tea.Cmd {
	lister := m.collectionScopeLister
	return safeCmdWithPanic(
		func() tea.Msg {
			if lister == nil {
				return collectionScopesLoadedMsg{}
			}
			scopes, err := lister.ListCollectionScopes(context.Background())
			if err != nil {
				slog.Warn("tui loadCollectionScopes failed", "error", err)
				return collectionScopesLoadedMsg{err: err}
			}
			out := make([]query.CollectionScope, len(scopes))
			for i, scope := range scopes {
				out[i] = query.CollectionScope{Name: scope.Name, SourceIDs: copySourceIDs(scope.SourceIDs)}
			}
			return collectionScopesLoadedMsg{scopes: out}
		},
		func(r any) tea.Msg {
			return collectionScopesLoadedMsg{err: fmt.Errorf("collections panic: %v", r)}
		},
	)
}

// messagesLoadedMsg is sent when message list is loaded.
type messagesLoadedMsg struct {
	messages               []query.MessageSummary
	stats                  *query.TotalStats // Drill filter's count, when the list had none
	err                    error
	requestID              uint64 // To detect stale responses
	append                 bool   // True when appending paginated results to existing list
	presentationGeneration uint64
	retry                  tea.Cmd
}

// messageDetailLoadedMsg is sent when message detail is loaded.
type messageDetailLoadedMsg struct {
	detail                 *query.MessageDetail
	err                    error
	requestID              uint64 // To detect stale responses
	presentationGeneration uint64
	retry                  tea.Cmd
}

// searchResultsMsg is sent when search results are loaded.
type searchResultsMsg struct {
	messages               []query.MessageSummary
	totalCount             int64             // Total matching messages (for "N of M" display)
	stats                  *query.TotalStats // Aggregate stats for the search results (size, attachments, etc.)
	query                  string
	searchMode             actions.SearchMode
	err                    error
	requestID              uint64 // To detect stale responses
	append                 bool   // True if these results should be appended (pagination)
	presentationGeneration uint64
	retry                  tea.Cmd
}

// deletionPreparedMsg is sent when asynchronous bulk deletion target
// resolution has built a manifest or failed.
type deletionPreparedMsg struct {
	manifest  *deletion.Manifest
	err       error
	requestID uint64
	retry     func(*Model) tea.Cmd
}

// threadMessagesLoadedMsg is sent when thread messages are loaded.
type threadMessagesLoadedMsg struct {
	messages               []query.MessageSummary
	conversationID         int64
	truncated              bool // True if more messages exist but were limited
	err                    error
	requestID              uint64
	presentationGeneration uint64
	retry                  tea.Cmd
}

// flashClearMsg clears the flash message after timeout.
type flashClearMsg struct{}

// spinnerTickMsg advances the loading spinner animation.
type spinnerTickMsg struct{}

// searchDebounceMsg fires after debounce delay to trigger inline search.
type searchDebounceMsg struct {
	query      string
	debounceID uint64
}

// exportResultMsg keeps the model's internal message name while sharing the
// action controller's public result type.
type exportResultMsg = actions.ExportResultMsg

// inlineSearchDebounceDelay is the delay before executing inline search (fast mode).
const inlineSearchDebounceDelay = 100 * time.Millisecond

// inlineSearchHistoryLimit bounds session-only search history.
const inlineSearchHistoryLimit = 100

// deepSearchDebounceDelay is the delay before executing inline search (deep FTS mode).
const deepSearchDebounceDelay = 500 * time.Millisecond

// spinnerFrames are the Braille dot animation frames for the loading spinner.
var spinnerFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

// spinnerInterval is how fast the spinner animates.
const spinnerInterval = 80 * time.Millisecond

// flashDuration is how long flash messages are displayed.
const flashDuration = 4 * time.Second

// searchPageSize is the number of results per page for search pagination.
const searchPageSize = 100

// messageListPageSize is the number of results per page for message list pagination.
const messageListPageSize = 500

// headerFooterLines is the number of fixed lines reserved for the UI chrome:
// title bar (1) + breadcrumb (1) + table header (1) + separator (1) + footer (1).
const headerFooterLines = 5

// loadSearch executes the search query based on current mode.
func (m Model) loadSearch(queryStr string) tea.Cmd {
	return m.loadSearchWithOffset(queryStr, 0, false)
}

// loadSearchWithOffset executes the search query with pagination.
func (m Model) loadSearchWithOffset(queryStr string, offset int, appendResults bool) tea.Cmd {
	requestID := m.searchRequestID
	limit := cmp.Or(m.searchBatchSize, searchPageSize)
	presentationGeneration := m.presentationGeneration
	modeLabel := "fast"
	switch m.searchMode {
	case actions.SearchModeFast:
	case actions.SearchModeDeep:
		modeLabel = "deep"
	case actions.SearchModeSemantic:
		modeLabel = "semantic"
	}
	scopeLabel := m.scopeLabelForLog()
	var load tea.Cmd
	load = safeCmdWithPanic(
		func() tea.Msg {
			ctx := context.Background()
			q := search.ParseOR(queryStr)
			searchFilter := actions.EmailScopedMessageFilter(m.searchFilter)
			m.sourceScope.apply(&searchFilter)
			searchFilter.Sorting = query.MessageSorting{Field: m.msgSortField, Direction: m.msgSortDirection}

			start := time.Now()
			var results []query.MessageSummary
			var totalCount int64
			var stats *query.TotalStats
			var err error

			defer func() {
				if err != nil {
					slog.Warn("tui search failed",
						"query_len", len(queryStr),
						"mode", modeLabel,
						"scope", scopeLabel,
						"offset", offset,
						"error", err.Error(),
						"duration_ms", time.Since(start).Milliseconds(),
					)
					return
				}
				slog.Info("tui search ok",
					"query_len", len(queryStr),
					"mode", modeLabel,
					"scope", scopeLabel,
					"offset", offset,
					"results", len(results),
					"total", totalCount,
					"duration_ms", time.Since(start).Milliseconds(),
				)
			}()
			switch m.searchMode {
			case actions.SearchModeFast:
				// Fast search: single-scan with temp table materialization
				result, fastErr := m.engine.SearchFastWithStats(ctx, q, queryStr, searchFilter, m.viewType, limit, offset)
				if fastErr == nil {
					results = result.Messages
					totalCount = result.TotalCount
					if !appendResults {
						stats = result.Stats
					}
				}
				err = fastErr
			case actions.SearchModeDeep:
				// Deep search returns results and header metrics from one complete
				// view filter so names, conversations, and empty buckets stay scoped.
				result, deepErr := m.engine.SearchDeepWithStats(ctx, q, searchFilter, limit, offset)
				if deepErr == nil {
					results = result.Messages
					totalCount = result.TotalCount
					if !appendResults {
						stats = result.Stats
						if stats == nil {
							fallbackCount := totalCount
							if fallbackCount < 0 {
								fallbackCount = int64(len(results))
							}
							stats = &query.TotalStats{MessageCount: fallbackCount}
						}
					}
				}
				err = deepErr
			case actions.SearchModeSemantic:
				if m.semanticSearch == nil {
					err = errors.New("semantic search is not enabled")
					break
				}
				result, semanticErr := m.semanticSearch.SearchSemanticMessages(ctx, query.SemanticMessageSearchRequest{
					Query:  queryStr,
					Filter: searchFilter,
					Limit:  limit,
					Offset: offset,
				})
				err = semanticErr
				if semanticErr == nil {
					results = result.Messages
					totalCount = int64(offset + len(results))
					if result.HasMore {
						totalCount = -1
					}
					if !appendResults {
						messageCount := totalCount
						if messageCount < 0 {
							messageCount = int64(len(results))
						}
						stats = &query.TotalStats{MessageCount: messageCount}
					}
				}
			}
			err = m.withSemanticSetupCommand(err)

			retry := retryIfFailed(err, load)
			if errors.Is(err, query.ErrSemanticSearchRefused) {
				retry = nil
			}
			return searchResultsMsg{
				retry:                  retry,
				messages:               results,
				totalCount:             totalCount,
				stats:                  stats,
				query:                  queryStr,
				searchMode:             m.searchMode,
				err:                    err,
				requestID:              requestID,
				append:                 appendResults,
				presentationGeneration: presentationGeneration,
			}
		},
		func(r any) tea.Msg {
			return searchResultsMsg{
				retry:                  load,
				err:                    fmt.Errorf("search panic: %v", r),
				append:                 appendResults,
				requestID:              requestID,
				presentationGeneration: presentationGeneration,
			}
		},
	)
	return load
}

// buildMessageFilter constructs a MessageFilter from the current model state.
func (m Model) buildMessageFilter() query.MessageFilter {
	// Start with drillFilter if set, otherwise build fresh filter
	var filter query.MessageFilter
	if m.hasDrillFilter() {
		filter = m.drillFilter
	}

	// Override sorting and pagination
	m.sourceScope.apply(&filter)
	filter.Sorting.Field = m.msgSortField
	filter.Sorting.Direction = m.msgSortDirection
	filter.WithAttachmentsOnly = m.filters.attachmentsOnly
	filter.HideDeletedFromSource = m.filters.hideDeletedFromSource
	filter.MessageType = actions.EmailMessageType

	// If not showing all messages and no drill filter, apply simple filter
	if !m.allMessages && !m.hasDrillFilter() {
		switch m.viewType {
		case query.ViewSenders:
			filter.Sender = m.filterKey
			if m.filterKey == "" {
				filter.SetEmptyTarget(query.ViewSenders)
			}
		case query.ViewRecipients:
			filter.Recipient = m.filterKey
			if m.filterKey == "" {
				filter.SetEmptyTarget(query.ViewRecipients)
			}
		case query.ViewDomains:
			filter.Domain = m.filterKey
			if m.filterKey == "" {
				filter.SetEmptyTarget(query.ViewDomains)
			}
		case query.ViewLabels:
			filter.Label = m.filterKey
			if m.filterKey == "" {
				filter.SetEmptyTarget(query.ViewLabels)
			}
		case query.ViewLists:
			filter.ListID = m.filterKey
		case query.ViewTime:
			filter.TimeRange.Period = m.filterKey
			filter.TimeRange.Granularity = m.timeGranularity
		default:
			// SenderNames/RecipientNames/Count aren't simple-filter targets.
		}
	}

	return filter
}

func (m Model) messagePageSize() int {
	return cmp.Or(m.messageBatchSize, messageListPageSize)
}

// loadMessages fetches messages based on current filter (first page).
func (m Model) loadMessages() tea.Cmd {
	return m.loadMessagesWithOffset(0, false)
}

// loadMessagesWithOffset fetches messages at the given offset. When appendMode
// is true, the results are appended to the existing message list.
func (m Model) loadMessagesWithOffset(offset int, appendMode bool) tea.Cmd {
	requestID := m.loadRequestID
	presentationGeneration := m.presentationGeneration
	scopeLabel := m.scopeLabelForLog()
	searchTerm := m.searchQuery
	var load tea.Cmd
	load = safeCmdWithPanic(
		func() tea.Msg {
			filter := m.buildMessageFilter()
			filter.Pagination.Limit = m.messagePageSize()
			filter.Pagination.Offset = offset

			start := time.Now()
			messages, err := m.engine.ListMessages(context.Background(), filter)
			if err != nil {
				slog.Warn("tui loadMessages failed",
					"scope", scopeLabel,
					"has_search", searchTerm != "",
					"offset", offset,
					"append", appendMode,
					"error", err.Error(),
					"duration_ms", time.Since(start).Milliseconds(),
				)
			} else {
				slog.Info("tui loadMessages ok",
					"scope", scopeLabel,
					"has_search", searchTerm != "",
					"offset", offset,
					"append", appendMode,
					"count", len(messages),
					"duration_ms", time.Since(start).Milliseconds(),
				)
			}
			var stats *query.TotalStats
			if err == nil && !appendMode && searchTerm == "" && m.contextStats == nil &&
				m.level == levelMessageList && m.hasDrillFilter() {
				stats = m.drillStats(context.Background(), m.buildMessageFilter())
			}
			return messagesLoadedMsg{
				retry:    retryIfFailed(err, load),
				stats:    stats,
				messages: messages, err: err, requestID: requestID, append: appendMode,
				presentationGeneration: presentationGeneration,
			}
		},
		func(r any) tea.Msg {
			return messagesLoadedMsg{
				retry: load,
				err:   fmt.Errorf("messages panic: %v", r), requestID: requestID, append: appendMode,
				presentationGeneration: presentationGeneration,
			}
		},
	)
	return load
}

// hasDrillFilter returns true if drillFilter has any filter criteria set.
func (m Model) hasDrillFilter() bool {
	return m.drillFilter.Sender != "" ||
		m.drillFilter.SenderName != "" ||
		m.drillFilter.Recipient != "" ||
		m.drillFilter.RecipientName != "" ||
		m.drillFilter.Domain != "" ||
		m.drillFilter.Label != "" ||
		m.drillFilter.ConversationID != nil ||
		m.drillFilter.ListID != "" ||
		m.drillFilter.TimeRange.Period != "" ||
		m.drillFilter.HasEmptyTargets()
}

// drillFilterKey returns the value view filters the list by, "(empty)" for the
// empty group, or "" when view is not filtering it.
func (m Model) drillFilterKey(view query.ViewType) string {
	if m.drillFilter.MatchesEmpty(view) {
		return "(empty)"
	}
	switch view {
	case query.ViewSenders:
		return m.drillFilter.Sender
	case query.ViewSenderNames:
		return m.drillFilter.SenderName
	case query.ViewRecipients:
		return m.drillFilter.Recipient
	case query.ViewRecipientNames:
		return m.drillFilter.RecipientName
	case query.ViewDomains:
		return m.drillFilter.Domain
	case query.ViewLabels:
		return m.drillFilter.Label
	case query.ViewLists:
		return m.drillFilter.ListID
	case query.ViewTime:
		return m.drillFilter.TimeRange.Period
	default:
		return ""
	}
}

// loadThreadMessages fetches all messages in a conversation/thread.
func (m Model) loadThreadMessages(conversationID int64) tea.Cmd {
	requestID := m.loadRequestID
	presentationGeneration := m.presentationGeneration
	threadLimit := m.threadMessageLimit
	var load tea.Cmd
	load = safeCmdWithPanic(
		func() tea.Msg {
			filter := query.MessageFilter{
				ConversationID: &conversationID,
				MessageType:    actions.EmailMessageType,
				Sorting:        query.MessageSorting{Field: query.MessageSortByDate, Direction: query.SortAsc},
				Pagination:     query.Pagination{Limit: threadLimit + 1}, // Request one extra to detect truncation
			}
			m.sourceScope.apply(&filter)
			messages, err := m.engine.ListMessages(context.Background(), filter)

			// Check if truncated (more messages than limit)
			truncated := false
			if len(messages) > threadLimit {
				messages = messages[:threadLimit]
				truncated = true
			}

			return threadMessagesLoadedMsg{
				retry:                  retryIfFailed(err, load),
				messages:               messages,
				conversationID:         conversationID,
				truncated:              truncated,
				err:                    err,
				requestID:              requestID,
				presentationGeneration: presentationGeneration,
			}
		},
		func(r any) tea.Msg {
			return threadMessagesLoadedMsg{
				retry:                  load,
				err:                    fmt.Errorf("thread messages panic: %v", r),
				requestID:              requestID,
				presentationGeneration: presentationGeneration,
			}
		},
	)
	return load
}

// emailScopedSearchQuery intersects a parsed aggregate search with Email mode.
// A non-nil empty account scope is MergeFilterIntoQuery's match-nothing signal
// for conflicting message types.
func emailScopedSearchQuery(raw string) (string, bool) {
	merged := query.MergeFilterIntoQuery(
		search.ParseOR(raw),
		query.MessageFilter{MessageType: actions.EmailMessageType},
	)
	noMatches := merged.AccountIDs != nil && len(merged.AccountIDs) == 0
	return search.Format(merged), noMatches
}

// loadMessageDetail fetches a single message's full details.
func (m Model) loadMessageDetail(id int64) tea.Cmd {
	requestID := m.detailRequestID
	presentationGeneration := m.presentationGeneration
	var load tea.Cmd
	load = safeCmdWithPanic(
		func() tea.Msg {
			detail, err := m.engine.GetMessage(context.Background(), id)
			return messageDetailLoadedMsg{
				retry:  retryIfFailed(err, load),
				detail: detail, err: err, requestID: requestID,
				presentationGeneration: presentationGeneration,
			}
		},
		func(r any) tea.Msg {
			return messageDetailLoadedMsg{
				retry: load,
				err:   fmt.Errorf("message detail panic: %v", r), requestID: requestID,
				presentationGeneration: presentationGeneration,
			}
		},
	)
	return load
}

// spinnerTick returns a command that fires a spinnerTickMsg after the spinner interval.
func spinnerTick() tea.Cmd {
	return tea.Tick(spinnerInterval, func(t time.Time) tea.Msg {
		return spinnerTickMsg{}
	})
}

// startSpinner returns a spinnerTick command if the spinner isn't already active,
// and marks it as active. Call this when loading begins.
func (m *Model) startSpinner() tea.Cmd {
	if m.spinnerActive {
		return nil
	}
	m.spinnerActive = true
	m.spinnerFrame = 0
	return spinnerTick()
}

// Update implements tea.Model.
func (m Model) Update(msg tea.Msg) (result tea.Model, command tea.Cmd) {
	defer func() {
		updated, ok := result.(Model)
		if !ok || updated.reportScreen == nil && updated.reportAction == nil || updated.width == 0 || updated.quitting {
			return
		}
		if updated.transitionBuffer == "" {
			updated.contentScreen = map[tuiMode]string{modeEmail: "email", modeTexts: "texts", modeMeetings: "meetings", modePeople: "directory", modeTimeline: "timeline"}[updated.mode]
		}
		screen := updated.contentScreen
		if updated.settings.Active() {
			screen = "settings"
		}
		day := time.Now().UTC().Format(time.DateOnly)
		_, interaction := msg.(tea.KeyPressMsg)
		if updated.reportScreen != nil && (screen != updated.reportedScreen || interaction && day != updated.reportedDay) {
			updated.reportedScreen, updated.reportedDay = screen, day
			report := updated.reportScreen
			command = tea.Batch(command, reportTelemetryCmd(func(ctx context.Context) error { return report(ctx, screen) }))
		}
		var detailID int64
		if detail := updated.displayedDetail(); detail != nil && updated.transitionBuffer == "" && !updated.settings.Active() {
			detailID = detail.ID
		}
		if detailID != 0 && (detailID != updated.visibleDetailID || updated.mode != m.mode || interaction && day != updated.messageReportedDay) {
			updated.messageReportedDay = day
			command = tea.Batch(command, updated.reportActionCmd("message_opened", "", ""))
		}
		if updated.modal == modalError && m.modal != modalError {
			updated.submittedQuery = ""
			kind := "other"
			switch msg.(type) {
			case searchResultsMsg, textSearchResultMsg, meetingSearchLoadedMsg:
				kind = "search"
			case dataLoadedMsg, messagesLoadedMsg, textMessagesLoadedMsg:
				if m.mode == modeEmail && m.searchQuery != "" || m.mode == modeTexts && m.textState.filter.SearchQuery != "" || m.mode == modeMeetings && m.meetingState.searchQuery != "" {
					kind = "search"
				}
			case messageDetailLoadedMsg, threadMessagesLoadedMsg, textMessageLoadedMsg, meetingDetailLoadedMsg:
				kind = "message"
			}
			command = tea.Batch(command, updated.reportActionCmd("error_shown", "kind", kind))
		}
		updated.visibleDetailID = detailID
		result = updated
	}()
	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		return m.handleKeyPress(msg)
	case tea.BackgroundColorMsg:
		styles := render.NewStyles(msg.IsDark())
		m.styles = styles
		m.settings.Styles = &styles
		m.markdownCache.SetDark(msg.IsDark())
		return m, nil
	case tea.WindowSizeMsg:
		return m.handleWindowSize(msg)
	case dataLoadedMsg:
		return m.handleDataLoaded(msg)
	case statsLoadedMsg:
		return m.handleStatsLoaded(msg)
	case accountsLoadedMsg:
		return m.handleAccountsLoaded(msg)
	case accountCatalogRetryMsg:
		return m, m.loadAccounts()
	case collectionScopesLoadedMsg:
		return m.handleCollectionScopesLoaded(msg)
	case updateCheckMsg:
		return m.handleUpdateCheck(msg)
	case AnalyticsNoticeMsg:
		m.analyticsNotice = msg.Notice
		return m, nil
	// People messages are delegated before the shared Email handlers.
	case peopleSearchDebounceMsg:
		return m.handlePeopleSearchDebounce(msg)
	case peopleCompletionLoadedMsg:
		return m.handlePeopleCompletionLoaded(msg)
	case peopleDirectoryLoadedMsg:
		return m.handlePeopleDirectoryLoaded(msg)
	case peopleContactLoadedMsg:
		return m.handlePeopleContactLoaded(msg)
	case peopleRelationshipLoadedMsg:
		return m.handlePeopleRelationshipLoaded(msg)
	case peoplePromotedMsg:
		return m.handlePeoplePromoted(msg)
	case peopleAttributesLoadedMsg:
		return m.handlePeopleAttributesLoaded(msg)
	case peopleBriefLoadedMsg:
		return m.handlePeopleBriefLoaded(msg)
	case peopleBriefCommandMsg:
		return m.handlePeopleBriefCommand(msg)
	case peopleFieldCreatedMsg:
		return m.handlePeopleFieldCreated(msg)
	case peopleAttributeSetMsg:
		return m.handlePeopleAttributeSet(msg)
	case peopleInboxesLoadedMsg:
		return m.handlePeopleInboxesLoaded(msg)
	case peopleConversationsLoadedMsg:
		return m.handlePeopleConversationsLoaded(msg)
	case peopleConversationMessagesLoadedMsg:
		return m.handlePeopleConversationMessagesLoaded(msg)
	case peopleMessageLoadedMsg:
		return m.handlePeopleMessageLoaded(msg)
	case peopleMeetingsLoadedMsg:
		return m.handlePeopleMeetingsLoaded(msg)
	case peopleMeetingLoadedMsg:
		return m.handlePeopleMeetingLoaded(msg)
	case peopleFilesLoadedMsg:
		return m.handlePeopleFilesLoaded(msg)
	case peopleFileMessageLoadedMsg:
		return m.handlePeopleFileMessageLoaded(msg)
	case peopleFileExportedMsg:
		return m.handlePeopleFileExported(msg)
	case peopleActivityLoadedMsg:
		return m.handlePeopleActivityLoaded(msg)
	case peopleActivityMessageLoadedMsg:
		return m.handlePeopleActivityMessageLoaded(msg)
	case actions.ExportResultMsg:
		return m.handleExportResult(msg)
	case actions.SaveMessageResultMsg:
		m.savingMessage = false
		return m.showExportResult(actions.ExportResultMsg(msg), func(m *Model) tea.Cmd {
			m.savingMessage = true
			return nil
		})
	case messagesLoadedMsg:
		return m.handleMessagesLoaded(msg)
	case messageDetailLoadedMsg:
		return m.handleMessageDetailLoaded(msg)
	case threadMessagesLoadedMsg:
		return m.handleThreadMessagesLoaded(msg)
	case searchResultsMsg:
		return m.handleSearchResults(msg)
	case deletionPreparedMsg:
		return m.handleDeletionPrepared(msg)
	case flashClearMsg:
		return m.handleFlashClear()
	case searchDebounceMsg:
		return m.handleSearchDebounce(msg)
	case spinnerTickMsg:
		return m.handleSpinnerTick()
	// Text mode messages
	case textConversationsLoadedMsg:
		return m.handleTextConversationsLoaded(msg)
	case textAggregateLoadedMsg:
		return m.handleTextAggregateLoaded(msg)
	case textMessagesLoadedMsg:
		return m.handleTextMessagesLoaded(msg)
	case textMessageLoadedMsg:
		return m.handleTextMessageLoaded(msg)
	case textSearchResultMsg:
		return m.handleTextSearchResult(msg)
	case textStatsLoadedMsg:
		return m.handleTextStatsLoaded(msg)
	case meetingMessagesLoadedMsg:
		return m.handleMeetingMessagesLoaded(msg)
	case meetingSearchLoadedMsg:
		return m.handleMeetingSearchLoaded(msg)
	case timelineLoadedMsg:
		return m.handleTimelineMsg(msg)
	case timelineReaderLoadedMsg:
		return m.handleTimelineReaderLoaded(msg)
	case meetingDetailLoadedMsg:
		return m.handleMeetingDetailLoaded(msg)
	}
	// A late login result may need cancellation even after Settings closes.
	return m.updateSettings(msg)
}

func (m Model) updateSettings(msg tea.Msg) (tea.Model, tea.Cmd) {
	var cmd tea.Cmd
	m.settings, cmd = m.settings.Update(msg)
	if m.settings.Quitting {
		m.quitting = true
	}
	return m, cmd
}

// finishModePresentation settles shared loading state only when the response
// belongs to the mode activation currently on screen.
func (m *Model) finishModePresentation(mode tuiMode, generation uint64) bool {
	if m.mode != mode || m.presentationGeneration != generation {
		return false
	}
	m.transitionBuffer = ""
	m.loading = false
	return true
}

// retryIfFailed is the command a load's result repeats: load when it failed,
// and none when it succeeded.
func retryIfFailed(err error, load tea.Cmd) tea.Cmd {
	if err == nil {
		return nil
	}
	return load
}

// showLoadError opens the error box for a failed load. retry is the command
// that failed; busy restores any loading state specific to that load.
func (m *Model) showLoadError(err error, retry tea.Cmd, busy func(*Model)) {
	m.err = err
	m.modal = modalError
	m.modalResult = err.Error()
	m.modalRetry = nil
	if retry == nil {
		return
	}
	m.modalRetry = func(m *Model) tea.Cmd {
		m.loading = true
		if busy != nil {
			busy(m)
		}
		return tea.Batch(m.startSpinner(), retry)
	}
}

// showListLoadError is showLoadError for a list or aggregate load. Unless
// the failed load was a load-more, which leaves the totals alone, r rereads
// the totals too: the action that failed refreshed them with the list.
func (m *Model) showListLoadError(err error, retry tea.Cmd, busy func(*Model), loadingMore bool) {
	m.showLoadError(err, retry, busy)
	reload := m.modalRetry
	if reload == nil || loadingMore {
		return
	}
	m.modalRetry = func(m *Model) tea.Cmd {
		return tea.Batch(reload(m), m.refreshStats())
	}
}

// handleTextConversationsLoaded processes text conversations load completion.
func (m Model) handleTextConversationsLoaded(msg textConversationsLoadedMsg) (tea.Model, tea.Cmd) {
	if msg.requestID != m.textRequestID {
		return m, nil
	}
	loadedMore := m.textState.conversationsLoadingMore
	m.textState.conversationsLoadingMore = false
	active := m.finishModePresentation(modeTexts, msg.presentationGeneration)
	if !active {
		return m, nil
	}
	if msg.err != nil {
		m.showLoadError(msg.err, msg.retry, nil)
		return m, nil
	}
	m.textState.conversationsComplete = msg.complete
	if loadedMore {
		m.textState.replaceConversationsKeepingSelection(msg.conversations)
	} else {
		m.textState.conversations = msg.conversations
	}
	m.textState.stats = msg.stats
	// Clamp cursor/scrollOffset to new data bounds to prevent
	// out-of-range panics after account change or filter.
	m.textState.clampCursorToConversations()
	return m, nil
}

// handleTextAggregateLoaded processes text aggregate load completion.
func (m Model) handleTextAggregateLoaded(msg textAggregateLoadedMsg) (tea.Model, tea.Cmd) {
	if msg.requestID != m.textRequestID {
		return m, nil
	}
	active := m.finishModePresentation(modeTexts, msg.presentationGeneration)
	if !active {
		return m, nil
	}
	if msg.err != nil {
		m.showLoadError(msg.err, msg.retry, nil)
		return m, nil
	}
	m.textState.aggregateRows = msg.rows
	m.textState.stats = msg.stats
	// Clamp cursor/scrollOffset to new data bounds to prevent
	// out-of-range panics after account change or filter.
	m.textState.clampCursorToAggregates()
	return m, nil
}

// handleTextMessagesLoaded processes text messages load completion.
func (m Model) handleTextMessagesLoaded(msg textMessagesLoadedMsg) (tea.Model, tea.Cmd) {
	if msg.requestID != m.textRequestID {
		return m, nil
	}
	loadedMore := m.textState.messagesLoadingMore
	m.textState.messagesLoadingMore = false
	active := m.finishModePresentation(modeTexts, msg.presentationGeneration)
	if !active {
		return m, nil
	}
	if msg.err != nil {
		m.showLoadError(msg.err, msg.retry, nil)
		return m, nil
	}
	m.textState.messagesComplete = msg.complete
	m.textState.globalSearchTimeline = false
	if m.textState.filter.SearchQuery == "" {
		m.textState.unfilteredMessages = nil
		m.textState.unfilteredMessagesComplete = false
	}
	if loadedMore {
		m.textState.replaceMessagesKeepingSelection(msg.messages)
		m.textState.clampCursorToMessages()
		return m, nil
	}
	m.textState.messages = msg.messages
	m.textState.clampCursorToMessages()
	cmd := m.acceptedSearchAction(msg.query, actions.SearchModeFast, len(msg.messages))
	return m, cmd
}

// handleTextSearchResult processes text search results.
func (m Model) handleTextSearchResult(msg textSearchResultMsg) (tea.Model, tea.Cmd) {
	if msg.requestID != m.textRequestID {
		return m, nil
	}
	active := m.finishModePresentation(modeTexts, msg.presentationGeneration)
	if !active {
		return m, nil
	}
	if msg.err != nil {
		m.showLoadError(msg.err, msg.retry, m.dropTextSearchStep())
		return m, nil
	}
	// Show search results as a timeline. TextSearch returns newest first, so
	// match the order the timeline header reports.
	if m.textState.filter.SortDirection == query.SortAsc {
		slices.Reverse(msg.messages)
	}
	m.textState.messages = msg.messages
	m.textState.level = textLevelTimeline
	m.textState.globalSearchTimeline = true
	m.textState.unfilteredMessages = nil
	m.textState.cursor = 0
	m.textState.scrollOffset = 0
	cmd := m.acceptedSearchAction(msg.query, actions.SearchModeFast, len(msg.messages))
	return m, cmd
}

// dropTextSearchStep removes the back step saved when a failed search was
// submitted from a list, and returns how a retry saves it again. A search from
// the global results, a timeline, saved none.
func (m *Model) dropTextSearchStep() func(*Model) {
	last := len(m.textState.breadcrumbs) - 1
	if m.textState.level == textLevelTimeline || last < 0 {
		return nil
	}
	step := m.textState.breadcrumbs[last]
	m.textState.breadcrumbs = m.textState.breadcrumbs[:last]
	return func(m *Model) {
		m.textState.breadcrumbs = append(m.textState.breadcrumbs, step)
	}
}

// handleTextStatsLoaded processes text stats load completion.
func (m Model) handleTextStatsLoaded(msg textStatsLoadedMsg) (tea.Model, tea.Cmd) {
	if msg.err == nil {
		m.textState.stats = msg.stats
	}
	return m, nil
}

// handleWindowSize processes window resize events.
func (m Model) handleWindowSize(msg tea.WindowSizeMsg) (tea.Model, tea.Cmd) {
	m.transitionBuffer = "" // Clear frozen view on resize to re-render with new dimensions
	m.width = msg.Width
	m.height = msg.Height
	// Clamp dimensions to prevent panics from strings.Repeat with negative count
	if m.width < 0 {
		m.width = 0
	}
	if m.height < 0 {
		m.height = 0
	}
	m.settings.Resize(m.width, m.height)
	m.pageSize = max(m.height-headerFooterLines, 1)
	if m.messageDetail != nil {
		m.reflowMessageDetail()
	}
	for mode := range modeCount {
		if m.parkedMessageReaders[mode].messageDetail != nil {
			m.parkedMessageReaders[mode] = m.reflowMessageReader(
				m.parkedMessageReaders[mode],
			)
		}
	}
	if m.meetingState.detail != nil {
		m.reflowMeetingDetail()
	}
	if m.peopleState.parkedMeetingState.detail != nil {
		m.peopleState.parkedMeetingState = m.reflowMeetingReader(
			m.peopleState.parkedMeetingState,
		)
	}
	if m.timelineState.meeting.detail != nil {
		m.timelineState.meeting = m.reflowMeetingReader(m.timelineState.meeting)
	}
	if m.timelineState.result != nil {
		// Header text wraps to the terminal width.
		m.rebuildTimelineRows()
		m.revealTimelineCursor()
	}
	return m, nil
}

// handleDataLoaded processes aggregate data load completion.
func (m Model) handleDataLoaded(msg dataLoadedMsg) (tea.Model, tea.Cmd) {
	// Ignore stale responses from previous loads
	if msg.requestID != m.aggregateRequestID {
		return m, nil
	}
	active := m.finishModePresentation(modeEmail, msg.presentationGeneration)
	if active {
		m.inlineSearchLoading = false
		m.aggregateLoadFailed = msg.err != nil
	}
	if msg.err != nil {
		if active {
			m.showListLoadError(query.HintRepairEncoding(msg.err), msg.retry, nil, false)
		}
		m.restorePosition = false // Clear flag on error to prevent stale state
		return m, nil
	}

	if active {
		m.err = nil
		if m.modal == modalError {
			m.modal = modalNone
		}
	}
	m.rows = msg.rows
	// Only reset position on fresh loads, not when restoring from breadcrumb
	if m.restorePosition {
		m.clampCursor(len(m.rows))
	} else {
		m.cursor = 0
		m.scrollOffset = 0
	}
	m.restorePosition = false // Clear flag after use

	// When search filter is active, use distinct message stats from the
	// filtered stats query. This avoids inflated totals from 1:N views
	// (Recipients, Labels) where summing row.Count overcounts.
	if msg.filteredStats != nil {
		m.contextStats = msg.filteredStats
	} else if m.searchQuery != "" {
		// Fallback if stats query failed: sum row counts
		m.contextStats = m.sumRowStats(msg.rows)
	} else if m.level == levelAggregates {
		// Clear contextStats when no search filter at top level
		m.contextStats = nil
	}
	if active {
		cmd := m.acceptedSearchAction(msg.searchQuery, actions.SearchModeFast, len(msg.rows))
		return m, cmd
	}
	return m, nil
}

// sumRowStats computes total stats by summing aggregate row counts.
func (m Model) sumRowStats(rows []query.AggregateRow) *query.TotalStats {
	var totalCount, totalSize, totalAttachments int64
	for _, row := range rows {
		totalCount += row.Count
		totalSize += row.TotalSize
		totalAttachments += row.AttachmentCount
	}
	return &query.TotalStats{
		MessageCount:    totalCount,
		TotalSize:       totalSize,
		AttachmentCount: totalAttachments,
	}
}

// handleStatsLoaded processes stats load completion.
func (m Model) handleStatsLoaded(msg statsLoadedMsg) (tea.Model, tea.Cmd) {
	if msg.requestID != m.statsRequestID || msg.presentationGeneration != m.presentationGeneration {
		return m, nil
	}
	if msg.err == nil {
		m.stats = msg.stats
	}
	return m, nil
}

// handleAccountsLoaded processes accounts load completion.
func (m Model) handleAccountsLoaded(msg accountsLoadedMsg) (tea.Model, tea.Cmd) {
	if msg.err != nil {
		// A failed reread during catalog recovery keeps to the backoff.
		if m.accountCatalogRetries > 0 {
			return m.scheduleAccountCatalogRetry()
		}
		return m, nil
	}
	m.accountsLoaded = true
	if msg.catalogUnavailable {
		keepKnownVirtualAccounts(msg.accounts, m.accounts)
	}
	m.replaceAccounts(msg.accounts)
	if !msg.catalogUnavailable {
		m.accountCatalogRetries = 0
		return m, nil
	}
	return m.scheduleAccountCatalogRetry()
}

// scheduleAccountCatalogRetry rereads accounts after the next backoff delay,
// until the delays run out.
func (m Model) scheduleAccountCatalogRetry() (tea.Model, tea.Cmd) {
	if m.accountCatalogRetries >= len(accountCatalogRetryDelays) {
		return m, nil
	}
	delay := accountCatalogRetryDelays[m.accountCatalogRetries]
	m.accountCatalogRetries++
	return m, tea.Tick(delay, func(time.Time) tea.Msg { return accountCatalogRetryMsg{} })
}

// keepKnownVirtualAccounts gives an account that arrived without receiving
// addresses the ones previous held. The daemon already passes along its last
// known children, so only accounts it has none for fall back.
func keepKnownVirtualAccounts(accounts, previous []query.AccountInfo) {
	known := make(map[int64][]store.VirtualAccount, len(previous))
	for _, account := range previous {
		known[account.ID] = account.VirtualAccounts
	}
	for i := range accounts {
		if len(accounts[i].VirtualAccounts) == 0 {
			accounts[i].VirtualAccounts = known[accounts[i].ID]
		}
	}
}

// replaceAccounts swaps in a new account list and keeps an open account
// selector on the option it highlighted, whose position the new list can
// shift.
func (m *Model) replaceAccounts(accounts []query.AccountInfo) {
	var highlighted *scopeOption
	if m.modal == modalAccountSelector {
		if options := m.selectorOptions(); m.modalCursor >= 0 && m.modalCursor < len(options) {
			highlighted = &options[m.modalCursor]
		}
	}
	m.accounts = accounts
	if highlighted == nil {
		return
	}
	for i, option := range m.selectorOptions() {
		if sameScopeOption(*highlighted, option) {
			m.modalCursor = i
			return
		}
	}
	m.modalCursor = 0
}

// sameScopeOption reports whether two selector options pick the same scope.
func sameScopeOption(a, b scopeOption) bool {
	if a.kind != b.kind {
		return false
	}
	switch a.kind {
	case scopeOptionAll:
		return true
	case scopeOptionVirtual:
		return a.virtualAccount != nil && b.virtualAccount != nil && a.virtualAccount.Key == b.virtualAccount.Key
	case scopeOptionAccount:
		return a.accountID != nil && b.accountID != nil && *a.accountID == *b.accountID
	case scopeOptionCollection:
		return a.collection.Name == b.collection.Name
	default:
		return false
	}
}

func (m Model) handleCollectionScopesLoaded(msg collectionScopesLoadedMsg) (tea.Model, tea.Cmd) {
	if msg.err == nil {
		m.collectionScopes = msg.scopes
	}
	return m, nil
}

// handleUpdateCheck processes update check completion.
func (m Model) handleUpdateCheck(msg updateCheckMsg) (tea.Model, tea.Cmd) {
	m.updateAvailable = msg.version
	m.updateIsDevBuild = msg.isDevBuild
	return m, nil
}

// handleMessagesLoaded processes message list load completion.
func (m Model) handleMessagesLoaded(msg messagesLoadedMsg) (tea.Model, tea.Cmd) {
	// Ignore stale responses from previous loads
	if msg.requestID != m.loadRequestID {
		return m, nil
	}
	active := m.finishModePresentation(modeEmail, msg.presentationGeneration)
	if active {
		m.inlineSearchLoading = false
	}
	m.msgListLoadingMore = false
	if msg.err != nil {
		if active {
			m.showListLoadError(query.HintRepairEncoding(msg.err), msg.retry, func(m *Model) { m.msgListLoadingMore = msg.append }, msg.append)
		}
		m.restorePosition = false // Clear flag on error to prevent stale state
	} else {
		if active {
			m.err = nil
			if m.modal == modalError {
				m.modal = modalNone
			}
		}
		if msg.append {
			// Append paginated results to existing list
			m.messages = append(m.messages, msg.messages...)
			// Mark complete if append returned no new messages (end of data)
			if len(msg.messages) == 0 {
				m.msgListComplete = true
			}
		} else {
			m.messages = msg.messages
			if msg.stats != nil && m.level == levelMessageList {
				m.contextStats = msg.stats
			}
			m.msgListComplete = false // Reset on fresh load
			// Only reset position on fresh loads, not when restoring from breadcrumb
			if m.restorePosition {
				m.clampCursor(len(m.messages))
			} else {
				m.cursor = 0
				m.scrollOffset = 0
			}
		}
		m.restorePosition = false // Clear flag after use
		// Update pagination offset
		m.msgListOffset = len(m.messages)
	}
	return m, nil
}

// handleMessageDetailLoaded processes message detail load completion.
func (m Model) handleMessageDetailLoaded(msg messageDetailLoadedMsg) (tea.Model, tea.Cmd) {
	// Ignore stale responses from previous loads
	if msg.requestID != m.detailRequestID {
		return m, nil
	}
	active := m.finishModePresentation(modeEmail, msg.presentationGeneration)
	if msg.err != nil {
		if active {
			m.showLoadError(query.HintRepairEncoding(msg.err), msg.retry, nil)
		}
	} else {
		if active {
			m.err = nil
			if m.modal == modalError {
				m.modal = modalNone
			}
		}
		if m.mode == modeEmail {
			m.messageDetail = msg.detail
			m.detailScroll = 0
			m.pendingDetailSubject = ""
			m.reflowMessageDetail()
		} else {
			reader := m.parkedMessageReaders[modeEmail]
			reader.messageDetail = msg.detail
			reader.detailScroll = 0
			reader.pendingDetailSubject = ""
			m.parkedMessageReaders[modeEmail] = m.reflowMessageReader(reader)
		}
	}
	return m, nil
}

// handleThreadMessagesLoaded processes thread messages load completion.
func (m Model) handleThreadMessagesLoaded(msg threadMessagesLoadedMsg) (tea.Model, tea.Cmd) {
	// Ignore stale responses from previous loads
	if msg.requestID != m.loadRequestID {
		return m, nil
	}
	active := m.finishModePresentation(modeEmail, msg.presentationGeneration)
	if msg.err != nil {
		if active {
			m.showLoadError(query.HintRepairEncoding(msg.err), msg.retry, nil)
		}
	} else {
		if active {
			m.err = nil
		}
		m.threadMessages = msg.messages
		m.threadConversationID = msg.conversationID
		m.threadTruncated = msg.truncated
		// Reset cursor/scroll for thread view
		m.threadCursor = 0
		m.threadScrollOffset = 0
	}
	return m, nil
}

// handleSearchResults processes search results load completion.
func (m Model) handleSearchResults(msg searchResultsMsg) (tea.Model, tea.Cmd) {
	// Ignore stale responses from previous searches
	if msg.requestID != m.searchRequestID {
		return m, nil
	}
	active := m.finishModePresentation(modeEmail, msg.presentationGeneration)
	if active {
		m.inlineSearchLoading = false
		m.searchLoadingMore = false
	}
	if msg.err != nil {
		if active {
			m.showSearchError(msg)
		}
		return m, nil
	}

	if active {
		m.err = nil
		if m.modal == modalError {
			m.modal = modalNone
		}
	}
	if msg.append {
		m.appendSearchResults(msg)
	} else {
		m.replaceSearchResults(msg)
	}
	if active && !msg.append {
		cmd := m.acceptedSearchAction(msg.query, msg.searchMode, len(msg.messages))
		return m, cmd
	}
	return m, nil
}

// withSemanticSetupCommand names the command that turns on search by meaning,
// and where to run it when the daemon is remote.
func (m Model) withSemanticSetupCommand(err error) error {
	if !errors.Is(err, vector.ErrNotEnabled) {
		return err
	}
	if m.remoteDaemon {
		return fmt.Errorf("%w; on the daemon host:\nmsgvault setup providers", vector.ErrNotEnabled)
	}
	return fmt.Errorf("%w:\nmsgvault setup providers", vector.ErrNotEnabled)
}

// showSearchError reports a failed search. An error box over the open search
// bar would swallow the next typed key, so live results show it on the bar's
// line instead; Enter reruns the search and shows the box.
func (m *Model) showSearchError(msg searchResultsMsg) {
	err := query.HintRepairEncoding(msg.err)
	m.searchFailed = true
	if m.inlineSearchActive {
		m.inlineSearchError = strings.Join(strings.Fields(err.Error()), " ")
		return
	}
	m.showListLoadError(err, msg.retry, func(m *Model) { m.searchLoadingMore = msg.append }, msg.append)
}

// appendSearchResults appends paginated search results to existing results.
func (m *Model) appendSearchResults(msg searchResultsMsg) {
	m.messages = append(m.messages, msg.messages...)
	m.searchOffset += len(msg.messages)
	if msg.totalCount >= 0 {
		m.searchTotalCount = msg.totalCount
	}
	// Update contextStats when total is unknown so header reflects loaded count
	if m.searchTotalCount == -1 && m.contextStats != nil {
		m.contextStats.MessageCount = int64(len(m.messages))
	}
}

// replaceSearchResults replaces the current results with new search results.
func (m *Model) replaceSearchResults(msg searchResultsMsg) {
	m.messages = msg.messages
	m.searchFailed = false
	m.searchOffset = len(msg.messages)
	m.searchTotalCount = msg.totalCount
	m.cursor = 0
	m.scrollOffset = 0

	// Set contextStats for search results to update header metrics.
	// When fresh stats are provided (msg.stats != nil), always use them —
	// they reflect the current search accurately. Only fall back to
	// preserving existing drill-down stats when no fresh stats are available
	// (e.g. deep/FTS search which doesn't compute aggregate stats).
	switch {
	case msg.totalCount > 0:
		if msg.stats != nil {
			// Use fresh aggregate stats from SearchFastWithStats
			m.contextStats = msg.stats
		} else if m.contextStats != nil && (m.contextStats.TotalSize > 0 || m.contextStats.AttachmentCount > 0) {
			// No fresh stats — preserve drill-down stats, only update MessageCount
			m.contextStats.MessageCount = msg.totalCount
		} else {
			m.contextStats = &query.TotalStats{MessageCount: msg.totalCount}
		}
	case msg.totalCount == -1:
		// Unknown total, use loaded count
		if msg.stats != nil {
			m.contextStats = msg.stats
			m.contextStats.MessageCount = int64(len(msg.messages))
		} else if m.contextStats != nil && (m.contextStats.TotalSize > 0 || m.contextStats.AttachmentCount > 0) {
			m.contextStats.MessageCount = int64(len(msg.messages))
		} else {
			m.contextStats = &query.TotalStats{MessageCount: int64(len(msg.messages))}
		}
	default:
		// Zero results: clear stale contextStats from previous view
		m.contextStats = &query.TotalStats{MessageCount: 0}
	}
	// Transition to message list view showing search results
	m.level = levelMessageList
}

// handleFlashClear processes flash message clear timeout.
func (m Model) handleFlashClear() (tea.Model, tea.Cmd) {
	// Clear flash message if it hasn't been updated since the timer started
	if time.Now().After(m.flashExpiresAt) || m.flashExpiresAt.IsZero() {
		m.flashMessage = ""
	}
	return m, nil
}

// handleExportResult processes message and attachment action completion.
func (m Model) handleExportResult(msg exportResultMsg) (tea.Model, tea.Cmd) {
	m.loading = false
	return m.showExportResult(msg, func(m *Model) tea.Cmd {
		m.loading = true
		return m.startSpinner()
	})
}

// showExportResult reports a finished action. busy restores the state the
// action ran under, for when a failed one is retried.
func (m Model) showExportResult(msg actions.ExportResultMsg, busy func(*Model) tea.Cmd) (tea.Model, tea.Cmd) {
	m.modal = modalExportResult
	m.modalRetry = nil
	if retry := msg.Retry; retry != nil {
		m.modalRetry = func(m *Model) tea.Cmd {
			return tea.Batch(busy(m), retry)
		}
	}
	m.modalResultTitle = msg.Title
	if msg.Err != nil && msg.Result == "" {
		m.modalResult = msg.Err.Error()
	} else {
		m.modalResult = msg.Result
	}
	return m, nil
}

// handleSearchDebounce processes debounced inline search triggers.
func (m Model) handleSearchDebounce(msg searchDebounceMsg) (tea.Model, tea.Cmd) {
	// Ignore stale debounce timers (user typed more since timer started)
	if msg.debounceID != m.inlineSearchDebounce {
		return m, nil
	}
	// Execute inline search for live updates
	if !m.inlineSearchActive {
		return m, nil
	}

	if err := m.searchInputValidationError(msg.query); err != nil {
		m.invalidateInlineSearchRequests()
		m.inlineSearchLoading = false
		m.inlineSearchError = err.Error()
		return m, nil
	}

	m.inlineSearchError = ""
	m.searchQuery = msg.query
	if m.searchQuery == "" {
		m.contextStats = nil
	}
	m.inlineSearchLoading = true
	spinCmd := m.startSpinner()

	if m.level == levelMessageList {
		// Message list: use search engine for live results
		m.syncSearchScope()
		m.invalidateInlineSearchRequests()
		if msg.query == "" {
			// Empty query: reload unfiltered messages
			m.clearAllSelections()
			return m, tea.Batch(spinCmd, m.loadMessages())
		}
		m.prepareSearchReplacement()
		return m, tea.Batch(spinCmd, m.loadSearch(msg.query))
	}
	// Aggregate views: reload aggregates with search filter
	m.clearAllSelections()
	m.aggregateRequestID++
	return m, tea.Batch(spinCmd, m.loadData())
}

// handleSpinnerTick processes spinner animation ticks.
func (m Model) handleSpinnerTick() (tea.Model, tea.Cmd) {
	// Only advance if still loading (any loading state)
	if m.isLoading() {
		m.spinnerFrame = (m.spinnerFrame + 1) % len(spinnerFrames)
		return m, spinnerTick()
	}
	m.spinnerActive = false
	return m, nil
}

// settingsShortcutAvailable reports whether comma is a shell command in the
// current interaction state. Active text inputs own printable characters.
func (m Model) settingsShortcutAvailable() bool {
	if m.modal != modalNone {
		return false
	}
	switch m.mode {
	case modePeople:
		if m.peopleState.form.Overlay != contactform.None || m.peopleState.directory.SearchActive {
			return false
		}
		if (m.peopleState.level == peopleLevelMessage ||
			m.peopleState.level == peopleLevelActivityMessage) && m.detailSearchActive {
			return false
		}
		return m.peopleState.level != peopleLevelMeetingDetail || !m.meetingState.detailSearchActive
	case modeMeetings:
		return !m.meetingState.searchActive &&
			(m.meetingState.level != meetingLevelDetail || !m.meetingState.detailSearchActive)
	case modeTexts:
		return !m.inlineSearchActive &&
			(m.textState.level != textLevelDetail || !m.detailSearchActive)
	default:
		return !m.inlineSearchActive &&
			(m.level != levelMessageDetail || !m.detailSearchActive)
	}
}

// handleKeyPress processes keyboard input.
func (m Model) handleKeyPress(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if m.settings.Active() {
		return m.updateSettings(msg)
	}

	// Resolving every deletion match is view-independent. Keep the current
	// scope stable until it finishes, while still allowing cancellation and
	// the normal quit flow from every mode.
	if m.deletionLoading {
		switch msg.String() {
		case keyNameEsc:
			m.cancelDeletionResolution()
			return m.showFlash("Deletion match resolution canceled")
		case "q", keyNameCtrlC:
			m.cancelDeletionResolution()
		default:
			return m, nil
		}
	}

	timelineSearchActive := m.mode == modeTimeline && (m.timelineState.reader == timelineReaderMessage && m.detailSearchActive ||
		m.timelineState.reader == timelineReaderMeeting && m.timelineState.meeting.detailSearchActive)
	if msg.String() == "," && m.settingsShortcutAvailable() && !timelineSearchActive {
		return m.updateSettings(msg)
	}
	if m.mode == modeTimeline {
		return m.handleTimelineKeyPress(msg)
	}
	if m.mode == modePeople {
		return m.handlePeopleKeyPress(msg)
	}
	// Route to Texts mode handler when active
	if m.mode == modeTexts {
		return m.handleTextKeyPress(msg)
	}
	if m.mode == modeMeetings {
		return m.handleMeetingKeyPress(msg)
	}

	// Handle modal first (error modals must dismiss even during search)
	if m.modal != modalNone {
		return m.handleModalKeys(msg)
	}

	// Handle inline search (takes priority over view)
	if m.inlineSearchActive {
		return m.handleInlineSearchKeys(msg)
	}

	// Handle based on current view level
	switch m.level {
	case levelAggregates, levelDrillDown:
		return m.handleAggregateKeys(msg)
	case levelMessageList:
		return m.handleMessageListKeys(msg)
	case levelMessageDetail:
		return m.handleMessageDetailKeys(msg)
	case levelThreadView:
		return m.handleThreadViewKeys(msg)
	}
	return m, nil
}

// ensureThreadCursorVisible adjusts scroll offset to keep cursor visible in thread view.

// navigateDetailPrev navigates to the previous message in list/thread order.
// Left arrow moves towards the first item (lower index).

// navigateDetailNext navigates to the next message in list/thread order.
// Right arrow moves towards the last item (higher index).

// showFlash displays a temporary flash message.
func (m Model) showFlash(message string) (tea.Model, tea.Cmd) {
	m.flashMessage = message
	m.flashExpiresAt = time.Now().Add(flashDuration)
	return m, tea.Tick(flashDuration, func(t time.Time) tea.Msg {
		return flashClearMsg{}
	})
}

// detailPageSize returns the page size for detail view (2 more than table views).
func (m *Model) detailPageSize() int {
	return m.pageSize + 2
}

// clampDetailScroll ensures detailScroll stays within valid bounds.
func (m *Model) clampDetailScroll() {
	maxScroll := max(m.detailLineCount-m.detailPageSize(), 0)
	if m.detailScroll > maxScroll {
		m.detailScroll = maxScroll
	}
}

func (m *Model) reflowMessageDetail() {
	m.updateDetailLineCount()
	if m.detailSearchQuery != "" {
		m.findDetailMatches()
		if m.detailSearchMatchIndex >= len(m.detailSearchMatches) {
			if len(m.detailSearchMatches) > 0 {
				m.detailSearchMatchIndex = len(m.detailSearchMatches) - 1
			} else {
				m.detailSearchMatchIndex = 0
			}
		}
	}
	m.clampDetailScroll()
}

func (m Model) reflowMessageReader(reader messageReaderState) messageReaderState {
	m.messageReaderState = reader
	m.reflowMessageDetail()
	return m.messageReaderState
}

func (m *Model) reflowMeetingDetail() {
	matchIndex := m.meetingState.detailSearchMatchIndex
	if m.meetingState.detailSearchQuery != "" {
		m.findMeetingDetailMatches()
		if len(m.meetingState.detailSearchMatches) > 0 {
			m.meetingState.detailSearchMatchIndex = min(
				matchIndex, len(m.meetingState.detailSearchMatches)-1,
			)
		}
	}
	m.clampMeetingDetailScroll()
}

func (m Model) reflowMeetingReader(reader meetingState) meetingState {
	m.meetingState = reader
	m.reflowMeetingDetail()
	return m.meetingState
}

// findDetailMatches records the screen line where each occurrence of the detail
// search query starts.
func (m *Model) findDetailMatches() {
	m.detailSearchMatches = nil
	if m.detailSearchQuery == "" || m.messageDetail == nil {
		return
	}
	for _, spans := range m.detailFindMatches(m.detailSearchQuery) {
		m.detailSearchMatches = append(m.detailSearchMatches, spans[0].line)
	}
}

// scrollToDetailMatch scrolls the detail view to show the current match.
func (m *Model) scrollToDetailMatch() {
	if len(m.detailSearchMatches) == 0 || m.detailSearchMatchIndex >= len(m.detailSearchMatches) {
		return
	}
	targetLine := m.detailSearchMatches[m.detailSearchMatchIndex]
	pageSize := m.detailPageSize()
	// Center the match in the viewport
	m.detailScroll = max(targetLine-pageSize/2, 0)
	m.clampDetailScroll()
}

// updateDetailLineCount recalculates the line count for scroll bounds.
// This is called when message detail is loaded or window is resized.
func (m *Model) updateDetailLineCount() {
	if m.messageDetail == nil {
		m.detailLineCount = 0
		return
	}
	lines := m.buildDetailLines()
	m.detailLineCount = len(lines)
}

// goBack returns to the previous view level.

// handleModalKeys handles keys when a modal is displayed.

// stageForDeletion prepares messages for deletion via the ActionController.
func (m Model) stageForDeletion() (tea.Model, tea.Cmd) {
	return m.stageForDeletionContext(false)
}

func (m Model) stageAllMatchesForDeletion() (tea.Model, tea.Cmd) {
	return m.stageAllMatchesForDeletionContext(m.deletionContext(true))
}

func (m Model) stageAllMatchesForDeletionContext(ctx actions.DeletionContext) (tea.Model, tea.Cmd) {
	if m.deletionLoading {
		return m, nil
	}

	m.deletionRequestID++
	requestID := m.deletionRequestID
	m.deletionLoading = true
	resolveContext, cancel := context.WithCancel(context.Background())
	m.deletionCancel = cancel
	spinCmd := m.startSpinner()
	resolveCmd := safeCmdWithPanic(
		func() tea.Msg {
			manifest, err := m.actions.StageForDeletionContext(resolveContext, ctx)
			return deletionPreparedMsg{manifest: manifest, err: err, requestID: requestID, retry: retryAllMatchesStage(ctx)}
		},
		func(r any) tea.Msg {
			return deletionPreparedMsg{
				err: fmt.Errorf("bulk deletion target resolution panic: %v", r), requestID: requestID,
			}
		},
	)
	return m, tea.Batch(spinCmd, resolveCmd)
}

func (m Model) stageForDeletionContext(allMatches bool) (tea.Model, tea.Cmd) {
	manifest, err := m.actions.StageForDeletion(m.deletionContext(allMatches))
	return m.applyPreparedDeletion(manifest, err, retryStage(allMatches))
}

func (m Model) deletionContext(allMatches bool) actions.DeletionContext {
	scope := m.sourceScope
	var drillFilter *query.MessageFilter
	if m.hasDrillFilter() {
		f := m.drillFilter
		drillFilter = &f
	}
	dctx := actions.DeletionContext{
		AggregateSelection: m.selection.aggregateKeys,
		MessageSelection:   m.selection.messageIDs,
		AggregateViewType:  m.selection.aggregateViewType,
		AccountFilter:      scope.accountID,
		SourceIDs:          copySourceIDs(scope.sourceIDs),
		Accounts:           m.accounts,
		TimeGranularity:    m.timeGranularity,
		Messages:           m.messages,
		DrillFilter:        drillFilter,
		AllMatches:         allMatches,
		SearchQuery:        m.searchQuery,
		SearchMode:         m.searchMode,
		MatchFilter:        m.currentSearchFilter(),
	}
	if allMatches {
		// Space selections are a different command scope. Keep them out of both
		// resolution and the manifest audit record for uppercase D.
		dctx.AggregateSelection = nil
		dctx.MessageSelection = nil
	}
	return dctx
}

func (m Model) handleDeletionPrepared(msg deletionPreparedMsg) (tea.Model, tea.Cmd) {
	if msg.requestID != m.deletionRequestID {
		return m, nil
	}
	m.finishDeletionResolution()
	return m.applyPreparedDeletion(msg.manifest, msg.err, msg.retry)
}

func (m *Model) finishDeletionResolution() {
	if m.deletionCancel != nil {
		m.deletionCancel()
		m.deletionCancel = nil
	}
	m.deletionLoading = false
}

func (m *Model) cancelDeletionResolution() {
	if !m.deletionLoading {
		return
	}
	m.deletionRequestID++
	m.finishDeletionResolution()
}

// retryDeletionStage turns a staging step into the repeat r offers after it
// failed.
func retryDeletionStage(stage func(Model) (tea.Model, tea.Cmd)) func(*Model) tea.Cmd {
	return func(m *Model) tea.Cmd {
		updated, cmd := stage(*m)
		if next, ok := updated.(Model); ok {
			*m = next
		}
		return cmd
	}
}

func retryStage(allMatches bool) func(*Model) tea.Cmd {
	return retryDeletionStage(func(m Model) (tea.Model, tea.Cmd) {
		return m.stageForDeletionContext(allMatches)
	})
}

func retryAllMatchesStage(ctx actions.DeletionContext) func(*Model) tea.Cmd {
	return retryDeletionStage(func(m Model) (tea.Model, tea.Cmd) {
		return m.stageAllMatchesForDeletionContext(ctx)
	})
}

// deletionPrepareRetry offers retry only for a failure repeating it can fix,
// so a query the daemon refused gets none.
func deletionPrepareRetry(err error, retry func(*Model) tea.Cmd) func(*Model) tea.Cmd {
	if _, ok := errors.AsType[*actions.RetryableDeletionError](err); ok && retryableAPIError(err) {
		return retry
	}
	return nil
}

func (m Model) applyPreparedDeletion(
	manifest *deletion.Manifest, err error, retry func(*Model) tea.Cmd,
) (tea.Model, tea.Cmd) {
	if err != nil {
		m.modal = modalDeleteResult
		m.modalRetry = deletionPrepareRetry(err, retry)
		m.modalResult = err.Error()
		return m, nil
	}
	m.pendingManifest = manifest
	m.modal = modalDeleteConfirm
	return m, nil
}

// confirmDeletion saves the manifest and shows result.
func (m Model) confirmDeletion() (tea.Model, tea.Cmd) {
	if m.pendingManifest == nil {
		m.modal = modalNone
		return m, nil
	}

	// Save manifest via ActionController
	if err := m.actions.SaveManifest(m.pendingManifest); err != nil {
		m.modal = modalDeleteResult
		m.modalResult = fmt.Sprintf("Error: %v", err)
		// Keep the batch so r can save it again.
		m.modalRetry = retryDeletionStage(Model.confirmDeletion)
		return m, nil
	}

	// Show success
	m.modal = modalDeleteResult
	m.modalRetry = nil
	m.modalResult = fmt.Sprintf("Staged %d messages for deletion.\nBatch ID: %s\nInspect: msgvault delete-staged --list\nDurable execution consent in invoking CLI config: [deletion] remote_enabled = true\nExecute: msgvault delete-staged\nOne-command alternative: MSGVAULT_ENABLE_REMOTE_DELETE=1 msgvault delete-staged",
		len(m.pendingManifest.GmailIDs), m.pendingManifest.ID)

	// Clear selection
	m.selection.aggregateKeys = make(map[string]bool)
	m.selection.messageIDs = make(map[int64]bool)
	m.pendingManifest = nil

	return m, nil
}

// hasSelection returns true if any items are selected.
func (m Model) hasSelection() bool {
	return len(m.selection.aggregateKeys) > 0 || len(m.selection.messageIDs) > 0
}

// selectionCount returns the number of selected items.
func (m Model) selectionCount() int {
	return len(m.selection.aggregateKeys) + len(m.selection.messageIDs)
}

// ensureCursorVisible adjusts scroll offset to keep cursor in view.

// pushBreadcrumb saves the current view state to the navigation history.

// navigateList handles common list navigation keys (up, down, pgup, pgdown, home, end).
// Returns true if the key was handled.

// openAccountSelector opens the account selector modal with cursor at current selection.

// openFilterModal opens the filter toggle modal.

// activateInlineSearch activates the inline search bar with fast search mode.

// toggleAggregateSelection toggles selection for the current aggregate row.

// selectVisibleAggregates selects all visible aggregate rows.

// clearAllSelections clears both aggregate and message selections.

// View implements tea.Model.
func (m Model) View() tea.View {
	var content string
	if m.quitting {
		content = ""
	} else if m.width == 0 {
		content = "Loading..."
	} else if m.settings.Active() {
		// Settings is a shell layer above content transitions. Keep the frozen
		// content frame intact underneath so Esc restores it exactly.
		content = m.settings.View()
	} else if m.transitionBuffer != "" {
		// If view is frozen (during level transitions), return the cached view
		// to prevent flashing while async data loads complete.
		content = m.transitionBuffer
	} else {
		content = m.renderView()
	}

	view := tea.NewView(content)
	view.AltScreen = true
	return view
}

// renderView renders the current view based on the active level.
// Separated from View() so transitions can capture the current output
// before changing state (for the transitionBuffer pattern).
func (m Model) renderView() string {
	if m.settings.Active() {
		return m.settings.View()
	}
	if m.mode == modeTimeline {
		return m.renderTimelineView()
	}
	if m.mode == modePeople {
		return m.renderPeopleView()
	}
	if m.mode == modeTexts {
		return m.renderTextView()
	}
	if m.mode == modeMeetings {
		return m.renderMeetingView()
	}

	switch m.level {
	case levelAggregates, levelDrillDown:
		return fmt.Sprintf("%s\n%s\n%s",
			m.headerView(),
			m.aggregateTableView(),
			m.footerView(),
		)
	case levelMessageList:
		return fmt.Sprintf("%s\n%s\n%s",
			m.headerView(),
			m.messageListView(),
			m.footerView(),
		)
	case levelMessageDetail:
		return fmt.Sprintf("%s\n%s\n%s",
			m.headerView(),
			m.messageDetailView(),
			m.footerView(),
		)
	case levelThreadView:
		return fmt.Sprintf("%s\n%s\n%s",
			m.headerView(),
			m.threadView(),
			m.footerView(),
		)
	}

	return ""
}

// exportAttachments exports selected attachments to a zip file asynchronously.
func (m Model) exportAttachments() (tea.Model, tea.Cmd) {
	if m.messageDetail == nil || len(m.messageDetail.Attachments) == 0 {
		m.modal = modalNone
		return m.showFlash("No attachments to export")
	}

	cmd := m.actions.ExportAttachments(m.messageDetail, m.exportSelection)
	if cmd == nil {
		return m.showFlash("No attachments selected")
	}

	m.modal = modalNone
	m.loading = true
	m.exportSelection = nil
	return m, cmd
}

// displayedDetail returns the message or meeting detail the current screen
// renders, or nil when no reader is visible.
func (m Model) displayedDetail() *query.MessageDetail {
	switch {
	case m.mode == modeTimeline && m.timelineState.reader == timelineReaderMessage,
		m.mode == modeEmail && m.level == levelMessageDetail,
		m.mode == modeTexts && m.textState.level == textLevelDetail,
		m.mode == modePeople && (m.peopleState.level == peopleLevelActivityMessage || m.peopleState.level == peopleLevelMessage):
		return m.messageDetail
	case m.mode == modeMeetings && m.meetingState.level == meetingLevelDetail,
		m.mode == modePeople && m.peopleState.level == peopleLevelMeetingDetail:
		return m.meetingState.detail
	case m.mode == modeTimeline && m.timelineState.reader == timelineReaderMeeting:
		return m.timelineState.meeting.detail
	default:
		return nil
	}
}

func (m Model) reportActionCmd(event, property, value string) tea.Cmd {
	if m.reportAction == nil {
		return nil
	}
	return reportTelemetryCmd(func(ctx context.Context) error { return m.reportAction(ctx, event, property, value) })
}

func reportTelemetryCmd(report func(context.Context) error) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = report(ctx)
		return nil
	}
}

func (m *Model) acceptedSearchAction(query string, mode actions.SearchMode, count int) tea.Cmd {
	submitted := m.submittedQuery == query
	m.submittedQuery = ""
	if strings.TrimSpace(query) == "" {
		return nil
	}
	kind := "text"
	if mode == actions.SearchModeSemantic {
		kind = "hybrid"
	}
	var empty tea.Cmd
	if submitted && count == 0 {
		empty = m.reportActionCmd("search_empty", "search_type", kind)
	}
	return tea.Batch(m.reportActionCmd("search_run", "search_type", kind), empty)
}
