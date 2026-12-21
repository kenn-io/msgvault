package importer

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"

	"go.kenn.io/msgvault/internal/store"
)

func isFileMailSourceType(sourceType string) bool {
	switch sourceType {
	case "maildir", "mbox", "eml", "emlx", "apple-mail", "hey", "google-groups", "pst":
		return true
	default:
		return false
	}
}

// PresenceOptions configures MarkMissingByMessageID.
type PresenceOptions struct {
	DryRun bool
	// MaxFraction refuses to mark more than this share of the source's live
	// messages in one run, so a truncated listing cannot tombstone everything.
	MaxFraction float64
}

// ErrTooManyMissing reports a run refused by PresenceOptions.MaxFraction.
var ErrTooManyMissing = errors.New("nothing changed")

// PresenceResult reports what a reconciliation found and did.
type PresenceResult struct {
	Live        int // messages not yet marked deleted at the source
	NoMessageID int // live messages without a Message-ID; never marked
	Missing     int // live messages whose Message-ID is not in the listing
	Restored    int // marked messages whose Message-ID is listed again
}

// ReadMessageIDs reads one Message-ID per line. Surrounding angle brackets
// and a notmuch "id:" prefix are removed; blank lines are skipped.
func ReadMessageIDs(r io.Reader) (map[string]struct{}, error) {
	ids := make(map[string]struct{})
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 1<<20)
	for scanner.Scan() {
		if id := listedMessageID(scanner.Text()); id != "" {
			ids[id] = struct{}{}
		}
	}
	return ids, scanner.Err()
}

// listedMessageID normalizes a listing line the way imports store Message-IDs.
func listedMessageID(s string) string {
	return normalizeMessageID(strings.TrimPrefix(strings.TrimSpace(s), "id:"))
}

// MarkMissingByMessageID marks messages of a file-imported source as deleted
// at the source when their Message-ID is absent from a complete listing of
// what the source still holds, and clears the mark when one is listed again.
func MarkMissingByMessageID(ctx context.Context, st *store.Store, sourceID int64, listed map[string]struct{}, opts PresenceOptions) (PresenceResult, error) {
	var result PresenceResult
	if math.IsNaN(opts.MaxFraction) || opts.MaxFraction <= 0 || opts.MaxFraction > 1 {
		return result, fmt.Errorf("--max-fraction must be in (0, 1], got %g", opts.MaxFraction)
	}
	src, err := st.GetSourceByIDContext(ctx, sourceID)
	if err != nil {
		return result, fmt.Errorf("load source %d: %w", sourceID, err)
	}
	if src == nil {
		return result, fmt.Errorf("source %d not found", sourceID)
	}
	if !isFileMailSourceType(src.SourceType) {
		return result, fmt.Errorf("source %d has type %q; mark-missing only supports file-imported mail sources", sourceID, src.SourceType)
	}
	messages, err := st.ListSourceMessagePresence(ctx, sourceID)
	if err != nil {
		return result, err
	}
	present := make(map[string]struct{}, len(messages))
	var restore []string
	for _, m := range messages {
		_, inListing := listed[normalizeMessageID(m.RFC822MessageID)]
		switch {
		case m.DeletedAtSource:
			if m.RFC822MessageID != "" && inListing {
				restore = append(restore, m.SourceMessageID)
				present[m.SourceMessageID] = struct{}{}
			}
			continue
		case m.RFC822MessageID == "":
			result.NoMessageID++
			present[m.SourceMessageID] = struct{}{}
		case inListing:
			present[m.SourceMessageID] = struct{}{}
		default:
			result.Missing++
		}
		result.Live++
	}
	result.Restored = len(restore)
	if float64(result.Missing) > opts.MaxFraction*float64(result.Live) {
		return result, fmt.Errorf("%w: %d of %d live messages are missing from the listing (more than %.1f%%); "+
			"check the listing, or raise --max-fraction", ErrTooManyMissing, result.Missing, result.Live, 100*opts.MaxFraction)
	}
	if opts.DryRun {
		return result, nil
	}
	if len(restore) > 0 {
		if err := st.ClearMessagesDeletedFromSourceBatchContext(ctx, sourceID, restore); err != nil {
			return result, fmt.Errorf("clear deleted mark: %w", err)
		}
	}
	if result.Missing > 0 {
		if _, err := st.ReconcileSourceMessageSnapshot(ctx, sourceID, present); err != nil {
			return result, err
		}
	}
	return result, nil
}
