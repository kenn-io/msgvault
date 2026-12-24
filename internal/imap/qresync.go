package imap

import (
	"context"
	"fmt"
	"maps"
	"math"
	"slices"

	imap "github.com/emersion/go-imap/v2"
	gmailapi "go.kenn.io/msgvault/internal/gmail"
)

// MailboxDelta describes the membership changes observed for one mailbox.
type MailboxDelta struct {
	Mailbox      string
	Trash        bool
	State        FolderState
	ChangedUIDs  []imap.UID
	VanishedUIDs []imap.UID
	Reset        bool
	Incremental  bool
}

type protocolDeltaCapture struct {
	vanished []imap.UID
	err      error
}

// maxMailboxUIDs bounds the UIDs that one server response can name. A few bytes
// can name every possible UID as a range, which needs 16 GiB as a list.
const maxMailboxUIDs = 10_000_000

// expandUIDs lists the UIDs of a set that a server sent. Do not use Nums for
// such a set: it has no limit, and it never ends if a range includes the highest
// 32-bit number.
func expandUIDs(set imap.UIDSet, limit int) ([]imap.UID, error) {
	total := uint64(0)
	for _, r := range set {
		if r.Start == 0 || r.Stop < r.Start {
			return nil, fmt.Errorf("server sent an open UID range %v", set)
		}
		if total += uint64(r.Stop-r.Start) + 1; total > uint64(max(limit, 0)) {
			return nil, fmt.Errorf("server named more than %d UIDs", limit)
		}
	}
	uids := make([]imap.UID, 0, total)
	for _, r := range set {
		for offset := range r.Stop - r.Start {
			uids = append(uids, r.Start+offset)
		}
		uids = append(uids, r.Stop)
	}
	return uids, nil
}

// ObservedMailboxDeltas returns a defensive snapshot of mailbox changes from
// the most recent listing.
func (c *Client) ObservedMailboxDeltas() []MailboxDelta {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.observedMailboxDeltas == nil {
		return nil
	}
	deltas := make([]MailboxDelta, len(c.observedMailboxDeltas))
	for i, delta := range c.observedMailboxDeltas {
		delta.Trash = c.trashMailboxes[delta.Mailbox]
		delta.State.KnownUIDs = cloneKnownUIDs(delta.State.KnownUIDs)
		delta.ChangedUIDs = append([]imap.UID(nil), delta.ChangedUIDs...)
		delta.VanishedUIDs = append([]imap.UID(nil), delta.VanishedUIDs...)
		deltas[i] = delta
	}
	return deltas
}

func folderStateUnchanged(prior, current FolderState) bool {
	return prior.UIDValidity == current.UIDValidity &&
		prior.UIDNext == current.UIDNext &&
		prior.HighestModSeq == current.HighestModSeq
}

func (c *Client) qresyncBaselinePresent(mailboxes []string) bool {
	if len(c.priorFolderStates) == 0 || len(c.priorFolderStates) != len(mailboxes) {
		return false
	}
	for _, mailbox := range mailboxes {
		state, ok := c.priorFolderStates[mailbox]
		if !ok || state.KnownUIDs == nil {
			return false
		}
	}
	return true
}

func (c *Client) qresyncEligible(prior, current FolderState) bool {
	return prior.UIDValidity != 0 &&
		prior.UIDNext != 0 &&
		current.UIDValidity != 0 &&
		current.UIDNext != 0 &&
		prior.UIDValidity == current.UIDValidity &&
		prior.UIDNext <= current.UIDNext &&
		prior.HighestModSeq != 0 &&
		current.HighestModSeq >= prior.HighestModSeq &&
		prior.KnownUIDs != nil
}

func (c *Client) enableQresync(ctx context.Context) bool {
	caps := c.connCaps()
	if !caps.Has(imap.CapEnable) || !caps.Has(imap.CapQResync) {
		return false
	}
	if c.qresyncEnabled {
		return true
	}
	data, err := c.enableCommand(ctx)
	if err != nil || data == nil || !data.Caps.Has(imap.CapQResync) {
		return false
	}
	c.qresyncEnabled = true
	return true
}

func (c *Client) tryBuildQresyncMessageList(
	ctx context.Context,
	mailboxes []string,
	statuses map[string]FolderState,
) ([]gmailapi.MessageID, bool, error) {
	if c.forceFullEnumeration || c.labelsSnapshotFilteredLocked() || len(mailboxes) == 0 ||
		len(statuses) != len(mailboxes) || !c.qresyncBaselinePresent(mailboxes) {
		return nil, false, nil
	}

	for _, mailbox := range mailboxes {
		prior, priorOK := c.priorFolderStates[mailbox]
		current, currentOK := statuses[mailbox]
		if !priorOK || !currentOK || !c.qresyncEligible(prior, current) {
			return nil, false, nil
		}
	}
	if !c.enableQresync(ctx) {
		return nil, false, nil
	}

	c.observedFolderStates = make(map[string]FolderState, len(mailboxes))
	c.observedMailboxDeltas = make([]MailboxDelta, 0, len(mailboxes))
	var messages []gmailapi.MessageID
	activeSourceAliases := make(map[string]string)
	unchanged := 0
	if c.listProgress != nil {
		c.listProgress(0, len(mailboxes), "", 0, 0)
	}
	for i, mailbox := range mailboxes {
		if err := ctx.Err(); err != nil {
			return nil, false, err
		}
		prior := c.priorFolderStates[mailbox]
		var delta MailboxDelta
		delta, err := c.collectQresyncMailbox(ctx, mailbox, prior)
		if err != nil {
			return nil, false, err
		}
		if len(delta.ChangedUIDs) == 0 && len(delta.VanishedUIDs) == 0 {
			unchanged++
		}
		c.loadSourceMessageAliases(mailbox, delta.ChangedUIDs)
		for _, uid := range delta.ChangedUIDs {
			sourceMessageID := compositeID(mailbox, uid)
			messages = append(messages, gmailapi.MessageID{ID: sourceMessageID})
			if canonicalSourceMessageID := c.sourceMessageAliases[sourceMessageID]; canonicalSourceMessageID != "" {
				activeSourceAliases[sourceMessageID] = canonicalSourceMessageID
			}
		}
		c.trackFolderMessages(mailbox, delta.State, delta.ChangedUIDs)
		c.observedFolderStates[mailbox] = delta.State
		c.observedMailboxDeltas = append(c.observedMailboxDeltas, delta)
		if c.listProgress != nil {
			c.listProgress(i+1, len(mailboxes), mailbox, len(messages), unchanged)
		}
	}
	c.activeSourceAliases = activeSourceAliases
	c.labelMapComplete = true
	return messages, true, nil
}

func (c *Client) collectQresyncMailbox(
	ctx context.Context, mailbox string, prior FolderState,
) (MailboxDelta, error) {
	selected, err := c.selectCommand(ctx, mailbox, &imap.SelectOptions{CondStore: true})
	if err != nil {
		return MailboxDelta{}, fmt.Errorf("CONDSTORE SELECT %q: %w", mailbox, err)
	}
	if selected.UIDValidity == 0 {
		return MailboxDelta{}, fmt.Errorf(
			"CONDSTORE SELECT %q returned no UIDVALIDITY", mailbox)
	}
	if selected.UIDNext == 0 {
		return MailboxDelta{}, fmt.Errorf(
			"CONDSTORE SELECT %q returned no UIDNEXT", mailbox)
	}
	if selected.UIDValidity != prior.UIDValidity {
		return MailboxDelta{}, fmt.Errorf("CONDSTORE SELECT %q changed UIDVALIDITY from %d to %d",
			mailbox, prior.UIDValidity, selected.UIDValidity)
	}
	if uint32(selected.UIDNext) < prior.UIDNext {
		return MailboxDelta{}, fmt.Errorf(
			"CONDSTORE SELECT %q regressed UIDNEXT from %d to %d",
			mailbox, prior.UIDNext, selected.UIDNext)
	}
	if prior.HighestModSeq == 0 || selected.HighestModSeq == 0 {
		return MailboxDelta{}, fmt.Errorf("CONDSTORE SELECT %q returned unusable modseq", mailbox)
	}
	if selected.HighestModSeq < prior.HighestModSeq {
		return MailboxDelta{}, fmt.Errorf(
			"CONDSTORE SELECT %q regressed modseq from %d to %d",
			mailbox, prior.HighestModSeq, selected.HighestModSeq)
	}
	c.selectedMailbox = mailbox
	c.selectedUIDValidity = selected.UIDValidity
	c.selectedNumMessages = selected.NumMessages

	changedSet := make(map[imap.UID]struct{})
	vanishedSet := make(map[imap.UID]struct{})
	if selected.UIDNext > 1 {
		var requestedUIDs imap.UIDSet
		requestedUIDs.AddRange(1, selected.UIDNext-1)
		if requestedUIDs.Dynamic() {
			return MailboxDelta{}, fmt.Errorf(
				"QRESYNC UID FETCH in %q requires static typed UID set", mailbox)
		}
		c.beginQresyncCapture()
		defer c.clearQresyncCapture()
		msgs, fetchErr := c.fetchCommand(ctx, requestedUIDs, &imap.FetchOptions{
			UID:          true,
			Flags:        true,
			ModSeq:       true,
			ChangedSince: prior.HighestModSeq,
			Vanished:     true,
		})
		if fetchErr != nil {
			return MailboxDelta{}, fmt.Errorf("QRESYNC UID FETCH in %q: %w", mailbox, fetchErr)
		}

		for _, msg := range msgs {
			if msg.UID != 0 {
				changedSet[msg.UID] = struct{}{}
			}
		}
		capture := c.snapshotQresyncCapture()
		if capture.err != nil {
			return MailboxDelta{}, fmt.Errorf("QRESYNC VANISHED in %q: %w", mailbox, capture.err)
		}
		for _, uid := range capture.vanished {
			vanishedSet[uid] = struct{}{}
		}
	}
	if err := c.verifyQresyncCoverage(
		ctx, mailbox, prior, uint32(selected.UIDNext), changedSet, vanishedSet,
	); err != nil {
		return MailboxDelta{}, err
	}
	if err := c.refreshExistingQresyncChanges(
		ctx, mailbox, prior, selected.HighestModSeq, changedSet, vanishedSet,
	); err != nil {
		return MailboxDelta{}, err
	}
	for uid := range vanishedSet {
		delete(changedSet, uid)
	}
	changed := maps.Keys(changedSet)
	vanished := maps.Keys(vanishedSet)
	changedUIDs := slices.Collect(changed)
	vanishedUIDs := slices.Collect(vanished)
	slices.Sort(changedUIDs)
	slices.Sort(vanishedUIDs)

	known := make(map[imap.UID]struct{}, len(prior.KnownUIDs)+len(changedUIDs))
	for _, uid := range prior.KnownUIDs {
		known[imap.UID(uid)] = struct{}{}
	}
	for _, uid := range vanishedUIDs {
		delete(known, uid)
	}
	for _, uid := range changedUIDs {
		known[uid] = struct{}{}
	}
	knownUIDs := slices.Collect(maps.Keys(known))
	slices.Sort(knownUIDs)

	return MailboxDelta{
		Mailbox: mailbox,
		State: FolderState{
			UIDValidity:   selected.UIDValidity,
			UIDNext:       baselineUIDNext(uint32(selected.UIDNext), uidsToUint32(knownUIDs)),
			HighestModSeq: selected.HighestModSeq,
			KnownUIDs:     uidsToUint32(knownUIDs),
		},
		ChangedUIDs:  changedUIDs,
		VanishedUIDs: vanishedUIDs,
		Incremental:  true,
	}, nil
}

// refreshExistingQresyncChanges independently checks the mod-sequence of each
// message in the saved baseline. UIDNEXT proves how many new UIDs a
// CHANGEDSINCE response must cover, but it says nothing about how many existing
// messages changed. A plain FETCH provides that missing coverage: every live
// baseline UID must be returned, and its mod-sequence says whether it belongs
// in the delta. The normal delta fetch then reads and persists that UID's
// current flags.
// baselineUIDNext is the UIDNEXT to save beside a baseline. UIDNEXT is
// guaranteed larger than every UID in the mailbox (RFC 3501 2.3.1.1), so a
// baseline that holds a UID at or above the reported UIDNEXT says the real one
// is higher.
//
// A full enumeration reads UIDNEXT from STATUS and the UIDs from a later
// SEARCH, so a message delivered between the two lands in the baseline with a
// UID the saved UIDNEXT does not cover. Saving the reported value verbatim
// stores a baseline that contradicts itself, and the next QRESYNC run reads
// that as a corrupt baseline: refreshExistingQresyncChanges fails the mailbox,
// and a QRESYNC failure discards every delta and enumerates the whole account.
func baselineUIDNext(reportedUIDNext uint32, knownUIDs []uint32) uint32 {
	highest := uint32(0)
	for _, uid := range knownUIDs {
		highest = max(highest, uid)
	}
	if highest < reportedUIDNext || highest == math.MaxUint32 {
		return reportedUIDNext
	}
	return highest + 1
}

// metadataChunkSize bounds one metadata FETCH. fetchChunkSize is 50 because a
// body fetch of more than that times out on large mailboxes. Flags and
// mod-sequences are a few dozen bytes each, and the UID set coalesces adjacent
// UIDs into ranges, so what bounds this fetch is the encoded command rather
// than the response: a contiguous baseline of any size encodes as "1:N", and a
// worst-case alternating one costs about 3 bytes per UID.
//
// Measured against Dovecot on a LAN with a 0.86 ms round trip, a 100k baseline
// took 2.52 s as 2000 chunks of 50 and 0.22 s as one command. Round trips were
// 68 % of that even at sub-millisecond latency, so the same refresh against a
// server 30 ms away would spend about a minute per changed mailbox per run.
const metadataChunkSize = 5000

// metadataCommandBudget bounds the encoded UID set of one metadata FETCH. The
// count limit alone does not: a baseline of alternating UIDs cannot coalesce
// into ranges, so 5000 high-numbered UIDs reach about 35 KB of command, and a
// server may reject or truncate a line that long. A contiguous baseline still
// travels as "1:N" and is never split by this.
const metadataCommandBudget = 4000

// metadataMeasureStride is how often the encoded length is measured while a
// chunk fills. It bounds the overshoot at 320 characters, which keeps the
// worst chunk under 4.4 KB.
const metadataMeasureStride = 32

// metadataFetchChunks splits a baseline into chunks that are bounded both in
// UID count and in encoded command size.
func metadataFetchChunks(knownUIDs []uint32) [][]uint32 {
	var chunks [][]uint32
	var set imap.UIDSet
	start := 0
	for i, value := range knownUIDs {
		set.AddNum(imap.UID(value))
		full := i-start+1 >= metadataChunkSize
		// Measuring every UID would be quadratic, and the encoded length only
		// grows, so measure on a stride. A chunk can therefore pass the budget
		// by at most one stride of UIDs, which is 32 times the 10 characters a
		// 32-bit UID and its separator can take.
		if !full && (i-start)%metadataMeasureStride == metadataMeasureStride-1 {
			full = len(set.String()) >= metadataCommandBudget
		}
		if full {
			chunks = append(chunks, knownUIDs[start:i+1])
			start = i + 1
			set = nil
		}
	}
	if start < len(knownUIDs) {
		chunks = append(chunks, knownUIDs[start:])
	}
	return chunks
}

func (c *Client) refreshExistingQresyncChanges(
	ctx context.Context,
	mailbox string,
	prior FolderState,
	currentHighestModSeq uint64,
	changedSet, vanishedSet map[imap.UID]struct{},
) error {
	if currentHighestModSeq == prior.HighestModSeq || len(prior.KnownUIDs) == 0 {
		return nil
	}

	for _, chunk := range metadataFetchChunks(prior.KnownUIDs) {
		if err := ctx.Err(); err != nil {
			return err
		}
		expected := make(map[imap.UID]struct{}, len(chunk))
		var requested imap.UIDSet
		for _, value := range chunk {
			uid := imap.UID(value)
			if uid == 0 || value >= prior.UIDNext {
				return fmt.Errorf("QRESYNC %q has invalid baseline UID %d", mailbox, value)
			}
			expected[uid] = struct{}{}
			requested.AddNum(uid)
		}

		msgs, err := c.fetchCommand(ctx, requested, &imap.FetchOptions{
			UID: true, Flags: true, ModSeq: true,
		})
		if err != nil {
			return fmt.Errorf("QRESYNC existing-message refresh in %q: %w", mailbox, err)
		}
		for _, msg := range msgs {
			if _, wanted := expected[msg.UID]; !wanted {
				continue
			}
			if msg.ModSeq == 0 {
				return fmt.Errorf(
					"QRESYNC existing-message refresh in %q returned no modseq for UID %d",
					mailbox, msg.UID)
			}
			delete(expected, msg.UID)
			if msg.ModSeq > prior.HighestModSeq {
				changedSet[msg.UID] = struct{}{}
			}
		}
		for uid := range vanishedSet {
			delete(expected, uid)
		}
		if len(expected) != 0 {
			missing := slices.Collect(maps.Keys(expected))
			slices.Sort(missing)
			return fmt.Errorf(
				"QRESYNC existing-message refresh in %q omitted UIDs %v", mailbox, missing)
		}
	}
	return nil
}

func (c *Client) beginQresyncCapture() {
	c.qresyncCaptureMu.Lock()
	c.qresyncCapture = &protocolDeltaCapture{}
	c.qresyncCaptureMu.Unlock()
}

func (c *Client) clearQresyncCapture() {
	c.qresyncCaptureMu.Lock()
	c.qresyncCapture = nil
	c.qresyncCaptureMu.Unlock()
}

func (c *Client) snapshotQresyncCapture() protocolDeltaCapture {
	c.qresyncCaptureMu.Lock()
	defer c.qresyncCaptureMu.Unlock()
	if c.qresyncCapture == nil {
		return protocolDeltaCapture{}
	}
	return protocolDeltaCapture{
		vanished: append([]imap.UID(nil), c.qresyncCapture.vanished...),
		err:      c.qresyncCapture.err,
	}
}

func (c *Client) captureQresyncVanished(set imap.UIDSet, _ bool) {
	c.qresyncCaptureMu.Lock()
	defer c.qresyncCaptureMu.Unlock()
	capture := c.qresyncCapture
	if capture == nil || capture.err != nil {
		return
	}
	uids, err := expandUIDs(set, maxMailboxUIDs-len(capture.vanished))
	if err != nil {
		*capture = protocolDeltaCapture{err: err}
		return
	}
	capture.vanished = append(capture.vanished, uids...)
}

func uidsToUint32(uids []imap.UID) []uint32 {
	values := make([]uint32, len(uids))
	for i, uid := range uids {
		values[i] = uint32(uid)
	}
	return values
}

// diffKnownUIDs compares a stored baseline against a freshly enumerated UID
// set and reports what changed. added are UIDs the baseline does not have;
// vanished are baseline UIDs the mailbox no longer holds. Both are sorted.
func diffKnownUIDs(prior []uint32, current []imap.UID) (added, vanished []imap.UID) {
	priorSet := make(map[uint32]struct{}, len(prior))
	for _, uid := range prior {
		priorSet[uid] = struct{}{}
	}
	currentSet := make(map[uint32]struct{}, len(current))
	for _, uid := range current {
		currentSet[uint32(uid)] = struct{}{}
		if _, ok := priorSet[uint32(uid)]; !ok {
			added = append(added, uid)
		}
	}
	for _, uid := range prior {
		if _, ok := currentSet[uid]; !ok {
			vanished = append(vanished, imap.UID(uid))
		}
	}
	slices.Sort(added)
	slices.Sort(vanished)
	return added, vanished
}

func mergeKnownUIDs(prior []uint32, additions []imap.UID) []uint32 {
	if prior == nil {
		return nil
	}
	known := make(map[uint32]struct{}, len(prior)+len(additions))
	for _, uid := range prior {
		known[uid] = struct{}{}
	}
	for _, uid := range additions {
		known[uint32(uid)] = struct{}{}
	}
	values := slices.Collect(maps.Keys(known))
	slices.Sort(values)
	return values
}

// verifyQresyncCoverage checks that the CHANGEDSINCE response accounted for
// every message that arrived since the last run.
//
// A server that leaves a live UID out of that response looks exactly like one
// that had nothing to report for it, and nothing downstream can tell the two
// apart: the UID never reaches KnownUIDs, it is never listed or fetched, no
// error is recorded, and HIGHESTMODSEQ still advances past it. No later run
// has a reason to ask about it again, so the message is lost for good.
//
// Only UIDs at or above the previous UIDNEXT can be checked by this arithmetic.
// A message with a UID that high was appended after the last run read UIDNEXT,
// so its mod-sequence is above the one this fetch asked about and the server was
// obliged to report it. refreshExistingQresyncChanges separately checks UIDs
// below that mark because UIDNEXT cannot reveal an omitted flag change there.
//
// UIDs are handed out in sequence, so the growth in UIDNEXT is exactly how
// many were assigned since the last run, and each of them has to come back
// either as changed or as vanished. When that many are accounted for the
// response is complete by arithmetic alone and nothing is asked of the server:
// the ordinary case of new mail arriving costs nothing, which is what QRESYNC
// is for.
//
// Only a shortfall is worth a question, and then the question goes to UID
// SEARCH, which is independent of the FETCH that misbehaved.
//
// Neither the message count nor the size of KnownUIDs appears here. KnownUIDs
// is read back from stored memberships, so it drifts from the server in both
// directions -- short when an earlier run failed to ingest something, long
// when messages left without the server reporting VANISHED -- and drift in the
// second direction hides exactly the omission this is looking for.
func (c *Client) verifyQresyncCoverage(
	ctx context.Context,
	mailbox string,
	prior FolderState,
	currentUIDNext uint32,
	changedSet, vanishedSet map[imap.UID]struct{},
) error {
	priorUIDValidity := c.selectedUIDValidity
	if currentUIDNext <= prior.UIDNext {
		return nil
	}
	// Unsigned throughout: prior.UIDNext is below currentUIDNext here, so the
	// difference is a real count, and int is 32 bits wide on a 32-bit build.
	assigned := currentUIDNext - prior.UIDNext

	// Only UIDs inside the assigned span count. A report about a UID at or
	// above the current UIDNEXT names a message the server has not assigned
	// yet, and letting it count would let one such report stand in for a real
	// message the response left out.
	inAssignedSpan := func(uid imap.UID) bool {
		return uint32(uid) >= prior.UIDNext && uint32(uid) < currentUIDNext
	}
	// Count the union. The check runs before the caller removes vanished UIDs
	// from the changed set, so a UID reported both ways is in both sets, and
	// counting it twice lets one report account for two assigned UIDs.
	accounted := uint32(0)
	for uid := range changedSet {
		if inAssignedSpan(uid) {
			accounted++
		}
	}
	for uid := range vanishedSet {
		if _, alsoChanged := changedSet[uid]; alsoChanged {
			continue
		}
		if inAssignedSpan(uid) {
			accounted++
		}
	}
	if accounted >= assigned {
		return nil
	}

	present, err := c.enumerateMailbox(ctx, mailbox, imap.UID(prior.UIDNext))
	if err != nil {
		return fmt.Errorf("QRESYNC coverage search in %q: %w", mailbox, err)
	}
	// enumerateMailbox reconnects on a network error, and a reconnect clears
	// the ENABLE. Every mailbox after this one would then ask for VANISHED on a
	// connection that never enabled QRESYNC. This costs nothing when the
	// connection survived, and fails the mailbox when the new one cannot enable
	// it, which the caller answers with a full enumeration.
	if !c.enableQresync(ctx) {
		return fmt.Errorf(
			"QRESYNC unavailable after the coverage search in %q", mailbox)
	}
	// The reconnect also reselects the mailbox, and the mailbox it selects may
	// be a different one wearing the same name. A delta built under the old
	// epoch describes UIDs that no longer mean what they meant, so the mailbox
	// has to be enumerated in full instead.
	if c.selectedUIDValidity != priorUIDValidity {
		return fmt.Errorf(
			"QRESYNC %q changed UIDVALIDITY from %d to %d during the coverage search",
			mailbox, priorUIDValidity, c.selectedUIDValidity)
	}
	for _, uid := range present {
		// "UID SEARCH UID n:*" returns the last message even when n is past
		// it, so a UID below the high water mark here is an artefact of the
		// search and not a new message. RFC 3501 6.4.8.
		if uint32(uid) < prior.UIDNext {
			continue
		}
		if _, changed := changedSet[uid]; changed {
			continue
		}
		if _, vanished := vanishedSet[uid]; vanished {
			continue
		}
		return fmt.Errorf(
			"QRESYNC %q left UID %d out of the CHANGEDSINCE response", mailbox, uid)
	}
	return nil
}
