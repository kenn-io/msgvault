package parcelsync

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/messageimport"
	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
)

var errUnreadableDelivery = errors.New("stored Parcel delivery has unreadable raw data")

func shipmentReferences(ctx context.Context, st *store.Store, item delivery, stored store.StoredMessage) ([]messageimport.MessageReference, error) {
	var prior messageimport.ImportedMessage
	if stored.ID != 0 && (len(stored.Raw) == 0 || json.Unmarshal(stored.Raw, &prior) != nil) {
		return nil, fmt.Errorf("%s: %w", packageKey(item.CarrierCode, item.TrackingNumber), errUnreadableDelivery)
	}
	refs := prior.Related
	tracking := normalizeTracking(item.TrackingNumber)
	if len(tracking) < 8 || !strings.ContainsFunc(tracking, unicode.IsDigit) {
		return refs, nil
	}
	ids, total, err := st.SearchMessageIDsFTSContext(ctx, &search.Query{TextTerms: []string{tracking}, MessageTypes: []string{"email"}, IncludeCold: true}, math.MaxInt32)
	if err != nil {
		return refs, fmt.Errorf("find mail for Parcel tracking %s: %w", tracking, err)
	}
	if total > math.MaxInt32 {
		return refs, fmt.Errorf("too many search results for Parcel tracking %s", tracking)
	}
	slices.Sort(ids)
	messageIDs, err := st.RFC822MessageIDsContext(ctx, ids)
	if err != nil {
		return refs, fmt.Errorf("read mail IDs for Parcel tracking %s: %w", tracking, err)
	}
	seen := make(map[string]bool, len(refs))
	for _, ref := range refs {
		if ref.RFCMessageID != "" {
			seen[mime.NormalizeMessageID(ref.RFCMessageID)] = true
		}
	}
	pattern := regexp.MustCompile(`(?i)(^|[^\pL\pN])` + regexp.QuoteMeta(tracking) + `($|[^\pL\pN])`)
	var collected error
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return refs, errors.Join(collected, err)
		}
		if jobctx.PreemptionRequested(ctx) {
			return refs, errors.Join(collected, jobctx.ErrYieldedToWaiter)
		}
		ref := mime.NormalizeMessageID(messageIDs[id])
		if ref == "" || seen[ref] {
			continue
		}
		subject, err := st.GetMessageSubjectContext(ctx, id)
		if err == nil && !pattern.MatchString(subject) {
			var body string
			body, err = st.GetMessageBodyText(ctx, id)
			if err == nil && !pattern.MatchString(body) {
				continue
			}
		}
		if err != nil {
			collected = errors.Join(collected, fmt.Errorf("read mail for Parcel tracking %s: %w", tracking, err))
			continue
		}
		refs = append(refs, messageimport.MessageReference{RFCMessageID: ref})
		seen[ref] = true
	}
	slices.SortFunc(refs, func(a, b messageimport.MessageReference) int {
		if n := strings.Compare(a.RFCMessageID, b.RFCMessageID); n != 0 {
			return n
		}
		if n := strings.Compare(a.SourceIdentifier, b.SourceIdentifier); n != 0 {
			return n
		}
		return strings.Compare(a.ExternalID, b.ExternalID)
	})
	return slices.Compact(refs), collected
}
