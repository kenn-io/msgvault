package operationhistory

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"time"

	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/operations"
)

const operationRunsDefaultLimit = 25

// Filter retains the five HTTP-owned semantic filters. The
// normalized store query expands a lane to kinds, but the cursor must still
// bind the exact public filter so a client cannot silently change its walk.
type Filter struct {
	Kind          operations.Kind
	Lane          operations.Lane
	State         operations.State
	StartedFrom   *time.Time
	StartedBefore *time.Time
}

type operationRunsQuery struct {
	Query  operations.Query
	filter Filter
	cursor *CursorBinding
}

func parseOperationRunsQuery(
	r *http.Request, codec Codec, archiveUID string,
) (operationRunsQuery, error) {
	values, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return operationRunsQuery{}, apiwire.NewParamError("query", "operation history query is malformed")
	}
	allowed := map[string]struct{}{
		"kind": {}, "lane": {}, "state": {}, "started_from": {}, "started_before": {},
		"limit": {}, "cursor": {},
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		if _, ok := allowed[key]; !ok {
			return operationRunsQuery{}, apiwire.NewParamError("query",
				fmt.Sprintf("unknown operation history query parameter %q", key))
		}
		if len(values[key]) != 1 {
			return operationRunsQuery{}, apiwire.NewParamError(key,
				fmt.Sprintf("query parameter %q must appear exactly once", key))
		}
	}

	filter := Filter{}
	if raw, present := operationSingleQueryValue(values, "kind"); present {
		filter.Kind = operations.Kind(raw)
		if err := filter.Kind.Validate(); err != nil {
			return operationRunsQuery{}, apiwire.EnumParamError("kind", raw, KindValues())
		}
	}
	if raw, present := operationSingleQueryValue(values, "lane"); present {
		filter.Lane = operations.Lane(raw)
		if err := filter.Lane.Validate(); err != nil {
			return operationRunsQuery{}, apiwire.EnumParamError("lane", raw, LaneValues())
		}
	}
	if raw, present := operationSingleQueryValue(values, "state"); present {
		filter.State = operations.State(raw)
		if err := filter.State.Validate(); err != nil {
			return operationRunsQuery{}, apiwire.EnumParamError("state", raw, StateValues())
		}
	}
	if err := filter.validate(); err != nil {
		return operationRunsQuery{}, apiwire.NewParamError("lane", err.Error())
	}
	if raw, present := operationSingleQueryValue(values, "started_from"); present {
		filter.StartedFrom, err = parseCanonicalOperationTime("started_from", raw)
		if err != nil {
			return operationRunsQuery{}, err
		}
	}
	if raw, present := operationSingleQueryValue(values, "started_before"); present {
		filter.StartedBefore, err = parseCanonicalOperationTime("started_before", raw)
		if err != nil {
			return operationRunsQuery{}, err
		}
	}
	if err := filter.validate(); err != nil {
		return operationRunsQuery{}, apiwire.NewParamError("started_before", err.Error())
	}

	limit := operationRunsDefaultLimit
	if raw, present := operationSingleQueryValue(values, "limit"); present {
		limit, err = strconv.Atoi(raw)
		if err != nil || limit < 1 || limit > 100 {
			return operationRunsQuery{}, apiwire.NewParamError("limit",
				"query parameter \"limit\" must be an integer between 1 and 100")
		}
	}

	query := operations.Query{
		Kinds:         operationFilterKinds(filter),
		States:        operationFilterStates(filter),
		StartedFrom:   cloneOperationTime(filter.StartedFrom),
		StartedBefore: cloneOperationTime(filter.StartedBefore),
		Limit:         limit,
	}
	var cursor *CursorBinding
	if raw, present := operationSingleQueryValue(values, "cursor"); present {
		if raw == "" {
			return operationRunsQuery{}, invalidOperationCursor(errors.New("cursor is empty"))
		}
		binding, decodeErr := codec.decodeCursor(r.Context(), raw, filter, archiveUID)
		if decodeErr != nil {
			return operationRunsQuery{}, decodeErr
		}
		cursor = &binding
		query.Position = &binding.Position
	}
	if err := query.Validate(); err != nil {
		if query.Position != nil {
			return operationRunsQuery{}, invalidOperationCursor(err)
		}
		return operationRunsQuery{}, apiwire.NewParamError("query", err.Error())
	}
	return operationRunsQuery{Query: query, filter: filter, cursor: cursor}, nil
}

func parseCanonicalOperationTime(name, raw string) (*time.Time, error) {
	parsed, err := time.Parse(time.RFC3339, raw)
	if err != nil || parsed.Location() != time.UTC || parsed.Format(time.RFC3339Nano) != raw {
		return nil, apiwire.NewParamError(name,
			fmt.Sprintf("query parameter %q must be canonical UTC RFC 3339", name))
	}
	return &parsed, nil
}

func cloneOperationTime(value *time.Time) *time.Time {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

func operationSingleQueryValue(values url.Values, name string) (string, bool) {
	raw, present := values[name]
	if !present {
		return "", false
	}
	return raw[0], true
}

func (filter Filter) validate() error {
	if filter.Kind != "" {
		if err := filter.Kind.Validate(); err != nil {
			return err
		}
	}
	if filter.Lane != "" {
		if err := filter.Lane.Validate(); err != nil {
			return err
		}
	}
	if filter.State != "" {
		if err := filter.State.Validate(); err != nil {
			return err
		}
	}
	if filter.Kind != "" && filter.Lane != "" && !operationKindUsesLane(filter.Kind, filter.Lane) {
		return fmt.Errorf("operation kind %q does not belong to lane %q", filter.Kind, filter.Lane)
	}
	if filter.StartedFrom != nil && (filter.StartedFrom.IsZero() || filter.StartedFrom.Location() != time.UTC) {
		return errors.New("operation history lower date bound must be normalized to UTC")
	}
	if filter.StartedBefore != nil && (filter.StartedBefore.IsZero() || filter.StartedBefore.Location() != time.UTC) {
		return errors.New("operation history upper date bound must be normalized to UTC")
	}
	if filter.StartedFrom != nil && filter.StartedBefore != nil && !filter.StartedFrom.Before(*filter.StartedBefore) {
		return errors.New("operation history lower date bound must precede upper date bound")
	}
	return nil
}

func (filter Filter) allows(kind operations.Kind) bool {
	if filter.Kind != "" && filter.Kind != kind {
		return false
	}
	return filter.Lane == "" || operationKindUsesLane(kind, filter.Lane)
}

func operationFilterFingerprint(filter Filter) string {
	canonical := fmt.Sprintf("kind=%s\nlane=%s\nstate=%s\nstarted_from=%s\nstarted_before=%s\n",
		filter.Kind, filter.Lane, filter.State,
		formatOperationFilterTime(filter.StartedFrom), formatOperationFilterTime(filter.StartedBefore))
	digest := sha256.Sum256([]byte(canonical))
	return hex.EncodeToString(digest[:])
}

func formatOperationFilterTime(value *time.Time) string {
	if value == nil {
		return ""
	}
	return value.Format(time.RFC3339Nano)
}

func operationFilterKinds(filter Filter) []operations.Kind {
	if filter.Kind != "" {
		return []operations.Kind{filter.Kind}
	}
	if filter.Lane == "" {
		return nil
	}
	kinds := make([]operations.Kind, 0)
	for _, definition := range operations.LaneRegistry() {
		if definition.Lane == filter.Lane {
			kinds = append(kinds, definition.Kind)
		}
	}
	slices.Sort(kinds)
	return kinds
}

func operationFilterStates(filter Filter) []operations.State {
	if filter.State == "" {
		return nil
	}
	return []operations.State{filter.State}
}

func operationKindUsesLane(kind operations.Kind, lane operations.Lane) bool {
	for _, definition := range operations.LaneRegistry() {
		if definition.Kind == kind {
			return definition.Lane == lane
		}
	}
	return false
}

func KindValues() []string {
	definitions := operations.LaneRegistry()
	values := make([]string, 0, len(definitions))
	for _, definition := range definitions {
		values = append(values, string(definition.Kind))
	}
	return values
}

func LaneValues() []string {
	values := []string{
		string(operations.LaneMessages),
		string(operations.LanePersonFacts),
		string(operations.LaneContacts),
		string(operations.LaneVisualAttachments),
	}
	slices.Sort(values)
	return values
}

func StateValues() []string {
	values := []string{
		string(operations.StateQueued),
		string(operations.StateRunning),
		string(operations.StateSucceeded),
		string(operations.StatePartial),
		string(operations.StatePaused),
		string(operations.StateFailed),
		string(operations.StateCancelled),
	}
	slices.Sort(values)
	return values
}
