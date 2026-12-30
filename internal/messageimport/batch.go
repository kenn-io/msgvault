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

// BatchResult counts what ImportFile did for one source or for the file.
type BatchResult struct {
	Created   int
	Updated   int
	Unchanged int
	Invalid   int
	// AttachmentsStored counts files newly recorded or replaced;
	// AttachmentsSkipped counts files that could not be read.
	AttachmentsStored  int
	AttachmentsSkipped int
}

// FileOptions configures ImportFile.
type FileOptions struct {
	// AttachmentsDir is the archive's attachment store. Lines with
	// attachments need it.
	AttachmentsDir string
	// AttachmentsRoot is the only directory attachment files are read from.
	// A line naming a file outside it is invalid, so an import file cannot
	// name other files on the host. Lines with attachments need it.
	AttachmentsRoot string
	// Skipped reports a line that was not imported, or an attachment on it
	// that was not stored. The import continues past both.
	Skipped func(line int, err error)
	// SourceDone reports each source's result as it finishes.
	SourceDone func(source MessageImportSource, result BatchResult)

	// maxLineBytes bounds one line; zero means MaxRequestBytes.
	maxLineBytes int
	// batchSize is the number of messages written in one transaction; zero
	// means defaultBatchSize.
	batchSize int
}

// fileSource is one source's lines of an import file.
type fileSource struct {
	source   MessageImportSource
	emails   []string
	messages []NormalizedRequest
	// files and lines run parallel to messages: each message's attachments
	// and the line it came from.
	files   [][]Attachment
	lines   []int
	invalid int
}

// ImportFile imports JSON Lines, one import API request each, and returns the
// totals over every source. Lines are grouped by source identifier, in file
// order, and each source is imported in one sync run, in order of first
// appearance. Within a source the last display name wins and every account
// address is confirmed, as posting the lines one by one would. A malformed or
// invalid line is counted and skipped; when it names a valid source, that
// source's sync run counts it as an error. A line may list local files to
// store with its message; they are read only from opts.AttachmentsRoot.
func (i *Importer) ImportFile(ctx context.Context, r io.Reader, opts FileOptions) (BatchResult, error) {
	var total BatchResult
	if i == nil || !i.base.Available() {
		return total, ErrUnavailable
	}
	maxLineBytes := opts.maxLineBytes
	if maxLineBytes == 0 {
		maxLineBytes = int(MaxRequestBytes)
	}
	batchSize := opts.batchSize
	if batchSize == 0 {
		batchSize = defaultBatchSize
	}
	skip := func(line int, err error) {
		total.Invalid++
		if opts.Skipped != nil {
			opts.Skipped(line, err)
		}
	}
	files, err := openAttachmentFiles(opts)
	if err != nil {
		return total, err
	}
	defer files.Close()
	sources := map[string]*fileSource{}
	var order []*fileSource
	reader := bufio.NewReaderSize(r, 64<<10)
	for line := 1; ; line++ {
		text, tooLong, readErr := readLine(reader, maxLineBytes)
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return total, fmt.Errorf("read messages: %w", readErr)
		}
		if line == 1 {
			text = bytes.TrimPrefix(text, []byte("\xef\xbb\xbf"))
		}
		text = bytes.TrimSpace(text)
		switch {
		case tooLong:
			skip(line, apiimport.ValidationError("line is longer than %d bytes", maxLineBytes))
		case len(text) > 0:
			if err := addLine(text, line, files.dir, sources, &order); err != nil {
				skip(line, err)
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
	}
	for _, group := range order {
		if len(group.messages) == 0 {
			continue
		}
		result, err := i.importSource(ctx, group, files, batchSize, opts.Skipped)
		total.Created += result.Created
		total.Updated += result.Updated
		total.Unchanged += result.Unchanged
		total.AttachmentsStored += result.AttachmentsStored
		total.AttachmentsSkipped += result.AttachmentsSkipped
		if opts.SourceDone != nil {
			opts.SourceDone(group.source, result)
		}
		if err != nil {
			return total, fmt.Errorf("import source %q: %w", group.source.Identifier, err)
		}
	}
	return total, nil
}

// addLine validates one line and adds it to its source. Validation happens
// here so an invalid line never creates its source.
func addLine(text []byte, line int, attachmentsRoot string, sources map[string]*fileSource, order *[]*fileSource) error {
	decoded, err := apiimport.Decode[fileLine](bytes.NewReader(text), MaxRequestBytes)
	if err != nil {
		return err
	}
	source, err := normalizeSource(decoded.Source)
	if err != nil {
		return err
	}
	group := sources[source.Identifier]
	if group == nil {
		group = &fileSource{source: MessageImportSource{Identifier: source.Identifier}}
		sources[source.Identifier] = group
		*order = append(*order, group)
	}
	message, err := normalizeMessage(decoded.Message)
	if err == nil {
		err = validateAttachments(decoded.Attachments, attachmentsRoot)
	}
	if err != nil {
		group.invalid++
		return err
	}
	if source.DisplayName != "" {
		group.source.DisplayName = source.DisplayName
	}
	if !slices.Contains(group.emails, source.AccountEmail) {
		group.emails = append(group.emails, source.AccountEmail)
	}
	group.messages = append(group.messages, message)
	group.files = append(group.files, decoded.Attachments)
	group.lines = append(group.lines, line)
	return nil
}

// importSource stores one source's messages in a single sync run. Each
// message is keyed and compared with the stored copy exactly as Import does.
// Source setup and identity confirmation run once, messages are written many
// to a transaction, and conversation stats are refreshed once: a transaction
// and a refresh per message make a long chat log slow to load.
func (i *Importer) importSource(ctx context.Context, group *fileSource, files *attachmentFiles, batchSize int, skipped func(line int, err error)) (BatchResult, error) {
	result := BatchResult{Invalid: group.invalid}
	source := group.source
	source.AccountEmail = group.emails[0]
	_, err := i.base.Import(ctx, apiimport.Item{
		Source: apiimport.Source{
			Type:         SourceType,
			Identifier:   source.Identifier,
			DisplayName:  source.DisplayName,
			AccountEmail: source.AccountEmail,
		},
		Write: func(ctx context.Context, st *store.Store, sourceID int64) (apiimport.Write, error) {
			// The source's other addresses, as the requests naming them
			// would confirm them.
			for _, email := range group.emails[1:] {
				if err := st.AddAccountIdentityAndRefreshMessageAttributionContext(
					ctx, sourceID, email, "account-email", ""); err != nil {
					return apiimport.Write{}, fmt.Errorf("confirm source identity: %w", err)
				}
			}
			err := writeMessages(ctx, st, sourceID, group, files, batchSize, skipped, &result)
			// Messages written before a failure or a stop request have
			// committed, so their conversations are refreshed regardless.
			if statsErr := st.RecomputeConversationStatsContext(context.WithoutCancel(ctx), sourceID); statsErr != nil {
				err = errors.Join(err, fmt.Errorf("recompute conversation stats: %w", statsErr))
			}
			return apiimport.Write{
				Changed: result.Created+result.Updated+result.AttachmentsStored > 0,
				Counts: &store.Checkpoint{
					MessagesProcessed: int64(result.Created + result.Updated + result.Unchanged),
					MessagesAdded:     int64(result.Created),
					MessagesUpdated:   int64(result.Updated),
					ErrorsCount:       int64(result.Invalid + result.AttachmentsSkipped),
				},
			}, err
		},
	})
	return result, err
}

// defaultBatchSize is the number of messages written in one transaction.
const defaultBatchSize = 500

// writeMessages stores a source's validated messages batchSize at a time,
// then each batch's attachments, and counts what it stored in result. It
// leaves conversation stats to its caller.
func writeMessages(ctx context.Context, st *store.Store, sourceID int64, group *fileSource, files *attachmentFiles, batchSize int, skipped func(line int, err error), result *BatchResult) error {
	var (
		snapshots []Snapshot
		indexes   []int // snapshots[k] is group.messages[indexes[k]]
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
		// Files go in after their messages commit, so an unchanged
		// message can gain a file without being rewritten.
		for k, write := range writes {
			if err != nil {
				break
			}
			if write.MessageID != 0 {
				err = attachFiles(ctx, st, files, write.MessageID, group, indexes[k], skipped, result)
			}
		}
		snapshots, indexes = snapshots[:0], indexes[:0]
		clear(seen)
		return err
	}
	for index, message := range group.messages {
		if err := ctx.Err(); err != nil {
			return err
		}
		snapshot, err := buildMessageSnapshot(SourceType, group.source.Identifier, message)
		if err != nil {
			return fmt.Errorf("message %q: %w", message.Message.ExternalID, err)
		}
		// A repeated ID must see the copy before it as stored.
		if _, repeated := seen[snapshot.SourceMessageID]; repeated || len(snapshots) == batchSize {
			if err := flush(); err != nil {
				return err
			}
		}
		seen[snapshot.SourceMessageID] = struct{}{}
		snapshots, indexes = append(snapshots, snapshot), append(indexes, index)
	}
	return flush()
}

// attachFiles stores the files of one stored message. A file that cannot be
// read is reported with its line and counted; the import goes on.
func attachFiles(ctx context.Context, st *store.Store, files *attachmentFiles, messageID int64, group *fileSource, index int, skipped func(line int, err error), result *BatchResult) error {
	for _, file := range group.files[index] {
		stored, err := attachFile(ctx, st, files, messageID, file)
		switch {
		case errors.Is(err, ErrAttachmentUnreadable):
			result.AttachmentsSkipped++
			if skipped != nil {
				skipped(group.lines[index], err)
			}
		case err != nil:
			return fmt.Errorf("message %q: %w", group.messages[index].Message.ExternalID, err)
		case stored:
			result.AttachmentsStored++
		}
	}
	return nil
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
		senderID, err := resolveSender(ctx, st, sourceID, snapshot)
		if err != nil {
			return writes, fmt.Errorf("message %q: %w", snapshot.SourceMessageID, err)
		}
		data, slots = append(data, persistData(sourceID, snapshot, senderID)), append(slots, i)
		created = append(created, !existed)
	}
	if len(data) == 0 {
		return writes, nil
	}
	messageIDs, err := st.PersistMessagesContext(ctx, data)
	if err != nil {
		return writes, fmt.Errorf("persist messages: %w", err)
	}
	for k, i := range slots {
		writes[i] = apiimport.Write{MessageID: messageIDs[k], Created: created[k], Changed: true}
	}
	return writes, nil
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
