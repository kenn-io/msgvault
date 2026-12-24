package whatsapp

import (
	"context"
	"errors"
	"fmt"
	"regexp"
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
	ambiguous := vcard.AmbiguousContactKeys(contacts, func(c vcard.Contact) []string {
		keys := c.Phones[:len(c.Phones):len(c.Phones)]
		for _, phone := range c.Phones {
			if old := legacyMobileAlias(phone); old != "" {
				keys = append(keys, old)
			}
		}
		return keys
	})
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
			}

			old := legacyMobileAlias(phone)
			if old == "" || ambiguous[old] {
				continue
			}
			wa, _, err := s.ParticipantByIdentifierContext(ctx, "whatsapp", old)
			if err != nil {
				errCount++
				continue
			}
			if wa == 0 {
				continue
			}
			updated, err = s.UpdateParticipantDisplayNameByPhone(ctx, old, c.FullName)
			if err != nil {
				errCount++
				continue
			}
			if updated {
				matched++
			}
			if err := linkLegacyMobile(ctx, s, phone, wa); err != nil {
				errCount++
			}
		}
	}

	if errCount > 0 {
		return matched, total, fmt.Errorf("contact import completed with %d database errors", errCount)
	}

	return matched, total, nil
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
	mexicanMobile   = regexp.MustCompile(`^\+52([2-9]\d{9})$`)
	brazilianMobile = regexp.MustCompile(`^\+55([1-9]{2})9([6-9]\d{7})$`)
)

// Derive only from a saved international number. Brazilian landlines
// start with 2–5 and must not match a mobile with its leading 9 removed.
func legacyMobileAlias(phone string) string {
	if m := mexicanMobile.FindStringSubmatch(phone); m != nil {
		return "+521" + m[1]
	}
	if m := brazilianMobile.FindStringSubmatch(phone); m != nil {
		return "+55" + m[1] + m[2]
	}
	return ""
}

func linkLegacyMobile(ctx context.Context, s *store.Store, phone string, wa int64) error {
	saved, err := s.ParticipantByPhoneContext(ctx, phone)
	if err != nil || saved == 0 || saved == wa {
		return err
	}
	match, _, err := s.UpsertIdentityMatchCandidateContext(ctx, store.IdentityMatchCandidateInput{
		LeftKind: store.IdentityMatchParticipant, LeftID: saved,
		RightKind: store.IdentityMatchParticipant, RightID: wa,
		Basis: store.IdentityMatchPhone, NormalizedValue: &phone,
		State: store.IdentityMatchStateCandidate, Source: store.ProvenanceVCardImport,
	})
	if err != nil {
		return err
	}
	if match.State != store.IdentityMatchStateCandidate && match.State != store.IdentityMatchStateAccepted {
		return nil
	}
	_, _, err = s.AcceptIdentityMatchCandidateContext(ctx, match.ID, "system", nil)
	if errors.Is(err, store.ErrPersonBindingConflict) || errors.Is(err, store.ErrIdentityMatchRejected) ||
		errors.Is(err, store.ErrIdentityMatchNotAccepted) || errors.Is(err, store.ErrIdentityMatchNotAcceptable) {
		return nil
	}
	return err
}
