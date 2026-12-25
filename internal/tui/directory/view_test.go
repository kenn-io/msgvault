package directory

import (
	"errors"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/assert"
	"go.kenn.io/msgvault/internal/peoplebrowser"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/tui/render"
	"go.kenn.io/msgvault/internal/tui/tuitest"
)

func TestPeopleDirectoryViewShowsIdentityAndActivityColumns(t *testing.T) {
	assert := assert.New(t)
	styles := render.NewStyles(false)
	model := New()
	v := Viewport{Width: 120, VisibleRows: 18, Title: "msgvault", Styles: &styles}
	model.Initialized = true
	model.totalCount = 7
	model.Rows = []query.PersonSummary{tuitest.Person(1, "Test Person")}

	view := tuitest.StripANSI(model.View(v))

	assert.Contains(view, "[People]")
	assert.Contains(view, "People Directory")
	assert.Contains(view, "Label")
	assert.Contains(view, "Identifiers")
	assert.Contains(view, "Last interaction")
	assert.Contains(view, "Activity")
	assert.Contains(view, "Files")
	assert.Contains(view, "▶  Test Person")
	assert.Contains(view, "person-1@example.test")
	assert.Contains(view, "2026-08-01 12:30")
	assert.Contains(view, "10")
	assert.Contains(view, "1")
	assert.Contains(view, "1 of 7")
}

func TestPeopleDirectoryViewKeepsIdentifiersBeforeCountsBelowEightyColumns(t *testing.T) {
	assert := assert.New(t)
	styles := render.NewStyles(false)
	model := New()
	v := Viewport{Width: 72, VisibleRows: 18, Title: "msgvault", Styles: &styles}
	model.Initialized = true
	model.Rows = []query.PersonSummary{tuitest.Person(1, "Test Person")}

	view := tuitest.StripANSI(model.View(v))

	assert.Contains(view, "Test Person")
	assert.Contains(view, "person-1@example.test")
	assert.NotContains(view, "Activity")
	assert.NotContains(view, "Files")
	for line := range strings.SplitSeq(view, "\n") {
		assert.LessOrEqual(ansi.StringWidth(line), 72, "line must fit narrow terminal: %q", line)
	}
}

func TestPeopleDirectoryViewKeepsMarkerAndLabelAtVeryNarrowWidth(t *testing.T) {
	styles := render.NewStyles(false)
	model := New()
	v := Viewport{Width: 36, VisibleRows: 18, Title: "msgvault", Styles: &styles}
	model.Initialized = true
	model.Rows = []query.PersonSummary{tuitest.Person(1, "Test Person")}

	view := tuitest.StripANSI(model.View(v))

	assert.Contains(t, view, "▶  Test Person")
	assert.NotContains(t, view, "person-1@example.test")
	for line := range strings.SplitSeq(view, "\n") {
		assert.LessOrEqual(t, ansi.StringWidth(line), 36, "line must fit very narrow terminal: %q", line)
	}
}

func TestPeopleCompletionPanelRendersTypeSourceAndErrorsWithoutHidingDirectory(t *testing.T) {
	assert := assert.New(t)
	styles := render.NewStyles(false)
	model := New()
	v := Viewport{Width: 70, VisibleRows: 12, Title: "msgvault", Styles: &styles}
	model.Initialized = true
	model.SearchActive = true
	model.Rows = []query.PersonSummary{tuitest.Person(1, "Directory Person")}
	model.Completions = []peoplebrowser.CompletionRow{
		{
			ParticipantID: 2, DisplayLabel: "Alice Example",
			Kind: query.PeopleCompletionOrganization, Value: "Example Labs", Source: "profile",
		},
	}
	model.completionErr = errors.New("completion unavailable")

	view := tuitest.StripANSI(model.View(v))
	assert.Contains(view, "Directory Person")
	assert.Contains(view, "Alice Example")
	assert.Contains(view, "organization")
	assert.Contains(view, "Example Labs")
	assert.Contains(view, "profile")
	assert.Contains(view, "completion unavailable")
	assert.Contains(view, "Tab accept")
}
