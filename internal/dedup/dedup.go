// Package dedup provides duplicate detection and merging for msgvault.
//
// # Terminology
//
// "Account" means one ingest source/archive (a single Gmail OAuth
// connection, one mbox import, one IMAP source, etc.). "Collection"
// means a named, user-defined grouping of accounts. Cross-source dedup
// is only available via --collection; --account always operates on a
// single source.
//
// # Scoping rules
//
// Without explicit scope, dedup operates on one account at a time and
// duplicate groups can only contain messages ingested twice into the
// same account (for example, re-importing the same mbox twice).
//
// With --account, dedup is restricted to the named account and behaves
// the same way — source boundaries are never crossed.
//
// With --collection, dedup compares messages across every account in
// the collection. This is the only way to merge duplicates that span
// sources, and it is an explicit user opt-in. Pruned losers are hidden
// locally and reversible via --undo. Remote-deletion staging requires
// same-source, normalized-content-equivalent copies even under collection
// scope, so the user's authoritative remote mailbox can never be touched
// because of a duplicate found in a different account.
//
// Outside collection scope, dedup never merges messages across
// different accounts. This is critical for sent messages: a message
// alice sends to bob is one logical message but it has a legitimate
// copy in alice's Sent folder and another in bob's Inbox. Both copies
// share the same RFC822 Message-ID. If both accounts are archived in
// msgvault, they must be preserved independently because deleting one
// would change the other user's view of history. Sent-message handling
// is covered in more detail by FormatMethodology.
package dedup

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/textproto"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.kenn.io/msgvault/internal/deletion"
	msgmime "go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/store"
)

// Config controls the dedup engine behaviour.
type Config struct {
	// SourcePreference orders source types when picking a survivor
	// inside a duplicate group. Earlier entries win.
	SourcePreference []string

	// DryRun reports what would happen without mutating the database
	// or writing deletion manifests.
	DryRun bool

	// ContentHashFallback also groups messages by normalized raw MIME
	// content after the RFC822 Message-ID pass. This is slower, but can
	// catch duplicates where Message-ID is missing or transport headers
	// are the only difference between copies.
	ContentHashFallback bool

	// AccountSourceIDs restricts dedup to the listed sources and
	// allows cross-source grouping between them. Callers that want
	// strict per-source dedup should leave this empty.
	AccountSourceIDs []int64

	// Account is the canonical identifier for the scoped account
	// (for example, "alice@gmail.com"). It is used when building
	// deletion manifests and in the methodology output.
	Account string

	// ScopeIsCollection is true when AccountSourceIDs spans multiple
	// distinct accounts via --collection. The methodology output
	// branches on this: collection mode intentionally crosses account
	// boundaries, while account/per-source modes do not.
	ScopeIsCollection bool

	// DeleteDupsFromSourceServer, when true, writes pending
	// deletion manifests for pruned duplicates that meet ALL of:
	//   1. the pruned copy lives in a remote source whose type
	//      appears in remoteSourceTypes (gmail today; imap is gated
	//      until staged manifests can be routed to an IMAP executor),
	//   2. the surviving copy is in the SAME source_id (i.e. the
	//      very same remote mailbox holds the winner),
	//   3. the pruned and surviving copies have matching normalized
	//      raw MIME hashes.
	//
	// This second rule is load-bearing: it guarantees that a
	// merged-pile dedup run can never cause deletions from the
	// user's authoritative Gmail/IMAP account just because a
	// duplicate was found in a local archive. Only true
	// intra-mailbox duplicates are ever proposed for remote
	// deletion.
	//
	// Even with this rule, the field defaults to false so that
	// destructive side effects never happen without an explicit
	// --delete-dups-from-source-server opt-in at the CLI layer.
	DeleteDupsFromSourceServer bool

	// DeletionsDir is the directory where staged deletion manifests
	// are written. Required when DeleteDupsFromSourceServer is true.
	DeletionsDir string

	// IdentityAddressesBySource maps each source ID to the set of
	// confirmed "me" addresses for that source. When a pruned
	// candidate's From: matches the address set for its source,
	// the survivor-selection rule treats the message as a sent
	// copy — in addition to the existing Gmail SENT label and
	// messages.is_from_me signals. Per-source keying ensures that
	// an address confirmed for one account is not treated as "me"
	// for a different account.
	IdentityAddressesBySource map[int64]map[string]struct{}
}

// DefaultSourcePreference is the default source-type authority order.
var DefaultSourcePreference = []string{
	"gmail", "imap", "msmail", "mbox", "emlx", "hey",
}

// remoteSourceTypes lists source types whose messages can be deleted
// via the deletion-staging machinery.
//
// Only gmail is listed today: the staged-deletion manifest format and
// executor are Gmail-specific (manifest.GmailIDs, gmail.API client). Adding
// "imap" here would let an IMAP dedup run with --delete-dups-from-source-server
// stage manifests that delete-staged would then try to execute through Gmail.
// Re-add IMAP only after manifests record source type and delete-staged can
// route to an IMAP executor.
var remoteSourceTypes = map[string]bool{
	"gmail": true,
}

// Engine orchestrates duplicate detection and merging.
type Engine struct {
	store  *store.Store
	config Config
	logger *slog.Logger
}

// NewEngine creates a new dedup engine.
func NewEngine(st *store.Store, cfg Config, logger *slog.Logger) *Engine {
	if len(cfg.SourcePreference) == 0 {
		cfg.SourcePreference = DefaultSourcePreference
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Engine{store: st, config: cfg, logger: logger}
}

// DuplicateGroup represents a set of messages that are duplicates of
// each other (share the same RFC822 Message-ID in the scoped sources).
type DuplicateGroup struct {
	Key      string             // RFC822 Message-ID or normalized hash
	KeyType  string             // "message-id" or "normalized-hash"
	Messages []DuplicateMessage // all messages in the group
	Survivor int                // index into Messages of the chosen survivor
}

// DuplicateMessage holds metadata for a single message in a duplicate
// group, including sent-message signals for safety checks.
type DuplicateMessage struct {
	ID               int64
	SourceID         int64
	SourceType       string
	SourceIdentifier string
	SourceMessageID  string
	ArchiveOnly      bool
	MetadataQuality  int
	Subject          string
	SentAt           time.Time
	HasRawMIME       bool
	PayloadBytes     int64
	AttachmentCount  int
	HasAttachments   bool
	LabelCount       int
	ArchivedAt       time.Time
	IsFromMe         bool
	HasSentLabel     bool
	FromEmail        string
	MatchedIdentity  bool

	conversationID int64
	conversation   conversationRank
	normalizedHash string
	appleParts     []msgmime.PartFingerprint
}

// IsSentCopy reports whether this message appears to be the sender-side
// copy of an outbound email. Three independent signals (OR-combined):
//   - Gmail SENT system label on the message
//   - messages.is_from_me set at ingest time
//   - From: address matches a configured identity address
func (m DuplicateMessage) IsSentCopy() bool {
	return m.HasSentLabel || m.IsFromMe || m.MatchedIdentity
}

// Report summarises the results of a dedup scan.
type Report struct {
	TotalMessages              int64
	DuplicateGroups            int
	DuplicateMessages          int            // messages that would be pruned
	BySourcePair               map[string]int // "gmail+mbox" -> groups
	SampleGroups               []DuplicateGroup
	Groups                     []DuplicateGroup
	RFC822IDsReady             int64
	BackfillCandidates         int64
	BackfillFailed             int64
	BackfillPlanDigest         string
	rfc822Backfill             store.RFC822IDBackfillPlan
	ContentHashGroups          int
	SkippedDecompressionErrors int
}

// PendingRFC822IDBackfill reports how many planned RFC822 Message-ID values
// are ready to be derived after confirmation.
func (r *Report) PendingRFC822IDBackfill() int64 {
	if r == nil {
		return 0
	}
	return r.RFC822IDsReady
}

// ExecutionSummary summarises the results of dedup execution.
type ExecutionSummary struct {
	GroupsMerged        int
	MessagesRemoved     int
	LabelsTransferred   int
	RawMIMEBackfilled   int
	RFC822IDsBackfilled int64
	BatchID             string
	StagedManifests     []StagedManifest
}

// StagedManifest records a single deletion manifest created by dedup.
type StagedManifest struct {
	Account      string
	SourceType   string
	ManifestID   string
	MessageCount int
}

// RemoteDeletionTarget identifies one message that a dedup plan would stage
// for deletion from its source server.
type RemoteDeletionTarget struct {
	SourceID         int64  `json:"source_id"`
	SourceType       string `json:"source_type"`
	SourceIdentifier string `json:"source_identifier"`
	SourceMessageID  string `json:"source_message_id"`
}

// remoteKey groups remote source IDs by the (account, source_type) pair so
// that a user with multiple remote sources sharing the same account
// identifier (e.g. gmail + imap for the same address) gets one manifest per
// source type rather than a single manifest whose SourceType label reflects
// only the first contributor.
type remoteKey struct {
	Account    string
	SourceType string
	SourceID   int64
}

// Scan finds all duplicate groups that dedup would prune.
// AccountSourceIDs must be non-empty to prevent accidental cross-account
// grouping; the CLI ensures this by iterating sources one at a time when
// no explicit --account is given.
//
// Scan is read-only. Missing RFC822 Message-ID values that can be derived
// from stored MIME are retained as an exact plan for Execute to apply only
// after confirmation.
func (e *Engine) Scan(ctx context.Context) (*Report, error) {
	if len(e.config.AccountSourceIDs) == 0 {
		return nil, errors.New("AccountSourceIDs must be non-empty; use per-source iteration for unscoped dedup")
	}

	started := time.Now()
	e.logger.Info("dedup scan start",
		"account", e.config.Account,
		"sources", len(e.config.AccountSourceIDs),
		"is_collection", e.config.ScopeIsCollection,
		"content_hash_fallback", e.config.ContentHashFallback,
		"dry_run", e.config.DryRun,
	)

	data, err := e.loadScanData(ctx)
	if err != nil {
		return nil, err
	}

	report := &Report{
		TotalMessages:      data.totalMessages,
		BySourcePair:       make(map[string]int),
		RFC822IDsReady:     data.backfillPlan.Ready,
		BackfillCandidates: data.backfillPlan.Candidates,
		BackfillFailed:     data.backfillPlan.Failed,
		BackfillPlanDigest: data.backfillPlan.Digest(),
		rfc822Backfill:     data.backfillPlan,
	}

	if err := e.appendMessageIDGroups(ctx, report, data); err != nil {
		return nil, err
	}
	data.groups = nil
	data.messages = nil
	data.rawMIME = nil

	if e.config.ContentHashFallback {
		if err := e.appendContentHashGroups(ctx, report); err != nil {
			return nil, err
		}
	}

	report.Groups, err = e.groupsPreservingHistory(ctx, report.Groups)
	if err != nil {
		return nil, err
	}
	e.finalizeScanReport(report, started)
	return report, nil
}

type scanData struct {
	backfillPlan  store.RFC822IDBackfillPlan
	totalMessages int64
	groups        []store.DuplicateGroupKey
	messages      map[string][]store.DuplicateMessageRow
	rawMIME       map[int64]duplicateRawMIMEInfo
}

func (e *Engine) loadScanData(ctx context.Context) (scanData, error) {
	data := scanData{}
	var err error
	data.backfillPlan, err = e.store.PlanRFC822IDBackfill(ctx, e.config.AccountSourceIDs)
	if err != nil {
		return scanData{}, fmt.Errorf("plan RFC822 ID backfill: %w", err)
	}
	data.totalMessages, err = e.store.CountActiveMessagesContext(ctx, e.config.AccountSourceIDs...)
	if err != nil {
		return scanData{}, fmt.Errorf("count active messages: %w", err)
	}
	data.groups, err = e.store.FindDuplicatesByRFC822ID(ctx, e.config.AccountSourceIDs...)
	if err != nil {
		return scanData{}, fmt.Errorf("find duplicates: %w", err)
	}
	data.messages, err = e.loadDuplicateGroupMessages(ctx, data.groups)
	if err != nil {
		return scanData{}, err
	}
	data.rawMIME, err = e.inspectDuplicateRawMIME(ctx, rawMessageIDs(data.messages))
	if err != nil {
		return scanData{}, fmt.Errorf("fingerprint duplicate raw MIME: %w", err)
	}
	if err := e.fingerprintApplePlaceholderGroups(ctx, data); err != nil {
		return scanData{}, fmt.Errorf("fingerprint Apple Mail placeholder groups: %w", err)
	}
	return data, nil
}

func (e *Engine) loadDuplicateGroupMessages(
	ctx context.Context, groups []store.DuplicateGroupKey,
) (map[string][]store.DuplicateMessageRow, error) {
	rfc822IDs := make([]string, len(groups))
	for i, group := range groups {
		rfc822IDs[i] = group.RFC822MessageID
	}
	messages, err := e.store.GetDuplicateGroupMessagesBatchContext(
		ctx, rfc822IDs, e.config.AccountSourceIDs...,
	)
	if err != nil {
		return nil, fmt.Errorf("get duplicate group messages: %w", err)
	}
	return messages, nil
}

func rawMessageIDs(messagesByGroup map[string][]store.DuplicateMessageRow) []int64 {
	var ids []int64
	for _, messages := range messagesByGroup {
		for _, message := range messages {
			if message.HasRawMIME {
				ids = append(ids, message.ID)
			}
		}
	}
	slices.Sort(ids)
	return ids
}

type copyStatus uint8

const (
	pinned copyStatus = iota // A message outside duplicate groups stays where it is.
	movable
	excluded
)

type conversationRank struct {
	newest       time.Time
	count        int
	pinned       bool
	newestPinned time.Time
}

func rankConversations(rows []store.DuplicateConversationMessage, status map[int64]copyStatus) map[int64]conversationRank {
	ranks := make(map[int64]conversationRank)
	for _, m := range rows {
		rank := ranks[m.ConversationID]
		rank.count++
		if status[m.ID] != excluded && m.SentAt.Valid && m.SentAt.Time.After(rank.newest) {
			rank.newest = m.SentAt.Time
		}
		if status[m.ID] == pinned {
			rank.pinned = true
			if m.SentAt.Valid && m.SentAt.Time.After(rank.newestPinned) {
				rank.newestPinned = m.SentAt.Time
			}
		}
		ranks[m.ConversationID] = rank
	}
	return ranks
}

func (e *Engine) appendMessageIDGroups(
	ctx context.Context, report *Report, data scanData,
) error {
	status := make(map[int64]copyStatus)
	var ids []int64
	for _, storeGroup := range data.groups {
		if err := ctx.Err(); err != nil {
			return err
		}
		if msgmime.NormalizeMessageID(storeGroup.RFC822MessageID) !=
			storeGroup.RFC822MessageID {
			continue
		}
		rows := data.messages[storeGroup.RFC822MessageID]
		if len(rows) < 2 {
			continue
		}
		group := DuplicateGroup{Key: storeGroup.RFC822MessageID, KeyType: "message-id"}
		for _, row := range rows {
			rawInfo := data.rawMIME[row.ID]
			if rawInfo.messageIDChecked && rawInfo.rfc822MessageID != storeGroup.RFC822MessageID {
				continue
			}
			group.Messages = append(group.Messages, e.duplicateMessage(row, rawInfo))
		}
		if len(group.Messages) < 2 {
			continue
		}
		report.Groups = append(report.Groups, group)
		for _, m := range group.Messages {
			status[m.ID] = excluded
			ids = append(ids, m.conversationID)
		}
		finalists, _ := e.survivorCandidates(&group)
		id := group.Messages[finalists[0]].conversationID
		state := pinned
		if slices.ContainsFunc(finalists, func(i int) bool { return group.Messages[i].conversationID != id }) {
			state = movable
		}
		for _, i := range finalists {
			status[group.Messages[i].ID] = state
		}
	}
	slices.Sort(ids)
	rows, err := e.store.DuplicateConversationMessages(ctx, slices.Compact(ids), e.config.AccountSourceIDs...)
	if err != nil {
		return fmt.Errorf("load duplicate conversations: %w", err)
	}
	ranks := rankConversations(rows, status)
	for i := range report.Groups {
		group := &report.Groups[i]
		for j := range group.Messages {
			m := &group.Messages[j]
			m.conversation = ranks[m.conversationID]
		}
		e.selectSurvivor(group)
	}
	return nil
}

func (e *Engine) duplicateMessage(
	row store.DuplicateMessageRow, rawInfo duplicateRawMIMEInfo,
) DuplicateMessage {
	matched := false
	if row.FromEmail != "" {
		if addrs := e.config.IdentityAddressesBySource[row.SourceID]; addrs != nil {
			_, matched = addrs[store.NormalizeIdentifierForCompare(row.FromEmail)]
		}
	}
	return DuplicateMessage{
		ID: row.ID, SourceID: row.SourceID, SourceType: row.SourceType,
		SourceIdentifier: row.SourceIdentifier, SourceMessageID: row.SourceMessageID,
		ArchiveOnly:     row.ArchiveOnly,
		MetadataQuality: row.MetadataQuality,
		Subject:         row.Subject, SentAt: row.SentAt, HasRawMIME: row.HasRawMIME,
		PayloadBytes: row.PayloadBytes, AttachmentCount: row.AttachmentCount,
		HasAttachments: row.HasAttachments, LabelCount: row.LabelCount,
		ArchivedAt: row.ArchivedAt, IsFromMe: row.IsFromMe,
		HasSentLabel: row.HasSentLabel, FromEmail: row.FromEmail,
		conversationID: row.ConversationID, MatchedIdentity: matched, normalizedHash: rawInfo.normalizedHash,
		appleParts: rawInfo.appleParts,
	}
}

func (e *Engine) appendContentHashGroups(ctx context.Context, report *Report) error {
	excludeIDs := make(map[int64]bool, len(report.Groups)*2)
	messageIDSurvivors := make(map[int64]bool, len(report.Groups))
	for _, group := range report.Groups {
		for i, message := range group.Messages {
			if i == group.Survivor {
				messageIDSurvivors[message.ID] = true
				continue
			}
			excludeIDs[message.ID] = true
		}
	}
	groups, skipped, err := e.scanNormalizedHashGroups(ctx, excludeIDs)
	if err != nil {
		return fmt.Errorf("scan normalized content hashes: %w", err)
	}
	report.SkippedDecompressionErrors = skipped
	for _, group := range groups {
		if contentHashConflictsWithMessageIDGroup(group, messageIDSurvivors) {
			continue
		}
		preserveMessageIDSurvivor(&group, messageIDSurvivors)
		report.Groups = append(report.Groups, group)
	}
	return nil
}

func contentHashConflictsWithMessageIDGroup(
	group DuplicateGroup, messageIDSurvivors map[int64]bool,
) bool {
	midSurvivors := 0
	hasSentOrphan := false
	for _, message := range group.Messages {
		if messageIDSurvivors[message.ID] {
			midSurvivors++
			continue
		}
		hasSentOrphan = hasSentOrphan || message.IsSentCopy()
	}
	return midSurvivors > 1 || midSurvivors == 1 && hasSentOrphan
}

func preserveMessageIDSurvivor(group *DuplicateGroup, messageIDSurvivors map[int64]bool) {
	for i, message := range group.Messages {
		if i != group.Survivor && messageIDSurvivors[message.ID] {
			group.Survivor = i
			return
		}
	}
}

func (e *Engine) finalizeScanReport(report *Report, started time.Time) {
	report.DuplicateGroups = len(report.Groups)
	for _, group := range report.Groups {
		report.DuplicateMessages += len(group.Messages) - 1
		report.BySourcePair[sourcePairKey(group.Messages)]++
		if group.KeyType == "normalized-hash" {
			report.ContentHashGroups++
		}
	}
	maxSamples := min(10, len(report.Groups))
	report.SampleGroups = append([]DuplicateGroup(nil), report.Groups[:maxSamples]...)
	e.logger.Info("dedup scan done",
		"groups", report.DuplicateGroups,
		"messages_to_prune", report.DuplicateMessages,
		"content_hash_groups", report.ContentHashGroups,
		"backfill_candidates", report.BackfillCandidates,
		"backfill_ready", report.PendingRFC822IDBackfill(),
		"backfill_failed", report.BackfillFailed,
		"skipped_decompression_errors", report.SkippedDecompressionErrors,
		"duration_ms", time.Since(started).Milliseconds(),
	)
}

// rawWorkItem carries one compressed raw-MIME blob to a worker.
type rawWorkItem struct {
	candidate store.ContentHashCandidate
	rawData   []byte
	compress  string
}

// hashResult carries the normalized hash plus message metadata.
type hashResult struct {
	hash    string
	msg     DuplicateMessage
	skipped bool
}

// scanNormalizedHashGroups hashes raw MIME after stripping transport-specific
// headers. It skips messages already matched by the primary Message-ID pass.
// Returns the duplicate groups plus a count of candidates skipped due to
// zlib decompression failure.
func (e *Engine) scanNormalizedHashGroups(
	ctx context.Context,
	excludeIDs map[int64]bool,
) ([]DuplicateGroup, int, error) {
	candidates, err := e.store.GetAllRawMIMECandidates(
		ctx,
		e.config.AccountSourceIDs...,
	)
	if err != nil {
		return nil, 0, err
	}

	candidateMap := make(map[int64]store.ContentHashCandidate, len(candidates))
	for _, c := range candidates {
		if !excludeIDs[c.ID] {
			candidateMap[c.ID] = c
		}
	}
	if len(candidateMap) == 0 {
		return nil, 0, nil
	}

	ids := make([]int64, 0, len(candidateMap))
	for id := range candidateMap {
		ids = append(ids, id)
	}
	slices.Sort(ids)

	numWorkers := max(min(min(runtime.NumCPU(), 16), len(ids)), 1)

	work := make(chan rawWorkItem, numWorkers*4)
	results := make(chan hashResult, numWorkers*4)
	const maxDecompressionWarns = 5
	var decompressionFailures atomic.Int32

	var wg sync.WaitGroup
	for range numWorkers {
		wg.Go(func() {
			for item := range work {
				hash, err := normalizedRawMIMEHash(item.rawData, item.compress)
				if err != nil {
					if decompressionFailures.Add(1) <= maxDecompressionWarns {
						e.logger.Warn("content-hash: raw MIME fingerprint failed",
							"message_id", item.candidate.ID, "err", err)
					}
					results <- hashResult{skipped: true}
					continue
				}

				matched := false
				if item.candidate.FromEmail != "" {
					if addrs := e.config.IdentityAddressesBySource[item.candidate.SourceID]; addrs != nil {
						_, matched = addrs[store.NormalizeIdentifierForCompare(item.candidate.FromEmail)]
					}
				}

				results <- hashResult{
					hash: hash,
					msg: DuplicateMessage{
						ID:               item.candidate.ID,
						SourceID:         item.candidate.SourceID,
						SourceType:       item.candidate.SourceType,
						SourceIdentifier: item.candidate.SourceIdentifier,
						SourceMessageID:  item.candidate.SourceMessageID,
						ArchiveOnly:      item.candidate.ArchiveOnly,
						MetadataQuality:  item.candidate.MetadataQuality,
						Subject:          item.candidate.Subject,
						SentAt:           item.candidate.SentAt,
						HasRawMIME:       true,
						PayloadBytes:     item.candidate.PayloadBytes,
						AttachmentCount:  item.candidate.AttachmentCount,
						HasAttachments:   item.candidate.HasAttachments,
						LabelCount:       item.candidate.LabelCount,
						ArchivedAt:       item.candidate.ArchivedAt,
						IsFromMe:         item.candidate.IsFromMe,
						HasSentLabel:     item.candidate.HasSentLabel,
						FromEmail:        item.candidate.FromEmail,
						MatchedIdentity:  matched,
						normalizedHash:   hash,
					},
				}
			}
		})
	}

	type hashEntry struct {
		msgs []DuplicateMessage
	}
	hashMap := make(map[string]*hashEntry)
	skipped := 0
	collectDone := make(chan struct{})
	go func() {
		for r := range results {
			if r.skipped {
				skipped++
				continue
			}
			if entry, ok := hashMap[r.hash]; ok {
				entry.msgs = append(entry.msgs, r.msg)
			} else {
				hashMap[r.hash] = &hashEntry{msgs: []DuplicateMessage{r.msg}}
			}
		}
		close(collectDone)
	}()

	readErr := e.store.StreamMessageRawContext(
		ctx,
		ids,
		func(messageID int64, rawData []byte, compression string) {
			c, ok := candidateMap[messageID]
			if !ok {
				return
			}
			dataCopy := make([]byte, len(rawData))
			copy(dataCopy, rawData)
			work <- rawWorkItem{
				candidate: c,
				rawData:   dataCopy,
				compress:  compression,
			}
		},
	)
	close(work)
	wg.Wait()
	close(results)
	<-collectDone

	if readErr != nil {
		return nil, skipped, fmt.Errorf("stream message raw: %w", readErr)
	}

	var groups []DuplicateGroup
	for hash, entry := range hashMap {
		if len(entry.msgs) < 2 {
			continue
		}
		g := DuplicateGroup{
			Key:      hash,
			KeyType:  "normalized-hash",
			Messages: entry.msgs,
		}
		e.selectSurvivor(&g)
		groups = append(groups, g)
	}
	if skipped > maxDecompressionWarns {
		e.logger.Warn("content-hash: additional zlib failures suppressed",
			"suppressed", skipped-maxDecompressionWarns)
	}
	return groups, skipped, nil
}

// transportHeaders vary across otherwise-identical copies of the same email.
var transportHeaders = map[string]bool{
	"Received":                   true,
	"Delivered-To":               true,
	"Return-Path":                true,
	"X-Received":                 true,
	"X-Gmail-Labels":             true,
	"X-Gmail-Received":           true,
	"X-Google-Smtp-Source":       true,
	"X-Gm-Message-State":         true,
	"Authentication-Results":     true,
	"Dkim-Signature":             true,
	"Arc-Seal":                   true,
	"Arc-Message-Signature":      true,
	"Arc-Authentication-Results": true,
	"X-Google-Dkim-Signature":    true,
	"X-Forwarded-To":             true,
	"X-Forwarded-For":            true,
	"X-Original-To":              true,
	"X-Apple-Mail-Labels":        true,
}

// normalizeRawMIME strips transport/export-specific headers before hashing.
func normalizeRawMIME(raw []byte) []byte {
	crlfEnd := bytes.Index(raw, []byte("\r\n\r\n"))
	lfEnd := bytes.Index(raw, []byte("\n\n"))
	headerEnd := -1
	switch {
	case crlfEnd >= 0 && lfEnd >= 0:
		headerEnd = min(crlfEnd, lfEnd)
	case crlfEnd >= 0:
		headerEnd = crlfEnd
	case lfEnd >= 0:
		headerEnd = lfEnd
	}
	if headerEnd == -1 {
		return raw
	}

	headerSection := raw[:headerEnd]
	// Find the start of the actual body after the blank line.
	var bodyStart int
	switch {
	case bytes.HasPrefix(raw[headerEnd:], []byte("\r\n\r\n")):
		bodyStart = headerEnd + 4
	case bytes.HasPrefix(raw[headerEnd:], []byte("\n\n")):
		bodyStart = headerEnd + 2
	default:
		return raw
	}
	body := raw[bodyStart:]

	// Copy headerSection before appending to avoid mutating the
	// underlying raw buffer (headerSection is a sub-slice of raw).
	hdrBuf := make([]byte, len(headerSection)+4)
	copy(hdrBuf, headerSection)
	copy(hdrBuf[len(headerSection):], "\r\n\r\n")
	reader := textproto.NewReader(bufio.NewReader(bytes.NewReader(hdrBuf)))
	mimeHeader, err := reader.ReadMIMEHeader()
	if err != nil {
		return raw
	}

	var kept []string
	for key := range mimeHeader {
		if !transportHeaders[textproto.CanonicalMIMEHeaderKey(key)] {
			kept = append(kept, key)
		}
	}
	sort.Strings(kept)

	var buf bytes.Buffer
	for _, key := range kept {
		for _, val := range mimeHeader[key] {
			fmt.Fprintf(&buf, "%s: %s\n", key, val)
		}
	}
	buf.WriteString("\n") // canonical header/body separator
	buf.Write(body)
	return buf.Bytes()
}

func sha256Hex(data []byte) string {
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

func normalizedRawMIMEHash(raw []byte, compression string) (string, error) {
	raw, err := decodeRawMIME(raw, compression)
	if err != nil {
		return "", err
	}
	return sha256Hex(normalizeRawMIME(raw)), nil
}

func decodeRawMIME(raw []byte, compression string) ([]byte, error) {
	if compression == "zlib" {
		r, err := zlib.NewReader(bytes.NewReader(raw))
		if err != nil {
			return nil, fmt.Errorf("open zlib raw MIME: %w", err)
		}
		decompressed, readErr := io.ReadAll(r)
		closeErr := r.Close()
		if readErr != nil {
			return nil, fmt.Errorf("decompress raw MIME: %w", readErr)
		}
		if closeErr != nil {
			return nil, fmt.Errorf("close zlib raw MIME: %w", closeErr)
		}
		raw = decompressed
	}
	return raw, nil
}

type duplicateRawMIMEInfo struct {
	normalizedHash  string
	rfc822MessageID string
	// hasApplePlaceholder selects the rows whose groups need appleParts.
	// Fingerprints are kept only for those groups to bound scan memory.
	hasApplePlaceholder bool
	appleParts          []msgmime.PartFingerprint
	// messageIDChecked is true whenever raw MIME exists. An empty ID means
	// the raw message could not confirm the stored value.
	messageIDChecked bool
}

func (e *Engine) inspectDuplicateRawMIME(
	ctx context.Context,
	messageIDs []int64,
) (map[int64]duplicateRawMIMEInfo, error) {
	infoByID := make(map[int64]duplicateRawMIMEInfo, len(messageIDs))
	err := e.store.StreamMessageRawContext(
		ctx,
		messageIDs,
		func(messageID int64, rawData []byte, compression string) {
			info := duplicateRawMIMEInfo{messageIDChecked: true}
			raw, decodeErr := decodeRawMIME(rawData, compression)
			if decodeErr != nil {
				infoByID[messageID] = info
				e.logger.Warn("dedup: raw MIME fingerprint failed",
					"message_id", messageID, "err", decodeErr)
				return
			}
			info.normalizedHash = sha256Hex(normalizeRawMIME(raw))
			parsed, parts, _ := msgmime.ParseWithRecoveryAndPartFingerprints(raw, "")
			if parsed != nil {
				info.rfc822MessageID = msgmime.NormalizeMessageID(parsed.MessageID)
			}
			info.hasApplePlaceholder = applePlaceholderCount(parts) > 0
			infoByID[messageID] = info
		},
	)
	if err != nil {
		return nil, err
	}
	return infoByID, nil
}

// fingerprintApplePlaceholderGroups records MIME part fingerprints for every
// raw copy in Message-ID groups where some copy has an Apple Mail placeholder.
func (e *Engine) fingerprintApplePlaceholderGroups(ctx context.Context, data scanData) error {
	var ids []int64
	for _, rows := range data.messages {
		if !slices.ContainsFunc(rows, func(row store.DuplicateMessageRow) bool {
			return data.rawMIME[row.ID].hasApplePlaceholder
		}) {
			continue
		}
		for _, row := range rows {
			if row.HasRawMIME {
				ids = append(ids, row.ID)
			}
		}
	}
	if len(ids) == 0 {
		return nil
	}
	slices.Sort(ids)
	return e.store.StreamMessageRawContext(ctx, ids, func(messageID int64, rawData []byte, compression string) {
		raw, err := decodeRawMIME(rawData, compression)
		if err != nil {
			e.logger.Warn("dedup: raw MIME part fingerprint failed",
				"message_id", messageID, "err", err)
			return
		}
		_, parts, _ := msgmime.ParseWithRecoveryAndPartFingerprints(raw, "")
		info := data.rawMIME[messageID]
		info.appleParts = parts
		data.rawMIME[messageID] = info
	})
}

func applePlaceholderCount(parts []msgmime.PartFingerprint) int {
	count := 0
	for _, part := range parts {
		if part.HasAppleContentLength {
			count++
		}
	}
	return count
}

func eligibleCopies(group *DuplicateGroup) []int {
	candidates := allIndexes(len(group.Messages))
	var currentIndexes []int
	for _, i := range candidates {
		if !group.Messages[i].ArchiveOnly {
			currentIndexes = append(currentIndexes, i)
		}
	}
	if len(currentIndexes) > 0 {
		candidates = currentIndexes
	}
	var sentIdxs []int
	for _, i := range candidates {
		if group.Messages[i].IsSentCopy() {
			sentIdxs = append(sentIdxs, i)
		}
	}
	if len(sentIdxs) > 0 {
		candidates = sentIdxs
	}

	return candidates
}

// selectSurvivor picks the best message to keep in a duplicate group.
func (e *Engine) selectSurvivor(group *DuplicateGroup) {
	if len(group.Messages) <= 1 {
		group.Survivor = 0
		return
	}

	candidates, matchingPayload := e.survivorCandidates(group)
	useConversation := slices.ContainsFunc(candidates, func(i int) bool { return group.Messages[i].conversation.count > 1 })
	group.Survivor = candidates[0]
	for _, i := range candidates[1:] {
		if isBetter(group.Messages[i], group.Messages[group.Survivor], matchingPayload, useConversation) {
			group.Survivor = i
		}
	}
}

// survivorCandidates keeps every copy tied at the conversation rule.
func (e *Engine) survivorCandidates(group *DuplicateGroup) ([]int, bool) {
	priorityMap := make(map[string]int)
	for i, st := range e.config.SourcePreference {
		priorityMap[st] = i
	}

	candidates := eligibleCopies(group)

	// Restored MIME may differ only at placeholder positions. Gate the entire
	// group so unrelated same-ID collisions retain the deterministic fallback
	// and pairwise comparisons cannot introduce ordering cycles. Only copies
	// of the preferred source can survive, so only they must match. Content-hash
	// groups carry no part fingerprints, so the gate stays off for them.
	preferred := preferredSourceCandidates(group.Messages, candidates, priorityMap)
	useAppleCompleteness := appleCopiesMatch(group.Messages, preferred)

	// Pairwise content checks can create a comparison cycle in mixed-hash
	// groups. Enable completeness as one group-wide ordering tier instead.
	contentHash := group.Messages[candidates[0]].normalizedHash
	usePayloadCompleteness := contentHash != ""
	for _, i := range candidates[1:] {
		if group.Messages[i].normalizedHash != contentHash {
			usePayloadCompleteness = false
			break
		}
	}

	best := preferred[:1]
	for _, i := range preferred[1:] {
		better, decided := copyPreference(group.Messages[i], group.Messages[best[0]], usePayloadCompleteness, useAppleCompleteness)
		if better {
			best = best[:0]
		}
		if better || !decided {
			best = append(best, i)
		}
	}
	return best, usePayloadCompleteness
}

func preferredSourceCandidates(
	messages []DuplicateMessage, candidates []int, priorityMap map[string]int,
) []int {
	best := sourcePriority(messages[candidates[0]].SourceType, priorityMap)
	for _, i := range candidates[1:] {
		best = min(best, sourcePriority(messages[i].SourceType, priorityMap))
	}
	var preferred []int
	for _, i := range candidates {
		if sourcePriority(messages[i].SourceType, priorityMap) == best {
			preferred = append(preferred, i)
		}
	}
	return preferred
}

func appleCopiesMatch(messages []DuplicateMessage, candidates []int) bool {
	first := messages[candidates[0]].appleParts
	if len(first) == 0 {
		return false
	}
	placeholderAt := make([]bool, len(first))
	for _, i := range candidates {
		m := messages[i]
		if len(m.appleParts) != len(first) {
			return false
		}
		for p, part := range m.appleParts {
			if part.PartID != first[p].PartID || part.PreambleHash != first[p].PreambleHash ||
				part.EpilogueHash != first[p].EpilogueHash {
				return false
			}
			placeholderAt[p] = placeholderAt[p] || part.HasAppleContentLength
		}
	}
	for p, placeholder := range placeholderAt {
		var restored *msgmime.PartFingerprint
		for _, i := range candidates {
			part := &messages[i].appleParts[p]
			if placeholder {
				if part.RestorableHeaderHash != first[p].RestorableHeaderHash {
					return false
				}
				// Multiple restored copies must agree on what was restored.
				if !part.HasAppleContentLength {
					if restored != nil && (part.HeaderHash != restored.HeaderHash || part.ContentHash != restored.ContentHash) {
						return false
					}
					restored = part
				}
			} else if part.HeaderHash != first[p].HeaderHash || part.ContentHash != first[p].ContentHash {
				return false
			}
		}
	}
	return true
}

func allIndexes(n int) []int {
	out := make([]int, n)
	for i := range out {
		out[i] = i
	}
	return out
}

func copyPreference(candidate, current DuplicateMessage, usePayloadCompleteness, useAppleCompleteness bool) (bool, bool) {
	if candidate.HasRawMIME != current.HasRawMIME {
		return candidate.HasRawMIME, true
	}
	if useAppleCompleteness {
		candPlaceholders := applePlaceholderCount(candidate.appleParts)
		currPlaceholders := applePlaceholderCount(current.appleParts)
		if candPlaceholders != currPlaceholders {
			return candPlaceholders < currPlaceholders, true
		}
	}
	if usePayloadCompleteness {
		return payloadCompletenessPreference(candidate, current)
	}
	return false, false
}

func isBetter(candidate, current DuplicateMessage, usePayloadCompleteness, useConversation bool) bool {
	a, b := candidate.conversation, current.conversation
	if useConversation && candidate.conversationID != current.conversationID {
		if !a.newest.Equal(b.newest) {
			return a.newest.After(b.newest)
		}
		if a.pinned != b.pinned {
			return a.pinned
		}
		if !a.newestPinned.Equal(b.newestPinned) {
			return a.newestPinned.After(b.newestPinned)
		}
		if a.count != b.count {
			return a.count > b.count
		}
		return candidate.conversationID < current.conversationID
	}
	if usePayloadCompleteness && candidate.PayloadBytes != current.PayloadBytes {
		return candidate.PayloadBytes > current.PayloadBytes
	}
	if candidate.MetadataQuality != current.MetadataQuality {
		return candidate.MetadataQuality > current.MetadataQuality
	}
	if candidate.LabelCount != current.LabelCount {
		return candidate.LabelCount > current.LabelCount
	}
	if better, decided := archivedAtPreference(candidate, current); decided {
		return better
	}
	return candidate.ID < current.ID
}

func payloadCompletenessPreference(candidate, current DuplicateMessage) (bool, bool) {
	if candidate.AttachmentCount != current.AttachmentCount {
		return candidate.AttachmentCount > current.AttachmentCount, true
	}
	if candidate.HasAttachments != current.HasAttachments {
		return candidate.HasAttachments, true
	}
	return false, false
}

func archivedAtPreference(candidate, current DuplicateMessage) (bool, bool) {
	if candidate.ArchivedAt.IsZero() || current.ArchivedAt.IsZero() ||
		candidate.ArchivedAt.Equal(current.ArchivedAt) {
		return false, false
	}
	return candidate.ArchivedAt.Before(current.ArchivedAt), true
}

func hasEquivalentContent(left, right DuplicateMessage) bool {
	return left.normalizedHash != "" && left.normalizedHash == right.normalizedHash
}

func sourcePriority(sourceType string, priorityMap map[string]int) int {
	if p, ok := priorityMap[sourceType]; ok {
		return p
	}
	return len(priorityMap)
}

func remoteDeletionTargets(ctx context.Context, report *Report) (map[remoteKey][]string, error) {
	bySource := make(map[remoteKey][]string)
	for _, group := range report.Groups {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		survivor := group.Messages[group.Survivor]
		if survivor.ArchiveOnly {
			continue
		}
		for i, message := range group.Messages {
			if i == group.Survivor || message.ArchiveOnly ||
				!remoteSourceTypes[message.SourceType] || message.SourceID != survivor.SourceID {
				continue
			}
			if !hasEquivalentContent(message, survivor) {
				continue
			}
			switch {
			case message.SourceID <= 0:
				return nil, fmt.Errorf("message %d selected for remote deletion has no source ID", message.ID)
			case strings.TrimSpace(message.SourceType) == "":
				return nil, fmt.Errorf("message %d selected for remote deletion has no source type", message.ID)
			case strings.TrimSpace(message.SourceIdentifier) == "":
				return nil, fmt.Errorf("message %d selected for remote deletion has no source identifier", message.ID)
			case strings.TrimSpace(message.SourceMessageID) == "":
				return nil, fmt.Errorf("message %d selected for remote deletion has no source message ID", message.ID)
			}
			key := remoteKey{
				Account: message.SourceIdentifier, SourceType: message.SourceType, SourceID: message.SourceID,
			}
			bySource[key] = append(bySource[key], message.SourceMessageID)
		}
	}
	return bySource, nil
}

// PlannedRemoteDeletionTargets returns the canonical remote target set derived
// from a scan report. Callers can bind confirmation to this exact destructive
// plan without exposing normalized MIME hashes outside the dedup package.
func PlannedRemoteDeletionTargets(
	ctx context.Context, report *Report,
) ([]RemoteDeletionTarget, error) {
	bySource, err := remoteDeletionTargets(ctx, report)
	if err != nil {
		return nil, err
	}

	var targets []RemoteDeletionTarget
	for _, key := range sortedRemoteKeys(bySource) {
		for _, sourceMessageID := range dedupStrings(bySource[key]) {
			targets = append(targets, RemoteDeletionTarget{
				SourceID:         key.SourceID,
				SourceType:       key.SourceType,
				SourceIdentifier: key.Account,
				SourceMessageID:  sourceMessageID,
			})
		}
	}
	return targets, nil
}

// ErrPlanChangedAfterRFC822Backfill means the actionable deduplication plan
// no longer matches the plan the user confirmed.
var ErrPlanChangedAfterRFC822Backfill = errors.New(
	"deduplication plan changed after RFC822 Message-ID derivation",
)

type actionableGroup struct {
	SurvivorID int64
	LoserIDs   []int64
}

type actionablePlan struct {
	Groups        []actionableGroup
	RemoteTargets []RemoteDeletionTarget
}

func (e *Engine) canonicalActionablePlan(
	ctx context.Context, report *Report,
) (actionablePlan, error) {
	if report == nil {
		return actionablePlan{}, errors.New("dedup report is nil")
	}

	plan := actionablePlan{Groups: make([]actionableGroup, 0, len(report.Groups))}
	for _, group := range report.Groups {
		if group.Survivor < 0 || group.Survivor >= len(group.Messages) {
			return actionablePlan{}, fmt.Errorf(
				"duplicate group %q has invalid survivor index %d",
				group.Key, group.Survivor,
			)
		}
		canonical := actionableGroup{
			SurvivorID: group.Messages[group.Survivor].ID,
			LoserIDs:   make([]int64, 0, len(group.Messages)-1),
		}
		for i, message := range group.Messages {
			if i != group.Survivor {
				canonical.LoserIDs = append(canonical.LoserIDs, message.ID)
			}
		}
		slices.Sort(canonical.LoserIDs)
		plan.Groups = append(plan.Groups, canonical)
	}
	sort.Slice(plan.Groups, func(i, j int) bool {
		left, right := plan.Groups[i], plan.Groups[j]
		if left.SurvivorID != right.SurvivorID {
			return left.SurvivorID < right.SurvivorID
		}
		return slices.Compare(left.LoserIDs, right.LoserIDs) < 0
	})

	if e.config.DeleteDupsFromSourceServer {
		var err error
		plan.RemoteTargets, err = PlannedRemoteDeletionTargets(ctx, report)
		if err != nil {
			return actionablePlan{}, err
		}
		sort.Slice(plan.RemoteTargets, func(i, j int) bool {
			left, right := plan.RemoteTargets[i], plan.RemoteTargets[j]
			if left.SourceID != right.SourceID {
				return left.SourceID < right.SourceID
			}
			if left.SourceType != right.SourceType {
				return left.SourceType < right.SourceType
			}
			if left.SourceIdentifier != right.SourceIdentifier {
				return left.SourceIdentifier < right.SourceIdentifier
			}
			return left.SourceMessageID < right.SourceMessageID
		})
	}
	return plan, nil
}

func actionablePlansEqual(left, right actionablePlan) bool {
	if !slices.Equal(left.RemoteTargets, right.RemoteTargets) {
		return false
	}
	return slices.EqualFunc(left.Groups, right.Groups, func(a, b actionableGroup) bool {
		return a.SurvivorID == b.SurvivorID &&
			slices.Equal(a.LoserIDs, b.LoserIDs)
	})
}

// Execute merges every duplicate group: unions labels onto the
// survivor, soft-deletes the pruned duplicates, and — when
// DeleteDupsFromSourceServer is enabled AND a pruned copy shares a
// source_id and normalized raw MIME hash with its survivor — writes a
// deletion manifest.
func (e *Engine) Execute(
	ctx context.Context, report *Report, batchID string,
) (*ExecutionSummary, error) {
	summary := &ExecutionSummary{BatchID: batchID}

	started := time.Now()
	e.logger.Info("dedup execute start",
		"batch", batchID,
		"account", e.config.Account,
		"groups", report.DuplicateGroups,
		"messages_to_prune", report.DuplicateMessages,
		"stage_remote_deletion", e.config.DeleteDupsFromSourceServer,
	)

	report, err := e.applyConfirmedRFC822Backfill(ctx, report, summary)
	if err != nil {
		return summary, err
	}
	// Extraction can add historical content after the user reviewed this plan.
	current := *report
	current.Groups, err = e.groupsPreservingHistory(ctx, report.Groups)
	if err != nil {
		return summary, err
	}
	report = &current

	remoteByKey := make(map[remoteKey][]string)
	if e.config.DeleteDupsFromSourceServer {
		remoteByKey, err = remoteDeletionTargets(ctx, report)
		if err != nil {
			return summary, err
		}
	}

	if err := e.mergeGroups(ctx, report, batchID, summary); err != nil {
		return summary, err
	}

	if e.config.DeleteDupsFromSourceServer && len(remoteByKey) > 0 {
		staged, err := e.stageDeletionManifests(batchID, remoteByKey)
		if err != nil {
			return summary, err
		}
		summary.StagedManifests = staged
	}

	e.logger.Info("dedup execute done",
		"batch", batchID,
		"groups_merged", summary.GroupsMerged,
		"messages_removed", summary.MessagesRemoved,
		"labels_transferred", summary.LabelsTransferred,
		"raw_mime_backfilled", summary.RawMIMEBackfilled,
		"staged_manifests", len(summary.StagedManifests),
		"duration_ms", time.Since(started).Milliseconds(),
	)
	return summary, nil
}

func (e *Engine) applyConfirmedRFC822Backfill(
	ctx context.Context, report *Report, summary *ExecutionSummary,
) (*Report, error) {
	backfilled, err := e.store.ApplyRFC822IDBackfill(
		ctx,
		e.config.AccountSourceIDs,
		report.rfc822Backfill,
		func(done, total int64) {
			e.logger.Info("RFC822 Message-ID derivation progress",
				"done", done, "total", total)
		},
	)
	if err != nil {
		return report, fmt.Errorf("apply RFC822 ID backfill plan: %w", err)
	}
	summary.RFC822IDsBackfilled = backfilled
	if report.rfc822Backfill.Ready == 0 {
		return report, nil
	}

	refreshed, err := e.Scan(ctx)
	if err != nil {
		return report, fmt.Errorf("rescan after RFC822 ID backfill: %w", err)
	}
	confirmedPlan, err := e.canonicalActionablePlan(ctx, report)
	if err != nil {
		return report, fmt.Errorf("canonicalize confirmed deduplication plan: %w", err)
	}
	refreshedPlan, err := e.canonicalActionablePlan(ctx, refreshed)
	if err != nil {
		return report, fmt.Errorf("canonicalize refreshed deduplication plan: %w", err)
	}
	if !actionablePlansEqual(confirmedPlan, refreshedPlan) {
		return report, planChangedAfterBackfillError(backfilled)
	}
	return refreshed, nil
}

func planChangedAfterBackfillError(backfilled int64) error {
	derivationNoun, derivationVerb := "derivations", "were"
	if backfilled == 1 {
		derivationNoun, derivationVerb = "derivation", "was"
	}
	return fmt.Errorf(
		"%w: %d RFC822 Message-ID %s %s committed; "+
			"no duplicate messages were hidden and no dedup batch was created; "+
			"rerun deduplicate to review the updated plan",
		ErrPlanChangedAfterRFC822Backfill,
		backfilled,
		derivationNoun,
		derivationVerb,
	)
}

func (e *Engine) groupsPreservingHistory(ctx context.Context, groups []DuplicateGroup) ([]DuplicateGroup, error) {
	preserved := make([]DuplicateGroup, 0, len(groups))
	for _, group := range groups {
		duplicates := make([]int64, 0, len(group.Messages)-1)
		hasHistory := false
		for i, message := range group.Messages {
			if i != group.Survivor {
				duplicates = append(duplicates, message.ID)
				hasHistory = hasHistory || message.ArchiveOnly
			}
		}
		if !hasHistory {
			preserved = append(preserved, group)
			continue
		}
		keep, err := e.store.DuplicateMergePreservesHistoryContext(ctx, group.Messages[group.Survivor].ID, duplicates)
		if err != nil {
			return nil, fmt.Errorf("check duplicate group %s history: %w", group.Key, err)
		}
		if keep {
			preserved = append(preserved, group)
		}
	}
	return preserved, nil
}

func (e *Engine) mergeGroups(
	ctx context.Context, report *Report, batchID string, summary *ExecutionSummary,
) error {
	for i, group := range report.Groups {
		if err := ctx.Err(); err != nil {
			return err
		}
		survivorID := group.Messages[group.Survivor].ID
		duplicateIDs := make([]int64, 0, len(group.Messages)-1)
		for j, message := range group.Messages {
			if j != group.Survivor {
				duplicateIDs = append(duplicateIDs, message.ID)
			}
		}
		result, err := e.store.MergeDuplicates(ctx, survivorID, duplicateIDs, batchID)
		if err != nil {
			return fmt.Errorf("merge group %d (%s): %w", i, group.Key, err)
		}
		summary.GroupsMerged++
		summary.MessagesRemoved += len(duplicateIDs)
		summary.LabelsTransferred += result.LabelsTransferred
		summary.RawMIMEBackfilled += result.RawMIMEBackfilled
	}
	return nil
}

func (e *Engine) stageDeletionManifests(
	batchID string,
	byKey map[remoteKey][]string,
) ([]StagedManifest, error) {
	if e.config.DeletionsDir == "" {
		return nil, errors.New("deletions dir not configured but " +
			"DeleteDupsFromSourceServer is true",
		)
	}

	mgr, err := deletion.NewManager(e.config.DeletionsDir)
	if err != nil {
		return nil, fmt.Errorf("open deletion manager: %w", err)
	}

	keys := sortedRemoteKeys(byKey)

	// Single-type accounts keep the original manifest ID (no source-type
	// suffix) so existing consumers — and test fixtures — don't see a
	// rename. Only accounts contributing duplicates from more than one
	// source type need disambiguation.
	typesPerAccount := make(map[string]int)
	for k := range byKey {
		typesPerAccount[k.Account]++
	}

	var staged []StagedManifest
	for _, k := range keys {
		ids := dedupStrings(byKey[k])
		if len(ids) == 0 {
			continue
		}

		description := fmt.Sprintf("Dedup pruned duplicates (%s)", batchID)
		manifest := deletion.NewManifestForSource(description, ids, deletion.SourceReference{
			ID: k.SourceID, Type: k.SourceType, Identifier: k.Account,
		})
		if typesPerAccount[k.Account] > 1 {
			manifest.ID = manifestIDFor(batchID, fmt.Sprintf("%s-%s-%d", k.Account, k.SourceType, k.SourceID))
		} else {
			manifest.ID = manifestIDFor(batchID, k.Account)
		}
		manifest.CreatedBy = "dedup"
		manifest.Filters.Account = k.Account

		path := filepath.Join(
			mgr.PendingDir(), manifest.ID+".json",
		)
		if err := manifest.Save(path); err != nil {
			return staged, fmt.Errorf(
				"save manifest for %s: %w", k.Account, err,
			)
		}
		staged = append(staged, StagedManifest{
			Account:      k.Account,
			SourceType:   k.SourceType,
			ManifestID:   manifest.ID,
			MessageCount: len(ids),
		})
	}
	return staged, nil
}

func sortedRemoteKeys(byKey map[remoteKey][]string) []remoteKey {
	keys := make([]remoteKey, 0, len(byKey))
	for key := range byKey {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].Account != keys[j].Account {
			return keys[i].Account < keys[j].Account
		}
		if keys[i].SourceType != keys[j].SourceType {
			return keys[i].SourceType < keys[j].SourceType
		}
		return keys[i].SourceID < keys[j].SourceID
	})
	return keys
}

func manifestIDFor(batchID, account string) string {
	return fmt.Sprintf("%s-%s", batchID, SanitizeFilenameComponent(account))
}

// SanitizeFilenameComponent strips or replaces characters that are unsafe
// for use in filenames, ensuring the result contains only alphanumeric,
// hyphens, and underscores (with @ and . replaced by hyphens).
func SanitizeFilenameComponent(a string) string {
	var b strings.Builder
	for _, r := range a {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') ||
			(r >= '0' && r <= '9') || r == '-' || r == '_':
			b.WriteRune(r)
		case r == '@' || r == '.':
			b.WriteRune('-')
		}
	}
	s := b.String()
	if s == "" {
		s = "account"
	}
	if len(s) > 40 {
		sum := sha256.Sum256([]byte(a))
		s = s[:31] + "-" + hex.EncodeToString(sum[:4])
	}
	return s
}

func dedupStrings(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

// Undo restores every message with the given batch ID and cancels any
// pending deletion manifests that dedup created for that batch.
//
// Manifest cancellation is best-effort: if cancelling one manifest
// fails, the remaining manifests are still attempted, and any errors
// are joined into a single returned error alongside the restored row
// count and the list of manifests already in progress.
func (e *Engine) Undo(ctx context.Context, batchID string) (int64, []string, error) {
	started := time.Now()
	e.logger.Info("dedup undo start", "batch", batchID)

	restored, err := e.store.UndoDedup(ctx, batchID)
	if err != nil {
		e.logger.Warn("dedup undo failed",
			"batch", batchID,
			"duration_ms", time.Since(started).Milliseconds(),
			"error", err.Error(),
		)
		return 0, nil, err
	}

	if e.config.DeletionsDir == "" {
		e.logger.Info("dedup undo done",
			"batch", batchID,
			"restored", restored,
			"manifests_cancelled", 0,
			"manifests_still_running", 0,
			"duration_ms", time.Since(started).Milliseconds(),
		)
		return restored, nil, nil
	}

	mgr, err := deletion.NewManager(e.config.DeletionsDir)
	if err != nil {
		return restored, nil, fmt.Errorf("open deletion manager: %w", err)
	}
	pending, err := mgr.ListPending()
	if err != nil {
		return restored, nil, fmt.Errorf("list pending: %w", err)
	}
	inProgress, err := mgr.ListInProgress()
	if err != nil {
		return restored, nil, fmt.Errorf("list in-progress: %w", err)
	}

	var stillExecuting []string
	var cancelErrs []error
	cancelled := 0
	prefix := batchID + "-"
	for _, m := range pending {
		if !strings.HasPrefix(m.ID, prefix) {
			continue
		}
		if err := mgr.CancelManifest(m.ID); err != nil {
			cancelErrs = append(cancelErrs, fmt.Errorf(
				"cancel manifest %s: %w", m.ID, err,
			))
			continue
		}
		cancelled++
	}
	for _, m := range inProgress {
		if !strings.HasPrefix(m.ID, prefix) {
			continue
		}
		stillExecuting = append(stillExecuting, m.ID)
	}
	e.logger.Info("dedup undo done",
		"batch", batchID,
		"restored", restored,
		"manifests_cancelled", cancelled,
		"manifests_still_running", len(stillExecuting),
		"cancel_errors", len(cancelErrs),
		"duration_ms", time.Since(started).Milliseconds(),
	)
	if len(cancelErrs) > 0 {
		return restored, stillExecuting, errors.Join(cancelErrs...)
	}
	return restored, stillExecuting, nil
}

// FormatReport renders a human-readable report of the scan results.
func (e *Engine) FormatReport(r *Report) string {
	var sb strings.Builder
	sb.WriteString("\n=== Deduplication Report ===\n\n")
	formatBackfillStatus(&sb, r)
	if r.DuplicateGroups == 0 {
		sb.WriteString("No duplicates found.\n")
		return sb.String()
	}
	formatDuplicateSummary(&sb, r)
	formatSourcePairBreakdown(&sb, r.BySourcePair)
	if sentGroups := countSentGroups(r.Groups); sentGroups > 0 {
		fmt.Fprintf(&sb,
			"\nSent-copy groups detected: %d "+
				"(survivor forced to a sent copy)\n",
			sentGroups)
	}
	formatSampleGroups(&sb, r.SampleGroups)
	return sb.String()
}

func formatBackfillStatus(sb *strings.Builder, report *Report) {
	wroteStatus := false
	if report.BackfillCandidates > 0 {
		verb := "were"
		if report.BackfillCandidates == 1 {
			verb = "was"
		}
		fmt.Fprintf(sb,
			"%d message%s with missing RFC822 Message-ID %s inspected.\n",
			report.BackfillCandidates, pluralSuffix(report.BackfillCandidates), verb)
		wroteStatus = true
	}
	if pending := report.PendingRFC822IDBackfill(); pending > 0 {
		verb := "are"
		if pending == 1 {
			verb = "is"
		}
		fmt.Fprintf(sb,
			"%d RFC822 Message-ID value%s %s ready to be derived from stored MIME after confirmation.\n",
			pending, pluralSuffix(pending), verb)
		wroteStatus = true
	}
	if report.BackfillFailed > 0 {
		fmt.Fprintf(sb,
			"%d message%s could not provide a usable Message-ID and will be skipped.\n",
			report.BackfillFailed, pluralSuffix(report.BackfillFailed))
		wroteStatus = true
	}
	if wroteStatus {
		fmt.Fprintln(sb)
	}
}

func formatDuplicateSummary(sb *strings.Builder, report *Report) {
	fmt.Fprintf(sb, "Duplicate groups found: %d\n", report.DuplicateGroups)
	fmt.Fprintf(sb, "Messages to prune:      %d\n", report.DuplicateMessages)
	if report.ContentHashGroups > 0 {
		fmt.Fprintf(sb, "Content-hash groups:   %d\n", report.ContentHashGroups)
	}
	if report.SkippedDecompressionErrors > 0 {
		fmt.Fprintf(sb,
			"Skipped (decompression error): %d "+
				"(see log for per-message details)\n",
			report.SkippedDecompressionErrors)
	}
}

func formatSourcePairBreakdown(sb *strings.Builder, bySourcePair map[string]int) {
	if len(bySourcePair) == 0 {
		return
	}
	sb.WriteString("\nBreakdown by source pair:\n")
	pairs := make([]string, 0, len(bySourcePair))
	for pair := range bySourcePair {
		pairs = append(pairs, pair)
	}
	sort.Strings(pairs)
	for _, pair := range pairs {
		fmt.Fprintf(sb, "  %-20s %d groups\n", pair, bySourcePair[pair])
	}
}

func countSentGroups(groups []DuplicateGroup) int {
	count := 0
	for _, group := range groups {
		for _, message := range group.Messages {
			if message.IsSentCopy() {
				count++
				break
			}
		}
	}
	return count
}

func formatSampleGroups(sb *strings.Builder, groups []DuplicateGroup) {
	if len(groups) == 0 {
		return
	}
	sb.WriteString("\nSample duplicate groups:\n")
	for i, group := range groups {
		label := group.Key
		if group.KeyType != "" && group.KeyType != "message-id" {
			label = fmt.Sprintf("%s (%s)", group.Key, group.KeyType)
		}
		fmt.Fprintf(sb, "\n  Group %d: %s\n", i+1, label)
		for j, message := range group.Messages {
			marker := "  "
			if j == group.Survivor {
				marker = "* "
			}
			sent := ""
			if message.IsSentCopy() {
				sent = " [sent]"
			}
			fmt.Fprintf(sb,
				"    %s[%s:%s]%s %s (labels: %d, raw: %v)\n",
				marker, message.SourceType, message.SourceIdentifier,
				sent, message.Subject, message.LabelCount, message.HasRawMIME)
		}
	}
}

func pluralSuffix(count int64) string {
	if count == 1 {
		return ""
	}
	return "s"
}

// FormatMethodology returns a detailed explanation of how dedup works.
func (e *Engine) FormatMethodology() string {
	var sb strings.Builder
	sb.WriteString("\n=== Deduplication Methodology ===\n\n")

	e.formatScopeMethodology(&sb)

	e.formatDetectionMethodology(&sb)
	e.formatSurvivorMethodology(&sb)

	e.formatSentMethodology(&sb)
	formatMergeMethodology(&sb)

	return sb.String()
}

func (e *Engine) formatScopeMethodology(sb *strings.Builder) {
	sb.WriteString("Scope:\n")
	switch {
	case e.config.ScopeIsCollection && len(e.config.AccountSourceIDs) > 1:
		fmt.Fprintf(sb,
			"  Scoped to collection: %s (%d account(s)). "+
				"Cross-account dedup\n"+
				"  is enabled within this collection.\n",
			e.config.Account, len(e.config.AccountSourceIDs))
	case e.config.ScopeIsCollection:
		fmt.Fprintf(sb,
			"  Scoped to collection: %s (1 account). Source "+
				"boundaries are\n  never crossed (collection has "+
				"only one member).\n",
			e.config.Account)
	case e.config.Account != "":
		fmt.Fprintf(sb,
			"  Scoped to account: %s. Source boundaries are "+
				"never crossed.\n",
			e.config.Account)
	case len(e.config.AccountSourceIDs) > 0:
		fmt.Fprintf(sb,
			"  Scoped to %d source(s). Source boundaries are "+
				"never crossed.\n",
			len(e.config.AccountSourceIDs))
	default:
		sb.WriteString(
			"  No scope specified — only messages that appear twice in the\n" +
				"  SAME account are eligible. To compare across accounts, group\n" +
				"  them in a collection and rerun with --collection <name>.\n",
		)
	}
	sb.WriteString("\n")
}

func (e *Engine) formatDetectionMethodology(sb *strings.Builder) {
	sb.WriteString("Detection:\n")
	sb.WriteString("  Message-ID is primary; content-hash is a supplementary fallback.\n")
	sb.WriteString("  Messages are grouped by the RFC822 Message-ID header.\n")
	sb.WriteString("  Derivable Message-IDs missing from stored metadata are planned during the scan\n")
	sb.WriteString("  and applied only after confirmation; dedup rescans and stops if the plan changes.")
	if !e.config.ContentHashFallback {
		sb.WriteString(" Messages still without an ID are ignored.\n\n")
		return
	}
	sb.WriteString(" Every remaining message with stored MIME is then compared via\n")
	sb.WriteString("  a normalized raw-MIME hash that strips transport headers such as\n")
	sb.WriteString("  Received, Delivered-To, X-Gmail-Labels, and DKIM/ARC traces.\n")
	sb.WriteString("  The hash is byte-sensitive below the header boundary, so two\n")
	sb.WriteString("  messages whose bodies differ only in line-ending style (CRLF vs LF)\n")
	sb.WriteString("  will not match via content-hash.\n\n")
}

func (e *Engine) formatSurvivorMethodology(sb *strings.Builder) {
	sb.WriteString("Survivor selection:\n")
	for i, sourceType := range e.config.SourcePreference {
		fmt.Fprintf(sb, "  %d. %s\n", i+1, sourceType)
	}
	sb.WriteString("  Tiebreakers: has raw MIME > for Message-ID groups whose preferred-source copies parse and match " +
		"outside placeholders, fewer X-Apple-Content-Length placeholders > when all eligible copies have matching normalized MIME, " +
		"more attachments > attachment signal > for Message-ID groups with any remaining copy in a conversation with several messages, " +
		"newest message the conversation can keep after earlier rules > newest message only that conversation can keep > " +
		"most messages in the conversation > lower conversation ID > when all eligible copies have matching normalized MIME, larger payload; then metadata quality > more labels > " +
		"earlier archived_at > lower id.\n")
	sb.WriteString("  Metadata quality: one point each for native provider message ID, threading evidence, and Message-ID.\n\n")
}

func (e *Engine) formatSentMethodology(sb *strings.Builder) {
	sb.WriteString("Sent messages:\n")
	if e.config.ScopeIsCollection && len(e.config.AccountSourceIDs) > 1 {
		sb.WriteString(
			"  Collection mode INTENTIONALLY merges messages across the accounts in this\n" +
				"  collection. A message alice sent to bob will have one copy in alice's\n" +
				"  Sent folder and one in bob's Inbox; if both accounts are members of\n" +
				"  this collection, the loser will be hidden locally (reversible via\n" +
				"  --undo). Remote deletion requires matching normalized MIME " +
				"in the same source and will not\n" +
				"  touch a different account's mailbox. Only add accounts to a collection\n" +
				"  when you actually want their copies merged.\n\n",
		)
		return
	}
	sb.WriteString(
		"  Dedup NEVER merges messages across different accounts. A message that\n" +
			"  alice sent to bob is two distinct mailbox copies — one in alice's\n" +
			"  Sent folder and one in bob's Inbox. Both are preserved independently\n" +
			"  because deleting either would alter the other user's archive.\n\n",
	)
}

func formatMergeMethodology(sb *strings.Builder) {
	sb.WriteString("Merge behaviour:\n")
	sb.WriteString("  - Labels from every copy are unioned onto the survivor.\n")
	sb.WriteString("  - Raw MIME is backfilled onto the survivor if it lacks it.\n")
	sb.WriteString("  - Only raw MIME is backfilled; parsed message_bodies are not.\n")
	sb.WriteString("    If a survivor is missing text for display, run\n")
	sb.WriteString("    'msgvault repair-encoding' or 'msgvault build-cache --full-rebuild'.\n")
	sb.WriteString("  - Pruned duplicates are hidden in the msgvault " +
		"database (reversible via --undo).\n")
	sb.WriteString("  - Remote mailboxes (Gmail, IMAP) are NEVER modified by default.\n")
}

func sourcePairKey(msgs []DuplicateMessage) string {
	types := make(map[string]bool)
	for _, m := range msgs {
		types[m.SourceType] = true
	}
	sorted := make([]string, 0, len(types))
	for t := range types {
		sorted = append(sorted, t)
	}
	sort.Strings(sorted)
	return strings.Join(sorted, "+")
}
