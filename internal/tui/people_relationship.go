package tui

import (
	"context"
	"errors"
	"fmt"
	"time"

	tea "charm.land/bubbletea/v2"
	"go.kenn.io/msgvault/internal/peoplebrowser"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/tui/relationship"
)

const peopleSaveSettleDelay = 100 * time.Millisecond

type peopleRelationshipLoadedMsg struct {
	response               *query.RelationshipCalendarResponse
	err                    error
	relationshipGeneration uint64
	participantID          int64
	year                   int
	timezone               string
	presentationGeneration uint64
}

// beginPeopleRelationshipLoad starts a request under an identity independent
// from other People-mode work, so attribute and content loads cannot make a
// valid calendar completion stale.
func (m *Model) beginPeopleRelationshipLoad() tea.Cmd {
	if m.peopleState.contact == nil || m.peopleState.tab != peopleTabOverview ||
		m.peopleState.level != peopleLevelContact {
		return nil
	}
	timezone, location := relationship.Zone(m.peopleState.location, m.localTimezone)
	if !m.peopleState.relationship.Begin(m.peopleState.contact, time.Now(), timezone, location) {
		return nil
	}
	return m.loadPeopleRelationshipCalendar(
		m.peopleState.participantID,
		m.peopleState.relationship.Year,
		timezone,
	)
}

func (m Model) loadPeopleRelationshipCalendar(
	participantID int64, year int, timezone string,
) tea.Cmd {
	backend := m.peopleBackend
	relationshipGeneration := m.peopleState.relationship.Generation
	presentationGeneration := m.presentationGeneration
	return safeCmdWithPanic(
		func() tea.Msg {
			response, err := backend.RelationshipCalendar(context.Background(), peoplebrowser.CalendarRequest{
				ParticipantID: participantID,
				Year:          year,
				Timezone:      timezone,
			})
			return peopleRelationshipLoadedMsg{
				response: response, err: err, relationshipGeneration: relationshipGeneration,
				participantID: participantID, year: year, timezone: timezone,
				presentationGeneration: presentationGeneration,
			}
		},
		func(r any) tea.Msg {
			return peopleRelationshipLoadedMsg{
				err:                    fmt.Errorf("people relationship calendar panic: %v", r),
				relationshipGeneration: relationshipGeneration,
				participantID:          participantID, year: year, timezone: timezone,
				presentationGeneration: presentationGeneration,
			}
		},
	)
}

func (m Model) handlePeopleRelationshipLoaded(msg peopleRelationshipLoadedMsg) (tea.Model, tea.Cmd) {
	timezone, _ := relationship.Zone(m.peopleState.location, m.localTimezone)
	if m.mode != modePeople || msg.presentationGeneration != m.presentationGeneration ||
		msg.relationshipGeneration != m.peopleState.relationship.Generation ||
		m.peopleState.level != peopleLevelContact || m.peopleState.tab != peopleTabOverview ||
		msg.participantID != m.peopleState.participantID ||
		msg.year != m.peopleState.relationship.Year ||
		msg.timezone != timezone {
		return m, nil
	}
	if m.peopleState.form.Submitting {
		// A changed revision reloads the contact, which would drop the reply
		// to the save the open form is waiting for. Apply it afterwards.
		return m, tea.Tick(peopleSaveSettleDelay, func(time.Time) tea.Msg { return msg })
	}
	m.peopleState.relationship.Loading = false
	if msg.err != nil {
		m.peopleState.relationship.Err = fmt.Errorf("load relationship: %w", msg.err)
		m.updatePeopleLoading()
		return m, nil
	}
	if msg.response == nil {
		m.peopleState.relationship.Err = errors.New("load relationship: empty response")
		m.updatePeopleLoading()
		return m, nil
	}
	contact := m.peopleState.contact
	if contact == nil {
		m.updatePeopleLoading()
		return m, nil
	}
	if m.peopleState.relationship.Apply(contact, msg.response, msg.timezone) {
		m.peopleState.bumpRequestID()
		m.peopleState.contactLoading = true
		m.loading = true
		return m, tea.Batch(m.startSpinner(), m.loadPeopleContact(m.peopleState.participantID))
	}
	m.updatePeopleLoading()
	return m, nil
}

func (m Model) changePeopleRelationshipYear(delta int) (Model, tea.Cmd) {
	if delta == 0 || m.peopleState.contact == nil {
		return m, nil
	}
	_, location := relationship.Zone(m.peopleState.location, m.localTimezone)
	if !m.peopleState.relationship.Step(delta, m.peopleState.contact, time.Now(), location) {
		return m, nil
	}
	m.peopleState.scrollOffset = 0
	cmd := m.beginPeopleRelationshipLoad()
	m.updatePeopleLoading()
	if cmd == nil {
		return m, nil
	}
	m.loading = true
	return m, tea.Batch(m.startSpinner(), cmd)
}
