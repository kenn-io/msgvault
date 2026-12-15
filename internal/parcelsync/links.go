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

var errUnreadableStored = errors.New("stored Parcel message has unreadable raw data")

func readStored(stored store.StoredMessage, kind string) (messageimport.ImportedMessage, error) {
	var prior messageimport.ImportedMessage
	if stored.ID == 0 {
		return prior, nil
	}
	if len(stored.Raw) == 0 || json.Unmarshal(stored.Raw, &prior, json.RejectUnknownMembers(true)) != nil ||
		prior.URL != "" || prior.BodyMarkdown != "" || prior.BodyHTML != "" || prior.Sender.URL != "" || prior.Sender.Email != "" || prior.Sender.Phone != "" {
		return prior, errUnreadableStored
	}
	for field := range prior.Metadata {
		if field == "writer_version" {
			version, ok := prior.Metadata[field].(float64)
			if !ok || version != storedVersion {
				return prior, errUnreadableStored
			}
			continue
		}
		switch kind {
		case statusMessageType:
			switch field {
			case "carrier", "tracking_number", "status_code", "date_expected", "date_expected_end", "timestamp_expected", "timestamp_expected_end":
				continue
			}
		case eventMessageType:
			switch field {
			case "carrier", "tracking_number", "date", "location", "additional":
				continue
			}
		}
		return prior, errUnreadableStored
	}
	for _, record := range prior.Records {
		if kind != statusMessageType || record.Type != "ParcelDelivery" {
			return prior, errUnreadableStored
		}
		for field := range record.Fields {
			switch field {
			case "carrier", "tracking_number", "status", "expected_arrival_after", "expected_arrival_before":
			default:
				return prior, errUnreadableStored
			}
		}
	}
	return prior, nil
}

func shipmentReferences(ctx context.Context, st *store.Store, item delivery, prior messageimport.ImportedMessage) ([]messageimport.MessageReference, error) {
	refs := prior.Related
	tracking := normalizeTracking(item.TrackingNumber)
	forms := []string{item.TrackingNumber}
	if strings.ContainsFunc(item.TrackingNumber, unicode.IsSpace) {
		forms = append(forms, tracking)
	}
	var ids []int64
	for _, form := range forms {
		found, total, err := st.SearchMessageIDsFTSContext(ctx, &search.Query{TextTerms: []string{form}, MessageTypes: []string{"email"}, IncludeCold: true, DeletionScope: search.DeletionScopeAny}, math.MaxInt32)
		if err != nil {
			return refs, fmt.Errorf("find mail for Parcel tracking %s: %w", tracking, err)
		}
		if total > math.MaxInt32 {
			return refs, fmt.Errorf("too many search results for Parcel tracking %s", tracking)
		}
		ids = append(ids, found...)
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
	patterns := make([]string, 0, len(forms))
	for _, form := range forms {
		patterns = append(patterns, regexp.QuoteMeta(form))
	}
	pattern := regexp.MustCompile(`(?i)(^|[^\pL\pN])(?:` + strings.Join(patterns, "|") + `)($|[^\pL\pN])`)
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
