package contactform

import (
	"strings"

	"charm.land/lipgloss/v2"
	"go.kenn.io/msgvault/internal/peoplebrowser"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/textutil"
	"go.kenn.io/msgvault/internal/tui/render"
)

func (form *Model) OverlayView(background string, width int, styles *render.Styles) string {
	if form.Overlay == None {
		return background
	}
	content := form.View(styles)
	if content == "" {
		return background
	}
	modal := styles.Modal.Render(content)
	bgLines := strings.Split(background, "\n")
	modalLines := strings.Split(modal, "\n")
	startLine := max((len(bgLines)-len(modalLines))/2, 0)
	modalWidth := lipgloss.Width(modal)
	leftPadding := max((width-modalWidth)/2, 0)
	for i, modalLine := range modalLines {
		lineIndex := startLine + i
		if lineIndex >= len(bgLines) {
			break
		}
		backgroundLine := bgLines[lineIndex]
		var composite strings.Builder
		left := render.TruncateToWidth(backgroundLine, leftPadding)
		composite.WriteString(left)
		if width := lipgloss.Width(left); width < leftPadding {
			composite.WriteString(strings.Repeat(" ", leftPadding-width))
		}
		composite.WriteString(modalLine)
		rightStart := leftPadding + modalWidth
		if rightStart < lipgloss.Width(backgroundLine) {
			composite.WriteString(render.SkipToWidth(backgroundLine, rightStart))
		}
		bgLines[lineIndex] = composite.String()
	}
	return strings.Join(bgLines, "\n")
}

func (form *Model) View(styles *render.Styles) string {
	if form.ConfirmDiscard {
		return styles.ModalTitle.Render("Discard unsaved changes?") +
			"\n\nWhat you entered has not been saved.\n\n[Y] Yes [N/Esc] No"
	}
	switch form.Overlay {
	case NewField:
		return form.fieldView(styles)
	case AttributeValue:
		return form.valueView(styles)
	case BriefCommand:
		return form.briefView(styles)
	default:
		return ""
	}
}

func (form *Model) fieldView(styles *render.Styles) string {
	line := func(focus Focus, label, value string) string {
		marker := "  "
		if form.FieldFocus == focus {
			marker = "▶ "
		}
		return marker + label + ": " + value
	}
	kind := fieldKindLabel(form.FieldKind())
	cardinality := "Single"
	if form.Cardinality() == store.AttributeCardinalityMulti {
		cardinality = "Multiple"
	}
	lines := []string{
		styles.ModalTitle.Render("New custom field"), "",
		line(FocusName, "Name", form.NameInput.View()),
		line(FocusType, "Type", "‹ "+kind+" ›"),
		line(FocusCardinality, "Cardinality", "‹ "+cardinality+" ›"),
		line(FocusSave, "Save", "Enter"),
	}
	if form.Submitting {
		lines = append(lines, "", "Saving field...")
	} else if form.Notice != "" {
		lines = append(lines, "", styles.Err.Render(strings.Join(render.WrapText(form.Notice, 60), "\n")))
	}
	if !form.Submitting {
		lines = append(lines, "", "Tab moves · Esc cancels")
	}
	return strings.Join(lines, "\n")
}

func fieldKindLabel(kind peoplebrowser.FieldKind) string {
	switch kind {
	case peoplebrowser.FieldKindText:
		return "Text"
	case peoplebrowser.FieldKindLongText:
		return "Long text"
	case peoplebrowser.FieldKindNumber:
		return "Number"
	case peoplebrowser.FieldKindCheckbox:
		return "Checkbox"
	case peoplebrowser.FieldKindDate:
		return "Date"
	case peoplebrowser.FieldKindDateTime:
		return "Datetime"
	case peoplebrowser.FieldKindURL:
		return "URL"
	case peoplebrowser.FieldKindEmail:
		return "Email"
	case peoplebrowser.FieldKindPhone:
		return "Phone"
	case peoplebrowser.FieldKindJSON:
		return "JSON"
	default:
		return "Unsupported"
	}
}

func (form *Model) valueView(styles *render.Styles) string {
	if form.Definition == nil {
		return ""
	}
	title := "Add " + textutil.SanitizeTerminal(form.Definition.Label)
	if form.Editing {
		title = "Edit " + textutil.SanitizeTerminal(form.Definition.Label)
	}
	valueView := form.ValueInput.View()
	if form.LongText {
		valueView = "\n" + form.ValueTextarea.View()
	}
	lines := []string{styles.ModalTitle.Render(title), "", "Value: " + valueView}
	if form.staleConflict {
		lines = append(lines, "")
		if !form.StaleReloadPending && form.ServerValuePresent {
			lines = append(lines, "Server: "+textutil.SanitizeTerminal(form.ServerValue))
		}
		lines = append(lines, "Draft:  "+textutil.SanitizeTerminal(form.Draft))
	}
	if form.Submitting {
		lines = append(lines, "", "Saving value...")
	} else if form.Notice != "" {
		lines = append(lines, "", styles.Err.Render(strings.Join(render.WrapText(form.Notice, 60), "\n")))
	}
	switch {
	case form.Submitting:
	case form.LongText:
		lines = append(lines, "", "Ctrl+S saves · Enter inserts newline · Esc cancels")
	default:
		lines = append(lines, "", "Enter saves · Esc cancels")
	}
	return strings.Join(lines, "\n")
}

func (form *Model) briefView(styles *render.Styles) string {
	lines := []string{
		styles.ModalTitle.Render("Brief commands"), "",
		"> " + form.CommandInput.View(), "", BriefCommandUsage,
	}
	if form.Notice != "" {
		lines = append(lines, "", styles.Err.Render(form.Notice))
	}
	return strings.Join(lines, "\n") + "\n\nEnter runs · Esc cancels"
}
