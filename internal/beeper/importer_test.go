package beeper

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/beeper/desktop"
	"go.kenn.io/msgvault/internal/beeperidentity"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/beepertest"
)

func TestImporterScopesEveryStoreOwningHelper(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource(sourceTypeBeeper, "account-a")
	requirements.NoError(err)
	runID, err := st.StartSync(source.ID, sourceTypeBeeper)
	requirements.NoError(err)
	imp := NewImporter(st, nil)
	imp.res = newParticipantResolver(st, "account-a")
	scoped := imp.scopedToSync(source.ID, runID)
	requirements.NoError(st.FailSync(runID, "worker stopped"))

	_, err = scoped.res.resolveID(t.Context(), "user-a", "User A")
	requirements.ErrorIs(err, store.ErrSyncRunSuperseded)
	for name, helperStore := range map[string]*store.Store{
		"observation recorder": scoped.obs.store,
		"service resolver":     scoped.obs.services.Store,
		"identity matcher":     scoped.matcher.store,
	} {
		t.Run(name, func(t *testing.T) {
			_, writeErr := helperStore.EnsureParticipantByIdentifier("beeper-test", name, "")
			require.ErrorIs(t, writeErr, store.ErrSyncRunSuperseded)
		})
	}
}

// e2eChat builds a chat exercising every persist path: replies, reactions,
// deletions, hidden events, edits, transcriptions, and mentions. Timestamps
// are older than the reconcile window so head re-walks terminate immediately.
func e2eChat() *beepertest.Chat {
	base := time.Now().Add(-30 * 24 * time.Hour).UTC().Truncate(time.Second)
	ch := &beepertest.Chat{
		ID: "!e2e:beeper.local", AccountID: "signal", Network: "Signal",
		Title: "E2E", Type: "group",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "fullName": "Test User", "isSelf": true},
			{"id": "@15550100010:beeper.local", "fullName": "Alice", "phoneNumber": "+15550100010", "isAdmin": true},
			{"id": "@signal_bob:beeper.local", "fullName": "Bob", "email": "bob@example.com"},
		},
	}
	for i := range 45 {
		m := beepertest.Message{
			ID: "m" + strconv.Itoa(i), SortKey: i,
			Timestamp: base.Add(time.Duration(i) * time.Minute),
			Text:      "hello " + strconv.Itoa(i),
			SenderID:  "@15550100010:beeper.local", SenderName: "Alice",
		}
		switch i {
		case 10:
			m.Reactions = []map[string]any{
				{"id": "@signal_bob:beeper.local", "reactionKey": "👍", "participantID": "@signal_bob:beeper.local", "emoji": true},
			}
		case 20:
			m.LinkedMessageID = "m5"
		case 30:
			m.IsDeleted = true
		case 31:
			m.IsHidden = true
		case 40:
			edited := m.Timestamp.Add(time.Hour)
			m.EditedTimestamp = &edited
		case 41:
			m.Type = "VOICE"
			m.Text = ""
			m.Attachments = []map[string]any{
				{"id": "mxc://x/voice41", "type": "audio", "isVoiceNote": true,
					"transcription": map[string]any{"transcription": "call me back tomorrow", "engine": "test"}},
			}
		case 42:
			m.Mentions = []string{"@signal_bob:beeper.local", "@room"}
		}
		ch.Msgs = append(ch.Msgs, m)
	}
	ch.LastActivity = ch.Msgs[len(ch.Msgs)-1].Timestamp
	return ch
}

func newTestImporter(t *testing.T, f *beepertest.Server) (*Importer, *store.Store, func()) {
	t.Helper()
	srv := f.HTTPServer()
	st := testutil.NewTestStore(t)
	imp := NewImporter(st, desktop.NewClient(srv.URL, beepertest.Token, 10000))
	return imp, st, srv.Close
}

// serial: changes tailScanInterval.
func TestFailedReplyLinkIsRetried(t *testing.T) {
	oldInterval := tailScanInterval
	tailScanInterval = 0
	t.Cleanup(func() { tailScanInterval = oldInterval })

	for name, tc := range map[string]struct {
		age  time.Duration
		full bool
	}{"old": {age: 90 * 24 * time.Hour}, "recent": {age: time.Hour}, "full without reply": {age: 90 * 24 * time.Hour, full: true}} {
		t.Run(name, func(t *testing.T) {
			f := beepertest.New(t)
			chat := budgetTestChat("!retry:example.test", 4, time.Now().Add(-tc.age))
			for i := range chat.Msgs {
				chat.Msgs[i].ID = "f" + strconv.Itoa(i)
			}
			chat.Msgs[2].LinkedMessageID = "f0"
			chat.Msgs[3].LinkedMessageID = "f1"
			f.AddChat(chat)
			imp, st, done := newTestImporter(t, f)
			defer done()
			release := failWritesWhen(t, st, "messages", "UPDATE", "NEW.source_message_id = 'f2' AND NEW.reply_to_message_id IS NOT NULL")
			opts := ImportOptions{AccountID: "signal", NoMedia: true}
			checkLinks := func(wantF2 bool) {
				t.Helper()
				for child, parent := range map[string]string{"f2": "f0", "f3": "f1"} {
					var linked sql.NullString
					err := st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT p.source_message_id FROM messages m LEFT JOIN messages p ON p.id = m.reply_to_message_id WHERE m.source_message_id = ?`), child).Scan(&linked)
					require.NoError(t, err)
					if child == "f2" && !wantF2 {
						assert.False(t, linked.Valid)
					} else {
						assert.Equal(t, sql.NullString{String: parent, Valid: true}, linked)
					}
				}
			}
			for range 2 {
				sum, err := imp.Import(t.Context(), opts)
				require.NoError(t, err)
				assert.EqualValues(t, 1, sum.Errors)
				checkLinks(false)
				assert.Equal(t, [][2]string{{"f2", "f0"}}, latestBeeperState(t, imp).Chats[chat.ID].PendingReplies)
				run, err := st.GetLastSuccessfulSync(sum.SourceID)
				require.NoError(t, err)
				items, err := st.ListSyncRunItems(run.ID, store.SyncRunItemStatusError, 10)
				require.NoError(t, err)
				require.Len(t, items, 1)
				assert.Equal(t, "f2", items[0].SourceMessageID)
				assert.Contains(t, items[0].ErrorMessage, "link reply f2 in chat "+chat.ID+": ")
			}
			release()
			if tc.full {
				f.Mu.Lock()
				chat.Msgs = append(chat.Msgs[:2], chat.Msgs[3:]...)
				f.Mu.Unlock()
				opts.Full = true
			}
			sum, err := imp.Import(t.Context(), opts)
			require.NoError(t, err)
			assert.Zero(t, sum.Errors)
			checkLinks(true)
			assert.Empty(t, latestBeeperState(t, imp).Chats[chat.ID].PendingReplies)
		})
	}
}

func newHandlerTestImporter(t *testing.T, f *beepertest.Server) (*Importer, *store.Store) {
	t.Helper()
	st := testutil.NewTestStore(t)
	client := desktop.NewClient("http://beeper.test", beepertest.Token, 10000)
	client.HTTPClient.Transport = beepertest.HandlerTransport(f.Handler())
	return NewImporter(st, client), st
}

func TestImporterColdPolicyQuietLegacyRosterRepair(t *testing.T) {
	t.Parallel()
	for _, unknown := range []bool{false, true} {
		t.Run(strconv.FormatBool(unknown), func(t *testing.T) {
			assertions, requirements := assert.New(t), require.New(t)
			f := beepertest.New(t)
			chat := mediaChat()
			f.AddChat(chat)
			active := mediaChat()
			active.ID = "!active:beeper.local"
			active.LastActivity = time.Now().UTC()
			active.Msgs = nil
			f.AddChat(active)
			imp, st, done := newTestImporter(t, f)
			defer done()
			_, err := st.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), time.Now())
			requirements.NoError(err)
			opts := ImportOptions{AccountID: "signal", NoMedia: true}
			_, err = imp.Import(t.Context(), opts)
			requirements.NoError(err)
			before := *latestBeeperState(t, imp).Chats[chat.ID]
			requirements.True(before.Done)
			var conversationID, messageID int64
			requirements.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT conversation_id, id FROM messages WHERE source_id = (SELECT id FROM sources WHERE source_type = 'beeper' AND identifier = 'signal') LIMIT 1`)).Scan(&conversationID, &messageID))
			if unknown {
				requirements.NoError(st.MarkConversationMemberCountUnknown(conversationID))
			} else {
				requirements.NoError(st.SetConversationMetadata(conversationID, sql.NullString{String: "{}", Valid: true}))
			}
			richParticipant, err := st.EnsureParticipant("repaired@example.test", "Independent contact", "example.test")
			requirements.NoError(err)
			f.Mu.Lock()
			chat.Participants = append(chat.Participants, map[string]any{
				"id": "@signal_bob:beeper.local", "fullName": "Bob", "email": "repaired@example.test",
			})
			f.Mu.Unlock()
			requirements.NoError(st.SetConversationRosterRepairPendingContext(t.Context(), conversationID, true))
			_, err = st.RefreshConversationPolicy(t.Context(), []int64{conversationID}, time.Now())
			requirements.NoError(err)
			assertions.Equal(conversationpolicy.Cold, coldPolicyTier(t, st, chat.ID))
			f.ResetRequests()
			_, err = imp.Import(t.Context(), opts)
			requirements.NoError(err)
			assertions.Equal(conversationpolicy.Full, coldPolicyTier(t, st, chat.ID))
			replayedParticipant, _, err := st.ParticipantByIdentifier("beeper", beeperidentity.Fallback("signal", "@signal_bob:beeper.local"))
			requirements.NoError(err)
			assertions.Equal(richParticipant, replayedParticipant, "quiet repair promotion must replay fetched rich roster")
			membership, err := st.AttachmentConversationMembershipContext(t.Context(), messageID)
			requirements.NoError(err)
			assertions.True(membership.RosterArchived)
			assertions.Equal(3, membership.Conversation.ParticipantCount)
			var statsParticipantCount int
			requirements.NoError(st.DB().QueryRowContext(
				t.Context(),
				st.Rebind(`SELECT participant_count FROM conversations WHERE id = ?`), conversationID,
			).Scan(&statsParticipantCount))
			assertions.Equal(3, statsParticipantCount, "quiet roster repair must refresh denormalized conversation stats")
			after := latestBeeperState(t, imp).Chats[chat.ID]
			assertions.Equal(before.Newest, after.Newest)
			assertions.Equal(before.Oldest, after.Oldest)
			assertions.True(after.Done)
			isChatProbe := func(req string) bool { return strings.SplitN(req, "?", 2)[0] == "/v1/chats/"+chat.ID }
			assertions.True(slices.ContainsFunc(f.Requests(), isChatProbe))
			assertions.False(slices.ContainsFunc(f.Requests(), func(req string) bool { return strings.HasPrefix(req, "/v1/chats/"+chat.ID+"/messages?") }), "quiet repair and promotion must not fetch message history")
			f.ResetRequests()
			_, err = imp.Import(t.Context(), opts)
			requirements.NoError(err)
			assertions.False(slices.ContainsFunc(f.Requests(), isChatProbe), "resolved quiet rooms need no further metadata probe")
		})
	}
}

func TestImporterColdPolicyActiveRosterRepairAfterFailure(t *testing.T) {
	t.Parallel()
	assertions, requirements := assert.New(t), require.New(t)
	f := beepertest.New(t)
	quiet := mediaChat()
	f.AddChat(quiet)
	active := mediaChat()
	active.ID = "!active-partial-repair:beeper.local"
	active.LastActivity = time.Now().UTC()
	active.Msgs = nil
	f.AddChat(active)
	imp, st, done := newTestImporter(t, f)
	defer done()
	opts := ImportOptions{AccountID: "signal", NoMedia: true}
	_, err := imp.Import(t.Context(), opts)
	requirements.NoError(err)
	source, err := st.GetOrCreateSource("beeper", "signal")
	requirements.NoError(err)
	var conversationID int64
	requirements.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT id FROM conversations
		WHERE source_id = ? AND source_conversation_id = ?`), source.ID, quiet.ID).Scan(&conversationID))
	requirements.NoError(st.SetConversationMetadata(conversationID, sql.NullString{String: "{}", Valid: true}))
	f.Mu.Lock()
	quiet.Participants = []map[string]any{
		{"id": "@me:beeper.local", "fullName": "Test User", "isSelf": true},
		{"id": "@signal_bob:beeper.local", "fullName": "Bob"},
		{"id": "@signal_carla:beeper.local", "fullName": "Carla"},
	}
	f.Mu.Unlock()
	release := installQuietRosterReplacementFailure(t, st)

	sum, err := imp.Import(t.Context(), opts)
	requirements.NoError(err, "a failed optional roster write must not fail completed message work")
	assertions.EqualValues(1, sum.RosterRepairErrors)
	assertions.Zero(sum.Errors, "optional repair failures do not withhold source freshness")
	run, err := st.GetLastSuccessfulSync(source.ID)
	requirements.NoError(err)
	assertions.EqualValues(1, run.ErrorsCount, "the completed run reports the failed repair")
	failures, err := st.ListSyncRunItems(run.ID, store.SyncRunItemStatusError, 10)
	requirements.NoError(err)
	requirements.Len(failures, 1, "the failed repair stays visible on the completed run")
	assertions.Equal(quiet.ID, failures[0].SourceMessageID)
	assertions.Equal("beeper_roster_repair_failed", failures[0].ErrorKind)
	assertions.NotEmpty(latestBeeperState(t, imp).Chats[quiet.ID].RosterRetryAfter, "the failed room backs off")
	ids, err := st.ListUnresolvedConversationIDs(t.Context(), source.ID)
	requirements.NoError(err)
	assertions.Equal([]string{quiet.ID}, ids,
		"a committed member count must not hide a roster whose participant replacement failed")

	f.ResetRequests()
	_, err = imp.Import(t.Context(), opts)
	requirements.NoError(err, "a persistent write failure must not fail later syncs")
	assertions.False(slices.ContainsFunc(f.Requests(), func(req string) bool {
		return strings.SplitN(req, "?", 2)[0] == "/v1/chats/"+quiet.ID
	}), "the backed-off room is not retried on the next sync")

	release()
	f.AppendMsg(quiet.ID, beepertest.Message{
		ID: "resumed-active-roster-repair", SortKey: 1, Timestamp: time.Now().UTC(),
		Text: "new activity", SenderID: "@signal_bob:beeper.local", SenderName: "Bob",
	})
	_, err = imp.Import(t.Context(), opts)
	requirements.NoError(err)
	ids, err = st.ListUnresolvedConversationIDs(t.Context(), source.ID)
	requirements.NoError(err)
	assertions.Empty(ids, "the next run must finish the pending quiet-room repair")
	assertions.Equal(conversationpolicy.Full, coldPolicyTier(t, st, quiet.ID))
	assertions.Len(rosterMembers(t, st, source.ID, quiet.ID), 3)
}

func TestQuietRosterRepairRunsDespiteMessageFetchErrors(t *testing.T) {
	t.Parallel()
	assertions, requirements := assert.New(t), require.New(t)
	f := beepertest.New(t)
	quiet := mediaChat()
	f.AddChat(quiet)
	active := mediaChat()
	active.ID = "!active-fetch-error:beeper.local"
	active.LastActivity = time.Now().UTC()
	active.Msgs = nil
	f.AddChat(active)
	imp, st, done := newTestImporter(t, f)
	defer done()
	opts := ImportOptions{AccountID: "signal", NoMedia: true}
	_, err := imp.Import(t.Context(), opts)
	requirements.NoError(err)
	source, err := st.GetOrCreateSource("beeper", "signal")
	requirements.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE conversations SET metadata = '{}'
		WHERE source_id = ? AND source_conversation_id = ?`), source.ID, quiet.ID)
	requirements.NoError(err)
	f.SetMessageListFailure(active.ID, true)

	summary, err := imp.Import(t.Context(), opts)
	var partial *PartialSyncError
	requirements.ErrorAs(err, &partial, "the active chat's page failure keeps the run partial")
	assertions.Positive(summary.FetchErrors)
	ids, err := st.ListUnresolvedConversationIDs(t.Context(), source.ID)
	requirements.NoError(err)
	assertions.Empty(ids, "a message fetch error in one chat must not hold up quiet-room roster repair")
}

func TestQuietRosterRepairOfGoneChatLeavesNoFetchFailure(t *testing.T) {
	t.Parallel()
	assertions, requirements := assert.New(t), require.New(t)
	f := beepertest.New(t)
	quiet := mediaChat()
	f.AddChat(quiet)
	active := mediaChat()
	active.ID = "!active-gone-repair:beeper.local"
	active.LastActivity = time.Now().UTC()
	active.Msgs = nil
	f.AddChat(active)
	imp, st, done := newTestImporter(t, f)
	defer done()
	provider := f.Handler()
	imp.client.HTTPClient.Transport = beepertest.HandlerTransport(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/accounts/signal" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"accountID":"signal","bridge":{"type":"signal"},"status":"connected"}`))
			return
		}
		provider(w, r)
	}))
	opts := ImportOptions{AccountID: "signal", NoMedia: true}
	_, err := imp.Import(t.Context(), opts)
	requirements.NoError(err)
	source, err := st.GetOrCreateSource("beeper", "signal")
	requirements.NoError(err)
	var conversationID int64
	requirements.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT id FROM conversations
		WHERE source_id = ? AND source_conversation_id = ?`), source.ID, quiet.ID).Scan(&conversationID))
	peer := participantForBeeperUser(t, st, "@signal_ann:beeper.local")
	person, _, err := st.CreatePersonFromParticipant(peer)
	requirements.NoError(err)
	query := store.PersonMessagingRouteQuery{PersonUID: person.VCardUID}
	quietRoute := func() store.MessagingRoute {
		routes, err := st.GetPersonMessagingRoutesContext(t.Context(), query)
		requirements.NoError(err)
		for _, route := range routes.Routes.Items {
			if route.ConversationID == conversationID {
				return route
			}
		}
		requirements.FailNow("quiet route not found")
		return store.MessagingRoute{}
	}
	requirements.Equal("archive_verified", quietRoute().Status)
	run, err := st.GetLastSuccessfulSync(source.ID)
	requirements.NoError(err)
	state, err := LoadSyncState(run.CursorAfter.String)
	requirements.NoError(err)
	requirements.True(state.Chats[quiet.ID].RosterWork.Verified)
	state.Chats[quiet.ID].RosterWork.Phase = "matching"
	state.Chats[quiet.ID].RosterWork.Next = 1
	cursor, err := state.Marshal()
	requirements.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE sync_runs SET cursor_after = ? WHERE id = ?`), cursor, run.ID)
	requirements.NoError(err)
	f.Mu.Lock()
	f.GoneChatGets = map[string]bool{quiet.ID: true}
	f.Mu.Unlock()

	_, err = imp.Import(t.Context(), opts)
	requirements.NoError(err)
	assertions.True(latestBeeperState(t, imp).Chats[quiet.ID].Gone)
	route := quietRoute()
	assertions.Equal("unresolved", route.Status)
	assertions.Contains(route.Reasons, "chat_gone")
	var raw string
	requirements.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT CAST(metadata AS TEXT) FROM conversations WHERE id = ?`), conversationID).Scan(&raw))
	var metadata struct {
		Route struct {
			Failure            string `json:"failure"`
			MembershipComplete bool   `json:"membership_complete"`
		} `json:"messaging_route"`
	}
	requirements.NoError(json.Unmarshal([]byte(raw), &metadata))
	assertions.NotEqual("membership_fetch_failed", metadata.Route.Failure, "a confirmed-gone room is not a failed fetch")
	assertions.False(metadata.Route.MembershipComplete)
}

func installQuietRosterReplacementFailure(t *testing.T, st *store.Store) func() {
	t.Helper()
	requirements := require.New(t)
	if st.IsPostgreSQL() {
		_, err := st.DB().ExecContext(t.Context(), `CREATE FUNCTION fail_quiet_roster_replace()
			RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN
				RAISE EXCEPTION 'forced quiet roster replacement failure';
			END;
			$$`)
		requirements.NoError(err, "create PostgreSQL roster failure function")
		_, err = st.DB().ExecContext(t.Context(), `CREATE TRIGGER fail_quiet_roster_replace
			BEFORE DELETE ON conversation_participants
			FOR EACH ROW EXECUTE FUNCTION fail_quiet_roster_replace()`)
		requirements.NoError(err, "create PostgreSQL roster failure trigger")
		// Cleanup runs after t.Context() is canceled.
		release := func() {
			_, err := st.DB().ExecContext(context.WithoutCancel(t.Context()), `DROP TRIGGER IF EXISTS fail_quiet_roster_replace
				ON conversation_participants`)
			requirements.NoError(err, "drop PostgreSQL roster failure trigger")
			_, err = st.DB().ExecContext(context.WithoutCancel(t.Context()), `DROP FUNCTION IF EXISTS fail_quiet_roster_replace()`)
			requirements.NoError(err, "drop PostgreSQL roster failure function")
		}
		t.Cleanup(release)
		return release
	}

	_, err := st.DB().ExecContext(t.Context(), `CREATE TRIGGER fail_quiet_roster_replace
		BEFORE DELETE ON conversation_participants
		FOR EACH ROW BEGIN
			SELECT RAISE(ABORT, 'forced quiet roster replacement failure');
		END`)
	requirements.NoError(err, "create SQLite roster failure trigger")
	// Cleanup runs after t.Context() is canceled.
	release := func() {
		_, err := st.DB().ExecContext(context.WithoutCancel(t.Context()), `DROP TRIGGER IF EXISTS fail_quiet_roster_replace`)
		requirements.NoError(err, "drop SQLite roster failure trigger")
	}
	t.Cleanup(release)
	return release
}

func TestQuietRosterFailureDoesNotBlockActiveSync(t *testing.T) {
	t.Parallel()
	assertions, requirements := assert.New(t), require.New(t)
	f := beepertest.New(t)
	quiet := mediaChat()
	f.AddChat(quiet)
	active := mediaChat()
	active.ID = "!active-repair:beeper.local"
	active.LastActivity = time.Now().UTC().Add(-time.Hour)
	active.Msgs = nil
	f.AddChat(active)
	imp, st, done := newTestImporter(t, f)
	defer done()
	opts := ImportOptions{AccountID: "signal", NoMedia: true}
	_, err := imp.Import(t.Context(), opts)
	requirements.NoError(err)
	before := latestBeeperState(t, imp).ListWatermark
	var conversationID int64
	requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT conversation_id FROM messages LIMIT 1`).Scan(&conversationID))
	requirements.NoError(st.MarkConversationMemberCountUnknown(conversationID))
	f.SetChatGetFailure(quiet.ID, true)
	f.AppendMsg(active.ID, beepertest.Message{ID: "fresh-repair", SortKey: 1, Timestamp: time.Now().UTC(), Text: "fresh", SenderID: "@me:beeper.local"})
	f.ResetRequests()
	summary, err := imp.Import(t.Context(), opts)
	requirements.NoError(err, "best-effort membership repair must not fail a message-complete sync")
	assertions.EqualValues(1, summary.MessagesAdded)
	assertions.Zero(summary.FetchErrors)
	assertions.Zero(summary.Errors)
	assertions.Greater(latestBeeperState(t, imp).ListWatermark, before)
	requests := f.Requests()
	probeIndex := slices.IndexFunc(requests, func(req string) bool { return strings.SplitN(req, "?", 2)[0] == "/v1/chats/"+quiet.ID })
	messageIndex := slices.IndexFunc(requests, func(req string) bool { return strings.HasPrefix(req, "/v1/chats/"+active.ID+"/messages") })
	assertions.Greater(probeIndex, messageIndex, "active history must run before optional roster repairs")
	f.ResetRequests()
	_, err = imp.Import(t.Context(), opts)
	requirements.NoError(err)
	assertions.False(slices.ContainsFunc(f.Requests(), func(req string) bool { return strings.SplitN(req, "?", 2)[0] == "/v1/chats/"+quiet.ID }), "failed repairs back off across syncs")
	f.SetChatGetFailure(quiet.ID, false)
	f.AppendMsg(quiet.ID, beepertest.Message{ID: "quiet-active-again", SortKey: 1, Timestamp: time.Now().UTC(), Text: "active again", SenderID: "@me:beeper.local"})
	_, err = imp.Import(t.Context(), opts)
	requirements.NoError(err)
	assertions.Empty(latestBeeperState(t, imp).Chats[quiet.ID].RosterRetryAfter, "a successful active refresh clears the backoff")
}

// serial: changes routeProbeTimeout.
func TestQuietRosterBudgetExpiryBacksOffBeforeTryingLaterRoom(t *testing.T) {
	requirements := require.New(t)
	f := beepertest.New(t)
	stalled := mediaChat()
	stalled.ID = "!stalled-roster:beeper.local"
	stalled.Msgs[0].ID = "stalled-roster-message"
	f.AddChat(stalled)
	later := mediaChat()
	later.ID = "!later-roster:beeper.local"
	later.Msgs[0].ID = "later-roster-message"
	f.AddChat(later)
	active := mediaChat()
	active.ID = "!active-roster:beeper.local"
	active.LastActivity = time.Now().UTC()
	active.Msgs = nil
	f.AddChat(active)
	imp, st := newHandlerTestImporter(t, f)

	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal", NoMedia: true})
	requirements.NoError(err)
	source, err := st.GetOrCreateSource("beeper", "signal")
	requirements.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE conversations SET metadata = '{}'
		WHERE source_id = ? AND source_conversation_id IN (?, ?)`), source.ID, stalled.ID, later.ID)
	requirements.NoError(err)
	ids, err := st.ListUnresolvedConversationIDs(t.Context(), source.ID)
	requirements.NoError(err)
	requirements.Equal([]string{stalled.ID, later.ID}, ids, "the stalled room must be visited first")

	oldTimeout := routeProbeTimeout
	routeProbeTimeout = 30 * time.Second
	t.Cleanup(func() { routeProbeTimeout = oldTimeout })
	started := f.BlockChatGetFor(stalled.ID)
	synctest.Test(t, func(t *testing.T) {
		assertions, requirements := assert.New(t), require.New(t)
		start := time.Now()
		f.Mu.Lock()
		stalled.LastActivity = start.Add(-48 * time.Hour)
		later.LastActivity = start.Add(-47 * time.Hour)
		active.LastActivity = start
		f.Mu.Unlock()
		// The first sync ran on the real clock, which is ahead of this one.
		saved := latestBeeperState(t, imp)
		saved.ListWatermark = formatWatermark(start)
		saveBeeperState(t, imp, saved)
		f.ResetRequests()

		_, err := imp.Import(t.Context(), ImportOptions{
			AccountID: "signal", NoMedia: true, StopAt: start.Add(2 * time.Second),
		})
		requirements.NoError(err)
		assertions.Equal(2*time.Second, time.Since(start), "the blocked roster request should exhaust the scheduled budget")
		select {
		case <-started:
		default:
			requirements.FailNow("stalled room request did not start before the scheduled deadline")
		}

		state := latestBeeperState(t, imp)
		requirements.NotNil(state.Chats[stalled.ID])
		requirements.NotNil(state.Chats[later.ID])
		assertions.NotEmpty(state.Chats[stalled.ID].RosterRetryAfter, "deadline cancellation must persist retry backoff")
		assertions.Empty(state.Chats[later.ID].RosterRetryAfter, "the later room was not attempted in the expired run")

		f.ResetRequests()
		_, err = imp.Import(t.Context(), ImportOptions{AccountID: "signal", NoMedia: true})
		requirements.NoError(err)
		requests := f.Requests()
		isChatProbe := func(chatID string) func(string) bool {
			return func(request string) bool {
				return strings.SplitN(request, "?", 2)[0] == "/v1/chats/"+chatID
			}
		}
		assertions.False(slices.ContainsFunc(requests, isChatProbe(stalled.ID)), "the backed-off room must be skipped")
		assertions.True(slices.ContainsFunc(requests, isChatProbe(later.ID)), "the next room must receive its roster repair")
		ids, err = st.ListUnresolvedConversationIDs(t.Context(), source.ID)
		requirements.NoError(err)
		assertions.Equal([]string{stalled.ID}, ids, "the later room's membership must be archived")
	})
}

func TestQuietRosterRepairsMakeProgressInBatches(t *testing.T) {
	t.Parallel()
	assertions, requirements := assert.New(t), require.New(t)
	f := beepertest.New(t)
	for i := range 17 {
		chat := mediaChat()
		chat.ID = "!repair" + strconv.Itoa(i) + ":beeper.local"
		chat.Msgs[0].ID = "repair" + strconv.Itoa(i)
		f.AddChat(chat)
	}
	active := mediaChat()
	active.ID = "!repair-active:beeper.local"
	active.LastActivity = time.Now().UTC()
	active.Msgs = nil
	f.AddChat(active)
	imp, st, done := newTestImporter(t, f)
	defer done()
	opts := ImportOptions{AccountID: "signal", NoMedia: true}
	_, err := imp.Import(t.Context(), opts)
	requirements.NoError(err)
	source, err := st.GetOrCreateSource("beeper", "signal")
	requirements.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE conversations SET metadata = '{}' WHERE source_id = ? AND source_conversation_id <> ?`), source.ID, active.ID)
	requirements.NoError(err)
	_, err = imp.Import(t.Context(), opts)
	requirements.NoError(err)
	ids, err := st.ListUnresolvedConversationIDs(t.Context(), source.ID)
	requirements.NoError(err)
	assertions.Len(ids, 1, "only sixteen optional repairs run per sync")
	_, err = imp.Import(t.Context(), opts)
	requirements.NoError(err)
	ids, err = st.ListUnresolvedConversationIDs(t.Context(), source.ID)
	requirements.NoError(err)
	assertions.Empty(ids, "later batches reach the remaining quiet rooms")
}

func TestBeeperHTMLPersists(t *testing.T) {
	t.Parallel()
	assert, require := assert.New(t), require.New(t)
	f := beepertest.New(t)
	ch := mediaTranscriptChat()
	ch.Msgs[0].ID = "html1"
	ch.Msgs[0].Text = `<a href="https://loom.com/share/abc">Watch recording</a>`
	f.AddChat(ch)
	imp, st, done := newTestImporter(t, f)
	defer done()
	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)
	var html string
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COALESCE(b.body_html,'') FROM messages m JOIN message_bodies b ON b.message_id=m.id WHERE m.source_message_id='html1'`).Scan(&html))
	assert.Equal(`<a href="https://loom.com/share/abc">Watch recording</a><br>🎤 transcript: source words`, html)
}

func TestImportBackfillEndToEnd(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	f := beepertest.New(t)
	f.AddChat(e2eChat())
	imp, st, done := newTestImporter(t, f)
	defer done()

	sum, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)

	assert.EqualValues(1, sum.ChatsProcessed)
	assert.EqualValues(44, sum.MessagesProcessed, "43 persisted + 1 deletion tombstone; hidden events are not counted")
	assert.EqualValues(43, sum.MessagesAdded)
	assert.EqualValues(0, sum.Errors)

	var msgCount int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE message_type='beeper'`).Scan(&msgCount))
	assert.Equal(43, msgCount)

	// Conversation and its full participant list (admin role preserved).
	var convID int64
	var convType string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT id, conversation_type FROM conversations WHERE source_conversation_id = ?`,
	), "!e2e:beeper.local").Scan(&convID, &convType))
	assert.Equal("group_chat", convType)
	var partCount, adminCount int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM conversation_participants WHERE conversation_id = ?`), convID).Scan(&partCount))
	assert.Equal(3, partCount)
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM conversation_participants WHERE conversation_id = ? AND role='admin'`), convID).Scan(&adminCount))
	assert.Equal(1, adminCount)

	// Phone participant deduped by E.164, sender attribution set.
	var alicePID int64
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		`SELECT id FROM participants WHERE phone_number = '+15550100010'`).Scan(&alicePID))
	var senderCount int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM messages WHERE sender_id = ? AND message_type='beeper'`), alicePID).Scan(&senderCount))
	assert.Equal(43, senderCount)

	// Reply linked to its parent.
	var parentID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT id FROM messages WHERE source_message_id = ?`), "m5").Scan(&parentID))
	var linkedParent sql.NullInt64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT reply_to_message_id FROM messages WHERE source_message_id = ?`), "m20").Scan(&linkedParent))
	require.True(linkedParent.Valid)
	assert.Equal(parentID, linkedParent.Int64)

	// Embedded reaction persisted.
	var reactionValue string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT r.reaction_value FROM reactions r
		JOIN messages m ON m.id = r.message_id
		WHERE m.source_message_id = ?`), "m10").Scan(&reactionValue))
	assert.Equal("👍", reactionValue)

	// Edit flag set.
	var isEdited bool
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT is_edited FROM messages WHERE source_message_id = ?`), "m40").Scan(&isEdited))
	assert.True(isEdited)

	// Voice transcription is searchable (body + FTS).
	var voiceBody string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT b.body_text FROM message_bodies b
		JOIN messages m ON m.id = b.message_id
		WHERE m.source_message_id = ?`), "m41").Scan(&voiceBody))
	assert.Contains(voiceBody, "[voice message]")
	assert.Contains(voiceBody, "call me back tomorrow")

	// Mentions become mention recipient rows; @room is skipped; no from/to rows.
	var mentionCount, fromToCount int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COUNT(*) FROM message_recipients mr
		JOIN messages m ON m.id = mr.message_id
		WHERE m.source_message_id = ? AND mr.recipient_type = 'mention'`), "m42").Scan(&mentionCount))
	assert.Equal(1, mentionCount)
	require.NoError(st.DB().QueryRowContext(t.Context(), `
		SELECT COUNT(*) FROM message_recipients mr
		JOIN messages m ON m.id = mr.message_id
		WHERE m.message_type = 'beeper' AND mr.recipient_type IN ('from','to')`).Scan(&fromToCount))
	assert.Zero(fromToCount)

	// Raw JSON archived with the beeper_json format tag.
	var rawFormat string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT mr.raw_format FROM message_raw mr
		JOIN messages m ON m.id = mr.message_id
		WHERE m.source_message_id = ?`), "m10").Scan(&rawFormat))
	assert.Equal("beeper_json", rawFormat)

	// Sync state persisted: backfill complete, incremental cursor primed, anchor set.
	src, err := st.GetOrCreateSource("beeper", "signal")
	require.NoError(err)
	run, err := st.GetLastSuccessfulSync(src.ID)
	require.NoError(err)
	require.True(run.CursorAfter.Valid)
	state, err := LoadSyncState(run.CursorAfter.String)
	require.NoError(err)
	cs := state.Chats["!e2e:beeper.local"]
	require.NotNil(cs)
	assert.True(cs.Done)
	assert.NotEmpty(cs.Newest)
	require.NotEmpty(state.Anchors)
	assert.NotEmpty(state.ListWatermark)

	// Conversation stats recomputed.
	var statCount int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT message_count FROM conversations WHERE id = ?`), convID).Scan(&statCount))
	assert.Equal(43, statCount)

	// The completed run persists its final counters for sync diagnostics
	// (mid-run checkpoints are throttled and may never have fired).
	var processed, added int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT messages_processed, messages_added FROM sync_runs
		WHERE source_id = ? AND status = 'completed' ORDER BY id DESC LIMIT 1`), src.ID).
		Scan(&processed, &added))
	assert.EqualValues(44, processed)
	assert.EqualValues(43, added)
}

func TestImportFindsQuietChatsDespiteAFutureActivityTime(t *testing.T) {
	t.Parallel()
	for _, alreadySaved := range []bool{false, true} {
		t.Run(fmt.Sprintf("already saved=%t", alreadySaved), func(t *testing.T) {
			t.Parallel()
			require := require.New(t)
			future := time.Now().UTC().Add(365 * 24 * time.Hour)
			f := beepertest.New(t)
			quiet, wrongClock := mediaChat(), mediaChat()
			wrongClock.ID, wrongClock.Msgs = "!wrong-clock:beeper.local", nil
			if !alreadySaved {
				wrongClock.LastActivity = future
			}
			f.AddChat(quiet)
			f.AddChat(wrongClock)
			imp, _, done := newTestImporter(t, f)
			defer done()
			opts := ImportOptions{AccountID: "signal", NoMedia: true}
			_, err := imp.Import(t.Context(), opts)
			require.NoError(err)
			state := latestBeeperState(t, imp)
			if alreadySaved {
				state.ListWatermark = formatWatermark(future)
				saveBeeperState(t, imp, state)
			} else {
				require.False(parseWatermark(state.ListWatermark).After(time.Now()))
				// The next sync runs after a gap, as in the bug report.
				state.ListWatermark = formatWatermark(time.Now().Add(-72 * time.Hour))
				saveBeeperState(t, imp, state)
			}

			f.AppendMsg(quiet.ID, beepertest.Message{ID: "after-gap", SortKey: 1, Timestamp: time.Now().UTC().Add(-48 * time.Hour), Text: "hello", SenderID: "@me:beeper.local"})
			sum, err := imp.Import(t.Context(), opts)
			require.NoError(err)
			assert.EqualValues(t, 1, sum.MessagesAdded)
			assert.False(t, parseWatermark(latestBeeperState(t, imp).ListWatermark).After(time.Now()))
		})
	}
}

func TestImportRestartsAnInterruptedCycleWithAFutureActivityTime(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	f := beepertest.New(t)
	visited := mediaChat()
	f.AddChat(visited)
	imp, _, done := newTestImporter(t, f)
	defer done()
	opts := ImportOptions{AccountID: "signal", NoMedia: true}
	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)

	// A daily history scan stopped after it had visited this chat.
	future := formatWatermark(time.Now().Add(365 * 24 * time.Hour))
	state := latestBeeperState(t, imp)
	state.ListWatermark, state.CycleWatermark = future, future
	state.TailScanStarted = tailScanCycleID(time.Now().Add(-72 * time.Hour))
	state.Chats[visited.ID].Visited = true
	state.Chats[visited.ID].TailProbed = state.TailScanStarted
	saveBeeperState(t, imp, state)
	f.AppendMsg(visited.ID, beepertest.Message{ID: "after-stop", SortKey: 1, Timestamp: time.Now().UTC().Add(-48 * time.Hour), Text: "hello", SenderID: "@me:beeper.local"})

	sum, err := imp.Import(t.Context(), opts)
	require.NoError(err)
	assert.EqualValues(t, 1, sum.MessagesAdded)
}

func TestImportScopesFallbackUserIDsByAccount(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	f := beepertest.New(t)
	base := time.Now().Add(-30 * 24 * time.Hour).UTC().Truncate(time.Second)
	for _, accountID := range []string{"account-a", "account-b"} {
		messageID := "message-" + accountID
		f.AddChat(&beepertest.Chat{
			ID: "!same-user-" + accountID, AccountID: accountID,
			Network: "Telegram", Title: "Same user ID", Type: "single",
			LastActivity: base,
			Participants: []map[string]any{
				{"id": "@same:beeper.local", "fullName": "Same ID"},
			},
			Msgs: []beepertest.Message{{
				ID: messageID, SortKey: 1, Timestamp: base,
				Text: "account-specific", SenderID: "@same:beeper.local",
				SenderName: "Same ID",
				Mentions:   []string{"@same:beeper.local"},
				Reactions: []map[string]any{{
					"id": "@same:beeper.local", "participantID": "@same:beeper.local",
					"reactionKey": "👍", "emoji": true,
				}},
			}},
		})
	}
	imp, st, done := newTestImporter(t, f)
	defer done()

	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "account-a"})
	require.NoError(err)
	_, err = imp.Import(t.Context(), ImportOptions{AccountID: "account-b"})
	require.NoError(err)

	var participantCount int
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		`SELECT COUNT(*) FROM participant_identifiers
		 WHERE identifier_type = 'beeper'`,
	).Scan(&participantCount))
	assert.Equal(2, participantCount,
		"the same raw Beeper ID must resolve to one durable identifier per account")

	var senderCount int
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		`SELECT COUNT(DISTINCT sender_id) FROM messages
		 WHERE source_message_id IN ('message-account-a', 'message-account-b')`,
	).Scan(&senderCount))
	assert.Equal(2, senderCount,
		"sender, mention, and reaction resolution must use the account-scoped ID")
	var mentionCount, reactionCount int
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		`SELECT COUNT(DISTINCT participant_id) FROM message_recipients
		 WHERE recipient_type = 'mention'`,
	).Scan(&mentionCount))
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		`SELECT COUNT(DISTINCT participant_id) FROM reactions`,
	).Scan(&reactionCount))
	assert.Equal(2, mentionCount)
	assert.Equal(2, reactionCount)

	rows, err := st.DB().QueryContext(t.Context(), st.Rebind(
		`SELECT identifier_value FROM participant_identifiers
		 WHERE identifier_type = 'beeper' ORDER BY identifier_value`,
	))
	require.NoError(err)
	t.Cleanup(func() { assert.NoError(rows.Close()) })
	var identifiers []string
	for rows.Next() {
		var identifier string
		require.NoError(rows.Scan(&identifier))
		identifiers = append(identifiers, identifier)
	}
	require.NoError(rows.Err())
	require.Len(identifiers, 2)
	assert.Contains(identifiers[0], "account-a")
	assert.Contains(identifiers[1], "account-b")
}

func TestImportSecondRunIncremental(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	f := beepertest.New(t)
	ch := e2eChat()
	// Keep the old history outside the next sync's reconciliation window.
	ch.LastActivity = time.Now().Add(-time.Hour).UTC()
	f.AddChat(ch)
	imp, st, done := newTestImporter(t, f)
	defer done()

	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)

	// Three new messages arrive.
	now := time.Now().UTC().Truncate(time.Second)
	for i := range 3 {
		f.AppendMsg("!e2e:beeper.local", beepertest.Message{
			ID: "new" + strconv.Itoa(i), SortKey: 100 + i,
			Timestamp: now.Add(time.Duration(i-3) * time.Minute),
			Text:      "fresh " + strconv.Itoa(i),
			SenderID:  "@signal_bob:beeper.local", SenderName: "Bob",
		})
	}

	f.ResetRequests()
	sum, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)
	assert.EqualValues(3, sum.MessagesAdded, "only new rows count as added")

	var total int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE message_type='beeper'`).Scan(&total))
	assert.Equal(46, total, "no duplicates on re-run")

	// The second run must be cursor-driven: chat discovery filtered by
	// activity, message fetches either direction=after (incremental) or the
	// cursor-less head page (reconcile) — never a direction=before backfill.
	var sawActivityFilter bool
	for _, req := range f.Requests() {
		if strings.HasPrefix(req, "/v1/chats/search") {
			sawActivityFilter = sawActivityFilter || strings.Contains(req, "lastActivityAfter=")
		}
		if strings.Contains(req, "/messages?") {
			assert.NotContains(req, "direction=before", "second run must not re-backfill: %s", req)
		}
	}
	assert.True(sawActivityFilter, "second run must filter chat discovery by lastActivityAfter")
}

func TestImportLimitIsSharedAcrossIncrementalAndReconcile(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	f := beepertest.New(t)
	f.AddChat(e2eChat())
	imp, st, done := newTestImporter(t, f)
	defer done()

	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)

	now := time.Now().UTC().Truncate(time.Second)
	for i := range 45 {
		f.AppendMsg("!e2e:beeper.local", beepertest.Message{
			ID: "limited-new-" + strconv.Itoa(i), SortKey: 100 + i,
			Timestamp: now.Add(time.Duration(i) * time.Second), Text: "limited incremental",
			SenderID: "@signal_bob:beeper.local", SenderName: "Bob",
		})
	}

	f.ResetRequests()
	sum, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal", Limit: 20})
	require.NoError(err)
	assert.EqualValues(20, sum.MessagesProcessed,
		"one per-chat budget must cover incremental and reconciliation work")

	messageLists := 0
	for _, req := range f.Requests() {
		if strings.Contains(req, "/messages?") && !strings.Contains(req, "/messages/") {
			messageLists++
			assert.Contains(req, "direction=after", "the limited run must stop before reconciliation: %s", req)
		}
	}
	assert.Equal(1, messageLists, "the limit must stop before fetching another page")

	var limitedTotal int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE message_type = 'beeper'`).Scan(&limitedTotal))
	assert.Equal(63, limitedTotal, "the first incremental page is archived without skipping later pages")

	_, err = imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)
	var finalTotal int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE message_type = 'beeper'`).Scan(&finalTotal))
	assert.Equal(88, finalTotal, "the next run must resume the pages left by the limit")
}

// A quiet chat drops out of activity-filtered listings once another chat moves
// the watermark past it, so a finished chat that stops at the limit must be
// revisited for its own sake.
// serial: changes tailScanInterval.
func TestImportFinishedQuietChatResumesAfterLimit(t *testing.T) {
	const quiet, busy = "!quiet:example.test", "!busy:example.test"
	for name, tc := range map[string]struct {
		archived int  // messages in the quiet chat when its first sync finished
		tailScan bool // the resuming run also performs the daily history probe
	}{
		"archived chat":                   {archived: 5},
		"archived chat during tail probe": {archived: 5, tailScan: true},
		"empty chat":                      {archived: 0},
	} {
		t.Run(name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			now := time.Now().UTC().Truncate(time.Second)
			f := beepertest.New(t)
			history := budgetTestChat(quiet, 65, now.Add(-72*time.Hour))
			arriving := history.Msgs[tc.archived : tc.archived+60]
			history.Msgs = history.Msgs[:tc.archived:tc.archived]
			history.LastActivity = now.Add(-96 * time.Hour)
			f.AddChat(history)
			f.AddChat(budgetTestChat(busy, 1, now.Add(-96*time.Hour)))
			imp, _, done := newTestImporter(t, f)
			defer done()
			opts := ImportOptions{AccountID: "signal", NoMedia: true}
			_, err := imp.Import(t.Context(), opts)
			require.NoError(err)

			for _, m := range arriving {
				f.AppendMsg(quiet, m)
			}
			f.AppendMsg(busy, beepertest.Message{
				ID: "busy-new", SortKey: 1, Timestamp: now, Text: "today",
				SenderID: "@signal_ann:beeper.local", SenderName: "Ann",
			})
			limited := opts
			limited.Limit = 25
			sum, err := imp.Import(t.Context(), limited)
			require.NoError(err)
			require.EqualValues(41, sum.MessagesAdded, "two pages of the quiet chat and the busy chat's message")

			if tc.tailScan {
				oldInterval := tailScanInterval
				t.Cleanup(func() { tailScanInterval = oldInterval })
				tailScanInterval = 0
			}
			sum, err = imp.Import(t.Context(), opts)
			require.NoError(err)
			assert.EqualValues(20, sum.MessagesAdded, "the next run must fetch what the limit left behind")
			assert.Zero(sum.MessagesUpdated, "resuming must not rewrite archived messages")
			assert.Equal(tc.archived+62, countBeeperMessages(t, imp))
			if tc.tailScan {
				return
			}

			f.ResetRequests()
			_, err = imp.Import(t.Context(), opts)
			require.NoError(err)
			for _, req := range f.Requests() {
				path, _, _ := strings.Cut(req, "?")
				assert.NotEqual("/v1/chats/"+quiet, path, "a caught-up quiet chat must not be visited again")
			}
		})
	}
}

func TestImportResumeAfterLimit(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	f := beepertest.New(t)
	f.PageSize = 2
	base := time.Now().Add(-60 * 24 * time.Hour).UTC().Truncate(time.Second)
	ch := &beepertest.Chat{
		ID: "!big:beeper.local", AccountID: "signal", Network: "Signal", Title: "Big", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "fullName": "Test User", "isSelf": true},
			{"id": "@signal_ann:beeper.local", "fullName": "Ann"},
		},
	}
	for i := range 8 {
		m := beepertest.Message{
			ID: "b" + strconv.Itoa(i), SortKey: i,
			Timestamp: base.Add(time.Duration(i) * time.Minute),
			Text:      "bulk " + strconv.Itoa(i),
			SenderID:  "@signal_ann:beeper.local", SenderName: "Ann",
		}
		if i == 7 {
			m.LinkedMessageID = "b1" // parent only reached by the resumed run
		}
		ch.Msgs = append(ch.Msgs, m)
	}
	ch.LastActivity = ch.Msgs[len(ch.Msgs)-1].Timestamp
	f.AddChat(ch)
	imp, st, done := newTestImporter(t, f)
	defer done()

	// Run 1: limited — backfill stops early but stays resumable.
	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal", Limit: 3})
	require.NoError(err)

	var afterRun1 int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE message_type='beeper'`).Scan(&afterRun1))
	require.Equal(4, afterRun1, "stop after the page crossing the limit")

	src, err := st.GetOrCreateSource("beeper", "signal")
	require.NoError(err)
	run, err := st.GetLastSuccessfulSync(src.ID)
	require.NoError(err)
	state, err := LoadSyncState(run.CursorAfter.String)
	require.NoError(err)
	require.NotNil(state.Chats["!big:beeper.local"])
	assert.Contains(state.Chats["!big:beeper.local"].PendingReplies, [2]string{"b7", "b1"})
	assert.False(state.Chats["!big:beeper.local"].Done, "limited backfill must stay resumable")

	// Run 2: unlimited — resumes from the stored cursor without refetching.
	f.ResetRequests()
	_, err = imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)

	var total int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE message_type='beeper'`).Scan(&total))
	assert.Equal(8, total)

	for _, req := range f.Requests() {
		if strings.Contains(req, "/messages?") && strings.Contains(req, "direction=before") {
			assert.Contains(req, "cursor=", "resumed backfill must continue from the stored cursor: %s", req)
		}
	}

	// Chat now complete.
	run, err = st.GetLastSuccessfulSync(src.ID)
	require.NoError(err)
	state, err = LoadSyncState(run.CursorAfter.String)
	require.NoError(err)
	assert.True(state.Chats["!big:beeper.local"].Done)

	// The reply pair buffered in run 1 (parent beyond the limit) must have
	// survived the interruption and linked once the resumed run archived it.
	var parentID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT id FROM messages WHERE source_message_id = ?`), "b1").Scan(&parentID))
	var linked sql.NullInt64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT reply_to_message_id FROM messages WHERE source_message_id = ?`), "b7").Scan(&linked))
	require.True(linked.Valid, "reply pairs must survive a resumed backfill")
	assert.Equal(parentID, linked.Int64)
}

func TestImportReactionEventRefreshesTarget(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	f := beepertest.New(t)
	f.AddChat(e2eChat())
	imp, st, done := newTestImporter(t, f)
	defer done()

	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)

	// A full walk observes the deletion; the old target is outside reconciliation.
	ch := f.Chat("!e2e:beeper.local")
	ch.Msgs[5].IsDeleted = true
	_, err = imp.Import(t.Context(), ImportOptions{AccountID: "signal", Full: true})
	require.NoError(err)
	var deleted sql.NullTime
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT deleted_from_source_at FROM messages WHERE source_message_id = ?`), "m5").Scan(&deleted))
	require.True(deleted.Valid)
	ch.Msgs[5].IsDeleted = false

	// Bob reacts to an old message: the network delivers a REACTION event and
	// the target's embedded reactions[] now include it.
	ch.Msgs[5].Reactions = []map[string]any{
		{"id": "@signal_bob:beeper.local", "reactionKey": "❤️", "participantID": "@signal_bob:beeper.local", "emoji": true},
	}
	f.AppendMsg("!e2e:beeper.local", beepertest.Message{
		ID: "react1", SortKey: 200, Timestamp: time.Now().UTC().Truncate(time.Second),
		Type: "REACTION", IsHidden: true, LinkedMessageID: "m5",
		SenderID: "@signal_bob:beeper.local", SenderName: "Bob",
	})

	sum, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)
	assert.EqualValues(1, sum.ReactionsRefreshed)
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT deleted_from_source_at FROM messages WHERE source_message_id = ?`), "m5").Scan(&deleted))
	assert.False(deleted.Valid)

	var reactionValue string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT r.reaction_value FROM reactions r
		JOIN messages m ON m.id = r.message_id
		WHERE m.source_message_id = ?`), "m5").Scan(&reactionValue))
	assert.Equal("❤️", reactionValue)

	// The REACTION event itself must not become a message row.
	var eventRows int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM messages WHERE source_message_id = ?`), "react1").Scan(&eventRows))
	assert.Zero(eventRows)
}

func TestImportReconcileCatchesRecentDeletion(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	f := beepertest.New(t)
	// Recent chat: all messages inside the reconcile window.
	base := time.Now().Add(-2 * time.Hour).UTC().Truncate(time.Second)
	ch := &beepertest.Chat{
		ID: "!recent:beeper.local", AccountID: "signal", Network: "Signal", Title: "Recent", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "fullName": "Test User", "isSelf": true},
			{"id": "@signal_ann:beeper.local", "fullName": "Ann"},
		},
	}
	for i := range 5 {
		ch.Msgs = append(ch.Msgs, beepertest.Message{
			ID: "r" + strconv.Itoa(i), SortKey: i,
			Timestamp: base.Add(time.Duration(i) * time.Minute),
			Text:      "recent " + strconv.Itoa(i),
			SenderID:  "@signal_ann:beeper.local", SenderName: "Ann",
		})
	}
	ch.LastActivity = ch.Msgs[len(ch.Msgs)-1].Timestamp
	f.AddChat(ch)
	imp, st, done := newTestImporter(t, f)
	defer done()

	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)

	// The sender deletes r2 in place; the chat sees new activity so the next
	// run visits it and the reconcile pass observes the tombstone.
	f.Chat("!recent:beeper.local").Msgs[2].IsDeleted = true
	f.AppendMsg("!recent:beeper.local", beepertest.Message{
		ID: "r5", SortKey: 5, Timestamp: time.Now().UTC().Truncate(time.Second),
		Text: "newest", SenderID: "@signal_ann:beeper.local", SenderName: "Ann",
	})

	_, err = imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)

	var deletedAt sql.NullTime
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT deleted_from_source_at FROM messages WHERE source_message_id = ?`), "r2").Scan(&deletedAt))
	assert.True(deletedAt.Valid, "reconcile pass must tombstone recent deletions")

	// The archived content survives deletion — that is the point of the archive.
	var body string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT b.body_text FROM message_bodies b
		JOIN messages m ON m.id = b.message_id
		WHERE m.source_message_id = ?`), "r2").Scan(&body))
	assert.Equal("recent 2", body)
}

func TestImportReconcileVisitsRecentChatWithoutNewActivity(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	f := beepertest.New(t)
	now := time.Now().UTC().Truncate(time.Second)
	participants := []map[string]any{
		{"id": "@me:beeper.local", "fullName": "Test User", "isSelf": true},
		{"id": "@signal_ann:beeper.local", "fullName": "Ann"},
	}
	f.AddChat(&beepertest.Chat{
		ID: "!watermark:beeper.local", AccountID: "signal", Network: "Signal", Title: "Watermark", Type: "single",
		Participants: participants,
		Msgs: []beepertest.Message{{
			ID: "w0", SortKey: 0, Timestamp: now, Text: "sets watermark",
			SenderID: "@signal_ann:beeper.local", SenderName: "Ann",
		}},
		LastActivity: now,
	})
	recentActivity := now.Add(-12 * time.Hour)
	f.AddChat(&beepertest.Chat{
		ID: "!recent-idle:beeper.local", AccountID: "signal", Network: "Signal", Title: "Recent Idle", Type: "single",
		Participants: participants,
		Msgs: []beepertest.Message{{
			ID: "ri0", SortKey: 0, Timestamp: recentActivity, Text: "deleted in place",
			SenderID: "@signal_ann:beeper.local", SenderName: "Ann",
		}},
		LastActivity: recentActivity,
	})
	imp, st, done := newTestImporter(t, f)
	defer done()

	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)

	// The recent chat changes in place without advancing LastActivity. It is
	// older than the one-hour watermark overlap but still inside the promised
	// reconciliation window, so the next run must enumerate and revisit it.
	f.Chat("!recent-idle:beeper.local").Msgs[0].IsDeleted = true
	_, err = imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)

	var deletedAt sql.NullTime
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT deleted_from_source_at FROM messages WHERE source_message_id = ?`), "ri0").Scan(&deletedAt))
	assert.True(deletedAt.Valid, "recent inactive chat must be reconciled despite the newer global watermark")
}

// recentChat builds a chat whose messages all sit inside the reconcile window.
func recentChat() *beepertest.Chat {
	base := time.Now().Add(-2 * time.Hour).UTC().Truncate(time.Second)
	ch := &beepertest.Chat{
		ID: "!steady:beeper.local", AccountID: "signal", Network: "Signal", Title: "Steady", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "fullName": "Test User", "isSelf": true},
			{"id": "@signal_ann:beeper.local", "fullName": "Ann"},
		},
	}
	for i := range 5 {
		ch.Msgs = append(ch.Msgs, beepertest.Message{
			ID: "s" + strconv.Itoa(i), SortKey: i,
			Timestamp: base.Add(time.Duration(i) * time.Minute),
			Text:      "steady " + strconv.Itoa(i),
			SenderID:  "@signal_ann:beeper.local", SenderName: "Ann",
		})
	}
	ch.LastActivity = ch.Msgs[len(ch.Msgs)-1].Timestamp
	return ch
}

func TestImportReconcileRestoresReturningMessages(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	f := beepertest.New(t)
	ch := recentChat()
	ch.Msgs[2].LinkedMessageID = "s1"
	f.AddChat(ch)
	imp, st, done := newTestImporter(t, f)
	t.Cleanup(done)

	opts := ImportOptions{AccountID: "signal"}
	first, err := imp.Import(t.Context(), opts)
	require.NoError(err)
	stored := func() map[string]store.StoredMessage {
		t.Helper()
		rows, err := st.StoredMessagesContext(t.Context(), first.SourceID, rawArchiveFormat, []string{"s1", "s2", "s3"})
		require.NoError(err)
		require.Len(rows, 3)
		return rows
	}
	original := stored()
	for i := 1; i <= 3; i++ {
		ch.Msgs[i].IsDeleted = true
	}
	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)
	for _, row := range stored() {
		require.True(row.DeletedFromSourceAt.Valid)
	}

	// A body failure after the upsert must keep the original body tombstoned.
	ch.Msgs[2].IsDeleted = false
	ch.Msgs[2].Text = "edited reply"
	releaseBody := failWritesWhen(t, st, "message_bodies", "UPDATE", "NEW.message_id = "+strconv.FormatInt(original["s2"].ID, 10))
	_, err = imp.Import(t.Context(), opts)
	require.ErrorContains(err, "forced write failure")
	releaseBody()
	require.True(stored()["s2"].DeletedFromSourceAt.Valid)
	var body string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT body_text FROM message_bodies WHERE message_id = ?`), original["s2"].ID).Scan(&body))
	assert.Equal("steady 2", body)

	// A failed clear must abort the rewrite and leave the reply retryable.
	release := failWritesWhen(t, st, "messages", "UPDATE",
		"OLD.deleted_from_source_at IS NOT NULL AND NEW.deleted_from_source_at IS NULL")
	_, err = imp.Import(t.Context(), opts)
	require.ErrorContains(err, "forced write failure")
	release()
	require.True(stored()["s2"].DeletedFromSourceAt.Valid)

	// The parent also returns, with exactly its original JSON.
	ch.Msgs[1].IsDeleted = false
	restored, err := imp.Import(t.Context(), opts)
	require.NoError(err)
	rows := stored()
	assert.False(rows["s1"].DeletedFromSourceAt.Valid)
	assert.False(rows["s2"].DeletedFromSourceAt.Valid)
	assert.True(rows["s3"].DeletedFromSourceAt.Valid)
	assert.Equal(original["s1"].ID, rows["s1"].ID)
	assert.Equal(original["s2"].ID, rows["s2"].ID)
	assert.EqualValues(2, restored.MessagesUpdated)
	assert.EqualValues(2, restored.MessagesUnchanged)
}

func TestImportReconcileSkipsUnchangedMessages(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	f := beepertest.New(t)
	f.AddChat(recentChat())
	imp, st, done := newTestImporter(t, f)
	defer done()

	first, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)
	assert.EqualValues(5, first.MessagesAdded)
	assert.Zero(first.MessagesUpdated)

	// A scheduled run with nothing new rewrites nothing.
	quiet, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)
	assert.Zero(quiet.MessagesAdded)
	assert.Zero(quiet.MessagesUpdated)
	assert.Zero(quiet.MessagesProcessed)
	assert.EqualValues(5, quiet.MessagesUnchanged, "the reconcile pass still checks every recent message")

	// One message is edited, another gains a reaction, and one new message arrives.
	ch := f.Chat("!steady:beeper.local")
	edited := time.Now().UTC().Truncate(time.Second)
	ch.Msgs[1].Text = "steady 1, edited"
	ch.Msgs[1].EditedTimestamp = &edited
	ch.Msgs[3].Reactions = []map[string]any{
		{"id": "@me:beeper.local", "reactionKey": "👍", "participantID": "@me:beeper.local", "emoji": true},
	}
	f.AppendMsg("!steady:beeper.local", beepertest.Message{
		ID: "s5", SortKey: 5, Timestamp: edited,
		Text: "newest", SenderID: "@signal_ann:beeper.local", SenderName: "Ann",
	})

	changed, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)
	assert.EqualValues(1, changed.MessagesAdded, "only the new message counts as added")
	assert.EqualValues(2, changed.MessagesUpdated, "the edit and the reaction are rewritten")
	assert.EqualValues(4, changed.MessagesUnchanged,
		"three untouched messages and the one the incremental pass just archived are skipped")

	var added, updated int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT messages_added, messages_updated FROM sync_runs WHERE source_id = ? ORDER BY id DESC LIMIT 1`),
		changed.SourceID).Scan(&added, &updated))
	assert.EqualValues(1, added, "the sync run records only real inserts as added")
	assert.EqualValues(2, updated)

	var body string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT b.body_text FROM message_bodies b
		JOIN messages m ON m.id = b.message_id
		WHERE m.source_message_id = ?`), "s1").Scan(&body))
	assert.Equal("steady 1, edited", body)
	var reactions int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COUNT(*) FROM reactions r
		JOIN messages m ON m.id = r.message_id
		WHERE m.source_message_id = ?`), "s3").Scan(&reactions))
	assert.Equal(1, reactions)
}

func TestImportReconcileRewritesMessageWithoutCompleteArchive(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	f := beepertest.New(t)
	f.AddChat(recentChat())
	imp, st, done := newTestImporter(t, f)
	defer done()

	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)

	// An interrupted run leaves a message row without its raw archive, which
	// persistMessage writes last. The next re-walk must finish that message.
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`
		DELETE FROM message_raw WHERE message_id = (
			SELECT id FROM messages WHERE source_message_id = ?)`), "s2")
	require.NoError(err)

	sum, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)
	assert.EqualValues(1, sum.MessagesUpdated)
	assert.EqualValues(4, sum.MessagesUnchanged)
	var raws int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COUNT(*) FROM message_raw r
		JOIN messages m ON m.id = r.message_id
		WHERE m.source_message_id = ?`), "s2").Scan(&raws))
	assert.Equal(1, raws)
}

func TestImportReconcileRetriesFailedAuxiliaryWrite(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	f := beepertest.New(t)
	f.AddChat(recentChat())
	imp, st, done := newTestImporter(t, f)
	defer done()

	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)

	f.Chat("!steady:beeper.local").Msgs[3].Reactions = []map[string]any{
		{"id": "@me:beeper.local", "reactionKey": "👍", "participantID": "@me:beeper.local", "emoji": true},
	}
	release := failWrites(t, st, "reactions", "INSERT")
	failed, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)
	assert.Positive(failed.Errors, "the reaction write must fail")
	release()
	// The source JSON is archived even though a write beside it failed.
	var messageID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT id FROM messages WHERE source_message_id = ?`), "s3").Scan(&messageID))
	raw, err := st.GetMessageRawContext(t.Context(), messageID)
	require.NoError(err)
	assert.Contains(string(raw), "reactionKey")

	// The incoming message has not changed since the failed run, but its
	// reaction was never stored, so the next re-check must write it again.
	retried, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)
	assert.EqualValues(1, retried.MessagesUpdated)
	var reactions int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COUNT(*) FROM reactions r
		JOIN messages m ON m.id = r.message_id
		WHERE m.source_message_id = ?`), "s3").Scan(&reactions))
	assert.Equal(1, reactions)
}

// failWrites makes every event (INSERT, UPDATE, or DELETE) on table fail
// until the returned function runs.
func failWrites(t *testing.T, st *store.Store, table, event string) func() {
	t.Helper()
	return failWritesWhen(t, st, table, event, "TRUE")
}

// failWritesWhen is failWrites limited to rows matching the SQL condition when.
func failWritesWhen(t *testing.T, st *store.Store, table, event, when string) func() {
	t.Helper()
	require := require.New(t)
	name := "fail_beeper_" + table + "_" + strings.ToLower(event)
	if st.IsPostgreSQL() {
		_, err := st.DB().ExecContext(t.Context(), `CREATE FUNCTION `+name+`()
			RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN
				RAISE EXCEPTION 'forced write failure';
			END;
			$$`)
		require.NoError(err)
		_, err = st.DB().ExecContext(t.Context(), `CREATE TRIGGER `+name+`
			BEFORE `+event+` ON `+table+`
			FOR EACH ROW WHEN (`+when+`) EXECUTE FUNCTION `+name+`()`)
		require.NoError(err)
		release := func() {
			// Cleanup runs after t.Context() is canceled.
			ctx := context.WithoutCancel(t.Context())
			_, err := st.DB().ExecContext(ctx, `DROP TRIGGER IF EXISTS `+name+` ON `+table)
			require.NoError(err)
			_, err = st.DB().ExecContext(ctx, `DROP FUNCTION IF EXISTS `+name+`()`)
			require.NoError(err)
		}
		t.Cleanup(release)
		return release
	}
	_, err := st.DB().ExecContext(t.Context(), `CREATE TRIGGER `+name+`
		BEFORE `+event+` ON `+table+`
		FOR EACH ROW WHEN `+when+` BEGIN
			SELECT RAISE(ABORT, 'forced write failure');
		END`)
	require.NoError(err)
	release := func() {
		_, err := st.DB().ExecContext(context.WithoutCancel(t.Context()), `DROP TRIGGER IF EXISTS `+name)
		require.NoError(err)
	}
	t.Cleanup(release)
	return release
}

func TestImportReconcileRetriesFailedWriteAfterRunAborts(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	f := beepertest.New(t)
	f.AddChat(recentChat())
	imp, st, done := newTestImporter(t, f)
	defer done()

	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)

	// s3's reaction write fails, then the walk reaches s1, whose fatal store
	// error aborts the run before its final checkpoint.
	ch := f.Chat("!steady:beeper.local")
	ch.Msgs[3].Reactions = []map[string]any{
		{"id": "@me:beeper.local", "reactionKey": "👍", "participantID": "@me:beeper.local", "emoji": true},
	}
	ch.Msgs[1].Text = "steady 1, edited"
	releaseReactions := failWrites(t, st, "reactions", "INSERT")
	releaseMessage := failWritesWhen(t, st, "messages", "UPDATE", "NEW.source_message_id = 's1'")
	_, err = imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.Error(err)
	releaseReactions()
	releaseMessage()

	// A fresh importer resumes from the aborted run's checkpoint.
	again := NewImporter(st, imp.client)
	_, err = again.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)
	var reactions int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COUNT(*) FROM reactions r
		JOIN messages m ON m.id = r.message_id
		WHERE m.source_message_id = ?`), "s3").Scan(&reactions))
	assert.Equal(1, reactions, "the unfinished mark must survive the aborted run")
}

func TestImportReconcileRepairsPartialRewriteAfterSourceReverts(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	f := beepertest.New(t)
	f.AddChat(recentChat())
	imp, st, done := newTestImporter(t, f)
	defer done()

	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)
	var messageID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT id FROM messages WHERE source_message_id = ?`), "s1").Scan(&messageID))

	// An edit rewrites s1's message row, then its body write fails and
	// aborts the run, leaving the edited snippet beside the original JSON.
	ch := f.Chat("!steady:beeper.local")
	ch.Msgs[1].Text = "steady 1, edited"
	release := failWritesWhen(t, st, "message_bodies", "UPDATE", "NEW.message_id = "+strconv.FormatInt(messageID, 10))
	_, err = imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.Error(err)
	release()

	// The sender reverts the edit, so Beeper serves the archived JSON again.
	ch.Msgs[1].Text = "steady 1"
	again := NewImporter(st, imp.client)
	_, err = again.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)
	var snippet string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT snippet FROM messages WHERE id = ?`), messageID).Scan(&snippet))
	assert.Equal("steady 1", snippet)
}

func TestImportReconcileLinksUnchangedReplyToLateParent(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	f := beepertest.New(t)
	ch := recentChat()
	for i := range ch.Msgs {
		ch.Msgs[i].SortKey *= 10
	}
	ch.Msgs[4].LinkedMessageID = "late-parent"
	f.AddChat(ch)
	imp, st, done := newTestImporter(t, f)
	defer done()

	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)

	// Beeper later serves the parent behind the reply, which itself is unchanged.
	ch = f.Chat("!steady:beeper.local")
	ch.Msgs = slices.Insert(ch.Msgs, 4, beepertest.Message{
		ID: "late-parent", SortKey: 35, Timestamp: ch.Msgs[3].Timestamp.Add(30 * time.Second),
		Text: "parent", SenderID: "@signal_ann:beeper.local", SenderName: "Ann",
	})

	sum, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)
	assert.EqualValues(1, sum.MessagesAdded)
	var parent string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT p.source_message_id FROM messages m
		JOIN messages p ON p.id = m.reply_to_message_id
		WHERE m.source_message_id = ?`), "s4").Scan(&parent))
	assert.Equal("late-parent", parent)
}

func TestImportReactionWithNewTargetOnSamePageCountsOneAdd(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	f := beepertest.New(t)
	f.AddChat(recentChat())
	imp, _, done := newTestImporter(t, f)
	defer done()

	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)

	// Pages arrive newest-first, so the REACTION event refreshes its target
	// before the walk reaches the target itself.
	now := time.Now().UTC().Truncate(time.Second)
	f.AppendMsg("!steady:beeper.local", beepertest.Message{
		ID: "target", SortKey: 10, Timestamp: now.Add(-time.Minute),
		Text: "react to me", SenderID: "@signal_ann:beeper.local", SenderName: "Ann",
		Reactions: []map[string]any{
			{"id": "@me:beeper.local", "reactionKey": "👍", "participantID": "@me:beeper.local", "emoji": true},
		},
	})
	f.AppendMsg("!steady:beeper.local", beepertest.Message{
		ID: "react-target", SortKey: 11, Timestamp: now,
		Type: "REACTION", IsHidden: true, LinkedMessageID: "target",
		SenderID: "@me:beeper.local", SenderName: "Test User",
	})

	sum, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)
	assert.EqualValues(1, sum.ReactionsRefreshed)
	assert.EqualValues(1, sum.MessagesAdded, "one new row counts as one add")
}

func TestImportReactionTargetTransientErrorRetries(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	f := beepertest.New(t)
	f.AddChat(e2eChat())
	imp, st, done := newTestImporter(t, f)
	defer done()

	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)

	// A reaction arrives for an old message, but fetching the target fails
	// transiently: the cursor must NOT advance past the event, or the
	// reaction would be lost forever (target is outside the reconcile window).
	ch := f.Chat("!e2e:beeper.local")
	ch.Msgs[5].Reactions = []map[string]any{
		{"id": "@signal_bob:beeper.local", "reactionKey": "🔥", "participantID": "@signal_bob:beeper.local", "emoji": true},
	}
	f.AppendMsg("!e2e:beeper.local", beepertest.Message{
		ID: "react-t", SortKey: 300, Timestamp: time.Now().UTC().Truncate(time.Second),
		Type: "REACTION", IsHidden: true, LinkedMessageID: "m5",
		SenderID: "@signal_bob:beeper.local", SenderName: "Bob",
	})
	f.SetMessageGetFailure("m5", true)

	sum, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.ErrorContains(err, "partial Beeper sync")
	assert.Positive(sum.FetchErrors, "transient target failure must be recorded as a fetch error")
	cf := sum.FailedChats["!e2e:beeper.local"]
	require.NotNil(cf)
	assert.Positive(cf.FetchErrors)
	assert.Zero(cf.MediaErrors)
	assert.Contains(cf.LastError, "400")
	assert.Equal(cf.FetchErrors, sum.Errors)

	// Healed: the next run re-delivers the reaction event and archives it.
	f.SetMessageGetFailure("m5", false)
	sum, err = imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)
	assert.EqualValues(1, sum.ReactionsRefreshed)

	var reactionValue string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT r.reaction_value FROM reactions r
		JOIN messages m ON m.id = r.message_id
		WHERE m.source_message_id = ?`), "m5").Scan(&reactionValue))
	assert.Equal("🔥", reactionValue)
}

func TestImportTruncatedParticipantsFetchesDetail(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	f := beepertest.New(t)
	base := time.Now().Add(-30 * 24 * time.Hour).UTC().Truncate(time.Second)
	ch := &beepertest.Chat{
		ID: "!grp:beeper.local", AccountID: "signal", Network: "Signal", Title: "Grp", Type: "group",
		ParticipantsTruncated: true,
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "fullName": "Test User", "isSelf": true},
			{"id": "@signal_ann:beeper.local", "fullName": "Ann"},
			{"id": "@signal_bea:beeper.local", "fullName": "Bea"},
		},
		Msgs: []beepertest.Message{{
			ID: "g0", SortKey: 0, Timestamp: base, Text: "hi",
			SenderID: "@signal_ann:beeper.local", SenderName: "Ann",
		}},
		LastActivity: base,
	}
	f.AddChat(ch)
	imp, st, done := newTestImporter(t, f)
	defer done()

	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)

	var convID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT id FROM conversations WHERE source_conversation_id = ?`), "!grp:beeper.local").Scan(&convID))
	var partCount int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM conversation_participants WHERE conversation_id = ?`), convID).Scan(&partCount))
	assert.Equal(3, partCount, "truncated listing must trigger a full-detail fetch")
}

func TestImportFullReconcilesConversationParticipants(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	f := beepertest.New(t)
	base := time.Now().Add(-30 * 24 * time.Hour).UTC().Truncate(time.Second)
	ch := &beepertest.Chat{
		ID: "!membership:beeper.local", AccountID: "signal", Network: "Signal", Title: "Membership", Type: "group",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "fullName": "Test User", "isSelf": true},
			{"id": "@signal_ann:beeper.local", "fullName": "Ann"},
			{"id": "@signal_bea:beeper.local", "fullName": "Bea", "isAdmin": true},
		},
		Msgs: []beepertest.Message{{
			ID: "membership-0", SortKey: 0, Timestamp: base, Text: "hello",
			SenderID: "@signal_bea:beeper.local", SenderName: "Bea",
		}},
		LastActivity: base,
	}
	f.AddChat(ch)
	imp, st, done := newTestImporter(t, f)
	defer done()

	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)

	// Bea leaves and Ann becomes an admin without any new message activity.
	// A full sync receives a complete membership snapshot and must make the
	// stored membership exactly match it.
	ch.Participants = []map[string]any{
		{"id": "@me:beeper.local", "fullName": "Test User", "isSelf": true},
		{"id": "@signal_ann:beeper.local", "fullName": "Ann", "isAdmin": true},
	}
	_, err = imp.Import(t.Context(), ImportOptions{AccountID: "signal", Full: true})
	require.NoError(err)

	var convID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT id FROM conversations WHERE source_conversation_id = ?`), ch.ID).Scan(&convID))
	var memberCount, departedCount int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM conversation_participants WHERE conversation_id = ?`), convID).Scan(&memberCount))
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COUNT(*) FROM conversation_participants cp
		JOIN participants p ON p.id = cp.participant_id
		WHERE cp.conversation_id = ? AND p.display_name = 'Bea'`), convID).Scan(&departedCount))
	assert.Equal(2, memberCount)
	assert.Zero(departedCount, "departed participants must be removed")

	var annRole string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT cp.role FROM conversation_participants cp
		JOIN participants p ON p.id = cp.participant_id
		WHERE cp.conversation_id = ? AND p.display_name = 'Ann'`), convID).Scan(&annRole))
	assert.Equal("admin", annRole, "role changes must replace the stored role")
}

func TestImportFullRepairsWithoutDuplicates(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	f := beepertest.New(t)
	f.AddChat(e2eChat())
	imp, st, done := newTestImporter(t, f)
	defer done()

	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)
	_, err = imp.Import(t.Context(), ImportOptions{AccountID: "signal", Full: true})
	require.NoError(err)

	var total int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE message_type='beeper'`).Scan(&total))
	assert.Equal(43, total, "--full re-walk must upsert in place")
}

func TestImportEmptyChatPicksUpLaterMessages(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	f := beepertest.New(t)
	f.AddChat(&beepertest.Chat{
		ID: "!empty:beeper.local", AccountID: "signal", Network: "Signal", Title: "Empty", Type: "single",
		Participants: []map[string]any{{"id": "@me:beeper.local", "isSelf": true}},
		LastActivity: time.Now().Add(-24 * time.Hour).UTC().Truncate(time.Second),
	})
	imp, st, done := newTestImporter(t, f)
	defer done()

	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)

	var total int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE message_type='beeper'`).Scan(&total))
	require.Zero(total)

	// The chat's first-ever message arrives after the empty backfill.
	f.AppendMsg("!empty:beeper.local", beepertest.Message{
		ID: "first", SortKey: 1, Timestamp: time.Now().UTC().Truncate(time.Second),
		Text: "hello at last", SenderID: "@signal_ann:beeper.local", SenderName: "Ann",
	})

	_, err = imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE message_type='beeper'`).Scan(&total))
	assert.Equal(1, total, "a chat that was empty at backfill must still pick up later messages")
}

// TestImportPicksUpHistoryBackfilledAfterChatCompleted covers Beeper Desktop
// filling in a network's older history after msgvault already walked a chat to
// the end. The new messages carry old timestamps, so they neither advance the
// chat's lastActivity nor land in the reconcile window — without the tail scan
// the chat stays done and that history is never archived.
// serial: changes tailScanInterval.
func TestImportPicksUpHistoryBackfilledAfterChatCompleted(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	base := time.Now().Add(-60 * 24 * time.Hour).UTC().Truncate(time.Second)
	f := beepertest.New(t)
	f.AddChat(&beepertest.Chat{
		ID: "!grow:beeper.local", AccountID: "signal", Network: "Signal", Title: "Grow", Type: "single",
		LastActivity: base.Add(2 * time.Minute),
		Participants: []map[string]any{{"id": "@me:beeper.local", "isSelf": true}},
		Msgs: []beepertest.Message{
			{ID: "n1", SortKey: 100, Timestamp: base, Text: "recent one", SenderID: "@signal_ann:beeper.local", SenderName: "Ann"},
			{ID: "n2", SortKey: 101, Timestamp: base.Add(time.Minute), Text: "recent two", SenderID: "@signal_ann:beeper.local", SenderName: "Ann"},
		},
	})
	imp, st, done := newTestImporter(t, f)
	defer done()

	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)

	var total int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE message_type='beeper'`).Scan(&total))
	require.Equal(2, total, "first run archives the locally-available history")

	// The scan is daily in production; the second run below stands in for the
	// next day's sync.
	defer func(d time.Duration) { tailScanInterval = d }(tailScanInterval)
	tailScanInterval = 0

	// Beeper finishes its own backfill: older messages appear behind the ones
	// already archived, without the chat's lastActivity changing.
	f.PrependMsgs("!grow:beeper.local",
		beepertest.Message{ID: "o1", SortKey: 1, Timestamp: base.Add(-48 * time.Hour), Text: "ancient one", SenderID: "@signal_ann:beeper.local", SenderName: "Ann"},
		beepertest.Message{ID: "o2", SortKey: 2, Timestamp: base.Add(-47 * time.Hour), Text: "ancient two", SenderID: "@signal_ann:beeper.local", SenderName: "Ann"},
	)

	sum, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE message_type='beeper'`).Scan(&total))
	assert.Equal(4, total, "history Beeper backfilled after the chat completed must be archived")
	assert.Equal(int64(1), sum.ChatsReopened)

	var text string
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		`SELECT b.body_text FROM messages m JOIN message_bodies b ON b.message_id = m.id
		 WHERE m.source_message_id = 'o1'`).Scan(&text))
	assert.Equal("ancient one", text)
}

func TestTailScanVisitsChatsCompletedInInterruptedDiscoveryCycle(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	base := time.Now().Add(-60 * 24 * time.Hour).UTC().Truncate(time.Second)
	recent := time.Now().Add(-30 * time.Minute).UTC().Truncate(time.Second)
	f := beepertest.New(t)
	visitedID := "!visited:beeper.local"
	otherID := "!other:beeper.local"
	visited := budgetTestChat(visitedID, 2, base)
	visited.LastActivity = recent
	other := budgetTestChat(otherID, 2, base.Add(time.Hour))
	other.LastActivity = recent.Add(time.Minute)
	f.AddChat(visited)
	f.AddChat(other)
	imp, st, done := newTestImporter(t, f)
	defer done()

	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)

	src, err := st.GetOrCreateSource(sourceTypeBeeper, "signal")
	require.NoError(err)
	loadState := func() (*store.SyncRun, *SyncState) {
		run, runErr := st.GetLastSuccessfulSync(src.ID)
		require.NoError(runErr)
		state, stateErr := LoadSyncState(run.CursorAfter.String)
		require.NoError(stateErr)
		return run, state
	}
	saveState := func(runID int64, state *SyncState) {
		blob, marshalErr := state.Marshal()
		require.NoError(marshalErr)
		_, updateErr := st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE sync_runs SET cursor_after = ? WHERE id = ?`), blob, runID)
		require.NoError(updateErr)
	}

	// Stop a normal discovery cycle after the first chat. This leaves its
	// Visited checkpoint for the next run while the daily tail scan is not due.
	completed := 0
	sum, err := imp.Import(t.Context(), ImportOptions{
		AccountID:  "signal",
		ShouldStop: func() bool { return completed >= 1 },
		Progress:   func(string) { completed++ },
	})
	require.NoError(err)
	require.True(sum.Stopped)
	run, state := loadState()
	require.True(state.Chats[visitedID].Visited)
	require.Empty(state.TailScanStarted)

	// Advance the tail-scan clock and add old history to the visited chat.
	// The next run must probe it even though the interrupted discovery cycle
	// already completed its ordinary incremental work.
	state.LastTailScan = formatWatermark(time.Now().Add(-25 * time.Hour))
	saveState(run.ID, state)
	f.PrependMsgs(visitedID, beepertest.Message{
		ID: "late-history", SortKey: -1, Timestamp: base.Add(-time.Hour), Text: "backfilled after interruption",
		SenderID: "@signal_ann:beeper.local", SenderName: "Ann",
	})

	_, err = imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)

	var archived int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM messages WHERE message_type = 'beeper' AND source_message_id = ?`,
	), "late-history").Scan(&archived))
	assert.Equal(1, archived, "a due tail scan must still probe chats marked visited by an interrupted discovery cycle")
}

// serial: changes tailScanInterval.
func TestImportTailOnlyCursorlessChatStillChecksForBackfill(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	base := time.Now().Add(-60 * 24 * time.Hour).UTC().Truncate(time.Second)
	recent := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	f := beepertest.New(t)
	f.AddChat(&beepertest.Chat{
		ID: "!empty-tail:beeper.local", AccountID: "signal", Network: "Signal", Title: "Empty", Type: "single",
		LastActivity: base,
		Participants: []map[string]any{{"id": "@me:beeper.local", "isSelf": true}},
	})
	f.AddChat(&beepertest.Chat{
		ID: "!active-empty-tail:beeper.local", AccountID: "signal", Network: "Signal", Title: "Active", Type: "single",
		LastActivity: recent,
		Participants: []map[string]any{{"id": "@me:beeper.local", "isSelf": true}},
		Msgs: []beepertest.Message{
			{ID: "a1", SortKey: 1, Timestamp: recent, Text: "active", SenderID: "@signal_ann:beeper.local", SenderName: "Ann"},
		},
	})
	imp, st, done := newTestImporter(t, f)
	defer done()

	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)

	oldInterval := tailScanInterval
	tailScanInterval = 0
	t.Cleanup(func() { tailScanInterval = oldInterval })

	// Beeper later fills an initially empty chat without advancing its listed
	// activity. The newer chat makes this one eligible only through tail scan.
	f.PrependMsgs("!empty-tail:beeper.local", beepertest.Message{
		ID: "late-old", SortKey: 1, Timestamp: base.Add(-time.Hour), Text: "arrived later",
		SenderID: "@signal_ann:beeper.local", SenderName: "Ann",
	})

	_, err = imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)

	var total int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE message_type='beeper'`).Scan(&total))
	assert.Equal(2, total, "a cursorless tail-only chat must still run its empty-chat recovery")
}

// serial: changes tailScanInterval.
func TestImportTailProbeSkipsEventOnlyPagesToFindOlderContent(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	base := time.Now().Add(-60 * 24 * time.Hour).UTC().Truncate(time.Second)
	recent := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	f := beepertest.New(t)
	f.PageSize = 2
	f.AddChat(&beepertest.Chat{
		ID: "!event-page:beeper.local", AccountID: "signal", Network: "Signal", Title: "Events", Type: "single",
		LastActivity: base,
		Participants: []map[string]any{{"id": "@me:beeper.local", "isSelf": true}},
		Msgs: []beepertest.Message{
			{ID: "q1", SortKey: 100, Timestamp: base, Text: "known", SenderID: "@signal_ann:beeper.local", SenderName: "Ann"},
		},
	})
	f.AddChat(&beepertest.Chat{
		ID: "!active-event-page:beeper.local", AccountID: "signal", Network: "Signal", Title: "Active", Type: "single",
		LastActivity: recent,
		Participants: []map[string]any{{"id": "@me:beeper.local", "isSelf": true}},
		Msgs: []beepertest.Message{
			{ID: "a1", SortKey: 100, Timestamp: recent, Text: "active", SenderID: "@signal_ann:beeper.local", SenderName: "Ann"},
		},
	})
	imp, st, done := newTestImporter(t, f)
	defer done()

	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)

	oldInterval := tailScanInterval
	tailScanInterval = 0
	t.Cleanup(func() { tailScanInterval = oldInterval })

	// The first page behind the stored cursor contains no row-producing
	// messages; the older content is visible only after following its cursor.
	f.PrependMsgs("!event-page:beeper.local",
		beepertest.Message{ID: "older-content", SortKey: 1, Timestamp: base.Add(-3 * time.Hour), Text: "older content", SenderID: "@signal_ann:beeper.local", SenderName: "Ann"},
		beepertest.Message{ID: "hidden-between", SortKey: 2, Timestamp: base.Add(-2 * time.Hour), IsHidden: true},
		beepertest.Message{ID: "reaction-between", SortKey: 3, Timestamp: base.Add(-time.Hour), Type: "REACTION", IsHidden: true, LinkedMessageID: "q1"},
	)

	sum, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)
	assert.Equal(int64(1), sum.ChatsReopened)

	var text string
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		`SELECT b.body_text FROM messages m JOIN message_bodies b ON b.message_id = m.id
		 WHERE m.source_message_id = 'older-content'`).Scan(&text))
	assert.Equal("older content", text)
}

// serial: changes tailScanInterval.
func TestImportTailScanIgnoresUnarchivedNonContentEvents(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	base := time.Now().Add(-60 * 24 * time.Hour).UTC().Truncate(time.Second)
	recent := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	f := beepertest.New(t)
	f.AddChat(&beepertest.Chat{
		ID: "!quiet-events:beeper.local", AccountID: "signal", Network: "Signal", Title: "Quiet", Type: "single",
		LastActivity: base, TailCountdown: true,
		Participants: []map[string]any{{"id": "@me:beeper.local", "isSelf": true}},
		Msgs: []beepertest.Message{
			{ID: "q1", SortKey: 100, Timestamp: base, Text: "hello", SenderID: "@signal_ann:beeper.local", SenderName: "Ann"},
		},
	})
	f.AddChat(&beepertest.Chat{
		ID: "!active-events:beeper.local", AccountID: "signal", Network: "Signal", Title: "Active", Type: "single",
		LastActivity: recent,
		Participants: []map[string]any{{"id": "@me:beeper.local", "isSelf": true}},
		Msgs: []beepertest.Message{
			{ID: "a1", SortKey: 100, Timestamp: recent, Text: "active", SenderID: "@signal_ann:beeper.local", SenderName: "Ann"},
		},
	})
	imp, st, done := newTestImporter(t, f)
	defer done()

	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)

	oldInterval := tailScanInterval
	tailScanInterval = 0
	t.Cleanup(func() { tailScanInterval = oldInterval })

	// These events sit behind the completed cursor but deliberately create no
	// message rows. A degenerate tail page will keep re-serving them, so treating
	// their absent IDs as archive gaps would reopen the chat on every scan.
	f.PrependMsgs("!quiet-events:beeper.local",
		beepertest.Message{ID: "reaction-old", SortKey: 1, Timestamp: base.Add(-3 * time.Hour), Type: "REACTION", IsHidden: true, LinkedMessageID: "q1"},
		beepertest.Message{ID: "hidden-old", SortKey: 2, Timestamp: base.Add(-2 * time.Hour), Text: "hidden", IsHidden: true},
		beepertest.Message{ID: "deleted-old", SortKey: 3, Timestamp: base.Add(-time.Hour), IsDeleted: true},
	)

	for range 2 {
		sum, ierr := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
		require.NoError(ierr)
		assert.Zero(sum.ChatsReopened, "non-content events must not reopen a completed chat")
	}

	var total int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE message_type='beeper'`).Scan(&total))
	assert.Equal(2, total, "non-content events must remain excluded from the archive")
}

// serial: changes tailScanInterval.
func TestImportTailOnlyUnchangedChatSkipsIncrementalAndReconcile(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	base := time.Now().Add(-60 * 24 * time.Hour).UTC().Truncate(time.Second)
	recent := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	f := beepertest.New(t)
	f.AddChat(&beepertest.Chat{
		ID: "!quiet-probe:beeper.local", AccountID: "signal", Network: "Signal", Title: "Quiet", Type: "single",
		LastActivity: base,
		Participants: []map[string]any{{"id": "@me:beeper.local", "isSelf": true}},
		Msgs: []beepertest.Message{
			{ID: "q1", SortKey: 1, Timestamp: base, Text: "quiet", SenderID: "@signal_ann:beeper.local", SenderName: "Ann"},
		},
	})
	f.AddChat(&beepertest.Chat{
		ID: "!active-probe:beeper.local", AccountID: "signal", Network: "Signal", Title: "Active", Type: "single",
		LastActivity: recent,
		Participants: []map[string]any{{"id": "@me:beeper.local", "isSelf": true}},
		Msgs: []beepertest.Message{
			{ID: "a1", SortKey: 1, Timestamp: recent, Text: "active", SenderID: "@signal_ann:beeper.local", SenderName: "Ann"},
		},
	})
	imp, _, done := newTestImporter(t, f)
	defer done()

	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)

	oldInterval := tailScanInterval
	tailScanInterval = 0
	t.Cleanup(func() { tailScanInterval = oldInterval })
	f.ResetRequests()

	sum, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)
	assert.Zero(sum.ChatsReopened)

	var quietRequests []string
	for _, req := range f.Requests() {
		if strings.Contains(req, "/v1/chats/!quiet-probe:beeper.local/messages") &&
			!strings.Contains(req, "/messages/") {
			quietRequests = append(quietRequests, req)
		}
	}
	require.Len(quietRequests, 1, "an unchanged tail-only chat needs only its tail probe")
	assert.Contains(quietRequests[0], "direction=before")
}

func TestImportTailProbeCancellationLeavesScanDue(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	base := time.Now().Add(-60 * 24 * time.Hour).UTC().Truncate(time.Second)
	recent := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	f := beepertest.New(t)
	f.AddChat(&beepertest.Chat{
		ID: "!active-cancel-probe:beeper.local", AccountID: "signal", Network: "Signal", Title: "Active", Type: "single",
		LastActivity: recent,
		Participants: []map[string]any{{"id": "@me:beeper.local", "isSelf": true}},
		Msgs: []beepertest.Message{
			{ID: "active-cancel", SortKey: 1, Timestamp: recent, Text: "active", SenderID: "@signal_ann:beeper.local", SenderName: "Ann"},
		},
	})
	f.AddChat(&beepertest.Chat{
		ID: "!quiet-cancel-probe:beeper.local", AccountID: "signal", Network: "Signal", Title: "Quiet", Type: "single",
		LastActivity: base,
		Participants: []map[string]any{{"id": "@me:beeper.local", "isSelf": true}},
		Msgs: []beepertest.Message{
			{ID: "quiet-cancel", SortKey: 1, Timestamp: base, Text: "quiet", SenderID: "@signal_ann:beeper.local", SenderName: "Ann"},
		},
	})
	imp, st, done := newTestImporter(t, f)
	defer done()

	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)

	src, err := st.GetOrCreateSource("beeper", "signal")
	require.NoError(err)
	run, err := st.GetLastSuccessfulSync(src.ID)
	require.NoError(err)
	require.True(run.CursorAfter.Valid)
	state, err := LoadSyncState(run.CursorAfter.String)
	require.NoError(err)
	state.LastTailScan = formatWatermark(time.Now().Add(-25 * time.Hour))
	blob, err := state.Marshal()
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE sync_runs SET cursor_after = ? WHERE id = ?`), blob, run.ID)
	require.NoError(err)

	ctx, cancel := context.WithCancel(t.Context())
	f.CancelMessageListFor("!quiet-cancel-probe:beeper.local", cancel)
	_, err = imp.Import(ctx, ImportOptions{AccountID: "signal"})
	require.ErrorIs(err, context.Canceled)

	// The interrupted probe must leave the old stamp in the failed checkpoint,
	// so an immediate retry still visits the otherwise-inactive quiet chat.
	f.ResetRequests()
	_, err = imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)
	assert.True(slices.ContainsFunc(f.Requests(), func(req string) bool {
		return strings.Contains(req, "/v1/chats/!quiet-cancel-probe:beeper.local/messages") &&
			strings.Contains(req, "direction=before")
	}), "an interrupted tail scan must remain due for immediate retry")
}

// TestImportTailScanThrottled covers the probe not running on every sync: it
// costs one request per completed chat, so a run soon after a clean scan must
// leave completed chats alone.
func TestImportTailScanThrottled(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	base := time.Now().Add(-60 * 24 * time.Hour).UTC().Truncate(time.Second)
	f := beepertest.New(t)
	f.AddChat(&beepertest.Chat{
		ID: "!quiet:beeper.local", AccountID: "signal", Network: "Signal", Title: "Quiet", Type: "single",
		LastActivity: time.Now().UTC(), // Keep the old message outside reconciliation so a backward request means a tail probe.
		Participants: []map[string]any{{"id": "@me:beeper.local", "isSelf": true}},
		Msgs: []beepertest.Message{
			{ID: "q1", SortKey: 1, Timestamp: base, Text: "hello", SenderID: "@signal_ann:beeper.local", SenderName: "Ann"},
		},
	})
	imp, _, done := newTestImporter(t, f)
	defer done()

	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)

	f.ResetRequests()
	_, err = imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)
	for _, req := range f.Requests() {
		if strings.Contains(req, "/messages?") {
			assert.NotContains(req, "direction=before", "a scan within the interval must not re-probe completed chats: %s", req)
		}
	}
}

// serial: changes tailScanInterval.
func TestImportResumesActiveTailScanWithinThrottleInterval(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	oldInterval := tailScanInterval
	tailScanInterval = 24 * time.Hour
	t.Cleanup(func() { tailScanInterval = oldInterval })

	base := time.Now().Add(-60 * 24 * time.Hour).UTC().Truncate(time.Second)
	recent := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	quietID := "!quiet-active-tail:beeper.local"
	f := beepertest.New(t)
	f.AddChat(&beepertest.Chat{
		ID: quietID, AccountID: "signal", Network: "Signal", Title: "Quiet", Type: "single",
		LastActivity: base,
		Participants: []map[string]any{{"id": "@me:beeper.local", "isSelf": true}},
		Msgs: []beepertest.Message{{
			ID: "quiet-tail-message", SortKey: 1, Timestamp: base, Text: "quiet history",
			SenderID: "@signal_ann:beeper.local", SenderName: "Ann",
		}},
	})
	f.AddChat(&beepertest.Chat{
		ID: "!active-tail:beeper.local", AccountID: "signal", Network: "Signal", Title: "Active", Type: "single",
		LastActivity: recent,
		Participants: []map[string]any{{"id": "@me:beeper.local", "isSelf": true}},
		Msgs: []beepertest.Message{{
			ID: "active-tail-message", SortKey: 1, Timestamp: recent, Text: "recent activity",
			SenderID: "@signal_ann:beeper.local", SenderName: "Ann",
		}},
	})
	imp, st, done := newTestImporter(t, f)
	defer done()
	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)

	src, err := st.GetOrCreateSource(sourceTypeBeeper, "signal")
	require.NoError(err)
	run, err := st.GetLastSuccessfulSync(src.ID)
	require.NoError(err)
	state, err := LoadSyncState(run.CursorAfter.String)
	require.NoError(err)
	require.NotNil(state.Chats[quietID])
	state.LastTailScan = formatWatermark(time.Now())
	state.TailScanStarted = tailScanCycleID(time.Now().Add(time.Hour))
	state.Chats[quietID].Visited = true
	blob, err := state.Marshal()
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE sync_runs SET cursor_after = ? WHERE id = ?`), blob, run.ID)
	require.NoError(err)

	f.ResetRequests()
	_, err = imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)
	assert.True(slices.ContainsFunc(f.Requests(), func(req string) bool {
		return strings.Contains(req, "/v1/chats/"+quietID+"/messages") && strings.Contains(req, "direction=before")
	}), "a persisted active tail scan must include quiet chats even when the last completed scan is recent")
}

func TestTailScanDue(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	now := time.Date(2026, 8, 8, 12, 0, 0, 0, time.UTC)
	assert.True(tailScanDue("", now), "an archive predating tail scanning is due")
	assert.True(tailScanDue("not-a-timestamp", now), "an unparseable stamp is due")
	assert.True(tailScanDue(formatWatermark(now.Add(-25*time.Hour)), now))
	assert.False(tailScanDue(formatWatermark(now.Add(-time.Hour)), now))
}

func TestImportDegenerateTailPagination(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	// The live API never reports hasMore=false walking backward; past the
	// oldest message it re-serves the tail under a synthetic decrementing
	// cursor. The backfill must still terminate, mark the chat done, and not
	// double-process the tail.
	f := beepertest.New(t)
	base := time.Now().Add(-60 * 24 * time.Hour).UTC().Truncate(time.Second)
	ch := &beepertest.Chat{
		ID: "!tail:beeper.local", AccountID: "signal", Network: "Signal", Title: "Tail", Type: "single",
		TailCountdown: true,
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "fullName": "Test User", "isSelf": true},
			{"id": "@signal_ann:beeper.local", "fullName": "Ann"},
		},
	}
	for i := range 45 {
		ch.Msgs = append(ch.Msgs, beepertest.Message{
			ID: "t" + strconv.Itoa(i), SortKey: i,
			Timestamp: base.Add(time.Duration(i) * time.Minute),
			Text:      "tail " + strconv.Itoa(i),
			SenderID:  "@signal_ann:beeper.local", SenderName: "Ann",
		})
	}
	ch.LastActivity = ch.Msgs[len(ch.Msgs)-1].Timestamp
	f.AddChat(ch)
	imp, st, done := newTestImporter(t, f)
	defer done()

	sum, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)
	assert.EqualValues(45, sum.MessagesProcessed, "tail re-serves must not be re-processed")
	assert.EqualValues(45, sum.MessagesAdded)

	var total int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE message_type='beeper'`).Scan(&total))
	assert.Equal(45, total)

	// Terminates promptly: 3 real pages + 1 degenerate page.
	msgRequests := 0
	for _, req := range f.Requests() {
		if strings.Contains(req, "/messages") && !strings.Contains(req, "/messages/") {
			msgRequests++
		}
	}
	assert.LessOrEqual(msgRequests, 5, "degenerate tail must terminate the walk quickly")

	// The chat is complete despite hasMore never going false.
	src, err := st.GetOrCreateSource("beeper", "signal")
	require.NoError(err)
	run, err := st.GetLastSuccessfulSync(src.ID)
	require.NoError(err)
	state, err := LoadSyncState(run.CursorAfter.String)
	require.NoError(err)
	require.NotNil(state.Chats["!tail:beeper.local"])
	assert.True(state.Chats["!tail:beeper.local"].Done)
}

// serial: changes checkpointMinInterval.
func TestBackfillCheckpointCarriesPendingReplies(t *testing.T) {
	require := require.New(t)

	// A mid-chat checkpoint advances the resume cursor past pages whose reply
	// pairs are still only in memory; the checkpoint must persist those pairs
	// too, or a hard interruption loses the links permanently.
	oldInterval := checkpointMinInterval
	checkpointMinInterval = 0
	t.Cleanup(func() { checkpointMinInterval = oldInterval })

	f := beepertest.New(t)
	f.PageSize = 1
	base := time.Now().Add(-90 * 24 * time.Hour).UTC().Truncate(time.Second)
	ch := &beepertest.Chat{
		ID: "!ckpt:beeper.local", AccountID: "signal", Network: "Signal", Title: "Ckpt", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "fullName": "Test User", "isSelf": true},
			{"id": "@signal_ann:beeper.local", "fullName": "Ann"},
		},
	}
	// 40 one-message pages cross the 25-page checkpoint. After 27 pages,
	// c39 through c13 have been seen, while reply parent c5 is still unseen.
	for i := range 40 {
		m := beepertest.Message{
			ID: "c" + strconv.Itoa(i), SortKey: i,
			Timestamp: base.Add(time.Duration(i) * time.Minute),
			Text:      "ckpt " + strconv.Itoa(i),
			SenderID:  "@signal_ann:beeper.local", SenderName: "Ann",
		}
		if i == 39 {
			m.LinkedMessageID = "c5"
		}
		ch.Msgs = append(ch.Msgs, m)
	}
	ch.LastActivity = ch.Msgs[len(ch.Msgs)-1].Timestamp
	f.AddChat(ch)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	f.CancelAfterPages = 27 // past the 25-page checkpoint, before history ends
	f.CancelFn = cancel

	imp, st, done := newTestImporter(t, f)
	defer done()

	// The interrupt can land on either side of a page delivery: as a
	// context-cancel (run fails; state lives in the run's checkpoint) or as a
	// fetch error (run completes; state lives in cursor_after). The invariant
	// under test holds for both: any persisted cursor that advanced past the
	// reply message must carry its pending pair.
	_, err := imp.Import(ctx, ImportOptions{AccountID: "signal"})
	src, serr := st.GetOrCreateSource("beeper", "signal")
	require.NoError(serr)
	var blob string
	if err != nil {
		require.ErrorIs(err, context.Canceled)
		cp, cerr := st.GetLatestCheckpointedSync(src.ID)
		require.NoError(cerr)
		require.True(cp.CursorBefore.Valid)
		blob = cp.CursorBefore.String
	} else {
		run, rerr := st.GetLastSuccessfulSync(src.ID)
		require.NoError(rerr)
		require.True(run.CursorAfter.Valid)
		blob = run.CursorAfter.String
	}
	state, err := LoadSyncState(blob)
	require.NoError(err)
	cs := state.Chats["!ckpt:beeper.local"]
	require.NotNil(cs)
	require.NotEmpty(cs.Oldest, "persisted state must carry the advanced cursor")
	require.False(cs.Done)
	require.Equal([][2]string{{"c39", "c5"}}, cs.PendingReplies,
		"persisted state must carry the reply pairs its cursor has walked past")

	// The resumed run completes the chat and links the pair.
	_, err = imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)
	var parentID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT id FROM messages WHERE source_message_id = ?`), "c5").Scan(&parentID))
	var linked sql.NullInt64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT reply_to_message_id FROM messages WHERE source_message_id = ?`), "c39").Scan(&linked))
	require.True(linked.Valid)
	require.Equal(parentID, linked.Int64)
}

func TestImportUnfinishedChatGoneMarksDone(t *testing.T) {
	t.Parallel()
	require := require.New(t)

	f := beepertest.New(t)
	f.AddChat(e2eChat()) // 45 messages: a Limit run leaves it unfinished
	base := time.Now().Add(-20 * 24 * time.Hour).UTC().Truncate(time.Second)
	f.AddChat(&beepertest.Chat{
		ID: "!stays:beeper.local", AccountID: "signal", Network: "Signal", Title: "Stays", Type: "single",
		Participants: []map[string]any{{"id": "@me:beeper.local", "isSelf": true}},
		Msgs: []beepertest.Message{{ID: "s0", SortKey: 0, Timestamp: base, Text: "hi",
			SenderID: "@signal_ann:beeper.local", SenderName: "Ann"}},
		LastActivity: base,
	})
	imp, st, done := newTestImporter(t, f)
	defer done()

	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal", Limit: 10})
	require.NoError(err)

	// The unfinished chat disappears from Beeper (left/deleted) while the
	// other chat survives. Discovery must mark the gone chat Done — keeping
	// the archived rows — instead of erroring forever or pinning the
	// watermark.
	f.Mu.Lock()
	f.Chats = f.Chats[1:] // drop !e2e, keep !stays
	f.Mu.Unlock()
	_, err = imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)

	src, err := st.GetOrCreateSource("beeper", "signal")
	require.NoError(err)
	run, err := st.GetLastSuccessfulSync(src.ID)
	require.NoError(err)
	state, err := LoadSyncState(run.CursorAfter.String)
	require.NoError(err)
	require.NotNil(state.Chats["!e2e:beeper.local"])
	require.True(state.Chats["!e2e:beeper.local"].Done, "a gone chat must stop being re-probed")

	// Archived rows survive.
	var count int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&count))
	require.Positive(count)
}

func TestImportIncrementalStuckCursorTerminates(t *testing.T) {
	t.Parallel()
	require := require.New(t)

	f := beepertest.New(t)
	f.AddChat(e2eChat())
	imp, st, done := newTestImporter(t, f)
	defer done()

	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)
	var before int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&before))

	// The API misbehaves: direction=after re-serves the head page under a
	// non-advancing cursor. The incremental walk must terminate (mirroring
	// the backfill's degenerate-tail defense) without duplicating rows.
	f.Chat("!e2e:beeper.local").StuckHead = true
	f.ResetRequests()
	_, err = imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)

	var after int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&after))
	require.Equal(before, after, "re-served pages must not duplicate rows")
	require.Less(len(f.Requests()), 70, "the walk must terminate promptly, not spin")
}

func TestImportWatermarkHeldOnFetchError(t *testing.T) {
	t.Parallel()
	require := require.New(t)

	f := beepertest.New(t)
	f.AddChat(e2eChat())
	base := time.Now().Add(-20 * 24 * time.Hour).UTC().Truncate(time.Second)
	f.AddChat(&beepertest.Chat{
		ID: "!other:beeper.local", AccountID: "signal", Network: "Signal", Title: "Other", Type: "single",
		Participants: []map[string]any{{"id": "@me:beeper.local", "isSelf": true}},
		Msgs: []beepertest.Message{{ID: "o0", SortKey: 0, Timestamp: base, Text: "hi",
			SenderID: "@signal_ann:beeper.local", SenderName: "Ann"}},
		LastActivity: base,
	})
	imp, st, done := newTestImporter(t, f)
	defer done()

	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)

	// New activity in both chats — the failing chat's message is missed this
	// run, and the healthy chat's much newer activity would (if the watermark
	// advanced) push the failing chat outside the discovery overlap forever.
	now := time.Now().UTC().Truncate(time.Second)
	f.AppendMsg("!e2e:beeper.local", beepertest.Message{ID: "b99", SortKey: 99, Timestamp: now.Add(-3 * time.Hour),
		Text: "missed me?", SenderID: "@signal_ann:beeper.local", SenderName: "Ann"})
	f.AppendMsg("!other:beeper.local", beepertest.Message{ID: "o1", SortKey: 1, Timestamp: now,
		Text: "recent", SenderID: "@signal_ann:beeper.local", SenderName: "Ann"})
	f.SetMessageListFailure("!e2e:beeper.local", true)
	_, err = imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.ErrorContains(err, "partial Beeper sync")
	var partial *PartialSyncError
	require.ErrorAs(err, &partial, "fetch errors are reported as a typed partial result")
	require.Positive(partial.FetchErrors)

	// The failure is reported only after the healthy chat is processed. The
	// run completes, so the failed-run watermark the analytics cache tracks
	// does not move, while the error count keeps it visible.
	var healthyCount int
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		`SELECT COUNT(*) FROM messages WHERE source_message_id = 'o1'`).Scan(&healthyCount))
	require.Equal(1, healthyCount, "healthy chats must continue after another chat fails")
	var status string
	var errorsCount int
	var cursorAfter sql.NullString
	require.NoError(st.DB().QueryRowContext(t.Context(), `
		SELECT status, errors_count, cursor_after FROM sync_runs ORDER BY id DESC LIMIT 1`).Scan(&status, &errorsCount, &cursorAfter))
	require.Equal(store.SyncStatusCompleted, status)
	require.Positive(errorsCount, "a partial run records its fetch errors")
	require.True(cursorAfter.Valid, "partial progress is kept for the next run")

	// Healed: the held-back watermark keeps the chat discoverable and the
	// missed message is archived.
	f.SetMessageListFailure("!e2e:beeper.local", false)
	_, err = imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)

	src, err := st.GetOrCreateSource("beeper", "signal")
	require.NoError(err)
	var count int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM messages WHERE source_id = ? AND source_message_id = 'b99'`), src.ID).Scan(&count))
	require.Equal(1, count, "the missed message must be archived once the fetch heals")
}

func TestImportRechecksFailedReplyOnResume(t *testing.T) {
	f := beepertest.New(t)
	f.PageSize = 1
	ch := recentChat()
	reply := &ch.Msgs[4]
	reply.IsSender, reply.SenderID, reply.SenderName = true, "@me:beeper.local", "Test User"
	reply.SendStatus = "FAIL_RETRIABLE"
	f.AddChat(ch)
	imp, st, done := newTestImporter(t, f)
	defer done()

	sum, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal", Limit: 1})
	require.NoError(t, err)
	require.EqualValues(t, 1, sum.MessagesProcessed)
	const query = "SELECT is_sent FROM messages WHERE source_message_id='s4'"
	var sent bool
	require.NoError(t, st.DB().QueryRowContext(t.Context(), query).Scan(&sent))
	require.False(t, sent)

	reply.SendStatus = "SUCCESS"
	_, err = imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(t, err)
	require.NoError(t, st.DB().QueryRowContext(t.Context(), query).Scan(&sent))
	assert.True(t, sent)
}

func TestImportRechecksFailedReply(t *testing.T) {
	for _, tc := range []struct {
		name  string
		count int
		age   time.Duration
	}{
		{"busy chat", maxReconcilePages, time.Hour},
		{"delayed sync", 1, 25 * time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := beepertest.New(t)
			f.PageSize = 1
			ch := recentChat()
			base := time.Now().UTC().Truncate(time.Second).Add(-tc.age)
			ch.Msgs = nil
			for i := range tc.count {
				ch.Msgs = append(ch.Msgs, beepertest.Message{ID: strconv.Itoa(i), SortKey: i, Timestamp: base.Add(time.Duration(i) * time.Second), Text: "reply", IsSender: true, SenderID: "@me:beeper.local"})
			}
			ch.LastActivity = ch.Msgs[tc.count-1].Timestamp
			ch.Msgs[0].SendStatus = "FAIL_RETRIABLE"
			f.AddChat(ch)
			imp, st, done := newTestImporter(t, f)
			defer done()
			for _, status := range []string{"FAIL_RETRIABLE", "SUCCESS"} {
				ch.Msgs[0].SendStatus = status
				_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
				require.NoError(t, err)
				var sent bool
				require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT is_sent FROM messages WHERE source_message_id='0'").Scan(&sent))
				assert.Equal(t, status == "SUCCESS", sent)
			}
		})
	}
}

func TestImportDisconnectedEmptyAccount(t *testing.T) {
	f := beepertest.New(t)
	imp, st, done := newTestImporter(t, f)
	defer done()
	src, err := st.GetOrCreateSource("beeper", "signal")
	require.NoError(t, err)
	_, err = imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.ErrorIs(t, err, ErrAccountNotConnected)
	require.NoError(t, st.SetArchiveMarker(t.Context(), store.BeeperReanchorMarkerKey(src.ID), "paused"))
	_, err = imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.ErrorIs(t, err, ErrAccountNotConnected)
	require.ErrorContains(t, err, "msgvault source beeper sync --account signal")
}
