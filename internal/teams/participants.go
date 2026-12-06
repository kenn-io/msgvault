package teams

import (
	"context"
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
	cache  map[string]resolvedParticipant
}

func newParticipantResolver(s *store.Store, lookup userLookup) *participantResolver {
	return &participantResolver{store: s, lookup: lookup, cache: map[string]resolvedParticipant{}}
}

func (r *participantResolver) resolve(ctx context.Context, id *Identity) (int64, error) {
	resolved, err := r.resolveEntry(ctx, id)
	return resolved.id, err
}

// resolveContact resolves id and fills any known email or phone stored on the
// participant so meeting-note search indexing and recipient envelopes carry the
// attendee's address alongside the participant link.
func (r *participantResolver) resolveContact(ctx context.Context, id *Identity) (resolvedParticipant, error) {
	resolved, err := r.resolveEntry(ctx, id)
	if err != nil || resolved.id == 0 || resolved.contactChecked || resolved.email != "" || resolved.phone != "" {
		return resolved, err
	}
	info, err := r.store.GetParticipantIdentityContext(ctx, []int64{resolved.id})
	if err != nil {
		return resolvedParticipant{}, err
	}
	for _, member := range info.Members {
		if member.ParticipantID == resolved.id {
			resolved.email = member.Email
			resolved.phone = member.Phone
			break
		}
	}
	resolved.contactChecked = true
	r.cache[id.ID] = resolved
	return resolved, nil
}

func (r *participantResolver) resolveEntry(ctx context.Context, id *Identity) (resolvedParticipant, error) {
	if id == nil || id.ID == "" {
		return resolvedParticipant{}, nil
	}
	if cached, ok := r.cache[id.ID]; ok {
		return cached, nil
	}
	var pid int64
	var email string
	var err error
	switch id.UserIdentityType {
	case "emailUser":
		email = strings.ToLower(id.ID)
		pid, err = r.byEmail(ctx, id.ID, id.DisplayName)
	case "aadUser", "onPremiseAadUser":
		email = strings.ToLower(r.lookupMail(ctx, id.ID))
		if email != "" {
			pid, err = r.resolveEmail(ctx, id.ID, email, id.DisplayName)
		} else {
			pid, err = r.store.EnsureParticipantByIdentifierContext(ctx, "teams", id.ID, id.DisplayName)
		}
	default:
		pid, err = r.store.EnsureParticipantByIdentifierContext(ctx, "teams", id.ID, id.DisplayName)
	}
	if err != nil {
		return resolvedParticipant{}, err
	}
	resolved := resolvedParticipant{id: pid, email: email}
	r.cache[id.ID] = resolved
	return resolved, nil
}

func (r *participantResolver) resolveEmail(ctx context.Context, objectID, email, displayName string) (int64, error) {
	pid, err := r.byEmail(ctx, email, displayName)
	if err != nil || objectID == "" {
		return pid, err
	}
	return r.store.AssociateParticipantIdentifierContext(ctx, "teams", objectID, pid)
}

func (r *participantResolver) byEmail(ctx context.Context, email, displayName string) (int64, error) {
	_, domain, _ := strings.CutLast(email, "@")
	domain = strings.ToLower(domain)
	return r.store.EnsureParticipantContext(ctx, strings.ToLower(email), displayName, domain)
}

func (r *participantResolver) lookupMail(ctx context.Context, objectID string) string {
	if r.lookup == nil {
		return ""
	}
	u, err := r.lookup.GetUser(ctx, objectID)
	if err != nil || u == nil {
		return ""
	}
	if u.Mail != "" {
		return u.Mail
	}
	if strings.Contains(u.UserPrincipalName, "@") && !strings.Contains(u.UserPrincipalName, "#EXT#") {
		return u.UserPrincipalName
	}
	return ""
}

// resolveMember resolves a ChatMember to a participant ID, using the member's
// email when available and falling back to identifier-based resolution otherwise.
// The resolved ID is cached by the member's user object ID to enable mention
// resolution to find the same participant via the participant cache.
func (r *participantResolver) resolveMember(ctx context.Context, m ChatMember) (int64, error) {
	id := m.UserID
	if id == "" {
		id = m.ID
	}
	if id == "" {
		return 0, nil
	}
	if cached, ok := r.cache[id]; ok {
		return cached.id, nil
	}
	var resolved resolvedParticipant
	var err error
	if m.Email != "" {
		resolved.email = strings.ToLower(m.Email)
		resolved.id, err = r.resolveEmail(ctx, m.UserID, m.Email, m.DisplayName)
	} else {
		resolved, err = r.resolveEntry(ctx, &Identity{ID: id, DisplayName: m.DisplayName, UserIdentityType: "aadUser"})
	}
	if err != nil {
		return 0, err
	}
	if resolved.id != 0 {
		r.cache[id] = resolved
	}
	return resolved.id, nil
}
