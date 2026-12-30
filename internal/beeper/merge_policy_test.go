package beeper

import (
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/beeper/wire"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/beepertest"
)

const (
	policyMemberID    = "!signal-member:example.test"
	policyContainerID = "!container:example.test"
)

func policyParticipants() []map[string]any {
	return []map[string]any{
		{"id": "@self:example.test", "fullName": "Self Example", "isSelf": true},
		{"id": "@peer:example.test", "fullName": "Casey Example"},
	}
}

func policyMessage(id string, key int, at time.Time) beepertest.Message {
	return beepertest.Message{
		ID: id, ChatID: policyMemberID, AccountID: "signal", SortKey: key, Timestamp: at,
		Text: "private " + id, SenderID: "@peer:example.test",
	}
}

func policyContainer(at time.Time, msgs ...beepertest.Message) *beepertest.Chat {
	return &beepertest.Chat{
		ID: policyContainerID, AccountID: "beeper", MemberAccountIDs: []string{"signal", "whatsapp"},
		Merge:   &wire.ChatMerge{ChatIDs: []string{policyMemberID, "!wa:example.test"}},
		Network: "Beeper", Type: "single", LastActivity: at, Participants: policyParticipants(), Msgs: msgs,
	}
}

func policyMember(at time.Time, msgs ...beepertest.Message) *beepertest.Chat {
	return &beepertest.Chat{
		ID: policyMemberID, AccountID: "signal", Network: "Signal", Type: "single",
		LastActivity: at, Participants: policyParticipants(), Msgs: msgs,
	}
}

// messageTiers maps each archived message to its conversation's effective tier.
func messageTiers(t *testing.T, st *store.Store) map[string]string {
	t.Helper()
	rows, err := st.DB().QueryContext(t.Context(), `SELECT m.source_message_id, p.effective_tier
		FROM messages m JOIN conversation_policy p ON p.conversation_id = m.conversation_id`)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	tiers := map[string]string{}
	for rows.Next() {
		var id, tier string
		require.NoError(t, rows.Scan(&id, &tier))
		tiers[id] = tier
	}
	require.NoError(t, rows.Err())
	return tiers
}

// policyServer also serves an unrelated chat, which keeps proving that the
// account's message IDs are stable while the chats under test come and go.
func policyServer(t *testing.T, at time.Time) *beepertest.Server {
	t.Helper()
	f := beepertest.New(t)
	f.PageSize = 1
	f.AddChat(&beepertest.Chat{
		ID: "!unrelated:example.test", AccountID: "signal", Network: "Signal", Type: "single",
		LastActivity: at.Add(time.Hour / 2), Participants: policyParticipants(),
		Msgs: []beepertest.Message{{ID: "unrelated", SortKey: 1, Timestamp: at, Text: "hi", SenderID: "@peer:example.test"}},
	})
	return f
}

func TestBeeperMergeKeepsExclusion(t *testing.T) {
	for _, interrupted := range []bool{false, true} {
		t.Run(map[bool]string{false: "complete sync", true: "stopped after the new message"}[interrupted], func(t *testing.T) {
			now := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
			f := policyServer(t, now)
			old := policyMessage("old", 1, now)
			member := policyMember(now, old)
			f.AddChat(member)
			imp, st, closeServer := newTestImporter(t, f)
			t.Cleanup(closeServer)
			opts := ImportOptions{AccountID: "signal", NoMedia: true}
			sum, err := imp.Import(t.Context(), opts)
			require.NoError(t, err)
			require.NoError(t, st.SetConversationPolicyOverride(t.Context(), sum.SourceID, policyMemberID, conversationpolicy.Cold))

			later := now.Add(time.Minute)
			f.Mu.Lock()
			member.MergedIntoChatID = policyContainerID
			member.LastActivity = later
			if interrupted {
				f.FailMessageListCursor = map[string]string{policyContainerID: "2"}
			}
			f.Mu.Unlock()
			f.AddChat(policyContainer(later, old, policyMessage("new", 2, later)))
			_, err = imp.Import(t.Context(), opts)
			if !interrupted {
				require.NoError(t, err)
			}
			assert.Equal(t, map[string]string{"unrelated": "full", "old": "cold", "new": "cold"}, messageTiers(t, st))
		})
	}
}

func TestBeeperSplitKeepsExclusion(t *testing.T) {
	for _, archivedBefore := range []bool{false, true} {
		t.Run(map[bool]string{false: "first seen merged", true: "archived before the merge"}[archivedBefore], func(t *testing.T) {
			now := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
			f := policyServer(t, now)
			old := policyMessage("old", 1, now)
			member := policyMember(now, old)
			f.AddChat(member)
			imp, st, closeServer := newTestImporter(t, f)
			t.Cleanup(closeServer)
			opts := ImportOptions{AccountID: "signal", NoMedia: true}
			if archivedBefore {
				_, err := imp.Import(t.Context(), opts)
				require.NoError(t, err)
			}
			merged := now.Add(time.Minute)
			f.Mu.Lock()
			member.MergedIntoChatID = policyContainerID
			member.LastActivity = merged
			f.Mu.Unlock()
			f.AddChat(policyContainer(merged, old))
			sum, err := imp.Import(t.Context(), opts)
			require.NoError(t, err)
			require.NoError(t, st.SetConversationPolicyOverride(t.Context(), sum.SourceID, policyContainerID, conversationpolicy.Cold))

			later := merged.Add(time.Minute)
			f.Mu.Lock()
			f.Chats = f.Chats[:1]
			f.Mu.Unlock()
			f.AddChat(policyMember(later, old, policyMessage("new", 2, later)))
			_, err = imp.Import(t.Context(), opts)
			require.NoError(t, err)
			assert.Equal(t, map[string]string{"unrelated": "full", "old": "cold", "new": "cold"}, messageTiers(t, st))
		})
	}
}

func TestBeeperMergeRespectsTierAndLaterChoices(t *testing.T) {
	const nextID = "!next:example.test"
	now := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	type syncFunc func(...*beepertest.Chat) map[string]string
	type tierFunc func(string, conversationpolicy.Tier)
	setupStore := func(t *testing.T) (*store.Store, syncFunc, tierFunc) {
		t.Helper()
		f := policyServer(t, now)
		f.PageSize = 10
		f.AddChat(policyMember(now, policyMessage("old", 1, now)))
		imp, st, closeServer := newTestImporter(t, f)
		t.Cleanup(closeServer)
		opts := ImportOptions{AccountID: "signal", NoMedia: true}
		sum, err := imp.Import(t.Context(), opts)
		require.NoError(t, err)
		sync := func(chats ...*beepertest.Chat) map[string]string {
			f.Mu.Lock()
			f.Chats = append(f.Chats[:1], chats...)
			f.Mu.Unlock()
			_, err := imp.Import(t.Context(), opts)
			require.NoError(t, err)
			tiers := messageTiers(t, st)
			delete(tiers, "unrelated")
			return tiers
		}
		setTier := func(chatID string, tier conversationpolicy.Tier) {
			require.NoError(t, st.SetConversationPolicyOverride(t.Context(), sum.SourceID, chatID, tier))
		}
		return st, sync, setTier
	}
	setup := func(t *testing.T) (syncFunc, tierFunc) {
		t.Helper()
		_, sync, setTier := setupStore(t)
		return sync, setTier
	}
	// merged returns the member and the container that now holds its messages,
	// the last of which has the given number.
	merged := func(containerID string, last int) []*beepertest.Chat {
		at := now.Add(time.Duration(last) * time.Minute)
		member := policyMember(at)
		member.MergedIntoChatID = containerID
		msgs := []beepertest.Message{policyMessage("old", 1, now)}
		for i := 2; i <= last; i++ {
			msgs = append(msgs, policyMessage("new"+strconv.Itoa(i), i, now.Add(time.Duration(i)*time.Minute)))
		}
		container := policyContainer(at, msgs...)
		container.ID = containerID
		return []*beepertest.Chat{member, container}
	}

	t.Run("stub", func(t *testing.T) {
		sync, setTier := setup(t)
		setTier(policyMemberID, conversationpolicy.Stub)
		assert.Equal(t, map[string]string{"old": "stub"}, sync(merged(policyContainerID, 2)...))
	})
	t.Run("skip", func(t *testing.T) {
		sync, setTier := setup(t)
		setTier(policyMemberID, conversationpolicy.Skip)
		assert.Equal(t, map[string]string{"old": "skip"}, sync(merged(policyContainerID, 2)...))
	})
	t.Run("choice made for the merged chat", func(t *testing.T) {
		sync, setTier := setup(t)
		setTier(policyMemberID, conversationpolicy.Cold)
		assert.Equal(t, map[string]string{"old": "cold", "new2": "cold"}, sync(merged(policyContainerID, 2)...))
		setTier(policyContainerID, "")
		assert.Equal(t, map[string]string{"old": "full", "new2": "full", "new3": "full"}, sync(merged(policyContainerID, 3)...))
	})
	t.Run("merged again", func(t *testing.T) {
		sync, setTier := setup(t)
		sync(merged(policyContainerID, 2)...)
		setTier(policyContainerID, conversationpolicy.Cold)
		assert.Equal(t, map[string]string{"old": "cold", "new2": "cold", "new3": "cold"}, sync(merged(nextID, 3)...))
	})
	t.Run("full from before the merge does not undo a later choice", func(t *testing.T) {
		sync, setTier := setup(t)
		setTier(policyMemberID, conversationpolicy.Full)
		sync(merged(policyContainerID, 2)...)
		setTier(policyContainerID, conversationpolicy.Cold)
		at := now.Add(3 * time.Minute)
		split := policyMember(at, policyMessage("old", 1, now), policyMessage("new3", 3, at))
		assert.Equal(t, map[string]string{"old": "cold", "new2": "cold", "new3": "cold"}, sync(split))
	})
	t.Run("full from before a member left and came back", func(t *testing.T) {
		sync, setTier := setup(t)
		sync(merged(policyContainerID, 2)...)
		setTier(policyContainerID, conversationpolicy.Full)
		sync(merged(nextID, 3)...)
		// The first container is still in use without the member.
		others := policyContainer(now.Add(4 * time.Minute))
		others.Merge = &wire.ChatMerge{ChatIDs: []string{"!wa:example.test"}}
		sync(append(merged(nextID, 3), others)...)
		setTier(nextID, conversationpolicy.Cold)
		tiers := sync(merged(policyContainerID, 5)...)
		assert.Equal(t, "cold", tiers["new5"])
	})
	t.Run("full chosen again after the split", func(t *testing.T) {
		sync, setTier := setup(t)
		setTier(policyMemberID, conversationpolicy.Full)
		sync(merged(policyContainerID, 2)...)
		setTier(policyContainerID, conversationpolicy.Cold)
		split := func(last int) *beepertest.Chat {
			at := now.Add(time.Duration(last) * time.Minute)
			return policyMember(at, policyMessage("old", 1, now), policyMessage("new"+strconv.Itoa(last), last, at))
		}
		assert.Equal(t, "cold", sync(split(3))["new3"])
		setTier(policyMemberID, conversationpolicy.Full)
		assert.Equal(t, "full", sync(split(4))["new4"])
	})
	t.Run("full from before a second merge into the same chat", func(t *testing.T) {
		sync, setTier := setup(t)
		sync(merged(policyContainerID, 2)...)
		setTier(policyContainerID, conversationpolicy.Full)
		at := now.Add(3 * time.Minute)
		sync(policyMember(at, policyMessage("old", 1, now), policyMessage("new2", 2, now.Add(2*time.Minute)), policyMessage("new3", 3, at)))
		setTier(policyMemberID, conversationpolicy.Cold)
		assert.Equal(t, map[string]string{"old": "cold", "new2": "cold", "new3": "cold", "new4": "cold"}, sync(merged(policyContainerID, 4)...))
	})
	t.Run("merged by an earlier version", func(t *testing.T) {
		st, sync, setTier := setupStore(t)
		sync(merged(policyContainerID, 2)...)
		setTier(policyMemberID, conversationpolicy.Cold)
		assert.Equal(t, map[string]string{"old": "full", "new2": "full"}, sync(merged(policyContainerID, 2)...))
		// Progress saved by an earlier version does not record the merge.
		for _, column := range []string{"cursor_before", "cursor_after"} {
			_, err := st.DB().ExecContext(t.Context(), `UPDATE sync_runs SET `+column+` = REPLACE(`+column+`, '"merged_into"', '"unknown"')`)
			require.NoError(t, err)
		}
		assert.Equal(t, map[string]string{"old": "cold", "new2": "cold"}, sync(merged(policyContainerID, 2)...))
	})
}

func TestBeeperMergeAppliesConfiguredMemberBeforeFirstImport(t *testing.T) {
	now := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	for account, want := range map[string]string{"signal": "cold", "whatsapp": "full"} {
		t.Run("rule for "+account, func(t *testing.T) {
			f := policyServer(t, now)
			f.AddChat(policyContainer(now, policyMessage("first", 1, now)))
			imp, st, closeServer := newTestImporter(t, f)
			t.Cleanup(closeServer)
			settings := conversationpolicy.DefaultSettings()
			settings.Overrides = []conversationpolicy.Override{{
				SourceType: "beeper", SourceIdentifier: account, ConversationID: policyMemberID, Tier: conversationpolicy.Cold,
			}}
			_, err := st.ConfigureConversationPolicy(t.Context(), settings, now)
			require.NoError(t, err)
			_, err = imp.Import(t.Context(), ImportOptions{AccountID: "signal", NoMedia: true})
			require.NoError(t, err)
			assert.Equal(t, map[string]string{"unrelated": "full", "first": want}, messageTiers(t, st))
		})
	}
}

// The WhatsApp member moves from one container to another. The Signal chat in
// the first container is cold, and the one in the second is not.
func TestBeeperMergeIgnoresMovedMemberOfOtherAccount(t *testing.T) {
	const otherID = "!other-signal:example.test"
	now := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	f := policyServer(t, now)
	first := policyContainer(now, policyMessage("cold chat", 1, now))
	f.AddChat(first)
	f.AddChat(&beepertest.Chat{ID: "!wa:example.test", AccountID: "whatsapp", Network: "WhatsApp", Type: "single", LastActivity: now, Participants: policyParticipants()})
	imp, st, closeServer := newTestImporter(t, f)
	t.Cleanup(closeServer)
	opts := ImportOptions{AccountID: "signal", NoMedia: true}
	sum, err := imp.Import(t.Context(), opts)
	require.NoError(t, err)
	require.NoError(t, st.SetConversationPolicyOverride(t.Context(), sum.SourceID, policyContainerID, conversationpolicy.Cold))

	later := now.Add(time.Minute)
	message := policyMessage("other chat", 2, later)
	message.ChatID = otherID
	second := policyContainer(later, message)
	second.ID = "!second:example.test"
	second.Merge = &wire.ChatMerge{ChatIDs: []string{otherID, "!wa:example.test"}}
	f.Mu.Lock()
	first.Merge = &wire.ChatMerge{ChatIDs: []string{policyMemberID}}
	f.Mu.Unlock()
	f.AddChat(second)
	_, err = imp.Import(t.Context(), opts)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"unrelated": "full", "cold chat": "cold", "other chat": "full"}, messageTiers(t, st))
}

// Beeper listed the member only inside its first container, so it has no
// conversation of its own, and no archived message moves to the second one.
func TestBeeperMergeKeepsExclusionOfMemberSeenOnlyMerged(t *testing.T) {
	for _, tier := range []conversationpolicy.Tier{conversationpolicy.Cold, conversationpolicy.Skip} {
		t.Run(string(tier), func(t *testing.T) {
			now := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
			f := policyServer(t, now)
			first := policyContainer(now, policyMessage("old", 1, now))
			f.AddChat(first)
			imp, st, closeServer := newTestImporter(t, f)
			t.Cleanup(closeServer)
			opts := ImportOptions{AccountID: "signal", NoMedia: true}
			sum, err := imp.Import(t.Context(), opts)
			require.NoError(t, err)
			require.NoError(t, st.SetConversationPolicyOverride(t.Context(), sum.SourceID, policyContainerID, tier))

			later := now.Add(time.Minute)
			second := policyContainer(later, policyMessage("new", 2, later))
			second.ID = "!second:example.test"
			f.Mu.Lock()
			first.Merge = &wire.ChatMerge{ChatIDs: []string{"!wa:example.test"}}
			f.Mu.Unlock()
			f.AddChat(second)
			_, err = imp.Import(t.Context(), opts)
			require.NoError(t, err)
			want := map[string]string{"unrelated": "full", "old": string(tier)}
			if tier == conversationpolicy.Cold {
				want["new"] = "cold"
			}
			assert.Equal(t, want, messageTiers(t, st))
		})
	}
}
