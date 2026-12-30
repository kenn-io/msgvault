package slack

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/msginspect"
	"os"
	"path/filepath"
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

func TestImporterColdPolicyRetainsTextAndMediaPolicy(t *testing.T) {
	for _, tc := range []struct {
		name              string
		count             int
		unknown, disabled bool
		override          conversationpolicy.Tier
		want              conversationpolicy.Tier
	}{
		{name: "twenty", count: 20, want: conversationpolicy.Full}, {name: "twenty-one", count: 21, want: conversationpolicy.Cold},
		{name: "unknown", unknown: true, want: conversationpolicy.Cold}, {name: "disabled", count: 21, disabled: true, want: conversationpolicy.Full},
		{name: "explicit-full", count: 21, override: conversationpolicy.Full, want: conversationpolicy.Full}, {name: "explicit-cold", count: 20, override: conversationpolicy.Cold, want: conversationpolicy.Cold},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)

			f := testWorkspace(t)
			f.convs = f.convs[:1]
			c := f.convs[0]
			c.Msgs = []fakeMsg{{TS: ts(0), User: "UALICE", Text: "retained text", Files: []map[string]any{{"id": "FILE", "name": "synthetic.png", "mimetype": "image/png", "size": 12, "url_private": "https://files.slack.com/synthetic"}}}}
			c.Members = nil
			for i := range tc.count {
				c.Members = append(c.Members, fmt.Sprintf("U%02d", i))
			}
			f.failMembers[c.ID] = tc.unknown
			imp, opts := testImporter(t, f)
			opts.NoMedia = false
			opts.AttachmentsDir = t.TempDir()
			opts.MediaPolicy = attachmentpolicy.Policy{MaxParticipants: 1}
			settings := conversationpolicy.RecommendedSettings()
			if tc.disabled {
				settings.MaxParticipants["slack"] = 0
				settings.MaxParticipants["slackdump"] = 0
			}
			if tc.override != "" {
				settings.Overrides = []conversationpolicy.Override{{SourceType: "slack", SourceIdentifier: "T01:UME", ConversationID: c.ID, Tier: tc.override}}
			}
			_, err := imp.store.ConfigureConversationPolicy(t.Context(), settings, time.Now())
			requirements.NoError(err)
			sum, err := imp.Import(t.Context(), opts)
			if tc.unknown {
				requirements.Error(err)
			} else {
				requirements.NoError(err)
			}
			requirements.NotNil(sum)
			var count int
			requirements.NoError(imp.store.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&count))
			assertions.Equal(1, count)
			assertions.Equal(tc.want, coldPolicyTier(t, imp.store, c.ID))
			assertions.Zero(sum.AttachmentsDownloaded)
			assertions.Equal(1, sum.AttachmentsSkipped)
			var mediaReason string
			requirements.NoError(imp.store.DB().QueryRowContext(t.Context(), `SELECT attachment_skip_reason FROM attachments`).Scan(&mediaReason))
			assertions.Equal(string(attachmentpolicy.SkipParticipantThreshold), mediaReason)
			message, err := msginspect.Message(imp.store, sourceMessageID(c.ID, ts(0)))
			requirements.NoError(err)
			assertions.Equal("retained text", message.BodyText)
			if !tc.unknown {
				state, err := imp.loadResumeState(t.Context(), sum.SourceID)
				requirements.NoError(err)
				assertions.True(state.Conversations[c.ID].Done)
				assertions.NotEmpty(state.Conversations[c.ID].Cursor)
			}
		})
	}
}
func TestImporterColdPolicySameSyncActivityPromotion(t *testing.T) {
	for _, signal := range []string{"own", "mention", "reply"} {
		t.Run(signal, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)

			f := testWorkspace(t)
			f.convs = f.convs[:1]
			c := f.convs[0]
			c.Members = nil
			f.users = append(f.users, map[string]any{"id": "U00", "profile": map[string]any{"email": "roster@example.test"}})
			for i := range 21 {
				c.Members = append(c.Members, fmt.Sprintf("U%02d", i))
			}
			old := fmt.Sprintf("%d.000100", time.Now().Add(-181*24*time.Hour).Unix())
			c.Msgs = []fakeMsg{{TS: ts(0), User: "UALICE", Text: "quiet"}}
			switch signal {
			case "own":
				c.Msgs[0].User = "UME"
			case "mention":
				c.Msgs[0].Text = "hi <@UME>"
			case "reply":
				c.Msgs = []fakeMsg{{TS: old, User: "UME", Text: "old own", Replies: []fakeMsg{{TS: ts(0), ThreadTS: old, User: "UALICE", Text: "direct reply"}}}}
			}
			imp, opts := testImporter(t, f)
			_, err := imp.store.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), time.Now())
			requirements.NoError(err)
			source, err := imp.store.GetOrCreateSource("slack", "T01:UME")
			requirements.NoError(err)
			requirements.NoError(imp.store.AddAccountIdentity(source.ID, "me@example.com", "manual"))
			sum, importErr := imp.Import(t.Context(), opts)
			requirements.NoError(importErr)
			wantMessages := 1
			if signal == "reply" {
				wantMessages = 2
			}
			assertions.Equal(wantMessages, sum.MessagesProcessed)
			assertions.Equal(conversationpolicy.Full, coldPolicyTier(t, imp.store, c.ID))
			var rich int
			requirements.NoError(imp.store.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM participants WHERE email_address='roster@example.test'`).Scan(&rich))
			assertions.Equal(1, rich)
		})
	}
}

func coldPolicySlackdump(t *testing.T, count int, messages []any) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, "room"), 0700))
	write := func(path string, value any) {
		data, err := json.Marshal(value)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dir, path), data, 0600))
	}
	write("users.json", []any{map[string]any{"id": "USELF", "team_id": "TEAM", "profile": map[string]any{"email": "self@example.test"}}, map[string]any{"id": "UOTHER", "team_id": "TEAM", "profile": map[string]any{"email": "other@example.test"}}})
	members := []string{}
	for i := range count {
		member := fmt.Sprintf("user-%d", i)
		if i == 0 {
			member = "USELF"
		}
		if i == 1 {
			member = "UOTHER"
		}
		members = append(members, member)
	}
	write("channels.json", []any{map[string]any{"id": "ROOM", "name": "room", "num_members": count, "members": members}})
	write("room/2026-01-01.json", messages)
	return dir
}
func TestSlackdumpColdPolicyRetainsText(t *testing.T) {
	for _, tc := range []struct {
		name     string
		count    int
		disabled bool
		override conversationpolicy.Tier
		want     conversationpolicy.Tier
	}{
		{name: "twenty", count: 20, want: conversationpolicy.Full}, {name: "twenty-one", count: 21, want: conversationpolicy.Cold}, {name: "unknown", count: 0, want: conversationpolicy.Cold}, {name: "disabled", count: 21, disabled: true, want: conversationpolicy.Full}, {name: "explicit-full", count: 21, override: conversationpolicy.Full, want: conversationpolicy.Full}, {name: "explicit-cold", count: 20, override: conversationpolicy.Cold, want: conversationpolicy.Cold},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)

			dir := coldPolicySlackdump(t, tc.count, []any{map[string]any{"type": "message", "user": "UOTHER", "text": "retained text", "ts": "1704067200.000001", "files": []any{map[string]any{"id": "FILE", "name": "synthetic.txt", "size": 12, "mimetype": "text/plain"}}}})
			st := testutil.NewTestStore(t)
			settings := conversationpolicy.RecommendedSettings()
			if tc.disabled {
				settings.MaxParticipants["slack"] = 0
				settings.MaxParticipants["slackdump"] = 0
			}
			if tc.override != "" {
				settings.Overrides = []conversationpolicy.Override{{SourceType: "slackdump", SourceIdentifier: "TEAM:USELF", ConversationID: "ROOM", Tier: tc.override}}
			}
			_, err := st.ConfigureConversationPolicy(t.Context(), settings, time.Now())
			requirements.NoError(err)
			sum, err := ImportSlackdump(t.Context(), st, dir, SlackdumpImportOptions{Me: "self@example.test", MediaPolicy: attachmentpolicy.Policy{MaxParticipants: 1}})
			requirements.NoError(err)
			assertions.Equal(1, sum.MessagesProcessed)
			assertions.Equal(tc.want, coldPolicyTier(t, st, "ROOM"))
			assertions.Equal(1, sum.AttachmentsSkipped)
			var mediaReason string
			requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT attachment_skip_reason FROM attachments`).Scan(&mediaReason))
			assertions.Equal(string(attachmentpolicy.SkipParticipantThreshold), mediaReason)
			assertions.Zero(sum.AttachmentsDownloaded)
			message, err := msginspect.Message(st, "ROOM:1704067200.000001")
			requirements.NoError(err)
			assertions.Equal("retained text", message.BodyText)
		})
	}
}
func TestSlackdumpColdPolicySameSyncActivityPromotion(t *testing.T) {
	for _, signal := range []string{"own", "mention", "reply"} {
		t.Run(signal, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)

			recent := fmt.Sprintf("%d.000100", time.Now().Add(-time.Hour).Unix())
			old := fmt.Sprintf("%d.000100", time.Now().Add(-181*24*time.Hour).Unix())
			message := map[string]any{"type": "message", "user": "UOTHER", "text": "recent", "ts": recent}
			messages := []any{message}
			switch signal {
			case "own":
				message["user"] = "USELF"
			case "mention":
				message["text"] = "hi <@USELF>"
			case "reply":
				message["thread_ts"] = old
				messages = append(messages, map[string]any{"type": "message", "user": "USELF", "text": "old own", "ts": old})
			}
			dir := coldPolicySlackdump(t, 21, messages)
			st := testutil.NewTestStore(t)
			_, policyErr := st.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), time.Now())
			require.NoError(t, policyErr)
			source, err := st.GetOrCreateSource("slackdump", "TEAM:USELF")
			requirements.NoError(err)
			requirements.NoError(st.AddAccountIdentity(source.ID, "TEAM:USELF", "manual"))
			sum, err := ImportSlackdump(t.Context(), st, dir, SlackdumpImportOptions{Me: "USELF"})
			requirements.NoError(err)
			assertions.Equal(len(messages), sum.MessagesProcessed)
			assertions.Equal(conversationpolicy.Full, coldPolicyTier(t, st, "ROOM"))
			var rosterEmail int
			requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM participants WHERE email_address='other@example.test'`).Scan(&rosterEmail))
			assertions.Equal(1, rosterEmail)
		})
	}
}

func TestImporterColdPolicyReplySweepActivityPromotion(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	f := testWorkspace(t)
	f.convs = f.convs[:1]
	c := f.convs[0]
	c.Members = nil
	f.users = append(f.users, map[string]any{"id": "U00", "profile": map[string]any{"email": "roster@example.test"}})
	for i := range 21 {
		c.Members = append(c.Members, fmt.Sprintf("U%02d", i))
	}
	c.Msgs = []fakeMsg{{TS: ts(0), User: "UALICE", Text: "quiet root"}}
	inserted := false
	replyTS := fmt.Sprintf("%d.000100", time.Now().Add(-5*time.Minute).Unix())
	f.onSearch = func(_ string, _ int) {
		if !inserted {
			inserted = true
			c.Msgs[0].Replies = []fakeMsg{{TS: replyTS, ThreadTS: ts(0), User: "UME", Text: "own reply discovered after history"}}
		}
	}
	imp, opts := testImporter(t, f)
	_, err := imp.store.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), time.Now())
	requirements.NoError(err)
	sum, err := imp.Import(t.Context(), opts)
	requirements.NoError(err)
	requirements.True(inserted)
	assertions.Equal(2, sum.MessagesAdded)
	assertions.Equal(conversationpolicy.Full, coldPolicyTier(t, imp.store, c.ID))
	var rich int
	requirements.NoError(imp.store.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM participants WHERE email_address='roster@example.test'`).Scan(&rich))
	assertions.Equal(1, rich)
}

func TestImporterColdPolicyIncrementalIdleAndPromotion(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	f := testWorkspace(t)
	f.convs = f.convs[:1]
	c := f.convs[0]
	c.Members = nil
	for i := range 21 {
		c.Members = append(c.Members, fmt.Sprintf("U%02d", i))
	}
	c.Msgs = []fakeMsg{{TS: fmt.Sprintf("%d.000100", time.Now().Add(-2*time.Minute).Unix()), User: "UALICE", Text: "quiet recent message inside overlap window"}}

	imp, opts := testImporter(t, f)
	_, err := imp.store.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), time.Now())
	requirements.NoError(err)

	sum, err := imp.Import(t.Context(), opts)
	requirements.NoError(err)
	assertions.Equal(1, sum.MessagesProcessed)
	assertions.Equal(conversationpolicy.Cold, coldPolicyTier(t, imp.store, c.ID))

	// An idle incremental sync whose recent message is re-fetched inside
	// Slack's 10-minute overlap window must not dirty the room or acquire the
	// exclusive policy fence.
	var releaseFence func()
	if imp.store.IsPostgreSQL() {
		tx, txErr := imp.store.DB().BeginTx(t.Context(), nil)
		requirements.NoError(txErr)
		requirements.NoError(imp.store.LockPostgresConversationPolicyTx(t.Context(), tx, store.ConversationPolicyShared))
		releaseFence = func() { _ = tx.Rollback() }
	} else {
		var fenceErr error
		releaseFence, fenceErr = imp.store.AcquireSQLiteConversationPolicyFence(t.Context(), store.ConversationPolicyShared)
		requirements.NoError(fenceErr)
	}
	idleCtx, cancelIdle := context.WithTimeout(t.Context(), 5*time.Second)
	sum, err = imp.Import(idleCtx, opts)
	cancelIdle()
	releaseFence()
	requirements.NoError(err)
	assertions.Equal(1, sum.MessagesProcessed, "the overlap window re-fetches the recent message")
	assertions.Zero(sum.MessagesAdded)
	assertions.Zero(sum.Errors)
	assertions.Equal(conversationpolicy.Cold, coldPolicyTier(t, imp.store, c.ID))

	// A later own message must still trigger the post-fetch refresh and promote the room.
	c.Msgs = append(c.Msgs, fakeMsg{TS: tsFresh(0), User: "UME", Text: "owner replies"})
	imp.now = func() time.Time { return time.Now().Add(time.Minute) }
	sum, err = imp.Import(t.Context(), opts)
	requirements.NoError(err)
	assertions.Equal(1, sum.MessagesAdded)
	assertions.Equal(conversationpolicy.Full, coldPolicyTier(t, imp.store, c.ID))
}

func TestImporterColdDMReplySweepAfterFullRoomMerge(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	f := testWorkspace(t)
	dm := &fakeConv{
		ID: "D01", Kind: "im", IMUser: "UALICE",
		Msgs: []fakeMsg{{TS: ts(0), User: "UME", Text: "dm root"}},
	}
	full := &fakeConv{
		ID: "C02", Name: "full-room", Kind: "private",
		Members: []string{"UME", "UALICE"},
		Msgs:    []fakeMsg{{TS: ts(1), User: "UALICE", Text: "full room message"}},
	}
	f.convs = []*fakeConv{dm, full}
	inserted := false
	replyTS := fmt.Sprintf("%d.000100", time.Now().Add(-5*time.Minute).Unix())
	f.onSearch = func(_ string, _ int) {
		if !inserted {
			inserted = true
			dm.Msgs[0].Replies = []fakeMsg{{TS: replyTS, ThreadTS: ts(0), User: "UME", Text: "dm reply after merge"}}
		}
	}

	imp, opts := testImporter(t, f)
	emailPID, err := imp.store.EnsureParticipant("alice@example.com", "Alice Example", "example.com")
	requirements.NoError(err)
	settings := conversationpolicy.RecommendedSettings()
	settings.Overrides = []conversationpolicy.Override{{
		SourceType: "slack", SourceIdentifier: "T01:UME", ConversationID: "D01", Tier: conversationpolicy.Cold,
	}}
	_, err = imp.store.ConfigureConversationPolicy(t.Context(), settings, time.Now())
	requirements.NoError(err)

	sum, err := imp.Import(t.Context(), opts)
	requirements.NoError(err)
	requirements.True(inserted)
	assertions.Zero(sum.Errors)
	assertions.Equal(3, sum.MessagesAdded)

	var toPID int64
	requirements.NoError(imp.store.DB().QueryRowContext(t.Context(), imp.store.Rebind(`
		SELECT mr.participant_id
		FROM message_recipients mr
		JOIN messages m ON m.id = mr.message_id
		WHERE m.source_message_id = ? AND mr.recipient_type = 'to'`),
		sourceMessageID("D01", replyTS)).Scan(&toPID))
	assertions.Equal(emailPID, toPID)
}

func TestStubRetention(t *testing.T) {
	f := testWorkspace(t)
	f.convs = f.convs[:2]
	f.convs[1].Msgs = []fakeMsg{{TS: ts(3), User: "UALICE", Text: "unfiltered"}}
	c := f.convs[0]
	// History arrives newest first, including the broadcast before its root.
	reply := fakeMsg{ParentUserID: "UME", TS: ts(1), ThreadTS: ts(0), Subtype: "thread_broadcast", User: "UALICE", Text: "reply"}
	c.Msgs = []fakeMsg{
		{TS: ts(0), User: "UME", Text: "mine", Replies: []fakeMsg{
			reply,
			{TS: ts(4), ThreadTS: ts(0), ParentUserID: "UME", User: "UALICE", Text: "thread reply"},
		}},
		reply,
		{TS: ts(5), User: "UALIAS", Text: "mine too"},
		{TS: ts(2), User: "UALICE", Text: "hi <@UME>"},
		{TS: ts(3), User: "UALICE", Text: "noise", Files: []map[string]any{{
			"id": "F_NOISE", "name": "noise.png", "mimetype": "image/png", "size": 5,
			"url_private": "https://files.slack.com/files-pri/T01-F_NOISE/noise.png",
		}}},
	}
	imp, opts := testImporter(t, f)
	transport := &recordingTransport{body: "noise"}
	imp.client.mediaTransport = transport
	opts.NoMedia = false
	opts.AttachmentsDir = t.TempDir()
	settings := conversationpolicy.RecommendedSettings()
	settings.Overrides = []conversationpolicy.Override{{SourceType: "slack", SourceIdentifier: "T01:UME", ConversationID: c.ID, Tier: conversationpolicy.Stub}}
	_, err := imp.store.ConfigureConversationPolicy(t.Context(), settings, time.Now())
	require.NoError(t, err)
	src, err := imp.store.GetOrCreateSource("slack", "T01:UME")
	require.NoError(t, err)
	require.NoError(t, imp.store.AddAccountIdentity(src.ID, "T01:UALIAS", "manual"))
	_, err = imp.Import(t.Context(), opts)
	require.NoError(t, err)
	assert.Empty(t, transport.requests)
	other, err := msginspect.Message(imp.store, sourceMessageID(f.convs[1].ID, ts(3)))
	require.NoError(t, err)
	assert.Equal(t, "unfiltered", other.BodyText)
	for i := range 6 {
		var n int
		require.NoError(t, imp.store.DB().QueryRowContext(t.Context(), imp.store.Rebind("SELECT COUNT(*) FROM messages WHERE source_message_id=?"), sourceMessageID(c.ID, ts(i))).Scan(&n))
		assert.Equal(t, i != 3, n == 1, i)
	}
}

func TestSkipRetentionResumedRepair(t *testing.T) {
	f := testWorkspace(t)
	f.scopes = "channels:read,channels:history,users:read,users:read.email"
	f.convs = f.convs[:1]
	imp, opts := testImporter(t, f)
	settings := conversationpolicy.RecommendedSettings()
	settings.Overrides = []conversationpolicy.Override{{SourceType: "slack", SourceIdentifier: "T01:UME", ConversationID: f.convs[0].ID, Tier: conversationpolicy.Skip}}
	_, err := imp.store.ConfigureConversationPolicy(t.Context(), settings, time.Now())
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	opts.Full = true
	opts.Progress = func(string) { cancel() }
	_, err = imp.Import(ctx, opts)
	require.ErrorIs(t, err, context.Canceled)
	opts.Progress = nil
	sum, err := imp.Import(t.Context(), opts)
	require.NoError(t, err)
	assert.False(t, requireResumeState(t, imp, sum.SourceID).RepairPending)
}

func TestSkipRetentionFullRepair(t *testing.T) {
	f := testWorkspace(t)
	f.convs = f.convs[:1]
	c := f.convs[0]
	c.Msgs = []fakeMsg{
		{TS: ts(0), User: "UALICE", Text: "history"},
		{TS: ts(1), User: "UALICE", Text: "removed"},
	}
	imp, opts := testImporter(t, f)
	settings := conversationpolicy.RecommendedSettings()
	settings.Overrides = []conversationpolicy.Override{{SourceType: "slack", SourceIdentifier: "T01:UME", ConversationID: c.ID, Tier: conversationpolicy.Skip}}
	_, err := imp.store.ConfigureConversationPolicy(t.Context(), settings, time.Now())
	require.NoError(t, err)
	opts.Full = true
	sum, err := imp.Import(t.Context(), opts)
	require.NoError(t, err)
	assert.Zero(t, sum.MessagesProcessed)
	assert.False(t, requireResumeState(t, imp, sum.SourceID).RepairPending)
	var n int
	require.NoError(t, imp.store.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM conversation_participants").Scan(&n))
	assert.Positive(t, n)
	require.NoError(t, imp.store.SetConversationPolicyOverride(t.Context(), sum.SourceID, c.ID, conversationpolicy.Full))
	sum, err = imp.Import(t.Context(), opts)
	require.NoError(t, err)
	assert.Equal(t, 2, sum.MessagesProcessed)
	require.NoError(t, imp.store.SetConversationPolicyOverride(t.Context(), sum.SourceID, c.ID, conversationpolicy.Stub))
	c.Msgs = c.Msgs[:1]
	c.Msgs[0].Text = "edited history"
	_, err = imp.Import(t.Context(), opts)
	require.NoError(t, err)
	msg, err := msginspect.Message(imp.store, sourceMessageID(c.ID, ts(0)))
	require.NoError(t, err)
	assert.Equal(t, "edited history", msg.BodyText)
	checkDeleted := func(offset int, want bool) {
		t.Helper()
		var deleted bool
		require.NoError(t, imp.store.DB().QueryRowContext(t.Context(), imp.store.Rebind(
			"SELECT deleted_from_source_at IS NOT NULL FROM messages WHERE source_message_id = ?"),
			sourceMessageID(c.ID, ts(offset))).Scan(&deleted))
		assert.Equal(t, want, deleted, "message %d", offset)
	}
	checkDeleted(0, false)
	checkDeleted(1, true)

	require.NoError(t, imp.store.SetConversationPolicyOverride(t.Context(), sum.SourceID, c.ID, conversationpolicy.Skip))
	c.Msgs = nil
	_, err = imp.Import(t.Context(), opts)
	require.NoError(t, err)
	checkDeleted(0, false)
	checkDeleted(1, true)
}

func TestSlackdumpStubRetention(t *testing.T) {
	dir := coldPolicySlackdump(t, 2, []any{
		map[string]any{"type": "message", "user": "UOTHER", "ts": ts(1), "thread_ts": ts(0), "parent_user_id": "USELF", "text": "reply"},
		map[string]any{"type": "message", "user": "USELF", "ts": ts(0), "text": "mine"},
		map[string]any{"type": "message", "user": "UOTHER", "ts": ts(2), "text": "hi <@USELF>"},
		map[string]any{"type": "message", "user": "UOTHER", "ts": ts(3), "text": "noise", "files": []any{map[string]any{"id": "FILE", "name": "synthetic.txt", "size": 12}}},
		map[string]any{"type": "message", "user": "UOTHER", "ts": ts(4), "thread_ts": ts(0), "text": "reply without parent author"},
	})
	st := testutil.NewTestStore(t)
	settings := conversationpolicy.RecommendedSettings()
	settings.Overrides = []conversationpolicy.Override{{SourceType: "slackdump", SourceIdentifier: "TEAM:USELF", ConversationID: "ROOM", Tier: conversationpolicy.Stub}}
	_, err := st.ConfigureConversationPolicy(t.Context(), settings, time.Now())
	require.NoError(t, err)
	sum, err := ImportSlackdump(t.Context(), st, dir, SlackdumpImportOptions{Me: "self@example.test"})
	require.NoError(t, err)
	assert.Equal(t, 3, sum.MessagesProcessed)
	_, err = msginspect.Message(st, sourceMessageID("ROOM", ts(4)))
	require.ErrorIs(t, err, sql.ErrNoRows)
	assert.Zero(t, sum.AttachmentsSkipped)
	assert.Zero(t, sum.AttachmentsDownloaded)
}
