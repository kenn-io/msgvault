package tui

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/fbmessenger"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/teams"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/tui/actions"
	"go.kenn.io/msgvault/internal/tui/tuitest"
)

// TestFooterPositionDisplay verifies footer position indicator in message list view.
func TestFooterPositionDisplay(t *testing.T) {
	tests := []struct {
		name         string
		msgCount     int
		cursor       int
		contextStats *query.TotalStats
		globalStats  *query.TotalStats
		allMessages  bool
		wantContains []string
		wantMissing  []string
	}{
		{
			name:         "shows cursor/total",
			msgCount:     100,
			cursor:       49,
			wantContains: []string{"50/100"},
		},
		{
			name:         "shows N of M when total > loaded",
			msgCount:     100,
			cursor:       49,
			contextStats: &query.TotalStats{MessageCount: 500},
			wantContains: []string{"50 of 500"},
			wantMissing:  []string{"50/100"},
		},
		{
			name:         "shows N/M when all loaded",
			msgCount:     50,
			cursor:       24,
			contextStats: &query.TotalStats{MessageCount: 50},
			wantContains: []string{"25/50"},
		},
		{
			name:         "falls back to loaded count when no context stats",
			msgCount:     75,
			cursor:       49,
			wantContains: []string{"50/75"},
			wantMissing:  []string{" of "},
		},
		{
			name:         "uses loaded count when context stats smaller",
			msgCount:     100,
			cursor:       49,
			contextStats: &query.TotalStats{MessageCount: 50},
			wantContains: []string{"50/100"},
		},
		{
			name:         "uses global stats for all messages view",
			msgCount:     500,
			cursor:       99,
			globalStats:  &query.TotalStats{MessageCount: 175000},
			allMessages:  true,
			wantContains: []string{"100 of 175000"},
			wantMissing:  []string{"/500"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			builder := NewBuilder().WithMessages(makeMessages(tt.msgCount)...).
				WithPageSize(20).WithSize(100, 30).
				WithLevel(levelMessageList)

			if tt.contextStats != nil {
				builder = builder.WithContextStats(tt.contextStats)
			}
			if tt.globalStats != nil {
				builder = builder.WithStats(tt.globalStats)
			}

			model := builder.Build()
			model.cursor = tt.cursor
			model.allMessages = tt.allMessages

			footer := model.footerView()
			for _, s := range tt.wantContains {
				assert.Contains(t, footer, s, "footer")
			}
			for _, s := range tt.wantMissing {
				assert.NotContains(t, footer, s, "footer should not contain")
			}
		})
	}
}

// TestTabCyclesViewTypeAtAggregates verifies Tab still cycles view types.

// TestHeaderContextStats verifies header shows contextual stats when drilled down.
func TestHeaderContextStats(t *testing.T) {
	globalStats := &query.TotalStats{MessageCount: 10000, TotalSize: 50000000, AttachmentCount: 500}

	tests := []struct {
		name         string
		width        int
		contextStats *query.TotalStats
		wantContains []string
		wantMissing  []string
	}{
		{
			name:         "shows context stats not global",
			width:        100,
			contextStats: &query.TotalStats{MessageCount: 100, TotalSize: 500000},
			wantContains: []string{"100 msgs"},
			wantMissing:  []string{"10000 msgs"},
		},
		{
			name:         "shows attachment count",
			width:        120,
			contextStats: &query.TotalStats{MessageCount: 100, TotalSize: 500000, AttachmentCount: 42},
			wantContains: []string{"42 attchs"},
		},
		{
			name:         "shows zero attachment count",
			width:        120,
			contextStats: &query.TotalStats{MessageCount: 100, TotalSize: 500000, AttachmentCount: 0},
			wantContains: []string{"0 attchs"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			model := NewBuilder().WithSize(tt.width, 20).WithLevel(levelMessageList).
				WithStats(globalStats).
				WithContextStats(tt.contextStats).
				Build()

			header := model.headerView()
			for _, s := range tt.wantContains {
				assert.Contains(t, header, s, "header")
			}
			for _, s := range tt.wantMissing {
				assert.NotContains(t, header, s, "header should not contain")
			}
		})
	}
}

// TestHelpModalOpensWithQuestionMark verifies '?' opens the help modal.
func TestHelpModalOpensWithQuestionMark(t *testing.T) {
	model := NewBuilder().Build()

	// Press '?'
	newModel, _ := model.Update(key('?'))
	m := asModel(t, newModel)

	assert.Equal(t, modalHelp, m.modal, "after '?'")
}

// TestHelpModalClosesOnAnyKey verifies help modal closes on any key.
func TestHelpModalClosesOnAnyKey(t *testing.T) {
	model := NewBuilder().WithModal(modalHelp).Build()

	// Press any key (e.g., Enter)
	newModel, _ := model.Update(keyEnter())
	m := asModel(t, newModel)

	assert.Equal(t, modalNone, m.modal, "after pressing key in help")
}

// TestVKeyReversesSortOrder verifies 'v' reverses sort direction.
func TestVKeyReversesSortOrder(t *testing.T) {
	model := NewBuilder().WithRows(query.AggregateRow{Key: "test", Count: 1}).Build()
	model.sortDirection = query.SortDesc

	// Press 'v'
	newModel, _ := model.Update(key('v'))
	m := asModel(t, newModel)

	assert.Equal(t, query.SortAsc, m.sortDirection, "after 'v'")

	// Press 'v' again
	newModel2, _ := m.Update(key('v'))
	m2 := asModel(t, newModel2)

	assert.Equal(t, query.SortDesc, m2.sortDirection, "after second 'v'")
}

// TestSearchSetsContextStats verifies search results set contextStats for header metrics.

// TestHighlightedColumnsAligned verifies that highlighting search terms in
// aggregate rows doesn't break column alignment.
func TestHighlightedColumnsAligned(t *testing.T) {
	rows := []query.AggregateRow{
		{Key: "alice@example.com", Count: 42, TotalSize: 1024000, AttachmentSize: 512},
		{Key: "bob@example.com", Count: 7, TotalSize: 2048, AttachmentSize: 0},
	}
	model := NewBuilder().WithRows(rows...).
		WithLevel(levelAggregates).WithSize(100, 24).Build()

	// Render without search
	noSearchOutput := model.aggregateTableView()
	noSearchLines := strings.Split(noSearchOutput, "\n")

	// Render with search highlighting "alice"
	model.searchQuery = "alice"
	highlightOutput := model.aggregateTableView()
	highlightLines := strings.Split(highlightOutput, "\n")

	// Compare visible widths — should be identical for each corresponding line
	for i := 0; i < len(noSearchLines) && i < len(highlightLines); i++ {
		noSearchWidth := lipgloss.Width(noSearchLines[i])
		highlightWidth := lipgloss.Width(highlightLines[i])
		assert.Equal(t, noSearchWidth, highlightWidth,
			"line %d: no search: %q | highlight: %q", i, noSearchLines[i], highlightLines[i])
	}
}

// TestListSizesSurviveWideCharacters verifies that rows with an attachment
// marker or double-width characters keep the columns to their right on screen.
func TestListSizesSurviveWideCharacters(t *testing.T) {
	const wide = "山田太郎 会議の議事録"
	msg := query.MessageSummary{
		ID: 1, SourceID: 7, FromName: wide, Subject: wide, SizeEstimate: 648,
		HasAttachments: true,
	}
	row := query.AggregateRow{Key: wide, Count: 3, TotalSize: 648, AttachmentSize: 512}
	m := NewBuilder().WithMessages(msg).WithRows(row).WithSize(100, 24).Build()
	m.threadMessages = []query.MessageSummary{msg}
	m.accounts = []query.AccountInfo{{ID: 7, Identifier: "notes@example.com"}}
	m.meetingState.messages = []query.MessageSummary{msg}
	m.textState.aggregateRows = []query.AggregateRow{row}
	m.textState.conversations = []query.ConversationRow{{
		Title: wide, SourceType: "whatsapp", MessageCount: 3,
		LastMessageAt: time.Date(2026, 1, 2, 15, 4, 0, 0, time.Local),
	}}

	for _, tc := range []struct {
		name, screen, want string // want is the end of the data row
	}{
		{"messages", m.messageListView(), "648 B"},
		{"thread", m.threadView(), "648 B"},
		{"aggregates", m.aggregateTableView(), "648 B        512 B"},
		{"text conversations", m.textConversationsView(), "2026-01-02 15:04"},
		{"text aggregates", m.textAggregateView(), "648 B        512 B"},
		{"meetings", m.meetingListView(), "notes@ex..."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var dataRow string
			for line := range strings.SplitSeq(tuitest.StripANSI(tc.screen), "\n") {
				if strings.Contains(line, "山田") {
					dataRow = line
					break
				}
			}
			assert.Contains(t, dataRow, tc.want)
		})
	}
}

// TestViewTypeRestoredAfterEscFromSubAggregate verifies viewType is restored when
// navigating back from sub-aggregate to message list.

// === Header View Tests ===

// TestHeaderShowsTitleBar verifies the title bar shows msgvault with version.
func TestHeaderShowsTitleBar(t *testing.T) {
	tests := []struct {
		name        string
		version     string
		wantVersion bool   // should version appear in title
		wantText    string // expected version text in brackets
	}{
		{"tagged version", "v0.1.0", true, "[v0.1.0]"},
		{"dev version hidden", "dev", false, ""},
		{"empty version hidden", "", false, ""},
		{"unknown version hidden", "unknown", false, ""},
		{"prerelease version", "v1.0.0-rc1", true, "[v1.0.0-rc1]"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert := assert.New(t)
			model := NewBuilder().WithSize(100, 20).WithViewType(query.ViewSenders).Build()
			model.version = tt.version

			header := model.headerView()
			lines := strings.Split(header, "\n")

			require.GreaterOrEqual(t, len(lines), 2, "expected at least 2 header lines")

			titleText := tuitest.StripANSI(lines[0])
			assert.Contains(titleText, "msgvault", "title bar")
			if tt.wantVersion {
				assert.Contains(titleText, tt.wantText, "title bar version")
			} else {
				assert.NotContains(titleText, "[", "expected no version in title bar")
			}
			assert.Contains(titleText, "All Accounts", "title bar")
		})
	}
}

// TestHeaderDisplay consolidates header display tests into table-driven cases.
func TestHeaderDisplay(t *testing.T) {
	accountID := int64(2)
	tests := []struct {
		name         string
		setup        func() Model
		line         int
		wantContains []string
		wantMissing  []string
	}{
		{
			name: "shows selected account name",
			setup: func() Model {
				return NewBuilder().WithSize(100, 20).
					WithAccounts(
						query.AccountInfo{ID: 1, Identifier: "alice@gmail.com"},
						query.AccountInfo{ID: 2, Identifier: "bob@gmail.com"},
					).
					WithAccountFilter(&accountID).Build()
			},
			line:         0,
			wantContains: []string{"bob@gmail.com"},
		},
		{
			name: "shows view type on line 2",
			setup: func() Model {
				return NewBuilder().WithSize(100, 20).WithViewType(query.ViewSenders).
					WithStats(standardStats()).Build()
			},
			line:         1,
			wantContains: []string{"Sender", "1000 msgs"},
		},
		{
			name: "drill-down uses compact prefix",
			setup: func() Model {
				m := NewBuilder().WithSize(100, 20).
					WithLevel(levelMessageList).WithViewType(query.ViewRecipients).Build()
				m.drillViewType = query.ViewSenders
				m.drillFilter = query.MessageFilter{Sender: "alice@example.com"}
				m.filterKey = "alice@example.com"
				return m
			},
			line:         1,
			wantContains: []string{"S:"},
			wantMissing:  []string{"From:"},
		},
		{
			name: "sub-aggregate shows drill context",
			setup: func() Model {
				m := NewBuilder().WithSize(100, 20).
					WithLevel(levelDrillDown).WithViewType(query.ViewRecipients).
					WithContextStats(&query.TotalStats{MessageCount: 100, TotalSize: 500000}).Build()
				m.drillViewType = query.ViewSenders
				m.drillFilter = query.MessageFilter{Sender: "alice@example.com"}
				return m
			},
			line:         1,
			wantContains: []string{"S:", "alice@example.com", "(by Recipient)", "100 msgs"},
		},
		{
			name: "shows attachment filter indicator",
			setup: func() Model {
				m := NewBuilder().WithSize(100, 20).Build()
				m.filters.attachmentsOnly = true
				return m
			},
			line:         0,
			wantContains: []string{"[Attachments]"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			model := tt.setup()
			header := model.headerView()
			lines := strings.Split(header, "\n")

			require.Greater(t, len(lines), tt.line, "header has only %d lines, need line %d", len(lines), tt.line)

			line := lines[tt.line]
			for _, s := range tt.wantContains {
				assert.Contains(t, line, s, "header line %d", tt.line)
			}
			for _, s := range tt.wantMissing {
				assert.NotContains(t, line, s, "header line %d should not contain", tt.line)
			}
		})
	}
}

// TestViewFitsTerminalHeight verifies View() output fits exactly in terminal height
// when pageSize is calculated via WindowSizeMsg. This catches bugs where header
// line count changes but pageSize calculation isn't updated.
func TestViewFitsTerminalHeight(t *testing.T) {
	model := NewBuilder().
		WithRows(standardRows...).
		WithViewType(query.ViewSenders).
		WithStats(standardStats()).
		Build()

	// Simulate WindowSizeMsg to trigger pageSize calculation (the real code path)
	terminalHeight := 40
	model = resizeModel(t, model, 100, terminalHeight)

	view := model.View().Content
	lines := strings.Split(view, "\n")
	actualLines := countViewLines(view)

	t.Logf("Terminal height: %d, View lines: %d, pageSize: %d", terminalHeight, actualLines, model.pageSize)
	t.Logf("First line: %q", lines[0])
	t.Logf("Last non-empty line: %q", lines[actualLines-1])

	// View should fit exactly in terminal height
	assertViewFitsHeight(t, view, terminalHeight)

	// First line must be title bar
	assert.Contains(t, lines[0], "msgvault", "First line should be title bar")
}

// TestViewFitsTerminalHeightDuringLoading verifies View() output fits during loading state.
func TestViewFitsTerminalHeightDuringLoading(t *testing.T) {
	model := NewBuilder().
		WithRows(standardRows...).
		WithViewType(query.ViewSenders).
		WithStats(standardStats()).
		WithLoading(true).
		Build()

	terminalHeight := 40
	model = resizeModel(t, model, 100, terminalHeight)

	view := model.View().Content
	lines := strings.Split(view, "\n")
	actualLines := countViewLines(view)

	t.Logf("Terminal height: %d, View lines: %d, pageSize: %d (loading=%v)", terminalHeight, actualLines, model.pageSize, model.loading)

	assertViewFitsHeight(t, view, terminalHeight)
	assert.Contains(t, lines[0], "msgvault", "First line should be title bar")
}

// TestViewFitsTerminalHeightWithInlineSearch verifies View() output fits with inline search active.
func TestViewFitsTerminalHeightWithInlineSearch(t *testing.T) {
	model := NewBuilder().
		WithRows(standardRows...).
		WithViewType(query.ViewSenders).
		WithStats(standardStats()).
		Build()
	model.inlineSearchActive = true // Enable inline search

	terminalHeight := 40
	model = resizeModel(t, model, 100, terminalHeight)

	view := model.View().Content
	lines := strings.Split(view, "\n")
	actualLines := countViewLines(view)

	t.Logf("Terminal height: %d, View lines: %d, pageSize: %d (inlineSearch=%v)", terminalHeight, actualLines, model.pageSize, model.inlineSearchActive)

	assertViewFitsHeight(t, view, terminalHeight)
	assert.Contains(t, lines[0], "msgvault", "First line should be title bar")
}

// TestViewFitsTerminalHeightAtMessageList verifies View() output fits at message list level.
func TestViewFitsTerminalHeightAtMessageList(t *testing.T) {
	msgs := []query.MessageSummary{
		{ID: 1, Subject: "Test 1", FromEmail: "alice@example.com", SizeEstimate: 1000},
		{ID: 2, Subject: "Test 2", FromEmail: "bob@example.com", SizeEstimate: 2000},
	}

	model := NewBuilder().
		WithMessages(msgs...).
		WithLevel(levelMessageList).
		WithStats(standardStats()).
		WithContextStats(&query.TotalStats{MessageCount: 2, TotalSize: 3000, AttachmentCount: 0}).
		Build()
	model.filterKey = "alice@example.com"

	terminalHeight := 40
	model = resizeModel(t, model, 100, terminalHeight)

	view := model.View().Content
	lines := strings.Split(view, "\n")
	actualLines := countViewLines(view)

	t.Logf("Terminal height: %d, View lines: %d, pageSize: %d (level=MessageList)", terminalHeight, actualLines, model.pageSize)

	assertViewFitsHeight(t, view, terminalHeight)
	assert.Contains(t, lines[0], "msgvault", "First line should be title bar")
}

// TestViewFitsTerminalHeightAtLongThread verifies that a thread longer than the
// screen leaves the footer and the cursor row visible.
func TestViewFitsTerminalHeightAtLongThread(t *testing.T) {
	assert := assert.New(t)
	model := NewBuilder().WithLevel(levelThreadView).Build()
	model.threadMessages = makeMessages(40)

	terminalHeight := 20
	model = resizeModel(t, model, 100, terminalHeight)

	for i := range model.threadMessages {
		if i > 0 {
			model, _ = sendKey(t, model, keyDown())
		}
		view := model.View().Content
		assertViewFitsHeight(t, view, terminalHeight)
		assert.Contains(view, "▶", "cursor row at message %d", i+1)
		assert.Contains(view, fmt.Sprintf(" %d/40 ", i+1), "position counter")
	}

	// Shrinking leaves the scroll position stale for the new height.
	terminalHeight = 10
	model = resizeModel(t, model, 100, terminalHeight)

	for _, key := range []rune{tea.KeyPgDown, tea.KeyPgUp} {
		model, _ = sendKey(t, model, tea.KeyPressMsg{Code: key})
		view := model.View().Content
		assertViewFitsHeight(t, view, terminalHeight)
		assert.Contains(view, "▶", "cursor row after %s", tea.KeyPressMsg{Code: key})
	}
}

// TestViewFitsTerminalHeightStartupSequence simulates the real startup sequence
// to verify line counts at each stage of initialization.
func TestViewFitsTerminalHeightStartupSequence(t *testing.T) {
	assert := assert.New(t)
	terminalHeight := 40
	terminalWidth := 100

	// Stage 1: Before WindowSizeMsg (width=0)
	model := NewBuilder().
		WithLoading(true).
		WithSize(0, 0).
		Build()

	view1 := model.View().Content
	t.Logf("Stage 1 (before resize): View = %q", view1)
	assert.Equal("Loading...", view1, "Stage 1")

	// Stage 2: After WindowSizeMsg (width/height set, loading=true, no data)
	model = resizeModel(t, model, terminalWidth, terminalHeight)

	view2 := model.View().Content
	lines2 := strings.Split(view2, "\n")
	actualLines2 := countViewLines(view2)
	t.Logf("Stage 2 (after resize, loading=true, no data): lines=%d, pageSize=%d", actualLines2, model.pageSize)
	t.Logf("  First line: %q", truncateTestString(lines2[0]))
	t.Logf("  Last line: %q", truncateTestString(lines2[actualLines2-1]))

	assert.Equal(terminalHeight, actualLines2, "Stage 2: loading, no data")

	// Stage 3: After stats load (still loading=true, no data)
	model.stats = standardStats()

	view3 := model.View().Content
	actualLines3 := countViewLines(view3)
	t.Logf("Stage 3 (stats loaded, loading=true): lines=%d", actualLines3)

	assert.Equal(terminalHeight, actualLines3, "Stage 3: stats loaded")

	// Stage 4: After data loads (loading=false, rows populated)
	model.loading = false
	model.rows = []query.AggregateRow{
		{Key: "alice@example.com", Count: 100, TotalSize: 500000},
		{Key: "bob@example.com", Count: 50, TotalSize: 250000},
	}

	view4 := model.View().Content
	lines4 := strings.Split(view4, "\n")
	actualLines4 := countViewLines(view4)
	t.Logf("Stage 4 (data loaded): lines=%d", actualLines4)
	t.Logf("  First line: %q", truncateTestString(lines4[0]))

	assert.Equal(terminalHeight, actualLines4, "Stage 4: data loaded")

	// Ensure first line is always title bar at stages 2-4
	for i, lines := range [][]string{lines2, strings.Split(view3, "\n"), lines4} {
		assert.Contains(lines[0], "msgvault", "Stage %d", i+2)
	}
}

// truncateTestString truncates a string to 60 characters for test output display.
func truncateTestString(s string) string {
	const maxLen = 60
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}

// TestViewFitsTerminalHeightWithBadData verifies View() handles data with
// embedded newlines or other problematic characters without adding extra lines.
func TestViewFitsTerminalHeightWithBadData(t *testing.T) {
	// Data with embedded newlines and other special characters
	rows := []query.AggregateRow{
		{Key: "alice@example.com", Count: 100, TotalSize: 500000},
		{Key: "bob\n@example.com", Count: 50, TotalSize: 250000},       // Embedded newline!
		{Key: "charlie\r\n@example.com", Count: 25, TotalSize: 100000}, // CRLF
		{Key: "david\t@example.com", Count: 10, TotalSize: 50000},      // Tab
	}

	model := NewBuilder().
		WithRows(rows...).
		WithViewType(query.ViewSenders).
		WithStats(standardStats()).
		Build()

	terminalHeight := 40
	model = resizeModel(t, model, 100, terminalHeight)

	view := model.View().Content
	lines := strings.Split(view, "\n")
	actualLines := countViewLines(view)

	t.Logf("Terminal height: %d, View lines: %d (with bad data)", terminalHeight, actualLines)

	if !assert.LessOrEqual(t, actualLines, terminalHeight, "bad data caused extra lines!") {
		// Log the problematic lines for debugging
		for i, line := range lines {
			if i >= terminalHeight {
				t.Logf("  Extra line %d: %q", i, truncateTestString(line))
			}
		}
	}
}

func TestListIDRenderingSanitizesTerminalControls(t *testing.T) {
	assert := assert.New(t)
	rawListID := "<a\x1b[2J@b.test>\nX\u009b"
	wantListID := "<a@b.test> X"

	model := NewBuilder().
		WithRows(query.AggregateRow{Key: rawListID, Count: 1}).
		WithViewType(query.ViewLists).
		Build()

	table := model.aggregateTableView()
	assert.NotContains(table, "\x1b[2J")
	assert.NotContains(table, "\u009b")
	assert.Contains(tuitest.StripANSI(table), wantListID)
	assert.Equal(rawListID, model.rows[0].Key, "rendering must preserve the raw drill key")

	model.level = levelDrillDown
	model.drillViewType = query.ViewLists
	model.drillFilter = query.MessageFilter{ListID: rawListID}
	breadcrumb := model.buildBreadcrumb()
	assert.Equal("LI: "+wantListID+" (by List ID)", breadcrumb)
	assert.Equal(rawListID, model.drillFilter.ListID, "breadcrumb rendering must preserve the raw filter")
}

// TestViewFitsVariousTerminalSizes tests that View fits for common terminal sizes.
func TestViewFitsVariousTerminalSizes(t *testing.T) {
	sizes := []struct {
		width, height int
	}{
		{80, 24},  // Standard
		{100, 27}, // User's actual terminal
		{100, 30}, // Larger
		{100, 55}, // User's other terminal
		{120, 40}, // Wide
		{80, 10},  // Very short
		{200, 50}, // Very wide and tall
	}

	for _, size := range sizes {
		t.Run(fmt.Sprintf("%dx%d", size.width, size.height), func(t *testing.T) {
			model := NewBuilder().
				WithRows(standardRows...).
				WithViewType(query.ViewSenders).
				WithStats(standardStats()).
				Build()

			model = resizeModel(t, model, size.width, size.height)

			view := model.View().Content
			lines := strings.Split(view, "\n")
			actualLines := countViewLines(view)

			assert.Equal(t, size.height, actualLines, "pageSize=%d", model.pageSize)

			// Check no line exceeds width
			for i, line := range lines {
				assert.LessOrEqual(t, lipgloss.Width(line), size.width, "Line %d exceeds width", i)
			}
		})
	}
}

// TestViewDuringSpinnerAnimation verifies line count during spinner animation.
func TestViewDuringSpinnerAnimation(t *testing.T) {
	rows := []query.AggregateRow{
		{Key: "alice@example.com", Count: 100, TotalSize: 500000},
	}

	model := NewBuilder().
		WithRows(rows...).
		WithViewType(query.ViewSenders).
		WithStats(standardStats()).
		WithLoading(true).
		Build()

	terminalWidth := 100
	terminalHeight := 24
	model = resizeModel(t, model, terminalWidth, terminalHeight)

	// Simulate multiple spinner frames
	for frame := range 10 {
		model.spinnerFrame = frame

		view := model.View().Content
		lines := strings.Split(view, "\n")
		actualLines := countViewLines(view)

		assert.Equal(t, terminalHeight, actualLines, "Frame %d", frame)

		// Check line widths
		for i, line := range lines {
			assert.LessOrEqual(t, lipgloss.Width(line), terminalWidth, "Frame %d, Line %d exceeds width", frame, i)
		}
	}
}

// TestHeaderLineFitsWidth verifies the header line2 doesn't exceed terminal width
// even when breadcrumb + stats are very long.
func TestHeaderLineFitsWidth(t *testing.T) {
	rows := []query.AggregateRow{
		{Key: "alice@example.com", Count: 100, TotalSize: 500000},
	}

	model := NewBuilder().
		WithRows(rows...).
		WithViewType(query.ViewSenders).
		// Very long stats string
		WithStats(&query.TotalStats{MessageCount: 999999999, TotalSize: 999999999999, AttachmentCount: 999999}).
		Build()

	terminalWidth := 80 // Narrower terminal
	terminalHeight := 40
	model = resizeModel(t, model, terminalWidth, terminalHeight)

	view := model.View().Content
	lines := strings.Split(view, "\n")
	actualLines := countViewLines(view)

	t.Logf("Terminal: %dx%d, View lines: %d", terminalWidth, terminalHeight, actualLines)

	assertViewFitsHeight(t, view, terminalHeight)

	// Check that no line exceeds terminal width
	for i, line := range lines[:min(5, len(lines))] {
		lineWidth := lipgloss.Width(line)
		assert.LessOrEqual(t, lineWidth, terminalWidth, "Line %d: %q", i, truncateTestString(line))
	}
}

// TestFooterShowsTotalUniqueWhenAvailable verifies that the footer shows
// "N of M" format when TotalUnique is set and greater than loaded rows.
func TestFooterShowsTotalUniqueWhenAvailable(t *testing.T) {
	// Set up rows with TotalUnique set (simulating a query that returns more rows than loaded)
	rows := []query.AggregateRow{
		{Key: "alice@example.com", Count: 100, TotalSize: 500000, TotalUnique: 1000},
		{Key: "bob@example.com", Count: 50, TotalSize: 250000, TotalUnique: 1000},
	}

	model := NewBuilder().
		WithRows(rows...).
		WithViewType(query.ViewSenders).
		WithSize(100, 30).
		WithPageSize(20).
		Build()

	footer := model.footerView()

	// When TotalUnique is set and greater than loaded rows, should show "N of M"
	assert.Contains(t, footer, "1 of 1000", "Footer when TotalUnique > loaded rows")
}

// TestFooterShowsLoadedCountWhenNoTotalUnique verifies that the footer falls back
// to showing loaded count when TotalUnique is not set (zero value).
func TestFooterShowsLoadedCountWhenNoTotalUnique(t *testing.T) {
	// Set up rows without TotalUnique (zero value)
	model := NewBuilder().
		WithRows(standardRows...).
		WithViewType(query.ViewSenders).
		WithSize(100, 30).
		WithPageSize(20).
		Build()

	footer := model.footerView()

	// When TotalUnique is not set, should show loaded count format
	assert.Contains(t, footer, "1/2", "Footer when TotalUnique is not set")
}

// TestListsViewRendersDistinctHeaderAndBreadcrumb verifies that mailing-list
// aggregation cannot be confused with Gmail Labels in the visible UI.
func TestListsViewRendersDistinctHeaderAndBreadcrumb(t *testing.T) {
	model := NewBuilder().
		WithRows(query.AggregateRow{Key: "<announce.example.test>", Count: 1}).
		WithSize(100, 20).
		WithViewType(query.ViewLists).
		Build()

	view := tuitest.StripANSI(model.renderView())

	assert.Contains(t, view, "List ID")
	assert.Equal(t, "LI", viewTypePrefix(query.ViewLists))
}

// TestDetailNavigationPrevNext verifies left/right arrow navigation in message detail view.
// Left = previous in list (lower index), Right = next in list (higher index).

// TestLayoutFitsTerminalHeight verifies views render correctly without blank lines
// or truncated footers at various terminal heights.
func TestLayoutFitsTerminalHeight(t *testing.T) {
	rows := []query.AggregateRow{
		{Key: "alice@example.com", Count: 5},
		{Key: "bob@example.com", Count: 3},
	}

	tests := []struct {
		name   string
		height int
		level  viewLevel
	}{
		{"aggregate_small", 10, levelAggregates},
		{"aggregate_normal", 24, levelAggregates},
		{"messagelist_small", 10, levelMessageList},
		{"messagelist_normal", 24, levelMessageList},
		{"detail_small", 10, levelMessageDetail},
		{"detail_normal", 24, levelMessageDetail},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			model := NewBuilder().WithRows(rows...).
				WithSize(100, tc.height).WithPageSize(tc.height - 5).
				WithLevel(tc.level).Build()

			// Set up messages for message list/detail views
			if tc.level == levelMessageList || tc.level == levelMessageDetail {
				model.messages = []query.MessageSummary{
					{ID: 1, Subject: "Test message"},
				}
			}
			if tc.level == levelMessageDetail {
				model.messageDetail = &query.MessageDetail{
					ID:       1,
					Subject:  "Test message",
					BodyText: "Test body content",
				}
				model.detailLineCount = 10
			}

			view := model.View().Content
			lines := strings.Split(view, "\n")

			// View should have exactly height lines (or height-1 if last line has no newline)
			assert.GreaterOrEqual(len(lines), tc.height-1, "expected ~%d lines", tc.height)
			assert.LessOrEqual(len(lines), tc.height+1, "expected ~%d lines", tc.height)

			// Footer should be present (contains navigation hints)
			// All views have navigation hints separated by │
			assert.Contains(view, "│", "footer with navigation hints not found in view")

			// No excessive blank lines at the end
			blankCount := 0
			for i := len(lines) - 1; i >= 0 && strings.TrimSpace(lines[i]) == ""; i-- {
				blankCount++
			}
			assert.LessOrEqual(blankCount, 1, "found trailing blank lines")
		})
	}
}

func TestBuildDetailLinesBodyAlternatives(t *testing.T) {
	tests := []struct {
		name string
		text string
		html string
		want string
	}{
		{"HTML without stored plain text", "", "<p>Delivery &amp; pickup</p>", "Delivery & pickup"},
		{"empty", "", "", "(No text content)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			model := NewBuilder().WithSize(80, 24).Build()
			model.messageDetail = &query.MessageDetail{BodyText: tt.text, BodyHTML: tt.html}

			lines := model.buildDetailLines()
			require.NotEmpty(lines)
			assert.Equal(tt.want, lines[len(lines)-1])
		})
	}
}

func TestMissingMessageDate(t *testing.T) {
	model := NewBuilder().WithSize(100, 24).WithMessages(query.MessageSummary{ID: 42, Subject: "Plans"}).Build()
	assert.Contains(t, model.messageListView(), "unknown")
	model.messageDetail = &query.MessageDetail{ID: 42}
	assert.Contains(t, model.buildDetailLines(), "Date: unknown")

	model.threadMessages = model.messages
	assert.Contains(t, model.threadView(), "unknown")

	model.textState.conversations = []query.ConversationRow{{ConversationID: 1, Title: "Plans"}}
	assert.Contains(t, model.textConversationsView(), "unknown")
	model.textState.messages = model.messages
	assert.Contains(t, model.textTimelineView(), "unknown")

	model.meetingState.messages = model.messages
	assert.Contains(t, model.meetingListView(), "unknown")
	model.meetingState.detail = model.messageDetail
	assert.Contains(t, model.meetingDetailLines(), "When: unknown")
}

func TestBuildDetailLinesSanitizesMultilineBody(t *testing.T) {
	assert := assert.New(t)
	model := NewBuilder().WithSize(80, 24).Build()
	model.messageDetail = &query.MessageDetail{
		Subject:  "re\u202eport",
		From:     []query.Address{{Name: "A\u202ena", Email: "ana@example.org"}},
		BodyText: "first line\n\x1b]52;c;evil\x07second line\u009b",
	}

	output := strings.Join(model.buildDetailLines(), "\n")
	assert.NotContains(output, "\u202e")
	assert.Contains(output, "report")
	assert.Contains(output, "Ana")
	assert.Contains(output, "first line\nsecond line")
	assert.NotContains(output, "\x1b")
	assert.NotContains(output, "\x07")
	assert.NotContains(output, "\u009b")
}

// TestScrollClampingAfterResize verifies detailScroll is clamped when max changes.

// TestModalCompositingPreservesANSI verifies that modal overlay doesn't corrupt ANSI sequences.
// Note: This test mutates the global lipgloss color profile. Do not add t.Parallel().
func TestModalCompositingPreservesANSI(t *testing.T) {
	assert := assert.New(t)
	tuitest.ForceColorProfile(t)

	model := NewBuilder().
		WithRows(
			query.AggregateRow{Key: "alice@example.com", Count: 100, TotalSize: 1000000},
			query.AggregateRow{Key: "bob@example.com", Count: 50, TotalSize: 500000},
			query.AggregateRow{Key: "charlie@example.com", Count: 25, TotalSize: 250000},
		).
		WithSize(80, 24).WithPageSize(19).
		WithModal(modalQuitConfirm).Build()

	// Render the view with quit modal - this uses overlayModal
	view := model.View().Content

	// Basic sanity checks
	require.NotEmpty(t, view, "View rendered empty output")

	// The view should contain modal content
	assert.True(strings.Contains(view, "Quit") || strings.Contains(view, "quit"),
		"Modal content not found in view, view length: %d", len(view))

	// Validate ANSI sequences using regex
	// Valid SGR sequences: ESC [ (optional params: digits and semicolons) m
	// Valid cursor sequences: ESC [ (params) H/J/K/A/B/C/D/f/s/u
	ansiRegex := regexp.MustCompile(`\x1b\[[0-9;]*[mHJKABCDfsu]`)

	// Remove all valid sequences
	stripped := ansiRegex.ReplaceAllString(view, "")

	// If any raw ESC remains, a sequence was corrupted/truncated
	if strings.Contains(stripped, "\x1b") {
		// Find the corrupted sequence for debugging
		escIdx := strings.Index(stripped, "\x1b")
		context := stripped[escIdx:min(escIdx+20, len(stripped))]
		assert.Fail("Found corrupted or incomplete ANSI sequence", "%q", context)
	}

	// Ensure we actually had sequences (styled content expected)
	assert.True(ansiRegex.MatchString(view), "Expected ANSI sequences in output with ANSI profile enabled, found none")
}

// TestSubAggregateAKeyJumpsToMessages verifies 'a' key in sub-aggregate view
// jumps to message list with the drill filter applied.

func TestExportAttachmentsModal(t *testing.T) {
	assert := assert.New(t)
	model := NewBuilder().
		WithDetail(&query.MessageDetail{
			ID:      1,
			Subject: "Test Email",
			Attachments: []query.AttachmentInfo{
				{ID: 1, Filename: "file1.pdf", Size: 1024, ContentHash: "abc123"},
				{ID: 2, Filename: "file2.txt", Size: 512, ContentHash: "def456"},
			},
		}).
		WithLevel(levelMessageDetail).
		WithPageSize(10).WithSize(100, 20).Build()

	// Press 'e' to open export modal
	m := applyDetailKey(t, model, key('e'))

	assert.Equal(modalExportAttachments, m.modal)

	// Should have all attachments selected by default
	assert.Len(m.exportSelection, 2)
	assert.True(m.exportSelection[0] && m.exportSelection[1], "expected all attachments to be selected by default")
	modal := tuitest.StripANSI(m.renderExportAttachmentsModal())
	assert.Contains(modal, "[d] Download")
	assert.Contains(modal, "[o] Open")
	assert.Contains(modal, "[Enter] Export zip")

	// Test navigation - move cursor down
	m, _ = applyModalKey(t, m, key('j'))
	assert.Equal(1, m.exportCursor)

	// Test toggle selection with space
	m, _ = applyModalKey(t, m, key(' '))
	assert.False(m.exportSelection[1], "expected attachment 1 to be deselected after space")

	// Test select none
	m, _ = applyModalKey(t, m, key('n'))
	assert.False(m.exportSelection[0] || m.exportSelection[1], "expected all attachments to be deselected after 'n'")

	// Test select all
	m, _ = applyModalKey(t, m, key('a'))
	assert.True(m.exportSelection[0] && m.exportSelection[1], "expected all attachments to be selected after 'a'")

	// Test cancel with Esc
	m, _ = applyModalKey(t, m, keyEsc())
	assert.Equal(modalNone, m.modal, "after Esc")
	assert.Nil(m.exportSelection, "expected exportSelection to be cleared after Esc")
}

func TestExportAttachmentsNoAttachments(t *testing.T) {
	model := NewBuilder().
		WithDetail(&query.MessageDetail{
			ID:          1,
			Subject:     "Test Email",
			Attachments: []query.AttachmentInfo{}, // No attachments
		}).
		WithLevel(levelMessageDetail).
		WithPageSize(10).WithSize(100, 20).Build()

	// Press 'e' should show flash message, not modal
	m := applyDetailKey(t, model, key('e'))

	assert.NotEqual(t, modalExportAttachments, m.modal, "expected modal NOT to open when no attachments")
	assert.Equal(t, "No attachments to export", m.flashMessage)
}

func TestAttachmentActionResultOpensResultModal(t *testing.T) {
	assert := assert.New(t)
	model := NewBuilder().WithLevel(levelMessageDetail).Build()
	model.loading = true

	m := sendMsg(t, model, actions.ExportResultMsg{
		Title:  "Download Complete",
		Result: "Saved to /tmp/invoice.pdf",
	})

	assert.Equal(modalExportResult, m.modal)
	assert.Equal("Download Complete", m.modalResultTitle)
	assert.Equal("Saved to /tmp/invoice.pdf", m.modalResult)
	assert.False(m.loading)
	view := tuitest.StripANSI(m.renderExportResultModal())
	assert.Contains(view, "Download Complete")
	assert.Contains(view, "/tmp/invoice.pdf")
}

// TestRenderExportAttachmentsModalEdgeCases tests the export modal renderer
// handles edge cases gracefully (nil detail, empty attachments).
func TestRenderExportAttachmentsModalEdgeCases(t *testing.T) {
	t.Run("nil messageDetail shows no-attachments message", func(t *testing.T) {
		model := NewBuilder().
			WithLevel(levelMessageDetail).
			WithPageSize(10).WithSize(100, 20).Build()
		model.modal = modalExportAttachments
		model.messageDetail = nil

		content := model.renderExportAttachmentsModal()

		assert.NotEmpty(t, content, "expected non-empty modal content when messageDetail is nil")
		assert.Contains(t, content, "Attachments", "expected modal title in content")
		assert.Contains(t, content, "No attachments")
	})

	t.Run("empty attachments shows no-attachments message", func(t *testing.T) {
		model := NewBuilder().
			WithDetail(&query.MessageDetail{
				ID:          1,
				Subject:     "Test Email",
				Attachments: []query.AttachmentInfo{},
			}).
			WithLevel(levelMessageDetail).
			WithPageSize(10).WithSize(100, 20).Build()
		model.modal = modalExportAttachments

		content := model.renderExportAttachmentsModal()

		assert.NotEmpty(t, content, "expected non-empty modal content when attachments is empty")
		assert.Contains(t, content, "Attachments", "expected modal title in content")
		assert.Contains(t, content, "No attachments")
	})

	t.Run("with attachments shows normal list", func(t *testing.T) {
		model := NewBuilder().
			WithDetail(&query.MessageDetail{
				ID:      1,
				Subject: "Test Email",
				Attachments: []query.AttachmentInfo{
					{ID: 1, Filename: "doc.pdf", Size: 1024},
					{ID: 2, Filename: "image.png", Size: 2048},
				},
			}).
			WithLevel(levelMessageDetail).
			WithPageSize(10).WithSize(100, 20).Build()
		model.modal = modalExportAttachments
		model.exportSelection = map[int]bool{0: true, 1: true}

		content := model.renderExportAttachmentsModal()

		assert.Contains(t, content, "doc.pdf")
		assert.Contains(t, content, "image.png")
		assert.NotContains(t, content, "No attachments", "should not show 'No attachments' message when attachments exist")
	})
}

// --- Helper method unit tests ---

// TestHeaderUpdateNoticeUnicode verifies update notice alignment with Unicode account names.
func TestHeaderUpdateNoticeUnicode(t *testing.T) {
	accountID := int64(1)
	model := NewBuilder().WithSize(100, 20).
		WithAccounts(query.AccountInfo{ID: 1, Identifier: "日本語ユーザー@example.com"}).
		WithAccountFilter(&accountID).Build()
	model.version = "abc1234"
	model.updateAvailable = "v1.2.3"

	header := model.headerView()
	lines := strings.Split(header, "\n")

	assert.Contains(t, lines[0], "v1.2.3", "expected update notice in header")
	// Verify the line doesn't exceed terminal width (lipgloss.Width accounts for wide chars)
	lineWidth := lipgloss.Width(lines[0])
	assert.LessOrEqual(t, lineWidth, 100, "header line 1 width exceeds terminal width")
}

// TestHeaderUpdateNoticeNarrowTerminal verifies update notice is omitted when terminal is too narrow.
func TestHeaderUpdateNoticeNarrowTerminal(t *testing.T) {
	model := NewBuilder().WithSize(40, 20).Build()
	model.version = "abc1234"
	model.updateAvailable = "v1.2.3"

	header := model.headerView()
	lines := strings.Split(header, "\n")

	// At 40 chars wide, the update notice shouldn't fit and should be omitted
	// (title + account already uses ~30 chars, notice needs ~25 more)
	lineWidth := lipgloss.Width(lines[0])
	assert.LessOrEqual(t, lineWidth, 40, "header line 1 width exceeds narrow terminal width")
}

// TestHeaderUpdateNoticeNamesUpgradeCommand verifies the notice names the
// command that upgrades this build: brew for Homebrew, msgvault otherwise.
func TestHeaderUpdateNoticeNamesUpgradeCommand(t *testing.T) {
	for _, tc := range []struct {
		name         string
		distribution string
		want         string
		notWant      string
	}{
		{name: "self-updating build", want: "update: v2.0.0 — msgvault update", notWant: "brew"},
		{name: "official download", distribution: "kenn", want: "update: v2.0.0 — msgvault update", notWant: "brew"},
		{name: "homebrew build", distribution: "homebrew", want: "update: v2.0.0 — brew upgrade msgvault", notWant: "msgvault update"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := NewBuilder().WithSize(140, 24).WithDistribution(tc.distribution).Build()
			updated, _ := model.Update(updateCheckMsg{version: "v2.0.0"})

			title := tuitest.StripANSI(asModel(t, updated).buildTitleBar())

			assert.Contains(t, title, tc.want)
			assert.NotContains(t, title, tc.notWant)
		})
	}
}

// TestAnalyticsNoticeShownWhileLoading verifies the info line explains slow
// first loads when the daemon reported no analytics cache, and disappears
// once data arrives.
func TestAnalyticsNoticeShownWhileLoading(t *testing.T) {
	model := NewBuilder().WithLoading(true).Build()
	model.analyticsNotice = "Analytics cache not built: views run live SQL queries and may load slowly."
	model = resizeModel(t, model, 140, 40)

	assert.Contains(t, model.View().Content, "Analytics cache not built",
		"loading view should surface the analytics notice")

	model.loading = false
	assert.NotContains(t, model.View().Content, "Analytics cache not built",
		"notice should disappear once loading completes")
}

func TestEmptyArchiveSourceSetup(t *testing.T) {
	tests := []struct {
		name    string
		message accountsLoadedMsg
		want    []string
	}{
		{name: "no sources", want: []string{"Gmail:", "msgvault add-account", "<email>", "web UI"}},
		{name: "existing source", message: accountsLoadedMsg{accounts: []query.AccountInfo{{ID: 1, SourceType: "gmail", Identifier: "archive@example.com"}}}, want: []string{"No data"}},
		{name: "failed source read", message: accountsLoadedMsg{err: errors.New("source read failed")}, want: []string{"No data"}},
	}
	for _, tt := range tests {
		for _, size := range []struct{ width, height int }{{40, 30}} {
			t.Run(fmt.Sprintf("%s/%dx%d", tt.name, size.width, size.height), func(t *testing.T) {
				model := NewBuilder().WithSize(size.width, size.height).Build()
				model.loading = false
				noData := tuitest.StripANSI(model.aggregateTableView())
				assert.Contains(t, noData, "No data")
				updated, _ := model.Update(tt.message)
				model = asModel(t, updated)
				view := tuitest.StripANSI(model.aggregateTableView())
				for _, want := range tt.want {
					assert.Contains(t, view, want)
				}
				assert.Equal(t, strings.Count(noData, "\n"), strings.Count(view, "\n"))
			})
		}
	}

	for _, size := range []struct{ width, height int }{{30, 7}} {
		t.Run(fmt.Sprintf("short terminal keeps the command and height/%dx%d", size.width, size.height), func(t *testing.T) {
			model := NewBuilder().WithSize(size.width, size.height).Build()
			model.loading = false
			noData := tuitest.StripANSI(model.aggregateTableView())
			updated, _ := model.Update(accountsLoadedMsg{})
			model = asModel(t, updated)
			view := tuitest.StripANSI(model.aggregateTableView())
			assert.Contains(t, strings.Join(strings.Fields(view), " "), "msgvault add-account <email>")
			assert.Contains(t, view, "web UI")
			assert.Equal(t, strings.Count(noData, "\n"), strings.Count(view, "\n"))
		})
	}
}

func TestDetailViewsShowLinkedMessages(t *testing.T) {
	model := NewBuilder().WithSize(80, 24).Build()
	detail := &query.MessageDetail{LinkedMessageIDs: []int64{7, 9}}
	model.messageDetail = detail
	model.meetingState.detail = detail
	for _, lines := range [][]string{model.buildDetailLines(), model.meetingDetailLines()} {
		assert.Contains(t, lines, "Linked message: 7")
		assert.Contains(t, lines, "Linked message: 9")
	}
}

func TestSearchFooterPosition(t *testing.T) {
	for _, tc := range []struct {
		name        string
		level       viewLevel
		query       string
		total       int64
		allMessages bool
		fromThread  bool
		want        string
	}{
		{name: "list", level: levelMessageList, query: "garden", total: 4, want: "1/4 "},
		{name: "list from All Messages", level: levelMessageList, query: "garden", total: 4, allMessages: true, want: "1/4 "},
		{name: "list with unknown total", level: levelMessageList, query: "garden", total: -1, want: "1/4+"},
		{name: "All Messages without a search", level: levelMessageList, allMessages: true, want: "1 of 12 "},
		{name: "message", level: levelMessageDetail, query: "garden", total: 4, allMessages: true, want: "msg 1/4 "},
		{name: "message with unknown total", level: levelMessageDetail, query: "garden", total: -1, want: "msg 1/4+"},
		{name: "message from a thread", level: levelMessageDetail, query: "garden", total: -1, fromThread: true, want: "msg 1/6 "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := NewBuilder().WithMessages(makeMessages(4)...).
				WithSize(100, 30).WithLevel(tc.level).
				WithStats(&query.TotalStats{MessageCount: 12}).Build()
			model.searchQuery, model.searchTotalCount = tc.query, tc.total
			model.allMessages = tc.allMessages
			model.threadMessages, model.detailFromThread = makeMessages(6), tc.fromThread

			assert.Contains(t, model.footerView(), tc.want)
		})
	}
}

// TestBreadcrumbNamesEveryFilter verifies the title names each filter that is
// on, and marks the ones it leaves out on a narrow screen (#3833).
func TestBreadcrumbNamesEveryFilter(t *testing.T) {
	sender := query.MessageFilter{Sender: "bob@b.example"}
	sender.TimeRange.Period = "2024-06"
	threeDeep := sender
	threeDeep.ListID = "<l3.x>"
	long := query.MessageFilter{Sender: "a-very-long-address@subdomain.example.com"}
	long.TimeRange.Period = "2024-06"

	for _, tc := range []struct {
		name     string
		level    viewLevel
		filter   query.MessageFilter
		viewType query.ViewType
		search   string
		width    int
		want     string
	}{
		{"list", levelMessageList, threeDeep, query.ViewTime, "", 100, "S: bob@b.example > LI: <l3.x> > T: 2024-06"},
		{"narrow list", levelMessageList, threeDeep, query.ViewTime, "", 65, "S: bob@b.example > … > T: 2024-06"},
		{"narrow sub-group", levelDrillDown, threeDeep, query.ViewDomains, "", 80, "S: bob@b.example > … > T: 2024-06 (by Domain)"},
		{"first filter only", levelMessageList, threeDeep, query.ViewTime, "", 50, "S: bob@b.example > …"},
		{"two long values", levelMessageList, long, query.ViewTime, "", 50, "S: a-very-long-... > …"},
		{"one long value", levelMessageList, query.MessageFilter{Sender: long.Sender}, query.ViewTime, "", 50, "S: a-very-long-addr..."},
		{"wide", levelMessageList, query.MessageFilter{Sender: strings.Repeat("長い名前", 12)}, query.ViewSenders, "", 80, "S: 長い名前長い名前長い名前長い名前長い..."},
		{"search", levelMessageList, query.MessageFilter{}, query.ViewSenders, "invoice", 80, "Search Results"},
		{"search inside group", levelMessageList, query.MessageFilter{Sender: sender.Sender}, query.ViewSenders, "invoice", 80, "S: bob@b.example > Search Results"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := NewBuilder().
				WithSize(tc.width, 24).WithLevel(tc.level).WithViewType(tc.viewType).
				WithContextStats(&query.TotalStats{MessageCount: 1}).Build()
			model.drillViewType = query.ViewSenders
			model.drillFilter = tc.filter
			model.searchQuery = tc.search

			assert.Equal(t, tc.want, model.buildBreadcrumb())
			assert.LessOrEqual(t, lipgloss.Width(model.headerView()), tc.width)
		})
	}
}

func TestThreadViewMarksDrafts(t *testing.T) {
	model := NewBuilder().WithLevel(levelThreadView).Build()
	model.threadMessages = []query.MessageSummary{
		{ID: 1, FromEmail: "alice@example.com", Subject: "Plan"},
		{ID: 2, FromEmail: "me@example.com", Subject: "Re: Plan", IsDraft: true},
	}
	model = resizeModel(t, model, 100, 20)

	view := tuitest.StripANSI(model.View().Content)
	assert.Contains(t, view, "[DRAFT] me@example.com: Re: Plan")
	assert.NotContains(t, view, "[DRAFT] alice@example.com")
}

func TestMessageListMarksDrafts(t *testing.T) {
	model := NewBuilder().WithLevel(levelMessageList).WithMessages(
		query.MessageSummary{ID: 1, FromEmail: "alice@example.com", Subject: "Plan"},
		query.MessageSummary{ID: 2, FromEmail: "me@example.com", Subject: "Re: Plan", IsDraft: true},
	).Build()
	model = resizeModel(t, model, 100, 20)

	view := tuitest.StripANSI(model.View().Content)
	assert.Contains(t, view, "[DRAFT] Re: Plan")
	assert.NotContains(t, view, "[DRAFT] Plan")
}

func TestTextTimelineMarksDrafts(t *testing.T) {
	model := NewBuilder().WithSize(100, 24).Build()
	model.textState.messages = []query.MessageSummary{
		{ID: 1, FromName: "Ann", Snippet: "Friday?"},
		{ID: 2, FromName: "Me", Snippet: "Yes", IsDraft: true},
	}

	view := tuitest.StripANSI(model.textTimelineView())
	assert.Contains(t, view, "[DRAFT] Me")
	assert.NotContains(t, view, "[DRAFT] Ann")
}

func TestTextTimelineShowsRepliesAndReactions(t *testing.T) {
	dinner, gone := int64(1), int64(99)
	model := NewBuilder().WithSize(100, 24).Build()
	model.textState.messages = []query.MessageSummary{
		{ID: 1, FromName: "Ann", Snippet: "Dinner on Friday?"},
		{ID: 2, FromName: "Ann", Snippet: "Cancel Saturday?", Reactions: []store.MessageReaction{
			{Type: "emoji", Value: "👎"}, {Type: "emoji", Value: "👍"}, {Type: "emoji", Value: "👍"},
		}},
		{ID: 3, FromName: "Bo", Snippet: "yes", ReplyToMessageID: &dinner},
		{ID: 4, FromName: "Bo", Snippet: "sure", ReplyToMessageID: &gone},
	}

	view := tuitest.StripANSI(model.textTimelineView())
	assert.Contains(t, view, "↳ replying to Ann: Dinner on Friday?")
	assert.Contains(t, view, "Reactions: 👎 👍 ×2")
	assert.Contains(t, view, "↳ replying to an earlier message")
}

// Slack stores a thread's first message as the parent, not the one answered.
func TestTextTimelineLabelsSlackThreadParent(t *testing.T) {
	first, gone := int64(1), int64(99)
	model := NewBuilder().WithSize(100, 24).Build()
	model.textState.messages = []query.MessageSummary{
		{ID: 1, FromName: "Ann", MessageType: "slack", Snippet: "Dinner on Friday?"},
		{ID: 2, FromName: "Bo", MessageType: "slack", Snippet: "yes", ReplyToMessageID: &first},
		{ID: 3, FromName: "Bo", MessageType: "slack", Snippet: "sure", ReplyToMessageID: &gone},
	}

	view := tuitest.StripANSI(model.textTimelineView())
	assert.Contains(t, view, "↳ in thread Ann: Dinner on Friday?")
	assert.NotContains(t, view, "replying to")
}

// Teams stores a channel thread's first post as the parent, not the one answered.
// A chat quote does name the message answered.
func TestTextTimelineLabelsTeamsChannelThreadParent(t *testing.T) {
	require := require.New(t)
	const at = `"createdDateTime":"2025-02-01T00:00:00Z","lastModifiedDateTime":"2025-02-01T00:00:00Z"`
	post := func(id, parent, text string) string {
		return fmt.Sprintf(`{"id":%q,"replyToId":%q,%s,"body":{"contentType":"text","content":%q}}`, id, parent, at, text)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, teams.SelfChatID) {
			http.NotFound(w, r)
			return
		}
		var body string
		switch {
		case r.URL.Path == "/me":
			body = `{"id":"user-0"}`
		case r.URL.Path == "/me/chats":
			body = `{"value":[{"id":"chat1","chatType":"oneOnOne","topic":"DM"}]}`
		case r.URL.Path == "/me/joinedTeams":
			body = `{"value":[{"id":"team1","displayName":"Acme"}]}`
		case strings.HasSuffix(r.URL.Path, "/channels"):
			body = `{"value":[{"id":"chanA","displayName":"General","membershipType":"standard"}]}`
		case strings.HasSuffix(r.URL.Path, "/members"):
			body = `{"value":[]}`
		case strings.HasSuffix(r.URL.Path, "/replies"):
			body = `{"value":[` + post("c2", "c1", "second question") + `]}`
		case strings.Contains(r.URL.Path, "/chats/"):
			body = `{"value":[` + post("m1", "", "lunch?") + `,` + post("m2", "m1", "yes") + `]}`
		case strings.HasSuffix(r.URL.Path, "/messages/delta"), strings.HasSuffix(r.URL.Path, "/messages"):
			body = `{"value":[` + post("c1", "", "first question") + `]}`
		default:
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	st := testutil.NewTestStore(t)
	client := teams.NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, math.MaxFloat64)
	_, err := teams.NewImporter(st, client).Import(t.Context(), teams.ImportOptions{Email: "me@example.com", IncludeChannels: true})
	require.NoError(err)

	engine := query.NewSQLiteEngine(st.DB())
	conversations, err := engine.ListConversations(t.Context(), query.TextFilter{})
	require.NoError(err)
	require.Len(conversations, 2)
	var views []string
	for _, conversation := range conversations {
		model := NewBuilder().WithSize(100, 24).Build()
		model.textState.messages, err = engine.ListConversationMessages(t.Context(), conversation.ConversationID, query.TextFilter{})
		require.NoError(err)
		ids := make([]int64, len(model.textState.messages))
		for i, message := range model.textState.messages {
			ids[i] = message.ID
		}
		marks, err := st.LoadMessageMarks(t.Context(), ids)
		require.NoError(err)
		for i, message := range model.textState.messages {
			model.textState.messages[i].ReplyToMessageID = marks[message.ID].ReplyToMessageID
		}
		views = append(views, tuitest.StripANSI(model.textTimelineView()))
	}
	both := strings.Join(views, "\n")
	assert.Regexp(t, "↳ in thread [^\n]*first question", both)
	assert.Regexp(t, "↳ replying to [^\n]*lunch\\?", both)
}

// The Messenger importer already writes the reactions into the message text,
// but a long message's preview cuts them off.
func TestTextTimelineShowsImportedReactionsWhenPreviewCutsThem(t *testing.T) {
	require := require.New(t)
	root := t.TempDir()
	thread := filepath.Join(root, "your_activity_across_facebook", "messages", "inbox", "ann_1")
	require.NoError(os.MkdirAll(thread, 0o700))
	content := strings.Repeat("a", 185)
	require.NoError(os.WriteFile(filepath.Join(thread, "message_1.json"), []byte(`{
		"participants": [{"name": "Test User"}, {"name": "Ann Lee"}],
		"messages": [{"sender_name": "Test User", "timestamp_ms": 1600000000000,
			"content": "`+content+`", "type": "Generic",
			"reactions": [{"reaction": "no", "actor": "Ann Lee"}]}],
		"title": "Ann Lee", "thread_type": "Regular", "thread_path": "inbox/ann_1"}`), 0o600))
	st := testutil.NewTestStore(t)
	_, err := fbmessenger.ImportDYI(t.Context(), st, fbmessenger.ImportOptions{
		Me: "test.user@facebook.messenger", RootDir: root,
	})
	require.NoError(err)

	engine := query.NewSQLiteEngine(st.DB())
	conversations, err := engine.ListConversations(t.Context(), query.TextFilter{})
	require.NoError(err)
	require.Len(conversations, 1)
	messages, err := engine.ListConversationMessages(t.Context(), conversations[0].ConversationID, query.TextFilter{})
	require.NoError(err)
	require.Len(messages, 1)
	marks, err := st.LoadMessageMarks(t.Context(), []int64{messages[0].ID})
	require.NoError(err)
	messages[0].Reactions = marks[messages[0].ID].Reactions
	require.Len(messages[0].Reactions, 1)

	model := NewBuilder().WithSize(100, 24).Build()
	model.textState.messages = messages
	view := tuitest.StripANSI(model.textTimelineView())
	assert.Contains(t, view, "[reacted: ")
	assert.NotContains(t, view, "(Ann Lee)]")
	assert.Contains(t, view, "Reactions: no")
}

func TestTextTimelineKeepsLastMessageTextOnScreen(t *testing.T) {
	first := int64(1)
	many := make([]store.MessageReaction, 60)
	for i := range many {
		many[i] = store.MessageReaction{Type: "emoji", Value: "👍"}
	}
	distinct := make([]store.MessageReaction, 60)
	for i := range distinct {
		distinct[i] = store.MessageReaction{Type: "emoji", Value: fmt.Sprintf("r%02d", i)}
	}
	tests := []struct {
		name      string
		last      query.MessageSummary
		reactions string
	}{
		{"long body", query.MessageSummary{
			BodyText: strings.Repeat(" a long answer", 120), Reactions: []store.MessageReaction{{Type: "emoji", Value: "👎"}},
		}, "Reactions: 👎"},
		{"reply with reaction and file", query.MessageSummary{
			ReplyToMessageID: &first, Reactions: many[:1],
			HasAttachments: true, AttachmentCount: 1, AttachmentNames: []string{"a.jpg"},
		}, "Reactions: 👍"},
		{"repeated reactions", query.MessageSummary{Reactions: many}, "Reactions: 👍 ×60"},
		{"distinct reactions", query.MessageSummary{Reactions: distinct}, "Reactions: r00 r01"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			model := NewBuilder().WithSize(80, 11).Build()
			for i := range 13 {
				model.textState.messages = append(model.textState.messages,
					query.MessageSummary{ID: int64(i + 1), FromName: "Ann", Snippet: "hi"})
			}
			last := tt.last
			last.ID, last.FromName = 14, "Bo"
			last.BodyText = "yes cancel it" + last.BodyText
			model.textState.messages = append(model.textState.messages, last)
			model.textState.cursor = 13

			view := tuitest.StripANSI(model.textTimelineView())
			assert.Contains(t, view, "▶  Bo")
			assert.Contains(t, view, "yes cancel it")
			assert.Contains(t, view, tt.reactions)
		})
	}
}
