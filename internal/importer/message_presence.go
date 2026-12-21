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

// PresencePlan is what a listing changes in one source.
type PresencePlan struct {
	Source       *store.Source
	Live         int     // messages not yet marked deleted at the source
	Unverifiable int     // live messages a listing may be unable to name; never marked
	Missing      []int64 // live messages whose Message-ID is not in the listing
	Restored     []int64 // marked messages whose Message-ID is listed again
}

// ReadMessageIDs reads one Message-ID per line. Surrounding angle brackets
// and a notmuch "id:" prefix are removed; blank lines are skipped.
func ReadMessageIDs(r io.Reader) (map[string]struct{}, error) {
	ids := make(map[string]struct{})
	scanner := bufio.NewScanner(textutil.WithoutUTF8BOM(r))
	scanner.Buffer(make([]byte, 64*1024), 1<<20)
	for scanner.Scan() {
		if id := presenceKey(strings.TrimPrefix(strings.TrimSpace(scanner.Text()), "id:")); id != "" {
			ids[id] = struct{}{}
		}
	}
	return ids, scanner.Err()
}

// presenceKey drops the whitespace inside a Message-ID, because notmuch does.
func presenceKey(id string) string {
	return strings.Join(strings.Fields(normalizeMessageID(id)), "")
}

// PlanMissingByMessageID compares a file-imported source with a complete
// listing of the Message-IDs it still holds. It changes nothing. It returns
// ErrTooManyMissing with the plan when more than maxFraction of the live
// messages are missing, so a truncated listing cannot mark everything.
func PlanMissingByMessageID(ctx context.Context, st *store.Store, sourceID int64, listed map[string]struct{}, maxFraction float64) (PresencePlan, error) {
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
	for _, m := range messages {
		id := presenceKey(m.RFC822MessageID)
		_, inListing := listed[id]
		if m.DeletedAtSource {
			if inListing {
				plan.Restored = append(plan.Restored, m.ID)
			}
			continue
		}
		plan.Live++
		switch {
		case inListing:
		case id == "" || len(id) > maxListedMessageIDBytes:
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
