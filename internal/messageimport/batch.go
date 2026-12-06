package messageimport

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.kenn.io/msgvault/internal/apiimport"
	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/export"
	"go.kenn.io/msgvault/internal/store"
)

// BatchLine is one line of an import-messages file: an import API request
// and, optionally, local files to attach to its message.
type BatchLine struct {
	Request

	Attachments []Attachment `json:"attachments,omitempty"`
}

// Attachment is a local file to store with an imported message. Only the
// import-messages command accepts it; the HTTP API reads no local paths.
type Attachment struct {
	Path     string `json:"path"`
	Filename string `json:"filename,omitempty"`
	MIMEType string `json:"mime_type,omitempty"`
	// ID names the file within its message, such as a provider file ID, so a
	// re-import updates the same attachment. It defaults to the content hash.
	ID string `json:"id,omitempty"`
}

// BatchItem is one message of a batch.
type BatchItem struct {
	Message     ImportedMessage
	Attachments []Attachment
}

// BatchOptions configures ImportBatch.
type BatchOptions struct {
	// AttachmentsDir is the archive's attachment store. Items with
	// attachments need it.
	AttachmentsDir string
	// AccountEmails are further addresses of the source's owner to confirm,
	// beside the source's own, as separate API requests naming them would.
	AccountEmails []string
	// Skipped reports an item that failed validation or an attachment that
	// could not be read. The batch continues past both.
	Skipped func(item int, err error)
}

// BatchResult counts what ImportBatch did.
type BatchResult struct {
	SourceID           int64
	Created            int
	Updated            int
	Unchanged          int
	Invalid            int
	AttachmentsStored  int
	AttachmentsSkipped int
}

// ImportBatch stores many messages of one source in a single sync run. Each
// message is validated, keyed and compared with the stored copy exactly as
// Import does. Source setup and identity confirmation run once, messages are
// written many to a transaction, and conversation stats are refreshed once
// for the batch: a transaction and a refresh per message make a long chat
// log slow to load.
func (i *Importer) ImportBatch(ctx context.Context, source MessageImportSource, items []BatchItem, opts BatchOptions) (BatchResult, error) {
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
			err := writeBatch(ctx, st, sourceID, source.Identifier, items, opts, &result)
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
	result.SourceID = imported.SourceID
	return result, err
}

// batchSize is the number of messages written in one transaction.
const batchSize = 500

// writeBatch validates each item as Writer.Write does and stores the valid
// ones batchSize at a time. It leaves conversation stats to its caller.
func writeBatch(ctx context.Context, st *store.Store, sourceID int64, sourceIdentifier string, items []BatchItem, opts BatchOptions, result *BatchResult) error {
	skipped := func(item int, err error) {
		if opts.Skipped != nil {
			opts.Skipped(item, err)
		}
	}
	var (
		indexes   []int
		snapshots []Snapshot
		seen      = map[string]struct{}{}
	)
	flush := func() error {
		if len(snapshots) == 0 {
			return nil
		}
		writes, err := writeSnapshots(ctx, st, sourceID, snapshots)
		// Count what is stored before anything else can fail: the summary
		// and the sync run must show messages that committed.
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
		if err != nil {
			return err
		}
		for k, write := range writes {
			index := indexes[k]
			for _, file := range items[index].Attachments {
				err := attachFile(ctx, st, opts.AttachmentsDir, write.MessageID, file)
				if errors.Is(err, ErrAttachmentUnreadable) {
					result.AttachmentsSkipped++
					skipped(index, err)
					continue
				}
				if err != nil {
					return fmt.Errorf("message %q: %w", items[index].Message.ExternalID, err)
				}
				result.AttachmentsStored++
			}
		}
		indexes, snapshots = indexes[:0], snapshots[:0]
		clear(seen)
		return nil
	}
	for index, item := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		normalized, err := normalizeMessage(item.Message)
		var snapshot Snapshot
		if err == nil {
			snapshot, err = buildMessageSnapshot(SourceType, sourceIdentifier, normalized)
		}
		if err == nil {
			err = validateAttachments(item.Attachments)
		}
		if errors.Is(err, ErrValidation) {
			result.Invalid++
			skipped(index, err)
			continue
		}
		if err != nil {
			return fmt.Errorf("message %q: %w", item.Message.ExternalID, err)
		}
		// A repeated ID must see the copy before it as stored.
		if _, repeated := seen[snapshot.SourceMessageID]; repeated || len(snapshots) == batchSize {
			if err := flush(); err != nil {
				return err
			}
		}
		seen[snapshot.SourceMessageID] = struct{}{}
		indexes, snapshots = append(indexes, index), append(snapshots, snapshot)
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

// validateAttachments rejects an attachment with no file to read, or with
// text the archive cannot store, so its line is reported and skipped like
// any other invalid line.
func validateAttachments(files []Attachment) error {
	for index, file := range files {
		if strings.TrimSpace(file.Path) == "" {
			return apiimport.ValidationError("attachments[%d].path is required", index)
		}
		for field, value := range map[string]string{"filename": file.Filename, "mime_type": file.MIMEType, "id": file.ID} {
			if err := apiimport.ValidateText(fmt.Sprintf("attachments[%d].%s", index, field), value); err != nil {
				return err
			}
		}
	}
	return nil
}

// ErrAttachmentUnreadable marks a local file that could not be opened. The
// archive is unchanged.
var ErrAttachmentUnreadable = errors.New("attachment file not stored")

// attachFile stores one local file content-addressed, as the export
// importers do, and records it on an archived message.
func attachFile(ctx context.Context, st *store.Store, attachmentsDir string, messageID int64, file Attachment) error {
	if attachmentsDir == "" {
		return errors.New("attachments need an attachment store directory")
	}
	storagePath, hash, size, err := export.StoreAttachmentFromPath(ctx, attachmentsDir, file.Path, 0)
	if err != nil {
		// Only a failure to open the source is the file's fault.
		if pathErr, ok := errors.AsType[*os.PathError](err); ok && pathErr.Path == file.Path {
			return fmt.Errorf("%w: %w", ErrAttachmentUnreadable, err)
		}
		return fmt.Errorf("store attachment %s: %w", file.Path, err)
	}
	name := file.Filename
	if name == "" {
		name = filepath.Base(file.Path)
	}
	mimeType := attachmentMIMEType(file.MIMEType, name)
	id := file.ID
	if id == "" {
		id = hash
	}
	key := attachmentKeyPrefix + id
	existing, err := st.MessageProviderAttachments(ctx, messageID, attachmentKeyPrefix)
	if err != nil {
		return fmt.Errorf("lookup attachments: %w", err)
	}
	// Rewriting an identical row would only invalidate caches.
	if row, ok := existing[key]; ok && row.ContentHash == hash && row.Filename == name && row.MimeType == mimeType {
		return nil
	}
	if err := st.UpsertAttachmentRecordWithStats(ctx, messageID, store.AttachmentWrite{
		Filename: name, MIMEType: mimeType, StoragePath: storagePath, ContentHash: hash, Size: size,
		SourceAttachmentID: key, SourcePartKey: key, MediaType: attachmentMediaType(mimeType),
		Role: store.AttachmentRoleStandalone, RoleSource: store.AttachmentRoleSourceImporterSemantics,
		State: attachmentpolicy.StateStored,
	}, true); err != nil {
		return fmt.Errorf("record attachment %s: %w", file.Path, err)
	}
	return nil
}

// attachmentKeyPrefix namespaces import attachments in
// attachments.source_attachment_id.
const attachmentKeyPrefix = SourceType + ":"

// attachmentMIMEType is the given type, else the type of the file name's
// extension, without parameters.
func attachmentMIMEType(given, name string) string {
	for _, candidate := range []string{given, mime.TypeByExtension(strings.ToLower(filepath.Ext(name)))} {
		if mediaType, _, err := mime.ParseMediaType(strings.TrimSpace(candidate)); err == nil && strings.Contains(mediaType, "/") {
			return mediaType
		}
	}
	return "application/octet-stream"
}

// attachmentMediaType maps a MIME type to attachments.media_type as the
// Slack, Discord and iMazing importers do.
func attachmentMediaType(mimeType string) string {
	for _, kind := range []string{"image", "video", "audio"} {
		if strings.HasPrefix(mimeType, kind+"/") {
			return kind
		}
	}
	return "document"
}

// FileOptions configures ImportFile.
type FileOptions struct {
	AttachmentsDir string
	// Skipped reports a line that was not imported, or an attachment on it
	// that was not stored. The import continues past both.
	Skipped func(line int, err error)
	// SourceDone reports each source's batch as it finishes.
	SourceDone func(source MessageImportSource, result BatchResult)
}

// ImportFile imports JSON Lines, one BatchLine each, and returns the totals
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
		source MessageImportSource
		emails []string
		items  []BatchItem
		lines  []int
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
		decoded, err := apiimport.Decode[BatchLine](bytes.NewReader(text), MaxRequestBytes)
		var source MessageImportSource
		if err == nil {
			source, err = normalizeSource(decoded.Source)
		}
		if err == nil {
			// Checked here so an invalid line never creates its source.
			_, err = normalizeMessage(decoded.Message)
		}
		if err == nil {
			err = validateAttachments(decoded.Attachments)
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
		batch.items = append(batch.items, BatchItem{Message: decoded.Message, Attachments: decoded.Attachments})
		batch.lines = append(batch.lines, line)
		if errors.Is(readErr, io.EOF) {
			break
		}
	}
	for _, batch := range order {
		batch.source.AccountEmail = batch.emails[0]
		result, err := i.ImportBatch(ctx, batch.source, batch.items, BatchOptions{
			AttachmentsDir: opts.AttachmentsDir,
			AccountEmails:  batch.emails[1:],
			Skipped:        func(item int, err error) { skipped(batch.lines[item], err) },
		})
		total.Created += result.Created
		total.Updated += result.Updated
		total.Unchanged += result.Unchanged
		total.Invalid += result.Invalid
		total.AttachmentsStored += result.AttachmentsStored
		total.AttachmentsSkipped += result.AttachmentsSkipped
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
