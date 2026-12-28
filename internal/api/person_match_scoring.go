package api

import (
	"context"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/personmatch"
	"go.kenn.io/msgvault/internal/personmatchworker"
	"go.kenn.io/msgvault/internal/store"
)

const apiPersonMatchConsentActor = "local_operator"

var errIdentityScoringGateBusy = errors.New("archive is busy or shutting down")

type PersonMatchScoringStatus struct {
	DataFields            string                  `json:"data_fields"`
	Enabled               bool                    `json:"enabled"`
	ModelID               string                  `json:"model_id"`
	MinimumProbability    float64                 `json:"minimum_probability"`
	BatchSize             int                     `json:"batch_size"`
	Disclosure            *personmatch.Disclosure `json:"disclosure,omitempty"`
	DisclosureFingerprint string                  `json:"disclosure_fingerprint,omitempty"`
	CredentialAvailable   bool                    `json:"credential_available"`
	ConsentActive         bool                    `json:"consent_active"`
	Ready                 bool                    `json:"ready"`
	Blocker               string                  `json:"blocker,omitempty"`
}

type PersonMatchConsentDecisionRequest struct {
	DisclosureFingerprint string `json:"disclosure_fingerprint"`
}

type PersonMatchConsentDecisionResponse struct {
	DisclosureFingerprint string `json:"disclosure_fingerprint"`
	ConsentActive         bool   `json:"consent_active"`
	Changed               bool   `json:"changed"`
}

type PersonMatchScoringRequest struct {
	Limit int `json:"limit,omitempty"`
}

type PersonMatchScoringResponse struct {
	Results   []personmatchworker.Result `json:"results"`
	Processed int                        `json:"processed"`
	Error     *PersonMatchBatchError     `json:"error,omitempty"`
}

type PersonMatchBatchError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type PersonMatchJudgmentHistoryResponse struct {
	Judgments    []store.IdentityMatchJudgment `json:"judgments"`
	Limit        int                           `json:"limit"`
	CandidateID  int64                         `json:"candidate_id"`
	NextBeforeID *int64                        `json:"next_before_id,omitempty"`
}

type personMatchConsentStore interface {
	GrantPersonMatchConsentContext(ctx context.Context, disclosure personmatch.Disclosure, actor string, mutationGate func(context.Context) (func(), error)) (*store.PersonMatchConsent, bool, error)
	RevokePersonMatchConsentContext(ctx context.Context, fingerprint string, actor string, mutationGate func(context.Context) (func(), error)) (bool, error)
	HasPersonMatchConsentContext(ctx context.Context, fingerprint string) (bool, error)
}

type personMatchRunStore interface {
	personMatchConsentStore
	personmatchworker.Store
	ListIdentityMatchJudgmentsContext(ctx context.Context, candidateID int64, limit int, beforeID ...int64) ([]store.IdentityMatchJudgment, error)
}

func registerPersonMatchScoringRoutes(api huma.API) {
	status := rawAPIV1Operation("getPersonMatchScoringStatus", http.MethodGet,
		"/identity/scoring/status", "Get identity scoring configuration and consent status")
	status.Responses = apiwire.JSONResponsesFor[PersonMatchScoringStatus](api)
	apiwire.AddErrorResponses(api, status.Responses, http.StatusServiceUnavailable)
	apiwire.RegisterRawRoute(api, status, withServer((*Server).handlePersonMatchScoringStatus))
	for _, action := range []string{"consent", "revoke"} {
		summary := "Grant identity scoring consent"
		if action == "revoke" {
			summary = "Withdraw identity scoring consent"
		}
		op := rawAPIV1Operation("personMatchScoring"+strings.ToUpper(action[:1])+action[1:], http.MethodPost,
			"/identity/scoring/"+action, summary)
		op.RequestBody = apiwire.JSONRequestBodyFor[PersonMatchConsentDecisionRequest](api)
		op.RequestBody.Required = true
		op.Responses = apiwire.JSONResponsesFor[PersonMatchConsentDecisionResponse](api)
		apiwire.AddErrorResponses(api, op.Responses, http.StatusBadRequest, http.StatusConflict, http.StatusServiceUnavailable)
		if action == "consent" {
			apiwire.RegisterRawRoute(api, op, withServer((*Server).handlePersonMatchScoringConsent))
		} else {
			apiwire.RegisterRawRoute(api, op, withServer((*Server).handlePersonMatchScoringRevoke))
		}
	}
	run := rawAPIV1Operation("runPersonMatchScoring", http.MethodPost,
		"/identity/scoring/run", "Score and journal a bounded batch of identity suggestions")
	run.RequestBody = apiwire.JSONRequestBodyFor[PersonMatchScoringRequest](api)
	run.RequestBody.Required = true
	run.Responses = apiwire.JSONResponsesFor[PersonMatchScoringResponse](api)
	apiwire.AddErrorResponses(api, run.Responses, http.StatusBadRequest, http.StatusConflict, http.StatusServiceUnavailable)
	apiwire.RegisterRawRoute(api, run, withServer((*Server).handlePersonMatchScoringRun))
	history := rawAPIV1Operation("listPersonMatchJudgments", http.MethodGet,
		"/identity/scoring/history", "List redacted identity scoring judgments")
	history.Parameters = append(history.Parameters,
		apiwire.QueryIntegerParam("candidate_id", "Optional candidate ID; zero lists all"),
		apiwire.QueryIntegerParam("limit", "Maximum judgments"),
		apiwire.QueryIntegerParam("before_id", "Older judgments with ID below this cursor"))
	history.Responses = apiwire.JSONResponsesFor[PersonMatchJudgmentHistoryResponse](api)
	apiwire.AddErrorResponses(api, history.Responses, http.StatusBadRequest, http.StatusServiceUnavailable)
	apiwire.RegisterRawRoute(api, history, withServer((*Server).handlePersonMatchScoringHistory))
}

func (s *Server) personMatchScoringStore(w http.ResponseWriter) (personMatchConsentStore, bool) {
	st, ok := s.store.(personMatchConsentStore)
	if !ok {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "feature_unavailable", "Identity scoring store is unavailable")
	}
	return st, ok
}

func (s *Server) personMatchStatus(ctx context.Context, st personMatchConsentStore) (PersonMatchScoringStatus, error) {
	status := PersonMatchScoringStatus{DataFields: personmatch.DataFields}
	if s.cfg == nil {
		status.Blocker = "scoring_disabled"
		return status, nil
	}
	cfg := s.cfg.People.IdentityScoring
	cfg.ApplyDefaults()
	status.Enabled = cfg.Enabled
	status.ModelID = cfg.ModelID
	status.MinimumProbability = cfg.MinimumProbability
	status.BatchSize = cfg.BatchSize
	if !cfg.Enabled {
		status.Blocker = "scoring_disabled"
		return status, nil
	}
	disclosure, disclosureErr := cfg.Disclosure()
	if disclosureErr != nil {
		status.Blocker = "invalid_config"
		return status, nil //nolint:nilerr // Status reports invalid optional configuration as a blocker.
	}
	status.Disclosure = &disclosure
	fingerprint, err := disclosure.Fingerprint()
	if err != nil {
		return status, err
	}
	status.DisclosureFingerprint = fingerprint
	_, credentialErr := cfg.CredentialFromEnvironment()
	status.CredentialAvailable = credentialErr == nil
	status.ConsentActive, err = st.HasPersonMatchConsentContext(ctx, status.DisclosureFingerprint)
	if err != nil {
		return status, err
	}
	switch {
	case !status.CredentialAvailable:
		status.Blocker = "credential_unavailable"
	case !status.ConsentActive:
		status.Blocker = "consent_required"
	default:
		status.Ready = true
	}
	return status, nil
}

func (s *Server) handlePersonMatchScoringStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	st, ok := s.personMatchScoringStore(w)
	if !ok {
		return
	}
	status, err := s.personMatchStatus(r.Context(), st)
	if err != nil {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "scoring_status_unavailable", "Identity scoring status is unavailable")
		return
	}
	apiwire.WriteJSON(w, http.StatusOK, status)
}

func (s *Server) handlePersonMatchScoringConsent(w http.ResponseWriter, r *http.Request) {
	s.handlePersonMatchScoringConsentDecision(w, r, true)
}
func (s *Server) handlePersonMatchScoringRevoke(w http.ResponseWriter, r *http.Request) {
	s.handlePersonMatchScoringConsentDecision(w, r, false)
}

func (s *Server) handlePersonMatchScoringConsentDecision(w http.ResponseWriter, r *http.Request, grant bool) {
	w.Header().Set("Cache-Control", "no-store")
	st, ok := s.personMatchScoringStore(w)
	if !ok {
		return
	}
	var body PersonMatchConsentDecisionRequest
	if !decodeIdentityMatchJSON(w, r, &body) {
		return
	}
	var changed bool
	var err error
	if grant {
		status, statusErr := s.personMatchStatus(r.Context(), st)
		if statusErr != nil {
			apiwire.WriteError(w, http.StatusServiceUnavailable, "scoring_status_unavailable", "Identity scoring status is unavailable")
			return
		}
		if !status.Enabled || status.Disclosure == nil {
			apiwire.WriteError(w, http.StatusConflict, "scoring_disabled", "Enable valid identity scoring configuration before recording consent")
			return
		}
		if body.DisclosureFingerprint == "" || body.DisclosureFingerprint != status.DisclosureFingerprint {
			apiwire.WriteError(w, http.StatusConflict, "disclosure_changed", "Read the current disclosure fingerprint before deciding")
			return
		}
		_, changed, err = st.GrantPersonMatchConsentContext(r.Context(), *status.Disclosure, apiPersonMatchConsentActor, s.beginIdentityScoringMutation)
	} else {
		if !validPersonMatchDisclosureFingerprint(body.DisclosureFingerprint) {
			apiwire.WriteError(w, http.StatusBadRequest, "invalid_disclosure_fingerprint", "A valid disclosure fingerprint is required")
			return
		}
		changed, err = st.RevokePersonMatchConsentContext(r.Context(), body.DisclosureFingerprint, apiPersonMatchConsentActor, s.beginIdentityScoringMutation)
	}
	if err != nil {
		if errors.Is(err, errIdentityScoringGateBusy) {
			writeOperationGateBusy(w, r, s.operationGate)
			return
		}
		apiwire.WriteError(w, http.StatusServiceUnavailable, "consent_unavailable", "Identity scoring consent could not be recorded")
		return
	}
	apiwire.WriteJSON(w, http.StatusOK, PersonMatchConsentDecisionResponse{
		DisclosureFingerprint: body.DisclosureFingerprint, ConsentActive: grant, Changed: changed,
	})
}

func validPersonMatchDisclosureFingerprint(fingerprint string) bool {
	if len(fingerprint) != 64 {
		return false
	}
	_, err := hex.DecodeString(fingerprint)
	return err == nil && strings.ToLower(fingerprint) == fingerprint
}

func (s *Server) personMatchRunStore(w http.ResponseWriter) (personMatchRunStore, bool) {
	st, ok := s.store.(personMatchRunStore)
	if !ok {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "feature_unavailable", "Identity scoring journal is unavailable")
	}
	return st, ok
}

func (s *Server) handlePersonMatchScoringRun(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var body PersonMatchScoringRequest
	if !decodeIdentityMatchJSON(w, r, &body) {
		return
	}
	st, ok := s.personMatchRunStore(w)
	if !ok {
		return
	}
	status, err := s.personMatchStatus(r.Context(), st)
	if err != nil {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "scoring_status_unavailable", "Identity scoring status is unavailable")
		return
	}
	if !status.Ready {
		apiwire.WriteError(w, http.StatusConflict, status.Blocker, "Identity scoring is not ready")
		return
	}
	if body.Limit == 0 {
		body.Limit = s.cfg.People.IdentityScoring.BatchSize
	}
	if body.Limit < 1 {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_limit", "Limit must be at least 1")
		return
	}
	if body.Limit > s.cfg.People.IdentityScoring.BatchSize {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_limit", "Limit exceeds configured batch size")
		return
	}
	worker := personmatchworker.Worker{Store: gatedPersonMatchStore{personMatchRunStore: st, beginMutation: s.beginIdentityScoringMutation}, Config: s.cfg.People.IdentityScoring, Endpoint: s.personMatchScoringEndpoint}
	results, err := worker.Run(r.Context(), body.Limit)
	if len(results) == 0 && errors.Is(err, errIdentityScoringGateBusy) {
		writeOperationGateBusy(w, r, s.operationGate)
		return
	}
	response := PersonMatchScoringResponse{Results: results, Processed: len(results)}
	if response.Results == nil {
		response.Results = []personmatchworker.Result{}
	}
	if err != nil {
		response.Error = &PersonMatchBatchError{Code: "scoring_run_failed", Message: "Scoring stopped before the batch finished; completed results are retained in history"}
		if errors.Is(err, personmatchworker.ErrConsentRequired) {
			response.Error = &PersonMatchBatchError{Code: "consent_required", Message: "Scoring stopped because consent was withdrawn"}
		} else if errors.Is(err, store.ErrIdentityMatchJudgmentScanIncomplete) {
			response.Error = &PersonMatchBatchError{Code: "scoring_scan_incomplete", Message: "The bounded scan stopped; run scoring again to continue checking suggestions"}
		} else if errors.Is(err, errIdentityScoringGateBusy) {
			code := "server_busy"
			if gate, ok := s.operationGate.(LabeledOperationGate); ok && !gate.Draining() {
				code = "operation_in_progress"
			}
			response.Error = &PersonMatchBatchError{Code: code, Message: "Scoring stopped because the archive is busy or shutting down; completed results are retained in history"}
		}
	}
	apiwire.WriteJSON(w, http.StatusOK, response)
}

// Scoring releases the archive gate for network I/O while retaining its
// backup-freeze and shutdown coordination for each local mutation.
func (s *Server) beginIdentityScoringMutation(ctx context.Context) (func(), error) {
	if s.operationGate == nil {
		return func() {}, nil
	}
	done, ok := beginGateWorkBounded(ctx, s.operationGate, "identity scoring")
	if !ok {
		return nil, errIdentityScoringGateBusy
	}
	return done, nil
}

type gatedPersonMatchStore struct {
	personMatchRunStore

	beginMutation func(context.Context) (func(), error)
}

func (s gatedPersonMatchStore) EnsurePersonMatchScoringCandidatesContext(ctx context.Context, limit int) (int, error) {
	done, err := s.beginMutation(ctx)
	if err != nil {
		return 0, err
	}
	defer done()
	return s.personMatchRunStore.EnsurePersonMatchScoringCandidatesContext(ctx, limit)
}
func (s gatedPersonMatchStore) ClaimNextIdentityMatchJudgmentContext(ctx context.Context, owner string, lease time.Duration, version ...string) (*store.IdentityMatchJudgmentLease, error) {
	done, err := s.beginMutation(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	return s.personMatchRunStore.ClaimNextIdentityMatchJudgmentContext(ctx, owner, lease, version...)
}
func (s gatedPersonMatchStore) RecordIdentityMatchJudgmentContext(ctx context.Context, lease store.IdentityMatchJudgmentLease, input store.IdentityMatchJudgmentInput) (*store.IdentityMatchJudgment, error) {
	done, err := s.beginMutation(ctx)
	if err != nil {
		return nil, err
	}
	defer done()
	return s.personMatchRunStore.RecordIdentityMatchJudgmentContext(ctx, lease, input)
}

func (s *Server) handlePersonMatchScoringHistory(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	st, ok := s.personMatchRunStore(w)
	if !ok {
		return
	}
	candidateID, _, err := apiwire.QueryInt(r, "candidate_id")
	if err != nil || candidateID < 0 {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_candidate_id", "Candidate ID must be nonnegative")
		return
	}
	limit, present, err := apiwire.QueryInt(r, "limit")
	if err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_limit", "Limit must be an integer")
		return
	}
	if !present {
		limit = 100
	}
	if limit < 1 || limit > 100 {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_limit", "Limit must be 1–100")
		return
	}
	beforeID, _, err := apiwire.QueryInt(r, "before_id")
	if err != nil || beforeID < 0 {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_before_id", "Before ID must be nonnegative")
		return
	}
	judgments, err := st.ListIdentityMatchJudgmentsContext(r.Context(), int64(candidateID), limit, int64(beforeID))
	if err != nil {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "history_unavailable", "Identity scoring history is unavailable")
		return
	}
	response := PersonMatchJudgmentHistoryResponse{Judgments: judgments, Limit: limit, CandidateID: int64(candidateID)}
	if len(judgments) == limit {
		response.NextBeforeID = &judgments[len(judgments)-1].ID
	}
	apiwire.WriteJSON(w, http.StatusOK, response)
}
