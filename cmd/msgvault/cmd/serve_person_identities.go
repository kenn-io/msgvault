package cmd

import (
	"context"
	"fmt"
	"strings"

	"go.kenn.io/msgvault/internal/api/directory"
)

var _ directory.PersonIdentityStore = (*storeAPIAdapter)(nil)

// ListPersonIdentitiesContext lists the archived participant identities
// currently bound to the person. Curated contact points and postal addresses
// are not archived participant identities, so they never appear here.
func (a *storeAPIAdapter) ListPersonIdentitiesContext(
	ctx context.Context, personID int64,
) ([]directory.PersonIdentity, error) {
	person, err := a.store.GetPersonContext(ctx, personID)
	if err != nil {
		return nil, fmt.Errorf("load person %d: %w", personID, err)
	}
	identity, err := a.store.GetParticipantIdentityContext(ctx, person.ParticipantIDs)
	if err != nil {
		return nil, fmt.Errorf("load identities for person %d: %w", personID, err)
	}
	rows := make([]directory.PersonIdentity, 0)
	type supportedKey struct {
		participantID int64
		mailbox       string
	}
	type unsupportedKey struct {
		participantID int64
		kind          string
		value         string
	}
	supported := make(map[supportedKey]bool)
	unsupported := make(map[unsupportedKey]bool)
	add := func(participantID int64, kind, value string) {
		if strings.TrimSpace(value) == "" {
			return
		}
		if kind == "email" {
			if address, key, err := parseStoredMailbox(value); err == nil {
				dedup := supportedKey{participantID: participantID, mailbox: key}
				if !supported[dedup] {
					supported[dedup] = true
					// String keeps local-part quoting so the listed value parses back as --to.
					mailbox := address.String()
					rows = append(rows, directory.PersonIdentity{
						ParticipantID: participantID,
						Kind:          kind,
						Value:         mailbox[1 : len(mailbox)-1],
						Supported:     true,
					})
				}
				return
			}
		}
		// Only email compares case-insensitively; chat IDs such as Matrix IDs are case-sensitive.
		dedup := unsupportedKey{participantID: participantID, kind: kind, value: value}
		if kind == "email" {
			dedup.value = strings.ToLower(value)
		}
		if !unsupported[dedup] {
			unsupported[dedup] = true
			rows = append(rows, directory.PersonIdentity{
				ParticipantID: participantID,
				Kind:          kind,
				Value:         value,
			})
		}
	}
	for _, member := range identity.Members {
		add(member.ParticipantID, "email", member.Email)
		add(member.ParticipantID, "phone", member.Phone)
	}
	for _, identifier := range identity.Identifiers {
		add(identifier.ParticipantID, identifier.Type, identifier.Value)
	}
	return rows, nil
}
