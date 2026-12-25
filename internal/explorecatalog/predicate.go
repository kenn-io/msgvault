package explorecatalog

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// Explore filter dimensions accepted by the analytical server contract.
const (
	FilterInboxState        = "inbox_state"
	FilterReadState         = "read_state"
	FilterAccount           = "account"
	FilterSource            = "source"
	FilterConversationScope = "conversation_scope"
	FilterIdentity          = "identity"
	FilterParticipant       = "participant"
	FilterDomain            = "domain"
	FilterMailingList       = "mailing_list"
	FilterMessageType       = "message_type"
	FilterKind              = "kind"
	FilterAfter             = "after"
	FilterBefore            = "before"
	FilterDeletion          = "deletion"
)

var filterDimensions = [...]string{
	FilterInboxState, FilterReadState,
	FilterSource, FilterConversationScope,
	FilterIdentity,
	FilterParticipant,
	FilterDomain,
	FilterMailingList,
	FilterAccount,
	FilterMessageType,
	FilterKind,
	FilterAfter,
	FilterBefore,
	FilterDeletion,
}

// ScopeValue retains the caller's exact selector for the per-value counts.
type ScopeValue struct {
	Value    string
	ID       int64
	IsSource bool
}

func ParseConversationScope(values []string) ([]ScopeValue, error) {
	scope := make([]ScopeValue, 0, len(values))
	for _, value := range values {
		kind, raw, _ := strings.Cut(strings.TrimSpace(value), ":")
		id, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || id < 1 || (kind != "source" && kind != "conversation") {
			return nil, errors.New("conversation_scope requires source:<id> or conversation:<id> with a positive integer ID")
		}
		scope = append(scope, ScopeValue{Value: value, ID: id, IsSource: kind == "source"})
	}
	return scope, nil
}

// Explore search modes accepted by the analytical server contract.
const (
	SearchModeFullText = "full_text"
	SearchModeSemantic = "semantic"
	SearchModeHybrid   = "hybrid"
)

var searchModes = [...]string{SearchModeFullText, SearchModeSemantic, SearchModeHybrid}

// Explore presentations accepted by the analytical server contract.
const (
	PresentationTable    = "table"
	PresentationTimeline = "timeline"
	PresentationFiles    = "files"
	// PresentationConversations lists each entry as a conversation card
	// (who, what was said last, where) beside the reader.
	PresentationConversations = "conversations"
)

var presentations = [...]string{PresentationTable, PresentationTimeline, PresentationFiles, PresentationConversations}

// Entry sort accepted by the analytical server contract. Entries sort by
// occurrence time, newest first by default or oldest first.
const (
	EntrySortField         = "occurred_at"
	EntrySortDirectionDesc = "desc"
	EntrySortDirectionAsc  = "asc"
)

var entrySortDirections = [...]string{EntrySortDirectionDesc, EntrySortDirectionAsc}

// EntrySortDirections returns every entry sort direction accepted by the
// analytical server contract. The returned slice cannot mutate the catalog.
func EntrySortDirections() []string {
	return append([]string(nil), entrySortDirections[:]...)
}

// IsEntrySort reports whether field and direction name a supported entry sort.
func IsEntrySort(field, direction string) bool {
	return field == EntrySortField && slices.Contains(entrySortDirections[:], direction)
}

// FilterDimensions returns every filter dimension accepted by the analytical
// server contract. The returned slice cannot mutate the catalog.
func FilterDimensions() []string {
	return append([]string(nil), filterDimensions[:]...)
}

// IsFilterDimension reports whether value is a canonical server filter
// dimension.
func IsFilterDimension(value string) bool {
	return slices.Contains(filterDimensions[:], value)
}

// SearchModes returns every search mode accepted by the analytical server
// contract. The returned slice cannot mutate the catalog.
func SearchModes() []string {
	return append([]string(nil), searchModes[:]...)
}

// IsSearchMode reports whether value is a canonical server search mode.
func IsSearchMode(value string) bool {
	return slices.Contains(searchModes[:], value)
}

// Presentations returns every presentation accepted by the analytical server
// contract. The returned slice cannot mutate the catalog.
func Presentations() []string {
	return append([]string(nil), presentations[:]...)
}

// IsPresentation reports whether value is a canonical server presentation.
func IsPresentation(value string) bool {
	return slices.Contains(presentations[:], value)
}

// ValidateMailboxStates enforces the provider-state vocabulary shared by
// Explore and persisted Saved Views. Other dimensions validate elsewhere.
func ValidateMailboxStates(dimension string, values []string) error {
	var allowed []string
	switch dimension {
	case FilterInboxState:
		allowed = []string{"inbox", "outside", "unknown"}
	case FilterReadState:
		allowed = []string{"unread", "read", "unknown"}
	default:
		return nil
	}
	for _, v := range values {
		if !slices.Contains(allowed, v) {
			return fmt.Errorf("invalid %s value %q", dimension, v)
		}
	}
	return nil
}
