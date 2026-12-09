package sync

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"

	"go.kenn.io/kit/packstore"
	"go.kenn.io/msgvault/internal/attachmentstore"
	"go.kenn.io/msgvault/internal/export"
	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/textutil"
)

var errAttachmentRepairInconclusive = errors.New("attachment repair is inconclusive")

const (
	syncItemKindAttachmentInconclusive = "attachment_inconclusive"
	syncItemKindAttachmentRepaired     = "attachment_repaired"
	attachmentDeferralPrefix           = "MIME incomplete; waiting for new RAW or decoder ("
)

var attachmentDecoderVersion = mimeDecoderVersion()

func mimeDecoderVersion() string {
	version := strconv.Itoa(mime.DecoderVersion)
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, dep := range info.Deps {
			if dep.Path == "github.com/jhillyerd/enmime/v2" {
				if dep.Replace != nil {
					dep = dep.Replace
				}
				if dep.Version != "" {
					return version + ", enmime " + dep.Version
				}
				break
			}
		}
	}
	return version
}

func attachmentRepairInput(raw []byte, decoderVersion string) string {
	return fmt.Sprintf("MIME decoder %s, RAW SHA-256 %x", decoderVersion, sha256.Sum256(raw))
}

func attachmentInputFromDetail(detail string) string {
	// Earlier repair outcomes stored the input without the explanatory text.
	if input, ok := strings.CutPrefix(detail, attachmentDeferralPrefix); ok {
		return strings.TrimSuffix(input, ")")
	}
	return detail
}

func (s *Syncer) queueChangedAttachmentRepairs(ctx context.Context, sourceID int64, ids []string) ([]string, error) {
	deferred, err := s.store.ListDeferredAttachmentRepairsContext(ctx, sourceID)
	if err != nil {
		return nil, err
	}
	s.deferredAttachmentRepairs = make(map[string]string, len(deferred))
	queued := make(map[string]bool, len(ids))
	for _, id := range ids {
		queued[id] = true
	}

	// Bound the amount of decoded RAW held in memory at once.
	const batchSize = 100
	for batch := range slices.Chunk(deferred, batchSize) {
		var rawIDs []int64
		for _, repair := range batch {
			id := repair.SourceMessageID
			s.deferredAttachmentRepairs[id] = attachmentInputFromDetail(repair.Detail)
			if s.opts.AttachmentsDir != "" && s.pendingAttachmentRepairs[id]&materializeMIME == 0 {
				rawIDs = append(rawIDs, repair.MessageID)
			}
		}
		raws, err := s.store.GetMessageRawsContext(ctx, rawIDs)
		if err != nil {
			return nil, err
		}
		for _, repair := range batch {
			id := repair.SourceMessageID
			if s.opts.AttachmentsDir == "" || s.pendingAttachmentRepairs[id]&materializeMIME != 0 {
				continue
			}
			raw, ok := raws[repair.MessageID]
			if ok && attachmentRepairInput(raw, attachmentDecoderVersion) == s.deferredAttachmentRepairs[id] {
				continue
			}
			// Missing or invalid RAW follows normal replay, which records an
			// actionable error or reacquires a missing original.
			s.pendingAttachmentRepairs[id] |= materializeMIME
			if !queued[id] {
				ids = append(ids, id)
			}
		}
	}
	return ids, nil
}

func (s *Syncer) recordAttachmentRepairOutcome(ctx context.Context, messageID, status, kind, detail string) error {
	if err := s.store.RecordSyncRunItemContext(ctx, store.SyncRunItem{
		SyncRunID:       s.acquisitionSyncID,
		SourceMessageID: messageID,
		Phase:           store.SyncRunItemPhaseAttachmentRepair,
		Status:          status,
		ErrorKind:       kind,
		ErrorMessage:    detail,
	}); err != nil {
		return fmt.Errorf("%w: record attachment repair outcome: %w", errAcquisitionFailureRecord, err)
	}
	return nil
}

func (s *Syncer) deferAttachmentRepair(ctx context.Context, messageID, input string) error {
	if s.deferredAttachmentRepairs[messageID] == input {
		return nil
	}
	detail := attachmentDeferralPrefix + input + ")"
	if err := s.recordAttachmentRepairOutcome(ctx, messageID, store.SyncRunItemStatusSkipped, syncItemKindAttachmentInconclusive, detail); err != nil {
		return err
	}
	if s.deferredAttachmentRepairs == nil {
		s.deferredAttachmentRepairs = make(map[string]string)
	}
	s.deferredAttachmentRepairs[messageID] = input
	return nil
}

func (s *Syncer) resolveAttachmentRepair(ctx context.Context, messageID string) error {
	if s.deferredAttachmentRepairs[messageID] == "" {
		return nil
	}
	if err := s.recordAttachmentRepairOutcome(ctx, messageID, store.SyncRunItemStatusResolved, syncItemKindAttachmentRepaired, "attachment repair completed"); err != nil {
		return err
	}
	delete(s.deferredAttachmentRepairs, messageID)
	return nil
}

func (s *Syncer) repairPendingMIME(ctx context.Context, sourceID int64, messageID string) (inconclusive bool, err error) {
	ids, err := s.store.MessageExistsBatchContext(ctx, sourceID, []string{messageID})
	if err != nil {
		return false, err
	}
	id, ok := ids[messageID]
	if !ok {
		return false, errors.New("attachment repair requires an archived message")
	}
	raw, err := s.store.GetMessageRawContext(ctx, id)
	if err != nil {
		return false, fmt.Errorf("read saved message: %w", err)
	}
	if s.opts.AttachmentsDir == "" {
		return false, errors.New("attachment repair requires an attachments directory")
	}
	parsed, err := parseAttachmentRepairMIME(raw)
	if errors.Is(err, errAttachmentRepairInconclusive) {
		return true, s.deferAttachmentRepair(ctx, messageID, attachmentRepairInput(raw, attachmentDecoderVersion))
	}
	if err != nil {
		return false, err
	}
	if parsed.Incomplete {
		// Unchanged RAW suppresses a decode-only deferral when building the
		// queue. Pending writes still need to publish the decodable parts, as
		// on initial ingest, without recomputing the expected count.
		parsed.OmitNULIdentities()
		for _, att := range parsed.Attachments {
			if err := s.storeAttachment(ctx, id, &att); err != nil {
				return true, fmt.Errorf("store attachment %q: %w", att.Filename, err)
			}
		}
		return true, s.deferAttachmentRepair(ctx, messageID, attachmentRepairInput(raw, attachmentDecoderVersion))
	}
	err = s.restoreMIMEAttachments(ctx, store.MessageIdentityGuard{
		ID: id, SourceID: sourceID, SourceMessageID: messageID,
	}, parsed)
	if err == nil {
		err = s.resolveAttachmentRepair(ctx, messageID)
	}
	return false, err
}

// RepairMessageAttachments restores nonempty MIME attachments from one retained
// Gmail RAW. It never contacts Gmail or rewrites RAW, bodies, labels or existing
// attachment metadata. Corruption and conflicting metadata require inspection.
func (s *Syncer) RepairMessageAttachments(ctx context.Context, request RepairRequest) error {
	if strings.TrimSpace(request.Reference) == "" || request.SourceID < 0 {
		return errors.New("attachment repair requires a message reference and a nonnegative source ID")
	}
	targets, err := s.store.FindRepairMessageTargetsContext(ctx, strings.TrimSpace(request.Reference), request.SourceID)
	if err != nil {
		return err
	}
	if len(targets) == 0 {
		return fmt.Errorf("attachment repair: message %q not found", request.Reference)
	}
	if len(targets) > 1 {
		return fmt.Errorf("attachment repair: message %q matches %d archive rows; specify --source-id", request.Reference, len(targets))
	}
	target := targets[0]
	if target.SourceType != sourceTypeGmail {
		return errors.New("attachment repair requires a Gmail source")
	}
	if s.opts.AttachmentsDir == "" {
		return errors.New("attachment repair requires an attachments directory")
	}
	raw, err := s.store.GetMessageRawContext(ctx, target.ID)
	if err != nil {
		return fmt.Errorf("read saved message: %w", err)
	}
	parsed, err := parseAttachmentRepairMIME(raw)
	if err != nil {
		return err
	}
	// Partial parses cannot certify that every expected occurrence was restored.
	if parsed.Incomplete {
		return fmt.Errorf("saved message is incomplete: %w", errAttachmentRepairInconclusive)
	}
	return s.restoreMIMEAttachments(ctx, target.MessageIdentityGuard, parsed)
}

func parseAttachmentRepairMIME(raw []byte) (*mime.Message, error) {
	if len(raw) == 0 {
		return nil, errors.New("saved message is empty")
	}
	parsed, err := mime.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("decode saved message: %w: %w", err, errAttachmentRepairInconclusive)
	}
	return parsed, nil
}

func (s *Syncer) restoreMIMEAttachments(ctx context.Context, target store.MessageIdentityGuard, parsed *mime.Message) (repairErr error) {
	parsed.OmitNULIdentities()
	existing, err := s.store.MessageMIMEAttachmentsContext(ctx, target.ID)
	if err != nil {
		return err
	}
	for _, ref := range existing {
		if ref.Size == 0 {
			continue
		}
		matched := false
		for _, att := range parsed.Attachments {
			if (ref.SourcePartKey == "" || ref.SourcePartKey == att.PartKey) &&
				store.AttachmentContentHashesEqual(ref.ContentHash, att.ContentHash) && ref.Size == len(att.Content) {
				matched = true
				break
			}
		}
		if !matched {
			return fmt.Errorf("saved message conflicts with attachment %q", ref.Filename)
		}
		if ref.State == "skipped" || ref.State == "unavailable" {
			return fmt.Errorf("attachment %q was deliberately omitted (%s)", ref.Filename, ref.State)
		}
	}
	catalog := store.NewPackCatalog(s.store)
	blobs, err := attachmentstore.New(catalog, s.opts.AttachmentsDir)
	if err != nil {
		return err
	}
	defer func() { repairErr = errors.Join(repairErr, blobs.Close()) }()
	created := make(map[string]export.DurableAttachmentReceipt)
	defer func() {
		if repairErr != nil {
			repairErr = errors.Join(repairErr, s.cleanupRepairAttachments(context.WithoutCancel(ctx), created))
		}
	}()
	writes := make([]store.AttachmentWrite, 0, len(parsed.Attachments))
	for _, att := range parsed.Attachments {
		if len(att.Content) == 0 {
			continue
		} // Ordinary sync deliberately omits empty content.
		if err := ctx.Err(); err != nil {
			return err
		}
		reader, size, readErr := blobs.OpenStream(ctx, att.ContentHash)
		if readErr == nil {
			_, copyErr := io.Copy(io.Discard, reader)
			readErr = errors.Join(copyErr, reader.Close())
			if readErr == nil && size != int64(len(att.Content)) {
				readErr = errors.New("stored attachment size differs from retained MIME")
			}
		}
		storagePath := att.ContentHash[:2] + "/" + att.ContentHash
		if readErr != nil {
			// Preserve damaged or unavailable evidence. Only a physically missing
			// blob (or a new hash with no membership yet) may be materialized.
			if errors.Is(readErr, packstore.ErrPhysicalCorrupt) ||
				(!errors.Is(readErr, fs.ErrNotExist) && !errors.Is(readErr, packstore.ErrPhysicalMissing) && !errors.Is(readErr, packstore.ErrPhysicalAuthorityMissing)) {
				return fmt.Errorf("verify attachment %q: %w", att.Filename, readErr)
			}
		}
		location, err := catalog.Resolve(ctx, packstore.Hash(att.ContentHash))
		if err != nil {
			return err
		}
		if location.Pack != nil && readErr != nil {
			return fmt.Errorf("attachment %q is in a pack whose storage file is missing; restore that file: %w", att.Filename, readErr)
		}
		if location.Pack == nil {
			// A readable loose file can be residue from a failed directory sync.
			// Durable dedup verifies and syncs it without replacing valid bytes.
			receipt, err := export.StoreAttachmentFileDurable(ctx, s.opts.AttachmentsDir, &att)
			if receipt.Created {
				created[receipt.StoragePath] = receipt
			}
			if err != nil {
				return fmt.Errorf("restore attachment %q: %w", att.Filename, err)
			}
			storagePath = receipt.StoragePath
		}
		write := mimeAttachmentWrite(&att, storagePath)
		write.Filename, write.MIMEType = textutil.EnsureUTF8(write.Filename), textutil.EnsureUTF8(write.MIMEType)
		writes = append(writes, write)
	}
	return s.store.RestoreMIMEAttachmentRecordsContext(ctx, target, writes)
}
