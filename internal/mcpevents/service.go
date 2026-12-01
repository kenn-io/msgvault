package mcpevents

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strconv"
	"sync"
	"time"

	"go.kenn.io/msgvault/internal/agentgrant"
	"go.kenn.io/msgvault/internal/changefeed"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/personscope/resolver"
	"go.kenn.io/msgvault/internal/providercredentials"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/wakeups"
)

type entry struct {
	ID        string             `json:"id"`
	Owner     string             `json:"owner"`
	Arguments MCPEventsArguments `json:"arguments"`
	Origin    string             `json:"origin"`
	Expires   time.Time          `json:"expires_at"`
}

const ownerPrincipal = "owner"

type privateCallback struct {
	URL            string    `json:"url"`
	Secret         string    `json:"secret"`
	PreviousSecret string    `json:"previous_secret,omitempty"`
	PreviousUntil  time.Time `json:"previous_until,omitzero"`
}

type Service struct {
	Store         *store.Store
	TokensDir     string
	Grants        *agentgrant.Registry
	Enabled       bool
	ConfigTargets int
	Now           func() time.Time
	Logger        *slog.Logger
	expiryMu      sync.Mutex
	pinned        map[string]int
	verifiedMu    sync.Mutex
	verified      map[string]time.Time
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now().UTC()
}
func (s *Service) catalog(ctx context.Context) ([]entry, []byte, error) {
	raw, err := s.Store.LoadMCPEventsCatalog(ctx)
	if err != nil {
		return nil, nil, err
	}
	var entries []entry
	if raw != nil {
		if err = json.Unmarshal(raw, &entries, json.RejectUnknownMembers(true)); err != nil {
			return nil, nil, err
		}
	}
	for _, e := range entries {
		if e.Arguments.PersonID < 0 || e.Arguments.SourceID < 0 || (e.Arguments.PersonID > 0) == (e.Arguments.SourceID > 0) {
			return nil, nil, errors.New("invalid events catalog")
		}
	}
	return entries, raw, nil
}
func (s *Service) Available(_ context.Context) bool {
	return s.Enabled && s.Store != nil
}

// callbackOrigin deliberately excludes paths and queries from the credential binding.
func callbackOrigin(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("parse callback URL: %w", err)
	}
	return providercredentials.EndpointOrigin(u.Scheme + "://" + u.Host)
}

func (s *Service) credentialSnapshot(id string) (providercredentials.Snapshot, string, error) {
	snapshot, err := providercredentials.ReadEvents(s.TokensDir)
	if err != nil {
		return snapshot, "", err
	}
	revision, err := snapshot.Revision(providercredentials.EventsID(id))
	return snapshot, revision, err
}

func (s *Service) deleteCredential(id string) error {
	snapshot, revision, err := s.credentialSnapshot(id)
	if err != nil {
		return err
	}
	credentialID := providercredentials.EventsID(id)
	if !snapshot.Stored(credentialID) {
		return nil
	}
	_, err = providercredentials.DeleteIfRevision(s.TokensDir, revision, credentialID, func() error { return nil })
	return err
}
func subscriptionID(owner string, args MCPEventsArguments, url string) string {
	incoming := "missing"
	if args.IncomingOnly != nil {
		incoming = strconv.FormatBool(*args.IncomingOnly)
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%s\x00%d\x00%d\x00%s\x00%s", owner, Name, args.PersonID, args.SourceID, incoming, url)))
	return hex.EncodeToString(sum[:16])
}

// wireID hides the internal generation used to distinguish expired leases.
func wireID(owner, id string) string {
	if isGrantOwner(owner) && len(id) == 64 {
		return id[:32]
	}
	return id
}

// Delegated IDs combine the existing identity digest with a random generation.
// The catalog can find an identity without opening private credentials, including
// when those credentials are missing; a new generation prevents expired replay.
func find(entries []entry, owner string, args MCPEventsArguments, url string) int {
	id := subscriptionID(owner, args, url)
	for i, e := range entries {
		if e.Owner != owner {
			continue
		}
		if owner == ownerPrincipal && e.ID == id {
			return i
		}
		if isGrantOwner(owner) && len(e.ID) == 64 && e.ID[:32] == id {
			return i
		}
	}
	return -1
}

// Subscribe requires a request returned by DecodeSubscribe.
func (s *Service) Subscribe(ctx context.Context, in MCPEventsSubscribeRequest, owner string, verify func(context.Context, string, string, []byte) error, authorize func(context.Context, bool) error) (MCPEventsSubscribeResult, error) {
	var out MCPEventsSubscribeResult
	if !s.Enabled || s.Store == nil {
		return out, failure(Unavailable, "disabled")
	}
	if err := s.purgeExpired(ctx); err != nil {
		return out, failure(Unavailable, "store_unavailable")
	}
	if owner == ownerPrincipal {
		filter := in.Arguments.filter()
		if _, err := changefeed.ResolveFilter(ctx, s.Store, filter); err != nil {
			if errors.Is(err, store.ErrPersonNotFound) || errors.Is(err, resolver.ErrEmptyPopulation) {
				return out, failure(InvalidParams, "invalid_scope")
			}
			return out, failure(Unavailable, "store_unavailable")
		}
		if in.Arguments.SourceID != 0 {
			if _, err := s.Store.GetSourceByIDContext(ctx, in.Arguments.SourceID); err != nil {
				if errors.Is(err, store.ErrSourceNotFound) {
					return out, failure(InvalidParams, "invalid_scope")
				}
				return out, failure(Unavailable, "store_unavailable")
			}
		}
	}
	var challengedID string
	var challengedRefresh bool
	var ownerHead *store.WakeupState
	var pinnedID string
	defer func() {
		if pinnedID != "" {
			s.expiryMu.Lock()
			s.pinned[pinnedID]--
			if s.pinned[pinnedID] == 0 {
				delete(s.pinned, pinnedID)
			}
			s.expiryMu.Unlock()
		}
	}()
	for {
		// Pin a live delegated generation atomically with expiry sweeps. No
		// lock is held during authorization or the callback challenge.
		pinRead := owner != ownerPrincipal && challengedID == "" && pinnedID == ""
		if pinRead {
			s.expiryMu.Lock()
		}
		entries, raw, err := s.catalog(ctx)
		if err != nil {
			if pinRead {
				s.expiryMu.Unlock()
			}
			return out, failure(Unavailable, "store_unavailable")
		}
		index := find(entries, owner, in.Arguments, in.Delivery.URL)
		refresh := index >= 0
		if pinRead {
			if refresh && !s.now().Before(entries[index].Expires) {
				pinned := s.pinned[entries[index].ID] != 0
				s.expiryMu.Unlock()
				if pinned {
					return out, failure(Unavailable, "verification_changed")
				}
				if err := s.purgeExpired(ctx); err != nil {
					return out, failure(Unavailable, "store_unavailable")
				}
				continue
			}
			if refresh {
				pinnedID = entries[index].ID
				if s.pinned == nil {
					s.pinned = make(map[string]int)
				}
				s.pinned[pinnedID]++
			}
			s.expiryMu.Unlock()
		}
		// Only recreate an expired challenged generation that this call removes.
		// A concurrent unsubscribe or replacement must remain a fence.
		if challengedID != "" && challengedRefresh && owner != ownerPrincipal && refresh && entries[index].ID == challengedID && !s.now().Before(entries[index].Expires) {
			removed, err := s.removeEntryAndCredential(ctx, entries, raw, index)
			if err != nil {
				return out, failure(Unavailable, "store_unavailable")
			}
			if !removed {
				continue
			}
			var b [16]byte
			if _, err := rand.Read(b[:]); err != nil {
				return out, failure(Unavailable, "random_unavailable")
			}
			challengedID = subscriptionID(owner, in.Arguments, in.Delivery.URL) + hex.EncodeToString(b[:])
			challengedRefresh = false
			continue
		}
		if challengedID != "" && owner == ownerPrincipal {
			if err := s.purgeExpired(ctx); err != nil {
				return out, failure(Unavailable, "store_unavailable")
			}
			entries, raw, err = s.catalog(ctx)
			if err != nil {
				return out, failure(Unavailable, "store_unavailable")
			}
			index = find(entries, owner, in.Arguments, in.Delivery.URL)
			refresh = index >= 0
		}
		id := challengedID
		expires := s.now().Add(in.TTL.Duration())
		if challengedID != "" {
			if grantID, ok := agentgrant.OwnerID(owner); ok {
				grant, live := s.Grants.LookupID(grantID, agentgrant.PermissionSearchRead)
				if !live {
					return out, failure(Forbidden, "permission_denied")
				}
				if !grant.ExpiresAt.IsZero() && grant.ExpiresAt.Before(expires) {
					expires = grant.ExpiresAt
				}
			}
			if owner != ownerPrincipal && ((challengedRefresh && !refresh) || (refresh && entries[index].ID != challengedID)) {
				return out, failure(Unavailable, "verification_changed")
			}
		}
		var state store.WakeupState
		if refresh {
			if len(entries)+s.ConfigTargets > 32 {
				return out, failure(ResourceExhausted, "subscriptions")
			}
			id = entries[index].ID
			var position []byte
			state, position, err = s.Store.LoadWakeupStateKey(ctx, store.MCPEventsPositionKey(id))
			if err != nil || position == nil {
				return out, failure(Unavailable, "store_unavailable")
			}
		} else if challengedID == "" {
			id = subscriptionID(owner, in.Arguments, in.Delivery.URL)
			if owner != ownerPrincipal {
				var b [16]byte
				if _, err = rand.Read(b[:]); err != nil {
					return out, failure(Unavailable, "random_unavailable")
				}
				id += hex.EncodeToString(b[:])
			}
		}
		if (challengedID != "" || !refresh) && authorize != nil {
			if err := authorize(ctx, !refresh); err != nil {
				return out, err
			}
		}
		var initial *store.WakeupState
		if !refresh {
			owned := 0
			for _, e := range entries {
				if e.Owner == owner {
					owned++
				}
			}
			if len(entries)+s.ConfigTargets >= 32 || (owner != ownerPrincipal && owned >= 4) {
				return out, failure(ResourceExhausted, "subscriptions")
			}
			if initial = ownerHead; initial == nil && (challengedID != "" || owner == ownerPrincipal) {
				if initial, err = s.feedHead(ctx); err != nil {
					return out, err
				}
			}
		}
		if challengedID == "" {
			if s.callbackVerified(owner, in.Delivery.URL) {
				challengedID, challengedRefresh, ownerHead = id, refresh, initial
				continue
			}
			if err := verify(ctx, in.Delivery.URL, wireID(owner, id), in.secret); err != nil {
				var callbackErr *Error
				if errors.As(err, &callbackErr) && (callbackErr.Code == Unavailable || callbackErr.Code == Forbidden || callbackErr.Code == ResourceExhausted) {
					return out, callbackErr
				}
				reason := "challenge_failed"
				if errors.As(err, &callbackErr) {
					reason = CallbackReason(callbackErr.Reason)
				}
				return out, failure(CallbackEndpoint, reason)
			}
			s.rememberCallback(owner, in.Delivery.URL, in.TTL.Duration())
			challengedID, challengedRefresh, ownerHead = id, refresh, initial
			continue
		}
		origin, err := callbackOrigin(in.Delivery.URL)
		if err != nil {
			return out, failure(InvalidParams, "invalid_callback")
		}
		previous, revision, credentialErr := s.credentialSnapshot(id)
		if credentialErr != nil {
			return out, failure(Unavailable, "credential_unavailable")
		}
		if refresh && !s.now().Before(entries[index].Expires) {
			continue
		}
		callback := privateCallback{URL: in.Delivery.URL, Secret: base64.StdEncoding.EncodeToString(in.secret)}
		if refresh {
			encoded, _, resolveErr := previous.Resolve(providercredentials.EventsID(id), origin, "", nil)
			var old privateCallback
			if resolveErr == nil && json.Unmarshal([]byte(encoded), &old, json.RejectUnknownMembers(true)) == nil && old.URL == in.Delivery.URL {
				if old.Secret != callback.Secret && old.Secret != "" {
					callback.PreviousSecret, callback.PreviousUntil = old.Secret, s.now().Add(time.Minute)
				} else if s.now().Before(old.PreviousUntil) {
					callback.PreviousSecret, callback.PreviousUntil = old.PreviousSecret, old.PreviousUntil
				}
			}
		}
		private, err := json.Marshal(callback)
		if err != nil {
			return out, failure(Unavailable, "credential_unavailable")
		}
		item := entry{ID: id, Owner: owner, Arguments: in.Arguments, Origin: origin, Expires: expires}
		if refresh {
			entries[index] = item
		} else {
			entries = append(entries, item)
		}
		next, err := json.Marshal(entries)
		if err != nil {
			return out, failure(Unavailable, "store_unavailable")
		}
		createID := ""
		if initial != nil {
			createID = id
		}
		ok, err := s.Store.SwapMCPEventsCatalog(ctx, raw, next, createID, initial, "")
		if err != nil {
			return out, failure(Unavailable, "store_unavailable")
		}
		if !ok {
			continue
		}
		_, err = providercredentials.PutIfRevision(s.TokensDir, revision, providercredentials.EventsID(id), origin, string(private))
		if err != nil {
			if !s.rollbackSubscribe(ctx, entries, raw, next, initial != nil) {
				return out, failure(Unavailable, "store_unavailable")
			}
			return out, failure(Unavailable, "credential_unavailable")
		}
		status := MCPEventsDeliveryStatus{Active: true}
		status.LastDeliveryAt = state.LastDeliveryAt
		status.LastError = state.LastError
		status.FailedSince = state.FailedSince
		if index >= 0 && !previous.Stored(providercredentials.EventsID(id)) {
			status.LastError = "secret_unavailable"
			status.FailedSince = nil
		}
		return MCPEventsSubscribeResult{ID: wireID(owner, id), RefreshBefore: expires, DeliveryStatus: status}, nil
	}
}

// feedHead reads the change-feed head a new subscription position starts from.
func (s *Service) feedHead(ctx context.Context) (*store.WakeupState, error) {
	page, err := s.Store.ListChangedMessages(ctx, store.ChangedMessagesCursor{}, 1)
	if err != nil || page.CompleteThrough.IsZero() {
		return nil, failure(Unavailable, "head_unavailable")
	}
	return &store.WakeupState{At: page.CompleteThrough}, nil
}

// rollbackSubscribe undoes the catalog write after the credential write failed:
// a new entry is removed, and a refresh gets the catalog bytes it replaced. Both
// are one compare-and-swap on the bytes this call published, so a catalog changed
// meanwhile is left alone. It reports whether the swap took effect.
func (s *Service) rollbackSubscribe(ctx context.Context, entries []entry, raw, next []byte, created bool) bool {
	// Finish undoing the published catalog even if the request was canceled.
	ctx = context.WithoutCancel(ctx)
	var ok bool
	var err error
	if created {
		ok, err = s.removeEntry(ctx, entries, next, len(entries)-1)
	} else {
		ok, err = s.Store.SwapMCPEventsCatalog(ctx, next, raw, "", nil, "")
	}
	return err == nil && ok
}

// Unsubscribe requires a request returned by DecodeUnsubscribe.
func (s *Service) Unsubscribe(ctx context.Context, in MCPEventsUnsubscribeRequest, owner string) error {
	if s.Store == nil {
		return failure(Unavailable, "store_unavailable")
	}
	entries, raw, err := s.catalog(ctx)
	if err != nil {
		return failure(Unavailable, "store_unavailable")
	}
	idx := find(entries, owner, in.Arguments, in.Delivery.URL)
	if idx < 0 {
		return failure(NotFound, "subscription")
	}
	ok, err := s.removeEntryAndCredential(ctx, entries, raw, idx)
	if err != nil || !ok {
		return failure(Unavailable, "store_unavailable")
	}
	return nil
}

func (s *Service) removeEntry(ctx context.Context, entries []entry, raw []byte, index int) (bool, error) {
	id := entries[index].ID
	entries = append(entries[:index:index], entries[index+1:]...)
	next, err := json.Marshal(entries)
	if err != nil {
		return false, err
	}
	return s.Store.SwapMCPEventsCatalog(ctx, raw, next, "", nil, id)
}

func (s *Service) removeEntryAndCredential(ctx context.Context, entries []entry, raw []byte, index int) (bool, error) {
	id := entries[index].ID
	ok, err := s.removeEntry(ctx, entries, raw, index)
	if err != nil || !ok {
		return ok, err
	}
	if credentialErr := s.deleteCredential(id); credentialErr != nil {
		s.logger().Warn("wakeup credential cleanup failed", "id", id, "category", "credential_unavailable")
	}
	return ok, err
}

func (s *Service) logger() *slog.Logger {
	if s.Logger != nil {
		return s.Logger
	}
	return slog.Default()
}

// purgeExpired removes expired entries, credentials and positions.
func (s *Service) purgeExpired(ctx context.Context) error {
	s.expiryMu.Lock()
	defer s.expiryMu.Unlock()
	for {
		entries, raw, err := s.catalog(ctx)
		if err != nil {
			return err
		}
		index := -1
		for i, e := range entries {
			if !s.now().Before(e.Expires) && s.pinned[e.ID] == 0 {
				index = i
				break
			}
		}
		if index < 0 {
			return nil
		}
		if _, err = s.removeEntryAndCredential(ctx, entries, raw, index); err != nil {
			return err
		}
	}
}

// Native loads live subscriptions and removes expired definitions before delivery.
func (s *Service) Native(ctx context.Context) ([]wakeups.Subscription, error) {
	if !s.Enabled {
		return nil, nil
	}
	if err := s.purgeExpired(ctx); err != nil {
		return nil, err
	}
reload:
	entries, raw, err := s.catalog(ctx)
	if err != nil || len(entries) == 0 {
		return nil, err
	}
	credentials, err := providercredentials.ReadEvents(s.TokensDir)
	if err != nil {
		return nil, err
	}
	var out []wakeups.Subscription
	logger := s.logger()
	for index, e := range entries {
		if !s.now().Before(e.Expires) {
			continue
		}
		if e.Owner != ownerPrincipal && !isGrantOwner(e.Owner) {
			continue
		}
		revoked := false
		if grantID, ok := agentgrant.OwnerID(e.Owner); ok {
			grant, live := s.Grants.LookupID(grantID, agentgrant.PermissionSearchRead)
			revoked = !live && s.Grants.WasRevoked(grantID)
			if !live && !revoked {
				_, err := s.removeEntryAndCredential(ctx, entries, raw, index)
				if err != nil {
					return nil, err
				}
				// Removal changes the catalog CAS value; reload on either outcome.
				goto reload
			}
			if live && e.Arguments.SourceID != 0 {
				sources, err := s.Store.ListSourcesContext(ctx, "")
				if err != nil {
					return nil, err
				}
				revoked = true
				for _, source := range sources {
					if source.ID == e.Arguments.SourceID && grant.MatchesSource(agentgrant.SourceRef{Type: source.SourceType, Identifier: source.Identifier}) {
						revoked = false
						break
					}
				}
			}
		}
		if len(out) >= max(0, 32-s.ConfigTargets) && !revoked {
			logger.Warn("native wakeup unavailable", "id", e.ID, "category", "over_limit")
			continue
		}
		encoded, _, err := credentials.Resolve(providercredentials.EventsID(e.ID), e.Origin, "", nil)
		var private privateCallback
		decodeErr := json.Unmarshal([]byte(encoded), &private, json.RejectUnknownMembers(true))
		secret, secretErr := base64.StdEncoding.DecodeString(private.Secret)
		origin, originErr := callbackOrigin(private.URL)
		if err != nil || decodeErr != nil || secretErr != nil || len(secret) == 0 || originErr != nil || origin != e.Origin || config.ValidateWakeupDestination(private.URL) != nil || find([]entry{e}, e.Owner, e.Arguments, private.URL) < 0 {
			if revoked {
				_, err := s.removeEntryAndCredential(ctx, entries, raw, index)
				return out, err
			}
			logger.Debug("native wakeup unavailable", "id", e.ID, "category", "secret_unavailable")
			continue
		}
		f := e.Arguments.filter()
		sub := wakeups.NewSubscription(wireID(e.Owner, e.ID), private.URL, secret, f, 72*time.Hour, 10*time.Second, nil, nil)
		sub.Native, sub.Expires = true, e.Expires
		if s.now().Before(private.PreviousUntil) {
			sub.PreviousSecret, _ = base64.StdEncoding.DecodeString(private.PreviousSecret)
			sub.PreviousUntil = private.PreviousUntil
		}
		sub.StateKey = store.MCPEventsPositionKey(e.ID)
		if revoked {
			// Tear down under the setup gate; the engine sends after releasing it.
			removed, err := s.removeEntryAndCredential(ctx, entries, raw, index)
			if err != nil {
				return nil, err
			}
			if !removed {
				return out, nil
			}
			sub.Terminated = true
			out = append(out, sub)
			return out, nil
		}
		if id, ok := agentgrant.OwnerID(e.Owner); ok {
			sub.GrantID, sub.Grants = id, s.Grants
		}
		id, owner := e.ID, e.Owner
		sub.CurrentExpiry = func(ctx context.Context) (time.Time, bool, error) {
			entries, _, err := s.catalog(ctx)
			if err != nil {
				return time.Time{}, false, err
			}
			for _, current := range entries {
				if current.Owner == owner && current.ID == id {
					return current.Expires, true, nil
				}
			}
			return time.Time{}, false, nil
		}
		sub.CurrentCredentials = func(ctx context.Context) ([]byte, []byte, time.Time, bool, error) {
			entries, _, err := s.catalog(ctx)
			if err != nil {
				return nil, nil, time.Time{}, false, err
			}
			for _, current := range entries {
				if current.Owner != owner || current.ID != id {
					continue
				}
				credentials, err := providercredentials.ReadEvents(s.TokensDir)
				if err != nil {
					return nil, nil, time.Time{}, false, err
				}
				encoded, _, err := credentials.Resolve(providercredentials.EventsID(id), current.Origin, "", nil)
				if err != nil {
					return nil, nil, time.Time{}, false, err
				}
				var callback privateCallback
				if err := json.Unmarshal([]byte(encoded), &callback, json.RejectUnknownMembers(true)); err != nil {
					return nil, nil, time.Time{}, false, err
				}
				origin, err := callbackOrigin(callback.URL)
				if err != nil || origin != current.Origin || config.ValidateWakeupDestination(callback.URL) != nil || find([]entry{current}, owner, current.Arguments, callback.URL) < 0 {
					return nil, nil, time.Time{}, false, errors.New("invalid native callback")
				}
				secret, err := base64.StdEncoding.DecodeString(callback.Secret)
				if err != nil || len(secret) == 0 {
					return nil, nil, time.Time{}, false, errors.New("invalid native secret")
				}
				previous, err := base64.StdEncoding.DecodeString(callback.PreviousSecret)
				if err != nil {
					return nil, nil, time.Time{}, false, fmt.Errorf("decode previous native secret: %w", err)
				}
				return secret, previous, callback.PreviousUntil, true, nil
			}
			return nil, nil, time.Time{}, false, nil
		}
		out = append(out, sub)
	}
	return out, nil
}

func isGrantOwner(owner string) bool { _, ok := agentgrant.OwnerID(owner); return ok }

// Verification is process-local soft state scoped to a principal and URL.
func (s *Service) callbackVerified(owner, url string) bool {
	s.verifiedMu.Lock()
	defer s.verifiedMu.Unlock()
	return s.now().Before(s.verified[owner+"\x00"+url])
}
func (s *Service) rememberCallback(owner, url string, ttl time.Duration) {
	s.verifiedMu.Lock()
	defer s.verifiedMu.Unlock()
	now := s.now()
	if s.verified == nil {
		s.verified = make(map[string]time.Time)
	}
	for key, expires := range s.verified {
		if !now.Before(expires) {
			delete(s.verified, key)
		}
	}
	if len(s.verified) < 32 {
		s.verified[owner+"\x00"+url] = now.Add(min(ttl, time.Hour))
	}
}
