package store_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

// messageTier returns the tier that decides how a message may be used.
func messageTier(t *testing.T, st *store.Store, message int64) string {
	t.Helper()
	var tier string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COALESCE(p.effective_tier, 'full') FROM messages m
		LEFT JOIN conversation_policy p ON p.conversation_id = m.conversation_id WHERE m.id = ?`), message).Scan(&tier))
	return tier
}

func TestMergeSourcesKeepsExcludedConversations(t *testing.T) {
	st := testutil.NewTestStore(t)
	const shared, only = "!shared:example.test", "!only:example.test"
	cold, full := conversationpolicy.Cold, conversationpolicy.Full
	for _, tc := range []struct {
		name        string
		saved       bool // with the command, not in the configuration
		room        string
		tier, other conversationpolicy.Tier // of the merged and the existing room
		want        string
	}{
		{"moved, configured", false, only, cold, "", "cold"},
		{"moved, saved", true, only, cold, "", "cold"},
		{"joined, configured", false, shared, cold, "", "cold"},
		{"joined, saved", true, shared, cold, "", "cold"},
		{"joined to an included one", true, shared, cold, full, "cold"},
		{"included, joined to an excluded one", true, shared, full, cold, "cold"},
		{"skip joined to a cold one", true, shared, conversationpolicy.Skip, cold, "skip"},
		{"cold joined to a skip one", true, shared, cold, conversationpolicy.Skip, "skip"},
		{"cold joined to a stub one", true, shared, cold, conversationpolicy.Stub, "stub"},
		{"neither", true, shared, "", "", "full"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store.EmptyArchiveForTest(t, st)
			from, err := st.GetOrCreateSource("beeper", "history@example.test")
			require.NoError(t, err)
			into, err := st.GetOrCreateSource("beeper", "current@example.test")
			require.NoError(t, err)
			room, err := st.EnsureConversation(t.Context(), from.ID, tc.room, "Room")
			require.NoError(t, err)
			_, err = st.EnsureConversation(t.Context(), into.ID, shared, "Shared")
			require.NoError(t, err)
			settings := conversationpolicy.DefaultSettings()
			if !tc.saved {
				settings.Overrides = []conversationpolicy.Override{{SourceType: "beeper", SourceIdentifier: from.Identifier, ConversationID: tc.room, Tier: tc.tier}}
			}
			_, err = st.ConfigureConversationPolicy(t.Context(), settings, time.Now())
			require.NoError(t, err)
			if tc.saved && tc.tier != "" {
				require.NoError(t, st.SetConversationPolicyOverride(t.Context(), from.ID, tc.room, tc.tier))
			}
			if tc.other != "" {
				require.NoError(t, st.SetConversationPolicyOverride(t.Context(), into.ID, shared, tc.other))
			}
			st.DB().SetMaxOpenConns(2) // MergeSources retains its grouped execution-lease baseline.
			id, err := st.UpsertMessage(&store.Message{SourceID: from.ID, ConversationID: room, SourceMessageID: "message", MessageType: "beeper"})
			require.NoError(t, err)

			_, err = st.MergeSourcesContext(t.Context(), store.MergeSourcesRequest{FromSourceID: from.ID, IntoSourceID: into.ID})
			require.NoError(t, err)
			assert.Equal(t, tc.want, messageTier(t, st, id))
			_, err = st.ConfigureConversationPolicy(t.Context(), settings, time.Now())
			require.NoError(t, err)
			assert.Equal(t, tc.want, messageTier(t, st, id), "a later refresh keeps it")
		})
	}
}

func TestPstThreadReconciliationKeepsExcludedConversations(t *testing.T) {
	for name, tc := range map[string]struct{ root, child conversationpolicy.Tier }{
		"excluded reply": {"", conversationpolicy.Cold},
		"excluded root":  {conversationpolicy.Cold, ""},
		"included root":  {conversationpolicy.Full, conversationpolicy.Cold},
	} {
		t.Run(name, func(t *testing.T) {
			f := storetest.New(t)
			st := f.Store
			root, rootConv := pstThreadMessage(t, st, f.Source.ID, "root@example.test", "root@example.test")
			child, _ := pstThreadMessage(t, st, f.Source.ID, "child-thread", "child@example.test")
			require.NoError(t, st.RecordPstEmailHeadersContext(t.Context(), f.Source.ID, child, "child@example.test", "root@example.test", "root@example.test"))
			for room, tier := range map[string]conversationpolicy.Tier{"root@example.test": tc.root, "child-thread": tc.child} {
				if tier != "" {
					require.NoError(t, st.SetConversationPolicyOverride(t.Context(), f.Source.ID, room, tier))
				}
			}
			before, err := st.ConversationPolicyRevision(t.Context())
			require.NoError(t, err)

			require.NoError(t, st.ReconcilePstEmailThreadsContext(t.Context(), f.Source.ID))
			assert.Equal(t, rootConv, pstMessageConversation(t, st, child))
			assert.Equal(t, "cold", messageTier(t, st, root))
			assert.Equal(t, "cold", messageTier(t, st, child))
			after, err := st.ConversationPolicyRevision(t.Context())
			require.NoError(t, err)
			assert.Greater(t, after, before, "earlier results of the newly excluded messages are withdrawn")

			require.NoError(t, st.SetConversationPolicyOverride(t.Context(), f.Source.ID, "root@example.test", conversationpolicy.Full))
			require.NoError(t, st.ReconcilePstEmailThreadsContext(t.Context(), f.Source.ID))
			assert.Equal(t, "full", messageTier(t, st, child), "the user can include the joined thread again")
		})
	}
}

func TestMoveMessageKeepsExcludedConversation(t *testing.T) {
	st := testutil.NewTestStore(t)
	cold, full, skip := conversationpolicy.Cold, conversationpolicy.Full, conversationpolicy.Skip
	type moveFunc func(t *testing.T, st *store.Store, srcID, destConv int64, msgType string)
	movers := map[string]moveFunc{
		"upsert": func(t *testing.T, st *store.Store, srcID, destConv int64, msgType string) {
			t.Helper()
			_, err := st.UpsertMessageContext(t.Context(), &store.Message{
				SourceID: srcID, ConversationID: destConv, SourceMessageID: "moved", MessageType: msgType,
			})
			require.NoError(t, err)
		},
		"persist": func(t *testing.T, st *store.Store, srcID, destConv int64, msgType string) {
			t.Helper()
			_, err := st.PersistMessageContext(t.Context(), &store.MessagePersistData{
				Message: &store.Message{
					SourceID: srcID, ConversationID: destConv, SourceMessageID: "moved", MessageType: msgType,
				},
			})
			require.NoError(t, err)
		},
		"batch": func(t *testing.T, st *store.Store, srcID, destConv int64, msgType string) {
			t.Helper()
			_, err := st.PersistMessagesContext(t.Context(), []*store.MessagePersistData{
				{
					Message: &store.Message{
						SourceID: srcID, ConversationID: destConv, SourceMessageID: "new-in-dest", MessageType: msgType,
					},
					PreserveLabels: true,
				},
				{
					Message: &store.Message{
						SourceID: srcID, ConversationID: destConv, SourceMessageID: "moved", MessageType: msgType,
					},
					PreserveLabels: true,
				},
			})
			require.NoError(t, err)
		},
		"source_write_tx": func(t *testing.T, st *store.Store, srcID, destConv int64, msgType string) {
			t.Helper()
			err := st.WithSourceWriteTxContext(t.Context(), srcID, func(ctx context.Context) error {
				_, err := st.PersistMessageContext(ctx, &store.MessagePersistData{
					Message: &store.Message{
						SourceID: srcID, ConversationID: destConv, SourceMessageID: "moved", MessageType: msgType,
					},
				})
				if err != nil {
					return err
				}
				return st.SetReplyToContext(ctx, srcID, "moved", "dest-preexisting")
			})
			require.NoError(t, err)
		},
	}

	for name, move := range movers {
		t.Run(name, func(t *testing.T) {
			for _, tc := range []struct {
				name        string
				sourceType  string
				saved       bool
				fromTier    conversationpolicy.Tier
				destTier    conversationpolicy.Tier
				wantTier    string
				wantRevBump bool
			}{
				{"cold saved to new whatsapp room", "whatsapp", true, cold, "", "cold", true},
				{"cold configured to new whatsapp room", "whatsapp", false, cold, "", "cold", true},
				{"skip saved to cold slack room", "slack", true, skip, cold, "skip", true},
				{"cold saved to explicit full room keeps full", "slack", true, cold, full, "full", false},
			} {
				t.Run(tc.name, func(t *testing.T) {
					store.EmptyArchiveForTest(t, st)
					src, err := st.GetOrCreateSource(tc.sourceType, "+12025550123")
					require.NoError(t, err)
					fromConv, err := st.EnsureConversation(t.Context(), src.ID, "old-room", "Old")
					require.NoError(t, err)
					destConv, err := st.EnsureConversation(t.Context(), src.ID, "new-room", "New")
					require.NoError(t, err)

					existingInDest, err := st.UpsertMessageContext(t.Context(), &store.Message{
						SourceID: src.ID, ConversationID: destConv, SourceMessageID: "dest-preexisting", MessageType: tc.sourceType,
					})
					require.NoError(t, err)
					require.NoError(t, st.SetEmbedGen(t.Context(), []int64{existingInDest}, 11))

					settings := conversationpolicy.DefaultSettings()
					if !tc.saved {
						settings.Overrides = []conversationpolicy.Override{{
							SourceType:       tc.sourceType,
							SourceIdentifier: src.Identifier,
							ConversationID:   "old-room",
							Tier:             tc.fromTier,
						}}
					}
					_, err = st.ConfigureConversationPolicy(t.Context(), settings, time.Now())
					require.NoError(t, err)
					if tc.saved {
						require.NoError(t, st.SetConversationPolicyOverride(t.Context(), src.ID, "old-room", tc.fromTier))
					}
					if tc.destTier != "" {
						require.NoError(t, st.SetConversationPolicyOverride(t.Context(), src.ID, "new-room", tc.destTier))
					}

					movedID, err := st.UpsertMessageContext(t.Context(), &store.Message{
						SourceID: src.ID, ConversationID: fromConv, SourceMessageID: "moved", MessageType: tc.sourceType,
					})
					require.NoError(t, err)

					beforeRev, err := st.ConversationPolicyRevision(t.Context())
					require.NoError(t, err)

					move(t, st, src.ID, destConv, tc.sourceType)

					assert.Equal(t, tc.wantTier, messageTier(t, st, movedID))
					assert.Equal(t, tc.wantTier, messageTier(t, st, existingInDest))
					afterRev, err := st.ConversationPolicyRevision(t.Context())
					require.NoError(t, err)
					if tc.wantRevBump {
						assert.Greater(t, afterRev, beforeRev)
						var embedGen sql.NullInt64
						require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT embed_gen FROM messages WHERE id = ?`), existingInDest).Scan(&embedGen))
						assert.False(t, embedGen.Valid, "preexisting message in newly excluded room must lose its embedding stamp")
					}
					_, err = st.ConfigureConversationPolicy(t.Context(), settings, time.Now())
					require.NoError(t, err)
					assert.Equal(t, tc.wantTier, messageTier(t, st, movedID), "a later policy refresh keeps the carried override")

					if tc.wantTier != "full" {
						require.NoError(t, st.SetConversationPolicyOverride(t.Context(), src.ID, "new-room", full))
						assert.Equal(t, "full", messageTier(t, st, movedID), "the user can explicitly override the new room back to full")
					}
				})
			}
		})
	}
}
