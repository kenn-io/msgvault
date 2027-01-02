package beeper

import (
	"context"
	"errors"
	"strconv"
	"strings"

	"go.kenn.io/msgvault/internal/beeper/bridge"
	"go.kenn.io/msgvault/internal/beeper/wire"
	"go.kenn.io/msgvault/internal/beeperidentity"
	"go.kenn.io/msgvault/internal/logging"
	"go.kenn.io/msgvault/internal/store"
)

// participantIdentifierType namespaces Beeper user IDs in
// participant_identifiers. The payload IDs are Beeper-local Matrix-style IDs
// (@x:beeper.local), not federated Matrix IDs; importer writes use the
// account-scoped beeperidentity.Fallback form below.
const participantIdentifierType = "beeper"

// participantResolver resolves Beeper users to msgvault participant IDs,
// cached per run by Beeper user ID.
//
// Resolution ladder (exclusive — EnsureParticipantByIdentifier creates a new
// participant for unseen identifiers, so calling two rungs for one person
// would fork them):
//  1. E.164 phone number → EnsureParticipantByPhone, deduping people across
//     Beeper and native SMS/WhatsApp archives.
//  2. Email → EnsureParticipant, deduping against mail archives.
//  3. Beeper user ID → EnsureParticipantByIdentifier("beeper", …).
//
// Phone/email are only present on chat participant entries, so the resolver
// is seeded from each chat's participant list; message senders then hit the
// cache by user ID. Rich (phone/email) resolutions and bare-ID fallbacks are
// cached separately: a fallback cached in one chat must not block a later
// chat's richer metadata from deduping the person across archives.
// richEntry is a cached phone/email-based resolution. Email entries stay
// upgradeable: phone outranks email in the ladder, so a user first seen with
// only an email must still dedupe by phone when one appears later.
type richEntry struct {
	pid     int64
	byPhone bool
}

type participantResolver struct {
	store *store.Store
	// accountID is the authoritative Beeper account selected by the import.
	// Beeper user IDs are only unique inside that account, so every persisted
	// fallback identifier and every run-local cache key must carry it.
	accountID    string
	rich         map[string]richEntry // phone/email-based resolutions
	fallback     map[string]int64     // bare-ID fallbacks; upgraded when metadata appears
	mergedAway   map[int64]bool       // participants merged away this run; made on first merge
	messageUsers map[string]wire.User
	roomOwners   map[string]bool
}

func newParticipantResolver(s *store.Store, accountIDs ...string) *participantResolver {
	accountID := ""
	if len(accountIDs) > 0 {
		accountID = strings.TrimSpace(accountIDs[0])
	}
	return &participantResolver{
		store:     s,
		accountID: accountID,
		rich:      map[string]richEntry{},
		fallback:  map[string]int64{},
	}
}

// identifierForUser returns the durable participant identifier for one
// Beeper user. The account-scoped form is required for bare IDs: Beeper can
// legitimately return the same raw ID for two accounts. Keep the unscoped
// form for resolver instances created by older callers that do not have an
// import account (and for compatibility with existing archives/tests).
func (r *participantResolver) identifierForUser(userID string) string {
	userID = strings.TrimSpace(userID)
	if userID == "" || r.accountID == "" {
		return userID
	}
	return beeperidentity.Fallback(r.accountID, userID)
}

func (r *participantResolver) resolveUserForPolicy(ctx context.Context, u *wire.User, room int64, member bool) (int64, error) {
	if u == nil || u.ID == "" {
		return 0, nil
	}
	// Legacy namespace adoption remains archival normalization. Do not create a
	// bare participant first: rich resolution binds the identifier itself, and
	// a premature bare row would only be merged away, with archive-wide work
	// under the policy and identity locks. The fallback below still creates a
	// bare participant when admission fails.
	identifier := r.identifierForUser(u.ID)
	if _, err := r.adoptLegacyIdentifier(ctx, u.ID, identifier); err != nil {
		return 0, err
	}
	identity := store.ConversationParticipantIdentity{IdentifierType: participantIdentifierType, IdentifierValue: identifier, DisplayName: u.FullName, RefreshDisplayName: member}
	if strings.HasPrefix(u.PhoneNumber, "+") {
		identity.Phone = u.PhoneNumber
	} else if strings.Contains(u.Email, "@") {
		identity.Email = u.Email
	}
	result, err := r.store.ResolveConversationParticipantContext(ctx, room, identity)
	if errors.Is(err, store.ErrConversationPolicyStale) || errors.Is(err, store.ErrPersonBindingConflict) {
		return r.store.EnsureParticipantByIdentifierContext(ctx, participantIdentifierType, identity.IdentifierValue, "")
	}
	if err != nil {
		return 0, err
	}
	if result.MergedParticipantID != 0 {
		r.forgetMerged(result.MergedParticipantID)
	}
	if identity.Phone != "" || identity.Email != "" {
		r.rich[identity.IdentifierValue] = richEntry{pid: result.ParticipantID, byPhone: result.ByPhone}
		delete(r.fallback, identity.IdentifierValue)
	} else {
		r.fallback[identity.IdentifierValue] = result.ParticipantID
	}
	return result.ParticipantID, nil
}

func (r *participantResolver) resolveUser(ctx context.Context, u *wire.User) (int64, error) {
	if u == nil || u.ID == "" {
		return 0, nil
	}
	identifier := r.identifierForUser(u.ID)
	if _, err := r.adoptLegacyIdentifier(ctx, u.ID, identifier); err != nil {
		return 0, err
	}
	hasPhone := strings.HasPrefix(u.PhoneNumber, "+")
	if e, ok := r.rich[identifier]; ok && (e.byPhone || !hasPhone) {
		return e.pid, nil
	}
	switch {
	case hasPhone:
		pid, err := r.store.EnsureParticipantByPhone(ctx, u.PhoneNumber, u.FullName, participantIdentifierType)
		if err != nil {
			return 0, err
		}
		// Upgrading an earlier email-based resolution: both rows are the
		// same Beeper user, so fold the email participant's history into the
		// phone one (which dedupes with SMS/WhatsApp archives).
		if e, ok := r.rich[identifier]; ok && e.pid != pid {
			kept, err := r.mergeInto(ctx, e.pid, pid)
			if err != nil {
				return 0, err
			}
			pid = kept
		}
		return r.recordRich(ctx, identifier, pid, true)
	case strings.Contains(u.Email, "@"):
		// Never downgrade: if a prior run already resolved this Beeper user
		// by phone, an email-only sighting must keep pointing at that
		// participant instead of re-pointing the identifier to a weaker row.
		prev, hasPhone, err := r.store.ParticipantByIdentifierContext(ctx, participantIdentifierType, identifier)
		if err != nil {
			return 0, err
		}
		if prev != 0 && hasPhone {
			r.rich[identifier] = richEntry{pid: prev, byPhone: true}
			delete(r.fallback, identifier)
			return prev, nil
		}
		pid, err := r.byEmail(ctx, u.Email, u.FullName)
		if err != nil {
			return 0, err
		}
		return r.recordRich(ctx, identifier, pid, false)
	default:
		return r.resolveID(ctx, u.ID, u.FullName)
	}
}

// recordRich caches a phone/email-based resolution and persists the scoped
// Beeper user ID as an identifier of that participant, so later runs (fresh
// caches) resolve bare sender IDs to the same person. When a weak (bare-ID-only)
// participant already owns the identifier, its history — messages, reactions,
// membership — is merged into the rich participant rather than left split.
func (r *participantResolver) recordRich(ctx context.Context, userID string, pid int64, byPhone bool) (int64, error) {
	prev, hasPhone, err := r.store.ParticipantByIdentifierContext(ctx, participantIdentifierType, userID)
	if err != nil {
		return 0, err
	}
	// A prior owner without a phone — a bare-ID fallback or an email-only
	// resolution — is the same Beeper user seen with weaker metadata: fold
	// its history into this resolution. A phone-bearing owner whose number
	// differs is left un-merged (conservative: numbers can be recycled).
	if prev != 0 && prev != pid && !hasPhone {
		if pid, err = r.mergeInto(ctx, prev, pid); err != nil {
			return 0, err
		}
	}
	if err := r.store.SetParticipantIdentifierContext(ctx, pid, participantIdentifierType, userID); err != nil {
		return 0, err
	}
	r.rich[userID] = richEntry{pid: pid, byPhone: byPhone}
	delete(r.fallback, userID)
	return pid, nil
}

// mergeInto folds loser into winner and returns the participant that keeps
// the Beeper ID. Durable persons never combine, and the ID moves to the winner
// anyway. An email address held by a third participant blocks the merge, so
// the ID stays with the loser and CardDAV can still report the conflict.
func (r *participantResolver) mergeInto(ctx context.Context, loser, winner int64) (int64, error) {
	err := r.store.MergeParticipantsContext(ctx, loser, winner)
	switch {
	case err == nil:
		r.forgetMerged(loser)
		return winner, nil
	case errors.Is(err, store.ErrIdentifierAddressConflict),
		errors.Is(err, store.ErrIdentityMatchDetachmentSuppressed):
		return loser, nil
	case errors.Is(err, store.ErrPersonBindingConflict):
		logging.FromContext(ctx).Warn("skipping Beeper participant merge across durable persons",
			"loser_participant_id", loser, "winner_participant_id", winner, "error", err)
		return winner, nil
	}
	return 0, err
}

// resolveID resolves a bare Beeper user ID (message sender, mention, reactor)
// with an optional display name. Cache misses fall through to rung 3 of the
// ladder since no phone/email is available on bare IDs.
func (r *participantResolver) resolveID(ctx context.Context, userID, displayName string) (int64, error) {
	if user, ok := r.messageUsers[userID]; ok {
		delete(r.messageUsers, userID)
		r.forgetUser(userID)
		return r.resolveUser(ctx, &user)
	}
	return r.resolveIDFallback(ctx, userID, displayName)
}

// resolveIDForPolicy is resolveID for a message sender in room. A sender this
// run has not resolved yet goes through room policy, so a cold room lends it
// neither roster contact details nor its display name.
func (r *participantResolver) resolveIDForPolicy(ctx context.Context, userID, displayName string, room int64) (int64, error) {
	if user, ok := r.messageUsers[userID]; ok {
		delete(r.messageUsers, userID)
		r.forgetUser(userID)
		return r.resolveUserForPolicy(ctx, &user, room, true)
	}
	identifier := r.identifierForUser(userID)
	_, rich := r.rich[identifier]
	_, cached := r.fallback[identifier]
	if userID != "" && !rich && !cached {
		return r.resolveUserForPolicy(ctx, &wire.User{ID: userID, FullName: displayName}, room, false)
	}
	return r.resolveIDFallback(ctx, userID, displayName)
}

func (r *participantResolver) forgetUser(userID string) {
	key := r.identifierForUser(userID)
	delete(r.rich, key)
	delete(r.fallback, key)
}

// rememberRosterOwner skips owners merged away during this run.
func (r *participantResolver) rememberRosterOwner(userID string, owner int64) {
	r.forgetUser(userID)
	if !r.mergedAway[owner] {
		r.fallback[r.identifierForUser(userID)] = owner
	}
}

// forgetMerged drops cached entries for a deleted participant, so the next
// lookup reads the identifier's current owner. The loser is never cached again
// this run.
func (r *participantResolver) forgetMerged(loser int64) {
	if r.mergedAway == nil {
		r.mergedAway = make(map[int64]bool)
	}
	r.mergedAway[loser] = true
	for key, e := range r.rich {
		if e.pid == loser {
			delete(r.rich, key)
		}
	}
	for key, pid := range r.fallback {
		if pid == loser {
			delete(r.fallback, key)
		}
	}
}

func (r *participantResolver) resolveIDFallback(ctx context.Context, userID, displayName string) (int64, error) {
	if userID == "" {
		return 0, nil
	}
	identifier := r.identifierForUser(userID)
	if e, ok := r.rich[identifier]; ok {
		return e.pid, nil
	}
	if pid, ok := r.fallback[identifier]; ok {
		return pid, nil
	}
	if pid, err := r.adoptLegacyIdentifier(ctx, userID, identifier); err != nil {
		return 0, err
	} else if pid != 0 {
		r.fallback[identifier] = pid
		return pid, nil
	}
	pid, err := r.store.EnsureParticipantByIdentifierContext(ctx, participantIdentifierType, identifier, displayName)
	if err != nil {
		return 0, err
	}
	r.fallback[identifier] = pid
	return pid, nil
}

func (r *participantResolver) useMessageRoster(ctx context.Context, sourceID int64, ch *wire.Chat, enabled, cold bool) error {
	r.messageUsers = nil
	for key := range r.roomOwners {
		delete(r.fallback, key)
	}
	r.roomOwners = nil
	if !enabled {
		return nil
	}
	receipts, err := r.store.BeeperRosterReceiptsContext(ctx, sourceID, rosterProvider(ch.ID))
	if err != nil {
		return err
	}
	r.roomOwners = make(map[string]bool, len(receipts))
	for key, receipt := range receipts {
		delete(r.rich, key)
		delete(r.fallback, key)
		if !strings.HasPrefix(receipt.Checksum, store.BeeperRosterRichPrefix) {
			continue
		}
		owner, err := strconv.ParseInt(receipt.Name, 10, 64)
		if err == nil && owner > 0 && !r.mergedAway[owner] {
			r.fallback[key] = owner
			r.roomOwners[key] = true
		}
	}
	bridgePrefix := bridge.ParticipantPrefix(ch.Participants.Items)
	for _, item := range ch.Participants.Items {
		if strings.HasPrefix(item.PhoneNumber, "+") || strings.Contains(item.Email, "@") {
			key := r.identifierForUser(item.ID)
			receipt := receipts[key]
			owner := r.fallback[key]
			inputs, err := rosterMemberInputs(&item, ch, r.accountID, bridgePrefix, cold)
			if err != nil {
				return err
			}
			if owner != 0 && receipt.Checksum == store.BeeperRosterReceiptChecksum(inputs, owner) {
				continue
			}
		}
		if r.messageUsers == nil {
			r.messageUsers = make(map[string]wire.User)
		}
		r.messageUsers[item.ID] = item.User
	}
	return nil
}

// adoptLegacyIdentifier upgrades an existing unscoped Beeper identifier in
// place. Older archives persisted the raw payload ID. When an account-scoped
// resolver first sees that user, keep the participant and its message history
// and attach the new durable key before any fallback participant is created.
func (r *participantResolver) adoptLegacyIdentifier(ctx context.Context, userID, identifier string) (int64, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" || identifier == userID {
		return 0, nil
	}
	return r.store.AdoptLegacyParticipantIdentifier(
		ctx,
		participantIdentifierType, userID, identifier, beeperidentity.Prefix+":",
	)
}

func (r *participantResolver) byEmail(ctx context.Context, email, displayName string) (int64, error) {
	email = strings.ToLower(email)
	domain := ""
	if at := strings.LastIndex(email, "@"); at >= 0 {
		domain = email[at+1:]
	}
	return r.store.EnsureParticipantContext(ctx, email, displayName, domain)
}
