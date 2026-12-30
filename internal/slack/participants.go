package slack

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/store"
)

// participantIdentifierType namespaces Slack user IDs in
// participant_identifiers. IDs are only unique per workspace, so the stored
// identifier value is "<team_id>:<user_id>".
const participantIdentifierType = "slack"

// participantResolver resolves Slack user IDs to msgvault participant IDs,
// seeded once per run from users.list and cached thereafter.
//
// Resolution ladder (Beeper precedent, minus the phone rung — Slack profiles
// carry emails, not reliable E.164 phones):
//  1. Profile email → EnsureParticipant, deduping the person against mail
//     archives (and Teams' AAD→email resolutions).
//  2. Bare Slack user ID → EnsureParticipantByIdentifier("slack", …).
type participantResolver struct {
	store  *store.Store
	teamID string
	client *Client
	// users caches directory profiles and users.info misses for this run.
	users map[string]User
	// rich caches email-based resolutions; fallback caches bare-ID ones.
	// Kept separate so a fallback cached before the users refresh cannot
	// block a later email-based dedup (Beeper precedent).
	rich     map[string]int64
	fallback map[string]int64
	// page holds the participants resolved for the page being written. Room
	// admission takes the exclusive policy lock, which the page transaction's
	// shared lock blocks, so a page's participants are resolved before it
	// opens and read from here inside it.
	page map[string]int64
	// pageFields holds the stored search fields of those participants, so a
	// page's messages do not each query them.
	pageFields map[int64]store.ParticipantFTSFields
	// resolving collects a page's participants while resolvePage runs. A
	// later resolution can fold an earlier participant into another one, so
	// reported merges repoint the entries already collected.
	resolving map[string]int64
	// merged maps retired participant IDs to their surviving IDs within this
	// run so snapshots cached before a later merge (such as DM recipients)
	// never reference a deleted participant row.
	merged map[int64]int64
}

func newParticipantResolver(s *store.Store, teamID string) *participantResolver {
	return &participantResolver{
		store: s, teamID: teamID,
		users: map[string]User{}, rich: map[string]int64{}, fallback: map[string]int64{},
		merged: map[int64]int64{},
	}
}

func (r *participantResolver) recordMerge(oldID, newID int64) {
	if oldID == 0 || newID == 0 || oldID == newID {
		return
	}
	if r.merged == nil {
		r.merged = map[int64]int64{}
	}
	for k, v := range r.merged {
		if v == oldID {
			r.merged[k] = newID
		}
	}
	r.merged[oldID] = newID
	for _, cache := range []map[string]int64{r.resolving, r.rich, r.fallback} {
		for k, pid := range cache {
			if pid == oldID {
				cache[k] = newID
			}
		}
	}
}

func (r *participantResolver) currentID(pid int64) int64 {
	if pid == 0 || len(r.merged) == 0 {
		return pid
	}
	if next, ok := r.merged[pid]; ok {
		return next
	}
	return pid
}

// currentMembership repoints members and direct recipients collected before a
// later member's resolution merged them away, then drops the duplicates that
// merge leaves. Saving a retired ID would reference a deleted participant.
func (r *participantResolver) currentMembership(
	members []store.ConversationParticipantRef, recipients []messageRecipient,
) ([]store.ConversationParticipantRef, []messageRecipient) {
	seenMembers := make(map[int64]struct{}, len(members))
	current := members[:0]
	for _, member := range members {
		member.ParticipantID = r.currentID(member.ParticipantID)
		if _, ok := seenMembers[member.ParticipantID]; ok {
			continue
		}
		seenMembers[member.ParticipantID] = struct{}{}
		current = append(current, member)
	}
	seenRecipients := make(map[int64]struct{}, len(recipients))
	currentRecipients := recipients[:0]
	for _, recipient := range recipients {
		recipient.id = r.currentID(recipient.id)
		if _, ok := seenRecipients[recipient.id]; ok {
			continue
		}
		seenRecipients[recipient.id] = struct{}{}
		currentRecipients = append(currentRecipients, recipient)
	}
	return current, currentRecipients
}

// identifierValue namespaces a Slack user ID with its workspace.
func (r *participantResolver) identifierValue(userID string) string {
	return r.teamID + ":" + userID
}

// loadUsers refreshes the workspace member cache. Identity resolution is
// load-bearing for cross-archive dedup, so callers treat failure as fatal
// for the run.
func (r *participantResolver) loadUsers(ctx context.Context, c *Client) error {
	r.client = c
	return c.AllUsers(ctx, func(u User) error {
		r.users[u.ID] = u
		return nil
	})
}

// Slack Connect peers can be absent from users.list. Reuse an archived
// name when Slack can't supply a profile, and retry on the next sync.
func (r *participantResolver) loadMissingUser(ctx context.Context, id string) error {
	if _, ok := r.users[id]; ok || id == "" || r.client == nil {
		return nil
	}
	u, err := r.client.userInfo(ctx, id)
	if err != nil {
		pid, _, err := r.store.ParticipantByIdentifierContext(ctx, participantIdentifierType, r.identifierValue(id))
		if err != nil {
			return err
		}
		u = User{}
		if pid != 0 {
			names, err := r.store.ParticipantDisplayNamesContext(ctx, []int64{pid})
			if err != nil {
				return err
			}
			u.Profile.DisplayName = names[pid]
		}
	}
	r.users[id] = u
	return nil
}

// loadUserSnapshot seeds identity resolution from an offline Slack export.
func (r *participantResolver) loadUserSnapshot(users []User) {
	for _, user := range users {
		r.users[user.ID] = user
	}
}

// tzLocation returns the cached user's timezone as a *time.Location: the
// IANA zone when its name loads (search date modifiers follow the zone's
// historical DST rules — probed live), falling back to a fixed zone at the
// current tz_offset (correct for non-DST zones; the pre-probe behavior
// otherwise).
func (r *participantResolver) tzLocation(userID string) *time.Location {
	u := r.users[userID]
	if u.TZ != "" {
		if loc, err := time.LoadLocation(u.TZ); err == nil {
			return loc
		}
	}
	return time.FixedZone("user", u.TZOffset)
}

// tzOffset returns the cached user's tz_offset in seconds (0 when unknown).
// Read fresh each run: search date modifiers evaluate in the user's CURRENT
// profile timezone.
func (r *participantResolver) tzOffset(userID string) int {
	return r.users[userID].TZOffset
}

// displayName returns the best-known name for a user ID ("" when unknown).
func (r *participantResolver) displayName(userID string) string {
	if u, ok := r.users[userID]; ok {
		return u.DisplayName()
	}
	return ""
}

// email returns a person's profile address ("" for bots and when unknown).
func (r *participantResolver) email(userID string) string {
	if u := r.users[userID]; !u.IsBot && strings.Contains(u.Profile.Email, "@") {
		return u.Profile.Email
	}
	return ""
}

// resolveID uses fetched directory metadata only after live room admission.
func (r *participantResolver) resolveID(ctx context.Context, userID string, room int64) (int64, error) {
	if userID == "" {
		return 0, nil
	}
	return r.resolveIdentity(ctx, room, userID, r.displayName(userID), r.email(userID))
}

func (r *participantResolver) resolveBot(ctx context.Context, botID, username string, room int64) (int64, error) {
	if botID == "" {
		return 0, nil
	}
	return r.resolveIdentity(ctx, room, "bot:"+botID, username, "")
}

func (r *participantResolver) resolveIdentity(ctx context.Context, room int64, key, name, email string) (int64, error) {
	if r.page != nil {
		if pid, ok := r.page[key]; ok {
			return pid, nil
		}
		return 0, fmt.Errorf("slack participant %q was not resolved before page write", key)
	}
	input := store.ConversationParticipantIdentity{IdentifierType: participantIdentifierType, IdentifierValue: r.identifierValue(key), DisplayName: name, Email: email}
	result, err := r.store.ResolveConversationParticipantContext(ctx, room, input)
	if errors.Is(err, store.ErrConversationPolicyStale) || errors.Is(err, store.ErrPersonBindingConflict) {
		pid, fallbackErr := r.store.EnsureParticipantByIdentifierContext(ctx, participantIdentifierType, input.IdentifierValue, "")
		if fallbackErr == nil {
			r.fallback[key] = pid
		}
		return pid, fallbackErr
	}
	if err != nil {
		return 0, err
	}
	if merged := result.MergedParticipantID; merged != 0 {
		r.recordMerge(merged, result.ParticipantID)
	}
	// A cached PID is never admission authority. Publish only committed results.
	if email != "" {
		r.rich[key] = result.ParticipantID
		delete(r.fallback, key)
	} else {
		r.fallback[key] = result.ParticipantID
	}
	return result.ParticipantID, nil
}

// searchFields returns the stored search fields of the given participants,
// from the page being written when it holds them.
func (r *participantResolver) searchFields(ctx context.Context, ids []int64) (map[int64]store.ParticipantFTSFields, error) {
	fields := make(map[int64]store.ParticipantFTSFields, len(ids))
	var missing []int64
	for _, id := range ids {
		if id == 0 {
			continue
		}
		if f, ok := r.pageFields[id]; ok && r.page != nil {
			fields[id] = f
		} else {
			missing = append(missing, id)
		}
	}
	loaded, err := r.store.ParticipantFTSFieldsContext(ctx, missing)
	if err != nil {
		return nil, err
	}
	maps.Copy(fields, loaded)
	return fields, nil
}

// resolvePage resolves every participant a page's messages (and optional extra
// user IDs such as direct-chat recipients) name, before the page transaction
// opens, and serves them to that page's writes.
func (r *participantResolver) resolvePage(ctx context.Context, room int64, msgs []Message, extraUserIDs ...string) error {
	// A sender may also appear in an earlier message's mentions or reactions.
	for i := range msgs {
		if err := r.loadMissingUser(ctx, msgs[i].User); err != nil {
			return err
		}
	}
	r.page = nil
	r.resolving = make(map[string]int64)
	defer func() { r.resolving = nil }()

	type pendingParticipant struct {
		key   string
		name  string
		email string
		input store.ConversationParticipantIdentity
	}
	seen := make(map[string]struct{})
	var pending []pendingParticipant
	addUser := func(uid string) {
		if uid == "" {
			return
		}
		if _, ok := seen[uid]; ok {
			return
		}
		seen[uid] = struct{}{}
		u := r.users[uid]
		email := r.email(uid)
		name := u.DisplayName()
		pending = append(pending, pendingParticipant{
			key:   uid,
			name:  name,
			email: email,
			input: store.ConversationParticipantIdentity{
				IdentifierType:  participantIdentifierType,
				IdentifierValue: r.identifierValue(uid),
				DisplayName:     name,
				Email:           email,
			},
		})
	}
	for i := range msgs {
		m := &msgs[i]
		if m.User != "" {
			addUser(m.User)
		} else if m.BotID != "" {
			key := "bot:" + m.BotID
			if _, ok := seen[key]; !ok {
				seen[key] = struct{}{}
				pending = append(pending, pendingParticipant{
					key:  key,
					name: m.Username,
					input: store.ConversationParticipantIdentity{
						IdentifierType:  participantIdentifierType,
						IdentifierValue: r.identifierValue(key),
						DisplayName:     m.Username,
					},
				})
			}
		}
		for _, uid := range m.MentionedUserIDs() {
			addUser(uid)
		}
		for _, rc := range m.Reactions {
			for _, uid := range rc.Users {
				addUser(uid)
			}
		}
	}
	for _, uid := range extraUserIDs {
		addUser(uid)
	}
	publish := func() error {
		fields, err := r.store.ParticipantFTSFieldsContext(ctx, slices.Collect(maps.Values(r.resolving)))
		if err != nil {
			return err
		}
		r.page, r.pageFields = r.resolving, fields
		return nil
	}
	if len(pending) == 0 {
		return publish()
	}

	inputs := make([]store.ConversationParticipantIdentity, len(pending))
	for i, p := range pending {
		inputs[i] = p.input
	}
	results, err := r.store.ResolveConversationParticipantsContext(ctx, room, inputs)
	for _, res := range results {
		if res.MergedParticipantID != 0 {
			r.recordMerge(res.MergedParticipantID, res.ParticipantID)
		}
	}
	if err == nil {
		for i, p := range pending {
			pid := r.currentID(results[i].ParticipantID)
			if p.email != "" {
				r.rich[p.key] = pid
				delete(r.fallback, p.key)
			} else {
				r.fallback[p.key] = pid
			}
			r.resolving[p.key] = pid
		}
		return publish()
	}
	if !errors.Is(err, store.ErrConversationPolicyStale) && !errors.Is(err, store.ErrPersonBindingConflict) {
		return err
	}
	// Fall back per participant so room policy staleness or a single binding
	// conflict degrades cleanly to bare archival identifiers.
	for _, p := range pending {
		pid, resolveErr := r.resolveIdentity(ctx, room, p.key, p.name, p.email)
		if resolveErr != nil {
			return resolveErr
		}
		r.resolving[p.key] = pid
	}
	return publish()
}
