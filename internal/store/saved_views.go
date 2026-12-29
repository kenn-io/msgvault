package store

import (
	"encoding/json/jsontext"
	"errors"
	"time"
)

const CurrentSavedViewSchemaVersion = 3

var (
	ErrSavedViewNotFound                 = errors.New("saved view not found")
	ErrSavedViewNameConflict             = errors.New("saved view name already exists")
	ErrSavedViewRevisionConflict         = errors.New("saved view revision conflict")
	ErrSavedViewInvalidState             = errors.New("invalid saved view canonical state")
	ErrSavedViewUnsupportedSchemaVersion = errors.New("unsupported saved view schema version")
)

// SavedViewStateEnvelope is the canonical analytical definition.
// Every nested definition is closed and typed so result rows, bulk selection,
// and other transient workspace state cannot hide below an allowed field.
type SavedViewStateEnvelope struct {
	Query           string            `json:"query,omitempty"`
	SearchMode      string            `json:"search_mode,omitempty"`
	Filters         []SavedViewFilter `json:"filters,omitempty"`
	Grouping        []string          `json:"grouping,omitempty"`
	Presentation    string            `json:"presentation,omitempty"`
	Sort            []SavedViewSort   `json:"sort,omitempty"`
	Columns         []string          `json:"columns,omitempty"`
	InspectorPinned *bool             `json:"inspector_pinned,omitzero" nullable:"false"`
}

// SavedViewFilter is a normalized version-1 analytical predicate. Values are
// strings deliberately: exact numeric identifiers remain lossless in both Go
// and JavaScript clients, including values above JavaScript's safe integer
// range.
type SavedViewFilter struct {
	Field    string   `json:"field"`
	Operator string   `json:"operator"`
	Values   []string `json:"values" doc:"Exact filter values; numeric identifiers use decimal strings"`
}

type SavedViewSort struct {
	Field     string `json:"field"`
	Direction string `json:"direction"`
}

type SavedView struct {
	// IncompatibilityReason is supplied by the daemon, not persisted in the store.
	IncompatibilityReason string         `json:"incompatibility_reason,omitempty"`
	ID                    int64          `json:"id"`
	Name                  string         `json:"name"`
	Description           *string        `json:"description,omitzero" nullable:"false"`
	CanonicalState        jsontext.Value `json:"canonical_state"`
	SchemaVersion         int            `json:"schema_version"`
	Revision              int64          `json:"revision"`
	CreatedAt             time.Time      `json:"created_at"`
	UpdatedAt             time.Time      `json:"updated_at"`
}

type SavedViewInput struct {
	Name           string
	Description    *string
	CanonicalState jsontext.Value
	SchemaVersion  int
}
