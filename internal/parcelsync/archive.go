package parcelsync

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"go.kenn.io/msgvault/internal/apiimport"
	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/mailrecords"
	"go.kenn.io/msgvault/internal/messageimport"
	"go.kenn.io/msgvault/internal/store"
)

const (
	statusMessageType = "parcel_delivery"
	eventMessageType  = "parcel_event"
	// Increment whenever the stored Parcel representation changes semantics.
	storedVersion = 2
)

var carrierCodePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// packageKey is shared by the current delivery message, its conversation,
// and event keys. One number used by two carriers does
// not make their deliveries the same package.
func packageKey(carrier, tracking string) string {
	return carrier + ":" + normalizeTracking(tracking)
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

func (s *Syncer) archive(ctx context.Context, st *store.Store, source *store.Source, run int64, state *resumeState, summary *Summary) error {
	writer := messageimport.NewWriter(st, source, messageimport.WithOptionalSentAt())
	var collected error
	for ; state.Next < len(state.Deliveries); state.Next++ {
		if err := stopError(ctx); err != nil {
			return errors.Join(collected, err)
		}
		err := s.archiveItem(ctx, st, writer, source.ID, run, state, state.Deliveries[state.Next], summary)
		collected = errors.Join(collected, err)
		if stopped(ctx, err) {
			return collected
		}
	}
	absentErr := archiveAbsent(ctx, st, writer, source.ID, state, summary)
	if !stopped(ctx, absentErr) {
		state.done = true
	}
	return errors.Join(collected, absentErr)
}

// archiveItem archives one delivery. A delivery interrupted by a yield stays
// unseen, so the next pass archives it again.
func (s *Syncer) archiveItem(ctx context.Context, st *store.Store, writer *messageimport.Writer, sourceID, run int64, state *resumeState, item delivery, summary *Summary) error {
	item.CarrierCode = strings.ToLower(strings.TrimSpace(item.CarrierCode))
	item.TrackingNumber = strings.TrimSpace(item.TrackingNumber)
	if !carrierCodePattern.MatchString(item.CarrierCode) || item.TrackingNumber == "" || item.StatusCode == nil {
		summary.Failed++
		return errors.New("delivery from Parcel lacks a carrier, tracking number or status")
	}
	key := packageKey(item.CarrierCode, item.TrackingNumber)
	if state.Seen[key] {
		summary.Skipped++
		return nil
	}
	err := s.archiveDelivery(ctx, st, writer, sourceID, run, key, item, state.matching(key), summary)
	if !stopped(ctx, err) {
		state.Seen[key] = true
	}
	return err
}

func (s *Syncer) archiveDelivery(ctx context.Context, st *store.Store, writer *messageimport.Writer, sourceID, run int64, key string, item delivery, match *matchState, summary *Summary) error {
	observedAt := s.now().UTC().Truncate(time.Second)
	var earliest time.Time
	for _, scan := range item.Events {
		if when, err := parseParcelTime(scan.Date, s.loc); err == nil && (earliest.IsZero() || when.Before(earliest)) {
			earliest = when
		}
	}
	if !earliest.IsZero() {
		observedAt = earliest.UTC()
	}
	current := deliveryMessage(key, item, observedAt, s.loc)
	ids := []string{key}
	for _, scan := range item.Events {
		ids = append(ids, scanID(key, scan))
	}
	prior, err := st.StoredMessagesContext(ctx, sourceID, messageimport.RawFormat, ids)
	if err != nil {
		summary.Failed++
		return fmt.Errorf("read archived Parcel messages: %w", err)
	}
	stored := prior[key]
	currentIDs := make(map[int64]bool, len(prior))
	for _, message := range prior {
		currentIDs[message.ID] = true
	}
	previous, err := readStored(stored, statusMessageType)
	if err != nil {
		summary.Failed++
		return fmt.Errorf("%s: %w", key, err)
	}
	if stored.SentAt.Valid {
		current.SentAt = stored.SentAt.Time.UTC().Format(time.RFC3339Nano)
	}
	refs, linkErr := shipmentReferences(ctx, st, item, previous, match)
	if err := ctx.Err(); err != nil {
		return err
	}
	if jobctx.PreemptionRequested(ctx) {
		return jobctx.ErrYieldedToWaiter
	}
	var collected error
	if linkErr != nil {
		summary.Failed++
		collected = errors.Join(collected, linkErr)
	}
	current.Related = refs
	result, err := writer.Write(ctx, current)
	currentIDs[result.MessageID] = true
	if err == nil || result.Changed {
		countWrite(result, summary)
	}
	if err != nil {
		summary.Failed++
		return errors.Join(collected, fmt.Errorf("archive Parcel delivery %s: %w", key, err))
	}
	for _, scan := range item.Events {
		if err := ctx.Err(); err != nil {
			return errors.Join(collected, err)
		}
		if jobctx.PreemptionRequested(ctx) {
			return errors.Join(collected, jobctx.ErrYieldedToWaiter)
		}
		id := scanID(key, scan)
		_, err := readStored(prior[id], eventMessageType)
		if err == nil {
			message := eventMessage(current, scan, s.loc)
			message.Related = refs
			var result apiimport.Write
			result, err = writer.Write(ctx, message)
			currentIDs[result.MessageID] = true
			if err == nil || result.Changed {
				countWrite(result, summary)
			}
		}
		if err != nil {
			summary.Failed++
			collected = errors.Join(collected, fmt.Errorf("archive Parcel scan %s: %w", id, err), st.RecordSyncRunItemContext(ctx, store.SyncRunItem{SyncRunID: run, SourceMessageID: id, Phase: "ingest", Status: store.SyncRunItemStatusError, ErrorKind: "archive_error", ErrorMessage: err.Error()}))
		}
	}
	return errors.Join(collected, relinkScans(ctx, st, writer, sourceID, key, refs, currentIDs, summary))
}

// archiveAbsent links new mail to archived deliveries Parcel no longer returns.
func archiveAbsent(ctx context.Context, st *store.Store, writer *messageimport.Writer, sourceID int64, state *resumeState, summary *Summary) error {
	var collected error
	for {
		batch, err := st.ScanArchivedRawMessagesContext(ctx, sourceID, messageimport.RawFormat, state.AfterID, 100)
		if err != nil || len(batch) == 0 {
			return errors.Join(collected, err)
		}
		for _, row := range batch {
			if err := stopError(ctx); err != nil {
				return errors.Join(collected, err)
			}
			err := archiveAbsentRow(ctx, st, writer, sourceID, row, state, summary)
			collected = errors.Join(collected, err)
			if stopped(ctx, err) {
				return collected
			}
			state.AfterID = row.MessageID
		}
	}
}

func archiveAbsentRow(ctx context.Context, st *store.Store, writer *messageimport.Writer, sourceID int64, row store.ArchivedRawMessage, state *resumeState, summary *Summary) error {
	message, err := readStored(store.StoredMessage{ID: row.MessageID, Raw: row.RawData}, statusMessageType)
	if err != nil {
		return nil //nolint:nilerr // An archived row that isn't a readable Parcel delivery has nothing to relink.
	}
	tracking, _ := message.Metadata["tracking_number"].(string)
	if tracking == "" || row.SourceMessageID != message.ExternalID || state.Seen[message.ExternalID] {
		return nil
	}
	refs, err := shipmentReferences(ctx, st, delivery{TrackingNumber: tracking}, message, state.matching(message.ExternalID))
	if err == nil {
		err = relink(ctx, writer, message, refs, summary)
	}
	if err == nil {
		err = relinkScans(ctx, st, writer, sourceID, message.ExternalID, refs, map[int64]bool{row.MessageID: true}, summary)
	}
	if err != nil {
		summary.Failed++
		return fmt.Errorf("archive Parcel delivery %s: %w", message.ExternalID, err)
	}
	return nil
}

// relinkScans refreshes archived scans Parcel omitted, so later dispatch mail
// is linked to every scan.
func relinkScans(ctx context.Context, st *store.Store, writer *messageimport.Writer, sourceID int64, key string, refs []messageimport.MessageReference, skip map[int64]bool, summary *Summary) error {
	var collected error
	for afterID := int64(0); ; {
		batch, err := st.ScanArchivedRawMessagesForConversation(ctx, sourceID, key, messageimport.RawFormat, afterID, 100)
		if err != nil {
			return errors.Join(collected, fmt.Errorf("read archived Parcel scans: %w", err))
		}
		if len(batch) == 0 {
			return collected
		}
		for _, row := range batch {
			if err := ctx.Err(); err != nil {
				return errors.Join(collected, err)
			}
			if jobctx.PreemptionRequested(ctx) {
				return errors.Join(collected, jobctx.ErrYieldedToWaiter)
			}
			afterID = row.MessageID
			if skip[row.MessageID] {
				continue
			}
			message, err := readStored(store.StoredMessage{ID: row.MessageID, Raw: row.RawData}, eventMessageType)
			if err == nil && row.SourceMessageID == message.ExternalID {
				err = relink(ctx, writer, message, refs, summary)
			}
			if err != nil {
				summary.Failed++
				collected = errors.Join(collected, fmt.Errorf("archive Parcel scan %d: %w", row.MessageID, err))
			}
		}
	}
}

// missingRefs returns the refs a stored message does not link yet.
func missingRefs(related, refs []messageimport.MessageReference) []messageimport.MessageReference {
	return slices.DeleteFunc(slices.Clone(refs), func(ref messageimport.MessageReference) bool {
		return slices.Contains(related, ref)
	})
}

func relink(ctx context.Context, writer *messageimport.Writer, message messageimport.ImportedMessage, refs []messageimport.MessageReference, summary *Summary) error {
	missing := missingRefs(message.Related, refs)
	if len(missing) == 0 {
		return nil
	}
	message.Related = append(message.Related, missing...)
	result, err := writer.Write(ctx, message)
	if err == nil || result.Changed {
		countWrite(result, summary)
	}
	return err
}

func deliveryMessage(key string, item delivery, observedAt time.Time, loc *time.Location) messageimport.ImportedMessage {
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
	if expected := parcelExpected(item.TimestampExpected, item.DateExpected, loc); expected != "" {
		fields["expected_arrival_after"] = expected
	}
	if expected := parcelExpected(item.TimestampExpectedEnd, item.DateExpectedEnd, loc); expected != "" {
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
			"writer_version": storedVersion,
			"carrier":        item.CarrierCode, "tracking_number": item.TrackingNumber,
			"status_code": *item.StatusCode, "date_expected": item.DateExpected, "date_expected_end": item.DateExpectedEnd,
			"timestamp_expected": item.TimestampExpected, "timestamp_expected_end": item.TimestampExpectedEnd,
		},
	}
}

func scanID(key string, scan event) string {
	return key + ":event:" + hashParts(scan.Date, scan.Description, scan.Location, scan.Additional)[:16]
}

func eventMessage(current messageimport.ImportedMessage, scan event, loc *time.Location) messageimport.ImportedMessage {
	fields := current.Records[0].Fields
	var sentAt string
	if when, err := parseParcelTime(scan.Date, loc); err == nil {
		sentAt = when.UTC().Format(time.RFC3339Nano)
	}
	return messageimport.ImportedMessage{
		ExternalID:   scanID(current.ExternalID, scan),
		MessageType:  eventMessageType,
		Conversation: current.Conversation,
		Sender:       messageimport.MessageImportSender{ID: "carrier:" + fields["carrier"], Name: fields["carrier"]},
		Title:        scan.Description,
		BodyText: strings.TrimSpace(strings.Join([]string{
			scan.Date, scan.Location, scan.Additional, fields["carrier"] + " " + fields["tracking_number"],
		}, "\n")),
		SentAt: sentAt,
		Metadata: map[string]any{
			"writer_version": storedVersion,
			"carrier":        fields["carrier"], "tracking_number": fields["tracking_number"],
			"date": scan.Date, "location": scan.Location, "additional": scan.Additional,
		},
	}
}

func parseParcelTime(value string, loc *time.Location) (time.Time, error) {
	if t, err := parseParcelTimestamp(value, loc); err == nil {
		return t, nil
	}
	if loc == nil {
		loc = time.Local
	}
	return parseParcelDate(value, loc)
}

func parseParcelTimestamp(value string, loc *time.Location) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339, value); err == nil {
		return t, nil
	}
	if loc == nil {
		loc = time.Local
	}
	for _, layout := range []string{"January 2, 2006 15:04", "January 2, 2006 3:04 PM", "Jan 2, 2006 15:04", time.DateTime, "2006-01-02 15:04", "2006-01-02T15:04:05"} {
		if t, err := time.ParseInLocation(layout, value, loc); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("unrecognized Parcel timestamp %q", value)
}

func parseParcelDate(value string, loc *time.Location) (time.Time, error) {
	for _, layout := range []string{time.DateOnly, "January 2, 2006"} {
		if t, err := time.ParseInLocation(layout, value, loc); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("unrecognized Parcel date %q", value)
}

func parcelExpected(timestamp int64, local string, loc *time.Location) string {
	if timestamp != 0 {
		return time.Unix(timestamp, 0).UTC().Format(time.RFC3339)
	}
	if date, err := parseParcelDate(local, time.UTC); err == nil {
		return date.Format(time.DateOnly)
	}
	if t, err := parseParcelTimestamp(local, loc); err == nil {
		return t.UTC().Format(time.RFC3339)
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
