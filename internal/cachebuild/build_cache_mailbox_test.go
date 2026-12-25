package cachebuild

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query"
	queryanalytics "go.kenn.io/msgvault/internal/query/analytics"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/cachetest"
)

// A Gmail sync can adopt a retained label, such as one a source merge left
// without a provider ID, without renaming it or touching its messages. An
// incremental build still refreshes the cached state that adoption changes.
func TestBuildCacheRefreshesMailboxStateAfterLabelAdoption(t *testing.T) {
	for _, tc := range []struct {
		name, providerID, labelType string
		own                         bool // the message already has an own provider label
		before, after               string
	}{
		{"Receipts", "Label_42", "user", false, "unknown", "outside"},
		{"INBOX", "INBOX", "system", true, "outside", "inbox"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)
			root := t.TempDir()
			path := filepath.Join(root, "archive.db")
			st, err := store.Open(path)
			requirements.NoError(err)
			t.Cleanup(func() { _ = st.Close() })
			requirements.NoError(st.InitSchema())
			src, err := st.GetOrCreateSource("gmail", "gmail@example.test")
			requirements.NoError(err)
			conv, err := st.EnsureConversation(t.Context(), src.ID, "thread", "Mailbox fixture")
			requirements.NoError(err)
			id, err := st.UpsertMessage(&store.Message{SourceID: src.ID, SourceMessageID: "mail-1", ConversationID: conv, MessageType: "email", SentAt: sql.NullTime{Time: time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC), Valid: true}})
			requirements.NoError(err)
			var retained int64
			requirements.NoError(st.DB().QueryRowContext(t.Context(),
				`INSERT INTO labels (source_id, name, label_type) VALUES (?, ?, ?) RETURNING id`, src.ID, tc.name, tc.labelType).Scan(&retained))
			labels := []int64{retained}
			if tc.own {
				projects, err := st.EnsureLabel(t.Context(), src.ID, "Label_1", "Projects", "user")
				requirements.NoError(err)
				labels = append(labels, projects)
			}
			requirements.NoError(st.AddMessageLabels(t.Context(), id, labels))
			analytics := filepath.Join(root, "analytics")
			_, err = Build(t.Context(), path, analytics, true)
			requirements.NoError(err)
			cached := func() string {
				t.Helper()
				engine, err := queryanalytics.Open(t.Context(), analytics, path, st.DB())
				requirements.NoError(err)
				defer func() { _ = engine.Close() }()
				page, err := engine.Explore(t.Context(), query.ExploreRequest{})
				requirements.NoError(err)
				requirements.Len(page.Rows, 1)
				return page.Rows[0].InboxState
			}
			requirements.Equal(tc.before, cached())

			_, err = st.EnsureLabelsBatch(t.Context(), src.ID, map[string]store.LabelInfo{tc.providerID: {Name: tc.name, Type: tc.labelType}})
			requirements.NoError(err)
			result, err := Build(t.Context(), path, analytics, false)
			requirements.NoError(err)
			assertions.True(result.IdentityOnly, "a label adoption repairs child datasets")
			assertions.Equal(tc.after, cached())
		})
	}
}

// An incremental build that appends new messages also replaces the cached
// state of an older message whose provider state changed in the same window.
func TestBuildCacheReplacesMailboxStateWithNewMessages(t *testing.T) {
	for _, csv := range []string{"", "1"} {
		t.Run(map[string]string{"": "scanner", "1": "csv"}[csv], func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)
			cachetest.SetPairedCacheSnapshotMode(t, csv != "")
			root := t.TempDir()
			path := filepath.Join(root, "archive.db")
			st, err := store.Open(path)
			requirements.NoError(err)
			t.Cleanup(func() { _ = st.Close() })
			requirements.NoError(st.InitSchema())
			src, err := st.GetOrCreateSource("gmail", "gmail@example.test")
			requirements.NoError(err)
			conv, err := st.EnsureConversation(t.Context(), src.ID, "thread", "Mailbox fixture")
			requirements.NoError(err)
			var labels []int64
			for _, name := range []string{"INBOX", "UNREAD"} {
				label, err := st.EnsureLabel(t.Context(), src.ID, name, name, "system")
				requirements.NoError(err)
				labels = append(labels, label)
			}
			unread := labels[1]
			addUnread := func(sourceMessageID string, day int) int64 {
				id, err := st.UpsertMessage(&store.Message{SourceID: src.ID, SourceMessageID: sourceMessageID, ConversationID: conv, MessageType: "email", SentAt: sql.NullTime{Time: time.Date(2026, 1, day, 12, 0, 0, 0, time.UTC), Valid: true}})
				requirements.NoError(err)
				_, err = st.ReconcileMessageLabels(t.Context(), id, labels, true)
				requirements.NoError(err)
				return id
			}
			analytics := filepath.Join(root, "analytics")
			first := addUnread("mail-1", 1)
			_, err = Build(t.Context(), path, analytics, true)
			requirements.NoError(err)
			engine, err := queryanalytics.Open(t.Context(), analytics, path, st.DB())
			requirements.NoError(err)
			t.Cleanup(func() { assertions.NoError(engine.Close()) })
			inboxUnread := func() []int64 {
				t.Helper()
				page, err := engine.Explore(t.Context(), query.ExploreRequest{Context: query.Context{InboxStates: []string{"inbox"}, ReadStates: []string{"unread"}}})
				requirements.NoError(err)
				var ids []int64
				for _, row := range page.Rows {
					requirements.NotNil(row.AnchorMessageID)
					ids = append(ids, *row.AnchorMessageID)
				}
				return ids
			}
			assertions.ElementsMatch([]int64{first}, inboxUnread())

			second := addUnread("mail-2", 2)
			_, err = Build(t.Context(), path, analytics, false)
			requirements.NoError(err)
			assertions.ElementsMatch([]int64{first, second}, inboxUnread(), "appending keeps older state")

			requirements.NoError(st.RemoveMessageLabels(t.Context(), first, []int64{unread}))
			third := addUnread("mail-3", 3)
			_, err = Build(t.Context(), path, analytics, false)
			requirements.NoError(err)
			assertions.ElementsMatch([]int64{second, third}, inboxUnread(), "a journaled change replaces older state")
		})
	}
}
