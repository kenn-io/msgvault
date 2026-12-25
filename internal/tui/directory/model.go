// Package directory implements the searchable People list in the terminal.
package directory

import (
	"errors"
	"fmt"
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"go.kenn.io/msgvault/internal/peoplebrowser"
	"go.kenn.io/msgvault/internal/query"
)

// Model retains the loaded pages and the search editor while a contact is open.
type Model struct {
	Initialized             bool
	Rows                    []query.PersonSummary
	totalCount              int64
	NextCursor              string
	CacheRevision           string
	Loading                 bool
	LoadingMore             bool
	PaginationRestarted     bool
	Notice                  string
	SearchActive            bool
	SearchInput             textinput.Model
	SearchQuery             string
	searchRestoreQuery      string
	SearchDebounceID        uint64
	Completions             []peoplebrowser.CompletionRow
	CompletionCursor        int
	CompletionLoading       bool
	completionErr           error
	CompletionCacheRevision string
}

func New() Model {
	peopleInput := textinput.New()
	peopleInput.Placeholder = "search names and identifiers"
	peopleInput.CharLimit = 200
	peopleInput.SetWidth(50)

	return Model{SearchInput: peopleInput}
}

func (m *Model) ClearCompletions() {
	m.Completions = nil
	m.CompletionCursor = 0
	m.CompletionLoading = false
	m.completionErr = nil
	m.CompletionCacheRevision = ""
}

func (m *Model) BeginSearch() tea.Cmd {
	m.SearchActive = true
	m.searchRestoreQuery = m.SearchQuery
	m.SearchInput.SetValue(m.SearchQuery)
	return m.SearchInput.Focus()
}

func (m *Model) selectedCompletion() (peoplebrowser.CompletionRow, bool) {
	if m.CompletionCursor < 0 ||
		m.CompletionCursor >= len(m.Completions) {
		return peoplebrowser.CompletionRow{}, false
	}
	return m.Completions[m.CompletionCursor], true
}

// SetCompletions applies a result once the shell has checked the request ID.
func (m *Model) SetCompletions(page *peoplebrowser.CompletionPage, err error) {
	m.ClearCompletions()
	if err != nil {
		m.completionErr = fmt.Errorf("complete people search: %w", err)
		return
	}
	if page == nil {
		m.completionErr = errors.New("complete people search: empty response")
		return
	}
	m.Completions = append([]peoplebrowser.CompletionRow(nil), page.Rows...)
	m.CompletionCacheRevision = page.CacheRevision
}

func (m *Model) StartLoad() {
	m.Initialized = false
	m.Rows = nil
	m.totalCount = 0
	m.NextCursor = ""
	m.CacheRevision = ""
	m.PaginationRestarted = false
	m.Loading = true
	m.LoadingMore = false
}

// EditSearch keeps suggestion navigation separate from text that triggers a new query.
func (m *Model) EditSearch(msg tea.KeyPressMsg) (tea.Cmd, bool) {
	switch msg.String() {
	case "up", "ctrl+p":
		if len(m.Completions) > 0 {
			m.CompletionCursor = max(m.CompletionCursor-1, 0)
		}
	case "down", "ctrl+n":
		if len(m.Completions) > 0 {
			m.CompletionCursor = min(m.CompletionCursor+1, len(m.Completions)-1)
		}
	case "tab":
		if completion, ok := m.selectedCompletion(); ok {
			m.SearchInput.SetValue(completion.Value)
			return nil, true
		}
	default:
		var cmd tea.Cmd
		m.SearchInput, cmd = m.SearchInput.Update(msg)
		return cmd, true
	}
	return nil, false
}

func (m *Model) closeSearch() {
	m.SearchActive = false
	m.SearchInput.Blur()
	m.SearchDebounceID++
	m.ClearCompletions()
}

// CommitSearch returns a selected contact or commits the typed query.
func (m *Model) CommitSearch() (peoplebrowser.CompletionRow, bool) {
	row, selected := m.selectedCompletion()
	m.closeSearch()
	if !selected {
		m.SearchQuery = strings.TrimSpace(m.SearchInput.Value())
	}
	return row, selected
}

// CancelSearch reports whether the committed query needs to be loaded again.
func (m *Model) CancelSearch() bool {
	reload := !m.Initialized || (m.Loading && !m.LoadingMore) || m.SearchQuery != m.searchRestoreQuery
	m.closeSearch()
	m.SearchQuery = m.searchRestoreQuery
	m.SearchInput.SetValue(m.searchRestoreQuery)
	return reload
}

// StartNextPage begins prefetching within five rows of the end of the list.
func (m *Model) StartNextPage(cursor int) bool {
	if len(m.Rows) == 0 || m.NextCursor == "" || m.LoadingMore || m.Loading ||
		cursor < max(len(m.Rows)-5, 0) {
		return false
	}
	m.Loading = true
	m.LoadingMore = true
	return true
}

// ApplyPage rejects a continuation from a different archive revision.
func (m *Model) ApplyPage(page *peoplebrowser.SearchPage, more bool) bool {
	if more && m.CacheRevision != "" && page.CacheRevision != m.CacheRevision {
		return false
	}
	m.Initialized = true
	if more {
		m.Rows = append(m.Rows, page.Rows...)
	} else {
		m.Rows = append([]query.PersonSummary(nil), page.Rows...)
	}
	m.totalCount = page.TotalCount
	m.NextCursor = page.NextCursor
	m.CacheRevision = page.CacheRevision
	return true
}
