package tui

import (
	"errors"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
	"go.kenn.io/msgvault/internal/tui/tuitest"
)

func TestPeopleOverviewRelationshipStatesAndPositionBeforeNotes(t *testing.T) {
	assert := assert.New(t)
	contact := tuitest.Person(7, "Heatmap Person")
	contact.Profile = nil
	model := peopleContentModel(&fakePeopleBackend{}, &contact)
	model.width = 120
	model.peopleState.relationship.Year = 2026
	model.peopleState.relationship.FirstYear = 2018

	model.peopleState.relationship.Loading = true
	loading := strings.Join(model.peopleContactTabLines(), "\n")
	assert.Contains(loading, "Relationship")
	assert.Contains(loading, "Loading relationship activity")
	assert.Less(strings.Index(loading, "Relationship"), strings.Index(loading, "Notes"))

	model.peopleState.relationship.Loading = false
	model.peopleState.relationship.Err = errors.New("assert.AnError general error for testing")
	failed := strings.Join(model.peopleContactTabLines(), "\n")
	assert.Contains(failed, "assert.AnError general error for testing")
	assert.Contains(failed, "r retry")

	model.peopleState.relationship.Err = nil
	model.peopleState.relationship.Calendar = tuitest.RelationshipCalendar()
	loaded := strings.Join(model.peopleContactTabLines(), "\n")
	assert.Contains(loaded, "Current 62/100")
	assert.Contains(loaded, "Peak 87/100 - 2018")
}

func TestPeopleOverviewHelpIncludesRelationshipYearNavigation(t *testing.T) {
	contact := tuitest.Person(7, "Help Person")
	model := peopleContentModel(&fakePeopleBackend{}, &contact)
	model.height = 80
	help := tuitest.StripANSI(model.renderHelpModal())
	footer := tuitest.StripANSI(model.peopleFooterView())
	assert.Contains(t, help, "Previous relationship year")
	assert.Contains(t, help, "Next relationship year")
	assert.Contains(t, footer, "[ / ] year")
}

func TestPeopleOverviewHeatmapScrollKeepsNotesReachable(t *testing.T) {
	contact := tuitest.Person(7, "Scrollable Person")
	contact.Profile = nil
	model := peopleContentModel(&fakePeopleBackend{}, &contact)
	model.width = 70
	model.height = 24
	model.peopleState.relationship.Year = 2026
	model.peopleState.relationship.FirstYear = 2018
	model.peopleState.relationship.Calendar = tuitest.RelationshipCalendar()

	assert.NotContains(t, tuitest.StripANSI(model.renderPeopleView()), "Promote with p to add notes")
	model, _ = sendKey(t, model, tea.KeyPressMsg{Code: tea.KeyEnd})
	assert.Positive(t, model.peopleState.scrollOffset)
	assert.Contains(t, tuitest.StripANSI(model.renderPeopleView()), "Promote with p to add notes")
}
