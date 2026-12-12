package parcelsync

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"unicode"

	"go.kenn.io/msgvault/internal/mailrecords"
	"go.kenn.io/msgvault/internal/messageimport"
	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
)

const maxShipmentReferences = 64

func (s *Syncer) correlationMailSource(ctx context.Context, st *store.Store, account string) (int64, error) {
	if s.enrollMailSourceID != 0 {
		// Eligibility for local links does not depend on sending to Parcel.
		// Each candidate is scoped to this active mail source again in the store.
		return s.enrollMailSourceID, nil
	}
	sources, err := st.ListSourcesContext(ctx, "")
	if err != nil {
		return 0, fmt.Errorf("find Parcel mail account: %w", err)
	}
	var matchingSource int64
	for _, source := range sources {
		if !enrollmentMailSource(source.SourceType) || source.MergedIntoSourceID != 0 || source.HistoryOnly {
			continue
		}
		identifier := source.Identifier
		if source.SourceType == "imap" {
			if endpoint, err := url.Parse(identifier); err == nil && endpoint.User != nil {
				identifier = endpoint.User.Username()
			}
		}
		if strings.EqualFold(account, identifier) {
			if matchingSource != 0 {
				// The local source is ambiguous. Never correlate across accounts by default.
				return 0, nil
			}
			matchingSource = source.ID
		}
	}
	return matchingSource, nil
}

func shipmentReferences(ctx context.Context, st *store.Store, mailSourceID int64, item delivery, priorRaw []byte) ([]messageimport.MessageReference, error) {
	var prior messageimport.ImportedMessage
	// Keep earlier mail references when the indexed candidate pool changes.
	if err := json.Unmarshal(priorRaw, &prior); err != nil {
		prior.Related = nil
	}
	refs := prior.Related
	tracking := normalizeTracking(item.TrackingNumber)
	if mailSourceID == 0 || len(refs) >= maxShipmentReferences || !trackingPattern.MatchString(tracking) {
		return refs, nil
	}
	orders := make(map[orderIdentity]bool)
	refs, err := collectMailReferences(ctx, st, mailSourceID, tracking, refs, func(msg *store.APIMessage, records []mailrecords.Record) bool {
		matched, order := packageMailMatch(records, item.CarrierCode, tracking)
		if matched && order != "" && msg.FromEmail != "" {
			orders[orderIdentity{number: order, sender: strings.ToLower(msg.FromEmail)}] = true
		}
		return matched
	})
	if err != nil || len(orders) != 1 || len(refs) >= maxShipmentReferences {
		return refs, err
	}
	for order := range orders {
		return collectMailReferences(ctx, st, mailSourceID, order.number, refs, func(msg *store.APIMessage, records []mailrecords.Record) bool {
			return strings.EqualFold(msg.FromEmail, order.sender) && matchesOrderMail(records, order.number)
		})
	}
	return refs, nil
}

type orderIdentity struct {
	number string
	sender string
}

func findParcelMail(ctx context.Context, st *store.Store, mailSourceID int64, term string) ([]int64, int64, error) {
	const searchCandidates = 128
	return st.SearchMessageIDsQueryContext(ctx, &search.Query{
		AccountIDs: []int64{mailSourceID}, TextTerms: []string{term}, IncludeCold: true,
	}, searchCandidates)
}

func collectMailReferences(ctx context.Context, st *store.Store, mailSourceID int64, term string,
	refs []messageimport.MessageReference, match func(*store.APIMessage, []mailrecords.Record) bool,
) ([]messageimport.MessageReference, error) {
	ids, _, err := findParcelMail(ctx, st, mailSourceID, term)
	if err != nil {
		return refs, fmt.Errorf("find archived mail for a Parcel delivery: %w", err)
	}
	seen := make(map[string]bool, len(refs))
	for _, ref := range refs {
		seen[ref.RFCMessageID] = true
	}
	for _, id := range ids {
		reference, err := st.ParcelMailRFC822ID(ctx, mailSourceID, id)
		if err != nil {
			return refs, err
		}
		reference = mime.NormalizeMessageID(reference)
		if len(reference) == 0 || len(reference) > 512 ||
			strings.ContainsFunc(reference, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
			continue
		}
		msg, err := st.GetMessageContext(ctx, id)
		if errors.Is(err, store.ErrMessageNotFound) {
			continue
		}
		if err != nil {
			return refs, err
		}
		if msg.SourceID != mailSourceID || isVerificationMail(msg) {
			continue
		}
		records := mailrecords.Extract(mailrecords.Input{HTML: msg.BodyHTML, Text: msg.BodyText}).Records
		if !match(msg, records) || seen[reference] {
			continue
		}
		refs = append(refs, messageimport.MessageReference{RFCMessageID: reference})
		seen[reference] = true
		if len(refs) == maxShipmentReferences {
			break
		}
	}
	return refs, nil
}

func packageMailMatch(records []mailrecords.Record, carrier, tracking string) (bool, string) {
	matched := false
	orders := make(map[string]bool)
	for _, record := range records {
		if record.Type != "ParcelDelivery" || record.Source != "json_ld" {
			continue
		}
		claimedTracking, _ := record.Fields["tracking_number"].Value.(string)
		if normalizeTracking(claimedTracking) != tracking {
			continue
		}
		claimedCarrier, _ := record.Fields["carrier"].Value.(string)
		if enrollmentCarriers[strings.ToLower(strings.TrimSpace(claimedCarrier))] != carrier {
			return false, ""
		}
		matched = true
		if order, _ := record.Fields["order_number"].Value.(string); order != "" {
			orders[order] = true
		}
	}
	if len(orders) == 1 {
		for order := range orders {
			return matched, order
		}
	}
	return matched, ""
}

func matchesOrderMail(records []mailrecords.Record, orderNumber string) bool {
	matched := false
	for _, record := range records {
		if record.Type == "ParcelDelivery" {
			return false // A sibling package's dispatch is not the order receipt.
		}
		if record.Type == "Order" && record.Fields["order_number"].Value == orderNumber {
			matched = true
		}
	}
	return matched
}
