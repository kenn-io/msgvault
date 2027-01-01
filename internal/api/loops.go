package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/api/directory"
	"go.kenn.io/msgvault/internal/loops"
	"go.kenn.io/msgvault/internal/loops/freshness"
	"go.kenn.io/msgvault/internal/store"
)

// LoopCounterparty is who a loop waits on or is owed to.
type LoopCounterparty struct {
	ParticipantID int64  `json:"participant_id"`
	PersonID      *int64 `json:"person_id,omitempty"`
	DisplayName   string `json:"display_name"`
	Address       string `json:"address"`
}

// LoopItem is one conversation turn that still waits on a reply.
type LoopItem struct {
	Kind               string           `json:"kind" enum:"reply_owed,awaiting_reply" doc:"reply_owed waits on you; awaiting_reply waits on them"`
	AnchorMessageID    int64            `json:"anchor_message_id" doc:"The message that started the wait. Done and snooze use it as the loop ID."`
	QuestionMessageIDs []int64          `json:"question_message_ids" doc:"The questions this loop covers, oldest first. Pass them to done or snooze so a question that appeared later stays open."`
	ConversationID     int64            `json:"conversation_id"`
	SourceID           int64            `json:"source_id"`
	Channel            string           `json:"channel" enum:"email,chat"`
	Counterparty       LoopCounterparty `json:"counterparty"`
	Summary            string           `json:"summary" doc:"The email subject, or the chat message text"`
	OwedSinceAt        time.Time        `json:"owed_since_at"`
	LastActivityAt     time.Time        `json:"last_activity_at"`
}

// LoopListResponse lists open loops oldest first, and open promises overdue
// first and then oldest first.
type LoopListResponse struct {
	BehindSources        []freshness.LoopBehindSource `json:"behind_sources" doc:"Email and chat accounts with an enabled sync schedule that never synced or last synced over 36 hours ago, so newer messages may be missing. person_id does not narrow this list."`
	BehindSourcesUnknown bool                         `json:"behind_sources_unknown" doc:"True when sync times or schedules could not be read. behind_sources is then empty, but accounts may still be behind."`
	Items                []LoopItem                   `json:"items"`
	NextCursor           string                       `json:"next_cursor,omitempty" doc:"Pass as cursor to continue after the last loop."`
	Truncated            bool                         `json:"truncated" doc:"True when more reply loops remain than the limit returned"`
	CommitmentsTruncated bool                         `json:"commitments_truncated,omitempty" doc:"True when more messages with open promises remain than the limit returned"`
	CoverageIncomplete   bool                         `json:"coverage_incomplete" doc:"True when more history remains after checking 1,000 uncached messages; another request reuses saved evidence to continue"`
	// SkippedUnparseable counts stored originals the list could not parse. A reply in one of them may have settled a loop that still lists.
	SkippedUnparseable int `json:"skipped_unparseable" doc:"Stored originals that failed to parse and were passed over; a reply in one may have settled a listed loop"`

	Commitments []LoopCommitment `json:"commitments,omitempty"`
}

// LoopDecisionResponse is the result of a done, snooze, or reopen action.
type LoopDecisionResponse struct {
	AnchorMessageID int64      `json:"anchor_message_id"`
	State           string     `json:"state" enum:"open,done,snoozed"`
	SnoozedUntil    *time.Time `json:"snoozed_until,omitempty"`
}

// SnoozeLoopRequest hides a loop until a future instant.
type SnoozeLoopRequest struct {
	Until time.Time `json:"until"`
}

func registerLoopRoutes(api huma.API) {
	list := rawAPIV1Operation("listLoops", http.MethodGet, "/loops", "List conversations waiting on a reply")
	list.Errors = []int{400, 401, 403, 500, 503}
	list.Responses = apiwire.JSONResponsesFor[LoopListResponse](api)
	apiwire.AddErrorResponses(api, list.Responses, list.Errors...)
	list.Parameters = loopListParameters()
	apiwire.RegisterRawRoute(api, list, withServer((*Server).handleListLoops))
	registerCommitmentDecision(api)

	for _, action := range []struct {
		id, path, summary string
		handler           http.HandlerFunc
		body              bool
	}{
		{"markLoopDone", "/loops/{message_id}/done", "Mark a loop done", withServer((*Server).handleLoopDone), false},
		{"snoozeLoop", "/loops/{message_id}/snooze", "Hide a loop until a later time", withServer((*Server).handleLoopSnooze), true},
		{"reopenLoop", "/loops/{message_id}/reopen", "Clear a loop decision", withServer((*Server).handleLoopReopen), false},
	} {
		op := rawAPIV1Operation(action.id, http.MethodPost, action.path, action.summary)
		op.Errors = []int{400, 401, 403, 404, 413, 415, 500, 503}
		if action.body {
			op.RequestBody = apiwire.JSONRequestBodyFor[SnoozeLoopRequest](api)
		}
		op.Responses = apiwire.JSONResponsesFor[LoopDecisionResponse](api)
		apiwire.AddErrorResponses(api, op.Responses, op.Errors...)
		op.Responses["503"].Description = "Open loops unavailable, or loop_scan_incomplete: retry to continue checking retained evidence"
		op.Responses["503"].Headers = map[string]*huma.Param{"Retry-After": {Description: "Seconds before retrying an incomplete evidence scan", Schema: &huma.Schema{Type: huma.TypeString}}}
		id := apiwire.PathNamedIntegerParam("message_id", "ID of the message that anchors the loop")
		minimum := float64(1)
		id.Schema.Minimum = &minimum
		op.Parameters = []*huma.Param{id}
		if action.id != "reopenLoop" {
			op.Parameters = append(op.Parameters, apiwire.QueryIntegerArrayParam("question_message_ids",
				"The list item's question_message_ids; only these are marked. Omit to cover every question visible now."))
		}
		apiwire.RegisterRawRoute(api, op, action.handler)
	}
}

func loopListParameters() []*huma.Param {
	bounded := func(name, doc string, def, maximum int) *huma.Param {
		p := apiwire.QueryIntegerParam(name, doc)
		lo, hi := float64(1), float64(maximum)
		p.Schema.Minimum, p.Schema.Maximum, p.Schema.Default = &lo, &hi, def
		return p
	}
	return []*huma.Param{
		apiwire.QueryIntegerParam("person_id", "Only loops with this person"),
		apiwire.QueryStringParam("cursor", "Continue from the next_cursor on the previous page", false),
		bounded("limit", "Maximum loops and commitments to return per collection", loops.DefaultLimit, loops.MaxLimit),
	}
}

func (s *Server) loopStore(w http.ResponseWriter) (loops.Store, bool) {
	loopStore, ok := s.store.(loops.Store)
	if !ok {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "loops_unavailable", "Open loops are unavailable")
	}
	return loopStore, ok
}

func (s *Server) behindLoopSources(ctx context.Context, now time.Time) ([]freshness.LoopBehindSource, error) {
	status, ok := s.store.(SourceStatusStore)
	if !ok {
		return nil, errors.New("store cannot read sync times")
	}
	return freshness.Behind(ctx, status, s.cfg, now, s.scheduledSources)
}

func (s *Server) handleListLoops(w http.ResponseWriter, r *http.Request) {
	loopStore, ok := s.loopStore(w)
	if !ok {
		return
	}
	opts := loops.Options{Cache: &s.loopCache}
	// r.URL.Query drops a parameter it cannot decode, which would silently
	// widen the result instead of refusing the filter.
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err == nil {
		opts.Limit, err = directory.BoundedActivityQuery(r, "limit", loops.DefaultLimit, 1, loops.MaxLimit)
	}
	if err == nil {
		if values, supplied := query["person_id"]; supplied {
			if opts.PersonID, err = strconv.ParseInt(values[0], 10, 64); err != nil || len(values) != 1 || opts.PersonID < 1 {
				err = store.ErrInvalidActivityRequest
			}
		}
	}
	if values, supplied := query["cursor"]; err == nil && supplied {
		since, anchor, _ := strings.Cut(values[0], ",")
		at, timeErr := time.Parse(time.RFC3339Nano, since)
		id, idErr := strconv.ParseInt(anchor, 10, 64)
		if len(values) != 1 || timeErr != nil || idErr != nil || id < 1 {
			err = store.ErrInvalidActivityRequest
		} else {
			opts.After = &loops.Position{OwedSince: at, AnchorID: id}
		}
	}
	if err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_request", "person_id, limit, and cursor must be valid")
		return
	}
	now := s.clockNow().UTC()
	// Freshness is advisory. A status lookup failure must not hide open loops.
	behind, behindErr := s.behindLoopSources(r.Context(), now)
	if behindErr != nil {
		s.logger.Warn("failed to check account freshness for open loops", "error", behindErr)
		behind = []freshness.LoopBehindSource{}
	}
	result, err := s.listLoops(r.Context(), loopStore, opts, now)
	if err != nil {
		apiwire.WriteError(w, http.StatusInternalServerError, "internal_error", "Failed to list open loops")
		return
	}
	response := loopListResponse(result)
	response.Commitments = loopCommitments(result.Commitments)
	if result.Truncated {
		last := result.Loops[len(result.Loops)-1]
		response.NextCursor = last.OwedSince.UTC().Format(time.RFC3339Nano) + "," + strconv.FormatInt(last.Anchor.ID, 10)
	}
	response.BehindSources, response.BehindSourcesUnknown = behind, behindErr != nil
	for _, l := range result.Loops {
		item := LoopItem{
			Kind: l.Kind, AnchorMessageID: l.Anchor.ID, QuestionMessageIDs: l.QuestionIDs(),
			ConversationID: l.ConversationID, SourceID: l.SourceID,
			Channel: string(l.Channel), Summary: l.Summary,
			OwedSinceAt: l.OwedSince.UTC(), LastActivityAt: l.LastActivity.UTC(),
			Counterparty: loopCounterparty(l.Counterparty),
		}
		response.Items = append(response.Items, item)
	}
	w.Header().Set("Cache-Control", "no-store")
	apiwire.WriteJSON(w, http.StatusOK, response)
	if result.CoverageIncomplete || result.Unchecked {
		s.startLoopEvidence(loopStore, opts.PersonID)
	}
}

func (s *Server) listLoops(ctx context.Context, loopStore loops.Store, opts loops.Options, now time.Time) (loops.Result, error) {
	if s.cfg != nil {
		cfg := s.cfg
		if current, ok := s.currentConfig(); ok {
			cfg = current
		}
		opts.CommitmentWindow = cfg.People.Sweep.Commitments.Window
		// A deadline is a calendar date, so overdue depends on your time zone.
		location, err := time.LoadLocation(cfg.Activity.Timezone)
		if err != nil {
			return loops.Result{}, fmt.Errorf("load activity timezone: %w", err)
		}
		now = now.In(location)
	}
	return loops.List(ctx, &gatedLoopEvidence{Store: loopStore, gate: s.operationGate}, opts, now)
}

// startLoopEvidence fills missing evidence under the server lifetime.
func (s *Server) startLoopEvidence(st loops.Store, personID int64) {
	s.importMu.Lock()
	if s.importsClosed {
		s.importMu.Unlock()
		return
	}
	if s.loopEvidenceRunning {
		if !slices.Contains(s.loopEvidencePending, personID) {
			s.loopEvidencePending = append(s.loopEvidencePending, personID)
		}
		s.importMu.Unlock()
		return
	}
	finishIdle, ok := s.idleTracker.BeginMaintenanceWorkContext(s.importContext)
	if !ok {
		s.importMu.Unlock()
		return
	}
	s.loopEvidenceRunning = true
	s.importWG.Add(1)
	s.importMu.Unlock()
	go func() {
		defer s.importWG.Done()
		defer finishIdle()
		s.fillLoopEvidence(st, personID)
	}()
}

func (s *Server) fillLoopEvidence(st loops.Store, personID int64) {
	for {
		ctx, cancel := context.WithTimeout(s.importContext, 2*time.Minute)
		evidence := &gatedLoopEvidence{Store: st, gate: s.operationGate, background: true}
		err := loops.Warm(ctx, evidence, personID)
		evidence.endTurn()
		if err != nil && ctx.Err() == nil && !errors.Is(err, errMutationGateBusy) {
			s.logger.Error("fill loop evidence", "error", err)
		}
		cancel()
		s.importMu.Lock()
		if s.importsClosed || len(s.loopEvidencePending) == 0 {
			s.loopEvidenceRunning = false
			s.loopEvidencePending = nil
			s.importMu.Unlock()
			return
		}
		personID = s.loopEvidencePending[0]
		s.loopEvidencePending = s.loopEvidencePending[1:]
		s.importMu.Unlock()
	}
}

func loopListResponse(result loops.Result) LoopListResponse {
	return LoopListResponse{
		Items: make([]LoopItem, 0, len(result.Loops)), Truncated: result.Truncated,
		CommitmentsTruncated: result.CommitmentsTruncated,
		CoverageIncomplete:   result.CoverageIncomplete, SkippedUnparseable: result.SkippedUnparseable,
	}
}

func (s *Server) handleLoopDone(w http.ResponseWriter, r *http.Request) {
	s.applyLoopDecision(w, r, true, func(loopStore loops.Store, id int64, questions []int64) (store.LoopDecision, error) {
		return loops.Done(r.Context(), loopStore, id, questions, s.clockNow().UTC())
	}, nil)
}

func (s *Server) handleLoopSnooze(w http.ResponseWriter, r *http.Request) {
	var request SnoozeLoopRequest
	s.applyLoopDecision(w, r, true, func(loopStore loops.Store, id int64, questions []int64) (store.LoopDecision, error) {
		now := s.clockNow().UTC()
		if !request.Until.After(now) {
			return store.LoopDecision{}, errSnoozeNotFuture
		}
		return loops.Snooze(r.Context(), loopStore, id, questions, request.Until, now)
	}, &request)
}

func (s *Server) handleLoopReopen(w http.ResponseWriter, r *http.Request) {
	s.applyLoopDecision(w, r, false, func(loopStore loops.Store, id int64, _ []int64) (store.LoopDecision, error) {
		return loops.Reopen(r.Context(), loopStore, id)
	}, nil)
}

var errSnoozeNotFuture = errors.New("until must be in the future")

func (s *Server) applyLoopDecision(
	w http.ResponseWriter, r *http.Request, takesQuestions bool,
	apply func(loops.Store, int64, []int64) (store.LoopDecision, error), body any,
) {
	loopStore, ok := s.loopStore(w)
	if !ok {
		return
	}
	id, err := strconv.ParseInt(r.PathValue("message_id"), 10, 64)
	if err != nil || id < 1 {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_request", "message_id must be a positive integer")
		return
	}
	if _, err := url.ParseQuery(r.URL.RawQuery); err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_request", "query string could not be parsed")
		return
	}
	var questions []int64
	if takesQuestions {
		questions, _, err = apiwire.QueryInt64s(r, "question_message_ids")
		if err == nil && slices.ContainsFunc(questions, func(q int64) bool { return q < 1 }) {
			err = store.ErrInvalidActivityRequest
		}
		if err != nil {
			apiwire.WriteError(w, http.StatusBadRequest, "invalid_request", "question_message_ids must be positive integers")
			return
		}
		// The anchor is the oldest listed question; leaving it out would
		// report a decision on a question that stays open.
		if len(questions) > 0 && !slices.Contains(questions, id) {
			apiwire.WriteError(w, http.StatusBadRequest, "invalid_request", "question_message_ids must include message_id")
			return
		}
	}
	if body != nil && !apiwire.DecodeEntityRequest(w, r, body, "loop") {
		return
	}
	decision, err := apply(loopStore, id, questions)
	switch {
	case errors.Is(err, errSnoozeNotFuture):
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_request", err.Error())
	case errors.Is(err, loops.ErrEvidenceIncomplete):
		w.Header().Set("Retry-After", "1")
		apiwire.WriteError(w, http.StatusServiceUnavailable, "loop_scan_incomplete", "More history remains. Retry this action to continue checking.")
	case errors.Is(err, loops.ErrNotOpen):
		apiwire.WriteError(w, http.StatusNotFound, "loop_not_found", "That message does not anchor an open loop")
	case errors.Is(err, loops.ErrDecisionNotFound):
		apiwire.WriteError(w, http.StatusNotFound, "loop_decision_not_found", "That message has no done or snooze decision")
	case err != nil:
		apiwire.WriteError(w, http.StatusInternalServerError, "internal_error", "Failed to update the loop")
	default:
		w.Header().Set("Cache-Control", "no-store")
		apiwire.WriteJSON(w, http.StatusOK, LoopDecisionResponse{
			AnchorMessageID: decision.AnchorMessageID, State: decision.State, SnoozedUntil: decision.SnoozedUntil,
		})
	}
}

func loopCounterparty(p store.LoopParticipant) LoopCounterparty {
	c := LoopCounterparty{ParticipantID: p.ParticipantID, DisplayName: p.DisplayName, Address: p.Address}
	if p.PersonID != 0 {
		c.PersonID = &p.PersonID
	}
	return c
}

// optionalGateWait bounds how long a read request waits for the operation gate
// before proceeding without updating a rebuildable index or cache (loop
// evidence writes and chat membership refreshes).
const optionalGateWait = 50 * time.Millisecond

// loopEvidenceTurn is how long a background fill keeps the operation gate.
// Background email repair also holds it for one second at a time. A fill that
// gave the gate back after every write would wait that long for each message.
const loopEvidenceTurn = time.Second

// gatedLoopEvidence lets a list read the archive without holding the operation
// gate for the whole scan. Evidence is a rebuildable cache, so each write takes
// the gate briefly. Once the gate is busy, as during a sync or import, or when
// readOnly is set, the request keeps reading saved evidence but saves no more,
// and missed reports whether any message lacked saved evidence. A background
// fill keeps the gate for a turn instead, and must call endTurn when it stops.
type gatedLoopEvidence struct {
	loops.Store

	gate       OperationGate
	readOnly   bool
	background bool
	missed     bool

	release  func()
	turnEnds time.Time
}

// begin takes the gate for one write, or marks the request read-only.
func (g *gatedLoopEvidence) begin(ctx context.Context) (func(), bool) {
	if g.readOnly {
		return nil, false
	}
	if g.gate == nil {
		return func() {}, true
	}
	if g.background {
		if g.release == nil {
			release, ok := g.gate.BeginWorkContext(ctx)
			if !ok {
				return nil, false
			}
			g.release, g.turnEnds = release, time.Now().Add(loopEvidenceTurn)
		}
		return g.endTurnIfDue, true
	}
	waitCtx, cancel := context.WithTimeout(ctx, optionalGateWait)
	defer cancel()
	release, ok := g.gate.BeginWorkContext(waitCtx)
	if !ok {
		g.readOnly = true
	}
	return release, ok
}

// endTurnIfDue gives the gate back once the turn is over, a request waits for
// it, or the daemon stops.
func (g *gatedLoopEvidence) endTurnIfDue() {
	gate, ok := g.gate.(LabeledOperationGate)
	if !time.Now().Before(g.turnEnds) || ok && (gate.HasRequestWaiters() || gate.Draining()) {
		g.endTurn()
	}
}

func (g *gatedLoopEvidence) endTurn() {
	if g.release != nil {
		g.release()
		g.release = nil
	}
}

func (g *gatedLoopEvidence) LoopMessageEvidenceContext(ctx context.Context, id int64, version int) (store.LoopMessageEvidence, string, bool, error) {
	release, ok := g.begin(ctx)
	if !ok {
		if g.background {
			return store.LoopMessageEvidence{}, "", false, errMutationGateBusy
		}
		e, hit, err := g.CachedLoopMessageEvidenceContext(ctx, id, version)
		if err == nil && !hit {
			g.missed = true
		}
		return e, "", hit, err
	}
	defer release()
	return g.Store.LoopMessageEvidenceContext(ctx, id, version)
}

func (g *gatedLoopEvidence) SaveLoopMessageEvidenceContext(ctx context.Context, id int64, version int, token string, e store.LoopMessageEvidence) error {
	if token == "" {
		return nil
	}
	release, ok := g.begin(ctx)
	if !ok {
		if g.background {
			return errMutationGateBusy
		}
		return nil
	}
	defer release()
	return g.Store.SaveLoopMessageEvidenceContext(ctx, id, version, token, e)
}
