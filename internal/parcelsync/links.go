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
	if stored.ID != 0 && (len(stored.Raw) == 0 || json.Unmarshal(stored.Raw, &prior, json.RejectUnknownMembers(true)) != nil) {
		return nil, fmt.Errorf("%s: %w", packageKey(item.CarrierCode, item.TrackingNumber), errUnreadableDelivery)
	}
	if prior.URL != "" || prior.BodyMarkdown != "" || prior.BodyHTML != "" || prior.Sender.URL != "" || prior.Sender.Email != "" || prior.Sender.Phone != "" {
		return nil, fmt.Errorf("%s: %w", packageKey(item.CarrierCode, item.TrackingNumber), errUnreadableDelivery)
	}
	for field := range prior.Metadata {
		switch field {
		case "carrier", "tracking_number", "status_code", "date_expected", "date_expected_end", "timestamp_expected", "timestamp_expected_end":
		default:
			return nil, fmt.Errorf("%s: %w", packageKey(item.CarrierCode, item.TrackingNumber), errUnreadableDelivery)
		}
	}
	for _, record := range prior.Records {
		if record.Type != "ParcelDelivery" {
			return nil, fmt.Errorf("%s: %w", packageKey(item.CarrierCode, item.TrackingNumber), errUnreadableDelivery)
		}
		for field := range record.Fields {
			switch field {
			case "carrier", "tracking_number", "status", "expected_arrival_after", "expected_arrival_before":
			default:
				return nil, fmt.Errorf("%s: %w", packageKey(item.CarrierCode, item.TrackingNumber), errUnreadableDelivery)
			}
		}
	}
	refs := prior.Related
	tracking := normalizeTracking(item.TrackingNumber)
	if !strings.ContainsFunc(tracking, unicode.IsDigit) {
		return refs, nil
	}
	ids, total, err := st.SearchMessageIDsFTSContext(ctx, &search.Query{TextTerms: []string{tracking}, MessageTypes: []string{"email"}, IncludeCold: true}, math.MaxInt32)
	if err != nil {
		return refs, fmt.Errorf("find mail for Parcel tracking %s: %w", tracking, err)
	}
	if total > math.MaxInt32 {
		return refs, fmt.Errorf("too many search results for Parcel tracking %s", tracking)
	}
	if strings.ContainsFunc(item.TrackingNumber, unicode.IsSpace) {
		spaced, count, err := st.SearchMessageIDsFTSContext(ctx, &search.Query{TextTerms: []string{item.TrackingNumber}, MessageTypes: []string{"email"}, IncludeCold: true}, math.MaxInt32)
		if err != nil {
			return refs, fmt.Errorf("find mail for Parcel tracking %s: %w", tracking, err)
		}
		if count > math.MaxInt32 {
			return refs, fmt.Errorf("too many search results for Parcel tracking %s", tracking)
		}
		ids = append(ids, spaced...)
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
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
	var parts []string
	for _, r := range tracking {
		parts = append(parts, regexp.QuoteMeta(string(r)))
	}
	pattern := regexp.MustCompile(`(?i)(^|[^\pL\pN])` + strings.Join(parts, `\s*`) + `($|[^\pL\pN])`)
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
