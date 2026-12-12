package parcelsync

import (
	"context"
	"errors"
	"regexp"
	"strings"

	"go.kenn.io/msgvault/internal/mailrecords"
	"go.kenn.io/msgvault/internal/senderauth"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/verification"
	"golang.org/x/net/html"
)

// Exact name matches for carriers with unambiguous codes and no extra
// required enrollment data in Parcel's documented supported_carriers list.
var enrollmentCarriers = map[string]string{
	"australia post": "au", "canada post": "cp", "dhl express": "dhl",
	"fedex": "fedex", "purolator": "puro", "royal mail": "rm", "ups": "ups", "usps": "usps",
}

var (
	trackingPattern     = regexp.MustCompile(`^[A-Z0-9][A-Z0-9-]{5,47}$`)
	dispatchSubject     = regexp.MustCompile(`(?:^|[^\pL\pN])(has shipped|was shipped|in transit|out for delivery|on its way|on the way|(?:shipping )?label (?:has been )?created|handed (?:off )?to (?:the )?carrier|(?:colis|commande) (?:a été )?expédié(?:e|s|es)?|en cours de livraison|étiquette (?:d'expédition )?créée)(?:$|[^\pL\pN])`)
	closedParcelSubject = regexp.MustCompile(`(?:^|[^\pL\pN])(delivered|cancelled|canceled|returned|livr(?:é|ée|és|ées)|annul(?:é|ée|és|ées)|retourn(?:é|ée|és|ées))(?:$|[^\pL\pN])`)
)

func (s *Syncer) readDispatches(ctx context.Context, st *store.Store, cursor mailCursor, id int64) ([]enrollment, string, error) {
	sent, err := st.ParcelEnrollmentMailSentAt(ctx, cursor.SourceID, id)
	if err != nil || !sent.Valid || !sent.Time.After(cursor.EnabledAt) || sent.Time.After(s.now()) {
		return nil, "", err
	}
	msg, err := st.GetMessageContext(ctx, id)
	if errors.Is(err, store.ErrMessageNotFound) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	if msg.SourceID != cursor.SourceID || !store.IsEmailMessageType(msg.MessageType) || msg.IsFromMe {
		return nil, "", nil
	}
	if isVerificationMail(msg) {
		return nil, "", nil
	}
	dispatches, note := dispatchesFromMail(msg)
	if len(dispatches) == 0 {
		return nil, note, nil
	}
	headers, err := st.MessageHeaderBlockContext(ctx, id)
	if err != nil {
		return nil, "", err
	}
	if !senderauth.Evaluate(headers, s.trustedReceivers, msg.FromEmail).Verified {
		return nil, "The trusted mail receiver did not verify the dispatch sender's domain.", nil
	}
	open := dispatches[:0]
	for _, candidate := range dispatches {
		reason, err := s.checkLaterMail(ctx, st, msg, candidate)
		if err != nil {
			return nil, "", err
		}
		if reason != "" {
			note = reason
			continue
		}
		open = append(open, candidate)
	}
	return open, note, nil
}

// A dispatch and its delivery confirmation can both arrive between polls.
// Check the selected account before reserving any external submission.
func (s *Syncer) checkLaterMail(ctx context.Context, st *store.Store, dispatch *store.APIMessage, candidate enrollment) (string, error) {
	ids, total, err := findParcelMail(ctx, st, dispatch.SourceID, candidate.TrackingNumber)
	if err != nil {
		return "", err
	}
	if total > int64(len(ids)) {
		return "Too many matches to rule out a later delivery confirmation.", nil
	}
	for _, id := range ids {
		if id == dispatch.ID {
			continue
		}
		sent, err := st.ParcelEnrollmentMailSentAt(ctx, dispatch.SourceID, id)
		if err != nil {
			return "", err
		}
		if !sent.Valid || sent.Time.Before(dispatch.SentAt) {
			continue
		}
		msg, err := st.GetMessageContext(ctx, id)
		if errors.Is(err, store.ErrMessageNotFound) {
			continue
		}
		if err != nil {
			return "", err
		}
		if msg.SourceID != dispatch.SourceID || isVerificationMail(msg) || !hasVisibleTracking(msg, candidate.TrackingNumber) {
			continue
		}
		closed := closedParcelSubject.MatchString(strings.ToLower(msg.Subject))
		for _, record := range mailrecords.Extract(mailrecords.Input{HTML: msg.BodyHTML, Text: msg.BodyText}).Records {
			number, _ := record.Fields["tracking_number"].Value.(string)
			status, _ := record.Fields["status"].Value.(string)
			if record.Type == "ParcelDelivery" && normalizeTracking(number) == candidate.TrackingNumber && isClosedStatus(status) {
				closed = true
			}
		}
		if !closed {
			continue
		}
		headers, err := st.MessageHeaderBlockContext(ctx, id)
		if err != nil {
			return "", err
		}
		if senderauth.Evaluate(headers, s.trustedReceivers, msg.FromEmail).Verified {
			return "Later mail reports this tracking number delivered, returned or cancelled.", nil
		}
	}
	return "", nil
}

func isVerificationMail(msg *store.APIMessage) bool {
	content := verification.Content{
		Subject: msg.Subject, Snippet: msg.Snippet, Title: msg.ConversationTitle, Text: msg.BodyText, HTML: msg.BodyHTML,
	}
	for _, attachment := range msg.Attachments {
		content.Filenames = append(content.Filenames, attachment.Filename)
	}
	return msg.BodyText == verification.Masked || verification.Is(content)
}

func dispatchesFromMail(msg *store.APIMessage) ([]enrollment, string) {
	records := mailrecords.Extract(mailrecords.Input{HTML: msg.BodyHTML, Text: msg.BodyText}).Records
	subject := strings.ToLower(msg.Subject)
	if closedParcelSubject.MatchString(subject) {
		return nil, ""
	}
	var candidates []enrollment
	var hasDelivery bool
	byTracking := map[string]enrollment{}
	conflicted := map[string]bool{}
	var notes []string
	for _, record := range records {
		if record.Type != "ParcelDelivery" || record.Source != "json_ld" {
			continue
		}
		hasDelivery = true
		trackingText, _ := record.Fields["tracking_number"].Value.(string)
		carrierName, _ := record.Fields["carrier"].Value.(string)
		statusField, hasStatus := record.Fields["status"]
		status, statusIsText := statusField.Value.(string)
		tracking := normalizeTracking(trackingText)
		carrier := enrollmentCarriers[strings.ToLower(strings.TrimSpace(carrierName))]
		switch {
		case isClosedStatus(status):
			conflicted[tracking] = true
			continue
		case hasStatus && !statusIsText || !eligibleDispatchStatus(status, subject):
			notes = append(notes, "The shipment has no unambiguous dispatch or label status.")
		case carrier == "":
			notes = append(notes, "The carrier is unclear or has no supported Parcel enrollment code.")
		case !trackingPattern.MatchString(tracking) || !strings.ContainsAny(tracking, "0123456789") || !hasVisibleTracking(msg, tracking):
			notes = append(notes, "The shipment has no matching tracking number in readable mail text.")
		default:
			if other, ok := byTracking[tracking]; ok {
				if other.CarrierCode != carrier {
					conflicted[tracking] = true
					notes = append(notes, "The same tracking number has conflicting carriers.")
				}
				continue
			}
			candidate := enrollment{TrackingNumber: tracking, CarrierCode: carrier, Description: "Delivery from archived mail"}
			byTracking[tracking] = candidate
			candidates = append(candidates, candidate)
			continue
		}
		conflicted[tracking] = true
	}
	safe := candidates[:0]
	for _, candidate := range candidates {
		if !conflicted[candidate.TrackingNumber] {
			safe = append(safe, candidate)
		} else if len(notes) == 0 {
			notes = append(notes, "The same tracking number has conflicting delivery status evidence.")
		}
	}
	if len(notes) != 0 {
		return safe, notes[0]
	}
	if !hasDelivery && dispatchSubject.MatchString(subject) {
		return nil, "Dispatch mail has no structured delivery record with a tracking number."
	}
	return safe, ""
}

func eligibleDispatchStatus(status, subject string) bool {
	switch normalizedStatus(status) {
	case "orderintransit", "shipped", "dispatched", "in transit", "out for delivery", "label created", "shipping label created", "expédié", "en cours de livraison", "étiquette créée":
		return true
	case "":
		return dispatchSubject.MatchString(subject)
	default:
		return false
	}
}

func normalizedStatus(status string) string {
	status = strings.ToLower(strings.TrimSpace(status))
	status = strings.TrimPrefix(strings.TrimPrefix(status, "https://schema.org/"), "http://schema.org/")
	return strings.Join(strings.Fields(strings.NewReplacer("_", " ", "-", " ").Replace(status)), " ")
}

func isClosedStatus(status string) bool {
	switch normalizedStatus(status) {
	case "orderdelivered", "ordercancelled", "orderreturned", "delivered", "cancelled", "canceled", "returned", "livré", "annulé", "retourné":
		return true
	}
	return false
}

func hasVisibleTracking(msg *store.APIMessage, tracking string) bool {
	// Plain text can itself be synthesized from the HTML at read time.
	if msg.HiddenTextPresent || len(msg.BodyHTML) > mailrecords.MaxHTMLBytes {
		return false
	}
	if msg.BodyHTML == "" {
		return containsTrackingToken(msg.BodyText, tracking)
	}
	// Only visible text tokens are evidence. A tracking URL, including one in
	// an anchor's href, does not establish that its identifier is the shipment.
	tokens := html.NewTokenizer(strings.NewReader(msg.BodyHTML))
	var excluded string
	for {
		switch tokens.Next() {
		case html.ErrorToken:
			return false
		case html.CommentToken, html.DoctypeToken, html.SelfClosingTagToken:
			continue
		case html.StartTagToken:
			if excluded == "" {
				name, _ := tokens.TagName()
				switch string(name) {
				case "script", "style", "head", "template", "noscript":
					excluded = string(name)
				}
			}
		case html.EndTagToken:
			name, _ := tokens.TagName()
			if string(name) == excluded {
				excluded = ""
			}
		case html.TextToken:
			if excluded == "" && containsTrackingToken(string(tokens.Text()), tracking) {
				return true
			}
		}
	}
}

func containsTrackingToken(text, tracking string) bool {
	if len(text) > mailrecords.MaxHTMLBytes {
		text = text[:mailrecords.MaxHTMLBytes]
	}
	for token := range strings.FieldsSeq(text) {
		if strings.EqualFold(strings.Trim(token, "<>()[]\"',.:;!"), tracking) {
			return true
		}
	}
	return false
}
