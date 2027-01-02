// Package operationhistory handles archive-bound run references, pagination and public projections.
package operationhistory

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/operations"
	"go.kenn.io/msgvault/internal/store/operationlog"
)

type OperationPublicCounter struct {
	Name  operations.CounterName `json:"name" enum:"added,attempted,books,created,failed,identity_rejected,item_errors,processed,projected_writes,removed,requested,skipped,started,succeeded,suppressed,truncated,updated"`
	Unit  operations.CounterUnit `json:"unit" enum:"attachments,books,contacts,messages,people,writes"`
	Value int64                  `json:"value"`
}

type OperationRunSummary struct {
	AccountID  int64                            `json:"account_id,omitzero"`
	Connection string                           `json:"connection,omitempty"`
	ID         string                           `json:"id"`
	Kind       operations.Kind                  `json:"kind" enum:"carddav_sync,message_embedding,person_embedding,person_enrichment,person_sweep,source_sync,visual_embedding"`
	Lane       operations.Lane                  `json:"lane" enum:"contacts,messages,person_facts,visual_attachments"`
	State      operations.State                 `json:"state" enum:"cancelled,failed,partial,paused,queued,running,succeeded"`
	Trigger    *operations.Trigger              `json:"trigger,omitzero" nullable:"false" enum:"manual,scheduled"`
	StartedAt  time.Time                        `json:"started_at"`
	FinishedAt *time.Time                       `json:"finished_at,omitempty"`
	Counters   []OperationPublicCounter         `json:"counters"`
	Error      *operations.OperationPublicError `json:"error,omitzero" nullable:"false"`
}

type OperationUnavailableKind struct {
	Kind            operations.Kind `json:"kind" enum:"carddav_sync,message_embedding,person_embedding,person_enrichment,person_sweep,source_sync,visual_embedding"`
	Lane            operations.Lane `json:"lane" enum:"contacts,messages,person_facts,visual_attachments"`
	UnavailableCode string          `json:"unavailable_code"`
}

type OperationRunsResponse struct {
	Runs               []OperationRunSummary      `json:"runs"`
	NextCursor         string                     `json:"next_cursor,omitempty"`
	MembershipRevision int64                      `json:"membership_revision" minimum:"0"`
	UnavailableKinds   []OperationUnavailableKind `json:"unavailable_kinds"`
}

func ListRuns(w http.ResponseWriter, r *http.Request, reader operations.HistoryReader, codec Codec, archiveUID string) {
	parsed, err := parseOperationRunsQuery(r, codec, archiveUID)
	if err != nil {
		if errors.Is(err, errInvalidOperationCursor) {
			apiwire.WriteError(w, http.StatusBadRequest, "invalid_cursor", "Operation history cursor is invalid")
			return
		}
		apiwire.RejectBadParam(w, err)
		return
	}
	snapshot, err := reader.ListRuns(r.Context(), parsed.Query)
	if err != nil {
		WriteReaderError(w, err)
		return
	}
	if err := validateOperationHistorySnapshot(snapshot, parsed.Query, parsed.filter); err != nil {
		apiwire.WriteError(w, http.StatusInternalServerError, "operation_history_failed",
			"Operation history could not be read")
		return
	}
	if parsed.cursor != nil && !operationCursorMatchesSnapshot(*parsed.cursor, snapshot) {
		apiwire.WriteError(w, http.StatusConflict, "operation_history_conflict",
			"Operation history changed while it was being read")
		return
	}
	if parsed.filter.Kind != "" && slices.Contains(snapshot.UnavailableKinds, parsed.filter.Kind) {
		WriteUnavailable(w)
		return
	}
	runs := snapshot.Runs
	if snapshot.Position != nil {
		runs = runs[:parsed.Query.Limit]
	}
	response := OperationRunsResponse{
		Runs:               make([]OperationRunSummary, 0, len(runs)),
		MembershipRevision: snapshot.MembershipRevision,
		UnavailableKinds:   unavailableOperationKinds(snapshot.UnavailableKinds),
	}
	for _, run := range runs {
		summary, projectErr := RunSummary(r.Context(), codec, run, archiveUID)
		if projectErr != nil {
			apiwire.WriteError(w, http.StatusInternalServerError, "operation_history_failed",
				"Operation history could not be read")
			return
		}
		response.Runs = append(response.Runs, summary)
	}
	if snapshot.Position != nil {
		response.NextCursor, err = codec.EncodeCursor(r.Context(), CursorBinding{
			Position:           *snapshot.Position,
			MembershipRevision: snapshot.MembershipRevision,
			AvailableKinds:     snapshot.AvailableKinds,
			UnavailableKinds:   snapshot.UnavailableKinds,
		}, parsed.filter, archiveUID)
		if err != nil {
			apiwire.WriteError(w, http.StatusInternalServerError, "operation_history_failed",
				"Operation history could not be read")
			return
		}
	}
	apiwire.WriteJSON(w, http.StatusOK, response)
}

func validateOperationHistorySnapshot(
	snapshot operations.HistorySnapshot, query operations.Query, filter Filter,
) error {
	if snapshot.MembershipRevision < 0 {
		return errors.New("operation history membership revision is negative")
	}
	if err := validateOperationCursorKinds(snapshot.AvailableKinds); err != nil {
		return fmt.Errorf("validate available operation history kinds: %w", err)
	}
	if err := validateOperationCursorKinds(snapshot.UnavailableKinds); err != nil {
		return fmt.Errorf("validate unavailable operation history kinds: %w", err)
	}
	for _, kind := range snapshot.AvailableKinds {
		if slices.Contains(snapshot.UnavailableKinds, kind) || !filter.allows(kind) {
			return errors.New("operation history availability set is inconsistent")
		}
	}
	for _, kind := range snapshot.UnavailableKinds {
		if !filter.allows(kind) {
			return errors.New("operation history unavailable set is outside the filter")
		}
	}
	if len(snapshot.Runs) > query.Limit+1 {
		return errors.New("operation history returned too many runs")
	}
	for _, run := range snapshot.Runs {
		if err := run.Validate(); err != nil || !slices.Contains(snapshot.AvailableKinds, run.ID.Kind()) {
			return errors.New("operation history returned an invalid or unavailable run")
		}
	}
	if snapshot.Position == nil {
		if len(snapshot.Runs) > query.Limit {
			return errors.New("operation history continuation position is missing")
		}
		return nil
	}
	if len(snapshot.Runs) != query.Limit+1 {
		return errors.New("operation history continuation was not proven")
	}
	want := operations.Position{
		StartedAt: snapshot.Runs[query.Limit-1].StartedAt,
		ID:        snapshot.Runs[query.Limit-1].ID,
	}
	if *snapshot.Position != want {
		return errors.New("operation history continuation position is inconsistent")
	}
	return nil
}

func operationCursorMatchesSnapshot(cursor CursorBinding, snapshot operations.HistorySnapshot) bool {
	return cursor.MembershipRevision == snapshot.MembershipRevision &&
		slices.Equal(cursor.AvailableKinds, snapshot.AvailableKinds) &&
		slices.Equal(cursor.UnavailableKinds, snapshot.UnavailableKinds)
}

func WriteReaderError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, operationlog.ErrOperationHistoryUnavailable):
		WriteUnavailable(w)
	default:
		apiwire.WriteError(w, http.StatusInternalServerError, "operation_history_failed",
			"Operation history could not be read")
	}
}

func WriteUnavailable(w http.ResponseWriter) {
	apiwire.WriteError(w, http.StatusServiceUnavailable, "operation_history_unavailable",
		"Operation history is unavailable")
}

func RunSummary(
	ctx context.Context, codec Codec, run operations.Run, archiveUID string,
) (OperationRunSummary, error) {
	if err := run.Validate(); err != nil {
		return OperationRunSummary{}, fmt.Errorf("project operation run: %w", err)
	}
	ref, err := codec.EncodeRunReference(ctx, run.ID, archiveUID)
	if err != nil {
		return OperationRunSummary{}, err
	}
	summary := OperationRunSummary{
		ID: ref, AccountID: run.AccountID, Connection: run.Connection, Kind: run.ID.Kind(), Lane: run.Lane, State: run.State,
		Trigger: run.Trigger, StartedAt: run.StartedAt, FinishedAt: run.FinishedAt,
		Counters: make([]OperationPublicCounter, 0, len(run.Counters)),
	}
	for _, counter := range run.Counters {
		summary.Counters = append(summary.Counters, OperationPublicCounter{
			Name: counter.Name, Unit: counter.Unit, Value: counter.Value,
		})
	}
	if run.Error != nil {
		summary.Error = &operations.OperationPublicError{Code: run.Error.Code, Message: run.Error.Message}
	}
	return summary, nil
}

func unavailableOperationKinds(kinds []operations.Kind) []OperationUnavailableKind {
	result := make([]OperationUnavailableKind, 0, len(kinds))
	for _, kind := range kinds {
		for _, definition := range operations.LaneRegistry() {
			if definition.Kind != kind {
				continue
			}
			result = append(result, OperationUnavailableKind{
				Kind: kind, Lane: definition.Lane,
				UnavailableCode: string(kind) + "_history_unavailable",
			})
			break
		}
	}
	return result
}
