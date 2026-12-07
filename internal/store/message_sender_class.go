package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// MessageSenderEvidence holds the archive-owned inputs for one message's
// sender class. Address is the exact historical From envelope, empty when the
// message has none or more than one. Relationship is set only for that address.
// SourceIsFromMe is source-native ownership, never address-derived.
type MessageSenderEvidence struct {
	Address        string
	Relationship   *SenderRelationshipEvidence
	SourceIsFromMe bool
}

// MessageSenderEvidenceContext reads the message's sender and its relationship
// evidence in one snapshot. nil sourceIDs admits owner archive evidence; an
// empty non-nil slice admits none. Message bodies are not read.
func (s *Store) MessageSenderEvidenceContext(ctx context.Context, messageID int64, sourceIDs []int64) (MessageSenderEvidence, error) {
	var result MessageSenderEvidence
	if messageID <= 0 || (sourceIDs != nil && len(sourceIDs) == 0) {
		return result, errors.New("message sender evidence requires a message and readable sources")
	}
	ctx, release, err := s.BeginReadSnapshotContext(ctx)
	if err != nil {
		return result, err
	}
	defer release()
	err = s.withReadSnapshotContext(ctx, func(tx *loggedTx) error {
		var sourceID int64
		err := tx.QueryRowContext(ctx, `SELECT m.source_id, (`+s.senderNativeOwnershipSQL()+`),
			COALESCE((SELECT CASE WHEN COUNT(*)=1 THEN MIN(`+senderRecipientAddress+`) ELSE '' END
				FROM message_recipients mr WHERE mr.message_id=m.id AND mr.recipient_type='from'), '')
			FROM messages m JOIN sources src ON src.id=m.source_id WHERE m.id=?`, messageID).
			Scan(&sourceID, &result.SourceIsFromMe, &result.Address)
		if err != nil {
			return err
		}
		if sourceIDs != nil && !slices.Contains(sourceIDs, sourceID) {
			return errors.New("message sender not readable")
		}
		// SQLite LOWER cannot match non-ASCII uppercase addresses.
		if result.SourceIsFromMe || result.Address == "" || result.Address != strings.ToLower(result.Address) {
			return nil
		}
		relationships, err := s.SenderRelationshipsWithOptions(ctx, []string{result.Address}, SenderRelationshipOptions{AllowedSourceIDs: sourceIDs})
		if err != nil {
			return err
		}
		if evidence, found := relationships[result.Address]; found {
			result.Relationship = &evidence
		}
		return nil
	})
	if err != nil {
		return MessageSenderEvidence{}, fmt.Errorf("read message sender evidence: %w", err)
	}
	return result, nil
}
