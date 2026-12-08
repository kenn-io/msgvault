package store

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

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
	// recorded is the archive time of a message a promise cites, in
	// microseconds. It stands alone: a promise does not cite a provider ID.
	recorded int64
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
// explains why a value lost support. The next people sweep of the person
// records the source-deleted status and retires values from the person sweep
// change journal, as it does for any deleted message.
//
// Running after the DELETE closes the race with a concurrent sweep commit; see
// checkCitedMessageTx.
func (s *Store) eraseDeletedMessageEvidence(ctx context.Context, q ConversationPolicyTx) error {
	citations, err := s.archiveEvidenceCitations(ctx, q)
	if err != nil || len(citations) == 0 {
		return err
	}
	messageIDs := make([]int64, 0, len(citations))
	for id := range citations {
		messageIDs = append(messageIDs, id)
	}
	slices.Sort(messageIDs)
	var erase []int64
	for chunk := range slices.Chunk(messageIDs, personFactEvidenceEraseChunk) {
		live, err := s.liveCitedMessages(ctx, q, chunk)
		if err != nil {
			return err
		}
		for _, messageID := range chunk {
			for _, citation := range citations[messageID] {
				// A numeric ID alone is not enough: SQLite reuses the highest
				// row ID after it is deleted, so a later import can hold it.
				if !slices.Contains(live[messageID], citation.cited) {
					erase = append(erase, citation.evidenceID)
				}
			}
		}
	}
	for chunk := range slices.Chunk(erase, personFactEvidenceEraseChunk) {
		if _, err := q.ExecContext(ctx, s.dialect.Rebind(
			`UPDATE person_fact_evidence SET excerpt = '', source_url = ''
			 WHERE id IN (`+placeholders(len(chunk))+`)`), int64sToAny(chunk)...); err != nil {
			return fmt.Errorf("erase person fact evidence text: %w", err)
		}
	}
	return nil
}

// archiveEvidenceCitations maps cited message IDs to the archive evidence rows
// that still quote them. The message is encoded in source_ref, so rows are
// decoded here; a ref that does not decode names no message to check.
func (s *Store) archiveEvidenceCitations(
	ctx context.Context, q ConversationPolicyTx,
) (map[int64][]archiveEvidenceCitation, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT id, source_ref, source_version, recorded_time FROM person_fact_evidence
		WHERE source_class = 'archive' AND (excerpt <> '' OR source_url <> '')`)
	if err != nil {
		return nil, fmt.Errorf("list archive person fact evidence: %w", err)
	}
	defer func() { _ = rows.Close() }()
	citations := map[int64][]archiveEvidenceCitation{}
	for rows.Next() {
		var id int64
		var sourceRef, sourceVersion string
		var recorded requiredTimestamp
		if err := rows.Scan(&id, &sourceRef, &sourceVersion, &recorded); err != nil {
			return nil, fmt.Errorf("scan archive person fact evidence: %w", err)
		}
		messageID, cited, ok := decodeCommitmentCitation(sourceRef, sourceVersion, recorded.Time)
		if !ok {
			ref, err := peoplesweep.DecodePersonSweepEvidenceRef(sourceRef)
			if err != nil {
				continue
			}
			messageID, cited = ref.MessageID, citedMessage{sourceID: ref.SourceID, sourceMessageID: ref.SourceMessageID}
		}
		citations[messageID] = append(citations[messageID], archiveEvidenceCitation{evidenceID: id, cited: cited})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate archive person fact evidence: %w", err)
	}
	return citations, nil
}

// decodeCommitmentCitation reads the message a promise quote cites. Its
// source reference holds the message ID, and the evidence records when the
// message was archived. A provider ID is not part of the citation: an IMAP
// rekey changes it and keeps the row.
func decodeCommitmentCitation(sourceRef, sourceVersion string, recorded time.Time) (int64, citedMessage, bool) {
	idText, ok := strings.CutPrefix(sourceRef, personfacts.CommitmentMessageRefPrefix)
	if !ok || !strings.HasPrefix(sourceVersion, commitmentBodyVersionPrefix) {
		return 0, citedMessage{}, false
	}
	messageID, err := strconv.ParseInt(idText, 10, 64)
	if err != nil {
		return 0, citedMessage{}, false
	}
	return messageID, citedMessage{recorded: personFactPortableTime(recorded).UnixMicro()}, true
}

// liveCitedMessages returns the coordinates each existing message answers to:
// its current source and provider ID, the ones it had before a source merge
// moved it, and the first ID a later sync rekeyed, since evidence recorded
// before the merge or the rekey cites those.
func (s *Store) liveCitedMessages(
	ctx context.Context, q SQLReader, messageIDs []int64,
) (map[int64][]citedMessage, error) {
	query := `
		SELECT m.id, m.source_id, COALESCE(m.source_message_id, ''),
		       COALESCE(sm.original_source_id, 0), COALESCE(sm.original_message_id, ''), m.archived_at,
		       COALESCE(mf.source_id, 0), COALESCE(mf.source_message_id, '')
		FROM messages m
		LEFT JOIN source_merge_messages sm ON sm.message_id = m.id
		LEFT JOIN message_first_ids mf ON mf.message_id = m.id
		WHERE m.id IN (` + placeholders(len(messageIDs)) + `)`
	rows, err := q.QueryContext(ctx, s.dialect.Rebind(query), int64sToAny(messageIDs)...)
	if err != nil {
		return nil, fmt.Errorf("match messages cited by person fact evidence: %w", err)
	}
	defer func() { _ = rows.Close() }()
	live := map[int64][]citedMessage{}
	for rows.Next() {
		var id int64
		var current, original, first citedMessage
		var archived requiredTimestamp
		if err := rows.Scan(&id, &current.sourceID, &current.sourceMessageID,
			&original.sourceID, &original.sourceMessageID, &archived,
			&first.sourceID, &first.sourceMessageID); err != nil {
			return nil, fmt.Errorf("scan message cited by person fact evidence: %w", err)
		}
		live[id] = append(live[id], current, citedMessage{recorded: personFactPortableTime(archived.Time).UnixMicro()})
		for _, earlier := range []citedMessage{original, first} {
			if earlier.sourceID != 0 {
				live[id] = append(live[id], earlier)
			}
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
	live, err := s.liveCitedMessages(ctx, tx.callerTransaction(), []int64{ref.MessageID})
	if err != nil {
		return err
	}
	cited := citedMessage{sourceID: ref.SourceID, sourceMessageID: ref.SourceMessageID}
	if !slices.Contains(live[ref.MessageID], cited) {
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
	messageIDs := make([]int64, 0, len(byMessage))
	for id := range byMessage {
		messageIDs = append(messageIDs, id)
	}
	slices.Sort(messageIDs)
	var deleted []int
	for chunk := range slices.Chunk(messageIDs, personFactEvidenceEraseChunk) {
		live, err := s.liveCitedMessages(ctx, q, chunk)
		if err != nil {
			return nil, err
		}
		for _, messageID := range chunk {
			for _, check := range byMessage[messageID] {
				if !slices.Contains(live[messageID], check.cited) {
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
