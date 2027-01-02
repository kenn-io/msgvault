package tui

import (
	"errors"
	"fmt"

	tea "charm.land/bubbletea/v2"
	"go.kenn.io/msgvault/internal/peoplebrowser"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/textutil"
	"go.kenn.io/msgvault/internal/tui/contactform"
)

const peoplePromotionInstruction = "Press p to promote this contact before editing attributes."

func (m Model) handlePeopleFormKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	form := &m.peopleState.form
	switch msg.String() {
	case keyNameCtrlC:
		m.quitting = true
		return m, tea.Quit
	case keyNameEsc:
		if form.Escape() {
			m.updatePeopleLoading()
		}
		return m, nil
	}
	if form.ConfirmDiscard {
		switch msg.String() {
		case "y", "Y":
			form.Close()
			m.updatePeopleLoading()
		case "n", "N":
			form.ConfirmDiscard = false
		}
		return m, nil
	}
	switch form.Overlay {
	case contactform.NewField, contactform.AttributeValue:
	case contactform.BriefCommand:
		return m.handlePeopleBriefCommandKey(msg)
	default:
		return m, nil
	}
	if form.Overlay == contactform.NewField {
		cmd, save := form.EditField(msg)
		if !save {
			return m, cmd
		}
		field, ok := form.NewFieldRequest()
		if !ok {
			return m, nil
		}
		m.peopleState.bumpRequestID()
		return m, m.createPeopleField(field)
	}
	switch msg.String() {
	case "ctrl+s":
		if form.LongText {
			return m.submitPeopleAttribute()
		}
		return m, nil
	case keyNameEnter:
		if !form.LongText {
			return m.submitPeopleAttribute()
		}
	}
	cmd := form.EditValue(msg)
	return m, cmd
}

func (m Model) submitPeopleAttribute() (tea.Model, tea.Cmd) {
	form := &m.peopleState.form
	if form.Submitting || form.Definition == nil || m.peopleState.contact == nil ||
		m.peopleState.contact.Profile == nil {
		return m, nil
	}
	if form.StaleReloadPending {
		if m.peopleState.attributesLoading {
			return m, nil
		}
		form.Notice = "Reloading the current server value before resubmission..."
		m.peopleState.bumpRequestID()
		m.peopleState.attributesLoading = true
		m.loading = true
		return m, m.loadPeopleAttributes(
			m.peopleState.contact.Profile.ID, m.peopleState.tab,
		)
	}
	request, ok := form.ValueRequest(m.peopleState.contact.Profile.ID)
	if !ok {
		return m, nil
	}
	m.peopleState.bumpRequestID()
	return m, m.setPeopleAttribute(request)
}

type peopleAttributeSelection struct {
	groupIndex int
	valueIndex int
}

func peopleAttributeSelections(attributes *peoplebrowser.Attributes) []peopleAttributeSelection {
	if attributes == nil {
		return nil
	}
	rows := make([]peopleAttributeSelection, 0)
	for groupIndex, group := range attributes.Groups {
		rows = append(rows, peopleAttributeSelection{groupIndex: groupIndex, valueIndex: -1})
		for valueIndex := range group.Current {
			rows = append(rows, peopleAttributeSelection{
				groupIndex: groupIndex, valueIndex: valueIndex,
			})
		}
	}
	return rows
}

func (m *Model) navigatePeopleAttributes(key string) bool {
	rows := peopleAttributeSelections(m.peopleState.attributes)
	count := len(rows)
	switch key {
	case "up", "k":
		m.peopleState.attributeCursor = max(m.peopleState.attributeCursor-1, 0)
	case keyNameDown, "j":
		m.peopleState.attributeCursor = min(m.peopleState.attributeCursor+1, max(count-1, 0))
	case keyNameHome:
		m.peopleState.attributeCursor = 0
	case keyNameEnd, "G":
		m.peopleState.attributeCursor = max(count-1, 0)
	default:
		return false
	}
	m.peopleState.attributeScrollOffset = calculateScrollOffset(
		m.peopleState.attributeCursor, m.peopleState.attributeScrollOffset,
		m.peopleAttributesDataRows(),
	)
	return true
}

func (m *Model) peopleAttributesDataRows() int {
	return max(m.visibleRows(), 1)
}

func (m Model) selectedPeopleAttribute() (
	peoplebrowser.AttributeGroup, *store.PersonAttributeValue, bool,
) {
	rows := peopleAttributeSelections(m.peopleState.attributes)
	if m.peopleState.attributeCursor < 0 || m.peopleState.attributeCursor >= len(rows) {
		return peoplebrowser.AttributeGroup{}, nil, false
	}
	selection := rows[m.peopleState.attributeCursor]
	group := m.peopleState.attributes.Groups[selection.groupIndex]
	if selection.valueIndex < 0 {
		return group, nil, true
	}
	value := group.Current[selection.valueIndex]
	return group, &value, true
}

func (m Model) peopleNotesAttribute() (
	peoplebrowser.AttributeGroup, *store.PersonAttributeValue, bool,
) {
	if !m.peopleState.attributesLoaded || m.peopleState.attributes == nil {
		return peoplebrowser.AttributeGroup{}, nil, false
	}
	for _, group := range m.peopleState.attributes.Groups {
		if group.Definition.UniversalID != store.AttributeUniversalIDNotes {
			continue
		}
		if len(group.Current) == 0 {
			return group, nil, true
		}
		value := group.Current[0]
		return group, &value, true
	}
	return peoplebrowser.AttributeGroup{}, nil, false
}

func (m Model) openPeopleAttributeAdd(group peoplebrowser.AttributeGroup) Model {
	if !contactform.Writable(group.Definition) {
		m.peopleState.attributesNotice = "This field is read-only."
		return m
	}
	if group.Definition.Cardinality == store.AttributeCardinalitySingle && len(group.Current) > 0 {
		m.peopleState.attributesNotice = "Press e on the current value to edit it."
		return m
	}
	m.peopleState.attributesNotice = ""
	m.peopleState.form = contactform.Value(group.Definition, nil, 0)
	return m
}

func (m Model) openPeopleAttributeEdit(
	group peoplebrowser.AttributeGroup, value *store.PersonAttributeValue,
) Model {
	if value == nil {
		m.peopleState.attributesNotice = "Select a current value to edit with e."
		return m
	}
	if !contactform.Writable(group.Definition) {
		m.peopleState.attributesNotice = "This field is read-only."
		return m
	}
	m.peopleState.attributesNotice = ""
	m.peopleState.form = contactform.Value(group.Definition, value, value.Ordinal)
	return m
}

func (m Model) peopleAttributesLines() []string {
	contact := m.peopleState.contact
	if contact == nil || contact.Profile == nil {
		return []string{
			" Attributes are read-only for observed contacts.",
			" Press p to promote this contact before creating or editing attributes.",
		}
	}
	if m.peopleState.attributesLoading && !m.peopleState.attributesLoaded {
		return []string{m.spinnerIndicator() + " Loading attributes..."}
	}
	if !m.peopleState.attributesLoaded || m.peopleState.attributes == nil {
		return []string{" Attributes have not loaded. Press r to retry."}
	}
	rows := peopleAttributeSelections(m.peopleState.attributes)
	if len(rows) == 0 {
		return []string{" No attributes. Press n to create a custom field."}
	}
	start := min(max(m.peopleState.attributeScrollOffset, 0), max(len(rows)-1, 0))
	end := min(start+m.peopleAttributesDataRows(), len(rows))
	lines := make([]string, 0, end-start)
	for index := start; index < end; index++ {
		selection := rows[index]
		group := m.peopleState.attributes.Groups[selection.groupIndex]
		marker := listIndicatorBlank
		if index == m.peopleState.attributeCursor {
			marker = "▶  "
		}
		if selection.valueIndex < 0 {
			cardinality := "single"
			if group.Definition.Cardinality == store.AttributeCardinalityMulti {
				cardinality = "multiple"
			}
			writable := ""
			if !contactform.Writable(group.Definition) {
				writable = " · read-only"
			}
			lines = append(lines, fmt.Sprintf("%s%s (%s%s)", marker,
				textutil.SanitizeTerminal(group.Definition.Label), cardinality, writable))
			continue
		}
		value := group.Current[selection.valueIndex]
		lines = append(lines, fmt.Sprintf("%s  %s", marker,
			textutil.SanitizeTerminal(contactform.ValueString(value.Value))))
	}
	return lines
}

func stalePeopleValue(err error) (peoplebrowser.StaleValueError, bool) {
	var stale peoplebrowser.StaleValueError
	return stale, errors.As(err, &stale)
}
