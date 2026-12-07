package api

import (
	"context"
	"strings"

	"go.kenn.io/msgvault/internal/senderauth"
	"go.kenn.io/msgvault/internal/senderclass"
	"go.kenn.io/msgvault/internal/sourcescope"
	"go.kenn.io/msgvault/internal/store"
)

type messageSenderEvidenceReader interface {
	MessageSenderEvidenceContext(ctx context.Context, messageID int64, sourceIDs []int64) (store.MessageSenderEvidence, error)
}

// senderClass classifies the sender of a message already authorized for this
// request. from is the single displayed From address; any mismatch with the
// archived envelope leaves the evidence unavailable rather than borrowing it.
// Relationship evidence spans messages an incoming-sender restriction hides,
// so restricted reads report it unavailable.
func (s *Server) senderClass(ctx context.Context, id int64, from string, auth *senderauth.Verdict) senderclass.Readout {
	reader, ok := s.store.(messageSenderEvidenceReader)
	if !ok || sourcescope.IncomingRestricted(ctx) {
		return senderclass.UnavailableReadout()
	}
	evidence, err := reader.MessageSenderEvidenceContext(ctx, id, sourcescope.IDs(ctx))
	if err != nil {
		s.logger.Warn("failed to read sender class evidence", "message_id", id, "error", err)
		return senderclass.UnavailableReadout()
	}
	if evidence.SourceIsFromMe {
		return senderclass.ReadoutFor(true, senderclass.AuthNone, "")
	}
	if evidence.Relationship == nil || !strings.EqualFold(evidence.Address, strings.TrimSpace(from)) {
		return senderclass.UnavailableReadout()
	}
	return senderclass.ReadoutFor(false, senderClassAuth(auth), senderclass.Relationship(evidence.Relationship.Relationship))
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
