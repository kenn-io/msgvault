package timeline_test

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/activity"
	"go.kenn.io/msgvault/internal/store/activityrepo"
	"go.kenn.io/msgvault/internal/testutil/storetest"
	"go.kenn.io/msgvault/internal/timeline"
)

func TestTimelineConversationTitles(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	owner := f.EnsureParticipant("owner@example.test", "Owner", "example.test")
	ann := f.EnsureParticipant("ann@example.test", "Ann Lee", "example.test")
	require.NoError(f.Store.AddAccountIdentity(f.Source.ID, "owner@example.test", "manual"))

	day := time.Date(2026, 10, 22, 14, 0, 0, 0, time.UTC)
	cases := []struct {
		key, kind, title string
		other            int64
		wantTitle        string
		wantLine         string
	}{
		{"named-group", "group_chat", "Weekend\nplan", ann, "Weekend plan", "] Weekend plan (Ann Lee) (↓1 ↑0)"},
		{"untitled-group", "group_chat", "", ann, "", "] Ann Lee (↓1 ↑0)"},
		{"same-as-people", "group_chat", "Ann Lee", ann, "", "] Ann Lee (↓1 ↑0)"},
		{"channel", "channel", "City news", ann, "City news", "] City news (Ann Lee) (↓1 ↑0)"},
		{"direct", "direct_chat", "Annie", ann, "", "] Ann Lee (↓1 ↑0)"},
		{"note-to-self", "direct_chat", "Note to self", 0, "Note to self", "] Note to self (↓0 ↑1)"},
		{"email", "email_thread", "Quarterly plan", ann, "", "] Ann Lee (↓1 ↑0)"},
	}
	messages := map[string]int64{}
	for i, tc := range cases {
		conversation, err := f.Store.EnsureConversationWithType(f.Source.ID, tc.key, tc.kind, tc.title)
		require.NoError(err)
		m := f.NewMessage().WithSourceMessageID(tc.key).WithSubject("").WithSentAt(day.Add(time.Duration(i) * time.Minute)).Build()
		m.ConversationID = conversation
		sender, recipient := tc.other, owner
		if tc.other == 0 {
			m.IsFromMe = true
			sender, recipient = owner, owner
		}
		m.SenderID = sql.NullInt64{Int64: sender, Valid: true}
		id, err := f.Store.UpsertMessage(m)
		require.NoError(err)
		require.NoError(f.Store.ReplaceMessageRecipients(id, "from", []int64{sender}, nil))
		require.NoError(f.Store.ReplaceMessageRecipients(id, "to", []int64{recipient}, nil))
		messages[tc.key] = id
	}
	projector, err := activity.NewProjector(activityrepo.New(f.Store), activity.Options{Timezone: "UTC"})
	require.NoError(err)
	_, err = projector.RunOnce(t.Context())
	require.NoError(err)
	src := timeline.Sources{Store: f.Store, Location: time.UTC, Clock: func() time.Time { return day.Add(time.Hour) }}
	scope := timeline.Scope{Owner: true, AllowCalendar: true}

	tl, err := timeline.Build(t.Context(), src, timeline.Request{Date: "2026-10-22", Scope: scope})
	require.NoError(err)
	require.Len(tl.Days, 1)
	lines := timeline.Markdown(tl)
	bursts := map[int64]timeline.Entry{}
	for _, e := range tl.Days[0].Bursts {
		bursts[e.Burst.AnchorMessageID] = e
	}
	for _, tc := range cases {
		entry, ok := bursts[messages[tc.key]]
		require.True(ok, tc.key)
		assert.Equal(tc.wantTitle, entry.Burst.ConversationTitle, tc.key)
		assert.Contains(lines, tc.wantLine, tc.key)

		anchored, err := timeline.Build(t.Context(), src, timeline.Request{Around: fmt.Sprintf("msg:%d", messages[tc.key]), Before: 0, BeforeSet: true, After: 0, AfterSet: true, Scope: scope})
		require.NoError(err)
		require.Len(anchored.History, 1, tc.key)
		assert.Equal(tc.wantTitle, anchored.History[0].Message.ConversationTitle, tc.key)
	}

	raw, err := json.Marshal(tl)
	require.NoError(err)
	assert.Contains(string(raw), `"conversation_title":"Weekend plan"`)

	src.MaskMessages = func(_ context.Context, ids []int64) (map[int64]bool, error) {
		return map[int64]bool{messages["named-group"]: true}, nil
	}
	masked, err := timeline.Build(t.Context(), src, timeline.Request{Date: "2026-10-22", Scope: scope})
	require.NoError(err)
	assert.NotContains(timeline.Markdown(masked), "Weekend plan")
}
