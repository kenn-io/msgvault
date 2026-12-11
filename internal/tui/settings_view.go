package tui

import (
	"fmt"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"go.kenn.io/msgvault/internal/textutil"
)

const (
	settingsRestartSteps     = "On the daemon host, restart its service, or stop and rerun your foreground msgvault serve with the same flags. Otherwise, run:\nmsgvault daemon restart\nwith the same --home and --config."
	settingsRestartNotice    = "Restart pending. " + settingsRestartSteps
	settingsRestartNowNotice = "Restart pending. Press R to restart msgvault now; running syncs stop."
	settingsRestartRetry     = "Restart pending. Press R to try again once the problem above is fixed. " + settingsRestartSteps
	settingsRestartSaveFirst = "Restart pending. Save your changes, then press R to restart msgvault."
	settingsRestartingNotice = "Restarting msgvault: stopping running syncs and waiting for open searches…"
)

func (m Model) renderSettingsView() string {
	title, body, actions, _ := m.settingsScreen()
	v, footer := m.settingsViewport(title, body, actions)
	return strings.Join([]string{ansi.Wrap(title, max(m.width, 20), ""), v.View(), footer}, "\n")
}

func (m Model) mainSettingsParts() (string, string, string, int) {
	title := "Settings"
	if m.settings.dirty() {
		title += " *"
	}
	var lines []string
	if m.settings.status != "" {
		status := textutil.SanitizeTerminalMultiline(m.settings.status)
		if m.settings.statusIsError {
			status = m.styles.err.Render(status)
		} else {
			status = m.styles.flash.Render(status)
		}
		lines = append(lines, status)
	}
	if m.settings.restarting {
		lines = append(lines, m.styles.flash.Render(settingsRestartingNotice))
	} else if m.settingsRestartPending() {
		lines = append(lines, m.styles.flash.Render(m.settingsRestartNoticeText()))
	}
	if status := m.settings.peopleInferenceStatus; status != nil {
		configured := textutil.SanitizeTerminal(status.Configured)
		running := textutil.SanitizeTerminal(status.Running)
		if configured == "" {
			configured = "none"
		}
		if running == "" {
			running = "none"
		}
		lines = append(lines, strings.Join(wrapText("People inference: "+configured+" · Running: "+running, max(m.width, 20)), "\n"))
		if status.ConfiguredFingerprint != "" {
			lines = append(lines, strings.Join(wrapText("Profile fingerprint: "+textutil.SanitizeTerminal(status.ConfiguredFingerprint), max(m.width, 20)), "\n"))
		}
	}
	if m.settings.loading {
		return m.styles.titleBar.Render(title), strings.Join(append(lines, m.styles.loading.Render("Loading settings…")), "\n"), "[Esc] Back", 0
	}
	titleBar := m.styles.titleBar.Render(title)
	actions := m.settingsFooter()
	if m.settings.restarting {
		actions = "[Ctrl+C] Quit"
	}
	_, titleRows, _, footer := m.settingsViewportContent(titleBar, "", actions)
	statusRows := settingsWrappedRows(lines, max(m.width, 20))
	bodyRows := max(m.height-titleRows-len(footer)-1, 1)
	availableHeight := bodyRows
	if bodyRows-statusRows >= 4 {
		availableHeight = bodyRows - statusRows
	}
	categoryRow := min(m.settings.groupCursor, max(availableHeight-1, 1)-1) + 1
	narrow := m.settingsIsNarrow()
	categoryWidth := min(max(m.width/4, 20), 30)
	fieldWidth := max(m.width-categoryWidth-3, 30)
	if narrow {
		fieldWidth = max(m.width, 20)
	}
	rows := m.settingsFieldRows(fieldWidth, availableHeight)
	fieldRow := min(m.settings.rowCursor, rows-1) + 1
	var focus int
	if narrow && !m.settings.narrowFields {
		focus = categoryRow
	} else if narrow {
		focus = fieldRow
	} else {
		focus = min(categoryRow, fieldRow)
	}
	focus += statusRows
	if narrow {
		if m.settings.narrowFields {
			lines = append(lines, m.renderSettingsFields(max(m.width, 20), availableHeight))
		} else {
			lines = append(lines, m.renderSettingsCategories(max(m.width, 20), availableHeight))
		}
	} else {
		lines = append(lines, lipgloss.JoinHorizontal(lipgloss.Top, m.renderSettingsCategories(categoryWidth, availableHeight), " │ ", m.renderSettingsFields(fieldWidth, availableHeight)))
	}
	return titleBar, strings.Join(lines, "\n"), actions, focus
}

func (m Model) renderSettingsCategories(width, height int) string {
	var sb strings.Builder
	sb.WriteString(m.styles.tableHeader.Render("Categories"))
	sb.WriteString("\n")
	if len(m.settings.groups) == 0 {
		sb.WriteString("No terminal settings available")
		return sb.String()
	}
	maxRows := max(height-1, 1)
	start := 0
	if m.settings.groupCursor >= maxRows {
		start = m.settings.groupCursor - maxRows + 1
	}
	end := min(start+maxRows, len(m.settings.groups))
	for i := start; i < end; i++ {
		group := m.settings.groups[i]
		cursor := "  "
		if i == m.settings.groupCursor {
			cursor = "▶ "
		}
		label := textutil.SanitizeTerminal(group.Label)
		if label == "" {
			label = settingsGroupLabel(group.ID)
		}
		line := truncateRunes(cursor+label, max(width-1, 1))
		if i == m.settings.groupCursor {
			line = m.styles.cursorRow.Render(padRight(line, max(width-1, 1)))
		}
		sb.WriteString(line)
		if i+1 < end {
			sb.WriteString("\n")
		}
	}
	return sb.String()
}

func (m Model) renderSettingsFields(width, height int) string {
	var sb strings.Builder
	groupLabel := settingsGroupLabel(m.settings.currentGroup())
	if m.settings.groupCursor >= 0 && m.settings.groupCursor < len(m.settings.groups) {
		if label := strings.TrimSpace(m.settings.groups[m.settings.groupCursor].Label); label != "" {
			groupLabel = textutil.SanitizeTerminal(label)
		}
	}
	sb.WriteString(m.styles.tableHeader.Render(groupLabel))
	sb.WriteString("\n")

	fields := m.settings.currentFields()
	if len(fields) == 0 {
		sb.WriteString("No settings in this category")
		return sb.String()
	}
	maxRows := m.settingsFieldRows(width, height)
	start := 0
	if m.settings.rowCursor >= maxRows {
		start = m.settings.rowCursor - maxRows + 1
	}
	end := min(start+maxRows, len(fields))
	for i := start; i < end; i++ {
		field := fields[i]
		cursor := "  "
		if i == m.settings.rowCursor {
			cursor = "▶ "
		}
		dirty := " "
		_, configDirty := m.settings.drafts[field.Key]
		_, configSecretDirty := m.settings.configSecretDrafts[field.Key]
		_, credentialDirty := m.settings.credentialDrafts[field.Key]
		if configDirty || configSecretDirty || credentialDirty {
			dirty = "*"
		}
		label := textutil.SanitizeTerminal(field.Label)
		if label == "" {
			label = field.Key
		}
		value := m.settingsFieldValue(field)
		labelWidth := max(min(width/2, 34), 12)
		line := fmt.Sprintf("%s%s %-*s %s", cursor, dirty, labelWidth, truncateRunes(label, labelWidth), value)
		line = truncateRunes(line, max(width-1, 1))
		if i == m.settings.rowCursor {
			line = m.styles.cursorRow.Render(padRight(line, max(width-1, 1)))
		}
		sb.WriteString(line)
		sb.WriteString("\n")
	}

	selected, ok := m.settings.selectedField()
	if !ok {
		return strings.TrimSuffix(sb.String(), "\n")
	}
	sb.WriteString("\n")
	sb.WriteString(settingsFieldDetail(selected, width))
	return sb.String()
}

// settingsFieldDetail renders the description, key, metadata, and hints for
// one field, wrapped to the field column so its height is the rows it takes.
func settingsFieldDetail(selected SettingField, width int) string {
	var sb strings.Builder
	description := textutil.SanitizeTerminalMultiline(selected.Description)
	if description != "" {
		sb.WriteString(truncateRunes(description, max(width-1, 1)))
		sb.WriteString("\n")
	}
	_, _ = fmt.Fprintf(&sb, "Key: %s\n", textutil.SanitizeTerminal(selected.Key))
	metadata := make([]string, 0, 3)
	if selected.ReadOnly {
		metadata = append(metadata, "read-only")
	}
	if selected.RestartRequired {
		metadata = append(metadata, "restart required")
	}
	if len(selected.Options) > 0 {
		metadata = append(metadata, "options: "+strings.Join(selected.Options, " / "))
	}
	if len(metadata) > 0 {
		_, _ = fmt.Fprintf(&sb, "[%s]\n", strings.Join(metadata, "] ["))
	}
	if hint := strings.TrimSpace(selected.Validation.Hint); hint != "" {
		_, _ = fmt.Fprintf(&sb, "Validation: %s\n", textutil.SanitizeTerminal(hint))
	}
	if selected.Kind == SettingKindSecret && selected.Secret != nil && selected.Secret.Source != "" {
		_, _ = fmt.Fprintf(&sb, "Credential source: %s\n", textutil.SanitizeTerminal(selected.Secret.Source))
	}
	return ansi.Wrap(strings.TrimSuffix(sb.String(), "\n"), max(width-1, 1), "")
}

// settingsFieldRows sizes the field list from the selected field's detail
// block, so the list fills the panel above it. Half the panel is the floor,
// which keeps very short terminals at their previous count.
func (m Model) settingsFieldRows(width, height int) int {
	fields := m.settings.currentFields()
	detail := 0
	if selected, ok := m.settings.selectedField(); ok {
		detail = lipgloss.Height(settingsFieldDetail(selected, width))
	}
	return max(min(len(fields), max(height-2-detail, height/2)), 1)
}

func (m Model) settingsFieldValue(field SettingField) string {
	if m.settings.editing && m.settings.editKey == field.Key {
		if len(m.settings.editOptions) > 0 {
			if m.settings.editOption >= 0 && m.settings.editOption < len(m.settings.editOptions) {
				return "‹ " + textutil.SanitizeTerminal(m.settings.editOptions[m.settings.editOption]) + " ›"
			}
			return ""
		}
		return m.settings.editor.View()
	}
	if field.Kind == SettingKindSecret {
		return m.secretSettingDisplay(field)
	}
	value := m.currentSettingText(field)
	if field.Kind == SettingKindBoolean {
		if value == "true" {
			return "[x] enabled"
		}
		return "[ ] disabled"
	}
	if value == "" {
		return "—"
	}
	return textutil.SanitizeTerminal(value)
}

func (m Model) settingsFooter() string {
	return m.settingsFooterKeys() + m.settingsRestartAction()
}

func (m Model) settingsFooterKeys() string {
	peopleEntry := ""
	if m.peopleInferenceBackend() != nil {
		peopleEntry = "  [p] People inference"
	}
	if m.peopleInferenceControlBackend() != nil {
		peopleEntry += "  [i] People inference controls"
	}
	if m.settings.saving {
		return "Saving settings…"
	}
	if m.settings.editing {
		if len(m.settings.editOptions) > 0 {
			return "[h/l] Choose  [Enter] Use  [Ctrl+S] Use & save  [Esc] Cancel"
		}
		return "[Enter] Use value  [Ctrl+S] Use & save  [Esc] Cancel"
	}
	if m.settingsIsNarrow() && !m.settings.narrowFields {
		return "[j/k] Category  [Enter/l] Open" + peopleEntry + "  [Esc] Back"
	}
	if field, ok := m.settings.selectedField(); ok &&
		field.Kind == SettingKindSecret && !field.ReadOnly {
		return "[j/k] Row  [h/l] Category  [Enter] Set secret  [x] Clear" + peopleEntry + "  [Ctrl+S] Save  [Esc] Back"
	}
	return "[j/k] Row  [h/l] Category  [Enter] Edit  [Space] Toggle" + peopleEntry + "  [Ctrl+S] Save  [Esc] Back"
}

// settingsRestartNoticeText is the pending-restart notice: it offers R when
// the current screen can restart now, says what to finish first on main
// Settings, and gives the manual steps otherwise or after R fails.
func (m Model) settingsRestartNoticeText() string {
	s := m.settings
	notice := settingsRestartNotice
	switch {
	case m.settingsRestartOffered() && s.restartFailed:
		notice = settingsRestartRetry
	case m.settingsRestartOffered():
		notice = settingsRestartNowNotice
	case s.dirty() && !s.peopleControls.active && !s.codex.active:
		notice = settingsRestartSaveFirst
	}
	return strings.Join(wrapText(notice, max(m.width, 20)), "\n")
}

func (m Model) settingsRestartAction() string {
	if m.settingsRestartOffered() {
		return "  [R] Restart"
	}
	return m.settingsRecheckAction()
}

func (m Model) settingsRecheckAction() string {
	if m.settingsRecheckOffered() {
		return "  [R] " + m.settingsRecheckLabel()
	}
	return ""
}

func (m Model) settingsRecheckLabel() string {
	if m.settings.reloadFailed {
		return "Reload settings"
	}
	return "Recheck search"
}
