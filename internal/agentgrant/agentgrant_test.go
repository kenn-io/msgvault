package agentgrant

import (
	"context"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExpiredGrantsRemainManageable(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		requirements := require.New(t)
		assertions := assert.New(t)
		registry := NewRegistry()
		id, secret, _, err := registry.Issue("reader", []Permission{PermissionSearchRead}, []SourceRef{{ID: 1, Type: "test", Identifier: "reader@example.test"}}, time.Now().Add(time.Hour))
		requirements.NoError(err)
		time.Sleep(2 * time.Hour)
		_, allowed := registry.Lookup(secret)
		assertions.False(allowed)
		listed := registry.List()
		requirements.Len(listed, 1, "expired grants must remain visible to the owner")
		assertions.Equal(id, listed[0].ID)
		assertions.True(listed[0].ExpiresAt.Before(time.Now()))
		requirements.True(registry.Revoke(id))
		assertions.Empty(registry.List())
	})
}

// TestGrantPermissionsDoNotImply covers proof matrix rows 12 and 13.
func TestGrantPermissionsDoNotImply(t *testing.T) {
	src := SourceRef{ID: 1, Type: "imap", Identifier: "alice@example.com"}

	t.Run("Allows false when source Type differs", func(t *testing.T) {
		g := Grant{
			ID:          "id4",
			Permissions: []Permission{PermissionDraftCreate},
			Sources:     []SourceRef{src},
		}
		different := SourceRef{ID: src.ID, Type: "gmail", Identifier: src.Identifier}
		assert.False(t, g.Allows(PermissionDraftCreate, different))
	})

	t.Run("Allows false when source Identifier differs", func(t *testing.T) {
		g := Grant{
			ID:          "id5",
			Permissions: []Permission{PermissionDraftCreate},
			Sources:     []SourceRef{src},
		}
		different := SourceRef{ID: src.ID, Type: src.Type, Identifier: "bob@example.com"}
		assert.False(t, g.Allows(PermissionDraftCreate, different))
	})

	t.Run("Allows true when source ID differs but Type and Identifier match", func(t *testing.T) {
		// After D7: ID is diagnostic only; matching uses (Type, Identifier).
		g := Grant{
			ID:          "id3",
			Permissions: []Permission{PermissionDraftCreate},
			Sources:     []SourceRef{src},
		}
		sameTypeAndIdentifier := SourceRef{ID: 99, Type: src.Type, Identifier: src.Identifier}
		assert.True(t, g.Allows(PermissionDraftCreate, sameTypeAndIdentifier),
			"same Type+Identifier with different ID must be allowed: ID is diagnostic only")
	})
}

// TestRegistryLifecycle covers proof matrix rows 12 and 13.
func TestRegistryLifecycle(t *testing.T) {
	src := SourceRef{ID: 1, Type: "imap", Identifier: "alice@example.com"}
	perms := []Permission{PermissionDraftCreate}

	t.Run("Issue rejects empty label", func(t *testing.T) {
		r := NewRegistry()
		_, _, _, err := r.Issue("", perms, []SourceRef{src}, time.Time{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "label")
	})

	t.Run("Issue rejects empty permissions", func(t *testing.T) {
		r := NewRegistry()
		_, _, _, err := r.Issue("test", []Permission{}, []SourceRef{src}, time.Time{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "permission")
	})

	t.Run("Issue rejects empty sources", func(t *testing.T) {
		r := NewRegistry()
		_, _, _, err := r.Issue("test", perms, []SourceRef{}, time.Time{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "source")
	})

	t.Run("Issue rejects nonpositive source ID", func(t *testing.T) {
		r := NewRegistry()
		_, _, _, err := r.Issue("test", perms, []SourceRef{{ID: 0, Type: "imap", Identifier: "x"}}, time.Time{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "positive")
	})

	t.Run("Issue rejects negative source ID", func(t *testing.T) {
		r := NewRegistry()
		_, _, _, err := r.Issue("test", perms, []SourceRef{{ID: -1, Type: "imap", Identifier: "x"}}, time.Time{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "positive")
	})

	t.Run("Issue rejects empty source Type", func(t *testing.T) {
		r := NewRegistry()
		_, _, _, err := r.Issue("test", perms, []SourceRef{{ID: 1, Type: "", Identifier: "x"}}, time.Time{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "Type")
	})

	t.Run("Issue rejects empty source Identifier", func(t *testing.T) {
		r := NewRegistry()
		_, _, _, err := r.Issue("test", perms, []SourceRef{{ID: 1, Type: "imap", Identifier: ""}}, time.Time{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "Identifier")
	})

	t.Run("Issue rejects duplicate source Type+Identifier", func(t *testing.T) {
		r := NewRegistry()
		sources := []SourceRef{src, {ID: src.ID + 1, Type: src.Type, Identifier: src.Identifier}}
		_, _, _, err := r.Issue("test", perms, sources, time.Time{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "duplicate")
	})

	t.Run("Issue allows same ID with different Type+Identifier", func(t *testing.T) {
		r := NewRegistry()
		sources := []SourceRef{src, {ID: src.ID, Type: "imap", Identifier: "bob@example.com"}}
		_, _, _, err := r.Issue("test", perms, sources, time.Time{})
		require.NoError(t, err, "same ID with different (Type, Identifier) must be accepted")
	})

	t.Run("Issue rejects unknown permission", func(t *testing.T) {
		r := NewRegistry()
		_, _, _, err := r.Issue("test", []Permission{"unknown.perm"}, []SourceRef{src}, time.Time{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unknown")
	})

	t.Run("Issue rejects wildcard permission", func(t *testing.T) {
		r := NewRegistry()
		_, _, _, err := r.Issue("test", []Permission{"*"}, []SourceRef{src}, time.Time{})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid")
	})

	t.Run("secret has expected prefix", func(t *testing.T) {
		r := NewRegistry()
		_, secret, _, err := r.Issue("test", perms, []SourceRef{src}, time.Time{})
		require.NoError(t, err)
		assert.True(t, strings.HasPrefix(secret, secretPrefix), "secret should start with %s", secretPrefix)
	})

	t.Run("revoked grant fails next Lookup", func(t *testing.T) {
		assert := assert.New(t)
		r := NewRegistry()
		id, secret, _, err := r.Issue("test", perms, []SourceRef{src}, time.Time{})
		require.NoError(t, err)

		// Confirm it works before revocation
		_, ok := r.Lookup(secret)
		assert.True(ok)

		revoked := r.Revoke(id)
		assert.True(revoked)

		_, ok = r.Lookup(secret)
		assert.False(ok)
	})

	t.Run("Revoke nonexistent ID returns false", func(t *testing.T) {
		r := NewRegistry()
		revoked := r.Revoke("nonexistent-id")
		assert.False(t, revoked)
	})

	t.Run("Lookup with wrong secret returns false", func(t *testing.T) {
		r := NewRegistry()
		_, _, _, err := r.Issue("test", perms, []SourceRef{src}, time.Time{})
		require.NoError(t, err)
		_, ok := r.Lookup("wrongsecret")
		assert.False(t, ok)
	})

	t.Run("Close empties the registry", func(t *testing.T) {
		r := NewRegistry()
		_, _, _, err := r.Issue("test", perms, []SourceRef{src}, time.Time{})
		require.NoError(t, err)
		require.Len(t, r.List(), 1)
		r.Close()
		assert.Empty(t, r.List())
	})
}

func TestDraftPermissionsRemainIndependent(t *testing.T) {
	assertions := assert.New(t)
	src := SourceRef{ID: 1, Type: "imap", Identifier: "alice@example.com"}
	for _, permission := range []Permission{PermissionDraftCreate, PermissionDraftEdit, PermissionDraftDelete} {
		grant := Grant{Permissions: []Permission{permission}, Sources: []SourceRef{src}}
		assertions.True(grant.Allows(permission, src))
		for _, other := range []Permission{PermissionDraftCreate, PermissionDraftEdit, PermissionDraftDelete} {
			if other == permission {
				continue
			}
			assertions.False(grant.Allows(other, src))
		}
	}
	assertions.Equal(PermissionDraftEdit, mustKnownPermission(t, "draft.edit"))
	assertions.Equal(PermissionDraftDelete, mustKnownPermission(t, "draft.delete"))
}

func TestCalendarEventReadPermissionCanBeIssued(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	permission := PermissionCalendarEventRead
	assertions.Equal(permission, mustKnownPermission(t, string(permission)))

	source := SourceRef{ID: 1, Type: "gcal", Identifier: "person@example.com/team@example.com"}
	_, _, grant, err := NewRegistry().Issue("calendar-details", []Permission{permission}, []SourceRef{source}, time.Time{})
	requirements.NoError(err)
	assertions.True(grant.Allows(permission, source))
}

func TestCalendarPermissionsRemainIndependent(t *testing.T) {
	assertions := assert.New(t)
	source := SourceRef{ID: 1, Type: "gcal", Identifier: "person@example.com/team@example.com"}
	permissions := []Permission{
		PermissionCalendarRead,
		PermissionCalendarEventRead,
		PermissionCalendarWrite,
		PermissionCalendarInvite,
	}
	for _, permission := range permissions {
		grant := Grant{Permissions: []Permission{permission}, Sources: []SourceRef{source}}
		assertions.True(grant.Allows(permission, source))
		for _, other := range permissions {
			if other != permission {
				assertions.False(grant.Allows(other, source), "%s must not imply %s", permission, other)
			}
		}
	}
}

func mustKnownPermission(t *testing.T, name string) Permission {
	t.Helper()
	permission, ok := KnownPermission(name)
	require.True(t, ok)
	return permission
}

func TestGrantSenderKeysAreFrozenAndDeepCopied(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	r := NewRegistry()
	senders := []string{"alice@example.com", "alias@example.com"}
	incoming := []string{"codes@example.test"}
	source := SourceRef{ID: 5, Type: "imap", Identifier: "imap://alice@example.com", SenderKeys: senders, IncomingSenderKeys: incoming}
	id, secret, issued, err := r.Issue("sender-test", []Permission{PermissionDraftCreate}, []SourceRef{source}, time.Time{})
	requirements.NoError(err)
	senders[0] = "changed@example.com"
	issued.Sources[0].SenderKeys[0] = "mutated@example.com"
	incoming[0] = "changed@example.test"
	issued.Sources[0].IncomingSenderKeys[0] = "returned@example.test"

	lookup, ok := r.Lookup(secret)
	requirements.True(ok)
	assertions.Equal("alice@example.com", lookup.Sources[0].SenderKeys[0])
	assertions.Equal([]string{"codes@example.test"}, lookup.Sources[0].IncomingSenderKeys)
	lookup.Sources[0].IncomingSenderKeys[0] = "lookup@example.test"
	assertions.True(lookup.AllowsSender(PermissionDraftCreate, SourceRef{Type: source.Type, Identifier: source.Identifier}, "alice@example.com"))
	assertions.False(lookup.AllowsSender(PermissionDraftCreate, source, "changed@example.com"))

	listed := r.List()
	assertions.Equal([]string{"codes@example.test"}, listed[0].Sources[0].IncomingSenderKeys)
	listed[0].Sources[0].IncomingSenderKeys[0] = "listed@example.test"
	listed[0].Sources[0].SenderKeys[0] = "list-mutated@example.com"
	again, ok := r.Lookup(secret)
	requirements.True(ok)
	assertions.Equal("alice@example.com", again.Sources[0].SenderKeys[0])
	assertions.Equal([]string{"codes@example.test"}, again.Sources[0].IncomingSenderKeys)
	assertions.Equal(id, again.ID)
}

func TestGrantWithNoSenderKeysHasNoSenderAuthority(t *testing.T) {
	g := Grant{
		Permissions: []Permission{PermissionDraftCreate},
		Sources:     []SourceRef{{Type: "imap", Identifier: "imap://alice@example.com"}},
	}
	assert.False(t, g.AllowsSender(PermissionDraftCreate, SourceRef{Type: "imap", Identifier: "imap://alice@example.com"}, "alice@example.com"))
}

func TestGrantWidenedByMerge(t *testing.T) {
	from, into := SourceRef{Type: "imap", Identifier: "old"}, SourceRef{Type: "imap", Identifier: "live"}
	limited := func(source SourceRef, senders ...string) SourceRef {
		source.IncomingSenderKeys = senders
		return source
	}
	for name, tc := range map[string]struct {
		sources []SourceRef
		want    bool
	}{
		"destination only":            {[]SourceRef{into}, true},
		"history only":                {[]SourceRef{from}, false},
		"both":                        {[]SourceRef{from, into}, false},
		"history limited to a sender": {[]SourceRef{limited(from, "a@example.com"), into}, true},
		"same senders":                {[]SourceRef{limited(from, "a@example.com"), limited(into, "a@example.com")}, false},
		"more senders on destination": {[]SourceRef{limited(from, "a@example.com"), limited(into, "a@example.com", "b@example.com")}, true},
		"history without a limit":     {[]SourceRef{from, limited(into, "a@example.com")}, false},
	} {
		assert.Equal(t, tc.want, Grant{Sources: tc.sources}.WidenedByMerge(from, into), name)
	}
}

func TestSuspendedGrants(t *testing.T) {
	r := NewRegistry()
	source := []SourceRef{{ID: 1, Type: "imap", Identifier: "live"}}
	issue := func(label string) (id, secret string) {
		id, secret, _, err := r.Issue(label, []Permission{PermissionMessageRead}, source, time.Time{})
		require.NoError(t, err)
		return id, secret
	}
	works := func(secret string) bool {
		_, ok := r.Lookup(secret)
		return ok
	}
	all := func(Grant) bool { return true }
	keptID, kept := issue("kept")
	revokedID, revoked := issue("revoked")

	finish, err := r.Suspend(t.Context(), all)
	require.NoError(t, err)
	assert.False(t, works(kept))
	_, ok := r.Use(keptID)
	assert.False(t, ok)
	assert.Len(t, r.List(), 2, "the owner still sees suspended grants")
	assert.True(t, r.Revoke(revokedID))
	assert.Empty(t, finish(false))
	assert.True(t, works(kept))
	assert.False(t, works(revoked), "a grant revoked meanwhile must not come back")

	finish, err = r.Suspend(t.Context(), all)
	require.NoError(t, err)
	_, late := issue("issued meanwhile")
	assert.False(t, works(late))
	assert.Equal(t, []string{"issued meanwhile", "kept"}, finish(true))
	assert.False(t, works(kept))
	assert.False(t, works(late))
	_, after := issue("after")
	assert.True(t, works(after))
}

func TestSuspendWaitsForRunningRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := NewRegistry()
		issue := func(label string) string {
			id, _, _, err := r.Issue(label, []Permission{PermissionMessageRead}, []SourceRef{{ID: 1, Type: "imap", Identifier: label}}, time.Time{})
			require.NoError(t, err)
			return id
		}
		live, other := issue("live"), issue("other")
		doneOther, ok := r.Use(other)
		require.True(t, ok)
		defer doneOther()
		done, ok := r.Use(live)
		require.True(t, ok)
		matchLive := func(g Grant) bool { return g.Label == "live" }

		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		_, err := r.Suspend(ctx, matchLive)
		require.ErrorIs(t, err, ErrInUse)
		require.ErrorContains(t, err, "live")
		again, ok := r.Use(live)
		require.True(t, ok, "the grant works again after the wait was given up")
		again()

		require.True(t, r.Revoke(live))
		suspended := false
		go func() {
			finish, err := r.Suspend(t.Context(), matchLive)
			assert.NoError(t, err)
			suspended = true
			finish(true)
		}()
		synctest.Wait()
		assert.False(t, suspended, "the request of a revoked grant can still be running")
		done()
		synctest.Wait()
		assert.True(t, suspended)
	})
}
