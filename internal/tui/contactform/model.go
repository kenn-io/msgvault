// Package contactform edits contact fields, attribute values and brief commands.
package contactform

import (
	"strings"

	"charm.land/bubbles/v2/textarea"
	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"go.kenn.io/msgvault/internal/peoplebrowser"
	"go.kenn.io/msgvault/internal/store"
)

// BriefCommandUsage names every command the brief palette accepts. It is shown
// whenever the palette is open and whenever a typed command is not one of them.
const BriefCommandUsage = "brief enroll · brief generate · brief reject <reason>"

type Kind uint8

const (
	None Kind = iota
	NewField
	AttributeValue
	BriefCommand
)

type Focus uint8

const (
	FocusName Focus = iota
	FocusType
	FocusCardinality
	FocusSave
	focusCount
)

type Model struct {
	Overlay Kind

	FieldFocus       Focus
	NameInput        textinput.Model
	FieldKindIndex   int
	CardinalityIndex int

	CommandInput       textinput.Model
	ValueInput         textinput.Model
	ValueTextarea      textarea.Model
	LongText           bool
	Definition         *store.AttributeDefinition
	Draft              string
	Ordinal            int64
	ExpectedValueID    int64
	Editing            bool
	ServerValue        string
	ServerValuePresent bool
	Notice             string
	Submitting         bool
	staleConflict      bool
	StaleReloadPending bool
	ConfirmDiscard     bool
	initialValue       string
}

// Escape closes an unchanged form and reports whether it did. A changed form
// asks before discarding, a second Escape returns to it, and a form that is
// saving stays open.
func (form *Model) Escape() bool {
	switch {
	case form.Submitting:
		return false
	case form.ConfirmDiscard:
		form.ConfirmDiscard = false
		return false
	case form.dirty():
		form.ConfirmDiscard = true
		return false
	}
	form.Close()
	return true
}

func (form *Model) dirty() bool {
	switch form.Overlay {
	case NewField:
		return form.NameInput.Value() != "" || form.FieldKindIndex != 0 || form.CardinalityIndex != 0
	case AttributeValue:
		return form.valueDraft() != form.initialValue
	case BriefCommand:
		return form.CommandInput.Value() != ""
	case None:
	}
	return false
}

func (form *Model) Close() {
	form.NameInput.Blur()
	form.CommandInput.Blur()
	form.ValueInput.Blur()
	if form.LongText {
		form.ValueTextarea.Blur()
	}
	*form = Model{}
}

func (form *Model) FieldKind() peoplebrowser.FieldKind {
	if form.FieldKindIndex < 0 || form.FieldKindIndex >= len(peoplebrowser.EditableFieldKinds) {
		return ""
	}
	return peoplebrowser.EditableFieldKinds[form.FieldKindIndex]
}

func (form *Model) Cardinality() store.AttributeCardinality {
	if form.CardinalityIndex == 1 {
		return store.AttributeCardinalityMulti
	}
	return store.AttributeCardinalitySingle
}

func Field() Model {
	input := textinput.New()
	input.Placeholder = "display name"
	input.CharLimit = 200
	input.SetWidth(44)
	input.Focus()
	return Model{
		Overlay: NewField, FieldFocus: FocusName,
		NameInput: input,
	}
}

func Value(
	definition store.AttributeDefinition, value *store.PersonAttributeValue,
	ordinal int64,
) Model {
	limit := charLimit(definition)
	input := textinput.New()
	input.Placeholder = placeholder(definition)
	input.CharLimit = limit
	input.SetWidth(54)
	input.Focus()
	form := Model{
		Overlay: AttributeValue, ValueInput: input,
		Definition: &definition, Ordinal: ordinal,
	}
	if definition.FieldType == store.AttributeFieldTextarea {
		area := textarea.New()
		area.Placeholder = placeholder(definition)
		area.CharLimit = limit
		area.ShowLineNumbers = false
		area.SetWidth(54)
		area.SetHeight(5)
		area.Focus()
		form.LongText = true
		form.ValueTextarea = area
		form.ValueInput.Blur()
	}
	if value != nil {
		form.Editing = true
		form.ExpectedValueID = value.ID
		form.Draft = ValueString(value.Value)
		form.ServerValue = form.Draft
		form.ServerValuePresent = true
		form.ValueInput.SetValue(form.Draft)
		if form.LongText {
			form.ValueTextarea.SetValue(form.Draft)
		}
	}
	// The inputs may rewrite a stored value, so compare against what they hold.
	form.initialValue = form.valueDraft()
	return form
}

func charLimit(definition store.AttributeDefinition) int {
	if definition.Options == nil || definition.Options.MaxLength <= 0 {
		return 0
	}
	return definition.Options.MaxLength
}

func placeholder(definition store.AttributeDefinition) string {
	switch definition.ValueType {
	case store.AttributeValueReal:
		return "number"
	case store.AttributeValueBoolean:
		return "true or false"
	case store.AttributeValueDate:
		return "YYYY-MM-DD"
	case store.AttributeValueTimestamp:
		return "RFC3339 date and time"
	case store.AttributeValueJSON:
		return "valid JSON"
	default:
		return "value"
	}
}

func Brief() Model {
	input := textinput.New()
	input.Placeholder = "brief generate"
	input.CharLimit = 200
	input.SetWidth(54)
	input.Focus()
	return Model{Overlay: BriefCommand, CommandInput: input}
}

// EditField reports whether the user activated Save.
func (form *Model) EditField(msg tea.KeyPressMsg) (tea.Cmd, bool) {
	if form.FieldFocus == FocusName && !form.Submitting {
		switch msg.String() {
		case "tab", "shift+tab", "enter":
		default:
			var cmd tea.Cmd
			form.NameInput, cmd = form.NameInput.Update(msg)
			form.Notice = ""
			return cmd, false
		}
	}
	switch msg.String() {
	case "tab":
		form.FieldFocus = (form.FieldFocus + 1) % focusCount
		form.focusName()
		return nil, false
	case "shift+tab":
		form.FieldFocus = (form.FieldFocus + focusCount - 1) % focusCount
		form.focusName()
		return nil, false
	case "left", "h":
		form.changeChoice(-1)
		return nil, false
	case "right", "l", "j", "down":
		form.changeChoice(1)
		return nil, false
	case "k", "up":
		form.changeChoice(-1)
		return nil, false
	case "enter":
		if form.FieldFocus != FocusSave {
			form.FieldFocus = (form.FieldFocus + 1) % focusCount
			form.focusName()
			return nil, false
		}
		return nil, true
	default:
		return nil, false
	}
}

func (form *Model) focusName() {
	if form.FieldFocus == FocusName {
		form.NameInput.Focus()
	} else {
		form.NameInput.Blur()
	}
}

func (form *Model) changeChoice(delta int) {
	switch form.FieldFocus {
	case FocusType:
		count := len(peoplebrowser.EditableFieldKinds)
		form.FieldKindIndex = (form.FieldKindIndex + delta + count) % count
	case FocusCardinality:
		form.CardinalityIndex = (form.CardinalityIndex + delta + 2) % 2
	case FocusName, FocusSave, focusCount:
		return
	}
}

func (form *Model) NewFieldRequest() (peoplebrowser.NewField, bool) {
	if form.Submitting {
		return peoplebrowser.NewField{}, false
	}
	label := strings.TrimSpace(form.NameInput.Value())
	if label == "" {
		form.Notice = "Name is required."
		return peoplebrowser.NewField{}, false
	}
	field := peoplebrowser.NewField{
		Label: label, Kind: form.FieldKind(), Cardinality: form.Cardinality(),
	}
	if _, err := field.DefinitionInput(); err != nil {
		form.Notice = err.Error()
		return peoplebrowser.NewField{}, false
	}
	form.Notice = ""
	form.Submitting = true
	return field, true
}

func (form *Model) EditValue(msg tea.KeyPressMsg) tea.Cmd {
	if form.Submitting {
		return nil
	}
	var cmd tea.Cmd
	if form.LongText {
		form.ValueTextarea, cmd = form.ValueTextarea.Update(msg)
		form.Draft = form.ValueTextarea.Value()
	} else {
		form.ValueInput, cmd = form.ValueInput.Update(msg)
		form.Draft = form.ValueInput.Value()
	}
	if !form.staleConflict {
		form.Notice = ""
	}
	return cmd
}

func (form *Model) ValueRequest(personID int64) (peoplebrowser.SetAttributeRequest, bool) {
	form.Draft = form.valueDraft()
	value, err := parseDraft(*form.Definition, form.Draft)
	if err != nil {
		form.Notice = err.Error()
		return peoplebrowser.SetAttributeRequest{}, false
	}
	request := peoplebrowser.SetAttributeRequest{
		PersonID: personID,
		Slug:     form.Definition.Slug,
		Value:    value,
	}
	if form.Editing {
		ordinal := form.Ordinal
		request.Ordinal = &ordinal
	}
	if form.Editing && form.ExpectedValueID > 0 {
		expected := form.ExpectedValueID
		request.ExpectedValueID = &expected
	}
	form.Notice = ""
	form.Submitting = true
	return request, true
}

func (form *Model) MarkStale(currentValueID int64) {
	form.ExpectedValueID = currentValueID
	form.ServerValue = ""
	form.ServerValuePresent = false
	form.staleConflict = true
	form.StaleReloadPending = true
	form.Notice = "Value changed on the server. Reloading the current server value; draft preserved."
}

func (form *Model) ReloadFailed() {
	if form.StaleReloadPending {
		form.ServerValue = ""
		form.ServerValuePresent = false
		form.Notice = "Server reload failed. Draft preserved; press Enter to retry reload or Esc to cancel."
	}
}

func (form *Model) RefreshStale(attributes *peoplebrowser.Attributes) {
	if form.Overlay != AttributeValue || form.Definition == nil ||
		!form.Editing || !form.staleConflict || !form.StaleReloadPending {
		return
	}
	for _, group := range attributes.Groups {
		if group.Definition.Slug != form.Definition.Slug {
			continue
		}
		for _, value := range group.Current {
			if value.Ordinal != form.Ordinal {
				continue
			}
			form.ExpectedValueID = value.ID
			form.ServerValue = ValueString(value.Value)
			form.ServerValuePresent = true
			form.StaleReloadPending = false
			form.Notice = "Server value reloaded. Review it against your draft, then press Enter to resubmit."
			return
		}
	}
	form.ServerValue = ""
	form.ServerValuePresent = false
	form.ExpectedValueID = 0
	form.StaleReloadPending = false
	form.Notice = "The server value is absent. Press Enter to recreate it from this draft, or Esc to cancel."
}
