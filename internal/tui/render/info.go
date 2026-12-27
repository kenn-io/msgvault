package render

import (
	"strings"

	"charm.land/lipgloss/v2"
)

// InfoLine renders the info/notification line with optional right-aligned loading spinner.
// Used on the second-to-last line of table views (before footer).
func (s *Styles) InfoLine(width int, content, indicator string) string {
	// The stats style pads both sides by one column.
	contentWidth := max(width-2, 1)

	if content == "" && indicator == "" {
		return s.Stats.Render(strings.Repeat(" ", contentWidth))
	}
	if indicator != "" {
		currentWidth := lipgloss.Width(content)
		indicatorWidth := lipgloss.Width(indicator)
		gap := max(contentWidth-currentWidth-indicatorWidth, 1)
		// Keep the spinner visible against the faint stats text.
		styledIndicator := s.Spinner.Render(indicator)
		content += strings.Repeat(" ", gap) + styledIndicator
	}
	return s.Stats.Render(PadRight(content, contentWidth))
}
