package api

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/msgvault/internal/apiprotocol"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/kataevidence"
	"go.kenn.io/msgvault/internal/kataissues"
	"go.kenn.io/msgvault/internal/loops"
	"go.kenn.io/msgvault/internal/personagenda"
	"go.kenn.io/msgvault/internal/sourcescope"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/taskclient"
	"go.kenn.io/msgvault/internal/textutil"
)

type loopAgendaArchive interface {
	loops.Store
	PersonCommitmentFilingContext(ctx context.Context, id int64, now time.Time) (store.PersonCommitment, []string, error)
	PersonCommitmentSavedKeysContext(ctx context.Context, id int64) ([]string, error)
	GetPersonContext(ctx context.Context, id int64) (*store.Person, error)
	WalkOpenPersonCommitments(ctx context.Context, now time.Time, visit func(store.PersonCommitment) error) error
	MessageIdentityContext(ctx context.Context, messageID int64) (store.MessageIdentity, error)
	MergedCopyIdentitiesContext(ctx context.Context, messageID int64) ([]string, error)
	ConversationThreadIdentitiesContext(ctx context.Context, conversationID int64) ([]string, error)
}

var errAgendaPersonRequired = errors.New("link the contact to a person first")

// loopAgendaQuoteRunes bounds the quote a promise's issue title carries.
const loopAgendaQuoteRunes = 200

// LoopAgenda files open obligations with their archive citations.
type LoopAgenda struct {
	archive loopAgendaArchive
	backend *kataIssueBackend
	origin  string

	// resume is the last obligation a pass that stopped early reached. The
	// next pass starts after it and wraps around, so rechecking items filed
	// earlier cannot use up every pass before later ones are reached.
	resumeMu sync.Mutex
	resume   *loopAgendaCandidate
}

type loopAgendaCandidate struct {
	ref string
	at  time.Time
}

func compareLoopAgendaCandidates(a, b loopAgendaCandidate) int {
	return cmp.Or(a.at.Compare(b.at), strings.Compare(a.ref, b.ref))
}

func NewLoopAgenda(cfg config.TaskIntegrationConfig, archive *store.Store, origin string) *LoopAgenda {
	cfg.ApplyDefaults()
	return &LoopAgenda{archive: archive, backend: &kataIssueBackend{config: cfg, store: archive, evidence: kataevidence.New(archive)}, origin: origin}
}

func (a *LoopAgenda) File(ctx context.Context, ref string, now time.Time) (kataissues.Result, error) {
	return a.file(ctx, ref, now, nil)
}

func (a *LoopAgenda) file(ctx context.Context, ref string, now time.Time, service *kataissues.Service) (kataissues.Result, error) {
	var input kataissues.CreateInput
	var messageID, conversationID int64
	var identity store.MessageIdentity
	var selectors []kataevidence.Selector
	var expected string
	var key string
	if strings.HasPrefix(ref, "c") {
		id, err := loops.ParseCommitmentID(ref)
		if err != nil {
			return kataissues.Result{}, sql.ErrNoRows
		}
		// A source merge can leave copies of one promise; they share the
		// copy the list shows and any issue filed under a copy's key.
		c, keys, err := a.archive.PersonCommitmentFilingContext(ctx, id, now)
		if errors.Is(err, sql.ErrNoRows) {
			// A promise whose message no longer reads as one, such as one
			// emptied since, keeps the issue filed under its saved key.
			saved, savedErr := a.archive.PersonCommitmentSavedKeysContext(ctx, id)
			if savedErr != nil && !errors.Is(savedErr, sql.ErrNoRows) {
				return kataissues.Result{}, savedErr
			}
			for _, savedKey := range saved {
				if result, found, err := a.filed(ctx, &service, commitmentAgendaKey(savedKey)); err != nil || found {
					return result, err
				}
			}
		}
		if err != nil {
			return kataissues.Result{}, err
		}
		messageID = c.AnchorMessageID
		conversation, err := a.archive.MessageConversation(ctx, messageID)
		if err != nil {
			return kataissues.Result{}, err
		}
		conversationID = conversation.ConversationID
		if identity, err = a.archive.MessageIdentityContext(ctx, messageID); err != nil {
			return kataissues.Result{}, err
		}
		// Titles quote the verified citation, never the model's summary, so
		// an issue publishes only text the source message holds.
		quoted := "“" + textutil.TruncateRunes(c.Quote, loopAgendaQuoteRunes) + "”"
		input.Title, input.List, input.PersonID, input.DeadlineOn = "Promise: "+quoted, "promises", &c.PersonID, c.DueOn
		input.SourceTime = c.PromisedAt
		if c.Direction == "owed_to" {
			person, err := a.archive.GetPersonContext(ctx, c.PersonID)
			if err != nil {
				return kataissues.Result{}, err
			}
			name := fmt.Sprintf("person %d", c.PersonID)
			if person.DisplayName != nil && *person.DisplayName != "" {
				name = *person.DisplayName
			}
			input.Title, input.List = fmt.Sprintf("Waiting on %s: %s", name, quoted), "waiting"
		}
		expected = c.Quote
		for offset := int(c.Start); offset < int(c.End); offset += kataevidence.MaxChars {
			start, end := offset, min(offset+kataevidence.MaxChars, int(c.End))
			selectors = append(selectors, kataevidence.Selector{Kind: "message", MessageID: messageID, StartRune: &start, EndRune: &end})
		}
		key = commitmentAgendaKey(c.SourceKey)
		// A promise marked done or snoozed keeps its issue, but files no new one.
		for _, sourceKey := range keys {
			if result, found, err := a.filed(ctx, &service, commitmentAgendaKey(sourceKey)); err != nil || found {
				return result, err
			}
		}
		if c.State != store.LoopStateOpen {
			return kataissues.Result{}, sql.ErrNoRows
		}
	} else {
		id, err := strconv.ParseInt(ref, 10, 64)
		if err != nil || id < 1 {
			return kataissues.Result{}, loops.ErrNotOpen
		}
		identity, err = a.archive.MessageIdentityContext(ctx, id)
		if errors.Is(err, sql.ErrNoRows) {
			return kataissues.Result{}, loops.ErrNotOpen
		}
		if err != nil {
			return kataissues.Result{}, err
		}
		// An obligation filed earlier keeps its issue after the loop closes,
		// and after a source merge hides the copy it was filed under.
		key = loopAgendaKey(identity.Message)
		if result, found, err := a.filed(ctx, &service, key); err != nil || found {
			return result, err
		}
		copies, err := a.archive.MergedCopyIdentitiesContext(ctx, id)
		if err != nil {
			return kataissues.Result{}, err
		}
		for _, merged := range copies {
			if result, found, err := a.filed(ctx, &service, loopAgendaKey(merged)); err != nil || found {
				return result, err
			}
		}
		loop, err := loops.Open(ctx, a.archive, id, now)
		if err != nil {
			return kataissues.Result{}, err
		}
		if loop.Kind != loops.ReplyOwed {
			return kataissues.Result{}, loops.ErrNotOpen
		}
		messageID, conversationID = id, loop.ConversationID
		input.SourceTime = loop.Anchor.OccurredAt
		name := cmp.Or(loop.Counterparty.DisplayName, loop.Counterparty.Address)
		if loop.Counterparty.PersonID == 0 {
			return kataissues.Result{}, fmt.Errorf("%w: %s", errAgendaPersonRequired, name)
		}
		input.Title = "Reply: " + loop.Summary
		if name != "" {
			input.Title = fmt.Sprintf("Reply to %s: %s", name, loop.Summary)
		}
		input.PersonID, input.List = &loop.Counterparty.PersonID, "replies"
		selectors = []kataevidence.Selector{{Kind: "message", MessageID: id, MaxChars: new(kataevidence.MaxChars)}}
	}
	input.Title = textutil.TruncateRunes(input.Title, 512)
	// A saved promise keeps its time to the microsecond, so a reply loop's
	// time does too: obligations of one message then file at one instant and
	// neither becomes the other's parent.
	input.SourceTime = input.SourceTime.UTC().Truncate(time.Microsecond)
	evidence, err := a.backend.Prepare(ctx, selectors)
	if err != nil {
		return kataissues.Result{}, err
	}
	var quote strings.Builder
	for _, e := range evidence {
		input.Evidence = append(input.Evidence, e.Reference)
		quote.WriteString(e.Excerpt)
	}
	if expected != "" && quote.String() != expected {
		return kataissues.Result{}, kataevidence.ErrChanged
	}
	// The loop, the promise and the evidence were read by archive row. A
	// replacement message that reused the row since the identity was captured
	// must not file under the original's key and thread.
	current, err := a.archive.MessageIdentityContext(ctx, messageID)
	if errors.Is(err, sql.ErrNoRows) || err == nil && current != identity {
		return kataissues.Result{}, kataevidence.ErrChanged
	}
	if err != nil {
		return kataissues.Result{}, err
	}
	threads, err := a.archive.ConversationThreadIdentitiesContext(ctx, conversationID)
	if err != nil {
		return kataissues.Result{}, err
	}
	input.Thread, input.Conversation = identity.Conversation, strconv.FormatInt(conversationID, 10)
	for _, thread := range threads {
		if thread != identity.Conversation {
			input.MergedThreads = append(input.MergedThreads, thread)
		}
	}
	origin := apiprotocol.BrowserOrigin(ctx, a.origin)
	if origin != "" {
		input.OriginLink = fmt.Sprintf("[Open the original message](%s/messages/%d?source=%s)", strings.TrimRight(origin, "/"), messageID, identity.Message)
	}
	if service == nil {
		service, err = a.backend.service(ctx)
		if err != nil {
			return kataissues.Result{}, err
		}
	}
	result, err := service.Create(ctx, key, input)
	if errors.Is(err, kataissues.ErrIdempotencyConflict) && result.Issue.UID != "" {
		result.Replayed = true
		return result, nil
	}
	return result, err
}

// filed returns the issue an earlier filing under key created, connecting to
// Kata on first use.
func (a *LoopAgenda) filed(ctx context.Context, service **kataissues.Service, key string) (kataissues.Result, bool, error) {
	if *service == nil {
		connected, err := a.backend.service(ctx)
		if err != nil {
			return kataissues.Result{}, false, err
		}
		*service = connected
	}
	issue, found, err := (*service).FindFiled(ctx, key)
	if err != nil || !found {
		return kataissues.Result{}, false, err
	}
	return kataissues.Result{Issue: issue, Replayed: true}, true, nil
}

// loopAgendaKey names the reply's source message identity and its version.
func loopAgendaKey(messageIdentity string) string {
	return "loop-source.v1:" + messageIdentity
}

// commitmentAgendaKey names the promise's source identity and its version, so
// a later change to that identity cannot reuse an earlier key.
func commitmentAgendaKey(sourceKey string) string {
	return "commitment-source.v1:" + sourceKey
}

// loopAgendaStopsPass reports failures that stop every filing, so a pass ends
// instead of retrying each remaining item against the same failure.
func loopAgendaStopsPass(err error) bool {
	for _, fatal := range []error{context.Canceled, context.DeadlineExceeded, taskclient.ErrUnreachable, taskclient.ErrAuthenticationRequired, taskclient.ErrIncompatible, taskclient.ErrWrongProject, taskclient.ErrRedirect, taskclient.ErrInsecureEndpoint, taskclient.ErrInsecureDescriptor, taskclient.ErrPlatformSecurityLimit} {
		if errors.Is(err, fatal) {
			return true
		}
	}
	return false
}

// loopAgendaSkips reports why one item cannot be filed now; the pass moves on.
func loopAgendaSkips(err error) bool {
	for _, skip := range []error{errAgendaPersonRequired, kataissues.ErrIssueDeleted, kataevidence.ErrUnsupported, kataevidence.ErrChanged, kataissues.ErrUnsupportedEvidence, kataissues.ErrEvidenceLimit, personagenda.ErrPersonIdentity, loops.ErrNotOpen, loops.ErrEvidenceIncomplete, sql.ErrNoRows} {
		if errors.Is(err, skip) {
			return true
		}
	}
	return false
}

// Run files open obligations, oldest first. Each pass checks at most
// loops.MaxListEvidenceComputations uncached messages and reports more when
// history remains, so the caller can schedule the next pass before the
// following trigger. It stops early when ctx ends, when the scheduler asks it
// to yield, or when Kata itself fails; the next pass starts after the last
// item it reached. Items filed earlier are found again by key, so a later
// pass repeats no filing.
func (a *LoopAgenda) Run(ctx context.Context, now time.Time) (more bool, err error) {
	service, err := a.backend.service(ctx)
	if err != nil {
		return false, err
	}
	// The scan stops as soon as the scheduler asks the pass to yield, so
	// queued work never waits on it. Loop evidence the scan computed is saved
	// as it goes, so the next pass scans from there faster.
	scanCtx, stopScan := context.WithCancel(ctx)
	defer stopScan()
	if signal := jobctx.PreemptionSignal(ctx); signal != nil {
		go func() {
			select {
			case <-signal:
				stopScan()
			case <-scanCtx.Done():
			}
		}()
	}
	yielded := func() bool { return scanCtx.Err() != nil && ctx.Err() == nil }
	var candidates []loopAgendaCandidate
	err = loops.WalkOpen(scanCtx, a.archive, now, func(l loops.Loop) error {
		if l.Kind == loops.ReplyOwed && l.Counterparty.PersonID != 0 {
			candidates = append(candidates, loopAgendaCandidate{strconv.FormatInt(l.Anchor.ID, 10), l.Anchor.OccurredAt})
		}
		return nil
	})
	if yielded() {
		return false, nil
	}
	// Nothing files until a pass's scan finishes, so promises and replies
	// sort together and an earlier item in a conversation files first and
	// becomes the parent of later ones. The evidence this pass computed is
	// saved, so the next pass scans further.
	if errors.Is(err, loops.ErrEvidenceIncomplete) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	err = a.archive.WalkOpenPersonCommitments(scanCtx, now, func(c store.PersonCommitment) error {
		candidates = append(candidates, loopAgendaCandidate{loops.FormatCommitmentID(c.ID), c.PromisedAt})
		return nil
	})
	if yielded() {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	slices.SortFunc(candidates, compareLoopAgendaCandidates)
	a.resumeMu.Lock()
	defer a.resumeMu.Unlock()
	if a.resume != nil {
		start, found := slices.BinarySearchFunc(candidates, *a.resume, compareLoopAgendaCandidates)
		if found {
			start++
		}
		candidates = slices.Concat(candidates[start:], candidates[:start])
	}
	var failures []error
	for _, item := range candidates {
		if jobctx.StopRequested(ctx) {
			return false, errors.Join(failures...)
		}
		_, err := a.file(ctx, item.ref, now, service)
		if loopAgendaStopsPass(err) {
			return false, errors.Join(append(failures, err)...)
		}
		if err != nil && !loopAgendaSkips(err) {
			failures = append(failures, fmt.Errorf("file %s: %w", item.ref, err))
		}
		// A failed item is retried when the passes wrap around to it.
		a.resume = &item
		jobctx.RecordProgress(ctx)
	}
	a.resume = nil
	return false, errors.Join(failures...)
}

// LoopAgendaResponse identifies the issue that tracks an obligation.
type LoopAgendaResponse struct {
	Issue    KataIssueReceipt `json:"issue"`
	Replayed bool             `json:"replayed"`
}

func (s *Server) registerLoopAgenda(api huma.API) {
	for _, entry := range []struct{ id, path, param string }{
		{"fileLoopAgenda", "/loops/{message_id}/agenda", "message_id"},
		{"fileCommitmentAgenda", "/loops/commitments/{commitment_id}/agenda", "commitment_id"},
	} {
		op := rawAPIV1Operation(entry.id, http.MethodPost, entry.path, "File an open obligation in Kata")
		op.Parameters = []*huma.Param{pathStringParam(entry.param, "The obligation ID")}
		op.Responses = jsonResponsesFor[LoopAgendaResponse](api)
		addErrorResponses(api, op.Responses, http.StatusBadRequest, http.StatusUnauthorized, http.StatusNotFound, http.StatusConflict, http.StatusUnprocessableEntity, http.StatusServiceUnavailable)
		registerRawHumaRoute(api, op, s.handleLoopAgenda)
	}
}

func (s *Server) handleLoopAgenda(w http.ResponseWriter, r *http.Request) {
	if s.loopAgenda == nil {
		writeError(w, http.StatusServiceUnavailable, "kata_unavailable", "Kata issues are unavailable")
		return
	}
	ref := r.PathValue("message_id")
	commitment := ref == ""
	if commitment {
		ref = r.PathValue("commitment_id")
		if _, err := loops.ParseCommitmentID(ref); err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
	} else if id, err := strconv.ParseInt(ref, 10, 64); err != nil || id < 1 {
		writeError(w, http.StatusBadRequest, "invalid_request", "Invalid message ID")
		return
	}
	result, err := s.loopAgenda.File(r.Context(), ref, s.clockNow().UTC())
	switch {
	case errors.Is(err, errAgendaPersonRequired):
		writeError(w, http.StatusConflict, "person_required", err.Error())
	case errors.Is(err, loops.ErrNotOpen) || !commitment && errors.Is(err, sql.ErrNoRows):
		writeError(w, http.StatusNotFound, "loop_not_open", "Loop not open")
	case commitment && errors.Is(err, sql.ErrNoRows):
		writeError(w, http.StatusNotFound, "commitment_not_found", "Commitment not found")
	case err != nil:
		s.writeKataIssueError(w, err)
	default:
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, LoopAgendaResponse{Issue: kataIssueReceipt(result.Issue), Replayed: result.Replayed})
	}
}

// MessageSourceStore reads what a source-checked message link needs: the
// message's stable identity and whether a sender-restricted caller may read it.
type MessageSourceStore interface {
	MessageIdentityContext(ctx context.Context, messageID int64) (store.MessageIdentity, error)
	IncomingMessageAllowed(ctx context.Context, id int64) (bool, error)
}

// messageSourceMatches checks the optional source query of a message request,
// which links filed in Kata carry, against the message's current stable
// identity, so a link never opens a replacement that reused the archive row.
// It writes the error response and reports false when the request must stop.
func (s *Server) messageSourceMatches(w http.ResponseWriter, r *http.Request, id int64) bool {
	source := r.URL.Query().Get("source")
	if source == "" {
		return true
	}
	identities, ok := s.store.(MessageSourceStore)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "store_unavailable", "Database not available")
		return false
	}
	identity, err := identities.MessageIdentityContext(r.Context(), id)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		s.logger.Error("failed to check message source", "id", id, "error", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "Failed to retrieve message")
		return false
	}
	// Authorize before comparing, so a link reveals nothing about a message
	// the caller cannot read: it gets the same answer as a missing one.
	allowed := err == nil && s.agentObjectSourceAllowed(r, identity.SourceID)
	if allowed && sourcescope.IncomingRestricted(r.Context()) {
		if allowed, err = identities.IncomingMessageAllowed(r.Context(), id); err != nil {
			s.logger.Error("failed to check message sender access", "id", id, "error", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "Failed to retrieve message")
			return false
		}
	}
	if !allowed {
		writeError(w, http.StatusNotFound, "not_found", "Message not found")
		return false
	}
	if identity.Message != source {
		writeError(w, http.StatusNotFound, "not_found", "The original message is no longer in the archive")
		return false
	}
	return true
}
