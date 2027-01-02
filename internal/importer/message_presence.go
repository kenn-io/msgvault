package importer

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"

	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/textutil"
)

// isMailStoreSourceType reports whether a source is imported from a mail store
// the owner keeps using, so mail absent from it was deleted there. One-time
// exports such as pst and google-groups are left out.
func isMailStoreSourceType(sourceType string) bool {
	switch sourceType {
	case "maildir", "mbox", "eml", "emlx", "apple-mail":
		return true
	default:
		return false
	}
}

// maxListedMessageIDBytes is notmuch's NOTMUCH_MESSAGE_ID_MAX. notmuch lists a
// message with a longer Message-ID under a hash instead.
const maxListedMessageIDBytes = 189

// ErrTooManyMissing reports a listing refused by the maxFraction limit.
var ErrTooManyMissing = errors.New("nothing changed")

// MessagePresenceListing is a parsed listing of Message-IDs still present in a
// mail store.
type MessagePresenceListing struct {
	IDs map[string]struct{}
	// Notmuch reports that the owner says notmuch made the listing. Only such a
	// listing names messages without a Message-ID header. Its lines cannot show
	// that, because a sender can choose any Message-ID.
	Notmuch bool
}

func (l MessagePresenceListing) contains(id string) bool {
	_, ok := l.IDs[id]
	return ok
}

// PresencePlan is what a listing changes in one source.
type PresencePlan struct {
	Source       *store.Source
	Live         int     // messages not yet marked deleted at the source
	Unverifiable int     // live messages a listing may be unable to name; never marked
	Missing      []int64 // live messages whose Message-ID is not in the listing
	Restored     []int64 // marked messages whose Message-ID is listed again
}

// ReadMessageIDs reads one Message-ID per line. Surrounding angle brackets
// and a notmuch "id:" prefix are removed; blank lines are skipped. notmuch says
// that the listing is from notmuch, which starts every line with "id:".
func ReadMessageIDs(r io.Reader, notmuch bool) (MessagePresenceListing, error) {
	listing := MessagePresenceListing{IDs: make(map[string]struct{}), Notmuch: notmuch}
	scanner := bufio.NewScanner(textutil.WithoutUTF8BOM(r))
	scanner.Buffer(make([]byte, 64*1024), 1<<20)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		trimmed, hadPrefix := strings.CutPrefix(line, "id:")
		if notmuch && !hadPrefix {
			return listing, fmt.Errorf("not a notmuch listing: %q does not start with \"id:\"", line)
		}
		if id := presenceKey(trimmed); id != "" {
			listing.IDs[id] = struct{}{}
		}
		if !notmuch && hadPrefix {
			if raw := presenceKey(line); raw != "" {
				listing.IDs[raw] = struct{}{}
			}
		}
	}
	return listing, scanner.Err()
}

// presenceKey normalizes a Message-ID for listing comparison and drops
// internal whitespace, matching notmuch. Literal "<>" (and bracket-only values)
// are preserved because notmuch indexes a malformed "Message-ID: <>" header
// under "<>" verbatim.
func presenceKey(id string) string {
	id = strings.TrimSpace(id)
	if trimmed := strings.Trim(id, "<>"); trimmed != "" {
		id = trimmed
	}
	id = textutil.SanitizeUTF8(id)
	return strings.Join(strings.Fields(id), "")
}

func matchesFastPath(m store.SourceMessagePresence, id string, listed MessagePresenceListing) bool {
	if id == "" {
		return false
	}
	if listed.contains(id) {
		return true
	}
	return len(id) > maxListedMessageIDBytes &&
		!strings.ContainsRune(m.RFC822MessageID, '\uFFFD') &&
		listed.contains(notmuchCompressedID(id))
}

func needsRawPresenceCheck(m store.SourceMessagePresence, key string) bool {
	storedID := m.RFC822MessageID
	return key == "" ||
		m.NoSubject ||
		len(key) > maxListedMessageIDBytes ||
		len(storedID) > maxListedMessageIDBytes ||
		strings.ContainsRune(storedID, '\uFFFD') ||
		strings.Contains(storedID, "=?") ||
		strings.ContainsAny(storedID, "<>(")
}

// PlanMissingByMessageID compares a file-imported source with a complete
// listing of the Message-IDs it still holds. It changes nothing. It returns
// ErrTooManyMissing with the plan when more than maxFraction of the live
// messages are missing, so a truncated listing cannot mark everything.
func PlanMissingByMessageID(ctx context.Context, st *store.Store, sourceID int64, listed MessagePresenceListing, maxFraction float64) (PresencePlan, error) {
	var plan PresencePlan
	if math.IsNaN(maxFraction) || maxFraction <= 0 || maxFraction > 1 {
		return plan, fmt.Errorf("--max-fraction must be in (0, 1], got %g", maxFraction)
	}
	src, err := st.GetSourceByIDContext(ctx, sourceID)
	if err != nil {
		return plan, fmt.Errorf("load source %d: %w", sourceID, err)
	}
	if src == nil {
		return plan, fmt.Errorf("source %d not found", sourceID)
	}
	if !isMailStoreSourceType(src.SourceType) {
		return plan, fmt.Errorf("source %d has type %q; mark-missing supports only Maildir, mbox, EML, and Apple Mail sources", sourceID, src.SourceType)
	}
	plan.Source = src
	messages, err := st.ListSourceMessagePresence(ctx, sourceID)
	if err != nil {
		return plan, err
	}

	// Collect messages whose stored RFC822 Message-ID did not match on the
	// fast path and may be named differently by notmuch (missing/malformed
	// header, >189-byte ID, non-UTF-8 bytes stored as U+FFFD, RFC 2047 word,
	// or header comments), or not at all (no From, To, or Subject).
	var pendingRawIDs []int64
	for _, m := range messages {
		id := presenceKey(m.RFC822MessageID)
		if matchesFastPath(m, id, listed) {
			continue
		}
		if needsRawPresenceCheck(m, id) {
			pendingRawIDs = append(pendingRawIDs, m.ID)
		}
	}

	var rawIDs map[int64]rawPresenceIDs
	var rawHashes map[int64]string
	if len(pendingRawIDs) > 0 {
		rawIDs = make(map[int64]rawPresenceIDs, len(pendingRawIDs))
		if src.SourceType == "maildir" {
			rawHashes = make(map[int64]string, len(pendingRawIDs))
		}
		err := st.StreamDecodedMessageRawContext(ctx, pendingRawIDs, func(msgID int64, raw []byte) {
			rawIDs[msgID] = deriveNotmuchIDs(raw)
			if rawHashes != nil {
				sum := sha256.Sum256(raw)
				rawHashes[msgID] = "maildir-" + hex.EncodeToString(sum[:])
			}
		})
		if err != nil {
			return plan, err
		}
	}

	for _, m := range messages {
		id := presenceKey(m.RFC822MessageID)
		inListing := matchesFastPath(m, id, listed)
		unverifiable := false
		if !inListing && needsRawPresenceCheck(m, id) {
			r, ok := rawIDs[m.ID]
			switch {
			case !ok:
				// Raw MIME is unavailable, so we cannot work out what the
				// listing calls this message.
				unverifiable = true
			case r.matches(listed):
				inListing = true
			case !r.isMail:
				// notmuch leaves this file out of its listing.
				unverifiable = true
			case !listed.Notmuch && (!r.hasHeader || id == ""):
				// A plain Message-ID listing cannot name messages without a
				// usable Message-ID header.
				unverifiable = true
			case !r.hasHeader && (src.SourceType != "maildir" || m.SourceMessageID != rawHashes[m.ID]):
				// notmuch hashes the on-disk file, which matches raw only for
				// uncompressed Maildir files stored unchanged.
				unverifiable = true
			}
		}
		if m.DeletedAtSource {
			if inListing {
				plan.Restored = append(plan.Restored, m.ID)
			}
			continue
		}
		plan.Live++
		switch {
		case inListing:
		case unverifiable:
			plan.Unverifiable++
		default:
			plan.Missing = append(plan.Missing, m.ID)
		}
	}
	if float64(len(plan.Missing)) > maxFraction*float64(plan.Live) {
		return plan, fmt.Errorf("%w: %d of %d live messages are missing from the listing (more than %.1f%%); "+
			"check the listing, or raise --max-fraction", ErrTooManyMissing, len(plan.Missing), plan.Live, 100*maxFraction)
	}
	return plan, nil
}

// Apply marks the missing messages deleted at the source and clears the mark
// on the restored ones.
func (p PresencePlan) Apply(ctx context.Context, st *store.Store) error {
	if err := st.SetMessagesDeletedFromSourceByID(ctx, p.Restored, false); err != nil {
		return fmt.Errorf("clear deleted mark: %w", err)
	}
	if err := st.SetMessagesDeletedFromSourceByID(ctx, p.Missing, true); err != nil {
		return fmt.Errorf("mark missing messages deleted: %w", err)
	}
	return nil
}
