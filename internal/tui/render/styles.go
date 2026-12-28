// Package render provides terminal styles, text layout and Markdown rendering for TUI screens.
package render

import (
	"image/color"

	"charm.land/lipgloss/v2"
)

type Styles struct {
	TitleBar          lipgloss.Style
	Stats             lipgloss.Style
	Spinner           lipgloss.Style
	TableHeader       lipgloss.Style
	Separator         lipgloss.Style
	CursorRow         lipgloss.Style
	SelectedRow       lipgloss.Style
	NormalRow         lipgloss.Style
	AltRow            lipgloss.Style
	Footer            lipgloss.Style
	Err               lipgloss.Style
	Loading           lipgloss.Style
	SelectedIndicator lipgloss.Style
	Modal             lipgloss.Style
	ModalTitle        lipgloss.Style
	Flash             lipgloss.Style
	RelationshipHeat  [5]lipgloss.Style
}

func NewStyles(hasDarkBackground bool) Styles {
	lightDark := lipgloss.LightDark(hasDarkBackground)
	adaptiveColor := func(light, dark string) color.Color {
		return lightDark(lipgloss.Color(light), lipgloss.Color(dark))
	}

	// Explicit backgrounds only for elements that need contrast.
	bgAlt := adaptiveColor("#f0f0f0", "#181818")
	bgCursor := adaptiveColor("#e0e0e0", "#282828")

	result := Styles{
		// Title bar style - bold with visible background.
		TitleBar: lipgloss.NewStyle().
			Bold(true).
			Background(adaptiveColor("#e0e0e0", "#333333")).
			Foreground(adaptiveColor("#000000", "#ffffff")).
			Padding(0, 1),

		Stats: lipgloss.NewStyle().
			Foreground(adaptiveColor("#555555", "#999999")).
			Padding(0, 1),

		// Spinner style - NOT faint so it's visible.
		Spinner: lipgloss.NewStyle().
			Bold(true),

		TableHeader: lipgloss.NewStyle().
			Bold(true),

		// Separator line style for under headers.
		Separator: lipgloss.NewStyle().
			Faint(true),

		// Cursor row: subtle background for visibility.
		CursorRow: lipgloss.NewStyle().
			Background(bgCursor),

		// Selected (checked) rows: bold, inherits terminal background.
		SelectedRow: lipgloss.NewStyle().
			Bold(true),

		// Normal rows inherit terminal background.
		NormalRow: lipgloss.NewStyle(),

		// Alternating rows: very subtle shift from terminal default.
		AltRow: lipgloss.NewStyle().
			Background(bgAlt),

		Footer: lipgloss.NewStyle().
			Foreground(adaptiveColor("#555555", "#999999")).
			Padding(0, 1),

		Err: lipgloss.NewStyle().
			Bold(true),

		Loading: lipgloss.NewStyle().
			Italic(true),

		SelectedIndicator: lipgloss.NewStyle().
			Bold(true),

		Modal: lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			Padding(1, 2).
			Background(adaptiveColor("#ffffff", "#000000")),

		ModalTitle: lipgloss.NewStyle().
			Bold(true),

		Flash: lipgloss.NewStyle().
			Italic(true).
			Foreground(adaptiveColor("#996600", "#ffcc00")), // Amber for visibility
	}
	for i, hex := range [...]string{"#3d3d3d", "#6b4b16", "#9a6818", "#d18a18", "#ffb000"} {
		result.RelationshipHeat[i] = lipgloss.NewStyle().Foreground(lipgloss.Color(hex))
	}
	return result
}

var (
	HighlightStyle = lipgloss.NewStyle().
		Foreground(lipgloss.Color("#000000")).
		Background(lipgloss.Color("#e8d44d")).
		Bold(true)
)

// CurrentMatchStyle tells the find match that n/N is on from the others.
var CurrentMatchStyle = HighlightStyle.Background(lipgloss.Color("#ff8c1a"))
