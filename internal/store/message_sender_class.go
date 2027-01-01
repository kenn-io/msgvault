package store

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"go.kenn.io/msgvault/internal/store/sqltrace"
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

// MessageSenderEvidenceContext reads authorized senders and their exact-address
// relationships in one snapshot. A nil source scope admits all sources.
func (s *Store) MessageSenderEvidenceContext(ctx context.Context, messageIDs []int64, sourceIDs []int64) (map[int64]MessageSenderEvidence, error) {
	result := make(map[int64]MessageSenderEvidence, len(messageIDs))
	if len(messageIDs) == 0 || sourceIDs != nil && len(sourceIDs) == 0 {
		return result, nil
	}
	ctx, release, err := s.BeginReadSnapshotContext(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	var addresses []string
	err = s.withReadSnapshotContext(ctx, func(tx *loggedTx) error {
		// queryInChunksContext formats its template with Sprintf. Preserve LIKE wildcards.
		ownership := strings.ReplaceAll(s.senderNativeOwnershipSQL(), "%", "%%")
		return queryInChunksContext(ctx, tx, messageIDs, nil, `SELECT m.id, m.source_id, COALESCE((`+ownership+`), FALSE),
            COALESCE((SELECT CASE WHEN COUNT(*)=1 THEN MIN(`+senderRecipientAddress+`) ELSE '' END
            FROM message_recipients mr WHERE mr.message_id=m.id AND mr.recipient_type='from'), '')
            FROM messages m JOIN sources src ON src.id=m.source_id WHERE m.id IN (%s)`, func(rows *sqltrace.Rows) error {
			var id, sourceID int64
			var row MessageSenderEvidence
			if err := rows.Scan(&id, &sourceID, &row.SourceIsFromMe, &row.Address); err != nil {
				return err
			}
			if sourceIDs != nil && !slices.Contains(sourceIDs, sourceID) {
				return nil
			}
			result[id] = row
			// SQLite LOWER cannot match non-ASCII uppercase addresses.
			if !row.SourceIsFromMe && row.Address == strings.ToLower(row.Address) && validSenderRelationshipAddress(row.Address) {
				addresses = append(addresses, row.Address)
			}
			return nil
		})
	})
	if err != nil {
		return nil, fmt.Errorf("read message sender evidence: %w", err)
	}
	slices.Sort(addresses)
	relationships := map[string]SenderRelationshipEvidence{}
	batchSize := MaxSenderRelationshipAddresses
	if s.senderRelationshipBatchSizeOverride > 0 {
		batchSize = s.senderRelationshipBatchSizeOverride
	}
	for batch := range slices.Chunk(slices.Compact(addresses), batchSize) {
		evidence, err := s.SenderRelationships(ctx, batch, sourceIDs)
		if errors.Is(err, ErrSenderRelationshipLimit) {
			// Give each address the same history budget as a detail read.
			if len(batch) > 1 {
				for _, address := range batch {
					single, err := s.SenderRelationships(ctx, []string{address}, sourceIDs)
					if errors.Is(err, ErrSenderRelationshipLimit) {
						continue
					}
					if err != nil {
						return nil, err
					}
					maps.Copy(relationships, single)
				}
			}
			continue
		}
		if err != nil {
			return nil, err
		}
		maps.Copy(relationships, evidence)
	}
	for id, row := range result {
		if evidence, found := relationships[row.Address]; found && !row.SourceIsFromMe {
			row.Relationship = &evidence
			result[id] = row
		}
	}
	return result, nil
}
