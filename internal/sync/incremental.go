package sync

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"runtime/debug"
	"slices"
	"sort"
	"strconv"
	"time"

	"go.kenn.io/msgvault/internal/gmail"
	"go.kenn.io/msgvault/internal/store"
)

// Incremental consumes Gmail History or resumes an already-pinned recovery.
// It returns ErrHistoryExpired when an ordinary incremental cursor expires
// and the caller must initiate full history recovery.
//
// The caller must resolve the correct *store.Source before calling this
// method. This avoids ambiguity when multiple sources share the same
// identifier (e.g. a Gmail and IMAP source for the same email address).
func (s *Syncer) Incremental(ctx context.Context, source *store.Source) (summary *gmail.SyncSummary, err error) {
	if source == nil {
		return nil, errors.New("no source provided - run full sync first")
	}
	if s.opts.RefreshLabels {
		return nil, errors.New("label refresh requires a full sync")
	}
	return s.runWithSyncExecution(ctx, source.ID, func(execution *store.SyncExecution) (*gmail.SyncSummary, error) {
		prior, err := s.store.GetLatestCheckpointedSyncContext(ctx, source.ID)
		if err != nil && !errors.Is(err, store.ErrSyncRunNotFound) {
			return nil, err
		}
		if isPinnedHistoryRecovery(prior) {
			return s.recoverExpiredHistory(ctx, source, execution)
		}
		return s.incremental(ctx, source, execution)
	})
}

func (s *Syncer) incremental(
	ctx context.Context, source *store.Source, execution *store.SyncExecution,
) (summary *gmail.SyncSummary, err error) {
	return s.incrementalWithRecovery(ctx, source, execution, false)
}

func (s *Syncer) incrementalWithRecovery(
	ctx context.Context, source *store.Source, execution *store.SyncExecution, recovery bool,
) (summary *gmail.SyncSummary, err error) {
	startTime := time.Now()
	summary = &gmail.SyncSummary{StartTime: startTime}

	// Get last history ID
	if !source.SyncCursor.Valid || source.SyncCursor.String == "" {
		return nil, fmt.Errorf("no history ID for %s - run full sync first", source.Identifier)
	}

	startHistoryID, err := strconv.ParseUint(source.SyncCursor.String, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("invalid history ID %q: %w", source.SyncCursor.String, err)
	}

	// Read pending debt before creating a run so a read error leaves no failed run.
	pendingReplayIDs, err := s.pendingAcquisitionReplayIDs(ctx, source.ID)
	if err != nil {
		return nil, fmt.Errorf("find pending acquisition replays: %w", err)
	}

	var predecessorID int64
	var acquisition *recoveryCounts
	if recovery {
		prior, err := s.store.GetLatestCheckpointedSyncContext(ctx, source.ID)
		if err != nil {
			return nil, fmt.Errorf("find Gmail catch-up predecessor: %w", err)
		}
		predecessorID = prior.ID
		cp, err := decodeRecoveryCheckpoint(prior.CursorBefore.String)
		if err != nil {
			return nil, err
		}
		acquisition = cp.Acquisition
	}

	// Start sync
	fingerprint := ""
	if recovery {
		fingerprint = s.historyRecoveryFingerprint()
	}
	syncID, err := s.startSync(ctx, execution, "incremental", fingerprint)
	if err != nil {
		return nil, fmt.Errorf("start sync: %w", err)
	}
	scoped := *s
	scoped.store = s.store.ScopedToSync(source.ID, syncID)
	s = &scoped
	summary.SyncRunID = syncID

	s.setAcquisitionReplay(syncID, pendingReplayIDs)

	// Defer failure handling — recover from panics and return as error
	defer func() {
		if r := recover(); r != nil {
			stack := debug.Stack()
			s.logger.Error("sync panic recovered", "panic", r, "stack", string(stack))
			if failErr := s.store.FailSync(syncID, fmt.Sprintf("panic: %v", r)); failErr != nil {
				s.logger.Error("failed to record sync failure", "error", failErr)
			}
			summary = nil
			err = fmt.Errorf("sync panicked: %v", r)
		}
	}()

	checkpoint := &store.Checkpoint{}
	if recovery {
		state := &syncState{
			checkpoint: checkpoint, recoveryPhase: recoveryCatchup, acquisition: acquisition,
			handoffCursor: source.SyncCursor.String, predecessorID: predecessorID,
		}
		checkpoint, err = state.durableCheckpoint()
		if err != nil {
			s.failStoppedSync(syncID, err)
			return nil, err
		}
		if err := s.store.UpdateSyncCheckpointContext(ctx, syncID, checkpoint); err != nil {
			s.failStoppedSync(syncID, err)
			return nil, fmt.Errorf("inherit Gmail catch-up checkpoint: %w", err)
		}
	}

	// Get profile for current history ID
	profile, err := s.client.GetProfile(ctx)
	if err != nil {
		_ = s.store.FailSync(syncID, err.Error())
		return nil, fmt.Errorf("get profile: %w", err)
	}

	if err := s.refreshProfileIdentity(ctx, source, profile); err != nil {
		_ = s.store.FailSync(syncID, err.Error())
		return nil, err
	}

	s.logger.Info("incremental sync", "email", source.Identifier, "start_history", startHistoryID, "current_history", profile.HistoryID)

	// Settle any discovery debt a previous run parked, before the up-to-date
	// check can return. A wound-down archive syncs to a no-op indefinitely, so a
	// drain behind that return would never run again for the account that needs
	// it most. Unlike the post-completion hook below, this re-derives evidence
	// from local messages and costs one key lookup when there is no debt.
	s.drainIdentityDiscoveryBacklog(ctx, source.ID)

	// If history IDs match, nothing to do locally — but provider inventory can
	// change while a mailbox is idle, so the post-completion hook still runs,
	// flagged as a no-op so it only reaches for the provider when a refresh is
	// owed (never succeeded, previously failed, or stale).
	if startHistoryID >= profile.HistoryID && len(pendingReplayIDs) == 0 {
		s.logger.Info("already up to date")
		if err := s.completeSyncWithoutHook(
			ctx, syncID, source.ID, strconv.FormatUint(profile.HistoryID, 10), true,
		); err != nil {
			return nil, err
		}
		s.runSuccessfulSyncHook(ctx, source, recovery)
		summary.EndTime = time.Now()
		summary.Duration = summary.EndTime.Sub(summary.StartTime)
		summary.FinalHistoryID = profile.HistoryID
		return summary, nil
	}

	// Sync labels first (new labels may have been created)
	labelMap, err := s.syncLabels(ctx, source.ID)
	if err != nil {
		_ = s.store.FailSync(syncID, err.Error())
		return nil, fmt.Errorf("sync labels: %w", err)
	}

	var discoveryHealth pageDiscoveryHealth

	// Retry earlier acquisition failures inside this scoped run, before history
	// selection, so an idle mailbox still works off its durable debt.
	if len(pendingReplayIDs) > 0 {
		replayedIDs, err := s.replayAcquisitionFailures(
			ctx, syncID, source.ID, pendingReplayIDs, labelMap, checkpoint, summary,
		)
		if err != nil {
			// Preserve replay progress even when cancellation stopped the sync.
			if checkpointErr := s.store.UpdateSyncCheckpointContext(context.WithoutCancel(ctx), syncID, checkpoint); checkpointErr != nil {
				s.logger.Warn("failed to save checkpoint before failing sync", "error", checkpointErr)
			}
			s.failStoppedSync(syncID, err)
			return nil, err
		}
		if len(replayedIDs) > 0 {
			discoveryHealth.observe(s.runPageIdentityDiscovery(ctx, source.ID, replayedIDs))
			if ctxErr := ctx.Err(); ctxErr != nil {
				err := fmt.Errorf("sync canceled during replay identity discovery: %w", ctxErr)
				s.failStoppedSync(syncID, err)
				return nil, err
			}
		}
		if err := s.store.UpdateSyncCheckpointContext(ctx, syncID, checkpoint); err != nil {
			s.logger.Warn("failed to save replay checkpoint", "error", err)
		}
	}

	if startHistoryID < profile.HistoryID {
		trashRemovalIDs := make(map[string]struct{})
		// Process history
		pageToken := ""

		for {
			historyResp, err := s.client.ListHistory(ctx, startHistoryID, pageToken)
			if err != nil {
				// Check for 404 - history too old
				if _, ok := errors.AsType[*gmail.NotFoundError](err); ok {
					s.logger.Info("gmail history expired; history recovery required")
					_ = s.store.FailSync(syncID, "history too old")
					// Callers start History recovery on ErrHistoryExpired.
					return nil, ErrHistoryExpired
				}
				_ = s.store.FailSync(syncID, err.Error())
				return nil, fmt.Errorf("list history: %w", err)
			}

			// Collect all message IDs referenced in this page for a single batch existence check
			allIDs := make(map[string]bool)
			for _, record := range historyResp.History {
				for _, msg := range record.MessagesAdded {
					allIDs[msg.Message.ID] = true
				}
				for _, item := range record.LabelsAdded {
					allIDs[item.Message.ID] = true
				}
				for _, item := range record.LabelsRemoved {
					allIDs[item.Message.ID] = true
				}
			}
			idList := make([]string, 0, len(allIDs))
			for id := range allIDs {
				idList = append(idList, id)
			}
			existingMap, err := s.store.MessageExistsBatchContext(ctx, source.ID, idList)
			if err != nil {
				_ = s.store.FailSync(syncID, err.Error())
				return nil, fmt.Errorf("check existing messages: %w", err)
			}

			// Collect new message IDs to batch-fetch and deleted IDs to batch-mark
			newMsgThreads := make(map[string]string) // deduplicates by ID
			deletedSet := make(map[string]bool)
			updatedExisting := make(map[string]struct{})
			identityDiscoverySet := make(map[string]struct{})

			for _, record := range historyResp.History {
				for _, msg := range record.MessagesAdded {
					if _, exists := existingMap[msg.Message.ID]; !exists {
						newMsgThreads[msg.Message.ID] = msg.Message.ThreadID
					} else {
						identityDiscoverySet[msg.Message.ID] = struct{}{}
					}
				}
				for _, msg := range record.MessagesDeleted {
					deletedSet[msg.Message.ID] = true
				}
				for _, item := range record.LabelsRemoved {
					_, exists := existingMap[item.Message.ID]
					if exists && slices.Contains(item.LabelIDs, "TRASH") {
						trashRemovalIDs[item.Message.ID] = struct{}{}
					}
					// Removing Spam or Trash can make a previously skipped
					// message eligible. Its current labels decide at fetch time.
					if s.opts.GmailSkipSpamTrash && !exists && hasGmailSpamOrTrash(item.LabelIDs) {
						newMsgThreads[item.Message.ID] = item.Message.ThreadID
					}
				}
			}
			for _, record := range historyResp.History {
				if err := s.processLabelChanges(ctx, syncID, source.ID, record, labelMap, existingMap, newMsgThreads, updatedExisting, identityDiscoverySet, checkpoint, summary); err != nil {
					s.failHistoryPage(syncID, checkpoint.MessagesAdded, err)
					return nil, err
				}
			}
			checkpoint.MessagesUpdated += int64(len(updatedExisting))
			checkpoint.MessagesProcessed += int64(len(newMsgThreads) + len(deletedSet) + len(updatedExisting))
			newMsgIDs := make([]string, 0, len(newMsgThreads))
			for id := range newMsgThreads {
				newMsgIDs = append(newMsgIDs, id)
			}
			deletedIDs := make([]string, 0, len(deletedSet))
			for id := range deletedSet {
				deletedIDs = append(deletedIDs, id)
			}

			// Batch-fetch and ingest new messages
			if len(newMsgIDs) > 0 {
				groups := rawMessageGroups{syncer: s, messageIDs: newMsgIDs}
				for i, fetch := range groups.all(ctx) {
					raw := fetch.Message
					if raw == nil {
						if kind, gone := messageGoneKind(fetch.Err); gone {
							s.logger.Debug("skipping message deleted before fetch", "id", newMsgIDs[i])
							s.recordSyncItem(syncID, newMsgIDs[i], syncItemPhaseFetch, store.SyncRunItemStatusSkipped, kind, fetch.Err)
							continue
						}
						errMsg := syncItemErrorMessage(fetch.Err, errRawBatchMissing.Error())
						s.logger.Warn("failed to fetch message", "id", newMsgIDs[i], "error", errMsg)
						if err := s.recordAcquisitionFailure(syncID, newMsgIDs[i], syncItemPhaseFetch, syncItemKindFetchError, fetch.Err); err != nil {
							s.failHistoryPage(syncID, checkpoint.MessagesAdded, err)
							return nil, err
						}
						checkpoint.ErrorsCount++
						continue
					}
					if s.skipGmailAcquisition(syncID, newMsgIDs[i], raw.LabelIDs) {
						summary.MessagesSkipped++
						continue
					}
					threadID := newMsgThreads[newMsgIDs[i]]
					_, err := s.ingestMessage(
						ctx, source.ID, raw, threadID, labelMap,
					)
					if err != nil {
						s.logger.Warn("failed to ingest added message", "id", newMsgIDs[i], "error", err)
					}
					_, acquired, recErr := s.recordIngestOutcome(syncID, newMsgIDs[i], err, checkpoint)
					if recErr != nil {
						s.failHistoryPage(syncID, checkpoint.MessagesAdded, recErr)
						return nil, recErr
					}
					if !acquired {
						continue
					}
					checkpoint.MessagesAdded++
					summary.BytesDownloaded += int64(len(raw.Raw))
					identityDiscoverySet[newMsgIDs[i]] = struct{}{}
				}
				if groups.err != nil {
					s.logger.Warn("failed to batch fetch messages", "error", groups.err)
					for _, id := range groups.missing {
						if err := s.recordAcquisitionFailure(syncID, id, syncItemPhaseFetch, syncItemKindBatchFetchError, groups.err); err != nil {
							s.failHistoryPage(syncID, checkpoint.MessagesAdded, err)
							return nil, err
						}
					}
					checkpoint.ErrorsCount += int64(len(groups.missing))
				}

				// Newly-persisted messages get embed_gen = NULL by column
				// default, so the scan-and-fill embed worker picks them up
				// automatically — no sync-time enqueue step is needed.
			}

			// Batch-mark deleted messages
			if len(deletedIDs) > 0 {
				if err := s.store.MarkMessagesDeletedBatch(ctx, source.ID, deletedIDs); err != nil {
					s.logger.Warn("failed to batch mark messages deleted", "error", err)
					for _, id := range deletedIDs {
						s.recordSyncItem(syncID, id, syncItemPhaseDelete, store.SyncRunItemStatusError, syncItemKindDeleteError, err)
					}
					checkpoint.ErrorsCount += int64(len(deletedIDs))
					s.failHistoryPage(syncID, checkpoint.MessagesAdded, err)
					return nil, fmt.Errorf("save deleted-message state: %w", err)
				}
			}

			identityDiscoveryIDs := make([]string, 0, len(identityDiscoverySet))
			for id := range identityDiscoverySet {
				identityDiscoveryIDs = append(identityDiscoveryIDs, id)
			}
			sort.Strings(identityDiscoveryIDs)
			discoveryHealth.observe(s.runPageIdentityDiscovery(ctx, source.ID, identityDiscoveryIDs))
			if ctxErr := ctx.Err(); ctxErr != nil {
				err := fmt.Errorf("sync canceled during identity discovery: %w", ctxErr)
				s.failHistoryPage(syncID, checkpoint.MessagesAdded, err)
				return nil, err
			}

			// Report progress
			s.progress.OnProgress(checkpoint.MessagesProcessed, checkpoint.MessagesAdded, summary.MessagesSkipped)

			// Save checkpoint
			pageToken = historyResp.NextPageToken
			if !recovery {
				checkpoint.PageToken = pageToken
			}
			// Recovery preserves the catchup envelope and H, not this History
			// page token: retries replay from H (see recoveryCheckpoint).
			// A completed batch remains resumable if cancellation races the write.
			if err := s.store.UpdateSyncCheckpointContext(context.WithoutCancel(ctx), syncID, checkpoint); err != nil {
				if recovery {
					s.failStoppedSync(syncID, err)
					return nil, fmt.Errorf("save Gmail catch-up checkpoint: %w", err)
				}
				s.logger.Warn("failed to save checkpoint", "error", err)
			}

			// No more pages
			if pageToken == "" {
				break
			}
		}
		if len(trashRemovalIDs) > 0 {
			messageIDs := slices.Sorted(maps.Keys(trashRemovalIDs))
			if err := s.reconcileGmailTrashRemovals(ctx, source.ID, messageIDs); err != nil {
				s.failStoppedSync(syncID, err)
				return nil, fmt.Errorf("reconcile Gmail Trash removals: %w", err)
			}
		}
	}

	// Debt parked by an earlier page of this run is settled now, provided the
	// run showed discovery recovering.
	if discoveryHealth.shouldDrainAtCompletion() {
		s.drainIdentityDiscoveryBacklog(ctx, source.ID)
	}

	// Acquisition errors with durable retry debt may advance, including during
	// recovery catch-up. Label and deletion persistence failures return above
	// to retain History for the next attempt.
	historyIDStr := strconv.FormatUint(profile.HistoryID, 10)
	if checkpoint.ErrorsCount > 0 {
		s.logger.Warn("incremental sync completed with errors",
			"errors", checkpoint.ErrorsCount,
			"history_id", historyIDStr)
	}
	// Mark sync complete before running best-effort provider maintenance.
	mailboxChanged := recovery || startHistoryID < profile.HistoryID || checkpoint.MessagesAdded > 0
	if err := s.completeSyncAndRunHook(ctx, syncID, historyIDStr, source, mailboxChanged); err != nil {
		return nil, err
	}

	// Build summary
	summary.EndTime = time.Now()
	summary.Duration = summary.EndTime.Sub(summary.StartTime)
	summary.MessagesFound = checkpoint.MessagesProcessed
	summary.MessagesAdded = checkpoint.MessagesAdded
	summary.MessagesUpdated = checkpoint.MessagesUpdated
	summary.Errors = checkpoint.ErrorsCount
	summary.FinalHistoryID = profile.HistoryID

	s.progress.OnProgress(checkpoint.MessagesProcessed, checkpoint.MessagesAdded, summary.MessagesSkipped)
	if !recovery {
		s.progress.OnComplete(summary)
	}
	return summary, nil
}

// failHistoryPage fails a run partway through a History page, keeping its count
// of added messages. A retry replays the page's label changes but skips stored
// messages, so the additions would otherwise never be counted.
func (s *Syncer) failHistoryPage(syncID, added int64, err error) {
	if saveErr := s.store.UpdateSyncMessagesAdded(syncID, added); saveErr != nil {
		s.logger.Warn("failed to save added count before failing sync", "error", saveErr)
	}
	s.failStoppedSync(syncID, err)
}

// replayAcquisitionFailures retries earlier acquisition failures, skipping IDs that
// already reached the archive. It fetches and ingests locally; repeated failures
// remain eligible for the next run.
func (s *Syncer) replayAcquisitionFailures(
	ctx context.Context,
	syncID, sourceID int64,
	messageIDs []string,
	labelMap map[string]int64,
	checkpoint *store.Checkpoint,
	summary *gmail.SyncSummary,
) ([]string, error) {
	if len(messageIDs) == 0 {
		return nil, nil
	}

	existing, err := s.store.MessageExistsWithRawBatchContext(ctx, sourceID, messageIDs)
	if err != nil {
		return nil, fmt.Errorf("check replay messages: %w", err)
	}
	// An archived message whose original is missing is restored even in Spam
	// or Trash; only new mail there is skipped.
	var archived map[string]int64
	if s.opts.GmailSkipSpamTrash {
		archived, err = s.store.MessageExistsBatchContext(ctx, sourceID, messageIDs)
		if err != nil {
			return nil, fmt.Errorf("check archived replay messages: %w", err)
		}
	}
	fetchIDs := make([]string, 0, len(messageIDs))
	reconcileIDs := make([]string, 0, len(messageIDs))
	for _, messageID := range messageIDs {
		if _, ok := existing[messageID]; !ok {
			fetchIDs = append(fetchIDs, messageID)
		} else {
			if err := s.repairPendingAttachments(ctx, sourceID, messageID); err != nil {
				if ctx.Err() != nil || errors.Is(err, store.ErrSyncRunSuperseded) || errors.Is(err, errAcquisitionFailureRecord) {
					return nil, err
				}
				if recErr := s.recordAcquisitionFailure(syncID, messageID, syncItemPhaseIngest, syncItemKindIngestError, err); recErr != nil {
					return nil, recErr
				}
				checkpoint.ErrorsCount++
			}
			reconcileIDs = append(reconcileIDs, messageID)
		}
	}

	batchSize := 10
	if s.opts.BatchSize > 0 {
		batchSize = s.opts.BatchSize
	}
	successfulIDs := make([]string, 0, len(fetchIDs))
	for batchStart := 0; batchStart < len(fetchIDs); batchStart += batchSize {
		batchEnd := min(batchStart+batchSize, len(fetchIDs))
		batchIDs := fetchIDs[batchStart:batchEnd]
		checkpoint.MessagesProcessed += int64(len(batchIDs))
		results, fetchErr := s.getMessagesRawBatchWithDiagnostics(ctx, batchIDs)
		if fetchErr != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			if errors.Is(fetchErr, context.Canceled) || errors.Is(fetchErr, context.DeadlineExceeded) {
				return nil, fetchErr
			}
			s.logger.Warn("failed to batch fetch replay messages", "error", fetchErr)
			for _, messageID := range batchIDs {
				if err := s.recordAcquisitionFailure(syncID, messageID, syncItemPhaseFetch, syncItemKindBatchFetchError, fetchErr); err != nil {
					return nil, err
				}
			}
			checkpoint.ErrorsCount += int64(len(batchIDs))
			// A completed batch remains resumable if cancellation races the write.
			if err := s.store.UpdateSyncCheckpointContext(context.WithoutCancel(ctx), syncID, checkpoint); err != nil {
				return nil, fmt.Errorf("checkpoint replay batch: %w", err)
			}
			continue
		}
		for i, messageID := range batchIDs {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			result := results[i]
			if result.Message == nil {
				if kind, gone := messageGoneKind(result.Err); gone {
					s.recordSyncItem(syncID, messageID, syncItemPhaseFetch, store.SyncRunItemStatusSkipped, kind, result.Err)
					summary.MessagesSkipped++
					continue
				}
				errMsg := syncItemErrorMessage(result.Err, errRawBatchMissing.Error())
				err := errors.New(errMsg)
				if recErr := s.recordAcquisitionFailure(syncID, messageID, syncItemPhaseFetch, syncItemKindFetchError, err); recErr != nil {
					return nil, recErr
				}
				checkpoint.ErrorsCount++
				continue
			}

			if _, ok := archived[messageID]; !ok && s.skipGmailAcquisition(syncID, messageID, result.Message.LabelIDs) {
				summary.MessagesSkipped++
				continue
			}
			_, err := s.ingestMessage(ctx, sourceID, result.Message, result.Message.ThreadID, labelMap)
			if err != nil && (errors.Is(err, store.ErrSyncRunSuperseded) || ctx.Err() != nil) {
				return nil, err
			}
			_, acquired, recErr := s.recordIngestOutcome(syncID, messageID, err, checkpoint)
			if recErr != nil {
				return nil, recErr
			}
			if !acquired {
				continue
			}
			checkpoint.MessagesAdded++
			summary.BytesDownloaded += int64(len(result.Message.Raw))
			successfulIDs = append(successfulIDs, messageID)
			reconcileIDs = append(reconcileIDs, messageID)
		}
		if err := s.store.UpdateSyncCheckpointContext(ctx, syncID, checkpoint); err != nil {
			return nil, fmt.Errorf("checkpoint replay batch: %w", err)
		}
	}

	if err := s.reconcileGmailTrashRemovals(ctx, sourceID, reconcileIDs); err != nil {
		if errors.Is(err, store.ErrSyncRunSuperseded) {
			return nil, err
		}
		for _, id := range reconcileIDs {
			if recErr := s.recordAcquisitionFailure(syncID, id, syncItemPhaseFetch, syncItemKindFetchError, err); recErr != nil {
				return nil, recErr
			}
		}
		return nil, err
	}
	return successfulIDs, nil
}

// processLabelChanges handles label additions and removals for messages.
// existingMap maps source_message_id -> internal message_id for known messages.
// Acquisition failures may continue only if their retry debt was persisted.
// Existing-message mutations have no acquisition replay, so their failures
// must retain History for the next attempt.
func (s *Syncer) processLabelChanges(ctx context.Context, syncID, sourceID int64, record gmail.HistoryRecord, labelMap map[string]int64, existingMap map[string]int64, newMsgThreads map[string]string, updatedExisting, identityDiscoverySet map[string]struct{}, checkpoint *store.Checkpoint, summary *gmail.SyncSummary) error {
	for _, item := range record.LabelsAdded {
		if _, exists := existingMap[item.Message.ID]; !exists {
			if _, pending := newMsgThreads[item.Message.ID]; pending {
				continue
			}
		}
		_, existedBeforeChange := existingMap[item.Message.ID]
		updated, discoverable, err := s.handleLabelChange(ctx, syncID, sourceID, item.Message.ID, item.Message.ThreadID, item.LabelIDs, labelMap, true, existingMap, checkpoint, summary)
		if discoverable {
			identityDiscoverySet[item.Message.ID] = struct{}{}
		}
		if err != nil {
			if existedBeforeChange || errors.Is(err, errAcquisitionFailureRecord) {
				return fmt.Errorf("add labels for message %s: %w", item.Message.ID, err)
			}
			s.logLabelChangeError("add", item.Message.ID, err)
			continue
		}
		if updated {
			updatedExisting[item.Message.ID] = struct{}{}
		}
	}
	for _, item := range record.LabelsRemoved {
		updated, discoverable, err := s.handleLabelChange(ctx, syncID, sourceID, item.Message.ID, item.Message.ThreadID, item.LabelIDs, labelMap, false, existingMap, checkpoint, summary)
		if err != nil {
			return fmt.Errorf("remove labels for message %s: %w", item.Message.ID, err)
		}
		if discoverable {
			identityDiscoverySet[item.Message.ID] = struct{}{}
		}
		if updated {
			updatedExisting[item.Message.ID] = struct{}{}
		}
	}
	return nil
}

// handleLabelChange processes a label addition or removal.
// For existing messages, applies the label diff directly without any API calls.
// For unknown messages with labels being added, fetches and ingests the message.
func (s *Syncer) handleLabelChange(ctx context.Context, syncID, sourceID int64, messageID, threadID string, gmailLabelIDs []string, labelMap map[string]int64, isAdd bool, existingMap map[string]int64, checkpoint *store.Checkpoint, summary *gmail.SyncSummary) (bool, bool, error) {
	internalID, exists := existingMap[messageID]

	if !exists {
		// Message doesn't exist locally - if adding labels, we should fetch it
		if isAdd {
			checkpoint.MessagesProcessed++
			raw, err := s.client.GetMessageRaw(ctx, messageID)
			if err != nil {
				if kind, gone := messageGoneKind(err); gone {
					s.recordSyncItem(syncID, messageID, syncItemPhaseFetch, store.SyncRunItemStatusSkipped, kind, err)
					return false, false, err
				}
				if recErr := s.recordAcquisitionFailure(syncID, messageID, syncItemPhaseFetch, syncItemKindFetchError, err); recErr != nil {
					return false, false, recErr
				}
				checkpoint.ErrorsCount++
				return false, false, err
			}
			if raw != nil && s.skipGmailAcquisition(syncID, messageID, raw.LabelIDs) {
				summary.MessagesSkipped++
				return false, false, nil
			}
			_, err = s.ingestMessage(
				ctx, sourceID, raw, threadID, labelMap,
			)
			committedID, acquired, recErr := s.recordIngestOutcome(syncID, messageID, err, checkpoint)
			if committedID != 0 {
				existingMap[messageID] = committedID
			}
			if recErr != nil {
				return false, false, recErr
			}
			if !acquired {
				return false, false, err
			}
			// Later label events in this sync must take the existing-message
			// path, or a transient refetch failure would leave retry debt for a
			// message that is already archived.
			if err == nil {
				ingested, lookupErr := s.store.MessageExistsBatch(sourceID, []string{messageID})
				if lookupErr != nil {
					return false, false, fmt.Errorf("look up ingested message: %w", lookupErr)
				}
				if id, ok := ingested[messageID]; ok {
					existingMap[messageID] = id
				}
			}
			// The new message gets embed_gen = NULL by column default, so
			// the scan-and-fill embed worker picks it up automatically — no
			// sync-time enqueue step is needed.
			checkpoint.MessagesAdded++
			if raw != nil {
				summary.BytesDownloaded += int64(len(raw.Raw))
			}
			return false, true, err
		}
		// Removing labels from non-existent message is a no-op
		return false, false, nil
	}

	// Convert Gmail label IDs to internal label IDs
	var labelIDs []int64
	for _, gmailID := range gmailLabelIDs {
		id, ok := labelMap[gmailID]
		if !ok {
			if isAdd {
				continue
			}
			// History can report a removal after Gmail has deleted the label.
			var err error
			id, err = s.store.LabelIDContext(ctx, sourceID, gmailID)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return false, false, err
			}
		}
		labelIDs = append(labelIDs, id)
	}

	// Apply label diff directly — no API call needed
	if isAdd {
		if err := s.store.AddMessageLabels(ctx, internalID, labelIDs); err != nil {
			return false, false, err
		}
		return true, true, nil
	}
	if err := s.store.RemoveMessageLabels(ctx, internalID, labelIDs); err != nil {
		return false, false, err
	}
	return true, true, nil
}

// reconcileGmailTrashRemovals waits until History is consumed before checking
// current labels, so an older removal cannot clear a mark on a re-trashed message.
func (s *Syncer) reconcileGmailTrashRemovals(
	ctx context.Context,
	sourceID int64,
	messageIDs []string,
) error {
	marked, err := s.store.MarkedSourceMessageIDsBatchContext(ctx, sourceID, messageIDs)
	if err != nil {
		return fmt.Errorf("check marked Gmail messages: %w", err)
	}
	messageIDs = slices.DeleteFunc(slices.Clone(messageIDs), func(id string) bool {
		_, ok := marked[id]
		return !ok
	})
	if len(messageIDs) == 0 {
		return nil
	}
	reader, ok := s.client.(messageLabelBatchReader)
	if !ok {
		return errors.New("label reader unavailable after Trash removal")
	}
	results, err := reader.GetMessageLabelsBatch(ctx, messageIDs)
	if err != nil {
		return fmt.Errorf("fetch final Gmail labels: %w", err)
	}
	for i, messageID := range messageIDs {
		if i >= len(results) {
			return fmt.Errorf("fetch final Gmail labels for %s: missing batch result", messageID)
		}
		result := results[i]
		if result.Err != nil {
			if _, gone := messageGoneKind(result.Err); gone {
				continue
			}
			return fmt.Errorf("fetch final Gmail labels for %s: %w", messageID, result.Err)
		}
		if _, err := s.clearRestoredGmailMessage(ctx, sourceID, messageID, result.LabelIDs); err != nil {
			return fmt.Errorf("clear deletion mark for restored message %s: %w", messageID, err)
		}
	}
	return nil
}

func (s *Syncer) clearRestoredGmailMessage(ctx context.Context, sourceID int64, messageID string, labels []string) (bool, error) {
	if slices.Contains(labels, "TRASH") {
		return false, nil
	}
	if err := s.store.ClearMessageDeletedFromSourceContext(ctx, sourceID, messageID); err != nil {
		return false, err
	}
	return true, nil
}

// logLabelChangeError logs label change errors, downgrading "not found"
// to a debug-level message since deleted messages are expected during
// incremental sync (e.g., spam auto-deleted between sync runs).
func (s *Syncer) logLabelChangeError(action, messageID string, err error) {
	if _, ok := errors.AsType[*gmail.NotFoundError](err); ok {
		s.logger.Debug("skipping label "+action+": message deleted from Gmail", "id", messageID)
	} else {
		s.logger.Warn("failed to handle label "+action, "id", messageID, "error", err)
	}
}
