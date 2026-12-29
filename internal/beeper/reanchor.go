package beeper

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/kit/textcut"
	"go.kenn.io/msgvault/internal/beeper/desktop"
	"go.kenn.io/msgvault/internal/beeper/wire"
	"go.kenn.io/msgvault/internal/beeperidentity"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/textutil"
)

const (
	defaultReanchorOverlapPages  = 25
	defaultReanchorArchivedLimit = 100
)

// ErrReanchorNeedsResolution reports that a Beeper re-anchor plan has
// ambiguous or unresolved chats (or no verified anchor) and cannot be applied
// until the operator resolves them explicitly.
var ErrReanchorNeedsResolution = errors.New("beeper re-anchor requires operator resolution")

// AnchorResolutionKind identifies how an operator resolved one chat during
// Beeper re-anchoring.
type AnchorResolutionKind string

const (
	AnchorResolutionMessage     AnchorResolutionKind = "message"
	AnchorResolutionKeepHistory AnchorResolutionKind = "keep-history"
	AnchorResolutionBackfill    AnchorResolutionKind = "backfill"
)

// AnchorResolution is one explicit operator decision passed via --anchor.
type AnchorResolution struct {
	Kind              AnchorResolutionKind `json:"kind"`
	ArchivedMessageID int64                `json:"archived_message_id,omitzero"`
	LiveMessageID     string               `json:"live_message_id,omitempty"`
}

// ParseAnchorResolution parses one --anchor specification:
//   - <chatID>=<liveMessageID>
//   - <chatID>=<archivedMessageID>:<liveMessageID>
//   - <chatID>=keep-history
//   - <chatID>=backfill
func ParseAnchorResolution(spec string) (string, AnchorResolution, error) {
	chatID, target, ok := strings.Cut(spec, "=")
	chatID = strings.TrimSpace(chatID)
	target = strings.TrimSpace(target)
	if !ok || chatID == "" || target == "" {
		return "", AnchorResolution{}, fmt.Errorf("invalid --anchor %q: expected <chatID>=<liveMessageID>, <chatID>=<archivedID>:<liveMessageID>, <chatID>=keep-history, or <chatID>=backfill", spec)
	}
	switch target {
	case string(AnchorResolutionKeepHistory):
		return chatID, AnchorResolution{Kind: AnchorResolutionKeepHistory}, nil
	case string(AnchorResolutionBackfill):
		return chatID, AnchorResolution{Kind: AnchorResolutionBackfill}, nil
	}
	if left, right, hasColon := strings.Cut(target, ":"); hasColon {
		archivedID, err := strconv.ParseInt(strings.TrimSpace(left), 10, 64)
		liveID := strings.TrimSpace(right)
		if err != nil || archivedID <= 0 || liveID == "" {
			return "", AnchorResolution{}, fmt.Errorf("invalid --anchor %q: archived message ID must be a positive integer before ':' followed by a live message ID", spec)
		}
		return chatID, AnchorResolution{
			Kind:              AnchorResolutionMessage,
			ArchivedMessageID: archivedID,
			LiveMessageID:     liveID,
		}, nil
	}
	return chatID, AnchorResolution{
		Kind:          AnchorResolutionMessage,
		LiveMessageID: target,
	}, nil
}

// ReanchorOptions configures Importer.Reanchor.
type ReanchorOptions struct {
	AccountID           string
	Apply               bool
	Resolutions         map[string]AnchorResolution
	MaxOverlapPages     int
	ArchivedWindowLimit int
}

// ReanchorChatStatus classifies how one archived Beeper chat resolved against
// the live Beeper Desktop installation.
type ReanchorChatStatus string

const (
	ReanchorChatMatched    ReanchorChatStatus = "matched"
	ReanchorChatResolved   ReanchorChatStatus = "resolved"
	ReanchorChatAmbiguous  ReanchorChatStatus = "ambiguous"
	ReanchorChatUnresolved ReanchorChatStatus = "unresolved"
	ReanchorChatNewerOnly  ReanchorChatStatus = "newer_only"
	ReanchorChatEmptyLive  ReanchorChatStatus = "empty_live"
	ReanchorChatGone       ReanchorChatStatus = "gone"
	ReanchorChatNoHistory  ReanchorChatStatus = "no_history"
)

// CandidateAnchor describes one possible (archived, live) message pairing
// identified using stable provider identifiers within the bounded overlap window.
type CandidateAnchor struct {
	ArchivedMessageID       int64     `json:"archived_message_id"`
	ArchivedSourceMessageID string    `json:"archived_source_message_id"`
	LiveMessageID           string    `json:"live_message_id"`
	LiveSortKey             string    `json:"live_sort_key,omitempty"`
	Timestamp               time.Time `json:"timestamp"`
	SenderID                string    `json:"sender_id"`
	Preview                 string    `json:"preview,omitempty"`
}

// ReanchorChatReport summarizes one archived chat in a re-anchor preview/apply.
type ReanchorChatReport struct {
	ChatID              string             `json:"chat_id"`
	Status              ReanchorChatStatus `json:"status"`
	Action              string             `json:"action,omitempty"`
	ArchivedMessages    int64              `json:"archived_messages"`
	ArchivedScanned     int                `json:"archived_scanned"`
	LiveScanned         int                `json:"live_scanned"`
	OverlapMatched      int                `json:"overlap_matched"`
	OverlapTruncated    bool               `json:"overlap_truncated,omitzero"`
	Anchor              *CandidateAnchor   `json:"anchor,omitempty"`
	Candidates          []CandidateAnchor  `json:"candidates,omitempty"`
	Reason              string             `json:"reason,omitempty"`
	ResolutionHint      string             `json:"resolution_hint,omitempty"`
	conversationID      int64
	rekeys              []store.BeeperMessageRekey
	chatState           *ChatState
	probe               *AnchorProbe
	reanchorAnchorOrder time.Time
}

// ReanchorReport is the preview or committed outcome of Importer.Reanchor.
type ReanchorReport struct {
	SourceID              int64                `json:"source_id"`
	AccountID             string               `json:"account_id"`
	ReanchorRequired      bool                 `json:"reanchor_required"`
	Applied               bool                 `json:"applied"`
	CanApply              bool                 `json:"can_apply"`
	BlockedReason         string               `json:"blocked_reason,omitempty"`
	TotalArchivedMessages int64                `json:"total_archived_messages"`
	ChatsChecked          int                  `json:"chats_checked"`
	MatchedChats          int                  `json:"matched_chats"`
	ResolvedChats         int                  `json:"resolved_chats"`
	AmbiguousChats        int                  `json:"ambiguous_chats"`
	UnresolvedChats       int                  `json:"unresolved_chats"`
	NewerOnlyChats        int                  `json:"newer_only_chats"`
	EmptyLiveChats        int                  `json:"empty_live_chats"`
	GoneChats             int                  `json:"gone_chats"`
	NoHistoryChats        int                  `json:"no_history_chats"`
	AnchorsArmed          int                  `json:"anchors_armed"`
	MessagesRetired       int64                `json:"messages_retired"`
	MessagesRekeyed       int64                `json:"messages_rekeyed"`
	SyncRunID             int64                `json:"sync_run_id,omitzero"`
	Chats                 []ReanchorChatReport `json:"chats"`
}

// Reanchor previews (or, when opts.Apply is true, atomically applies) safe
// anchor recovery for a Beeper source without deleting archived history or
// changing source identity.
func (imp *Importer) Reanchor(ctx context.Context, opts ReanchorOptions) (*ReanchorReport, error) {
	if strings.TrimSpace(opts.AccountID) == "" {
		return nil, errors.New("beeper account ID required")
	}
	maxPages := opts.MaxOverlapPages
	if maxPages <= 0 {
		maxPages = defaultReanchorOverlapPages
	}
	archivedLimit := opts.ArchivedWindowLimit
	if archivedLimit <= 0 {
		archivedLimit = defaultReanchorArchivedLimit
	}

	src, err := imp.store.GetSourceByTypeAndIdentifier(ctx, sourceTypeBeeper, opts.AccountID)
	if err != nil {
		return nil, fmt.Errorf("look up beeper source %q: %w", opts.AccountID, err)
	}
	if src.MergedIntoSourceID != 0 {
		return nil, fmt.Errorf("beeper source %d: %w", src.ID, store.ErrSourceRetired)
	}

	_, marked, err := imp.store.GetArchiveMarker(ctx, store.BeeperReanchorMarkerKey(src.ID))
	if err != nil {
		return nil, err
	}

	conversations, err := imp.store.ListBeeperConversationsForReanchor(ctx, src.ID)
	if err != nil {
		return nil, err
	}
	knownChats := make(map[string]struct{}, len(conversations))
	for _, conv := range conversations {
		knownChats[conv.SourceConversationID] = struct{}{}
	}
	for chatID := range opts.Resolutions {
		if _, ok := knownChats[chatID]; !ok {
			return nil, fmt.Errorf("anchor resolution names unknown archived chat %q for account %q", chatID, opts.AccountID)
		}
	}

	liveChats := make(map[string]wire.Chat)
	if err := imp.client.AllChats(ctx, desktop.SearchChatsParams{AccountID: opts.AccountID}, func(ch wire.Chat) error {
		if ch.ID != "" {
			liveChats[ch.ID] = ch
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("list live beeper chats for %q: %w", opts.AccountID, err)
	}

	prevState, prevErr := imp.loadResumeState(ctx, src.ID, false)
	prevStateUnreadable := prevErr != nil
	if prevState == nil {
		prevState = NewSyncState()
	}

	report := &ReanchorReport{
		SourceID:         src.ID,
		AccountID:        opts.AccountID,
		ReanchorRequired: marked,
		ChatsChecked:     len(conversations),
		Chats:            make([]ReanchorChatReport, 0, len(conversations)),
	}

	for _, conv := range conversations {
		report.TotalArchivedMessages += conv.ArchivedMessageCount
		res, hasRes := opts.Resolutions[conv.SourceConversationID]
		chatReport, err := imp.planChatReanchor(
			ctx, src.ID, opts.AccountID, conv, prevState.Chats[conv.SourceConversationID], prevStateUnreadable, liveChats, res, hasRes, maxPages, archivedLimit,
		)
		if err != nil {
			return nil, err
		}
		if chatReport.chatState != nil {
			if liveChat, ok := liveChats[conv.SourceConversationID]; ok {
				chatReport.chatState.Merged = isMergeContainer(&liveChat)
			}
		}
		switch chatReport.Status {
		case ReanchorChatMatched:
			report.MatchedChats++
		case ReanchorChatResolved:
			report.ResolvedChats++
		case ReanchorChatAmbiguous:
			report.AmbiguousChats++
		case ReanchorChatUnresolved:
			report.UnresolvedChats++
		case ReanchorChatNewerOnly:
			report.NewerOnlyChats++
		case ReanchorChatEmptyLive:
			report.EmptyLiveChats++
		case ReanchorChatGone:
			report.GoneChats++
		case ReanchorChatNoHistory:
			report.NoHistoryChats++
		}
		report.Chats = append(report.Chats, chatReport)
	}

	switch {
	case report.AmbiguousChats > 0 || report.UnresolvedChats > 0:
		report.CanApply = false
		report.BlockedReason = fmt.Sprintf(
			"%d ambiguous and %d unresolved chat(s) require explicit --anchor resolution",
			report.AmbiguousChats, report.UnresolvedChats,
		)
	case report.TotalArchivedMessages > 0 && report.MatchedChats == 0 && report.ResolvedChats == 0:
		report.CanApply = false
		report.BlockedReason = "no candidate anchor matched archived history; pass --anchor <chatID>=keep-history (skips existing unarchived live messages) or --anchor <chatID>=backfill (imports live history; may duplicate unmatched archived messages) to confirm how to re-anchor"
	default:
		report.CanApply = true
	}

	state, rekeys, goneConvIDs := buildReanchorState(report.Chats)
	state.MergedInto = prevState.MergedInto
	state.StaleFull = prevState.StaleFull
	report.AnchorsArmed = len(state.Anchors)
	report.MessagesRekeyed = int64(len(rekeys))

	if !opts.Apply {
		return report, nil
	}
	if !report.CanApply {
		return report, fmt.Errorf("%w: %s", ErrReanchorNeedsResolution, report.BlockedReason)
	}

	blob, err := state.Marshal()
	if err != nil {
		return report, fmt.Errorf("marshal re-anchored sync state: %w", err)
	}
	applied, err := imp.store.ApplyBeeperReanchor(ctx, src.ID, store.BeeperReanchorApply{
		Rekeys:              rekeys,
		GoneConversationIDs: goneConvIDs,
		SyncStateJSON:       blob,
	})
	if err != nil {
		return report, err
	}
	report.Applied = true
	report.ReanchorRequired = false
	report.MessagesRetired = applied.RetiredCount
	report.MessagesRekeyed = applied.RekeyedCount
	report.SyncRunID = applied.SyncRunID
	return report, nil
}

func reanchorUnresolvedHint(chatID string) string {
	return fmt.Sprintf(
		"--anchor %s=<archivedID>:<liveID> (resumes after chosen message; older unarchived gaps stay missing), --anchor %s=keep-history (skips existing unarchived live messages), or --anchor %s=backfill (imports live history; may duplicate unmatched archived messages)",
		chatID, chatID, chatID,
	)
}

func (imp *Importer) planChatReanchor(
	ctx context.Context,
	sourceID int64,
	accountID string,
	conv store.BeeperReanchorConversation,
	prevCS *ChatState,
	prevStateUnreadable bool,
	liveChats map[string]wire.Chat,
	resolution AnchorResolution,
	hasResolution bool,
	maxPages int,
	archivedLimit int,
) (ReanchorChatReport, error) {
	chatID := conv.SourceConversationID
	report := ReanchorChatReport{
		ChatID:           chatID,
		ArchivedMessages: conv.ArchivedMessageCount,
		conversationID:   conv.ConversationID,
	}

	// Verify chat existence by exact stable chat ID (never by chat title).
	liveChat, existsLive := liveChats[chatID]
	if !existsLive {
		detail, err := imp.client.GetChat(ctx, chatID)
		switch {
		case err == nil && detail != nil && detail.ID == chatID:
			existsLive = true
			liveChat = *detail
			liveChats[chatID] = liveChat
		case errors.Is(err, desktop.ErrNotFound):
			existsLive = false
		case err != nil:
			return report, fmt.Errorf("probe live beeper chat %q: %w", chatID, err)
		}
	}
	merged := isMergeContainer(&liveChat)

	if !existsLive {
		if hasResolution {
			switch resolution.Kind {
			case AnchorResolutionKeepHistory:
				report.Status = ReanchorChatResolved
				report.Action = "keep-history"
				report.Reason = "operator confirmed preserving archived history for chat no longer at source"
				report.chatState = &ChatState{Done: true, Gone: true}
				return report, nil
			case AnchorResolutionMessage:
				return report, fmt.Errorf("chat %q no longer exists at Beeper; cannot bind live message %q", chatID, resolution.LiveMessageID)
			case AnchorResolutionBackfill:
				return report, fmt.Errorf("chat %q no longer exists at Beeper; cannot backfill (pass --anchor %s=keep-history to preserve archived history)", chatID, chatID)
			}
		}
		report.Status = ReanchorChatGone
		report.Action = "preserve-history"
		report.Reason = "chat no longer exists at source; archived history is preserved"
		report.ResolutionHint = fmt.Sprintf("--anchor %s=keep-history", chatID)
		report.chatState = &ChatState{Done: true, Gone: true}
		return report, nil
	}

	if conv.ArchivedMessageCount == 0 {
		if hasResolution {
			switch resolution.Kind {
			case AnchorResolutionMessage:
				return report, fmt.Errorf("chat %q has no archived messages to bind to live message %q", chatID, resolution.LiveMessageID)
			case AnchorResolutionKeepHistory:
				return imp.keepHistoryNoArchiveReport(ctx, chatID, merged, accountID, report, maxPages)
			case AnchorResolutionBackfill:
				// Falls through to default backfill state below.
			}
		}
		report.Status = ReanchorChatNoHistory
		report.Action = "backfill"
		report.Reason = "no active archived messages in chat"
		report.chatState = &ChatState{Done: false}
		return report, nil
	}

	archivedRows, err := imp.store.ListBeeperConversationRecentMessagesForReanchor(ctx, sourceID, conv.ConversationID, archivedLimit)
	if err != nil {
		return report, err
	}
	report.ArchivedScanned = len(archivedRows)
	if len(archivedRows) == 0 {
		if hasResolution {
			switch resolution.Kind {
			case AnchorResolutionMessage:
				return report, fmt.Errorf("archived messages in chat %q have no timestamps to bind live message %q; pass --anchor %s=keep-history or --anchor %s=backfill", chatID, resolution.LiveMessageID, chatID, chatID)
			case AnchorResolutionKeepHistory:
				return imp.keepHistoryNoArchiveReport(ctx, chatID, merged, accountID, report, maxPages)
			case AnchorResolutionBackfill:
				return imp.backfillNoTimestampReport(ctx, chatID, merged, accountID, report)
			}
		}
		report.Status = ReanchorChatUnresolved
		report.Reason = "archived messages in chat have no timestamps; explicit resolution is required"
		report.ResolutionHint = reanchorUnresolvedHint(chatID)
		return report, nil
	}

	coreCount := len(archivedRows)
	archivedEv := make([]archivedEvidence, 0, coreCount)
	newestArchived := archivedRows[0].SentAt.Time
	oldestArchived := archivedRows[0].SentAt.Time
	missingRawEvidence := false
	for i := range archivedRows {
		ev := buildArchivedEvidence(accountID, chatID, &archivedRows[i])
		archivedEv = append(archivedEv, ev)
		if !ev.hasRaw {
			missingRawEvidence = true
		}
		if ev.timestamp.After(newestArchived) {
			newestArchived = ev.timestamp
		}
		if ev.timestamp.Before(oldestArchived) {
			oldestArchived = ev.timestamp
		}
	}

	// If archived history extends past archivedLimit, load the ±2*tolerance
	// archived neighborhood just beyond the cutoff so indistinguishable messages
	// straddling row archivedLimit / archivedLimit+1 cannot silently misbind.
	boundaryTruncated := false
	if conv.ArchivedMessageCount > int64(coreCount) {
		lastCore := archivedRows[coreCount-1]
		boundaryRows, truncated, berr := imp.store.ListBeeperConversationBoundaryMessagesForReanchor(
			ctx, sourceID, conv.ConversationID, oldestArchived, lastCore.ID, 2*desktop.ArchivedSampleTolerance, 50,
		)
		if berr != nil {
			return report, berr
		}
		boundaryTruncated = truncated
		for i := range boundaryRows {
			ev := buildArchivedEvidence(accountID, chatID, &boundaryRows[i])
			if !ev.hasRaw {
				missingRawEvidence = true
			}
			archivedEv = append(archivedEv, ev)
		}
	}

	scan, err := imp.scanLiveOverlapWindow(ctx, chatID, merged, accountID, oldestArchived, newestArchived, maxPages)
	if err != nil {
		return report, fmt.Errorf("scan live overlap window for chat %q: %w", chatID, err)
	}
	report.LiveScanned = len(scan.messages)

	// Match bounded archived window (plus boundary neighbors) against bounded
	// live window using only stable provider identifiers and content (never
	// display names).
	matches := matchOverlapWindows(archivedEv, scan.messages)

	if hasResolution {
		return imp.applyOperatorResolution(
			ctx, sourceID, accountID, merged, conv, prevCS, report,
			archivedEv, coreCount, boundaryTruncated, missingRawEvidence,
			scan, matches, resolution,
		)
	}

	if prevStateUnreadable {
		report.Status = ReanchorChatUnresolved
		report.Reason = "saved Beeper sync progress could not be read, so backfill completion is unknown; explicit resolution is required"
		report.ResolutionHint = reanchorUnresolvedHint(chatID)
		return report, nil
	}

	if len(scan.messages) == 0 && scan.reachedEnd {
		report.Status = ReanchorChatEmptyLive
		report.Action = "preserve-history"
		report.Reason = "live chat has no messages; archived history is preserved"
		report.chatState = &ChatState{Done: true}
		return report, nil
	}

	if !scan.completedOverlap {
		report.Status = ReanchorChatUnresolved
		report.OverlapTruncated = true
		if !scan.reachedArchiveRange {
			report.Reason = fmt.Sprintf("live chat has more than %d newer messages before archived history", len(scan.messages))
		} else {
			report.Reason = fmt.Sprintf("live overlap scan stopped at the %d-page limit before scanning past the archived overlap window", maxPages)
		}
		report.ResolutionHint = reanchorUnresolvedHint(chatID)
		return report, nil
	}

	if boundaryTruncated {
		report.Status = ReanchorChatUnresolved
		report.OverlapTruncated = true
		report.Reason = "archived history near the overlap cutoff has too many messages within the timestamp tolerance window to verify uniqueness automatically"
		report.ResolutionHint = reanchorUnresolvedHint(chatID)
		return report, nil
	}

	if missingRawEvidence {
		report.Status = ReanchorChatUnresolved
		report.Reason = "archived overlap includes messages without original Beeper JSON metadata; cannot verify message type and attachments automatically"
		report.ResolutionHint = reanchorUnresolvedHint(chatID)
		return report, nil
	}

	// Reject automatic matching if any candidate in the overlap window (or its
	// boundary neighborhood) is ambiguous (1-to-many or many-to-1).
	for aIdx := range archivedEv {
		liveMatches := matches.archToLive[aIdx]
		if len(liveMatches) == 0 {
			continue
		}
		if len(liveMatches) > 1 || len(matches.liveToArch[liveMatches[0]]) > 1 {
			report.Status = ReanchorChatAmbiguous
			report.Reason = "multiple candidate anchors match stable identifiers and timestamp in the overlap window"
			report.Candidates = collectAmbiguousCandidates(archivedEv, scan.messages, matches, aIdx)
			if len(report.Candidates) > 0 {
				first := report.Candidates[0]
				if len(matches.liveToArch[liveMatches[0]]) > 1 {
					report.ResolutionHint = fmt.Sprintf("--anchor %s=%d:%s", chatID, first.ArchivedMessageID, first.LiveMessageID)
				} else {
					report.ResolutionHint = fmt.Sprintf("--anchor %s=%s", chatID, first.LiveMessageID)
				}
			}
			return report, nil
		}
	}

	// Reject automatic matching if any live message inside the archived
	// overlap interval [oldestArchived-tol, newestArchived+tol] did not match
	// an archived message in the core window (for example, an edited message,
	// a previously unarchived live message, or a message matching only a
	// boundary row beyond the cutoff whose own older neighborhood wasn't scanned).
	// Live messages strictly newer than newestArchived+tol are allowed.
	lowerBound := oldestArchived.Add(-desktop.ArchivedSampleTolerance)
	upperBound := newestArchived.Add(desktop.ArchivedSampleTolerance)
	unmatchedInOverlap := 0
	boundaryMatchedInOverlap := false
	for lIdx := range scan.messages {
		ts := scan.messages[lIdx].Timestamp
		if ts.After(upperBound) || ts.Before(lowerBound) {
			continue
		}
		archMatches := matches.liveToArch[lIdx]
		if len(archMatches) == 0 {
			unmatchedInOverlap++
			continue
		}
		for _, aIdx := range archMatches {
			if aIdx >= coreCount {
				boundaryMatchedInOverlap = true
			}
		}
	}
	if boundaryMatchedInOverlap {
		report.Status = ReanchorChatUnresolved
		report.Reason = "live message near the overlap cutoff matched archived history outside the bounded window; explicit resolution is required"
		report.ResolutionHint = reanchorUnresolvedHint(chatID)
		return report, nil
	}
	if unmatchedInOverlap > 0 {
		report.Status = ReanchorChatUnresolved
		report.Reason = fmt.Sprintf(
			"%d unmatched live %s at or before the newest archived timestamp (for example, edited or previously unarchived messages); explicit resolution is required",
			unmatchedInOverlap,
			pluralWord(unmatchedInOverlap, "message exists", "messages exist"),
		)
		report.ResolutionHint = reanchorUnresolvedHint(chatID)
		return report, nil
	}

	// Walk core archived messages newest-first to locate the newest verified anchor.
	coreArchivedEv := archivedEv[:coreCount]
	wasUnfinished := prevCS != nil && !prevCS.Done && !prevCS.Gone
	preservePendingReplies := wasUnfinished || (prevCS != nil && len(prevCS.PendingReplies) > 0)
	allArchivedLoaded := int64(coreCount) == conv.ArchivedMessageCount
	for aIdx := range coreArchivedEv {
		liveMatches := matches.archToLive[aIdx]
		if len(liveMatches) == 0 {
			continue
		}
		lIdx := liveMatches[0]
		anchorMsg := &scan.messages[lIdx]
		archMsg := &coreArchivedEv[aIdx]
		if anchorMsg.SortKey == "" {
			report.Status = ReanchorChatUnresolved
			report.Reason = fmt.Sprintf("matched live message %s has no cursor sortKey", anchorMsg.ID)
			report.ResolutionHint = reanchorUnresolvedHint(chatID)
			return report, nil
		}
		rekeys, remappedLive := collectUnambiguousRekeys(coreArchivedEv, scan.messages, matches)
		oldestMatchedLive := findOldestMatchedLive(scan.messages, remappedLive)
		if wasUnfinished && (!allArchivedLoaded || oldestMatchedLive == nil || oldestMatchedLive.SortKey == "") {
			report.Status = ReanchorChatUnresolved
			report.Reason = "chat had an unfinished backfill and its oldest archived boundary could not be verified inside the overlap window"
			report.ResolutionHint = reanchorUnresolvedHint(chatID)
			return report, nil
		}
		report.Status = ReanchorChatMatched
		report.Action = "reanchor"
		report.OverlapMatched = len(rekeys)
		report.Anchor = candidateFromPair(archMsg, anchorMsg)
		report.rekeys = rekeys
		oldestUncertain := !allArchivedLoaded || int64(len(rekeys)) < conv.ArchivedMessageCount
		report.chatState = anchoredChatState(anchorMsg, scan.messages, remappedLive, wasUnfinished, preservePendingReplies, oldestMatchedLive, oldestUncertain)
		report.probe = &AnchorProbe{
			ChatID:    chatID,
			MessageID: anchorMsg.ID,
			Timestamp: anchorMsg.Timestamp,
		}
		report.reanchorAnchorOrder = anchorMsg.Timestamp
		return report, nil
	}

	// Zero overlap matches found.
	allStrictlyNewer := true
	for i := range scan.messages {
		if !scan.messages[i].Timestamp.After(upperBound) {
			allStrictlyNewer = false
			break
		}
	}
	if scan.reachedEnd && allStrictlyNewer {
		report.Status = ReanchorChatNewerOnly
		report.Action = "backfill"
		report.Reason = "all live messages are strictly newer than archived history (earlier messages no longer at source)"
		report.chatState = &ChatState{Done: false}
		if scan.headMessage != nil {
			report.probe = &AnchorProbe{
				ChatID:    chatID,
				MessageID: scan.headMessage.ID,
				Timestamp: scan.headMessage.Timestamp,
			}
			report.reanchorAnchorOrder = scan.headMessage.Timestamp
		}
		return report, nil
	}

	report.Status = ReanchorChatUnresolved
	report.Reason = "no archived message matched within the bounded overlap window"
	report.ResolutionHint = reanchorUnresolvedHint(chatID)
	return report, nil
}

func (imp *Importer) applyOperatorResolution(
	ctx context.Context,
	sourceID int64,
	accountID string,
	merged bool,
	conv store.BeeperReanchorConversation,
	prevCS *ChatState,
	report ReanchorChatReport,
	archivedEv []archivedEvidence,
	coreCount int,
	boundaryTruncated bool,
	missingRawEvidence bool,
	scan liveOverlapScan,
	matches overlapMatchGraph,
	res AnchorResolution,
) (ReanchorChatReport, error) {
	chatID := conv.SourceConversationID
	switch res.Kind {
	case AnchorResolutionKeepHistory:
		return keepHistoryChatReport(chatID, report, scan.headCursor, scan.headTimestamp, scan.headMessage, scan.reachedEnd), nil

	case AnchorResolutionBackfill:
		report.Status = ReanchorChatResolved
		report.Action = "backfill"
		report.Reason = "operator selected live backfill while preserving archived history (existing live messages will be imported; unmatched archived messages may duplicate)"
		report.chatState = &ChatState{Done: false, ReanchorBackfill: true}
		if scan.headMessage != nil {
			report.probe = &AnchorProbe{
				ChatID:    chatID,
				MessageID: scan.headMessage.ID,
				Timestamp: scan.headMessage.Timestamp,
			}
			report.reanchorAnchorOrder = scan.headMessage.Timestamp
		}
		return report, nil

	case AnchorResolutionMessage:
		var liveMsg *wire.Message
		liveIdx := -1
		for i := range scan.messages {
			if scan.messages[i].ID == res.LiveMessageID {
				liveMsg = &scan.messages[i]
				liveIdx = i
				break
			}
		}
		if liveMsg == nil {
			fetched, err := imp.client.GetMessage(ctx, chatID, res.LiveMessageID)
			if err != nil {
				return report, fmt.Errorf("verify live anchor message %q in chat %q: %w", res.LiveMessageID, chatID, err)
			}
			if !messageBelongsToAccount(merged, accountID, fetched) {
				return report, fmt.Errorf("live message %q in merged chat %q belongs to account %q, not %q", res.LiveMessageID, chatID, fetched.AccountID, accountID)
			}
			if !persistsMessageRow(fetched) {
				return report, fmt.Errorf("live message %q in chat %q is a reaction, tombstone, or hidden event and cannot anchor the chat", res.LiveMessageID, chatID)
			}
			liveMsg = fetched
		}
		if liveMsg.SortKey == "" {
			return report, fmt.Errorf("live message %q in chat %q has no cursor sortKey", liveMsg.ID, chatID)
		}

		var archEv archivedEvidence
		if res.ArchivedMessageID > 0 {
			found := false
			for i := range archivedEv {
				if archivedEv[i].dbID == res.ArchivedMessageID {
					archEv = archivedEv[i]
					found = true
					break
				}
			}
			if !found {
				row, err := imp.store.GetBeeperArchivedMessageByID(ctx, sourceID, conv.ConversationID, res.ArchivedMessageID)
				if errors.Is(err, sql.ErrNoRows) {
					return report, fmt.Errorf("archived message %d not found in chat %q", res.ArchivedMessageID, chatID)
				}
				if err != nil {
					return report, err
				}
				archEv = buildArchivedEvidence(accountID, chatID, row)
			}
		} else {
			if liveIdx < 0 {
				return report, fmt.Errorf("live message %q is outside the overlap window for chat %q; pass --anchor %s=<archivedID>:%s to pair it explicitly", res.LiveMessageID, chatID, chatID, res.LiveMessageID)
			}
			archMatches := matches.liveToArch[liveIdx]
			switch len(archMatches) {
			case 0:
				return report, fmt.Errorf("live message %q has no candidate archived match in chat %q; pass --anchor %s=<archivedID>:%s to pair it explicitly", res.LiveMessageID, chatID, chatID, res.LiveMessageID)
			case 1:
				archEv = archivedEv[archMatches[0]]
			default:
				return report, fmt.Errorf("live message %q matches %d archived messages in chat %q; pass --anchor %s=<archivedID>:%s to choose one", res.LiveMessageID, len(archMatches), chatID, chatID, res.LiveMessageID)
			}
		}

		rekeys := []store.BeeperMessageRekey{{
			MessageID:          archEv.dbID,
			NewSourceMessageID: liveMsg.ID,
		}}
		remappedArch := map[int64]bool{archEv.dbID: true}
		remappedLive := map[string]bool{liveMsg.ID: true}
		if scan.completedOverlap && !boundaryTruncated && !missingRawEvidence {
			extraRekeys, _ := collectUnambiguousRekeys(archivedEv[:coreCount], scan.messages, matches)
			for _, rk := range extraRekeys {
				if remappedArch[rk.MessageID] || remappedLive[rk.NewSourceMessageID] {
					continue
				}
				rekeys = append(rekeys, rk)
				remappedArch[rk.MessageID] = true
				remappedLive[rk.NewSourceMessageID] = true
			}
		}

		wasUnfinished := prevCS != nil && !prevCS.Done && !prevCS.Gone
		allArchivedLoaded := int64(coreCount) == conv.ArchivedMessageCount
		oldestMatchedLive := findOldestMatchedLive(scan.messages, remappedLive)
		if oldestMatchedLive == nil && liveMsg.SortKey != "" {
			oldestMatchedLive = liveMsg
		}
		preserveUnfinished := wasUnfinished && allArchivedLoaded && oldestMatchedLive != nil && oldestMatchedLive.SortKey != ""
		preservePendingReplies := preserveUnfinished || (prevCS != nil && len(prevCS.PendingReplies) > 0)

		report.Status = ReanchorChatResolved
		report.Action = "reanchor"
		report.Reason = "resolved by operator --anchor (normal sync resumes after this message; older unarchived gaps stay missing—use backfill to import them)"
		report.OverlapMatched = len(rekeys)
		report.Anchor = candidateFromPair(&archEv, liveMsg)
		report.rekeys = rekeys
		oldestUncertain := !allArchivedLoaded || int64(len(rekeys)) < conv.ArchivedMessageCount
		report.chatState = anchoredChatState(liveMsg, scan.messages, remappedLive, preserveUnfinished, preservePendingReplies, oldestMatchedLive, oldestUncertain)
		report.probe = &AnchorProbe{
			ChatID:    chatID,
			MessageID: liveMsg.ID,
			Timestamp: liveMsg.Timestamp,
		}
		report.reanchorAnchorOrder = liveMsg.Timestamp
		return report, nil

	default:
		return report, fmt.Errorf("unsupported anchor resolution kind %q", res.Kind)
	}
}

func (imp *Importer) keepHistoryNoArchiveReport(ctx context.Context, chatID string, merged bool, accountID string, report ReanchorChatReport, maxPages int) (ReanchorChatReport, error) {
	cursor, direction := "", ""
	seen := make(map[string]struct{})
	var headCursor string
	var headTimestamp time.Time
	var headMsg *wire.Message
	reachedEnd := false
	for range maxPages {
		page, err := imp.client.ListMessagesPage(ctx, chatID, cursor, direction)
		if err != nil {
			return report, fmt.Errorf("scan live head for chat %q: %w", chatID, err)
		}
		if headCursor == "" && page.NewestCursor != "" {
			headCursor = page.NewestCursor
		}
		if len(page.Items) == 0 {
			reachedEnd = true
			break
		}
		newItems := 0
		for i := range page.Items {
			m := &page.Items[i]
			if _, dup := seen[m.ID]; dup {
				continue
			}
			seen[m.ID] = struct{}{}
			newItems++
			if headCursor == "" && m.SortKey != "" {
				headCursor = m.SortKey
			}
			if m.Timestamp.After(headTimestamp) {
				headTimestamp = m.Timestamp
			}
			if !messageBelongsToAccount(merged, accountID, m) || !persistsMessageRow(m) {
				continue
			}
			report.LiveScanned++
			if headMsg == nil || m.Timestamp.After(headMsg.Timestamp) {
				cp := *m
				headMsg = &cp
			}
		}
		if headMsg != nil {
			break
		}
		if newItems == 0 || !page.HasMore || page.OldestCursor == "" || page.OldestCursor == cursor {
			reachedEnd = true
			break
		}
		cursor, direction = page.OldestCursor, "before"
	}
	return keepHistoryChatReport(chatID, report, headCursor, headTimestamp, headMsg, reachedEnd), nil
}

func (imp *Importer) backfillNoTimestampReport(ctx context.Context, chatID string, merged bool, accountID string, report ReanchorChatReport) (ReanchorChatReport, error) {
	page, err := imp.client.ListMessagesPage(ctx, chatID, "", "")
	if err != nil {
		return report, fmt.Errorf("scan live head for chat %q: %w", chatID, err)
	}
	var headMsg *wire.Message
	for i := range page.Items {
		m := &page.Items[i]
		if !messageBelongsToAccount(merged, accountID, m) || !persistsMessageRow(m) {
			continue
		}
		report.LiveScanned++
		if headMsg == nil || m.Timestamp.After(headMsg.Timestamp) {
			cp := *m
			headMsg = &cp
		}
	}
	report.Status = ReanchorChatResolved
	report.Action = "backfill"
	report.Reason = "operator selected live backfill while preserving archived history (existing live messages will be imported; unmatched archived messages may duplicate)"
	report.chatState = &ChatState{Done: false, ReanchorBackfill: true}
	if headMsg != nil {
		report.probe = &AnchorProbe{
			ChatID:    chatID,
			MessageID: headMsg.ID,
			Timestamp: headMsg.Timestamp,
		}
		report.reanchorAnchorOrder = headMsg.Timestamp
	}
	return report, nil
}

func keepHistoryChatReport(chatID string, report ReanchorChatReport, headCursor string, headTimestamp time.Time, headMsg *wire.Message, reachedEnd bool) ReanchorChatReport {
	report.Status = ReanchorChatResolved
	report.Action = "keep-history"
	report.Reason = "operator anchored at current live head while preserving archived history (existing unarchived live messages will be skipped by normal syncs)"
	cs := &ChatState{Done: true}
	if headMsg != nil || !reachedEnd {
		cursor := headCursor
		if cursor == "" && headMsg != nil {
			cursor = headMsg.SortKey
		}
		if cursor != "" {
			cs.Newest = cursor
		}
	}
	reconcileTS := headTimestamp
	if headMsg != nil && headMsg.Timestamp.After(reconcileTS) {
		reconcileTS = headMsg.Timestamp
	}
	if !reconcileTS.IsZero() {
		cs.ReconcileAfter = reconcileTS.UTC().Add(time.Nanosecond).Format(time.RFC3339Nano)
	}
	if headMsg != nil {
		report.probe = &AnchorProbe{
			ChatID:    chatID,
			MessageID: headMsg.ID,
			Timestamp: headMsg.Timestamp,
		}
		report.reanchorAnchorOrder = headMsg.Timestamp
	}
	report.chatState = cs
	return report
}

type liveOverlapScan struct {
	messages            []wire.Message
	headCursor          string
	headTimestamp       time.Time
	headMessage         *wire.Message
	reachedEnd          bool
	reachedArchiveRange bool
	completedOverlap    bool
}

func (imp *Importer) scanLiveOverlapWindow(
	ctx context.Context,
	chatID string,
	merged bool,
	accountID string,
	oldestArchived time.Time,
	newestArchived time.Time,
	maxPages int,
) (liveOverlapScan, error) {
	var scan liveOverlapScan
	cursor, direction := "", ""
	recent := newRecentIDWindow(recentIDWindowPages)
	lowerBound := oldestArchived.Add(-desktop.ArchivedSampleTolerance)
	upperBound := newestArchived.Add(desktop.ArchivedSampleTolerance)

	for range maxPages {
		page, err := imp.client.ListMessagesPage(ctx, chatID, cursor, direction)
		if err != nil {
			return scan, err
		}
		if scan.headCursor == "" && page.NewestCursor != "" {
			scan.headCursor = page.NewestCursor
		}
		if len(page.Items) == 0 {
			scan.reachedEnd = true
			scan.reachedArchiveRange = true
			scan.completedOverlap = true
			break
		}
		pageIDs := pageMessageIDs(page.Items)
		newItems := 0
		passedOldestArchived := false
		for i := range page.Items {
			m := &page.Items[i]
			if recent.contains(m.ID) {
				continue
			}
			newItems++
			if scan.headCursor == "" && m.SortKey != "" {
				scan.headCursor = m.SortKey
			}
			if m.Timestamp.After(scan.headTimestamp) {
				scan.headTimestamp = m.Timestamp
			}
			if !persistsMessageRow(m) {
				continue
			}
			if !m.Timestamp.After(upperBound) {
				scan.reachedArchiveRange = true
			}
			if m.Timestamp.Before(lowerBound) {
				passedOldestArchived = true
			}
			if !messageBelongsToAccount(merged, accountID, m) {
				continue
			}
			scan.messages = append(scan.messages, *m)
			if scan.headMessage == nil || m.Timestamp.After(scan.headMessage.Timestamp) {
				cp := *m
				scan.headMessage = &cp
			}
		}
		recent.add(pageIDs)
		if newItems == 0 || !page.HasMore || page.OldestCursor == "" || page.OldestCursor == cursor {
			scan.reachedEnd = true
			scan.reachedArchiveRange = true
			scan.completedOverlap = true
			break
		}
		if passedOldestArchived {
			scan.completedOverlap = true
			break
		}
		cursor, direction = page.OldestCursor, "before"
	}
	// Preserve provider pagination order (newest-first, oldest-last) so tied
	// timestamps across numeric ID boundaries (e.g. "99" vs "100") retain their
	// true cursor ordering.
	return scan, nil
}

type archivedEvidence struct {
	dbID                    int64
	sourceMessageID         string
	chatID                  string
	accountID               string
	senderID                string
	senderBeeperIdentifiers []string
	isSender                bool
	timestamp               time.Time
	hasRaw                  bool
	hasRawTimestamp         bool
	hasAttachments          bool
	msgType                 string
	bodyText                string
	attachmentSig           string
}

func buildArchivedEvidence(accountID, chatID string, row *store.BeeperArchivedMessage) archivedEvidence {
	ev := archivedEvidence{
		dbID:                    row.ID,
		sourceMessageID:         row.SourceMessageID,
		chatID:                  chatID,
		accountID:               strings.TrimSpace(accountID),
		senderBeeperIdentifiers: row.SenderBeeperIdentifiers,
		isSender:                row.IsFromMe,
		timestamp:               row.SentAt.Time.UTC(),
		hasAttachments:          row.HasAttachments,
		msgType:                 "TEXT",
		bodyText:                strings.TrimSpace(row.BodyText),
	}
	if len(row.Raw) > 0 {
		var rawMsg wire.Message
		if err := json.Unmarshal(row.Raw, &rawMsg); err == nil {
			ev.hasRaw = true
			if cid := strings.TrimSpace(rawMsg.ChatID); cid != "" {
				ev.chatID = cid
			}
			if acct := strings.TrimSpace(rawMsg.AccountID); acct != "" {
				ev.accountID = acct
			}
			ev.senderID = strings.TrimSpace(rawMsg.SenderID)
			ev.isSender = rawMsg.IsSender
			if !rawMsg.Timestamp.IsZero() {
				ev.timestamp = rawMsg.Timestamp.UTC()
				ev.hasRawTimestamp = true
			}
			ev.msgType = normalizeBeeperMessageType(rawMsg.Type)
			ev.bodyText = strings.TrimSpace(bodyText(&rawMsg))
			ev.attachmentSig = stableAttachmentSignature(rawMsg.Attachments)
		}
	}
	return ev
}

func (a *archivedEvidence) matchesSenderID(accountID, liveSenderID string) bool {
	liveSenderID = strings.TrimSpace(liveSenderID)
	if liveSenderID == "" {
		return false
	}
	if a.senderID != "" {
		return a.senderID == liveSenderID
	}
	fallbackKey := beeperidentity.Fallback(accountID, liveSenderID)
	for _, id := range a.senderBeeperIdentifiers {
		if id == liveSenderID || (fallbackKey != "" && id == fallbackKey) {
			return true
		}
	}
	return false
}

func normalizeBeeperMessageType(t string) string {
	t = strings.ToUpper(strings.TrimSpace(t))
	if t == "" {
		return "TEXT"
	}
	return t
}

func stableAttachmentSignature(atts []wire.Attachment) string {
	if len(atts) == 0 {
		return ""
	}
	parts := make([]string, len(atts))
	for i := range atts {
		a := &atts[i]
		var width, height int64
		if a.Size != nil {
			width = int64(a.Size.Width)
			height = int64(a.Size.Height)
		}
		parts[i] = fmt.Sprintf("%s|%s|%s|%s|%d|%dx%d|%d|%t|%t|%t",
			strings.TrimSpace(wire.AssetRef(a)),
			strings.ToLower(strings.TrimSpace(a.Type)),
			strings.ToLower(strings.TrimSpace(a.MimeType)),
			strings.TrimSpace(a.FileName),
			int64(a.FileSize),
			width,
			height,
			int64(math.Round(a.Duration*1000)),
			a.IsSticker,
			a.IsVoiceNote,
			a.IsGif,
		)
	}
	slices.Sort(parts)
	return strings.Join(parts, "\n")
}

type overlapMatchGraph struct {
	archToLive [][]int
	liveToArch [][]int
}

// matchOverlapWindows computes bidirectional candidate matches between
// archived and live messages using ONLY stable provider identifiers,
// timestamps, message types, body text, and attachment metadata. Display names
// (SenderName, FullName, chat Title) are never consulted.
func matchOverlapWindows(archived []archivedEvidence, live []wire.Message) overlapMatchGraph {
	g := overlapMatchGraph{
		archToLive: make([][]int, len(archived)),
		liveToArch: make([][]int, len(live)),
	}
	liveBody := make([]string, len(live))
	liveType := make([]string, len(live))
	liveAttSig := make([]string, len(live))
	for j := range live {
		liveBody[j] = strings.TrimSpace(bodyText(&live[j]))
		liveType[j] = normalizeBeeperMessageType(live[j].Type)
		liveAttSig[j] = stableAttachmentSignature(live[j].Attachments)
	}

	for i := range archived {
		a := &archived[i]
		if !a.hasRaw {
			// Without original beeper_json we lack reliable provider message
			// type and attachment metadata, so never auto-match this row.
			continue
		}
		if a.bodyText == "" && a.attachmentSig == "" {
			continue
		}
		var exact []int
		var tolerant []int
		for j := range live {
			l := &live[j]
			if l.ChatID != "" && l.ChatID != a.chatID {
				continue
			}
			if l.AccountID != "" && a.accountID != "" && strings.TrimSpace(l.AccountID) != a.accountID {
				continue
			}
			if l.IsSender != a.isSender {
				continue
			}
			if !a.matchesSenderID(a.accountID, l.SenderID) {
				continue
			}
			diff := l.Timestamp.UTC().Sub(a.timestamp)
			if diff < 0 {
				diff = -diff
			}
			if diff > desktop.ArchivedSampleTolerance {
				continue
			}
			if liveType[j] != a.msgType || liveAttSig[j] != a.attachmentSig {
				continue
			}
			if liveBody[j] != a.bodyText {
				continue
			}
			if a.hasRawTimestamp && l.Timestamp.UTC().Equal(a.timestamp) {
				exact = append(exact, j)
			} else {
				tolerant = append(tolerant, j)
			}
		}
		chosen := tolerant
		if len(exact) > 0 {
			chosen = exact
		}
		g.archToLive[i] = chosen
		for _, j := range chosen {
			g.liveToArch[j] = append(g.liveToArch[j], i)
		}
	}
	return g
}

func collectUnambiguousRekeys(
	archived []archivedEvidence,
	live []wire.Message,
	matches overlapMatchGraph,
) ([]store.BeeperMessageRekey, map[string]bool) {
	var rekeys []store.BeeperMessageRekey
	remappedLive := make(map[string]bool)
	for aIdx := range archived {
		liveMatches := matches.archToLive[aIdx]
		if len(liveMatches) != 1 {
			continue
		}
		lIdx := liveMatches[0]
		if len(matches.liveToArch[lIdx]) != 1 {
			continue
		}
		rekeys = append(rekeys, store.BeeperMessageRekey{
			MessageID:          archived[aIdx].dbID,
			NewSourceMessageID: live[lIdx].ID,
		})
		remappedLive[live[lIdx].ID] = true
	}
	return rekeys, remappedLive
}

func collectAmbiguousCandidates(
	archived []archivedEvidence,
	live []wire.Message,
	matches overlapMatchGraph,
	anchorArchIdx int,
) []CandidateAnchor {
	seenPair := make(map[string]struct{})
	var out []CandidateAnchor
	addPair := func(aIdx, lIdx int) {
		key := fmt.Sprintf("%d:%s", archived[aIdx].dbID, live[lIdx].ID)
		if _, dup := seenPair[key]; dup {
			return
		}
		seenPair[key] = struct{}{}
		out = append(out, *candidateFromPair(&archived[aIdx], &live[lIdx]))
	}
	for _, lIdx := range matches.archToLive[anchorArchIdx] {
		addPair(anchorArchIdx, lIdx)
		for _, otherArchIdx := range matches.liveToArch[lIdx] {
			addPair(otherArchIdx, lIdx)
		}
	}
	return out
}

func candidateFromPair(arch *archivedEvidence, live *wire.Message) *CandidateAnchor {
	senderID := strings.TrimSpace(live.SenderID)
	if senderID == "" {
		senderID = arch.senderID
	}
	return &CandidateAnchor{
		ArchivedMessageID:       arch.dbID,
		ArchivedSourceMessageID: arch.sourceMessageID,
		LiveMessageID:           live.ID,
		LiveSortKey:             live.SortKey,
		Timestamp:               live.Timestamp.UTC(),
		SenderID:                senderID,
		Preview:                 textcut.PrefixRunes(textutil.SanitizeTerminal(strings.TrimSpace(bodyText(live))), 80),
	}
}

func findOldestMatchedLive(scannedLive []wire.Message, remappedLive map[string]bool) *wire.Message {
	// scannedLive is in provider pagination order (newest-first, oldest-last),
	// so the last matched message with a cursor is the true oldest boundary
	// even when timestamps tie across numeric ID length boundaries.
	var oldest *wire.Message
	for i := range scannedLive {
		m := &scannedLive[i]
		if !remappedLive[m.ID] || m.SortKey == "" {
			continue
		}
		oldest = m
	}
	return oldest
}

func anchoredChatState(
	anchor *wire.Message,
	scannedLive []wire.Message,
	remappedLive map[string]bool,
	wasUnfinished bool,
	preservePendingReplies bool,
	oldestMatchedLive *wire.Message,
	oldestUncertain bool,
) *ChatState {
	reconcileAfter := anchor.Timestamp.UTC()
	// If another unmatched live message shares the exact anchor timestamp,
	// start reconciliation strictly after that instant so reconcileChat cannot
	// duplicate the unmatched sibling.
	for i := range scannedLive {
		m := &scannedLive[i]
		if !remappedLive[m.ID] && m.Timestamp.UTC().Equal(reconcileAfter) {
			reconcileAfter = reconcileAfter.Add(time.Nanosecond)
			break
		}
	}
	cs := &ChatState{
		Newest:         anchor.SortKey,
		Done:           !wasUnfinished,
		ReconcileAfter: reconcileAfter.Format(time.RFC3339Nano),
	}
	if oldestMatchedLive != nil && oldestMatchedLive.SortKey != "" {
		cs.Oldest = oldestMatchedLive.SortKey
		if cs.Done && oldestUncertain {
			cs.OldestUncertain = true
		}
	}
	if preservePendingReplies {
		seenChild := make(map[string]struct{})
		addReply := func(m *wire.Message) {
			if m == nil || !remappedLive[m.ID] || m.LinkedMessageID == "" {
				return
			}
			if _, dup := seenChild[m.ID]; dup {
				return
			}
			seenChild[m.ID] = struct{}{}
			cs.PendingReplies = append(cs.PendingReplies, [2]string{m.ID, m.LinkedMessageID})
		}
		for i := range scannedLive {
			addReply(&scannedLive[i])
		}
		addReply(anchor)
	}
	return cs
}

func pluralWord(n int, singular, plural string) string {
	if n == 1 {
		return singular
	}
	return plural
}

func buildReanchorState(chats []ReanchorChatReport) (*SyncState, []store.BeeperMessageRekey, []int64) {
	state := NewSyncState()
	// Defer the next tail probe until the regular tail-scan interval so the
	// immediate follow-up sync runs incrementalChat right away for completed
	// chats while scheduled daily scans still probe cs.Oldest for older history.
	state.LastTailScan = formatWatermark(time.Now())
	var rekeys []store.BeeperMessageRekey
	var goneConvIDs []int64
	seenMsg := make(map[int64]bool)
	seenLive := make(map[string]bool)

	type probeCandidate struct {
		probe AnchorProbe
		at    time.Time
	}
	var probes []probeCandidate

	for i := range chats {
		ch := &chats[i]
		if ch.chatState != nil {
			cp := *ch.chatState
			state.Chats[ch.ChatID] = &cp
			if ch.chatState.Gone && ch.conversationID > 0 {
				goneConvIDs = append(goneConvIDs, ch.conversationID)
			}
		}
		for _, rk := range ch.rekeys {
			if seenMsg[rk.MessageID] || seenLive[rk.NewSourceMessageID] {
				continue
			}
			seenMsg[rk.MessageID] = true
			seenLive[rk.NewSourceMessageID] = true
			rekeys = append(rekeys, rk)
		}
		if ch.probe != nil {
			probes = append(probes, probeCandidate{probe: *ch.probe, at: ch.reanchorAnchorOrder})
		}
	}

	slices.SortStableFunc(probes, func(a, b probeCandidate) int {
		if !a.at.Equal(b.at) {
			if a.at.After(b.at) {
				return -1
			}
			return 1
		}
		return strings.Compare(a.probe.ChatID, b.probe.ChatID)
	})
	seenProbeChat := make(map[string]bool, maxAnchors)
	for _, p := range probes {
		if len(state.Anchors) >= maxAnchors {
			break
		}
		if seenProbeChat[p.probe.ChatID] {
			continue
		}
		seenProbeChat[p.probe.ChatID] = true
		state.Anchors = append(state.Anchors, p.probe)
	}
	// If recovery produced neither an anchor probe nor any active rekeyed row
	// (for example, keep-history when upstream holds only non-persisted events),
	// omit saved sync cursors so the next sync does not immediately pause in
	// verifyArchivedSample for lacking verification evidence.
	if len(state.Anchors) == 0 && len(rekeys) == 0 {
		for _, cs := range state.Chats {
			if cs == nil {
				continue
			}
			cs.Newest = ""
			cs.Oldest = ""
			cs.TailProbeCursor = ""
			cs.OldestUncertain = false
			cs.UnverifiedBackfillCursor = ""
		}
	}
	return state, rekeys, goneConvIDs
}
