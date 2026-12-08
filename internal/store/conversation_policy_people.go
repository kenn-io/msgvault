package store

import (
	"context"

	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/personfacts"
)

// Eligibility is an independent, live dimension. A source reimport status may
// restore source support, but cannot restore permission to use a cold room.
func (s *Store) personFactConversationEligibleTx(ctx context.Context, tx *loggedTx, input personfacts.EvidenceInput) (bool, error) {
	if input.SourceClass != personfacts.EvidenceArchive {
		return true, nil
	}
	ref, err := peoplesweep.DecodePersonSweepEvidenceRef(input.SourceRef)
	if err == nil {
		// Policy excludes evidence only when its cited message exists in a
		// non-Full room. A hard-deleted message (source removal or GC) is
		// retired as source-deleted by the people sweep, not conversation-cold.
		var eligible bool
		err = tx.QueryRowContext(ctx, `SELECT NOT EXISTS(SELECT 1 FROM messages m WHERE m.id=? AND m.source_id=? AND NOT (`+FullMessageWhere("m")+`))`, ref.MessageID, ref.SourceID).Scan(&eligible)
		return eligible, err
	}
	// Unsupported archive evidence belongs to another aligner.
	return true, nil
}
