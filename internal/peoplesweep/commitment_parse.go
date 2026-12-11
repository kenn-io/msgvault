package peoplesweep

import (
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	CommitmentOwedBy = "owed_by"
	CommitmentOwedTo = "owed_to"

	// CommitmentQuoteMask marks original rune positions omitted from the source.
	CommitmentQuoteMask = '\x00'
)

// CommitmentSource is a scoped, participant-verified message. Start is an
// original-body rune coordinate, never an offset in a generated excerpt.
type CommitmentSource struct {
	RecordedTime  time.Time `json:"-"`
	ID            string    `json:"id"`
	MessageID     int64     `json:"-"`
	Direction     string    `json:"direction"`
	Text          string    `json:"text"`
	Start         int64     `json:"start"`
	EventTime     time.Time `json:"event_time"`
	ContentSHA256 string    `json:"-"`
}

type CommitmentWindow struct {
	PersonID          int64              `json:"-"`
	Sources           []CommitmentSource `json:"sources"`
	Now               time.Time          `json:"now"`
	Timezone          string             `json:"timezone"`
	BackfillMessageID int64              `json:"-"`
	SnapshotSequence  int64              `json:"-"`
	ThroughSequence   int64              `json:"-"`
	SourceDateRange   string             `json:"-"`
	Window            time.Duration      `json:"-"`
	MaxBytes          int                `json:"-"`
	FrontierVersion   int64              `json:"-"`
}

type CommitmentPromise struct {
	SourceID  string  `json:"source_id"`
	Direction string  `json:"direction"`
	Quote     string  `json:"quote"`
	Start     int64   `json:"start"`
	End       int64   `json:"end"`
	Summary   string  `json:"summary"`
	DueOn     *string `json:"due_on"`
	DuePhrase *string `json:"due_phrase"`
	TargetKey string  `json:"-"`
}

type ParsedCommitments struct {
	Promises []CommitmentPromise `json:"promises"`
}

// ParseCommitments admits the entire bounded output or none of it. Provider
// direction and quote locators are verified against the scoped sources, and
// due_on is kept only when the exact ISO date appears in the quote.
func ParseCommitments(output jsontext.Value, window CommitmentWindow) (ParsedCommitments, error) {
	invalid := func() (ParsedCommitments, error) {
		return ParsedCommitments{}, errors.New("commitment output does not match scoped evidence")
	}
	if window.PersonID <= 0 || window.Now.IsZero() {
		return invalid()
	}
	if _, err := time.LoadLocation(window.Timezone); err != nil || validateProgramOutput(output, commitmentSchema, "commitment") != nil {
		return invalid()
	}
	var parsed ParsedCommitments
	if err := decodeSingleJSON(output, &parsed); err != nil {
		return invalid()
	}
	sources := make(map[string]CommitmentSource, len(window.Sources))
	for _, source := range window.Sources {
		if _, exists := sources[source.ID]; exists || source.ID == "" || source.MessageID <= 0 ||
			(source.Direction != CommitmentOwedBy && source.Direction != CommitmentOwedTo) {
			return invalid()
		}
		sources[source.ID] = source
	}
	seen := make(map[string]bool)
	accepted := parsed.Promises[:0]
	for i := range parsed.Promises {
		promise := &parsed.Promises[i]
		source, ok := sources[promise.SourceID]
		if !ok || promise.Direction != source.Direction ||
			!source.MatchesQuote(promise.Quote, promise.Start, promise.End) ||
			strings.TrimSpace(promise.Summary) == "" {
			return invalid()
		}
		promise.Summary = strings.TrimSpace(promise.Summary)
		if promise.DuePhrase != nil {
			trimmed := strings.TrimSpace(*promise.DuePhrase)
			if trimmed == "" || !strings.Contains(promise.Quote, trimmed) {
				promise.DuePhrase = nil
			} else {
				promise.DuePhrase = &trimmed
			}
		}
		if promise.DueOn != nil {
			due, err := time.Parse(time.DateOnly, *promise.DueOn)
			if err != nil || due.Format(time.DateOnly) != *promise.DueOn {
				return invalid()
			}
			if !strings.Contains(promise.Quote, *promise.DueOn) {
				promise.DueOn = nil
			}
		}
		promise.TargetKey = CommitmentTargetKey(source.MessageID, source.Direction)
		if !seen[promise.TargetKey] {
			seen[promise.TargetKey] = true
			accepted = append(accepted, *promise)
		}
	}
	parsed.Promises = accepted
	return parsed, nil
}

// CommitmentTargetKey keys a promise by message and direction so quote-span
// shifts on rescans and person merges/splits preserve owner decisions without
// creating duplicate rows.
func CommitmentTargetKey(messageID int64, direction string) string {
	return fmt.Sprintf("m%d:%s", messageID, direction)
}

// MatchesQuote verifies an exact authored quote at its original-body rune offsets.
func (source CommitmentSource) MatchesQuote(quote string, start, end int64) bool {
	runes := []rune(source.Text)
	a, b := start-source.Start, end-source.Start
	return strings.TrimSpace(quote) != "" &&
		!strings.ContainsRune(quote, CommitmentQuoteMask) &&
		utf8.RuneCountInString(quote) <= 2000 &&
		a >= 0 && b > a && b <= int64(len(runes)) &&
		string(runes[a:b]) == quote
}
