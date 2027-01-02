package imap

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"

	imap "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	gomessage "github.com/emersion/go-message"
	gmailapi "go.kenn.io/msgvault/internal/gmail"
	"go.kenn.io/msgvault/internal/mime"
)

var errIMAPRawBodyMissing = errors.New("IMAP fetch result did not include raw body")
var errIMAPFetchResultMissing = fmt.Errorf(
	"IMAP fetch result missing from response: %w", gmailapi.ErrMessageGone)

// errIMAPLabelBodyMissing is the label-fetch counterpart of
// errIMAPRawBodyMissing. The server returned the UID, so the message is still
// in the mailbox and only its headers are missing. That is a fetch failure,
// not the expunge race, and it must not reach gmailapi.ErrMessageGone: a run
// that acknowledged it would drop a live message from an authoritative
// snapshot.
var errIMAPLabelBodyMissing = errors.New("IMAP fetch result did not include message headers")
var errIMAPSkippedAfterChunkFailed = errors.New("IMAP fetch skipped after earlier chunk failure")

// errIMAPOmittedButPresent marks a UID that no FETCH response returned and
// that a UID SEARCH then reported as still in the mailbox. The message is
// there, so this is a fetch failure, and it must not reach
// gmailapi.ErrMessageGone: acknowledging it would drop a live message.
var errIMAPOmittedButPresent = errors.New(
	"IMAP fetch returned no result for a UID the mailbox still reports")

type batchFetchItem struct {
	idx int
	uid imap.UID
}

func newRawBatchResults(messageIDs []string) []gmailapi.RawMessageBatchResult {
	results := make([]gmailapi.RawMessageBatchResult, len(messageIDs))
	for i, id := range messageIDs {
		results[i].ID = id
	}
	return results
}

func rawBatchMessages(results []gmailapi.RawMessageBatchResult) []*gmailapi.RawMessage {
	messages := make([]*gmailapi.RawMessage, len(results))
	for i, result := range results {
		messages[i] = result.Message
	}
	return messages
}

func markRawBatchError(results []gmailapi.RawMessageBatchResult, items []batchFetchItem, err error) {
	for _, item := range items {
		results[item.idx].Err = err
	}
}

func rawBatchFetchOptions() *imap.FetchOptions {
	return &imap.FetchOptions{
		UID:          true,
		Flags:        true,
		InternalDate: true,
		RFC822Size:   true,
		BodySection:  []*imap.FetchItemBodySection{{Peek: true}}, // BODY.PEEK[] to avoid marking \Seen
	}
}

func rawMIMEMessageID(rawMIME []byte) string {
	entity, _ := gomessage.Read(bytes.NewReader(rawMIME))
	if entity == nil {
		return ""
	}
	// Parse the whole field before recovering historical IDs. A successful
	// read of just the first ID can hide a second one.
	msgID := mime.NormalizeMessageID(entity.Header.Get("Message-ID"))
	if msgID == "" {
		msgID = mime.NormalizeLegacyMessageID(entity.Header.Get("Message-ID"))
	}
	return msgID
}

// firstCopy is the first email with a Message-ID that this run met. The hash is
// zero if the run validated that email without fetching it.
type firstCopy struct {
	hash            [32]byte
	sourceMessageID string
}

func normalizeRFC822MessageID(value string) string {
	value = strings.TrimSpace(value)
	if strings.HasPrefix(value, "<") && strings.HasSuffix(value, ">") {
		return value[1 : len(value)-1]
	}
	return value
}

func legacyRFC822MessageIDsMatch(expected, actual string) bool {
	// Normalize the original values: stripping a bracket pair first could
	// turn a nested or whitespace-damaged ID into apparently valid evidence.
	key := mime.LegacyMessageIDMatchKey(expected)
	return key != "" && key == mime.LegacyMessageIDMatchKey(actual)
}

func (c *Client) labelsForMessage(mailbox, rfc822MessageID string) []string {
	labels := []string{mailbox}
	if c.msgIDToLabels == nil || rfc822MessageID == "" {
		return labels
	}

	for _, label := range c.msgIDToLabels[rfc822MessageID] {
		if label != mailbox {
			labels = append(labels, label)
		}
	}
	return labels
}

func (c *Client) applyFetchResults(
	results []gmailapi.RawMessageBatchResult,
	uidToIdx map[imap.UID]int,
	mailbox string,
	chunk []batchFetchItem,
	msgs []*imapclient.FetchMessageBuffer,
	forceFullRaw bool,
) []batchFetchItem {
	seenReturnedUIDs := make(map[imap.UID]bool, len(msgs))
	// Only a message with no Message-ID header needs a durable alias, so the
	// chunk's aliases are read once, and only if one turns up.
	loadAliases := sync.OnceFunc(func() {
		uids := make([]imap.UID, len(chunk))
		for i, item := range chunk {
			uids[i] = item.uid
		}
		c.loadSourceMessageAliases(mailbox, uids)
	})
	// Inspect the whole batch before stubbing its first copy: a different
	// folder may already have seeded this ID.
	ids := make(map[imap.UID]string, len(msgs))
	first := make(map[string]imap.UID, len(msgs))
	for _, msg := range msgs {
		if _, requested := uidToIdx[msg.UID]; !requested || len(msg.BodySection) == 0 {
			continue
		}
		id := rawMIMEMessageID(msg.BodySection[0].Bytes)
		if id == "" {
			continue
		}
		ids[msg.UID] = id
		if uid, ok := first[id]; ok && uid != msg.UID {
			c.recordRepeatedIDLocked(mailbox, id)
		}
		first[id] = msg.UID
	}
	for _, msgBuf := range msgs {
		idx, ok := uidToIdx[msgBuf.UID]
		if !ok {
			continue
		}
		seenReturnedUIDs[msgBuf.UID] = true

		var rawMIME []byte
		if len(msgBuf.BodySection) > 0 {
			rawMIME = msgBuf.BodySection[0].Bytes
		}
		if len(rawMIME) == 0 {
			results[idx].Message = nil
			results[idx].Err = errIMAPRawBodyMissing
			continue
		}

		// Dedup by RFC822 Message-ID when fully enumerated mailboxes overlap.
		// Return a non-nil stub with empty Raw so the caller treats this as a
		// skip, not a fetch error.
		msgID := compositeID(mailbox, msgBuf.UID)
		rfc822MessageID := ids[msgBuf.UID]
		target, forced := c.relocationTargets[msgID]
		if state, observed := c.observedFolderStates[mailbox]; forced &&
			(!observed || c.selectedUIDValidity != state.UIDValidity) {
			results[idx].Message = nil
			results[idx].Err = fmt.Errorf("IMAP relocation candidate %q changed mailbox epoch", msgID)
			continue
		}
		if forced && mime.NormalizeMessageID(rfc822MessageID) != target.RFC822MessageID {
			results[idx].Message = nil
			results[idx].Err = fmt.Errorf("IMAP relocation candidate %q changed RFC822 identity", msgID)
			continue
		}
		canonicalSourceMessageID := ""
		var rawSHA256 [32]byte
		repeated := len(c.repeatedIDs[rfc822MessageID]) > 0
		if rfc822MessageID == "" && c.preferredRawSourceIDs != nil {
			rawSHA256 = sha256.Sum256(rawMIME)
			if mailbox == c.allMailFolder {
				// A canonical-mailbox UID is its own durable identity. Raw
				// matching is only a fallback for copies in secondary mailboxes;
				// using it here would collapse distinct byte-identical messages.
				canonicalSourceMessageID = msgID
				if canonical, exists := c.preferredRawSourceIDs[rawSHA256]; !exists {
					c.preferredRawSourceIDs[rawSHA256] = msgID
				} else if canonical != msgID {
					// An empty value marks a digest shared by distinct canonical
					// messages. Secondary copies cannot safely choose either one.
					c.preferredRawSourceIDs[rawSHA256] = ""
				}
			} else {
				priorState, sameMailboxEpoch := c.priorFolderStates[mailbox]
				if sameMailboxEpoch && priorState.UIDValidity == c.selectedUIDValidity {
					loadAliases()
					canonicalSourceMessageID = c.sourceMessageAliases[msgID]
				}
				if canonicalSourceMessageID == "" {
					canonicalSourceMessageID = c.preferredRawSourceIDs[rawSHA256]
				}
			}
		}
		if forced {
			canonicalSourceMessageID = msgID
		}
		c.recordMembershipLocked(
			mailbox, msgBuf.UID, canonicalSourceMessageID, rfc822MessageID,
			rawSHA256, msgBuf.RFC822Size, msgBuf.Flags)
		if canonicalSourceMessageID != "" && canonicalSourceMessageID != msgID {
			results[idx].Message = &gmailapi.RawMessage{ID: msgID}
			results[idx].Err = nil
			continue
		}
		sharedMessageID := ""
		if !forced && c.seenRFC822IDs != nil && rfc822MessageID != "" {
			copyHash := sha256.Sum256(rawMIME)
			first, seen := c.seenRFC822IDs[rfc822MessageID]
			if !seen || first.hash == ([32]byte{}) {
				c.seenRFC822IDs[rfc822MessageID] = firstCopy{hash: copyHash, sourceMessageID: msgID}
			}
			if forceFullRaw || mailbox == c.allMailFolder || repeated {
				// This copy must reach sync for raw-byte identity proof. Its
				// Message-ID is recorded so ordinary copies in the following
				// batch can still become dedup stubs.
				if c.isSentPlacementMailboxLocked(mailbox) {
					c.seenTrustedRFC822IDs[rfc822MessageID] = true
				}
			} else if seen {
				// A duplicate copy in Sent placement still gets its full
				// raw — once per identity per run — because that copy may
				// be the one that must refresh a stale archived snapshot;
				// an untrusted mirror fetched first must not consume the
				// only trusted refresh opportunity. Drafts-placement and
				// further duplicates keep stubbing: a resurrected stale
				// draft must not overwrite an already-fresh snapshot, and
				// one row plus the preferred source-key behavior are
				// preserved.
				if !c.isSentPlacementMailboxLocked(mailbox) ||
					c.seenTrustedRFC822IDs[rfc822MessageID] {
					folders, known := c.repeatedIDs[rfc822MessageID]
					legacySpelling := known && folders == nil // the archive cannot be searched for this ID
					if first.hash == copyHash {
						if c.copyOf == nil {
							c.copyOf = make(map[string]string)
						}
						c.copyOf[msgID] = first.sourceMessageID
					}
					if first.hash == copyHash || legacySpelling {
						results[idx].Message = &gmailapi.RawMessage{ID: msgID}
						results[idx].Err = nil
						continue
					}
					// The sender chooses the Message-ID, so this can be a
					// different email. Sync compares it with the archive.
					sharedMessageID = rfc822MessageID
				} else {
					c.seenTrustedRFC822IDs[rfc822MessageID] = true
				}
			} else if c.isSentPlacementMailboxLocked(mailbox) {
				c.seenTrustedRFC822IDs[rfc822MessageID] = true
			}
		}

		// Merge labels from other mailboxes via the label map built during
		// listing. The map keys on RFC822 Message-ID and maps to the other
		// mailbox names the message appears in. Skip the current mailbox to
		// avoid duplicates that would violate the message_labels primary key.
		labels := c.labelsForMessage(mailbox, rfc822MessageID)

		results[idx].Message = &gmailapi.RawMessage{
			ID:              msgID,
			ThreadID:        msgID,
			LabelIDs:        labels,
			InternalDate:    msgBuf.InternalDate.UnixMilli(),
			SizeEstimate:    msgBuf.RFC822Size,
			Raw:             rawMIME,
			SharedMessageID: sharedMessageID,
		}
		results[idx].Err = nil
	}

	var omitted []batchFetchItem
	for _, item := range chunk {
		if seenReturnedUIDs[item.uid] {
			continue
		}
		if results[item.idx].Message == nil && results[item.idx].Err == nil {
			omitted = append(omitted, item)
		}
	}
	return omitted
}

// batchMailboxOrder returns the mailboxes sorted by name, except that
// allMailFolder (when present) sorts first so seenRFC822IDs is populated
// from the canonical source before checking Trash/Junk for duplicates.
func batchMailboxOrder(byMailbox map[string][]batchFetchItem, allMailFolder string) []string {
	order := make([]string, 0, len(byMailbox))
	for mb := range byMailbox {
		order = append(order, mb)
	}
	sort.Slice(order, func(i, j int) bool {
		if order[i] == allMailFolder || order[j] == allMailFolder {
			return order[i] == allMailFolder
		}
		return order[i] < order[j]
	})
	return order
}

// selectBatchMailbox selects the mailbox, reconnecting once on network
// errors. On non-fatal failure it marks all items with the error and
// returns ok=false so the caller can skip the mailbox; a non-nil error
// means reconnect failed and the whole batch should be abandoned.
func (c *Client) selectBatchMailbox(
	ctx context.Context,
	mailbox string,
	items []batchFetchItem,
	results []gmailapi.RawMessageBatchResult,
) (bool, error) {
	err := c.selectMailbox(ctx, mailbox)
	if err == nil {
		return true, nil
	}
	if isNetworkError(err) {
		c.logger.Warn("network error selecting mailbox, reconnecting", "mailbox", mailbox, "error", err)
		if reconErr := c.reconnect(ctx); reconErr != nil {
			return false, fmt.Errorf("reconnect failed fetching mailbox %q: %w", mailbox, reconErr)
		}
		err = c.selectMailbox(ctx, mailbox)
		if err == nil {
			return true, nil
		}
		c.logger.Warn("skipping mailbox batch after reconnect", "mailbox", mailbox, "error", err)
	} else {
		c.logger.Warn("skipping mailbox batch", "mailbox", mailbox, "error", err)
	}
	markRawBatchError(results, items, err)
	return false, nil
}

// fetchChunk runs one UID FETCH, reconnecting and retrying once on network
// errors. fatal reports that the connection or selected mailbox could not be
// re-established and the whole batch should be abandoned; otherwise a non-nil
// error is local to this chunk. After a second network error the connection is
// cleared, so the next command starts on a new one.
func (c *Client) fetchChunk(
	ctx context.Context,
	mailbox string,
	uidSet imap.UIDSet,
	fetchOpts *imap.FetchOptions,
) (msgs []*imapclient.FetchMessageBuffer, fatal bool, err error) {
	msgs, err = c.fetchCommand(ctx, uidSet, fetchOpts)
	if err == nil {
		return msgs, false, nil
	}
	if !isNetworkError(err) {
		c.logger.Warn("UID FETCH failed", "mailbox", mailbox, "error", err)
		return nil, false, fmt.Errorf("UID FETCH in mailbox %q: %w", mailbox, err)
	}
	c.logger.Warn("network error during UID FETCH, reconnecting", "mailbox", mailbox, "error", err)
	if reconErr := c.reconnect(ctx); reconErr != nil {
		return nil, true, fmt.Errorf("reconnect failed fetching chunk in mailbox %q: %w", mailbox, reconErr)
	}
	if selErr := c.selectMailbox(ctx, mailbox); selErr != nil {
		c.logger.Warn("mailbox reselect failed after reconnect", "mailbox", mailbox, "error", selErr)
		return nil, true, selErr
	}
	msgs, err = c.fetchCommand(ctx, uidSet, fetchOpts)
	if err != nil {
		c.logger.Warn("UID FETCH failed after reconnect", "mailbox", mailbox, "error", err)
		if isNetworkError(err) {
			c.invalidateConnLocked(c.conn)
		}
		return nil, false, fmt.Errorf("UID FETCH after reconnect in mailbox %q: %w", mailbox, err)
	}
	return msgs, false, nil
}

// fetchMessageIDChunk is fetchChunk for the Message-ID header. Some servers,
// DavMail among them, answer BODY.PEEK[HEADER.FIELDS ("Message-ID")] with a
// zero-length section: they keep the quotes around the field name, which the
// client sends as a quoted string, and match no header. A conforming server
// returns at least the blank line that ends the header even when the message
// has no Message-ID, so an empty section is a server fault and not an absent
// header. Those UIDs are fetched again with BODY.PEEK[HEADER], which takes no
// field list.
func (c *Client) fetchMessageIDChunk(
	ctx context.Context,
	mailbox string,
	uidSet imap.UIDSet,
) (msgs []*imapclient.FetchMessageBuffer, fatal bool, err error) {
	msgs, fatal, err = c.fetchChunk(ctx, mailbox, uidSet, messageIDHeaderFetchOptions())
	if err != nil {
		return msgs, fatal, err
	}

	emptyByUID := make(map[imap.UID]*imapclient.FetchMessageBuffer)
	var emptySet imap.UIDSet
	for _, msg := range msgs {
		if len(msg.BodySection) == 0 || len(msg.BodySection[0].Bytes) == 0 {
			emptyByUID[msg.UID] = msg
			emptySet.AddNum(msg.UID)
		}
	}
	if len(emptyByUID) == 0 {
		return msgs, false, nil
	}

	full, fatal, err := c.fetchChunk(ctx, mailbox, emptySet, fullHeaderFetchOptions())
	if fatal || answeredNo(err) {
		return nil, fatal, err
	}
	if err != nil {
		// The first response stands; its empty sections surface to the caller
		// the same way they would have without the fallback.
		c.logger.Warn("full-header fallback fetch failed",
			"mailbox", mailbox, "uids", len(emptyByUID), "error", err)
		return msgs, false, nil
	}
	for _, msg := range full {
		if orig, ok := emptyByUID[msg.UID]; ok && len(msg.BodySection) > 0 {
			orig.BodySection = msg.BodySection
		}
	}
	return msgs, false, nil
}

func answeredNo(err error) bool {
	var response *imap.Error
	return errors.As(err, &response) && response.Type == imap.StatusResponseTypeNo
}

// A damaged message can cause a NO for every FETCH that includes it.
// Don't turn a server's request to slow down into more requests.
func fetchRefused(err error) bool {
	var response *imap.Error
	if !errors.As(err, &response) || response.Type != imap.StatusResponseTypeNo {
		return false
	}
	_, throttled := commandRetryDelay(err)
	return !throttled && !folderFetchFailure(response.Code)
}

func folderFetchFailure(code imap.ResponseCode) bool {
	switch strings.ToUpper(string(code)) {
	case string(imap.ResponseCodeUnavailable), string(imap.ResponseCodeInUse), string(imap.ResponseCodeNoPerm), string(imap.ResponseCodeAuthenticationFailed),
		string(imap.ResponseCodeAuthorizationFailed), string(imap.ResponseCodeExpired), string(imap.ResponseCodePrivacyRequired):
		return true
	}
	return false
}

// fetchMailboxItems fetches items and rechecks the ones a response omits. A
// single omission isn't proof of expunge: rechecking keeps HIGHESTMODSEQ from
// advancing past a message that may never be reported again. apply returns the
// omitted items, and omitted receives the ones left out of both responses.
func fetchMailboxItems(
	ctx context.Context,
	items []batchFetchItem,
	fetch func(imap.UIDSet) ([]*imapclient.FetchMessageBuffer, bool, error),
	markError func([]batchFetchItem, error),
	apply func([]batchFetchItem, []*imapclient.FetchMessageBuffer) []batchFetchItem,
	omitted func([]batchFetchItem),
) error {
	_, err := fetchMailboxChunks(ctx, items, fetch, markError, func(chunk []batchFetchItem, msgs []*imapclient.FetchMessageBuffer) (bool, error) {
		return fetchMailboxChunks(ctx, apply(chunk, msgs), fetch, markError, func(group []batchFetchItem, retry []*imapclient.FetchMessageBuffer) (bool, error) {
			omitted(apply(group, retry))
			return false, nil
		})
	})
	return err
}

// maxLoneFetchFailures is how many messages in a row may each fail on their own
// with a network error before a pass stops asking the server.
const maxLoneFetchFailures = 2

// fetchMailboxChunks retries refused chunks one UID at a time. A chunk that
// ends in a network error may be too large to finish before the server closes
// the connection, so it is retried in halves, down to single messages. Other
// non-fatal failures stop this pass, and fatal errors stop the batch. stopped
// reports that the server denied or throttled the folder, or kept dropping the
// connection, so the caller must not send it more requests.
func fetchMailboxChunks(
	ctx context.Context,
	items []batchFetchItem,
	fetch func(imap.UIDSet) ([]*imapclient.FetchMessageBuffer, bool, error),
	markError func([]batchFetchItem, error),
	apply func([]batchFetchItem, []*imapclient.FetchMessageBuffer) (bool, error),
) (stopped bool, err error) {
	// Chunks before reducedUntil hold at most size items.
	size, reducedUntil, loneFailures := fetchChunkSize, 0, 0
	for chunkStart := 0; chunkStart < len(items); {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}

		if chunkStart >= reducedUntil {
			size = fetchChunkSize
		}
		end := min(chunkStart+size, len(items))
		chunk := items[chunkStart:end]

		var uidSet imap.UIDSet
		for _, item := range chunk {
			uidSet.AddNum(item.uid)
		}

		msgs, fatal, err := fetch(uidSet)
		if fatal {
			return false, err
		}
		refused, dropped := fetchRefused(err), isNetworkError(err)
		if (refused || dropped) && len(chunk) > 1 {
			size = 1
			if dropped {
				size = len(chunk) / 2
			}
			reducedUntil = max(reducedUntil, end)
			continue
		}
		if dropped {
			loneFailures++
		} else {
			loneFailures = 0
		}
		if refused || dropped && loneFailures < maxLoneFetchFailures {
			markError(chunk, err)
			chunkStart = end
			continue
		}
		if err != nil {
			markError(chunk, err)
			markError(items[end:], errIMAPSkippedAfterChunkFailed)
			return answeredNo(err) || dropped, nil
		}
		chunkStart = end

		stopped, err := apply(chunk, msgs)
		if err != nil {
			return false, err
		}
		if stopped {
			markError(items[end:], errIMAPSkippedAfterChunkFailed)
			return true, nil
		}
	}
	return false, nil
}

func (c *Client) fetchMailboxBatch(
	ctx context.Context,
	mailbox string,
	items []batchFetchItem,
	fetchOpts *imap.FetchOptions,
	results []gmailapi.RawMessageBatchResult,
	forceFullRaw bool,
) error {
	uidToIdx := make(map[imap.UID]int, len(items))
	for _, item := range items {
		uidToIdx[item.uid] = item.idx
	}

	fetch := func(uidSet imap.UIDSet) ([]*imapclient.FetchMessageBuffer, bool, error) {
		return c.fetchChunk(ctx, mailbox, uidSet, fetchOpts)
	}
	markError := func(chunk []batchFetchItem, err error) {
		markRawBatchError(results, chunk, err)
	}
	apply := func(chunk []batchFetchItem, msgs []*imapclient.FetchMessageBuffer) []batchFetchItem {
		return c.applyFetchResults(results, uidToIdx, mailbox, chunk, msgs, forceFullRaw)
	}
	return fetchMailboxItems(ctx, items, fetch, markError, apply, func(omitted []batchFetchItem) {
		c.markOmittedOutcome(ctx, mailbox, omitted,
			func(item batchFetchItem, err error) { results[item.idx].Err = err })
	})
}

// confirmOmittedPresent asks the server which of the UIDs it left out of both
// FETCH attempts it still holds.
//
// Two omissions are still two answers to the same question: both attempts are
// the same command against the same mailbox, so a server that drops a UID for
// a structural reason drops it from the retry as well. UID SEARCH is different
// evidence, and it costs one command for the whole set. A UID it reports is a
// live message, and calling that gone lets the run acknowledge it, forget its
// membership and advance the mailbox cursor past it.
//
// The search names the omitted UIDs exactly and carries none of the
// since/before filters enumerateMailbox applies: a date filter here would hide
// a live message behind the same silence this exists to distrust.
//
// An error means nothing was learned. Callers must then record a fetch error
// rather than an absence, which holds the commit back instead of acting on a
// guess.
func (c *Client) confirmOmittedPresent(
	ctx context.Context,
	mailbox string, omitted []imap.UID,
) (map[imap.UID]bool, error) {
	present := make(map[imap.UID]bool, len(omitted))
	if len(omitted) == 0 {
		return present, nil
	}

	var uidSet imap.UIDSet
	for _, uid := range omitted {
		uidSet.AddNum(uid)
	}
	searchData, err := c.searchCommand(ctx, &imap.SearchCriteria{UID: []imap.UIDSet{uidSet}})
	if err != nil {
		c.logger.Warn("could not confirm UIDs missing from a FETCH response",
			"mailbox", mailbox, "uids", len(omitted), "error", err)
		return nil, fmt.Errorf(
			"UID SEARCH confirming UIDs missing from a FETCH in mailbox %q: %w",
			mailbox, err)
	}

	found, _ := searchData.All.(imap.UIDSet)
	for _, uid := range omitted {
		if found.Contains(uid) {
			present[uid] = true
		}
	}
	return present, nil
}

// markOmittedOutcome records what confirmOmittedPresent established about the
// UIDs no FETCH response returned, and forgets the membership observed during
// enumeration for the ones the mailbox no longer reports.
func (c *Client) markOmittedOutcome(
	ctx context.Context,
	mailbox string,
	omitted []batchFetchItem,
	setErr func(item batchFetchItem, err error),
) {
	uids := make([]imap.UID, len(omitted))
	for i, item := range omitted {
		uids[i] = item.uid
	}
	present, searchErr := c.confirmOmittedPresent(ctx, mailbox, uids)
	for _, item := range omitted {
		switch {
		case searchErr != nil:
			setErr(item, searchErr)
		case present[item.uid]:
			setErr(item, errIMAPOmittedButPresent)
		default:
			setErr(item, errIMAPFetchResultMissing)
			c.forgetMembershipLocked(mailbox, item.uid)
		}
	}
}

// GetMessagesRawBatchWithErrors fetches multiple messages, grouping by mailbox for efficiency.
// Results are returned in the same order as messageIDs with per-message fetch errors preserved.
//
// UIDs per mailbox are fetched in chunks of fetchChunkSize to avoid huge FETCH
// commands that time out on large mailboxes. On network errors the connection is
// re-established and the failed chunk is retried once; if reconnect itself fails
// the function returns immediately with whatever results were collected.
func (c *Client) GetMessagesRawBatchWithErrors(ctx context.Context, messageIDs []string) ([]gmailapi.RawMessageBatchResult, error) {
	return c.getMessagesRawBatchWithIdentityValidation(ctx, messageIDs, false)
}

// GetMessagesRawBatchWithIdentityValidation fetches the requested messages
// with full raw MIME even when this run already fetched another mailbox copy
// with the same RFC822 Message-ID. Sync uses this for existing source IDs that
// need raw-byte identity proof before ordinary duplicate copies are deduped.
func (c *Client) GetMessagesRawBatchWithIdentityValidation(
	ctx context.Context,
	messageIDs []string,
) ([]gmailapi.RawMessageBatchResult, error) {
	return c.getMessagesRawBatchWithIdentityValidation(ctx, messageIDs, true)
}

func (c *Client) getMessagesRawBatchWithIdentityValidation(
	ctx context.Context,
	messageIDs []string,
	forceFullRaw bool,
) ([]gmailapi.RawMessageBatchResult, error) {
	results := newRawBatchResults(messageIDs)

	byMailbox := make(map[string][]batchFetchItem, 4)
	for i, id := range messageIDs {
		mailbox, uid, err := parseCompositeID(id)
		if err != nil {
			c.logger.Warn("invalid message ID in batch", "id", id, "error", err)
			results[i].Err = err
			continue
		}
		byMailbox[mailbox] = append(byMailbox[mailbox], batchFetchItem{i, uid})
	}

	fetchOpts := rawBatchFetchOptions()

	c.mu.Lock()
	defer c.mu.Unlock()

	if err := c.connect(ctx); err != nil {
		return nil, err
	}

	for _, mailbox := range batchMailboxOrder(byMailbox, c.allMailFolder) {
		items := byMailbox[mailbox]
		if ctx.Err() != nil {
			return results, ctx.Err()
		}

		ok, err := c.selectBatchMailbox(ctx, mailbox, items, results)
		if err != nil {
			return results, err
		}
		if !ok {
			continue
		}

		if err := c.fetchMailboxBatch(ctx, mailbox, items, fetchOpts, results, forceFullRaw); err != nil {
			return results, err
		}
	}
	return results, nil
}

func newLabelBatchResults(messageIDs []string) []gmailapi.MessageLabelsBatchResult {
	results := make([]gmailapi.MessageLabelsBatchResult, len(messageIDs))
	for i, id := range messageIDs {
		results[i].ID = id
	}
	return results
}

func markLabelBatchError(results []gmailapi.MessageLabelsBatchResult, items []batchFetchItem, err error) {
	for _, item := range items {
		results[item.idx].Err = err
	}
}

func (c *Client) applyLabelFetchResults(
	results []gmailapi.MessageLabelsBatchResult,
	uidToIdx map[imap.UID]int,
	mailbox string,
	chunk []batchFetchItem,
	msgs []*imapclient.FetchMessageBuffer,
) []batchFetchItem {
	seenUIDs := make(map[imap.UID]bool, len(msgs))
	for _, msgBuf := range msgs {
		idx, ok := uidToIdx[msgBuf.UID]
		if !ok {
			continue
		}
		seenUIDs[msgBuf.UID] = true
		// An empty section is as unreadable as an absent one, and the UID was
		// returned either way, so this is a fetch failure and not an absence.
		if len(msgBuf.BodySection) == 0 || len(msgBuf.BodySection[0].Bytes) == 0 {
			results[idx].Err = errIMAPLabelBodyMissing
			continue
		}
		rfc822MessageID := rawMIMEMessageID(msgBuf.BodySection[0].Bytes)
		c.recordMembershipLocked(
			mailbox, msgBuf.UID, "", rfc822MessageID, [32]byte{}, 0, msgBuf.Flags)
		results[idx].LabelIDs = c.labelsForMessage(mailbox, rfc822MessageID)
		results[idx].RFC822MessageID = rfc822MessageID
		results[idx].Err = nil
	}

	var omitted []batchFetchItem
	for _, item := range chunk {
		if !seenUIDs[item.uid] && results[item.idx].Err == nil {
			omitted = append(omitted, item)
		}
	}
	return omitted
}

func (c *Client) selectLabelBatchMailbox(
	ctx context.Context,
	mailbox string,
	items []batchFetchItem,
	results []gmailapi.MessageLabelsBatchResult,
) (bool, error) {
	err := c.selectMailbox(ctx, mailbox)
	if err == nil {
		return true, nil
	}
	if isNetworkError(err) {
		c.logger.Warn("network error selecting mailbox for label fetch, reconnecting",
			"mailbox", mailbox, "error", err)
		if reconErr := c.reconnect(ctx); reconErr != nil {
			return false, fmt.Errorf("reconnect failed fetching labels from mailbox %q: %w", mailbox, reconErr)
		}
		err = c.selectMailbox(ctx, mailbox)
		if err == nil {
			return true, nil
		}
		c.logger.Warn("skipping mailbox label batch after reconnect",
			"mailbox", mailbox, "error", err)
	} else {
		c.logger.Warn("skipping mailbox label batch", "mailbox", mailbox, "error", err)
	}
	markLabelBatchError(results, items, err)
	return false, nil
}

func (c *Client) fetchMailboxLabelBatch(
	ctx context.Context,
	mailbox string,
	items []batchFetchItem,
	results []gmailapi.MessageLabelsBatchResult,
) error {
	uidToIdx := make(map[imap.UID]int, len(items))
	for _, item := range items {
		uidToIdx[item.uid] = item.idx
	}

	fetch := func(uidSet imap.UIDSet) ([]*imapclient.FetchMessageBuffer, bool, error) {
		return c.fetchMessageIDChunk(ctx, mailbox, uidSet)
	}
	markError := func(chunk []batchFetchItem, err error) {
		markLabelBatchError(results, chunk, err)
	}
	apply := func(chunk []batchFetchItem, msgs []*imapclient.FetchMessageBuffer) []batchFetchItem {
		return c.applyLabelFetchResults(results, uidToIdx, mailbox, chunk, msgs)
	}
	return fetchMailboxItems(ctx, items, fetch, markError, apply, func(omitted []batchFetchItem) {
		c.markOmittedOutcome(ctx, mailbox, omitted,
			func(item batchFetchItem, err error) { results[item.idx].Err = err })
	})
}

// GetMessageLabelsBatch fetches only the Message-ID header needed to recover
// mailbox memberships for existing messages. It deliberately avoids BODY[]
// so rescans can refresh labels without downloading message bodies or
// attachments again. Per-message failures do not abort the rest of the batch.
func (c *Client) GetMessageLabelsBatch(ctx context.Context, messageIDs []string) ([]gmailapi.MessageLabelsBatchResult, error) {
	results := newLabelBatchResults(messageIDs)
	byMailbox := make(map[string][]batchFetchItem, 4)
	for i, id := range messageIDs {
		mailbox, uid, err := parseCompositeID(id)
		if err != nil {
			results[i].Err = err
			continue
		}
		byMailbox[mailbox] = append(byMailbox[mailbox], batchFetchItem{idx: i, uid: uid})
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if err := c.connect(ctx); err != nil {
		return nil, err
	}

	for _, mailbox := range batchMailboxOrder(byMailbox, c.allMailFolder) {
		if ctx.Err() != nil {
			return results, ctx.Err()
		}

		items := byMailbox[mailbox]
		ok, err := c.selectLabelBatchMailbox(ctx, mailbox, items, results)
		if err != nil {
			return results, err
		}
		if !ok {
			continue
		}

		if err := c.fetchMailboxLabelBatch(ctx, mailbox, items, results); err != nil {
			return results, err
		}
	}

	return results, nil
}

func (c *Client) sourceMessageMetadata(
	ctx context.Context, messageID string,
) (string, bool, error) {
	invalidated, err := c.sourceMessageIDInvalidated(messageID)
	if err != nil {
		return "", false, err
	}
	if invalidated {
		return "", false, nil
	}

	results, err := c.GetMessageLabelsBatch(ctx, []string{messageID})
	if err != nil {
		return "", false, err
	}
	if len(results) != 1 {
		return "", false, fmt.Errorf(
			"source message validation returned %d results", len(results))
	}
	if results[0].Err != nil {
		// Only an absent UID is definitive absence. A returned UID whose
		// headers are missing is a live message, and reporting it as absent
		// would let SourceMessageMatches conclude a mismatch and rekey it.
		if errors.Is(results[0].Err, errIMAPFetchResultMissing) {
			return "", false, nil
		}
		return "", false, results[0].Err
	}
	return results[0].RFC822MessageID, true, nil
}

func (c *Client) sourceMessageIDInvalidated(
	messageID string,
) (bool, error) {
	matches, known, err := c.sourceMessageIDEpochMatches(messageID)
	return known && !matches, err
}

func (c *Client) sourceMessageIDEpochMatches(
	messageID string,
) (matches bool, known bool, err error) {
	mailbox, _, err := parseCompositeID(messageID)
	if err != nil {
		return false, false, err
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.mailboxCache != nil &&
		!slices.Contains(c.mailboxCache, mailbox) {
		return false, true, nil
	}
	prior, hasPrior := c.priorFolderStates[mailbox]
	observed, hasObserved := c.observedFolderStates[mailbox]
	if !hasPrior || !hasObserved {
		return false, false, nil
	}
	return prior.UIDValidity == observed.UIDValidity, true, nil
}

func (c *Client) recordRepeatedIDLocked(mailbox, id string) {
	if c.repeatedIDs == nil {
		c.repeatedIDs = make(map[string]map[string]bool)
	}
	if folders, known := c.repeatedIDs[id]; known && folders == nil {
		return // An archived legacy spelling already matched this ID.
	} else if !known {
		c.repeatedIDs[id] = make(map[string]bool)
	}
	c.repeatedIDs[id][mailbox] = true
}

// MailboxRepeatsMessageID reports whether multiple UIDs share this header.
func (c *Client) MailboxRepeatsMessageID(mailbox, id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.repeatedIDs[mime.NormalizeMessageID(id)][mailbox]
}

// SeedValidatedMessageDedup records a fetched RFC822 identity after sync
// validates the exact source ID.
func (c *Client) SeedValidatedMessageDedup(
	messageID, rfc822MessageID string, legacy bool,
) error {
	mailbox, _, err := parseCompositeID(messageID)
	if err != nil {
		return err
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if legacy {
		if c.repeatedIDs == nil {
			c.repeatedIDs = make(map[string]map[string]bool)
		}
		c.repeatedIDs[rfc822MessageID] = nil
	}
	seedDedup := mailbox == c.allMailFolder ||
		(c.allMailFolder == "" && c.labelMapComplete)
	if seedDedup &&
		c.seenRFC822IDs != nil &&
		rfc822MessageID != "" {
		if _, seen := c.seenRFC822IDs[rfc822MessageID]; !seen {
			c.seenRFC822IDs[rfc822MessageID] = firstCopy{}
		}
	}
	return nil
}

// SourceMessageExists reports whether an exact mailbox|uid identifier still
// exists. A missing FETCH result is definitive absence; all other failures are
// returned so callers can retry without replacing a canonical identifier.
func (c *Client) SourceMessageExists(
	ctx context.Context, messageID string,
) (bool, error) {
	_, exists, err := c.sourceMessageMetadata(ctx, messageID)
	return exists, err
}

// FetchedSourceMessageMatches validates identity metadata already fetched for
// an exact source ID, including the mailbox's UIDVALIDITY epoch.
func (c *Client) FetchedSourceMessageMatches(
	messageID, expectedRFC822MessageID, actualRFC822MessageID string,
) (matches bool, conclusive bool, err error) {
	epochMatches, epochKnown, err := c.sourceMessageIDEpochMatches(messageID)
	if err != nil {
		return false, false, err
	}
	if epochKnown && !epochMatches {
		return false, true, nil
	}

	expected := normalizeRFC822MessageID(expectedRFC822MessageID)
	actual := normalizeRFC822MessageID(actualRFC822MessageID)
	if expected != "" && actual != "" {
		if expected == actual {
			return true, true, nil
		}
		if legacyRFC822MessageIDsMatch(expectedRFC822MessageID, actualRFC822MessageID) {
			// An unchanged mailbox epoch proves the UID still names the
			// archived message. Without one, a tolerant match cannot rule out
			// UID reuse, so sync compares the fetched raw MIME instead.
			return epochKnown, epochKnown, nil
		}
		return false, true, nil
	}
	if epochKnown {
		return true, true, nil
	}
	return false, false, nil
}

// SourceMessageMatches reports whether an exact mailbox|uid identifier still
// resolves to the expected RFC822 Message-ID. A UIDVALIDITY change invalidates
// the identifier even when the same numeric UID has since been reused.
func (c *Client) SourceMessageMatches(
	ctx context.Context,
	messageID, expectedRFC822MessageID string,
) (matches bool, conclusive bool, err error) {
	mailbox, _, err := parseCompositeID(messageID)
	if err != nil {
		return false, false, err
	}
	c.mu.Lock()
	included := c.mailboxIncludedLocked(mailbox)
	c.mu.Unlock()
	if !included {
		return false, false, nil
	}

	actualRFC822MessageID, exists, err := c.sourceMessageMetadata(ctx, messageID)
	if err != nil {
		return false, false, err
	}
	if !exists {
		return false, true, nil
	}
	if normalizeRFC822MessageID(actualRFC822MessageID) ==
		normalizeRFC822MessageID(expectedRFC822MessageID) {
		return true, true, nil
	}
	if !legacyRFC822MessageIDsMatch(expectedRFC822MessageID, actualRFC822MessageID) {
		return false, true, nil
	}
	// A tolerant match is accepted only under an unchanged mailbox epoch.
	// Without one, keep the conclusive mismatch: an inconclusive result would
	// defer the copy unacknowledged and block the mailbox baseline.
	epochMatches, epochKnown, err := c.sourceMessageIDEpochMatches(messageID)
	if err != nil {
		return false, false, err
	}
	return epochKnown && epochMatches, true, nil
}

// IsPreferredSourceMessageID reports whether messageID belongs to the
// mailbox advertised with the \All special-use attribute. A complete scan
// may use that mailbox's identifier as the stable canonical source ID.
func (c *Client) IsPreferredSourceMessageID(messageID string) bool {
	mailbox, _, err := parseCompositeID(messageID)
	if err != nil {
		return false
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	return c.allMailFolder != "" && mailbox == c.allMailFolder
}

// IsSentPlacementMailbox reports whether the mailbox this composite source
// ID names is a Sent placement: unambiguously advertised \Sent, or
// explicitly configured as this source's Sent folder. The shared
// conflicting-role denial applies, and a mailbox advertised as both \Sent
// and \Drafts is ambiguous and never a Sent placement.
func (c *Client) IsSentPlacementMailbox(messageID string) bool {
	mailbox, _, err := parseCompositeID(messageID)
	if err != nil {
		return false
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	return c.isSentPlacementMailboxLocked(mailbox)
}

// IsDraftsPlacementMailbox reports whether the mailbox this composite source
// ID names is a Drafts placement and nothing stronger: unambiguously
// advertised \Drafts and not a Sent placement. An advertised \Drafts role
// keeps its Drafts meaning even when the account also lists the mailbox in
// its Sent-folder configuration — advertised roles outrank explicit
// configuration — so configuration cannot suppress the Sent-over-Drafts
// precedence for such a canonical. The predicate never identifies a
// destination that could itself authorize a snapshot replacement.
func (c *Client) IsDraftsPlacementMailbox(messageID string) bool {
	mailbox, _, err := parseCompositeID(messageID)
	if err != nil {
		return false
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	return c.isDraftsPlacementMailboxLocked(mailbox)
}

// isDraftsPlacementMailboxLocked is the lock-holding form of
// IsDraftsPlacementMailbox.
func (c *Client) isDraftsPlacementMailboxLocked(mailbox string) bool {
	if c.conflictingRoleMailboxes[mailbox] {
		return false
	}
	return c.advertisedDraftsMailboxes[mailbox] &&
		!c.advertisedSentMailboxes[mailbox]
}

// IsTrustedOutgoingMailbox reports whether the mailbox this composite source
// ID names is trusted to hold only mail the account itself authored, either
// because the authenticated LIST response advertised an unambiguous \Sent or
// \Drafts special-use role for it, or because the user explicitly configured
// it for servers without role discovery. This is an explicit trust assumption,
// not an authorship proof: RFC 6154 roles advise intent, and user filters or
// client APPEND/COPY can place other mail there. It is still the narrow
// evidence that authorizes replacing an archived snapshot from that placement,
// because a sender-controlled RFC822 Message-ID alone never does. Mailbox
// names alone are never trusted from the server response, and absent
// advertisement without explicit configuration denies.
func (c *Client) IsTrustedOutgoingMailbox(messageID string) bool {
	mailbox, _, err := parseCompositeID(messageID)
	if err != nil {
		return false
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	return c.isTrustedOutgoingMailboxLocked(mailbox)
}

// isSentPlacementMailbox reports whether a mailbox name is a Sent
// placement: unambiguously advertised \Sent, or explicitly configured as
// this source's Sent folder (the configuration exists for localized Sent
// folders without role discovery). The shared conflicting-role denial
// applies to both sources of Sent semantics, and an advertised \Drafts role
// outranks explicit configuration: a configured name the server calls
// Drafts is not a Sent placement, so it cannot gain the trusted dedup
// bypass. Caller must hold mu.
func (c *Client) isSentPlacementMailboxLocked(mailbox string) bool {
	if c.conflictingRoleMailboxes[mailbox] {
		return false
	}
	if c.advertisedSentMailboxes[mailbox] {
		return true
	}
	if c.configuredSentMailboxes[mailbox] {
		return !c.advertisedDraftsMailboxes[mailbox]
	}
	return false
}

// isTrustedOutgoingMailbox reports whether a mailbox name carries trusted
// outgoing placement. Caller must hold mu. Explicit trust is honored only
// where the server's own advertisement does not contradict it: a mailbox the
// authenticated LIST response shows carrying a received-mail role (\All,
// \Junk, \Trash) or the INBOX name is never trusted, even when named
// explicitly. A mailbox the response shows without those roles is honored;
// one not yet seen is honored until discovery observes a conflict.
func (c *Client) isTrustedOutgoingMailboxLocked(mailbox string) bool {
	if strings.EqualFold(mailbox, "INBOX") {
		// Delivery lands in INBOX; it is never trusted, even before
		// discovery has observed the LIST response.
		return false
	}
	if c.conflictingRoleMailboxes[mailbox] {
		return false
	}
	return c.trustedOutgoingMailboxes[mailbox] || c.advertisedOutgoingMailboxes[mailbox]
}

// DefersAuthoritativeLabelReconciliation reports that complete IMAP mailbox
// labels are committed by the post-sync mailbox-delta transaction. Syncer may
// still merge labels for filtered or otherwise incomplete snapshots.
func (c *Client) DefersAuthoritativeLabelReconciliation() bool {
	return true
}
