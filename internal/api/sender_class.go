package api

import (
	"context"
	"strings"

	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/senderauth"
	"go.kenn.io/msgvault/internal/senderclass"
	"go.kenn.io/msgvault/internal/sourcescope"
	"go.kenn.io/msgvault/internal/store"
)

type messageSenderEvidenceReader interface {
	MessageSenderEvidenceContext(ctx context.Context, messageIDs []int64, sourceIDs []int64) (map[int64]store.MessageSenderEvidence, error)
}

func soleFromEmail(from []query.Address) string {
	if len(from) != 1 {
		return ""
	}
	return from[0].Email
}

type senderRow struct {
	id, sourceID      int64
	messageType, from string
	auth              **senderauth.Verdict
	readout           *senderclass.Readout
}

func (m *MessageSummary) senderRow() senderRow {
	return senderRow{m.ID, m.SourceID, m.MessageType, m.FromEmail, &m.SenderAuth, &m.Readout}
}

func (s *Server) summarySenders(ctx context.Context, messages []MessageSummary) {
	rows := make([]senderRow, len(messages))
	for i := range messages {
		rows[i] = messages[i].senderRow()
	}
	s.fillSenders(ctx, rows)
}

func (s *Server) querySenders(ctx context.Context, messages []query.MessageSummary) {
	rows := make([]senderRow, len(messages))
	for i := range messages {
		m := &messages[i]
		rows[i] = senderRow{m.ID, m.SourceID, m.MessageType, m.FromEmail, &m.SenderAuth, &m.Readout}
	}
	s.fillSenders(ctx, rows)
}

// fillSenders runs after authorization. Incoming restrictions hide outgoing
// history, so those requests can only see the per-message authentication.
func (s *Server) fillSenders(ctx context.Context, rows []senderRow) {
	ids := make([]int64, len(rows))
	for i, row := range rows {
		ids[i] = row.id
		*row.auth = s.senderAuth(ctx, row.id, row.sourceID, row.messageType, row.from)
		*row.readout = senderclass.UnavailableReadout()
	}
	reader, ok := s.store.(messageSenderEvidenceReader)
	if !ok || len(rows) == 0 || sourcescope.IncomingRestricted(ctx) {
		return
	}
	evidence, err := reader.MessageSenderEvidenceContext(ctx, ids, sourcescope.IDs(ctx))
	if err != nil {
		s.logger.Warn("failed to read sender class evidence", "error", err)
		return
	}
	for _, row := range rows {
		e := evidence[row.id]
		if e.SourceIsFromMe {
			*row.readout = senderclass.ReadoutFor(true, senderclass.AuthNone, "")
		} else if e.Relationship != nil && strings.EqualFold(e.Address, strings.TrimSpace(row.from)) {
			*row.readout = senderclass.ReadoutFor(false, senderClassAuth(*row.auth), senderclass.Relationship(e.Relationship.Relationship))
		}
	}
}

// senderClassAuth reads only an aligned DMARC pass (Verified) as authenticated;
// an explicit DMARC or DKIM failure is a failure, and anything else is no evidence.
func senderClassAuth(verdict *senderauth.Verdict) senderclass.AuthState {
	switch {
	case verdict == nil:
		return senderclass.AuthNone
	case verdict.Verified:
		return senderclass.AuthPass
	case verdict.DMARC == "fail" || verdict.DKIM == "fail":
		return senderclass.AuthFail
	default:
		return senderclass.AuthNone
	}
}
