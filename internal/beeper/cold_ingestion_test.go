package beeper

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/beeper/desktop"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/beepertest"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func coldPolicyTier(t *testing.T, st *store.Store, providerID string) conversationpolicy.Tier {
	t.Helper()
	rows, err := st.ListConversationPolicies(t.Context())
	require.NoError(t, err)
	for _, row := range rows {
		if row.ProviderID == providerID {
			return row.EffectiveTier
		}
	}
	require.FailNow(t, "missing policy", providerID)
	return ""
}

func coldPolicyChat(count int) *beepertest.Chat {
	ch := mediaChat()
	ch.Type = "group"
	ch.Msgs[0].Text = "retained text"
	ch.Participants = nil
	for i := range count {
		ch.Participants = append(ch.Participants, map[string]any{"id": fmt.Sprintf("user-%d", i), "fullName": fmt.Sprintf("Synthetic %d", i), "isSelf": i == 0})
	}
	return ch
}
func TestImporterColdPolicyRetainsTextAndMediaPolicy(t *testing.T) {
	for _, tc := range []struct {
		name              string
		count             int
		unknown, disabled bool
		override          conversationpolicy.Tier
		want              conversationpolicy.Tier
	}{
		{name: "twenty", count: 20, want: conversationpolicy.Full}, {name: "twenty-one", count: 21, want: conversationpolicy.Cold}, {name: "unknown", count: 21, unknown: true, want: conversationpolicy.Cold},
		{name: "disabled", count: 21, disabled: true, want: conversationpolicy.Full}, {name: "explicit-full", count: 21, override: conversationpolicy.Full, want: conversationpolicy.Full}, {name: "explicit-cold", count: 20, override: conversationpolicy.Cold, want: conversationpolicy.Cold},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)

			f := beepertest.New(t)
			ch := coldPolicyChat(tc.count)
			if tc.unknown {
				ch.ParticipantsTruncated = true
				ch.ParticipantsTotalUnknown = true
				f.FailChatGets[ch.ID] = true
			}
			f.AddChat(ch)
			imp, st, done := newTestImporter(t, f)
			defer done()
			settings := conversationpolicy.RecommendedSettings()
			if tc.disabled {
				settings.MaxParticipants["beeper"] = 0
			}
			if tc.override != "" {
				settings.Overrides = []conversationpolicy.Override{{SourceType: "beeper", SourceIdentifier: "signal", ConversationID: ch.ID, Tier: tc.override}}
			}
			_, err := st.ConfigureConversationPolicy(t.Context(), settings, time.Now())
			requirements.NoError(err)
			f.SetAsset("mxc://beeper.local/photo1", []byte("image bytes"))
			opts := ImportOptions{AccountID: "signal", AttachmentsDir: t.TempDir(), MediaPolicy: attachmentpolicy.Policy{MaxParticipants: 20}}
			sum, err := imp.Import(t.Context(), opts)
			if tc.unknown {
				requirements.ErrorContains(err, "partial Beeper sync")
			} else {
				requirements.NoError(err)
			}
			assertions.EqualValues(1, sum.MessagesProcessed)
			var count int
			requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&count))
			assertions.Equal(1, count)
			assertions.Equal(tc.want, coldPolicyTier(t, st, ch.ID))
			if tc.count > 20 || tc.unknown {
				assertions.EqualValues(1, sum.AttachmentsSkipped)
				assertions.Zero(sum.AttachmentsDownloaded)
				var mediaReason string
				requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT attachment_skip_reason FROM attachments`).Scan(&mediaReason))
				assertions.Equal(string(attachmentpolicy.SkipParticipantThreshold), mediaReason)
			} else {
				assertions.EqualValues(1, sum.AttachmentsDownloaded)
			}
			state := latestBeeperState(t, imp)
			assertions.True(state.Chats[ch.ID].Done)
			assertions.NotEmpty(state.Chats[ch.ID].Newest)
			if tc.override == conversationpolicy.Cold {
				assertColdPolicyAccountScope(t, st, "beeper", ch.ID)
			}
		})
	}
}
func TestImporterColdPolicySameSyncActivityPromotion(t *testing.T) {
	for _, signal := range []string{"own", "mention", "reply"} {
		t.Run(signal, func(t *testing.T) {
			f := beepertest.New(t)
			f.Accounts = []map[string]any{{"accountID": "signal", "status": "connected", "bridge": map[string]any{"type": "signal"}}}
			f.PageSize = 1
			ch := coldPolicyChat(21)
			old := time.Now().Add(-181 * 24 * time.Hour)
			recent := time.Now().Add(-time.Hour)
			ch.Msgs = []beepertest.Message{{ID: "own", SortKey: 0, Timestamp: old, Text: "old own", SenderID: "user-0", IsSender: true}, {ID: "recent", SortKey: 1, Timestamp: recent, Text: "recent", SenderID: "user-1"}}
			ch.LastActivity = recent
			switch signal {
			case "own":
				ch.Msgs[1].IsSender = true
				ch.Msgs[1].SenderID = "user-0"
			case "mention":
				ch.Msgs[1].Mentions = []string{"user-0"}
			case "reply":
				ch.Msgs[1].LinkedMessageID = "own"
			}
			f.AddChat(ch)
			imp, st, done := coldPolicyImporter(t, f)
			defer done()
			sum, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal", NoMedia: true})
			require.NoError(t, err)
			assert.EqualValues(t, 2, sum.MessagesProcessed)
			assert.Equal(t, conversationpolicy.Full, coldPolicyTier(t, st, ch.ID))
		})
	}
}

// Creating a large room classifies it Cold in the same transaction, so the
// roster's contact observations and the first message both land in a room
// that is already Cold.
func TestImporterColdPolicyNewRoomBeforeObservations(t *testing.T) {
	requirements := require.New(t)
	f := beepertest.New(t)
	ch := coldPolicyChat(21)
	ch.ParticipantsTruncated = true
	ch.ParticipantsTotalUnknown = true
	f.FailChatGets[ch.ID] = true
	f.AddChat(ch)
	srv := f.HTTPServer()
	defer srv.Close()
	st := testutil.NewSQLiteTestStore(t)
	_, err := st.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), time.Now())
	requirements.NoError(err)
	// Observations carry their source, not their room; this source has one room.
	_, err = st.DB().ExecContext(t.Context(), `CREATE TRIGGER observe_first_observation BEFORE INSERT ON participant_contact_observations WHEN NEW.source_id IS NOT NULL BEGIN SELECT CASE WHEN NOT EXISTS (SELECT 1 FROM conversations c JOIN conversation_policy p ON p.conversation_id=c.id WHERE c.source_id=NEW.source_id AND p.effective_tier='cold') THEN RAISE(ABORT,'observation exposed pending room') END; END`)
	requirements.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `CREATE TRIGGER observe_first_insert BEFORE INSERT ON messages BEGIN SELECT CASE WHEN NOT EXISTS (SELECT 1 FROM conversation_policy WHERE conversation_id=NEW.conversation_id AND effective_tier='cold') THEN RAISE(ABORT,'first insert exposed pending room') END; END`)
	requirements.NoError(err)
	_, err = NewImporter(st, desktop.NewClient(srv.URL, beepertest.Token, 10000)).Import(t.Context(), ImportOptions{AccountID: "signal", NoMedia: true})
	requirements.ErrorContains(err, "partial Beeper sync")
	assert.Equal(t, conversationpolicy.Cold, coldPolicyTier(t, st, ch.ID))
	var observations, inserted int
	requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM participant_contact_observations WHERE source_id IS NOT NULL`).Scan(&observations))
	requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&inserted))
	assert.Positive(t, observations, "a roster observation write must reach its trigger")
	assert.Positive(t, inserted, "the first message insert must reach its trigger")
}
func TestImporterColdPolicyLateNotFoundDoesNotRestoreRoute(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	f := beepertest.New(t)
	f.Accounts = []map[string]any{{"accountID": "signal", "status": "connected", "bridge": map[string]any{"type": "signal"}}}
	f.PageSize = 1
	ch := coldPolicyChat(21)
	ch.Msgs[0].IsSender = true
	ch.Msgs[0].SenderID = "user-0"
	ch.Msgs[0].Timestamp = time.Now().Add(-time.Hour)
	ch.LastActivity = ch.Msgs[0].Timestamp
	f.AddChat(ch)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/accounts/signal" {
			_, _ = w.Write([]byte(`{"accountID":"signal","status":"connected","bridge":{"type":"signal"}}`))
			return
		}
		if strings.HasSuffix(r.URL.Path, "/messages") && r.URL.Query().Get("cursor") != "" {
			http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
			return
		}
		f.Handler()(w, r)
	}))
	defer server.Close()
	st := testutil.NewTestStore(t)
	// Classification starts the 21-member room Cold, so only the imported
	// own message's promotion can make it Full and replay its route.
	_, err := st.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), time.Now())
	requirements.NoError(err)
	_, err = NewImporter(st, desktop.NewClient(server.URL, beepertest.Token, 10000)).Import(t.Context(), ImportOptions{AccountID: "signal", NoMedia: true})
	requirements.ErrorContains(err, "partial Beeper sync")
	rows, err := st.ListConversationPolicies(t.Context())
	requirements.NoError(err)
	requirements.Len(rows, 1)
	assertions.Equal(conversationpolicy.Full, rows[0].EffectiveTier)
	metadata, err := st.GetConversationMetadataContext(t.Context(), rows[0].ConversationID)
	requirements.NoError(err)
	var m struct {
		Route store.MessagingRouteEvidence `json:"messaging_route"`
	}
	requirements.NoError(json.Unmarshal([]byte(metadata.String), &m))
	assertions.False(m.Route.MembershipComplete, "late missing-chat proof must survive promotion replay")
}

func coldPolicyImporter(t *testing.T, f *beepertest.Server) (*Importer, *store.Store, func()) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/accounts/signal" {
			_, _ = w.Write([]byte(`{"accountID":"signal","status":"connected","bridge":{"type":"signal"}}`))
			return
		}
		f.Handler()(w, r)
	}))
	st := testutil.NewTestStore(t)
	// Turn classification on so a large room needs activity to stay full.
	_, err := st.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), time.Now())
	require.NoError(t, err)
	return NewImporter(st, desktop.NewClient(srv.URL, beepertest.Token, 10000)), st, srv.Close
}

func assertColdPolicyAccountScope(t *testing.T, st *store.Store, sourceType, providerID string) {
	t.Helper()
	other, err := st.GetOrCreateSource(sourceType, "other-account")
	require.NoError(t, err)
	room, err := st.EnsureConversation(t.Context(), other.ID, providerID, "Independent account room")
	require.NoError(t, err)
	require.NoError(t, st.SetConversationMemberCount(room, 20))
	_, err = st.RefreshConversationPolicy(t.Context(), []int64{room}, time.Now())
	require.NoError(t, err)
	policies, err := st.ListConversationPolicies(t.Context())
	require.NoError(t, err)
	for _, p := range policies {
		if p.ConversationID == room {
			assert.Empty(t, p.Override)
			assert.Equal(t, conversationpolicy.Full, p.EffectiveTier)
			return
		}
	}
	require.FailNow(t, "missing other-account policy")
}

// A quiet repeat Beeper sync refreshes ObservedAt on unchanged route evidence
// without marking activity dirty or taking the exclusive conversation policy
// fence.
func TestImporterQuietRepeatSyncSkipsActivityDirtyAndExclusiveFence(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	f := beepertest.New(t)
	ch := coldPolicyChat(25)
	f.AddChat(ch)
	imp, st, done := newTestImporter(t, f)
	defer done()
	_, err := st.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), time.Now())
	requirements.NoError(err)
	opts := ImportOptions{AccountID: "signal", AttachmentsDir: t.TempDir(), MediaPolicy: attachmentpolicy.Policy{MaxParticipants: 20}}

	_, err = imp.Import(t.Context(), opts)
	requirements.NoError(err)
	requirements.Equal(conversationpolicy.Cold, coldPolicyTier(t, st, ch.ID))

	// Hold the shared policy fence during a quiet repeat sync so any exclusive
	// policy lock acquisition would block and time out.
	testutil.HoldConversationPolicyFence(t, st, store.ConversationPolicyShared)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	sum, err := imp.Import(ctx, opts)
	requirements.NoError(err)
	assertions.Zero(sum.MessagesProcessed)

	var dirtyCount int
	requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM archive_metadata WHERE key LIKE 'conversation_policy_activity_dirty:%'`).Scan(&dirtyCount))
	assertions.Zero(dirtyCount, "quiet repeat Beeper sync must leave zero dirty policy hints")
}
