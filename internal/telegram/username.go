package telegram

import (
	"context"
	"fmt"
	"strings"

	"go.kenn.io/msgvault/internal/store"
)

// userKey is the shared Telegram identity of a numeric user ID, the same
// provider_user_id other Telegram sources record, so their usernames and
// identities meet on one stable key.
func userKey(nativeID string) string {
	if nativeID == "" || strings.IndexFunc(nativeID, func(r rune) bool { return r < '0' || r > '9' }) != -1 {
		return ""
	}
	return store.ProviderIdentityKey("telegram", "service", "", nativeID)
}

// RecordUsername stores the current public username of a Telegram peer that
// is already in the archive. A user gets a username observation with rename
// history, and a chat gets the username key in its conversation metadata. An
// empty username marks the username as removed.
func RecordUsername(ctx context.Context, st *store.Store, sourceID int64, key, username string) error {
	nativeID, isUser := strings.CutPrefix(key, "user")
	if !isUser {
		return st.SetSourceConversationUsernameContext(ctx, sourceID, key, username)
	}
	pid, _, err := st.ParticipantByIdentifierContext(ctx, SourceType, key)
	if err != nil || pid == 0 {
		return err
	}
	return recordUserUsername(ctx, st, sourceID, pid, nativeID, username)
}

// recordUserUsername records the current username of a Telegram user and
// supersedes the other usernames this source saw for the same user ID, so a
// rename keeps the old value as history. An empty username supersedes them all.
func recordUserUsername(ctx context.Context, st *store.Store, sourceID, participantID int64, nativeID, username string) error {
	key := userKey(nativeID)
	if key == "" {
		return nil
	}
	kept := &store.ParticipantContactObservation{
		AddressKind: store.ContactAddressUsername, ServiceSlug: new("telegram"),
		ProviderUserID: &key, SourceID: &sourceID,
	}
	if username != "" {
		result, err := st.RecordContactObservationContext(ctx, participantID, store.ParticipantContactObservationInput{
			AddressKind: store.ContactAddressUsername,
			ServiceSlug: new("telegram"), ProviderUserID: &key,
			OriginalValue: username, SourceID: &sourceID,
			Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation, SourceRef: new("user" + nativeID)},
		})
		if err != nil {
			return fmt.Errorf("telegram: record username: %w", err)
		}
		if result == nil || result.Observation == nil {
			return nil
		}
		kept = result.Observation
	}
	current, err := st.ListParticipantObservationsContext(ctx, participantID, true)
	if err != nil {
		return err
	}
	for i := range current {
		if !store.ReplacedUsername(&current[i], kept) {
			continue
		}
		if err := st.SupersedeParticipantObservationContext(ctx, participantID, current[i].Envelope.ID, nil); err != nil {
			return fmt.Errorf("telegram: supersede username: %w", err)
		}
	}
	return nil
}
