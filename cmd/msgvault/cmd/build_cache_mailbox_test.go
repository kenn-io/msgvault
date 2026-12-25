package cmd

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/cachebuild"
	"go.kenn.io/msgvault/internal/query"
	queryanalytics "go.kenn.io/msgvault/internal/query/analytics"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/cachetest"
)

func TestBuildCacheProviderMailboxRepair(t *testing.T) {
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
			var unreadID int64
			for _, provider := range []string{"gmail", "imap", "msmail"} {
				src, err := st.GetOrCreateSource(provider, provider+"@example.test")
				requirements.NoError(err)
				conv, err := st.EnsureConversation(t.Context(), src.ID, "thread", "Mailbox fixture")
				requirements.NoError(err)
				id, err := st.UpsertMessage(&store.Message{SourceID: src.ID, SourceMessageID: "mail-1", ConversationID: conv, MessageType: "email", SentAt: sql.NullTime{Time: time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC), Valid: true}})
				requirements.NoError(err)
				switch provider {
				case "gmail":
					var labels []int64
					for _, name := range []string{"INBOX", "UNREAD"} {
						label, err := st.EnsureLabel(t.Context(), src.ID, name, name, "system")
						requirements.NoError(err)
						labels = append(labels, label)
						if name == "UNREAD" {
							unreadID = label
						}
					}
					_, err = st.ReconcileMessageLabels(t.Context(), id, labels, true)
					requirements.NoError(err)
				case "imap":
					requirements.NoError(st.ApplyIMAPMailboxDeltas(src.ID, []store.IMAPMailboxDelta{{Mailbox: "INBOX", State: store.IMAPFolderState{Mailbox: "INBOX", UIDValidity: 1, UIDNext: 2}, Memberships: []store.IMAPMembershipObservation{{UID: 1, CanonicalSourceMessageID: "mail-1", Flags: []string{}}}}}))
				case "msmail":
					requirements.NoError(st.ObserveMicrosoftMailboxesContext(t.Context(), src.ID, []store.MicrosoftMailboxObservation{
						{ProviderID: "mail-1", Inbox: new(true), Read: new(false)},
					}))
				}
			}
			analytics := filepath.Join(root, "analytics")
			_, err = cachebuild.Build(t.Context(), path, analytics, true)
			requirements.NoError(err)
			engine, err := queryanalytics.Open(t.Context(), analytics, path, st.DB())
			requirements.NoError(err)
			t.Cleanup(func() { assertions.NoError(engine.Close()) })
			check := func(want int64) {
				t.Helper()
				page, err := engine.Explore(t.Context(), query.ExploreRequest{Context: query.Context{InboxStates: []string{"inbox"}, ReadStates: []string{"unread"}}})
				requirements.NoError(err)
				assertions.Equal(want, page.TotalCount)
				for _, row := range page.Rows {
					assertions.Equal("inbox", row.InboxState)
					assertions.Equal("unread", row.ReadState)
					assertions.NotEmpty(row.SourceIdentifier)
				}
			}
			check(3)
			var gmailID int64
			requirements.NoError(st.DB().QueryRowContext(t.Context(), "SELECT m.id FROM messages m JOIN sources s ON s.id=m.source_id WHERE s.source_type='gmail'").Scan(&gmailID))
			requirements.NoError(st.RemoveMessageLabels(t.Context(), gmailID, []int64{unreadID}))
			result, err := cachebuild.Build(t.Context(), path, analytics, false)
			requirements.NoError(err)
			assertions.True(result.IdentityOnly, "state-only changes repair child datasets")
			check(2)
			if csv == "" {
				assertProviderMailboxSavedViewMCP(t, st, path, analytics)
			}
			var imapSource int64
			requirements.NoError(st.DB().QueryRowContext(t.Context(), "SELECT id FROM sources WHERE source_type='imap'").Scan(&imapSource))
			delta := []store.IMAPMailboxDelta{{Mailbox: "INBOX", State: store.IMAPFolderState{Mailbox: "INBOX", UIDValidity: 1, UIDNext: 2}, Memberships: []store.IMAPMembershipObservation{{UID: 1, CanonicalSourceMessageID: "mail-1", Flags: []string{"\\Seen"}}}}}
			requirements.NoError(st.ApplyIMAPMailboxDeltas(imapSource, delta))
			result, err = cachebuild.Build(t.Context(), path, analytics, false)
			requirements.NoError(err)
			assertions.True(result.IdentityOnly)
			check(1)

			// Merged mail is archive-only, so its old account's state is unknown.
			var liveMicrosoft int64
			requirements.NoError(st.DB().QueryRowContext(t.Context(), "SELECT id FROM sources WHERE source_type='msmail'").Scan(&liveMicrosoft))
			history, err := st.GetOrCreateSource("msmail", "history@example.test")
			requirements.NoError(err)
			conv, err := st.EnsureConversation(t.Context(), history.ID, "history-thread", "Merged fixture")
			requirements.NoError(err)
			_, err = st.UpsertMessage(&store.Message{SourceID: history.ID, SourceMessageID: "history-1", ConversationID: conv, MessageType: "email", Subject: sql.NullString{String: "Merged fixture", Valid: true}, SentAt: sql.NullTime{Time: time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC), Valid: true}})
			requirements.NoError(err)
			requirements.NoError(st.ObserveMicrosoftMailboxesContext(t.Context(), history.ID, []store.MicrosoftMailboxObservation{
				{ProviderID: "history-1", Inbox: new(true), Read: new(false)},
			}))
			_, err = cachebuild.Build(t.Context(), path, analytics, false)
			requirements.NoError(err)
			check(2)
			_, err = st.MergeSourcesContext(t.Context(), store.MergeSourcesRequest{FromSourceID: history.ID, IntoSourceID: liveMicrosoft})
			requirements.NoError(err)
			_, err = cachebuild.Build(t.Context(), path, analytics, false)
			requirements.NoError(err)
			check(1)
		})
	}
}
