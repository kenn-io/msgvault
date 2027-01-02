package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/personfacts"
)

// personFactEvidenceEraseChunk bounds the IDs bound into one statement, well
// under the SQLite and PostgreSQL parameter limits.
const personFactEvidenceEraseChunk = 500

// citedMessage is the archive message an evidence row quotes, as recorded in
// its person-sweep source reference.
type citedMessage struct {
	sourceID        int64
	sourceMessageID string
}

type archiveEvidenceCitation struct {
	evidenceID int64
	cited      citedMessage
}

// eraseDeletedMessageEvidence erases the message text that archive evidence
// quoted from messages that no longer exist. Every hard-delete path calls it in
// its delete transaction after the DELETE, and setup calls it once for deletes
// that ran before erasure existed.
//
// Evidence rows are otherwise immutable. Erasing is the one exception: excerpt
// and source_url become empty, and everything else stays, so the ledger still
// explains why a value lost support. Source removal and purge refresh affected facts; other delete paths are
// reflected at the next resolution or people sweep.
//
// Running after the DELETE closes the race with a concurrent sweep commit; see
// checkCitedMessageTx.
func (s *Store) eraseDeletedMessageEvidence(ctx context.Context, q ConversationPolicyTx) error {
	_, err := s.eraseAndFindDeletedMessageEvidence(ctx, q, 0)
	return err
}

func (s *Store) eraseAndFindDeletedMessageEvidence(ctx context.Context, q ConversationPolicyTx, sourceID int64) ([]int64, error) {
	citations, err := s.archiveEvidenceCitations(ctx, q)
	if err != nil || len(citations) == 0 {
		return nil, err
	}
	messageIDs := slices.Sorted(maps.Keys(citations))
	var erase, affected []int64
	for chunk := range slices.Chunk(messageIDs, personFactEvidenceEraseChunk) {
		live, err := s.liveCitedMessages(ctx, q, chunk)
		if err != nil {
			return nil, err
		}
		for _, messageID := range chunk {
			for _, citation := range citations[messageID] {
				// A numeric ID alone is not enough: SQLite reuses the highest
				// row ID after it is deleted, so a later import can hold it.
				matched, err := s.matchesCitation(ctx, q, messageID, live[messageID], citation.cited)
				if err != nil {
					return nil, err
				}
				if !matched {
					erase = append(erase, citation.evidenceID)
					if sourceID == 0 || citation.cited.sourceID == sourceID {
						affected = append(affected, citation.evidenceID)
					}
				}
			}
		}
	}
	for chunk := range slices.Chunk(erase, personFactEvidenceEraseChunk) {
		if _, err := q.ExecContext(ctx, s.dialect.Rebind(
			`UPDATE person_fact_evidence SET excerpt = '', source_url = ''
			 WHERE (excerpt <> '' OR source_url <> '') AND id IN (`+placeholders(len(chunk))+`)`), int64sToAny(chunk)...); err != nil {
			return nil, fmt.Errorf("erase person fact evidence text: %w", err)
		}
	}
	return affected, nil
}

// archiveEvidenceCitations maps cited message IDs to the archive evidence rows
// that cite them. The message is encoded in source_ref, so rows are
// decoded here; a ref that does not decode names no message to check.
func (s *Store) archiveEvidenceCitations(
	ctx context.Context, q ConversationPolicyTx,
) (map[int64][]archiveEvidenceCitation, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT id, source_ref FROM person_fact_evidence
		WHERE source_class = 'archive'`)
	if err != nil {
		return nil, fmt.Errorf("list archive person fact evidence: %w", err)
	}
	defer func() { _ = rows.Close() }()
	citations := map[int64][]archiveEvidenceCitation{}
	for rows.Next() {
		var id int64
		var sourceRef string
		if err := rows.Scan(&id, &sourceRef); err != nil {
			return nil, fmt.Errorf("scan archive person fact evidence: %w", err)
		}
		ref, err := peoplesweep.DecodePersonSweepEvidenceRef(sourceRef)
		if err != nil {
			continue
		}
		citations[ref.MessageID] = append(citations[ref.MessageID], archiveEvidenceCitation{
			evidenceID: id,
			cited:      citedMessage{sourceID: ref.SourceID, sourceMessageID: ref.SourceMessageID},
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate archive person fact evidence: %w", err)
	}
	return citations, nil
}

func (s *Store) liveCitation(ctx context.Context, q SQLReader, ref peoplesweep.EvidenceRef) (bool, error) {
	live, err := s.liveCitedMessages(ctx, q, []int64{ref.MessageID})
	if err != nil {
		return false, err
	}
	return s.matchesCitation(ctx, q, ref.MessageID, live[ref.MessageID], citedMessage{sourceID: ref.SourceID, sourceMessageID: ref.SourceMessageID})
}

func (s *Store) matchesCitation(ctx context.Context, q SQLReader, messageID int64, coords []citedMessage, cited citedMessage) (bool, error) {
	if slices.Contains(coords, cited) {
		return true, nil
	}
	// A second merge replaces the intermediate archive ID. Only accept
	// citations on the path from the recorded original to the current source.
	if len(coords) != 2 {
		return false, nil
	}
	current, original := coords[0], coords[1]
	chain, err := s.sourceMergeChainTx(ctx, q, original.sourceID)
	if err != nil {
		return false, err
	}
	i := slices.Index(chain, cited.sourceID)
	if i <= 0 || i >= slices.Index(chain, current.sourceID) {
		return false, nil
	}
	archiveID := fmt.Sprintf("msgvault-archive:%d:%d", chain[i-1], messageID)
	id := cited.sourceMessageID
	for strings.HasSuffix(id, ":archive") {
		id = strings.TrimSuffix(id, ":archive")
	}
	return cited.sourceMessageID == original.sourceMessageID || id == archiveID, nil
}

// sourceMergeChainTx returns the source and every source it was merged into,
// directly or through others.
func (s *Store) sourceMergeChainTx(ctx context.Context, q SQLReader, source int64) ([]int64, error) {
	chain := []int64{source}
	for current := source; len(chain) < 64; {
		var next int64
		err := q.QueryRowContext(ctx, s.dialect.Rebind(`SELECT into_source_id FROM source_merges WHERE from_source_id=?`), current).Scan(&next)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return nil, err
		}
		if slices.Contains(chain, next) {
			break
		}
		chain = append(chain, next)
		current = next
	}
	return chain, nil
}

// liveCitedMessages returns the coordinates each existing message answers to:
// its current source and provider ID, and the ones it had before a source
// merge moved it, since evidence recorded before the merge cites those.
func (s *Store) liveCitedMessages(
	ctx context.Context, q SQLReader, messageIDs []int64,
) (map[int64][]citedMessage, error) {
	return s.citedMessages(ctx, q, messageIDs, "")
}

// Sweep detail can quote only a live message in its current Full conversation.
func (s *Store) visibleCitedMessages(ctx context.Context, q SQLReader, messageIDs []int64) (map[int64][]citedMessage, error) {
	if len(messageIDs) == 0 {
		return map[int64][]citedMessage{}, nil
	}
	return s.citedMessages(ctx, q, messageIDs,
		" AND m.deleted_at IS NULL AND "+FullMessageWhere("m"))
}

func (s *Store) citedMessages(ctx context.Context, q SQLReader, messageIDs []int64, extraWhere string) (map[int64][]citedMessage, error) {
	query := `
		SELECT m.id, m.source_id, COALESCE(m.source_message_id, ''),
		       COALESCE(sm.original_source_id, 0), COALESCE(sm.original_message_id, '')
		FROM messages m
		LEFT JOIN source_merge_messages sm ON sm.message_id = m.id
		WHERE m.id IN (` + placeholders(len(messageIDs)) + `)` + extraWhere
	rows, err := q.QueryContext(ctx, s.dialect.Rebind(query), int64sToAny(messageIDs)...)
	if err != nil {
		return nil, fmt.Errorf("match messages cited by person fact evidence: %w", err)
	}
	defer func() { _ = rows.Close() }()
	live := map[int64][]citedMessage{}
	for rows.Next() {
		var id int64
		var current, original citedMessage
		if err := rows.Scan(&id, &current.sourceID, &current.sourceMessageID,
			&original.sourceID, &original.sourceMessageID); err != nil {
			return nil, fmt.Errorf("scan message cited by person fact evidence: %w", err)
		}
		live[id] = append(live[id], current)
		if original.sourceID != 0 {
			live[id] = append(live[id], original)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate messages cited by person fact evidence: %w", err)
	}
	return live, nil
}

func int64sToAny(values []int64) []any {
	out := make([]any, len(values))
	for i, value := range values {
		out[i] = value
	}
	return out
}

// fenceMessageDeleteTx makes a PostgreSQL transaction that is about to delete
// messages wait for sweep commits, which hold the sync maintenance gate, and
// keeps new ones out until it commits. Call it before the transaction touches
// messages. RemoveSourceSerialized and channel purge get the same fence from
// BeginExclusive. SHARE ROW EXCLUSIVE conflicts with the gate and with itself,
// so two deletes queue instead of sharing the lock.
func (s *Store) fenceMessageDeleteTx(ctx context.Context, q contextStatementQuerier) error {
	if !s.IsPostgreSQL() {
		return nil
	}
	if _, err := q.ExecContext(ctx, "LOCK TABLE sync_runs IN SHARE ROW EXCLUSIVE MODE"); err != nil {
		return fmt.Errorf("fence message delete: %w", err)
	}
	return nil
}

// checkCitedMessageTx refuses archive evidence whose message is gone. The sweep
// checks the message before its commit transaction, so a delete can land in
// between; without this check, evidence written after the delete's erase pass
// would keep the deleted text. It applies the erase pass's identity rule, so a
// message that took over the deleted one's row ID does not count.
//
// The check takes no row lock. SQLite serializes writers. On PostgreSQL the
// caller holds the sync maintenance gate, which source removal, channel purge,
// and dedup deletes wait on before they touch messages, so none of them can
// delete the message between this check and the commit.
func (s *Store) checkCitedMessageTx(
	ctx context.Context, tx *loggedTx, input personfacts.EvidenceInput,
) error {
	if input.SourceClass != personfacts.EvidenceArchive {
		return nil
	}
	ref, err := peoplesweep.DecodePersonSweepEvidenceRef(input.SourceRef)
	if err != nil {
		return nil //nolint:nilerr // A ref that does not decode cites no message to check.
	}
	matched, err := s.liveCitation(ctx, tx.callerTransaction(), ref)
	if err != nil {
		return err
	}
	if !matched {
		return fmt.Errorf("person fact evidence cites deleted message %d", ref.MessageID)
	}
	return nil
}

// findDeletedEvidenceIndices returns the positions of archive evidence items
// whose cited message no longer exists, using the same live-coordinate rule as
// eraseDeletedMessageEvidence.
func (s *Store) findDeletedEvidenceIndices(
	ctx context.Context, q SQLReader, pending bool, n int, refAt func(int) (string, bool),
) ([]int, error) {
	if !pending || n == 0 {
		return nil, nil
	}
	type pendingCheck struct {
		index int
		cited citedMessage
	}
	byMessage := map[int64][]pendingCheck{}
	for i := range n {
		sourceRef, check := refAt(i)
		if !check {
			continue
		}
		ref, err := peoplesweep.DecodePersonSweepEvidenceRef(sourceRef)
		if err != nil {
			continue
		}
		byMessage[ref.MessageID] = append(byMessage[ref.MessageID], pendingCheck{
			index: i,
			cited: citedMessage{sourceID: ref.SourceID, sourceMessageID: ref.SourceMessageID},
		})
	}
	if len(byMessage) == 0 {
		return nil, nil
	}
	messageIDs := slices.Sorted(maps.Keys(byMessage))
	var deleted []int
	for chunk := range slices.Chunk(messageIDs, personFactEvidenceEraseChunk) {
		live, err := s.liveCitedMessages(ctx, q, chunk)
		if err != nil {
			return nil, err
		}
		for _, messageID := range chunk {
			for _, check := range byMessage[messageID] {
				matched, err := s.matchesCitation(ctx, q, messageID, live[messageID], check.cited)
				if err != nil {
					return nil, err
				}
				if !matched {
					deleted = append(deleted, check.index)
				}
			}
		}
	}
	return deleted, nil
}

// redactDeletedMessageEvidence clears excerpt and source_url in memory for
// archive evidence rows citing permanently deleted messages while deferred
// evidence erasure is still pending.
func (s *Store) redactDeletedMessageEvidence(
	ctx context.Context, q SQLReader, pending bool, evidence []personfacts.Evidence,
) error {
	deleted, err := s.findDeletedEvidenceIndices(ctx, q, pending, len(evidence), func(i int) (string, bool) {
		in := evidence[i].Input
		if in.SourceClass != personfacts.EvidenceArchive || (in.Excerpt == "" && in.SourceURL == "") {
			return "", false
		}
		return in.SourceRef, true
	})
	if err != nil {
		return err
	}
	for _, i := range deleted {
		evidence[i].Input.Excerpt = ""
		evidence[i].Input.SourceURL = ""
	}
	return nil
}

// redactDeletedMessageBriefEvidence clears source_url in memory for brief
// evidence pointers citing permanently deleted messages while deferred
// evidence erasure is still pending.
func (s *Store) redactDeletedMessageBriefEvidence(
	ctx context.Context, q SQLReader, pending bool, pointers []PersonBriefEvidencePointer,
) error {
	deleted, err := s.findDeletedEvidenceIndices(ctx, q, pending, len(pointers), func(i int) (string, bool) {
		if pointers[i].SourceURL == "" {
			return "", false
		}
		return pointers[i].SourceRef, true
	})
	if err != nil {
		return err
	}
	for _, i := range deleted {
		pointers[i].SourceURL = ""
	}
	return nil
}
