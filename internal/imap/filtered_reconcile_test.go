package imap

import (
	"testing"

	imapv2 "github.com/emersion/go-imap/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestFilteredReconciliation_MultipleAdvertisedTrashMailboxes(t *testing.T) {
	for _, role := range []imapv2.MailboxAttr{imapv2.MailboxAttrTrash, imapv2.MailboxAttrJunk} {
		t.Run(string(role), func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			addr, _ := testutil.StartIMAPMemServerWithSpecialUse(t,
				map[string]int{"INBOX": 1, "Discarded A": 0, "Discarded B": 0},
				map[string][]imapv2.MailboxAttr{"Discarded A": {role}, "Discarded B": {role}},
			)
			opts := []Option{WithSavedFolderExclusions([]string{"Discarded A", "Discarded B"})}
			testutil.ExpungeIMAPMessage(t, addr, "INBOX", 1)
			client := newTestClient(t, addr, opts...)
			require.Empty(listAllMessages(t, client))
			assert.True(client.ReconcilesFilteredDeletions())
			deltas := client.ObservedMailboxDeltas()
			require.Len(deltas, 1)
			assert.Equal("INBOX", deltas[0].Mailbox)
			assert.Empty(deltas[0].State.KnownUIDs)
		})
	}
}

func TestFilteredReconciliation_CompleteSelectedMailboxes(t *testing.T) {
	for _, all := range []string{"", "[Gmail]/All Mail"} {
		for _, excludeAll := range []bool{false, true} {
			if all == "" && excludeAll {
				continue
			}
			t.Run(all+map[bool]string{true: " excluded", false: " selected"}[excludeAll], func(t *testing.T) {
				assert, require := assert.New(t), require.New(t)
				counts := map[string]int{"INBOX": 0, "Trash": 1}
				roles := map[string][]imapv2.MailboxAttr{}
				skipped := []string{"Trash"}
				if all != "" {
					counts[all] = 0
					roles[all] = []imapv2.MailboxAttr{imapv2.MailboxAttrAll}
					if excludeAll {
						skipped = append(skipped, all)
					}
				}
				addr, user := testutil.StartIMAPMemServerWithSpecialUse(t, counts, roles)
				testutil.AppendIMAPMessageWithMessageID(t, user, "INBOX", "overlap@example.com")
				if all != "" {
					testutil.AppendIMAPMessageWithMessageID(t, user, all, "overlap@example.com")
				}
				first := newTestClient(t, addr, WithSavedFolderExclusions(skipped))
				ids := listAllMessages(t, first)
				require.NotEmpty(ids)
				if all != "" && excludeAll {
					assert.False(first.ReconcilesFilteredDeletions())
					return
				}
				require.NotNil(first.ObservedMailboxDeltas())
				want := []string{"INBOX"}
				if all != "" && !excludeAll {
					want = append(want, all)
				}
				var got []string
				for _, d := range first.ObservedMailboxDeltas() {
					got = append(got, d.Mailbox)
					assert.True(d.Reset)
				}
				assert.ElementsMatch(want, got)
				assert.NotContains(first.ObservedFolderStates(), "Trash")
			})
		}
	}
}

func TestFilteredReconciliation_IncompleteMailboxSuppressesSnapshot(t *testing.T) {
	for _, name := range []string{"status", "select", "fetch"} {
		t.Run(name, func(t *testing.T) {
			counts := map[string]int{"INBOX": 1, "Archive": 1, "Trash": 1}
			var addr string
			switch name {
			case "status":
				addr, _ = testutil.StartIMAPMemServerWithStatusError(t, counts, nil, "Archive")
			case "select":
				addr, _ = testutil.StartIMAPMemServerWithSelectError(t, counts, nil, "Archive")
			case "fetch":
				addr, _ = testutil.StartIMAPMemServerOmittingUIDFromEveryFetch(t, counts, "Archive", 1)
			}
			client := newTestClient(t, addr, WithSavedFolderExclusions([]string{"Trash"}))
			listAllMessages(t, client)
			assert.False(t, client.ReconcilesFilteredDeletions())
			assert.Nil(t, client.ObservedMailboxDeltas())
			assert.Nil(t, client.ObservedFolderStates())
		})
	}
}

func TestFilteredReconciliation_FallbackDiscardMailboxes(t *testing.T) {
	tests := []struct {
		name           string
		counts         map[string]int
		roles          map[string][]imapv2.MailboxAttr
		skip           []string
		wantReconciles bool
		wantTrash      string
		wantJunk       string
	}{
		{
			name:           "unadvertised junk alongside spam",
			counts:         map[string]int{"INBOX": 1, "Spam": 0, "Junk": 0},
			skip:           []string{"Junk"},
			wantReconciles: true,
			wantJunk:       "Spam",
		},
		{
			name:           "unadvertised spam and junk together",
			counts:         map[string]int{"INBOX": 1, "Spam": 0, "Junk": 0},
			skip:           []string{"Spam", "Junk"},
			wantReconciles: true,
			wantJunk:       "Spam",
		},
		{
			name:           "unadvertised deleted items alongside trash",
			counts:         map[string]int{"INBOX": 1, "Trash": 0, "Deleted Items": 0},
			skip:           []string{"Deleted Items"},
			wantReconciles: true,
			wantTrash:      "Trash",
		},
		{
			name:           "unadvertised trash and deleted items together",
			counts:         map[string]int{"INBOX": 1, "Trash": 0, "Deleted Items": 0},
			skip:           []string{"Trash", "Deleted Items"},
			wantReconciles: true,
			wantTrash:      "Trash",
		},
		{
			name:           "advertised trash allows independent fallback junk",
			counts:         map[string]int{"INBOX": 1, "Bin": 0, "Spam": 0, "Junk": 0},
			roles:          map[string][]imapv2.MailboxAttr{"Bin": {imapv2.MailboxAttrTrash}},
			skip:           []string{"Bin", "Junk"},
			wantReconciles: true,
			wantTrash:      "Bin",
			wantJunk:       "Spam",
		},
		{
			name:           "advertised trash rejects fallback trash name",
			counts:         map[string]int{"INBOX": 1, "Bin": 0, "Deleted Items": 0},
			roles:          map[string][]imapv2.MailboxAttr{"Bin": {imapv2.MailboxAttrTrash}},
			skip:           []string{"Deleted Items"},
			wantReconciles: false,
			wantTrash:      "Bin",
		},
		{
			name:           "advertised junk rejects fallback junk name",
			counts:         map[string]int{"INBOX": 1, "Bulk": 0, "Junk": 0},
			roles:          map[string][]imapv2.MailboxAttr{"Bulk": {imapv2.MailboxAttrJunk}},
			skip:           []string{"Junk"},
			wantReconciles: false,
			wantJunk:       "Bulk",
		},
		{
			name:           "ordinary folder still rejected alongside fallback names",
			counts:         map[string]int{"INBOX": 1, "Trash": 0, "Deleted Items": 0, "Archive": 0},
			skip:           []string{"Deleted Items", "Archive"},
			wantReconciles: false,
			wantTrash:      "Trash",
		},
		{
			name:           "fallback junk name with archive role rejected",
			counts:         map[string]int{"INBOX": 1, "Junk": 0},
			roles:          map[string][]imapv2.MailboxAttr{"Junk": {imapv2.MailboxAttrArchive}},
			skip:           []string{"Junk"},
			wantReconciles: false,
		},
		{
			name:           "fallback trash name with sent role rejected",
			counts:         map[string]int{"INBOX": 1, "Trash": 0},
			roles:          map[string][]imapv2.MailboxAttr{"Trash": {imapv2.MailboxAttrSent}},
			skip:           []string{"Trash"},
			wantReconciles: false,
		},
		{
			name:           "conflicting advertised trash and archive role rejected",
			counts:         map[string]int{"INBOX": 1, "Trash": 0},
			roles:          map[string][]imapv2.MailboxAttr{"Trash": {imapv2.MailboxAttrTrash, imapv2.MailboxAttrArchive}},
			skip:           []string{"Trash"},
			wantReconciles: false,
			wantTrash:      "Trash",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			addr, _ := testutil.StartIMAPMemServerWithSpecialUse(t, tc.counts, tc.roles)
			client := newTestClient(t, addr, WithSavedFolderExclusions(tc.skip))
			require.NotEmpty(listAllMessages(t, client))
			assert.Equal(tc.wantReconciles, client.ReconcilesFilteredDeletions())
			assert.Equal(tc.wantTrash, client.trashMailbox)
			assert.Equal(tc.wantJunk, client.junkMailbox)
		})
	}
}

func TestFilteredReconciliation_FallbackTrashDeltaRoleAndGmailFallbackJunk(t *testing.T) {
	t.Run("fallback deleted items carries trash delta role", func(t *testing.T) {
		assert, require := assert.New(t), require.New(t)
		addr, _ := testutil.StartIMAPMemServer(t, map[string]int{"INBOX": 1, "Trash": 0, "Deleted Items": 1})
		client := newTestClient(t, addr, WithSavedFolderExclusions([]string{"Trash"}))
		require.NotEmpty(listAllMessages(t, client))
		require.True(client.ReconcilesFilteredDeletions())
		assert.Equal("Trash", client.trashMailbox)
		deltaTrash := make(map[string]bool)
		for _, delta := range client.ObservedMailboxDeltas() {
			deltaTrash[delta.Mailbox] = delta.Trash
		}
		require.Contains(deltaTrash, "Deleted Items")
		assert.True(deltaTrash["Deleted Items"])
	})

	t.Run("advertised trash keeps fallback deleted items non-trash", func(t *testing.T) {
		assert, require := assert.New(t), require.New(t)
		addr, _ := testutil.StartIMAPMemServerWithSpecialUse(t,
			map[string]int{"INBOX": 1, "Bin": 0, "Deleted Items": 1},
			map[string][]imapv2.MailboxAttr{"Bin": {imapv2.MailboxAttrTrash}},
		)
		client := newTestClient(t, addr, WithSavedFolderExclusions([]string{"Bin"}))
		require.NotEmpty(listAllMessages(t, client))
		require.True(client.ReconcilesFilteredDeletions())
		deltaTrash := make(map[string]bool)
		for _, delta := range client.ObservedMailboxDeltas() {
			deltaTrash[delta.Mailbox] = delta.Trash
		}
		require.Contains(deltaTrash, "Deleted Items")
		assert.False(deltaTrash["Deleted Items"])
	})

	t.Run("gmail all mail enumerates fallback junk when spam is skipped", func(t *testing.T) {
		assert, require := assert.New(t), require.New(t)
		addr, user := testutil.StartIMAPMemServerWithSpecialUse(t,
			map[string]int{"INBOX": 0, "[Gmail]/All Mail": 0, "Spam": 0, "Junk": 0},
			map[string][]imapv2.MailboxAttr{"[Gmail]/All Mail": {imapv2.MailboxAttrAll}},
		)
		testutil.AppendIMAPMessageWithMessageID(t, user, "Junk", "<junk-only@example.com>")
		client := newTestClient(t, addr, WithSavedFolderExclusions([]string{"Spam"}))
		ids := listAllMessages(t, client)
		assert.Equal([]string{"Junk|1"}, ids)
		assert.True(client.ReconcilesFilteredDeletions())
		require.NotNil(client.ObservedMailboxDeltas())
	})
}
