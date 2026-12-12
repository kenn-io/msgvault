package parcelsync

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"strings"
	"time"
	"unicode"

	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/mailrecords"
	"go.kenn.io/msgvault/internal/messageimport"
	"go.kenn.io/msgvault/internal/store"
)

const (
	statusMessageType = "parcel_delivery"
	eventMessageType  = "parcel_event"
)

var carrierCodePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// packageKey is shared by the current delivery message, its conversation,
// event keys and enrollment receipts. One number used by two carriers does
// not make their deliveries the same package.
func packageKey(carrier, tracking string) string {
	return "delivery:" + hashParts(carrier, normalizeTracking(tracking))
}

func hashParts(parts ...string) string {
	return fmt.Sprintf("%x", sha256.Sum256(fmt.Appendf(nil, "%q", parts)))
}

func normalizeTracking(tracking string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) {
			return -1
		}
		return unicode.ToUpper(r)
	}, tracking)
}

func (s *Syncer) archive(ctx context.Context, st *store.Store, source *store.Source, run int64, deliveries []delivery, summary *Summary) (map[string]bool, error) {
	writer := messageimport.NewWriter(st, source)
	mailSourceID, collected := s.correlationMailSource(ctx, st, source.Identifier)
	known := make(map[string]bool, len(deliveries))
	byKey := make(map[string]delivery, len(deliveries))
	keys := make([]string, 0, len(deliveries))
	conflicts := make(map[string]bool)
	observedAt := s.now().UTC().Truncate(time.Second)
	for _, item := range deliveries {
		if err := ctx.Err(); err != nil {
			return nil, errors.Join(collected, err)
		}
		if jobctx.PreemptionRequested(ctx) {
			return nil, errors.Join(collected, jobctx.ErrYieldedToWaiter)
		}
		item.CarrierCode = strings.ToLower(strings.TrimSpace(item.CarrierCode))
		item.TrackingNumber = strings.TrimSpace(item.TrackingNumber)
		if !carrierCodePattern.MatchString(item.CarrierCode) || item.TrackingNumber == "" || item.StatusCode == nil {
			summary.Failed++
			collected = errors.Join(collected, errors.New("Parcel returned a delivery missing its carrier, tracking number or status"))
			continue
		}
		key := packageKey(item.CarrierCode, item.TrackingNumber)
		if prior, ok := byKey[key]; ok {
			if !reflect.DeepEqual(prior, item) {
				conflicts[key] = true
			}
			continue
		}
		byKey[key] = item
		keys = append(keys, key)
	}
	for _, key := range keys {
		if jobctx.PreemptionRequested(ctx) {
			return nil, errors.Join(collected, jobctx.ErrYieldedToWaiter)
		}
		if conflicts[key] {
			summary.Failed++
			collected = errors.Join(collected, errors.New("Parcel returned conflicting rows for a delivery"))
			continue
		}
		known[key] = true
		if err := archiveDelivery(ctx, st, writer, source.ID, mailSourceID, key, byKey[key], observedAt, summary); err != nil {
			summary.Failed++
			collected = errors.Join(collected, err, st.RecordSyncRunItemContext(ctx, store.SyncRunItem{
				SyncRunID: run, SourceMessageID: key, Phase: "ingest", Status: store.SyncRunItemStatusError,
				ErrorKind: "archive_error", ErrorMessage: "Could not archive a Parcel delivery or its scans",
			}))
		}
	}
	return known, collected
}

func archiveDelivery(ctx context.Context, st *store.Store, writer *messageimport.Writer, sourceID, mailSourceID int64, key string, item delivery, observedAt time.Time, summary *Summary) error {
	current := deliveryMessage(key, item, observedAt)
	messages := make([]messageimport.ImportedMessage, 0, len(item.Events)+1)
	seen := make(map[string]bool, len(item.Events))
	for _, scan := range item.Events {
		message := eventMessage(current, scan, observedAt)
		if !seen[message.ExternalID] {
			messages = append(messages, message)
			seen[message.ExternalID] = true
		}
	}
	// Write the snapshot last, so it supplies the final conversation title.
	messages = append(messages, current)
	keys := make([]string, 0, len(messages))
	for _, message := range messages {
		keys = append(keys, message.ExternalID)
	}
	prior, err := st.StoredMessagesContext(ctx, sourceID, messageimport.RawFormat, keys)
	if err != nil {
		return fmt.Errorf("read archived Parcel messages: %w", err)
	}
	refs, linkErr := shipmentReferences(ctx, st, mailSourceID, item, prior[current.ExternalID].Raw)
	messages[len(messages)-1].Related = refs
	for _, message := range messages {
		stored := prior[message.ExternalID]
		if message.MessageType == eventMessageType && len(stored.Raw) != 0 {
			// Scans are immutable observations, including after a delivery rename.
			summary.Skipped++
			continue
		}
		if stored.SentAt.Valid && message.SentAt == observedAt.Format(time.RFC3339Nano) {
			message.SentAt = stored.SentAt.Time.UTC().Format(time.RFC3339Nano)
		}
		result, err := writer.Write(ctx, message)
		if err == nil || result.Changed {
			countWrite(result, summary)
		}
		if err != nil {
			return fmt.Errorf("archive Parcel message: %w", err)
		}
	}
	return linkErr
}

func deliveryMessage(key string, item delivery, observedAt time.Time) messageimport.ImportedMessage {
	status := parcelStatus(*item.StatusCode)
	label := item.CarrierCode + " " + item.TrackingNumber
	title := strings.TrimSpace(item.Description)
	if title == "" {
		title = label
	}
	fields := map[string]string{
		"carrier": item.CarrierCode, "tracking_number": item.TrackingNumber, "status": status,
	}
	body := []string{strings.ReplaceAll(status, "_", " "), label}
	if expected := parcelExpected(item.TimestampExpected, item.DateExpected); expected != "" {
		fields["expected_arrival_after"] = expected
	}
	if expected := parcelExpected(item.TimestampExpectedEnd, item.DateExpectedEnd); expected != "" {
		fields["expected_arrival_before"] = expected
	}
	if item.DateExpected != "" || fields["expected_arrival_after"] != "" {
		date := item.DateExpected
		if date == "" {
			date = fields["expected_arrival_after"]
		}
		body = append(body, "Expected: "+date)
	}
	if item.DateExpectedEnd != "" || fields["expected_arrival_before"] != "" {
		date := item.DateExpectedEnd
		if date == "" {
			date = fields["expected_arrival_before"]
		}
		body = append(body, "Expected window ends: "+date)
	}
	return messageimport.ImportedMessage{
		ExternalID: key, MessageType: statusMessageType,
		Conversation: messageimport.MessageImportConversation{ExternalID: key, Title: title},
		Sender:       messageimport.MessageImportSender{ID: "parcel", Name: "Parcel"},
		Title:        title, BodyText: strings.Join(body, "\n"), SentAt: observedAt.Format(time.RFC3339Nano),
		Records: []mailrecords.ImportedRecord{{Type: "ParcelDelivery", Fields: fields}},
		Metadata: map[string]any{
			"carrier": item.CarrierCode, "tracking_number": item.TrackingNumber,
			"status_code": *item.StatusCode, "date_expected": item.DateExpected, "date_expected_end": item.DateExpectedEnd,
			"timestamp_expected": item.TimestampExpected, "timestamp_expected_end": item.TimestampExpectedEnd,
		},
	}
}

func eventMessage(current messageimport.ImportedMessage, scan event, observedAt time.Time) messageimport.ImportedMessage {
	fields := current.Records[0].Fields
	when, err := time.Parse(time.RFC3339, scan.Date)
	if err != nil {
		// Parcel commonly omits the event timezone. Preserve its original text and
		// use the first archive observation for the required sortable instant.
		when = observedAt
	}
	return messageimport.ImportedMessage{
		ExternalID:   current.ExternalID + ":event:" + hashParts(scan.Date, scan.Description, scan.Location, scan.Additional),
		MessageType:  eventMessageType,
		Conversation: current.Conversation,
		Sender:       messageimport.MessageImportSender{ID: "carrier:" + fields["carrier"], Name: fields["carrier"]},
		Title:        scan.Description,
		BodyText: strings.TrimSpace(strings.Join([]string{
			scan.Date, scan.Location, scan.Additional, fields["carrier"] + " " + fields["tracking_number"],
		}, "\n")),
		SentAt: when.UTC().Format(time.RFC3339Nano),
		Metadata: map[string]any{
			"carrier": fields["carrier"], "tracking_number": fields["tracking_number"],
			"date": scan.Date, "location": scan.Location, "additional": scan.Additional,
		},
	}
}

func parcelExpected(timestamp int64, local string) string {
	if timestamp != 0 {
		if instant := time.Unix(timestamp, 0).UTC(); instant.Year() >= 1 && instant.Year() <= 9999 {
			return instant.Format(time.RFC3339)
		}
	}
	if _, err := time.Parse(time.DateOnly, local); err == nil {
		return local
	}
	if _, err := time.Parse(time.RFC3339, local); err == nil {
		return local
	}
	return ""
}

func parcelStatus(code int) string {
	statuses := [...]string{
		"delivered", "frozen", "in_transit", "available_for_pickup", "out_for_delivery",
		"not_found", "failed_delivery_attempt", "exception", "label_created",
	}
	if code < 0 || code >= len(statuses) {
		return "unknown"
	}
	return statuses[code]
}
