package beeper

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/export"
	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/textutil"
)

// defaultMaxMediaBytes caps individual attachment downloads (config
// max_media_mb overrides). It mirrors the config-layer default exactly.
const (
	defaultMaxMediaBytes      = attachmentpolicy.DefaultChatMaxBytes
	beeperAttachmentTypeImage = "img"
)

// beeperAttachmentID namespaces Beeper-managed attachment rows in
// attachments.source_attachment_id.
func beeperAttachmentID(assetURL string) string {
	return "beeper:" + assetURL
}

// mediaTypeOf maps a Beeper attachment to msgvault's attachments.media_type.
func mediaTypeOf(att *Attachment) string {
	switch {
	case att.IsSticker:
		return "sticker"
	case att.IsGif:
		return "gif"
	case att.IsVoiceNote:
		return "voice_note"
	}
	switch att.Type {
	case beeperAttachmentTypeImage:
		return "image"
	case "video":
		return "video"
	case "audio":
		return "audio"
	default:
		return "document"
	}
}

// assetRef returns the fetchable reference of an attachment (the mxc:// style
// asset ID, falling back to srcURL), or "" when there is nothing to fetch.
func assetRef(att *Attachment) string {
	if att.ID != "" {
		return att.ID
	}
	return att.SrcURL
}

// declaredSize returns the API-reported attachment size clamped to a sane
// non-negative int (the field arrives as float64).
func declaredSize(att *Attachment) int {
	if att.FileSize <= 0 || att.FileSize > float64(1<<62) {
		return 0
	}
	return int(int64(att.FileSize))
}

func recordOverCap(sum *ImportSummary, size int64, lowerBound bool) {
	if sum.AttachmentsOverCap < math.MaxInt64 {
		sum.AttachmentsOverCap++
	}
	if size < 0 {
		size = 0
		lowerBound = true
	}
	if size > math.MaxInt64-sum.AttachmentsOverCapBytes {
		sum.AttachmentsOverCapBytes = math.MaxInt64
		lowerBound = true
	} else {
		sum.AttachmentsOverCapBytes += size
	}
	if lowerBound && sum.AttachmentsOverCapUnknownSize < math.MaxInt64 {
		sum.AttachmentsOverCapUnknownSize++
	}
}

const maxSourceTranscriptMetadataBytes = 32 * 1024

type sourceTranscriptMetadata struct {
	Provider  string `json:"provider"`
	Text      string `json:"text"`
	Truncated bool   `json:"truncated,omitzero"`
}

type attachmentMetadata struct {
	SharedURL        string                    `json:"shared_url,omitempty"`
	SourceTranscript *sourceTranscriptMetadata `json:"source_transcript,omitzero"`
}

func truncateUTF8(s string, maxBytes int) (string, bool) {
	s = strings.ToValidUTF8(s, "\uFFFD")
	prefix := textutil.PrefixBytes(s, maxBytes)
	return prefix, len(prefix) < len(s)
}

func attachmentMetadataJSON(m *Message, att *Attachment) string {
	metadata := attachmentMetadata{SharedURL: sharedLink(m)}
	if transcript := sourceTranscript(att); transcript != "" {
		text, truncated := truncateUTF8(transcript, maxSourceTranscriptMetadataBytes)
		metadata.SourceTranscript = &sourceTranscriptMetadata{
			Provider:  sourceTypeBeeper,
			Text:      text,
			Truncated: truncated,
		}
	}
	if metadata.SharedURL == "" && metadata.SourceTranscript == nil {
		return ""
	}
	// Marshal rather than concatenate: provider values are untrusted input and
	// must not be able to break out of a JSON value.
	b, err := json.Marshal(metadata, json.Deterministic(true))
	if err != nil {
		return ""
	}
	return string(b)
}

// assetNotFoundMaxAge gives recently sent media time to reach the bridge. A
// message older than this that still gets a not-found response is eligible
// to go terminal, but only once that outcome repeats on a separate, later
// Import/BackfillMedia call (see isConfirmedAssetNotFound); a message
// younger than this stays retryable no matter how many times the not-found
// repeats. Accepted limit: two runs close enough together to land inside
// one bridge outage can retire a file the bridge would otherwise have
// recovered.
const assetNotFoundMaxAge = 30 * 24 * time.Hour

// isConfirmedAssetNotFound reports whether a not-found response for an old
// message repeats a provisional miss already persisted by an earlier,
// separate Import/BackfillMedia call (StateFailed/SkipSourceUnavailable). A
// first-ever miss, or a miss whose last persisted outcome was something
// else, is not confirmed: it is recorded as an ordinary retryable failure
// instead.
func isConfirmedAssetNotFound(previous store.AttachmentRef, timestamp, now time.Time) bool {
	if previous.State != attachmentpolicy.StateFailed ||
		previous.SkipReason != attachmentpolicy.SkipSourceUnavailable {
		return false
	}
	return !timestamp.IsZero() && !timestamp.After(now.Add(-assetNotFoundMaxAge))
}

// effectiveMediaPolicy returns the run's media policy with its size cap
// resolved: the policy's own cap, else the run's, else the default.
func effectiveMediaPolicy(opts ImportOptions) attachmentpolicy.Policy {
	policy := opts.MediaPolicy
	if policy.MaxBytes <= 0 {
		policy.MaxBytes = opts.MaxMediaBytes
	}
	if policy.MaxBytes <= 0 {
		policy.MaxBytes = defaultMaxMediaBytes
	}
	return policy
}

// persistAttachments downloads a message's media into content-addressed
// storage and replaces the message's Beeper attachment rows. Media already
// downloaded for this message (matched by source_attachment_id) is kept
// as-is, so re-persisting a message never re-fetches its attachments; the
// same holds for media the source reported as permanently unavailable. Failed
// downloads and deliberate policy exclusions leave typed metadata markers;
// BackfillMedia retries only outcomes allowed by the current policy. A
// not-found response costs one request and leaves a retryable marker; it
// only becomes terminal once the message is old (assetNotFoundMaxAge) and a
// later run's not-found confirms the previous run's provisional miss (see
// isConfirmedAssetNotFound). The message itself is always archived
// regardless. It reports false when a store read or write failed, which
// leaves no marker to drive a retry.
func (imp *Importer) persistAttachments(ctx context.Context, syncID, messageID int64, chatID string, m *Message, opts ImportOptions, sum *ImportSummary) bool {
	if imp.mediaFailures == nil {
		imp.mediaFailures = make(map[mediaAttemptKey]store.AttachmentRef)
	}
	existing, err := imp.store.MessageBeeperAttachments(ctx, messageID)
	if err != nil {
		sum.Errors++
		return false
	}
	// Media removed at the source (e.g. an edit) falls through with zero
	// refs: the replace below clears the stale rows, including pending
	// markers that BackfillMedia would otherwise revisit forever.
	if len(m.Attachments) == 0 && len(existing) == 0 {
		return true
	}
	policy := effectiveMediaPolicy(opts)
	maxBytes := policy.MaxBytes
	isPreview := sharedLink(m) != ""
	refs := make([]store.AttachmentRef, 0, len(m.Attachments))
	for i := range m.Attachments {
		att := &m.Attachments[i]
		ref := assetRef(att)
		if ref == "" {
			continue
		}
		sourceAttID := beeperAttachmentID(ref)
		attemptKey := mediaAttemptKey{messageID: messageID, sourceID: sourceAttID}
		previous, hadPrevious := existing[sourceAttID]
		if hadPrevious && previous.ContentHash != "" {
			// Re-persisting already-downloaded media: keep the blob as-is but
			// refresh current provider metadata, so re-running over an existing
			// archive classifies rows stored before this was recorded.
			previous.Metadata = attachmentMetadataJSON(m, att)
			setBeeperAttachmentRole(&previous, att, isPreview)
			refs = append(refs, previous)
			continue
		}
		if hadPrevious && previous.State == attachmentpolicy.StateUnavailable {
			// A previous download decision marked this media terminal.
			previous.Metadata = attachmentMetadataJSON(m, att)
			setBeeperAttachmentRole(&previous, att, isPreview)
			refs = append(refs, previous)
			continue
		}
		if failed, ok := imp.mediaFailures[attemptKey]; ok {
			failed.Metadata = attachmentMetadataJSON(m, att)
			setBeeperAttachmentRole(&failed, att, isPreview)
			refs = append(refs, failed)
			continue
		}
		marker := store.AttachmentRef{
			Filename:           att.FileName,
			MimeType:           att.MimeType,
			StoragePath:        ref,
			Size:               declaredSize(att),
			SourceAttachmentID: sourceAttID,
			Metadata:           attachmentMetadataJSON(m, att),
			State:              attachmentpolicy.StatePending,
		}
		if hadPrevious && previous.Size > marker.Size {
			marker.Size = previous.Size
		}
		// Every unsuccessful fetch leaves a typed marker. Transient failures
		// remain retryable; size exclusions wait until the cap is raised;
		// media the source reports as permanently gone is terminal.
		pend := func(status, kind string, sizeUnknown bool, skipReason attachmentpolicy.SkipReason, err error) {
			newSizeSkip := status != store.SyncRunItemStatusSkipped || !hadPrevious ||
				previous.State != attachmentpolicy.StateSkipped ||
				previous.SkipReason != attachmentpolicy.SkipSizeCap ||
				int64(previous.Size) <= maxBytes
			if newSizeSkip {
				imp.recordItem(syncID, m.ID, "attachment", status, kind, err)
			}
			marker.SkipReason = skipReason
			if status == store.SyncRunItemStatusSkipped {
				marker.State = attachmentpolicy.StateSkipped
			} else {
				marker.State = attachmentpolicy.StateFailed
			}
			refs = append(refs, marker)
			if marker.State == attachmentpolicy.StateSkipped {
				if newSizeSkip {
					sum.AttachmentsSkipped++
					recordOverCap(sum, int64(marker.Size), sizeUnknown)
				}
			} else {
				sum.AttachmentsPending++
			}
			if status == store.SyncRunItemStatusError {
				sum.Errors++
				sum.failChat(chatID, true, err)
			}
		}
		if opts.NoMedia || opts.AttachmentsDir == "" {
			// A deferral never fetches, so it must not erase evidence an
			// earlier real attempt already recorded: a provisional
			// not-found marker survives untouched, so a later real run can
			// still confirm or recover it instead of starting over.
			if hadPrevious && previous.State == attachmentpolicy.StateFailed &&
				previous.SkipReason == attachmentpolicy.SkipSourceUnavailable {
				marker.State = previous.State
				marker.SkipReason = previous.SkipReason
			}
			refs = append(refs, marker)
			sum.AttachmentsPending++
			continue
		}
		if reason := policy.Evaluate(opts.MediaConversation, int64(marker.Size)); reason != "" {
			if reason == attachmentpolicy.SkipSizeCap {
				pend(store.SyncRunItemStatusSkipped, "beeper_media_too_large", false, reason,
					fmt.Errorf("attachment %s is %d bytes (cap %d)", ref, marker.Size, maxBytes))
				continue
			}
			marker.State = attachmentpolicy.StateSkipped
			marker.SkipReason = reason
			imp.recordItem(syncID, m.ID, "attachment", store.SyncRunItemStatusSkipped, "beeper_media_policy", nil)
			refs = append(refs, marker)
			sum.AttachmentsSkipped++
			continue
		}
		if att.FileSize > float64(maxBytes) {
			observed := int64(math.MaxInt64)
			if att.FileSize < float64(math.MaxInt64) {
				observed = int64(att.FileSize)
			}
			marker.Size = attachmentpolicy.OversizeMarkerSize(maxBytes, observed)
			pend(store.SyncRunItemStatusSkipped, "beeper_media_too_large", true, attachmentpolicy.SkipSizeCap,
				fmt.Errorf("attachment %s is at least %d bytes (cap %d)", ref, marker.Size, maxBytes))
			continue
		}
		data, err := imp.client.GetAssetBytes(ctx, ref, maxBytes)
		if err == nil && len(data) == 0 {
			err = errors.New("empty asset response")
		}
		if errors.Is(err, ErrAssetTooLarge) {
			// The declared fileSize was absent or wrong; the capped reader
			// caught it. Same outcome as the declared-size check above.
			marker.Size = attachmentpolicy.OversizeMarkerSize(maxBytes, int64(marker.Size))
			pend(store.SyncRunItemStatusSkipped, "beeper_media_too_large", true, attachmentpolicy.SkipSizeCap, err)
			continue
		}
		markUnavailable := func() {
			marker.State = attachmentpolicy.StateUnavailable
			marker.SkipReason = attachmentpolicy.SkipSourceUnavailable
			imp.recordItem(syncID, m.ID, "attachment", store.SyncRunItemStatusSkipped, "beeper_media_unavailable", err)
			refs = append(refs, marker)
			sum.AttachmentsUnavailable++
		}
		if errors.Is(err, ErrAssetUnavailable) {
			markUnavailable()
			continue
		}
		if errors.Is(err, ErrAssetNotFound) {
			if isConfirmedAssetNotFound(previous, m.Timestamp, time.Now()) {
				markUnavailable()
				continue
			}
			// First miss, or the last persisted outcome was not itself a
			// provisional not-found: stay retryable, same as any other
			// failure, so a later run can confirm or recover it.
			pend(store.SyncRunItemStatusError, "beeper_media_error", false, attachmentpolicy.SkipSourceUnavailable, err)
			imp.mediaFailures[attemptKey] = refs[len(refs)-1]
			continue
		}
		if err != nil {
			pend(store.SyncRunItemStatusError, "beeper_media_error", false, attachmentpolicy.SkipFetchFailure, err)
			imp.mediaFailures[attemptKey] = refs[len(refs)-1]
			continue
		}
		ma := &mime.Attachment{Filename: att.FileName, ContentType: att.MimeType, Content: data}
		storagePath, serr := export.StoreAttachmentFile(opts.AttachmentsDir, ma)
		if serr != nil || storagePath == "" {
			pend(store.SyncRunItemStatusError, "beeper_media_error", false, attachmentpolicy.SkipFetchFailure, serr)
			imp.mediaFailures[attemptKey] = refs[len(refs)-1]
			continue
		}
		stored := store.AttachmentRef{
			Filename:           att.FileName,
			MimeType:           att.MimeType,
			StoragePath:        storagePath,
			ContentHash:        ma.ContentHash,
			Size:               len(data),
			SourceAttachmentID: sourceAttID,
			MediaType:          mediaTypeOf(att),
			DurationMS:         int64(att.Duration * 1000),
			Metadata:           attachmentMetadataJSON(m, att),
			State:              attachmentpolicy.StateStored,
		}
		setBeeperAttachmentRole(&stored, att, isPreview)
		if att.Size != nil {
			stored.Width = int64(att.Size.Width)
			stored.Height = int64(att.Size.Height)
		}
		refs = append(refs, stored)
		sum.AttachmentsDownloaded++
	}
	if err := imp.store.ReplaceMessageBeeperAttachments(messageID, refs); err != nil {
		sum.Errors++
		return false
	}
	// The rows above are already replaced; refresh the message's attachment
	// flags even after a cancel so they match those rows.
	if err := imp.store.RecomputeMessageAttachmentStatsContext(context.WithoutCancel(ctx), messageID); err != nil {
		sum.Errors++
		return false
	}
	return true
}

func setBeeperAttachmentRole(ref *store.AttachmentRef, att *Attachment, isPreview bool) {
	if att.IsSticker {
		ref.Role = store.AttachmentRoleSticker
		ref.RoleSource = store.AttachmentRoleSourceProviderExplicit
		return
	}
	if isPreview {
		ref.Role = store.AttachmentRolePreview
		ref.RoleSource = store.AttachmentRoleSourceImporterSemantics
		return
	}
	ref.Role = store.AttachmentRoleStandalone
	ref.RoleSource = store.AttachmentRoleSourceImporterSemantics
}

// chatRefresh is one chat's re-read source context: its current conversation
// type and membership, found=false for a chat the source no longer has, or a
// non-nil err for one it could not read.
type chatRefresh struct {
	conversationType string
	membership       chatMembership
	found            bool
	err              error
}

// refreshChatContext re-reads one chat from the source and reconciles the
// archived conversation type and membership record with it, so this backfill
// and every later policy evaluation weigh the source's current truth rather
// than a type or roster the archive predates. The returned error is fatal
// (store failure); a fetch failure is carried in the result instead.
func (imp *Importer) refreshChatContext(
	ctx context.Context, syncID, sourceID, conversationID int64, chatID string, sum *ImportSummary,
) (*chatRefresh, error) {
	// Media refresh does not reconcile the archived roster. Clear earlier route
	// proof before the provider read so an interruption, a failed read, or a
	// membership change cannot leave it verified. The next sync that visits the
	// chat captures fresh proof.
	if err := imp.store.InvalidateConversationMessagingRouteEvidence(ctx, conversationID); err != nil {
		return nil, err
	}
	chat, gerr := imp.client.GetChat(ctx, chatID)
	if errors.Is(gerr, ErrNotFound) {
		return &chatRefresh{}, imp.store.MarkSourceConversationMessagingRouteGoneContext(ctx, sourceID, chatID)
	}
	if gerr != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err := imp.store.InvalidateSourceConversationMessagingRouteEvidenceWithFailureContext(
			ctx, sourceID, chatID, "membership_fetch_failed",
		); err != nil {
			return nil, err
		}
		imp.recordItem(syncID, chatID, "fetch", store.SyncRunItemStatusError, "beeper_fetch_error", gerr)
		sum.failChat(chatID, false, gerr)
		sum.FetchErrors++
		sum.Errors++
		return &chatRefresh{err: gerr}, nil
	}
	refresh := &chatRefresh{
		conversationType: conversationType(chat.Type),
		membership:       chatMembershipOf(chat, !chat.Participants.HasMore),
		found:            true,
	}
	convID, err := imp.store.EnsureConversationWithTypeContext(ctx, sourceID, chatID, refresh.conversationType, chat.Title)
	if err != nil {
		return nil, err
	}
	if refresh.membership.known {
		err = imp.store.SetConversationMemberCountContext(ctx, convID, refresh.membership.count)
	} else {
		err = imp.store.MarkConversationMemberCountUnknownContext(ctx, convID)
	}
	if err != nil {
		return nil, err
	}
	return refresh, nil
}

// clearPendingMarkers removes a message's pending Beeper markers while
// preserving its downloaded (content-hashed) attachment rows and the terminal
// record of media the source reported as permanently unavailable.
func (imp *Importer) clearPendingMarkers(ctx context.Context, messageID int64) error {
	existing, err := imp.store.MessageBeeperAttachments(ctx, messageID)
	if err != nil {
		return err
	}
	keep := make([]store.AttachmentRef, 0, len(existing))
	for _, ref := range existing {
		if ref.ContentHash != "" || ref.State == attachmentpolicy.StateUnavailable {
			keep = append(keep, ref)
		}
	}
	if err := imp.store.ReplaceMessageBeeperAttachments(messageID, keep); err != nil {
		return err
	}
	// The markers are already gone, so a later run will not revisit this
	// message. Refresh its attachment flags even after a cancel.
	return imp.store.RecomputeMessageAttachmentStatsContext(context.WithoutCancel(ctx), messageID)
}

// BackfillMedia retries eligible Beeper attachment downloads for one account:
// messages with unfinished work, plus exclusions now allowed by current
// policy, are re-fetched and re-persisted. Idempotent (content-addressed
// storage, replace-by-prefix rows).
func (imp *Importer) BackfillMedia(ctx context.Context, opts ImportOptions) (*ImportSummary, error) {
	start := time.Now()
	if opts.AttachmentsDir == "" {
		return nil, errors.New("attachments dir required")
	}
	src, err := imp.store.GetOrCreateSource(sourceTypeBeeper, opts.AccountID)
	if err != nil {
		return nil, err
	}
	sum := &ImportSummary{SourceID: src.ID}
	// This run's sync_runs row becomes the source's newest completed run, and
	// Import loads its cursor_after as the resume baseline — so carry the
	// existing sync state forward verbatim or the next sync would restart
	// from scratch.
	state, err := imp.loadResumeState(ctx, src.ID, false)
	if err != nil {
		return nil, err
	}
	markerReason, alreadyMarked, err := imp.store.GetArchiveMarker(ctx, store.BeeperReanchorMarkerKey(src.ID))
	if err != nil {
		return sum, err
	}
	if alreadyMarked {
		verifyErr := imp.verifyAnchorsReadOnly(ctx, src.ID, opts.AccountID, state)
		if errors.Is(verifyErr, ErrNeedsReanchor) {
			sum.ReanchorRequired = true
			return sum, &ReanchorPausedError{AccountID: opts.AccountID, Reason: markerReason, Err: verifyErr}
		}
		if verifyErr != nil {
			return sum, verifyErr
		}
	}
	syncID, err := imp.store.StartSync(src.ID, "beeper_media")
	if err != nil {
		return nil, err
	}
	imp = imp.scopedToSync(src.ID, syncID)
	defer func() {
		if err != nil {
			_ = imp.store.FailSync(syncID, err.Error())
		}
	}()
	// Preserve the carried-forward state even if this run is interrupted.
	imp.checkpointNow(ctx, syncID, state, sum)

	policy := opts.MediaPolicy
	if policy.MaxBytes <= 0 {
		policy.MaxBytes = opts.MaxMediaBytes
	}
	if policy.MaxBytes <= 0 {
		policy.MaxBytes = defaultMaxMediaBytes
	}
	policyResult, skipErr := imp.store.ApplyBeeperRetryableAttachmentPolicy(ctx, src.ID, policy)
	if skipErr != nil {
		err = skipErr
		return sum, err
	}
	sum.AttachmentsSkipped += policyResult.NewlySkipped
	sum.AttachmentsOverCap += policyResult.AttachmentsOverCap
	sum.AttachmentsOverCapBytes += policyResult.AttachmentsOverCapBytes
	sum.AttachmentsOverCapUnknownSize += policyResult.AttachmentsOverCapUnknownSize
	pending, err := imp.store.ListBeeperRetryableAttachmentMessages(ctx, src.ID, policy)
	if err != nil {
		return sum, err
	}
	if len(pending) > 0 || !policyResult.HasExcluded {
		// Preserve the established guard-refresh behavior for ordinary media
		// runs. Only a pass whose remaining work was entirely excluded by the
		// current policy can safely remain local.
		if err = imp.verifyAnchors(ctx, syncID, src.ID, opts.AccountID, state); err != nil {
			if errors.Is(err, ErrNeedsReanchor) {
				sum.ReanchorRequired = true
				err = imp.recordReanchorRequired(ctx, opts, src.ID, err)
			}
			return sum, err
		}
		// This run's state becomes the newest completed baseline: like the main
		// sync, never persist it with the reinstall guard weakened.
		imp.rearmAnchors(ctx, opts.AccountID, nil, state)
	}
	stateBlob, merr := state.Marshal()
	if merr != nil {
		err = merr
		return sum, err
	}
	// A direct-scope policy decides on the conversation type alone, and the
	// archived type may predate the mapping of Beeper rooms to channels — a
	// legacy group_chat row would admit a room the current mapping excludes.
	// Re-read each chat's type once from the source before evaluating.
	chatRefreshes := map[string]*chatRefresh{}
	for _, item := range pending {
		if err = ctx.Err(); err != nil {
			return sum, err
		}
		if policy.Scope == attachmentpolicy.ScopeDirect {
			refresh, cached := chatRefreshes[item.ChatID]
			if !cached {
				refresh, err = imp.refreshChatContext(ctx, syncID, src.ID, item.ConversationID, item.ChatID, sum)
				if err != nil {
					return sum, err
				}
				chatRefreshes[item.ChatID] = refresh
			}
			if refresh.err != nil {
				// The type cannot be resolved, so scope cannot be evaluated.
				// The marker stays retryable rather than trusting the archive.
				sum.AttachmentsPending++
				continue
			}
			if refresh.found {
				item.ConversationType = refresh.conversationType
				item.ParticipantCount = refresh.membership.policyCount(policy)
			}
			// A gone chat falls through: the message fetch below observes it
			// and clears the markers.
		}
		if isRetiredBeeperSourceMessageID(item.SourceMessageID) {
			archived, aerr := imp.store.GetBeeperArchivedMessageByID(ctx, src.ID, item.ConversationID, item.MessageID)
			if aerr != nil && !errors.Is(aerr, sql.ErrNoRows) {
				err = aerr
				return sum, err
			}
			var rawMsg Message
			if archived != nil && len(archived.Raw) > 0 && json.Unmarshal(archived.Raw, &rawMsg) == nil && len(rawMsg.Attachments) > 0 {
				rawMsg.ID = item.SourceMessageID
				itemOpts := opts
				itemOpts.MediaConversation = attachmentpolicy.Conversation{
					Type: item.ConversationType, ParticipantCount: item.ParticipantCount,
				}
				imp.persistAttachments(ctx, syncID, item.MessageID, item.ChatID, &rawMsg, itemOpts, sum)
				sum.MessagesProcessed++
				continue
			}
			// Do not query Beeper with a synthetic retired ID: a 404 would
			// discard pending retry markers for media that may still exist.
			imp.recordItem(syncID, item.SourceMessageID, "attachment", store.SyncRunItemStatusSkipped, "beeper_media_retired_source_id", nil)
			sum.AttachmentsPending++
			continue
		}
		m, gerr := imp.client.GetMessage(ctx, item.ChatID, item.SourceMessageID)
		if errors.Is(gerr, ErrNotFound) {
			// The source message is permanently gone; its pending media can
			// never be fetched. Clear the markers — but keep the message's
			// already-downloaded rows, which remain valid archived media.
			imp.recordItem(syncID, item.SourceMessageID, "attachment", store.SyncRunItemStatusSkipped, "beeper_media_source_gone", gerr)
			if rerr := imp.clearPendingMarkers(ctx, item.MessageID); rerr != nil {
				sum.Errors++
			}
			continue
		}
		if gerr != nil {
			// Transient failure (outage, auth): the marker stays — count it
			// still pending so the summary cannot claim a clean state — and
			// the run reports the error.
			imp.recordItem(syncID, item.SourceMessageID, "attachment", store.SyncRunItemStatusError, "beeper_media_error", gerr)
			sum.failChat(item.ChatID, true, gerr)
			sum.AttachmentsPending++
			sum.FetchErrors++
			sum.Errors++
			continue
		}
		if m.IsDeleted {
			// Beeper returns a deleted message without its attachments, so
			// replacing the rows would drop media already archived. Mark the
			// deletion first: clearing the markers takes the message out of
			// later backfills, so a failed mark must leave them retryable.
			if derr := imp.store.MarkMessageDeletedContext(ctx, src.ID, item.SourceMessageID); derr != nil {
				sum.AttachmentsPending++
				sum.Errors++
				continue
			}
			imp.recordItem(syncID, item.SourceMessageID, "attachment", store.SyncRunItemStatusSkipped, "beeper_media_source_deleted", nil)
			if rerr := imp.clearPendingMarkers(ctx, item.MessageID); rerr != nil {
				sum.Errors++
			}
			sum.MessagesProcessed++
			continue
		}
		itemOpts := opts
		itemOpts.MediaConversation = attachmentpolicy.Conversation{
			Type: item.ConversationType, ParticipantCount: item.ParticipantCount,
		}
		imp.persistAttachments(ctx, syncID, item.MessageID, item.ChatID, m, itemOpts, sum)
		sum.MessagesProcessed++
		if opts.Progress != nil && sum.MessagesProcessed%100 == 0 {
			opts.Progress(fmt.Sprintf("media backfill: %d messages, %d downloaded, %d still pending",
				sum.MessagesProcessed, sum.AttachmentsDownloaded, sum.AttachmentsPending))
		}
	}
	// The initial checkpoint carries resume state, but its counters predate
	// all media work. Persist the final summary before completing the run so
	// diagnostics and monitoring agree with the returned result.
	imp.checkpointNow(ctx, syncID, state, sum)
	if err = imp.store.CompleteSync(syncID, stateBlob); err != nil {
		return sum, err
	}
	sum.Duration = time.Since(start)
	return sum, nil
}

func isRetiredBeeperSourceMessageID(sourceMessageID string) bool {
	return strings.HasPrefix(sourceMessageID, "msgvault-invalidated:") ||
		strings.HasPrefix(sourceMessageID, "msgvault-archive:")
}
