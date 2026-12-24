package agentgrant

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"
)

type Permission string

const (
	PermissionVerificationRead  Permission = "verification.read"
	PermissionSearchRead        Permission = "search.read"
	PermissionMessageRead       Permission = "message.read"
	PermissionMessageArchive    Permission = "message.archive"
	PermissionAttachmentRead    Permission = "attachment.read"
	PermissionStatsRead         Permission = "stats.read"
	PermissionDraftCreate       Permission = "draft.create"
	PermissionDraftEdit         Permission = "draft.edit"
	PermissionDraftDelete       Permission = "draft.delete"
	PermissionCalendarRead      Permission = "calendar.read"
	PermissionCalendarEventRead Permission = "calendar.event.read"
	PermissionCalendarWrite     Permission = "calendar.write"
	PermissionCalendarInvite    Permission = "calendar.invite"
)

var knownPermissions = map[string]Permission{
	string(PermissionMessageArchive):    PermissionMessageArchive,
	string(PermissionVerificationRead):  PermissionVerificationRead,
	string(PermissionSearchRead):        PermissionSearchRead,
	string(PermissionMessageRead):       PermissionMessageRead,
	string(PermissionAttachmentRead):    PermissionAttachmentRead,
	string(PermissionStatsRead):         PermissionStatsRead,
	string(PermissionDraftCreate):       PermissionDraftCreate,
	string(PermissionDraftEdit):         PermissionDraftEdit,
	string(PermissionDraftDelete):       PermissionDraftDelete,
	string(PermissionCalendarRead):      PermissionCalendarRead,
	string(PermissionCalendarEventRead): PermissionCalendarEventRead,
	string(PermissionCalendarWrite):     PermissionCalendarWrite,
	string(PermissionCalendarInvite):    PermissionCalendarInvite,
}

func KnownPermission(s string) (Permission, bool) {
	p, ok := knownPermissions[s]
	return p, ok
}

// SourceRef matches Type and Identifier across re-adds; ID is diagnostic only.
type SourceRef struct {
	ID         int64
	Type       string
	Identifier string
	SenderKeys []string
	// IncomingSenderKeys limits incoming From envelopes; empty permits all senders.
	IncomingSenderKeys []string
}

type Grant struct {
	ID          string
	Label       string
	Permissions []Permission
	Sources     []SourceRef
	CreatedAt   time.Time
	ExpiresAt   time.Time
}

func (g Grant) HasPermission(p Permission) bool {
	return slices.Contains(g.Permissions, p)
}

// Allows returns true only when p is in the grant AND some SourceRef matches Type and Identifier.
func (g Grant) Allows(p Permission, src SourceRef) bool {
	return g.HasPermission(p) && g.MatchesSource(src)
}

// MatchingSource returns the granted source with the same type and identifier.
func (g Grant) MatchingSource(src SourceRef) (SourceRef, bool) {
	for _, source := range g.Sources {
		if source.Type == src.Type && source.Identifier == src.Identifier {
			return source, true
		}
	}
	return SourceRef{}, false
}

func (g Grant) MatchesSource(src SourceRef) bool {
	_, ok := g.MatchingSource(src)
	return ok
}

// AllowsSender reports whether the grant permits one canonical sender on a
// source. An empty SenderKeys set grants no sender authority.
func (g Grant) AllowsSender(p Permission, src SourceRef, senderKey string) bool {
	if senderKey == "" || !g.HasPermission(p) {
		return false
	}
	source, ok := g.MatchingSource(src)
	return ok && slices.Contains(source.SenderKeys, senderKey)
}

// WidenedByMerge reports whether moving the messages of from into another granted
// source would let the grant read messages that it cannot read before the move.
func (g Grant) WidenedByMerge(from, into SourceRef) bool {
	after, ok := g.MatchingSource(into)
	if !ok {
		return false
	}
	before, ok := g.MatchingSource(from)
	if !ok {
		return true
	}
	if len(before.IncomingSenderKeys) == 0 {
		return false
	}
	return len(after.IncomingSenderKeys) == 0 || slices.ContainsFunc(after.IncomingSenderKeys, func(key string) bool {
		return !slices.Contains(before.IncomingSenderKeys, key)
	})
}

func cloneGrant(g Grant) Grant {
	clone := Grant{
		ID:          g.ID,
		Label:       g.Label,
		Permissions: append([]Permission(nil), g.Permissions...),
		CreatedAt:   g.CreatedAt,
		ExpiresAt:   g.ExpiresAt,
		Sources:     make([]SourceRef, len(g.Sources)),
	}
	for i, source := range g.Sources {
		clone.Sources[i] = SourceRef{
			ID:                 source.ID,
			Type:               source.Type,
			Identifier:         source.Identifier,
			SenderKeys:         append([]string(nil), source.SenderKeys...),
			IncomingSenderKeys: append([]string(nil), source.IncomingSenderKeys...),
		}
	}
	return clone
}

const secretBytes = 32
const secretPrefix = "mva1_"

type entry struct {
	digest [32]byte
	grant  Grant
}

type Registry struct {
	mu      sync.Mutex
	entries map[string]entry // keyed by grant ID
	// suspensions select grants that cannot be used at the moment.
	suspensions []*func(Grant) bool
	endings     uint64
}

func NewRegistry() *Registry {
	return &Registry{entries: make(map[string]entry)}
}

// Issue creates a grant; a zero expiry keeps it valid until revoked or restart.
func (r *Registry) Issue(label string, perms []Permission, sources []SourceRef, expires time.Time) (id, secret string, g Grant, err error) {
	if !expires.IsZero() && !expires.After(time.Now()) {
		return "", "", Grant{}, errors.New("agentgrant: expiry must be in the future")
	}

	if label == "" {
		return "", "", Grant{}, errors.New("agentgrant: label must not be empty")
	}
	if len(perms) == 0 {
		return "", "", Grant{}, errors.New("agentgrant: permission set must not be empty")
	}
	if len(sources) == 0 {
		return "", "", Grant{}, errors.New("agentgrant: source set must not be empty")
	}
	// validate perms
	for _, p := range perms {
		if p == "*" || string(p) == "" {
			return "", "", Grant{}, fmt.Errorf("agentgrant: invalid permission %q", p)
		}
		if _, ok := knownPermissions[string(p)]; !ok {
			return "", "", Grant{}, fmt.Errorf("agentgrant: unknown permission %q", p)
		}
	}
	// validate sources
	seen := make(map[string]struct{})
	for _, s := range sources {
		if s.ID <= 0 {
			return "", "", Grant{}, fmt.Errorf("agentgrant: source ID must be positive, got %d", s.ID)
		}
		if s.Type == "" {
			return "", "", Grant{}, errors.New("agentgrant: source Type must not be empty")
		}
		if s.Identifier == "" {
			return "", "", Grant{}, errors.New("agentgrant: source Identifier must not be empty")
		}
		key := s.Type + "\x00" + s.Identifier
		if _, dup := seen[key]; dup {
			return "", "", Grant{}, fmt.Errorf("agentgrant: duplicate source (Type=%q, Identifier=%q)", s.Type, s.Identifier)
		}
		seen[key] = struct{}{}
	}

	// generate ID
	var idBuf [16]byte
	if _, err = rand.Read(idBuf[:]); err != nil {
		return "", "", Grant{}, fmt.Errorf("agentgrant: generate id: %w", err)
	}
	id = base64.RawURLEncoding.EncodeToString(idBuf[:])

	// generate secret
	var secretBuf [secretBytes]byte
	if _, err = rand.Read(secretBuf[:]); err != nil {
		return "", "", Grant{}, fmt.Errorf("agentgrant: generate secret: %w", err)
	}
	secretPlain := secretPrefix + base64.RawURLEncoding.EncodeToString(secretBuf[:])
	digest := sha256.Sum256([]byte(secretPlain))

	g = Grant{
		ID:          id,
		Label:       label,
		Permissions: append([]Permission(nil), perms...),
		Sources:     append([]SourceRef(nil), sources...),
		CreatedAt:   time.Now(),
		ExpiresAt:   expires,
	}

	r.mu.Lock()
	r.entries[id] = entry{digest: digest, grant: cloneGrant(g)}
	r.mu.Unlock()

	return id, secretPlain, cloneGrant(g), nil
}

func (r *Registry) Lookup(secret string) (Grant, bool) {
	digest := sha256.Sum256([]byte(secret))

	r.mu.Lock()
	defer r.mu.Unlock()

	for _, e := range r.entries {
		if subtle.ConstantTimeCompare(digest[:], e.digest[:]) == 1 && r.usable(e.grant) {
			return cloneGrant(e.grant), true
		}
	}
	return Grant{}, false
}

// List returns every grant, including expired ones so the owner can revoke them.
func (r *Registry) List() []Grant {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []Grant
	for _, e := range r.entries {
		out = append(out, cloneGrant(e.grant))
	}
	return out
}

func (r *Registry) Revoke(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.entries[id]
	delete(r.entries, id)
	return ok
}

// Suspend stops the grants that match selects, also ones issued from now on,
// until finish is called. finish either ends them for good and returns their
// labels, or lets them work again. A grant that is revoked meanwhile stays revoked.
func (r *Registry) Suspend(match func(Grant) bool) (finish func(end bool) []string) {
	suspension := &match
	r.mu.Lock()
	defer r.mu.Unlock()
	r.suspensions = append(r.suspensions, suspension)
	return func(end bool) []string {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.suspensions = slices.DeleteFunc(r.suspensions, func(s *func(Grant) bool) bool { return s == suspension })
		if !end {
			return nil
		}
		r.endings++
		var labels []string
		for id, e := range r.entries {
			if match(e.grant) {
				labels = append(labels, e.grant.Label)
				delete(r.entries, id)
			}
		}
		slices.Sort(labels)
		return labels
	}
}

// Endings counts the suspensions that ended their grants. A caller that looks up
// accounts for a new grant compares it before and after, because the accounts
// can have changed in between.
func (r *Registry) Endings() uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.endings
}

// Active reports whether a grant can still be used. A request that looked the
// grant up earlier must ask again after it has fixed its view of the archive.
func (r *Registry) Active(id string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.entries[id]
	return ok && r.usable(e.grant)
}

// usable reports whether a grant is neither expired nor suspended. Call it with
// r.mu held.
func (r *Registry) usable(g Grant) bool {
	if !g.ExpiresAt.IsZero() && !time.Now().Before(g.ExpiresAt) {
		return false
	}
	return !slices.ContainsFunc(r.suspensions, func(match *func(Grant) bool) bool { return (*match)(g) })
}

func (r *Registry) Close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.entries = make(map[string]entry)
}
