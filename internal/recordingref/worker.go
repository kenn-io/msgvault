package recordingref

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/beeper"
	"go.kenn.io/msgvault/internal/beeper/wire"
	"go.kenn.io/msgvault/internal/docbankmedia"
	"go.kenn.io/msgvault/internal/mediasubmit"
	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/rawmessage"
	"go.kenn.io/msgvault/internal/textutil"
)

const referenceRequestTimeout = 30 * time.Second

type Worker struct {
	st          *store.Store
	client      *docbankmedia.Client
	destination string
	origins     []string
	allowed     map[string]bool
	logger      *slog.Logger
	gate        func(context.Context) (func(), bool)
}

func NewWorker(st *store.Store, client *docbankmedia.Client, destination string, origins []string, logger *slog.Logger) *Worker {
	allowed := originSet(origins)
	canonical := make([]string, 0, len(allowed))
	for origin := range allowed {
		canonical = append(canonical, origin)
	}
	slices.Sort(canonical)
	return &Worker{st: st, client: client, destination: destination, origins: canonical, allowed: allowed, logger: logger}
}

func (w *Worker) WithOperationGate(gate func(context.Context) (func(), bool)) *Worker {
	w.gate = gate
	return w
}

func (w *Worker) gated(ctx context.Context, fn func() error) error {
	if w.gate != nil {
		release, ok := w.gate(ctx)
		if !ok {
			return errors.New("recording reference operation gate unavailable")
		}
		defer release()
	}
	return fn()
}

// maxMessageRefs bounds the recordings followed from one message. Each one is
// delivered separately, so a page of links would hold up every other message.
var maxMessageRefs = 256

func messageRefs(m store.RecordingMessage, allowed map[string]bool) []Ref {
	var refs []Ref
	seen := make(map[string]bool)
	anchors, htmlProse := scanHTML(m.BodyHTML, allowed)
	exact := make(map[string]bool, len(anchors))
	for _, r := range anchors {
		exact[r.Reference] = true
	}
	prose := m.Body
	if m.BodyHTML != "" {
		prose = mime.StripHTML(htmlProse)
	}
	// Exact anchor targets take precedence over prose punctuation heuristics.
	for _, r := range append(anchors, scanProse(prose, allowed, exact)...) {
		if !seen[r.RouteKey] {
			refs = append(refs, r)
			seen[r.RouteKey] = true
		}
	}
	for _, p := range m.Pointers {
		if r, ok := TeamsPointer(p.ID, p.Path); ok && !seen[r.RouteKey] {
			refs = append(refs, r)
			seen[r.RouteKey] = true
		}
	}
	return refs[:min(len(refs), maxMessageRefs)]
}

func (w *Worker) readMessage(ctx context.Context, id int64) (store.RecordingMessage, bool, error) {
	m, exists, err := w.st.ReadRecordingMessage(ctx, id)
	if err != nil || !exists || m.SourceType != "beeper" || m.BodyHTML != "" {
		return m, exists, err
	}
	raw, err := w.st.GetMessageRawContext(ctx, id)
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, rawmessage.ErrInvalid) {
		return m, exists, nil
	}
	if err != nil {
		return m, exists, err
	}
	var message wire.Message
	if json.Unmarshal(raw, &message) == nil {
		m.BodyHTML = beeper.MessageHTML(&message)
	}
	return m, exists, nil
}

func referenceInputs(m store.RecordingMessage, refs []Ref) ([]store.RecordingReferenceInput, error) {
	inputs := make([]store.RecordingReferenceInput, 0, len(refs))
	for _, r := range refs {
		sent := ""
		occ := docbankmedia.Occurrence{Ref: "msgvault:" + digest(strings.Join([]string{m.ArchiveUID, m.SourceType, m.SourceIdentifier, m.SourceMessageID, r.RouteKey}, "\x00"))}
		if m.SentAt != nil {
			sent = m.SentAt.UTC().Format(time.RFC3339Nano)
			occ.Message = mediasubmit.MediaTimestamp(jsontext.Value(textutil.JSONString(sent)))
		}
		occ.Revision = digest(r.ReferenceSHA256() + "\x00" + sent)
		encoded, err := json.Marshal(occ)
		if err != nil {
			return nil, err
		}
		inputs = append(inputs, store.RecordingReferenceInput{RouteKey: r.RouteKey, RefSHA256: r.ReferenceSHA256(), OccurrenceJSON: string(encoded)})
	}
	return inputs, nil
}

func (w *Worker) reconcile(ctx context.Context, m store.RecordingMessage) error {
	inputs, err := referenceInputs(m, messageRefs(m, w.allowed))
	if err != nil {
		return err
	}
	return w.st.ReconcileRecordingReferences(ctx, w.destination, m.ID, m.Live, inputs)
}

func (w *Worker) RunBatch(ctx context.Context) error {
	var examined, pages, attempted int
	start := time.Now()
	policy := digest("discovery-v6\x00" + strings.Join(w.origins, "\x00"))
	for pages < 50 && time.Since(start) < 20*time.Second {
		var before, cursor store.RecordingReferenceCursor
		var page store.ChangedMessagePage
		if err := w.gated(ctx, func() error {
			var err error
			before, err = w.st.LoadRecordingReferenceCursor(ctx, w.destination)
			if err != nil {
				return err
			}
			cursor = before
			if cursor.Policy != policy {
				cursor = store.RecordingReferenceCursor{Policy: policy}
			}
			page, err = w.st.ListChangedMessages(ctx, cursor.FeedCursor(), 200)
			return err
		}); err != nil {
			return err
		}
		complete := true
		for _, changed := range page.Messages {
			if time.Since(start) >= 20*time.Second {
				complete = false
				break
			}
			if err := w.gated(ctx, func() error {
				m, exists, err := w.readMessage(ctx, changed.ID)
				if err != nil {
					return err
				}
				if exists {
					return w.reconcile(ctx, m)
				}
				return nil
			}); err != nil {
				return err
			}
			examined++
			cursor.At, cursor.AfterID, cursor.AfterRow = changed.ContentChangedAt, changed.ID, true
		}
		more := complete && len(page.Messages) == 200
		if complete && !more && !page.CompleteThrough.IsZero() {
			cursor.At, cursor.AfterID, cursor.AfterRow = page.CompleteThrough, 0, false
		}
		var swapped bool
		if err := w.gated(ctx, func() error {
			var err error
			swapped, err = w.st.AdvanceRecordingReferenceCursor(ctx, w.destination, before, cursor)
			return err
		}); err != nil {
			return err
		}
		pages++
		if !more || !swapped {
			break
		}
	}
	var claims []store.RecordingReferenceClaim
	if err := w.gated(ctx, func() error {
		var err error
		claims, err = w.st.ClaimRecordingReferences(ctx, w.destination, time.Now().UTC(), 20)
		return err
	}); err != nil {
		return err
	}
	var deliveryErr error
	for _, claim := range claims {
		if err := w.deliver(ctx, claim); err != nil {
			deliveryErr = errors.Join(deliveryErr, fmt.Errorf("recording reference message %d route %s: %w", claim.MessageID, claim.RouteKey, err))
		}
		attempted++
	}
	if w.logger != nil {
		w.logger.Debug("Recording reference pass", "examined", examined, "pages", pages, "attempted", attempted)
	}
	return deliveryErr
}

func (w *Worker) deliver(ctx context.Context, claim store.RecordingReferenceClaim) error {
	var ref Ref
	var occurrence docbankmedia.Occurrence
	var rebuildable, recoverReceipt, marked bool
	var now time.Time
	if err := w.gated(ctx, func() error {
		m, exists, err := w.readMessage(ctx, claim.MessageID)
		if err != nil {
			return err
		}
		if exists && m.Live {
			for _, r := range messageRefs(m, w.allowed) {
				if r.RouteKey == claim.RouteKey && r.ReferenceSHA256() == claim.RefSHA256 {
					ref, rebuildable = r, true
					break
				}
			}
		}
		recoverReceipt = claim.State == "uncertain" && (!rebuildable || strings.HasPrefix(claim.ErrorCode, "receipt_"))
		if claim.State == "uncertain" {
			switch claim.ErrorCode {
			case "unauthorized", "forbidden", "validation", "bad_request", "conflict", "not_found", "http_error":
				recoverReceipt = true
			}
		}
		now = time.Now().UTC()
		if rebuildable && !recoverReceipt {
			if err := json.Unmarshal([]byte(claim.OccurrenceJSON), &occurrence); err != nil {
				return errors.New("invalid recording reference occurrence")
			}
			marked, err = w.st.MarkRecordingReferenceSending(ctx, claim, now)
			return err
		}
		return nil
	}); err != nil {
		return err
	}
	result := store.RecordingReferenceResult{State: claim.State, NextActionAt: now.Add(5 * time.Minute), LastSendAt: claim.LastSendAt, RetryCount: claim.RetryCount}
	var receipt docbankmedia.Receipt
	var err error
	requestCtx, cancel := context.WithTimeout(ctx, referenceRequestTimeout)
	defer cancel()
	switch {
	case rebuildable && !recoverReceipt:
		if !marked {
			return nil
		}
		result.State, result.LastSendAt = "uncertain", &now
		receipt, err = w.client.SubmitReference(requestCtx, docbankmedia.ReferenceRequest{OperationID: claim.OperationID, ReferenceURL: ref.Reference, CanonicalURL: ref.Canonical, Acquire: false, Occurrence: occurrence})
		if err == nil {
			result.State = "retained"
		} else {
			result.ErrorCode = docbankmedia.ErrorCode(err)
			result.RetryCount++
			httpErr, isHTTP := errors.AsType[*docbankmedia.HTTPError](err)
			switch {
			case errors.Is(err, docbankmedia.ErrCredentialUnavailable), errors.Is(err, docbankmedia.ErrInvalidRequest):
				result.LastSendAt = claim.LastSendAt
				if claim.State != "uncertain" {
					result.State = "pending"
				}
			case result.ErrorCode == "capability_unavailable":
				delay := 5 * time.Minute
				for n := 1; n < result.RetryCount && delay < time.Hour; n++ {
					delay *= 2
				}
				result.NextActionAt = now.Add(min(delay, time.Hour))
			case isHTTP && !httpErr.Retryable():
				if claim.State != "uncertain" {
					result.State = "blocked"
				}
			}
		}
	case recoverReceipt:
		receipt, err = w.client.OperationReceipt(requestCtx, claim.OperationID)
		if err == nil {
			result.State = "withdrawn"
			if rebuildable {
				result.State = "retained"
			}
		} else {
			result.ErrorCode = docbankmedia.ErrorCode(err)
			if !docbankmedia.IsNotFound(err) {
				result.ErrorCode = "receipt_" + result.ErrorCode
			}
			if docbankmedia.IsNotFound(err) && claim.LastSendAt != nil && !now.Before(claim.LastSendAt.Add(referenceRequestTimeout+5*time.Minute)) {
				result.State, result.ErrorCode = "withdrawn", "receipt_not_found"
				if rebuildable {
					result.State, result.NextActionAt = "pending", now
				}
			}
		}
	default:
		result.State = "withdrawn"
	}
	if err == nil {
		result.SourceID, result.OccurrenceID, result.Outcome, result.CoverageState = receipt.SourceID, receipt.OccurrenceID, receipt.Outcome, receipt.CoverageState
	}
	return w.gated(ctx, func() error {
		current, exists, err := w.readMessage(ctx, claim.MessageID)
		if err != nil {
			return err
		}
		inputs, err := referenceInputs(current, messageRefs(current, w.allowed))
		if err != nil {
			return err
		}
		applied, err := w.st.FinishRecordingReference(ctx, claim, result, exists && current.Live, inputs)
		if err != nil {
			return err
		}
		if !applied {
			return nil
		}
		if w.logger != nil {
			w.logger.Info("Recording reference delivery", "message_id", claim.MessageID, "route_key", claim.RouteKey, "state", result.State, "error_code", result.ErrorCode, "source_id", result.SourceID, "occurrence_id", result.OccurrenceID, "outcome", result.Outcome, "coverage_state", result.CoverageState)
		}
		return nil
	})
}
