package api

import (
	"context"
	"errors"
	"net/http"
	"slices"

	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/api/operationhistory"
	"go.kenn.io/msgvault/internal/operations"
	"go.kenn.io/msgvault/internal/personenrichment"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/operationlog"
)

const operationPersonEnrichmentJob = "person-enrichment"

// OperationErrorResponse is the closed public error envelope for Operations
// routes. Keep this separate from the legacy ErrorResponse: unrelated routes
// retain their existing open response contract while Operations clients can
// reject fields that were never approved for publication.
type OperationErrorResponse struct {
	Error   string `json:"error"`
	Message string `json:"message,omitempty"`
}

type OperationRunDetail struct {
	operationhistory.OperationRunSummary

	RelatedStatus    *operations.RelatedStatusID `json:"related_status,omitzero" nullable:"false" enum:"listSourceStatus,getVisualAttachmentStatus,getCardDAVStatus"`
	SupportedActions []operations.ActionID       `json:"supported_actions" enum:"carddav_sync,visual_build,visual_resume" nullable:"false"`
}

type OperationLaneStatus struct {
	Kind                operations.Kind                       `json:"kind" enum:"carddav_sync,message_embedding,person_embedding,person_enrichment,person_sweep,source_sync,visual_embedding"`
	Lane                operations.Lane                       `json:"lane" enum:"contacts,messages,person_facts,visual_attachments"`
	Configured          bool                                  `json:"configured"`
	HistoryAvailability operations.HistoryAvailability        `json:"history_availability" enum:"available,unavailable"`
	UnavailableCode     string                                `json:"unavailable_code,omitempty"`
	Active              *operationhistory.OperationRunSummary `json:"active,omitzero" nullable:"false"`
	Latest              *operationhistory.OperationRunSummary `json:"latest,omitzero" nullable:"false"`
	LatestSuccessful    *operationhistory.OperationRunSummary `json:"latest_successful,omitzero" nullable:"false"`
	RelatedStatus       *operations.RelatedStatusID           `json:"related_status,omitzero" nullable:"false" enum:"listSourceStatus,getVisualAttachmentStatus,getCardDAVStatus"`
	SupportedActions    []operations.ActionID                 `json:"supported_actions" enum:"carddav_sync,visual_build,visual_resume"`
}

type OperationStatusResponse struct {
	Lanes []OperationLaneStatus `json:"lanes"`
}

func (s *Server) handleOperationRuns(w http.ResponseWriter, r *http.Request) {
	if s.operationHistoryReader == nil {
		operationhistory.WriteUnavailable(w)
		return
	}
	archiveUID, ok := s.operationHistoryArchiveUID(w, r)
	if !ok {
		return
	}
	codec, ok := s.operationHistoryTokenCodec(w)
	if !ok {
		return
	}
	operationhistory.ListRuns(w, r, s.operationHistoryReader, codec, archiveUID)
}

func (s *Server) handleOperationStatus(w http.ResponseWriter, r *http.Request) {
	visualConfigured, visualActions := s.operationVisualAdvertisement(r.Context())
	response := OperationStatusResponse{
		Lanes: make([]OperationLaneStatus, 0, len(operations.LaneRegistry())),
	}
	for _, definition := range operations.LaneRegistry() {
		lane := OperationLaneStatus{
			Kind: definition.Kind, Lane: definition.Lane,
			Configured:          s.operationLaneConfigured(r.Context(), definition.Kind, visualConfigured),
			HistoryAvailability: operations.HistoryAvailable,
			RelatedStatus:       operationRelatedStatus(definition.Kind),
		}
		s.projectOperationLaneHistory(r.Context(), &lane)
		lane.SupportedActions = operationSupportedActions(
			definition.Kind, lane.Configured, lane.HistoryAvailability, lane.Active != nil, visualActions)
		response.Lanes = append(response.Lanes, lane)
	}
	apiwire.WriteJSON(w, http.StatusOK, response)
}

func (s *Server) projectOperationLaneHistory(ctx context.Context, lane *OperationLaneStatus) {
	if s.operationHistoryReader == nil {
		degradeOperationLaneHistory(lane)
		return
	}
	status, err := s.operationHistoryReader.LaneStatus(ctx, lane.Kind)
	if err != nil || status.Validate() != nil {
		degradeOperationLaneHistory(lane)
		return
	}
	lane.HistoryAvailability = status.HistoryAvailability
	lane.UnavailableCode = status.UnavailableCode
	if status.Active == nil && status.Latest == nil && status.LatestSuccessful == nil {
		return
	}
	identifier, ok := s.store.(ArchiveIdentifier)
	if !ok {
		degradeOperationLaneHistory(lane)
		return
	}
	archiveUID, err := identifier.ArchiveUIDContext(ctx)
	if err != nil || operationhistory.ValidateArchiveUID(archiveUID) != nil {
		degradeOperationLaneHistory(lane)
		return
	}
	if s.operationKeyring == nil {
		degradeOperationLaneHistory(lane)
		return
	}
	codec := operationhistory.NewCodec(s.operationKeyring)
	lane.Active, err = operationRunSummaryPointer(ctx, codec, status.Active, archiveUID)
	if err == nil {
		lane.Latest, err = operationRunSummaryPointer(ctx, codec, status.Latest, archiveUID)
		if err == nil && status.Active != nil && status.Latest != nil && status.Active.ID == status.Latest.ID {
			lane.Latest.ID = lane.Active.ID
		}
	}
	if err == nil {
		lane.LatestSuccessful, err = operationRunSummaryPointer(ctx, codec, status.LatestSuccessful, archiveUID)
		if err == nil && status.LatestSuccessful != nil {
			switch {
			case status.Active != nil && status.LatestSuccessful.ID == status.Active.ID:
				lane.LatestSuccessful.ID = lane.Active.ID
			case status.Latest != nil && status.LatestSuccessful.ID == status.Latest.ID:
				lane.LatestSuccessful.ID = lane.Latest.ID
			}
		}
	}
	if err != nil {
		degradeOperationLaneHistory(lane)
	}
}

func operationRunSummaryPointer(
	ctx context.Context, codec operationhistory.Codec, run *operations.Run, archiveUID string,
) (*operationhistory.OperationRunSummary, error) {
	if run == nil {
		return nil, nil //nolint:nilnil // An absent lane run is a valid optional projection.
	}
	summary, err := operationhistory.RunSummary(ctx, codec, *run, archiveUID)
	if err != nil {
		return nil, err
	}
	return &summary, nil
}

func degradeOperationLaneHistory(lane *OperationLaneStatus) {
	lane.HistoryAvailability = operations.HistoryUnavailable
	lane.UnavailableCode = string(lane.Kind) + "_history_unavailable"
	lane.Active = nil
	lane.Latest = nil
	lane.LatestSuccessful = nil
}

type operationSourceLister interface {
	ListSourcesContext(ctx context.Context, account string) ([]*store.Source, error)
}

func (s *Server) operationLaneConfigured(
	ctx context.Context, kind operations.Kind, visualConfigured bool,
) bool {
	if s.cfg == nil {
		return false
	}
	switch _, _, cfg := s.vectorComponents(); kind {
	case operations.KindCardDAVSync:
		if s.cardDAV == nil {
			return false
		}
		connections, err := s.cardDAV.Connections(ctx)
		if err != nil {
			return false
		}
		return slices.ContainsFunc(connections.Connections, func(connection CardDAVConnectionResponse) bool {
			status := connection.Status
			return status.Enabled && status.Configured && status.Available && status.CredentialConfigured
		})
	case operations.KindMessageEmbedding:
		return cfg.Enabled
	case operations.KindPersonEmbedding:
		return cfg.Enabled && cfg.People.Enabled
	case operations.KindPersonEnrichment:
		if !s.cfg.People.Enrichment.Enabled || s.scheduler == nil ||
			!s.scheduler.IsJobScheduled(operationPersonEnrichmentJob) {
			return false
		}
		return slices.ContainsFunc(s.cfg.People.Enrichment.Providers, func(provider personenrichment.ProviderConfig) bool {
			return provider.Enabled
		})
	case operations.KindPersonSweep:
		return s.cfg.People.Sweep.Enabled
	case operations.KindSourceSync:
		sources, ok := s.store.(operationSourceLister)
		if !ok {
			return false
		}
		rows, err := sources.ListSourcesContext(ctx, "")
		return err == nil && len(rows) > 0
	case operations.KindVisualEmbedding:
		return visualConfigured
	default:
		return false
	}
}

func (s *Server) operationVisualAdvertisement(ctx context.Context) (bool, []operations.ActionID) {
	s.vectorMu.RLock()
	build, run, statusFn := s.visualBuild, s.visualRun, s.visualStatus
	s.vectorMu.RUnlock()
	if statusFn == nil {
		return false, []operations.ActionID{}
	}
	status, err := statusFn(ctx, false)
	if err != nil {
		return true, []operations.ActionID{}
	}
	switch status.Generation.State {
	case store.VisualGenerationBuilding:
		if status.Generation.Consented && run != nil {
			return true, []operations.ActionID{operations.ActionVisualResume}
		}
		if !status.Generation.Consented && build != nil {
			return true, []operations.ActionID{operations.ActionVisualBuild}
		}
	case store.VisualGenerationActive:
		if !status.Generation.Consented && build != nil {
			return true, []operations.ActionID{operations.ActionVisualBuild}
		}
		complete := status.ReconciliationComplete && status.JournalLag == 0 && status.Stale == 0 &&
			status.Converged == status.ConvergenceTotal
		if !complete && run != nil {
			return true, []operations.ActionID{operations.ActionVisualResume}
		}
	case store.VisualGenerationRetired:
		// Retired generations advertise no action until a new build is configured.
	}
	return true, []operations.ActionID{}
}

func operationRelatedStatus(kind operations.Kind) *operations.RelatedStatusID {
	var related operations.RelatedStatusID
	switch kind {
	case operations.KindCardDAVSync:
		related = operations.RelatedStatusCardDAV
	case operations.KindSourceSync:
		related = operations.RelatedStatusSource
	case operations.KindVisualEmbedding:
		related = operations.RelatedStatusVisual
	default:
		return nil
	}
	return &related
}

func operationSupportedActions(
	kind operations.Kind,
	configured bool,
	historyAvailability operations.HistoryAvailability,
	hasActive bool,
	visualActions []operations.ActionID,
) []operations.ActionID {
	actions := make([]operations.ActionID, 0)
	switch kind {
	case operations.KindCardDAVSync:
		if configured && historyAvailability == operations.HistoryAvailable && !hasActive {
			actions = append(actions, operations.ActionCardDAVSync)
		}
	case operations.KindVisualEmbedding:
		if historyAvailability == operations.HistoryAvailable && !hasActive {
			actions = append(actions, visualActions...)
		}
	default:
		// The closed operation registry exposes no direct action for this kind.
	}
	return actions
}

func (s *Server) handleOperationRunDetail(w http.ResponseWriter, r *http.Request) {
	if s.operationHistoryReader == nil {
		operationhistory.WriteUnavailable(w)
		return
	}
	archiveUID, ok := s.operationHistoryArchiveUID(w, r)
	if !ok {
		return
	}
	codec, ok := s.operationHistoryTokenCodec(w)
	if !ok {
		return
	}
	id, err := codec.DecodeRunReference(r.Context(), r.PathValue("id"), archiveUID)
	if err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_operation_run_id",
			"Operation run ID is invalid")
		return
	}
	run, err := s.operationHistoryReader.GetRun(r.Context(), id)
	if err != nil {
		switch {
		case errors.Is(err, operationlog.ErrOperationRunNotFound):
			apiwire.WriteError(w, http.StatusNotFound, "operation_run_not_found", "Operation run was not found")
		case errors.Is(err, operationlog.ErrOperationHistoryUnavailable):
			operationhistory.WriteUnavailable(w)
		default:
			operationhistory.WriteReaderError(w, err)
		}
		return
	}
	summary, err := operationhistory.RunSummary(r.Context(), codec, run, archiveUID)
	if err != nil {
		apiwire.WriteError(w, http.StatusInternalServerError, "operation_history_failed",
			"Operation history could not be read")
		return
	}
	summary.ID = r.PathValue("id")
	detail := OperationRunDetail{
		OperationRunSummary: summary,
		RelatedStatus:       operationRelatedStatus(run.ID.Kind()),
	}
	configured := false
	historyAvailability := operations.HistoryUnavailable
	hasActive := false
	visualActions := make([]operations.ActionID, 0)
	switch run.ID.Kind() {
	case operations.KindCardDAVSync, operations.KindVisualEmbedding:
		status, statusErr := s.operationHistoryReader.LaneStatus(r.Context(), run.ID.Kind())
		if statusErr == nil && status.Validate() == nil {
			historyAvailability = status.HistoryAvailability
			hasActive = status.Active != nil
		}
		if run.ID.Kind() == operations.KindVisualEmbedding {
			configured, visualActions = s.operationVisualAdvertisement(r.Context())
		} else {
			configured = s.operationLaneConfigured(r.Context(), run.ID.Kind(), false)
		}
	default:
		// The remaining kinds have no direct action inputs.
	}
	detail.SupportedActions = operationSupportedActions(
		run.ID.Kind(), configured, historyAvailability, hasActive, visualActions)
	apiwire.WriteJSON(w, http.StatusOK, detail)
}

func (s *Server) operationHistoryTokenCodec(w http.ResponseWriter) (operationhistory.Codec, bool) {
	if s.operationKeyring == nil {
		operationhistory.WriteUnavailable(w)
		return operationhistory.Codec{}, false
	}
	return operationhistory.NewCodec(s.operationKeyring), true
}

// operationKeyring returns the keys that sign history page tokens. An embedded
// server passes the archive itself; the daemon passes an adapter that has them.
func operationKeyring(archive MessageStore) operationhistory.Keyring {
	switch archive := archive.(type) {
	case operationhistory.Keyring:
		return archive
	case *store.Store:
		if archive != nil {
			return operationlog.New(archive)
		}
	}
	return nil
}

func (s *Server) operationHistoryArchiveUID(w http.ResponseWriter, r *http.Request) (string, bool) {
	identifier, ok := s.store.(ArchiveIdentifier)
	if !ok {
		operationhistory.WriteUnavailable(w)
		return "", false
	}
	archiveUID, err := identifier.ArchiveUIDContext(r.Context())
	if err != nil || operationhistory.ValidateArchiveUID(archiveUID) != nil {
		operationhistory.WriteUnavailable(w)
		return "", false
	}
	return archiveUID, true
}
