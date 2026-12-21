package imazingcsv

import (
	"context"
	"fmt"
	"strings"

	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/vcard"
)

func importContacts(ctx context.Context, st *store.Store, path string) (matched, total int, retErr error) {
	contacts, err := vcard.ParseFile(path)
	if err != nil {
		return 0, 0, fmt.Errorf("parse iMazing contacts: %w", err)
	}
	// A phone or email listed on cards with different names, such as a shared
	// office line, does not identify the sender, so it stays unnamed.
	ambiguousPhones := ambiguousContactKeys(contacts, func(c vcard.Contact) []string { return c.Phones })
	ambiguousEmails := ambiguousContactKeys(contacts, func(c vcard.Contact) []string { return c.Emails })
	for _, contact := range contacts {
		if contact.FullName == "" {
			continue
		}
		total++
		contactMatched := false
		for _, phone := range contact.Phones {
			if ambiguousPhones[phone] {
				continue
			}
			updated, err := st.UpdateParticipantDisplayNameByPhone(ctx, phone, contact.FullName)
			if err != nil {
				return matched, total, fmt.Errorf("update contact phone %q: %w", phone, err)
			}
			if updated {
				contactMatched = true
			}
		}
		for _, email := range contact.Emails {
			if ambiguousEmails[email] {
				continue
			}
			updated, err := st.UpdateParticipantDisplayNameByEmail(ctx, email, contact.FullName)
			if err != nil {
				return matched, total, fmt.Errorf("update contact email %q: %w", email, err)
			}
			if updated {
				contactMatched = true
			}
		}
		if contactMatched {
			matched++
		}
	}
	return matched, total, nil
}

// ambiguousContactKeys returns the keys that named cards list under
// different names, ignoring case.
func ambiguousContactKeys(contacts []vcard.Contact, keys func(vcard.Contact) []string) map[string]bool {
	names := make(map[string]string)
	ambiguous := make(map[string]bool)
	for _, contact := range contacts {
		if contact.FullName == "" {
			continue
		}
		for _, key := range keys(contact) {
			name, seen := names[key]
			if !seen {
				names[key] = contact.FullName
			} else if !strings.EqualFold(name, contact.FullName) {
				ambiguous[key] = true
			}
		}
	}
	return ambiguous
}
