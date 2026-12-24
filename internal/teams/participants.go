package teams

import (
	"context"
	"errors"
	"strings"

	"go.kenn.io/msgvault/internal/store"
)

type userLookup interface {
	GetUser(ctx context.Context, id string) (*GraphUser, error)
}

type resolvedParticipant struct {
	id             int64
	email          string
	phone          string
	contactChecked bool
}

type participantResolver struct {
	store  *store.Store
	lookup userLookup
	cache  map[string]int64
	// mail contains only committed rich results; cached IDs never grant admission.
	mail map[string]string
	// fetched retains raw lookup results, including misses, for this resolver only.
	// These values never grant profile admission or confirmed-self authority.
	fetched map[string]string
	// merged maps participants a later resolution folded into another to the
	// survivor, so IDs collected earlier, such as a chat's roster, never name
	// a deleted participant.
	merged map[int64]int64
	// self is the object ID of the signed-in user, and home the organization
	// that manages it, once a roster has shown it.
	self, home string
	// noTenants is set if a roster shows the signed-in user without an
	// organization, so the server names none at all.
	noTenants bool
}

func newParticipantResolver(s *store.Store, lookup userLookup) *participantResolver {
	return &participantResolver{store: s, lookup: lookup, cache: map[string]int64{}, mail: map[string]string{}, fetched: map[string]string{}, merged: map[int64]int64{}}
}

func (r *participantResolver) recordMerge(oldID, newID int64) {
	if oldID == 0 || newID == 0 || oldID == newID {
		return
	}
	for retired, survivor := range r.merged {
		if survivor == oldID {
			r.merged[retired] = newID
		}
	}
	r.merged[oldID] = newID
	for key, pid := range r.cache {
		if pid == oldID {
			r.cache[key] = newID
		}
	}
}

// currentID returns the participant that now holds pid.
func (r *participantResolver) currentID(pid int64) int64 {
	if survivor, ok := r.merged[pid]; ok {
		return survivor
	}
	return pid
}

// resolveContact resolves id under room policy and fills any eligible email or
// phone stored on the participant so meeting-note search indexing and recipient
// envelopes carry the attendee's address alongside the participant link.
func (r *participantResolver) resolveContact(ctx context.Context, id *Identity, room int64) (resolvedParticipant, error) {
	pid, err := r.resolve(ctx, id, room)
	if err != nil || pid == 0 {
		return resolvedParticipant{}, err
	}
	resolved := resolvedParticipant{id: pid}
	info, err := r.store.GetFullParticipantIdentityContext(ctx, []int64{pid})
	if err != nil {
		return resolvedParticipant{}, err
	}
	for _, member := range info.Members {
		if member.ParticipantID == pid {
			resolved.email = member.Email
			resolved.phone = member.Phone
			break
		}
	}
	resolved.contactChecked = true
	return resolved, nil
}

func (r *participantResolver) resolve(ctx context.Context, id *Identity, room int64) (int64, error) {
	if id == nil || id.ID == "" {
		return 0, nil
	}
	email := ""
	switch id.UserIdentityType {
	case "emailUser":
		email = id.ID
	case "aadUser", "onPremiseAadUser":
		email = r.lookupMail(ctx, id.ID)
	}
	return r.resolveIdentity(ctx, room, id.ID, id.DisplayName, email, "")
}

func (r *participantResolver) resolveIdentity(ctx context.Context, room int64, id, name, email, unverifiedEmail string) (int64, error) {
	result, err := r.store.ResolveConversationParticipantContext(ctx, room, store.ConversationParticipantIdentity{IdentifierType: "teams", IdentifierValue: id, DisplayName: name, Email: email, UnverifiedEmail: unverifiedEmail})
	if errors.Is(err, store.ErrConversationPolicyStale) || errors.Is(err, store.ErrPersonBindingConflict) {
		pid, fallbackErr := r.store.EnsureParticipantByIdentifierContext(ctx, "teams", id, "")
		if fallbackErr == nil {
			r.cache[id] = pid
		}
		return pid, fallbackErr
	}
	if err != nil {
		return 0, err
	}
	r.recordMerge(result.MergedParticipantID, result.ParticipantID)
	r.cache[id] = result.ParticipantID
	r.mail[id] = email
	return result.ParticipantID, nil
}

func (r *participantResolver) lookupMail(ctx context.Context, objectID string) string {
	if email, ok := r.fetched[objectID]; ok {
		return email
	}
	if email, ok := r.mail[objectID]; ok {
		return email
	}
	email := ""
	if r.lookup != nil {
		u, err := r.lookup.GetUser(ctx, objectID)
		if err == nil && u != nil {
			if u.Mail != "" {
				email = u.Mail
			} else if strings.Contains(u.UserPrincipalName, "@") && !strings.Contains(u.UserPrincipalName, "#EXT#") {
				email = u.UserPrincipalName
			}
		}
	}
	r.fetched[objectID] = email
	return email
}

// noteRoster learns the user's own organization from a roster that lists them.
func (r *participantResolver) noteRoster(members []ChatMember) {
	for _, m := range members {
		if r.self == "" || m.UserID != r.self {
			continue
		}
		if m.TenantID != "" {
			r.home = m.TenantID
		}
		r.noTenants = m.TenantID == ""
	}
}

// foreign reports whether another organization manages m. That organization can
// give its accounts any address, also one of the user or of a contact.
func (r *participantResolver) foreign(m ChatMember) bool {
	return r.self != "" && m.TenantID != "" && !strings.EqualFold(m.TenantID, r.home)
}

// unknownHome reports whether the roster does not say which organization manages
// m, as for a consumer account.
func (r *participantResolver) unknownHome(m ChatMember) bool {
	return r.self != "" && m.UserID != r.self && m.TenantID == "" && !r.noTenants
}

// resolveMember retains raw roster metadata separately from admitted profiles.
// Shared rich cache publication still requires this concrete room's admission.
func (r *participantResolver) resolveMember(ctx context.Context, m ChatMember, room int64) (int64, error) {
	id := m.UserID
	if id == "" {
		id = m.ID
	}
	if id == "" {
		return 0, nil
	}
	// Only concrete fetched roster proof may normalize existing confirmed self.
	// Ordinary profile lookup cannot call this path or publish its mail cache.
	if m.UserID != "" && m.UserID == r.self && m.Email != "" {
		if _, _, err := r.store.NormalizeTeamsConversationSelfContext(ctx, room, m.UserID, m.Email); err != nil {
			return 0, err
		}
	}
	email := m.Email
	if r.foreign(m) {
		r.fetched[id] = ""
		return r.resolveIdentity(ctx, room, id, m.DisplayName, "", m.Email)
	}
	if email == "" || r.unknownHome(m) {
		// The directory of the user's own organization is not under the control
		// of the member.
		return r.resolveIdentity(ctx, room, id, m.DisplayName, r.lookupMail(ctx, id), m.Email)
	}
	r.fetched[id] = email
	return r.resolveIdentity(ctx, room, id, m.DisplayName, email, "")
}
