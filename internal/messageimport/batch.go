package messageimport

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"

	"go.kenn.io/msgvault/internal/apiimport"
	"go.kenn.io/msgvault/internal/store"
)

// BatchOptions configures ImportBatch.
type BatchOptions struct {
	// AccountEmails are further addresses of the source's owner to confirm,
	// beside the source's own, as separate API requests naming them would.
	AccountEmails []string
	// Skipped reports a message that failed validation. The batch
	// continues past it.
	Skipped func(item int, err error)
}

// BatchResult counts what ImportBatch did.
type BatchResult struct {
	SourceID  int64
	Created   int
	Updated   int
	Unchanged int
	Invalid   int
}

// ImportBatch stores many messages of one source in a single sync run. Each
// message is validated, keyed and compared with the stored copy exactly as
// Import does. Source setup and identity confirmation run once, messages are
// written many to a transaction, and conversation stats are refreshed once
// for the batch: a transaction and a refresh per message make a long chat
// log slow to load.
func (i *Importer) ImportBatch(ctx context.Context, source MessageImportSource, messages []ImportedMessage, opts BatchOptions) (BatchResult, error) {
	var result BatchResult
	if i == nil || !i.base.Available() {
		return result, ErrUnavailable
	}
	source, err := normalizeSource(source)
	if err != nil {
		return result, err
	}
	imported, err := i.base.Import(ctx, apiimport.Item{
		Source: apiimport.Source{
			Type:         SourceType,
			Identifier:   source.Identifier,
			DisplayName:  source.DisplayName,
			AccountEmail: source.AccountEmail,
		},
		Write: func(ctx context.Context, st *store.Store, sourceID int64) (apiimport.Write, error) {
			for _, email := range opts.AccountEmails {
				if err := st.AddAccountIdentityAndRefreshMessageAttributionContext(
					ctx, sourceID, email, "account-email", ""); err != nil {
					return apiimport.Write{}, fmt.Errorf("confirm source identity: %w", err)
				}
			}
			err := writeBatch(ctx, st, sourceID, source.Identifier, messages, opts, &result)
			// Messages written before a failure or a stop request have
			// committed, so their conversations are refreshed regardless.
			if statsErr := st.RecomputeConversationStatsContext(context.WithoutCancel(ctx), sourceID); statsErr != nil {
				err = errors.Join(err, fmt.Errorf("recompute conversation stats: %w", statsErr))
			}
			return apiimport.Write{
				Changed: result.Created+result.Updated > 0,
				Counts: &store.Checkpoint{
					MessagesProcessed: int64(result.Created + result.Updated + result.Unchanged),
					MessagesAdded:     int64(result.Created),
					MessagesUpdated:   int64(result.Updated),
					ErrorsCount:       int64(result.Invalid),
				},
			}, err
		},
	})
	result.SourceID = imported.SourceID
	return result, err
}

// batchSize is the number of messages written in one transaction.
const batchSize = 500

// writeBatch validates each message as Writer.Write does and stores the
// valid ones batchSize at a time. It leaves conversation stats to its caller.
func writeBatch(ctx context.Context, st *store.Store, sourceID int64, sourceIdentifier string, messages []ImportedMessage, opts BatchOptions, result *BatchResult) error {
	var (
		snapshots []Snapshot
		seen      = map[string]struct{}{}
	)
	flush := func() error {
		if len(snapshots) == 0 {
			return nil
		}
		writes, err := writeSnapshots(ctx, st, sourceID, snapshots)
		// Count what is stored even when a later write failed: the
		// summary and the sync run must show messages that committed.
		for _, write := range writes {
			switch {
			case write.MessageID == 0:
			case write.Created:
				result.Created++
			case write.Changed:
				result.Updated++
			default:
				result.Unchanged++
			}
		}
		snapshots = snapshots[:0]
		clear(seen)
		return err
	}
	for index, message := range messages {
		if err := ctx.Err(); err != nil {
			return err
		}
		normalized, err := normalizeMessage(message)
		var snapshot Snapshot
		if err == nil {
			snapshot, err = buildMessageSnapshot(SourceType, sourceIdentifier, normalized)
		}
		if errors.Is(err, ErrValidation) {
			result.Invalid++
			if opts.Skipped != nil {
				opts.Skipped(index, err)
			}
			continue
		}
		if err != nil {
			return fmt.Errorf("message %q: %w", message.ExternalID, err)
		}
		// A repeated ID must see the copy before it as stored.
		if _, repeated := seen[snapshot.SourceMessageID]; repeated || len(snapshots) == batchSize {
			if err := flush(); err != nil {
				return err
			}
		}
		seen[snapshot.SourceMessageID] = struct{}{}
		snapshots = append(snapshots, snapshot)
	}
	return flush()
}

// writeSnapshots stores messages of one source as persist does, with one
// lookup and one transaction for all of them. IDs must be distinct.
func writeSnapshots(ctx context.Context, st *store.Store, sourceID int64, snapshots []Snapshot) ([]apiimport.Write, error) {
	ids := make([]string, len(snapshots))
	for i, snapshot := range snapshots {
		ids[i] = snapshot.SourceMessageID
	}
	existing, err := st.MessageMetadataBatch(ctx, sourceID, ids)
	if err != nil {
		return nil, fmt.Errorf("lookup existing messages: %w", err)
	}
	// On an error the writes returned are the ones already stored: a queued
	// message has no MessageID until its transaction commits.
	writes := make([]apiimport.Write, len(snapshots))
	var (
		data    []*store.MessagePersistData
		slots   []int
		created []bool
	)
	for i, snapshot := range snapshots {
		prior, existed := existing[snapshot.SourceMessageID]
		if existed && storedMatches(ctx, st, prior, snapshot) {
			writes[i] = apiimport.Write{MessageID: prior.ID}
			continue
		}
		// Email and calendar writes take a source lock the batched store
		// call does not, so they keep the single-message path.
		if store.IsEmailMessageType(snapshot.MessageType) || snapshot.MessageType == "calendar_event" {
			// persist can fail after its write committed (the stats
			// refresh), so the result is kept either way.
			write, err := persist(ctx, st, sourceID, snapshot)
			writes[i] = write
			if err != nil {
				return writes, fmt.Errorf("message %q: %w", snapshot.SourceMessageID, err)
			}
			continue
		}
		senderID, err := resolveSender(ctx, st, snapshot)
		if err != nil {
			return writes, fmt.Errorf("message %q: %w", snapshot.SourceMessageID, err)
		}
		data, slots = append(data, persistData(sourceID, snapshot, senderID)), append(slots, i)
		created = append(created, !existed)
	}
	if len(data) == 0 {
		return writes, nil
	}
	messageIDs, err := st.PersistTelegramMessagesContext(ctx, data)
	if err != nil {
		return writes, fmt.Errorf("persist messages: %w", err)
	}
	for k, i := range slots {
		writes[i] = apiimport.Write{MessageID: messageIDs[k], Created: created[k], Changed: true}
	}
	return writes, nil
}

// FileOptions configures ImportFile.
type FileOptions struct {
	// Skipped reports a line that was not imported. The import continues
	// past it.
	Skipped func(line int, err error)
	// SourceDone reports each source's batch as it finishes.
	SourceDone func(source MessageImportSource, result BatchResult)
}

// ImportFile imports JSON Lines, one import API request each, and returns the totals
// over every source. Lines are grouped by source identifier, in file order,
// and each group is one ImportBatch, in order of first appearance. Within a
// group the last display name wins and every account address is confirmed,
// as posting the lines one by one would. A malformed or invalid line is
// counted and skipped.
func (i *Importer) ImportFile(ctx context.Context, r io.Reader, opts FileOptions) (BatchResult, error) {
	var total BatchResult
	skipped := func(line int, err error) {
		if opts.Skipped != nil {
			opts.Skipped(line, err)
		}
	}
	type group struct {
		source   MessageImportSource
		emails   []string
		messages []ImportedMessage
		lines    []int
	}
	groups := map[string]*group{}
	var order []*group
	reader := bufio.NewReaderSize(r, 64<<10)
	for line := 1; ; line++ {
		text, tooLong, readErr := readLine(reader, int(MaxRequestBytes))
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return total, fmt.Errorf("read messages: %w", readErr)
		}
		if tooLong {
			total.Invalid++
			skipped(line, apiimport.ValidationError("line is longer than %d bytes", MaxRequestBytes))
		}
		text = bytes.TrimSpace(text)
		if len(text) == 0 || tooLong {
			if errors.Is(readErr, io.EOF) {
				break
			}
			continue
		}
		decoded, err := apiimport.Decode[Request](bytes.NewReader(text), MaxRequestBytes)
		var source MessageImportSource
		if err == nil {
			source, err = normalizeSource(decoded.Source)
		}
		if err == nil {
			// Checked here so an invalid line never creates its source.
			_, err = normalizeMessage(decoded.Message)
		}
		if err != nil {
			total.Invalid++
			skipped(line, err)
			continue
		}
		batch := groups[source.Identifier]
		if batch == nil {
			batch = &group{source: source}
			groups[source.Identifier] = batch
			order = append(order, batch)
		}
		if source.DisplayName != "" {
			batch.source.DisplayName = source.DisplayName
		}
		if !slices.Contains(batch.emails, source.AccountEmail) {
			batch.emails = append(batch.emails, source.AccountEmail)
		}
		batch.messages = append(batch.messages, decoded.Message)
		batch.lines = append(batch.lines, line)
		if errors.Is(readErr, io.EOF) {
			break
		}
	}
	for _, batch := range order {
		batch.source.AccountEmail = batch.emails[0]
		result, err := i.ImportBatch(ctx, batch.source, batch.messages, BatchOptions{
			AccountEmails: batch.emails[1:],
			Skipped:       func(item int, err error) { skipped(batch.lines[item], err) },
		})
		total.Created += result.Created
		total.Updated += result.Updated
		total.Unchanged += result.Unchanged
		total.Invalid += result.Invalid
		if opts.SourceDone != nil {
			opts.SourceDone(batch.source, result)
		}
		if err != nil {
			return total, fmt.Errorf("import source %q: %w", batch.source.Identifier, err)
		}
	}
	return total, nil
}

// readLine returns the next line without its newline. A line longer than
// limit is read through its newline and reported as tooLong, so the lines
// after it can still be imported. The error is io.EOF with the last line.
func readLine(r *bufio.Reader, limit int) (line []byte, tooLong bool, err error) {
	for {
		part, readErr := r.ReadSlice('\n')
		if !tooLong {
			if len(line)+len(part) > limit+1 {
				line, tooLong = nil, true
			} else {
				line = append(line, part...)
			}
		}
		if errors.Is(readErr, bufio.ErrBufferFull) {
			continue
		}
		return bytes.TrimSuffix(line, []byte("\n")), tooLong, readErr
	}
}
