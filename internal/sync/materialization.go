package sync

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/remoteimage"
	"go.kenn.io/msgvault/internal/store"
)

// materializationWork is stored as one outcome in the acquisition ledger.
// A combined outcome stays pending until every required operation succeeds.
type materializationWork uint8

const (
	materializeMIME materializationWork = 1 << iota
	archiveRemoteImages
)

func materializationKind(work materializationWork) string {
	switch work {
	case materializeMIME:
		return syncItemKindAttachmentError
	case archiveRemoteImages:
		return syncItemKindRemoteImageError
	default:
		return syncItemKindAttachmentAndRemoteImageError
	}
}

func materializationFromKind(kind string) materializationWork {
	switch kind {
	case syncItemKindAttachmentError:
		return materializeMIME
	case syncItemKindRemoteImageError:
		return archiveRemoteImages
	case syncItemKindAttachmentAndRemoteImageError:
		return materializeMIME | archiveRemoteImages
	default:
		return 0
	}
}

// committedMessageError distinguishes failed post-commit work from a rolled
// back ingest. History must use the committed identity for later events.
type committedMessageError struct {
	messageID int64
	err       error
}

func (e *committedMessageError) Error() string {
	return fmt.Sprintf("finish archived message %d: %v", e.messageID, e.err)
}
func (e *committedMessageError) Unwrap() error { return e.err }

// recordIngestOutcome records an ingestion failure before allowing it to count
// as an acquisition. The returned error is a debt-write failure; callers retain
// ingestErr for logging or propagation. A post-commit identity survives even a
// rejected debt write, but that write must succeed before acquired can be true.
// Provider exceptions, stop conditions and message counters belong to callers.
func (s *Syncer) recordIngestOutcome(syncID int64, sourceMessageID string, ingestErr error, checkpoint *store.Checkpoint) (committedID int64, acquired bool, recordErr error) {
	if ingestErr == nil {
		return 0, true, nil
	}
	committed, acquired := errors.AsType[*committedMessageError](ingestErr)
	if acquired {
		committedID = committed.messageID
	}
	if err := s.recordAcquisitionFailure(syncID, sourceMessageID, syncItemPhaseIngest, syncItemKindIngestError, ingestErr); err != nil {
		return committedID, false, err
	}
	checkpoint.ErrorsCount++
	return committedID, acquired, nil
}

func (s *Syncer) requiredMaterialization(data *messageData) materializationWork {
	work := s.pendingAttachmentRepairs[data.message.SourceMessageID]
	if s.opts.AttachmentsDir != "" {
		if data.mimeIncomplete {
			work |= materializeMIME
		}
		for _, att := range data.attachments {
			if len(att.Content) > 0 {
				work |= materializeMIME
				break
			}
		}
	}
	if s.opts.RemoteImages != nil && data.message.MessageType == store.MessageTypeEmail && data.bodyHTML != "" {
		work |= archiveRemoteImages
	}
	return work
}

func (s *Syncer) archiveMessageRemoteImages(ctx context.Context, id int64, html string, mimePending bool) error {
	if s.opts.RemoteImages == nil {
		return fmt.Errorf("%w: %w", errRemoteImageArchival, errRemoteImagesDisabled)
	}
	archived := s.opts.RemoteImages.ArchiveWithOptions(ctx, s.store, s.opts.AttachmentsDir, id, html,
		remoteimage.ArchiveOptions{PreserveExpectedAttachments: mimePending})
	for _, imageErr := range archived.Errors {
		s.logger.Warn("failed to archive remote image", "message", id, "error", imageErr)
	}
	if archived.Retry {
		return fmt.Errorf("%w: %w", errRemoteImageArchival, errors.Join(archived.Errors...))
	}
	return nil
}

// maxImageAttempts ends the retries for a message about three days after its first
// failure.
const maxImageAttempts = 8

// maxImageReplayTime bounds how long earlier images can delay new mail in one
// run. Each message can take a minute when its hosts do not answer.
var maxImageReplayTime = 2 * time.Minute

var errRemoteImagesDisabled = errors.New("remote image archiving must be enabled to finish pending work")

// imageHistory is what earlier runs recorded about a message's remote images
// since the message was last complete.
type imageHistory struct {
	// recorded reports whether a run had images to save.
	recorded bool
	// attempts counts the runs that tried and failed, the last one at last. A run
	// in which only another file failed, or in which downloads were turned off, is
	// not an attempt.
	attempts int
	last     time.Time
}

func (s *Syncer) imageHistory(ctx context.Context, sourceID int64, messageID string) (imageHistory, error) {
	items, err := s.store.ListRemoteImageErrorsContext(ctx, sourceID, messageID)
	if err != nil {
		return imageHistory{}, err
	}
	history := imageHistory{recorded: len(items) > 0}
	runs := map[int64]struct{}{}
	for _, item := range items {
		if strings.Contains(item.ErrorMessage, errRemoteImageArchival.Error()) &&
			!strings.Contains(item.ErrorMessage, errRemoteImagesDisabled.Error()) {
			runs[item.SyncRunID] = struct{}{}
			history.last = item.CreatedAt
		}
	}
	history.attempts = len(runs)
	return history, nil
}

// finishImageWork leaves only the message's other files pending, so that their
// failures do not request the images again.
func (s *Syncer) finishImageWork(messageID string) {
	s.pendingAttachmentRepairs[messageID] &^= archiveRemoteImages
}

// imageRetryDelay is how long after the last failed attempt the next one waits.
func imageRetryDelay(attempts int) time.Duration {
	if attempts <= 1 {
		return 0
	}
	return time.Hour << (attempts - 2)
}

func (s *Syncer) repairPendingAttachments(ctx context.Context, sourceID int64, messageID string) error {
	work := s.pendingAttachmentRepairs[messageID]
	if work == 0 {
		return s.resolveAcquisition(messageID)
	}
	var images imageHistory
	if s.opts.RemoteImages != nil {
		var err error
		if images, err = s.imageHistory(ctx, sourceID, messageID); err != nil {
			return err
		}
	}
	// Older attachment-only debt can predate durable image tracking. Publish
	// the currently enabled image obligation before finishing that old debt,
	// so a later interruption or configuration change cannot hide the work.
	// Debt that once included images is attachment-only because they are done.
	if work&archiveRemoteImages == 0 && s.opts.RemoteImages != nil && !images.recorded {
		work |= archiveRemoteImages
		if err := s.writeSyncItem(s.acquisitionSyncID, messageID, syncItemPhaseIngest,
			store.SyncRunItemStatusError, materializationKind(work), errors.New(store.SyncRunItemFilesPendingMessage)); err != nil { //nolint:staticcheck // ST1005: the status list matches this exact marker text.
			return fmt.Errorf("%w: extend pending image work: %w", errAcquisitionFailureRecord, err)
		}
	}
	var pendingErr error
	_, mimeInconclusive := s.deferredAttachmentRepairs[messageID]
	if work&materializeMIME != 0 {
		inconclusive, err := s.repairPendingMIME(ctx, sourceID, messageID)
		mimeInconclusive = inconclusive
		if errors.Is(err, errAcquisitionFailureRecord) {
			return err
		}
		if err != nil {
			pendingErr = fmt.Errorf("%w: %w", errAttachmentMaterialization, err)
		}
		if inconclusive && err == nil {
			s.pendingAttachmentRepairs[messageID] = work &^ materializeMIME
		}
	}
	// Image archival is independent of MIME publication. In particular it must
	// run even when another attachment cannot be materialized.
	imagesNow := work&archiveRemoteImages != 0
	if imagesNow && s.opts.RemoteImages != nil {
		switch {
		case images.attempts >= maxImageAttempts:
			s.logger.Warn("giving up on remote images that keep failing", "message", messageID, "attempts", images.attempts)
			imagesNow = false
			work &^= archiveRemoteImages
			s.pendingAttachmentRepairs[messageID] = work
		case time.Since(images.last) < imageRetryDelay(images.attempts) || s.imageReplayTime >= maxImageReplayTime:
			imagesNow = false
			if pendingErr == nil {
				// The work stays pending without counting as an attempt.
				s.pendingAttachmentRepairs[messageID] = archiveRemoteImages
				if err := s.writeSyncItem(s.acquisitionSyncID, messageID, syncItemPhaseIngest,
					store.SyncRunItemStatusError, syncItemKindRemoteImageError, errors.New(store.SyncRunItemFilesPendingMessage)); err != nil { //nolint:staticcheck // ST1005: the status list matches this exact marker text.
					return fmt.Errorf("%w: postpone pending image work: %w", errAcquisitionFailureRecord, err)
				}
				return nil
			}
		}
	}
	if imagesNow {
		start := time.Now()
		ids, err := s.store.MessageExistsBatchContext(ctx, sourceID, []string{messageID})
		if err == nil {
			message, readErr := s.store.GetMessageContext(ctx, ids[messageID])
			if readErr != nil {
				err = readErr
			} else {
				err = s.archiveMessageRemoteImages(ctx, message.ID, message.BodyHTML, mimeInconclusive || pendingErr != nil)
			}
		}
		s.imageReplayTime += time.Since(start)
		if err != nil {
			if !errors.Is(err, errRemoteImageArchival) {
				err = fmt.Errorf("%w: %w", errRemoteImageArchival, err)
			}
			pendingErr = errors.Join(pendingErr, err)
		} else if pendingErr != nil {
			s.finishImageWork(messageID)
		}
	}
	if pendingErr != nil {
		return pendingErr
	}
	return s.settleAcquisition(messageID)
}

// Replay file obligations independently of Gmail enumeration. The retained
// message is the authority for this work, including after provider deletion.
func (s *Syncer) replayLocalMaterialization(ctx context.Context, syncID, sourceID int64, checkpoint *store.Checkpoint) ([]string, error) {
	ids := make([]string, 0, len(s.pendingAttachmentRepairs))
	for id := range s.pendingAttachmentRepairs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if err := s.repairPendingAttachments(ctx, sourceID, id); err != nil {
			if ctx.Err() != nil || errors.Is(err, store.ErrSyncRunSuperseded) || errors.Is(err, errAcquisitionFailureRecord) {
				return nil, err
			}
			if recErr := s.recordAcquisitionFailure(syncID, id, syncItemPhaseIngest, syncItemKindIngestError, err); recErr != nil {
				return nil, recErr
			}
			checkpoint.ErrorsCount++
		}
	}
	return ids, nil
}
