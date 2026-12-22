package whatsapp

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/textimport"
	"go.kenn.io/msgvault/internal/vcard"
)

// ImportContacts reads a .vcf file and updates participant display names
// for any phone numbers that match existing participants in the store.
// Only updates existing participants — does not create new ones.
// Returns the number of existing participants whose names were updated.
func ImportContacts(ctx context.Context, s *store.Store, vcfPath string) (matched, total int, err error) {
	contacts, err := vcard.ParseFileWithOptions(vcfPath, vcard.ParseFileOptions{
		NormalizePhone: normalizeWhatsAppVCardPhone,
	})
	if err != nil {
		return 0, 0, fmt.Errorf("parse vcard: %w", err)
	}

	total = len(contacts)
	listed := make(map[string]bool)
	for _, c := range contacts {
		for _, phone := range c.Phones {
			listed[phone] = true
		}
	}
	ambiguous := vcard.AmbiguousContactKeys(contacts, func(c vcard.Contact) []string { return c.Phones })
	var errCount int
	for _, c := range contacts {
		if c.FullName == "" {
			continue
		}
		for _, phone := range c.Phones {
			if phone == "" {
				continue
			}
			updated, updateErr := s.UpdateParticipantDisplayNameByPhone(ctx, phone, c.FullName)
			if updateErr != nil {
				errCount++
				continue
			}
			if updated {
				matched++
				if err := indexMessagesFromPhone(ctx, s, 0, phone); err != nil {
					errCount++
				}
			}

			current, old := mobileNumbers(phone)
			if old == "" || ambiguous[current] || ambiguous[old] {
				continue
			}
			other := old
			if phone == old {
				other = current
			}
			// If one card lists both, handle the pair once, from the current
			// number. An exact match on another card wins even if the names agree.
			if listed[other] && (phone == old || !slices.Contains(c.Phones, other)) {
				continue
			}
			updated, err = nameMobileAlias(ctx, s, phone, other, c.FullName)
			if err != nil {
				errCount++
				continue
			}
			if updated {
				matched++
			}
		}
	}

	if errCount > 0 {
		return matched, total, fmt.Errorf("contact import completed with %d database errors", errCount)
	}

	return matched, total, nil
}

// indexMessagesFromPhone makes a sender's WhatsApp messages searchable by a name
// learned after they were indexed. A zero sourceID covers every account.
func indexMessagesFromPhone(ctx context.Context, s *store.Store, sourceID int64, phone string) error {
	rows, err := s.DB().QueryContext(ctx, s.Rebind(`
		SELECT m.id FROM messages m JOIN participants p ON p.id = m.sender_id
		WHERE p.phone_number = ? AND m.message_type = 'whatsapp' AND (? = 0 OR m.source_id = ?)
		ORDER BY m.id`), phone, sourceID, sourceID)
	if err != nil {
		return fmt.Errorf("find messages from renamed sender: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return fmt.Errorf("read message from renamed sender: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("find messages from renamed sender: %w", err)
	}
	for _, id := range ids {
		if err := s.RefreshStoredMessageFTSContext(ctx, id); err != nil {
			return fmt.Errorf("index message %d under its sender's name: %w", id, err)
		}
	}
	return nil
}

func normalizeWhatsAppVCardPhone(raw string) string {
	raw = strings.TrimSpace(strings.ReplaceAll(raw, "(0)", ""))
	if raw == "" {
		return ""
	}

	var digits strings.Builder
	for _, r := range raw {
		if unicode.IsDigit(r) {
			digits.WriteRune(r)
		}
	}
	if digits.Len() == 0 ||
		(!strings.HasPrefix(raw, "+") && !strings.HasPrefix(digits.String(), "00")) {
		return ""
	}

	normalized, err := textimport.NormalizePhone(raw)
	if err != nil {
		return ""
	}
	return normalized
}

var (
	mexicanMobile   = regexp.MustCompile(`^\+521?([2-9]\d{9})$`)
	brazilianMobile = regexp.MustCompile(`^\+55([1-9]{2})9?([6-9]\d{7})$`)
)

// Derive only from a saved international number. Brazilian landlines
// start with 2–5 and must not match a mobile with its leading 9 removed.
func mobileNumbers(phone string) (current, old string) {
	if m := mexicanMobile.FindStringSubmatch(phone); m != nil {
		return "+52" + m[1], "+521" + m[1]
	}
	if m := brazilianMobile.FindStringSubmatch(phone); m != nil {
		return "+55" + m[1] + "9" + m[2], "+55" + m[1] + m[2]
	}
	return "", ""
}

// nameMobileAlias links the two spellings of a number when WhatsApp has
// either one, then names the participant under the spelling other.
func nameMobileAlias(ctx context.Context, s *store.Store, phone, other, name string) (bool, error) {
	counterpart := phone
	wa, _, err := s.ParticipantByIdentifierContext(ctx, "whatsapp", other)
	if err == nil && wa == 0 {
		counterpart = other
		wa, _, err = s.ParticipantByIdentifierContext(ctx, "whatsapp", phone)
	}
	if err != nil || wa == 0 {
		return false, err
	}
	allowed, err := linkLegacyMobile(ctx, s, counterpart, wa)
	if err != nil || !allowed {
		return false, err
	}
	return s.UpdateParticipantDisplayNameByPhone(ctx, other, name)
}

// A missing counterpart permits naming the chat, but a refused link does not.
func linkLegacyMobile(ctx context.Context, s *store.Store, phone string, wa int64) (bool, error) {
	saved, err := s.ParticipantByPhoneContext(ctx, phone)
	if err != nil || saved == 0 || saved == wa {
		return err == nil, err
	}
	// Either spelling must find the same candidate, so an unlink stays.
	current, _ := mobileNumbers(phone)
	match, _, err := s.UpsertIdentityMatchCandidateContext(ctx, store.IdentityMatchCandidateInput{
		LeftKind: store.IdentityMatchParticipant, LeftID: saved,
		RightKind: store.IdentityMatchParticipant, RightID: wa,
		Basis: store.IdentityMatchPhone, NormalizedValue: &current,
		State: store.IdentityMatchStateCandidate, Source: store.ProvenanceVCardImport,
	})
	if err != nil {
		return false, err
	}
	_, _, err = s.AcceptIdentityMatchCandidateContext(ctx, match.ID, "system", nil)
	if errors.Is(err, store.ErrPersonBindingConflict) || errors.Is(err, store.ErrIdentityMatchRejected) ||
		errors.Is(err, store.ErrIdentityMatchNotAccepted) || errors.Is(err, store.ErrIdentityMatchNotAcceptable) {
		return false, nil
	}
	return err == nil, err
}
