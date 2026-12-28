package slack

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func countChannelMessages(t *testing.T, imp *Importer, channelID string) int {
	t.Helper()
	var n int
	require.NoError(t, imp.store.DB().QueryRowContext(t.Context(), imp.store.Rebind(`
		SELECT COUNT(*)
		FROM messages m
		JOIN conversations c ON c.id = m.conversation_id
		WHERE c.source_conversation_id = ?
	`), channelID).Scan(&n))
	return n
}

func countAllMessages(t *testing.T, imp *Importer) int {
	t.Helper()
	var n int
	require.NoError(t, imp.store.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM messages").Scan(&n))
	return n
}

func renameSelectionWorkspace(t *testing.T) *fakeSlack {
	t.Helper()
	f := newFakeSlack(t)
	f.users = []map[string]any{
		{"id": "UME", "name": "me", "real_name": "Me Example", "profile": map[string]any{"email": "me@example.com"}},
		{"id": "UALICE", "name": "alice", "real_name": "Alice Example", "profile": map[string]any{"email": "alice@example.com"}},
	}
	f.convs = []*fakeConv{
		{
			ID: "C01", Name: "general", Kind: "public", Members: []string{"UME", "UALICE"},
			Msgs: []fakeMsg{{TS: ts(0), User: "UALICE", Text: "hello general"}},
		},
		{
			ID: "C02", Name: "hr-private", Kind: "private", Members: []string{"UME", "UALICE"},
			Msgs: []fakeMsg{{TS: ts(1), User: "UALICE", Text: "confidential hr note"}},
		},
	}
	return f
}

func TestExcludeChannelStaysExcludedAfterRenameAndFullRepair(t *testing.T) {
	t.Parallel()
	req, check := require.New(t), assert.New(t)
	f := renameSelectionWorkspace(t)
	imp, opts := testImporter(t, f)
	opts.ExcludeChannels = []string{"hr-private"}

	// Run 1: #hr-private (C02) is excluded and its ID is remembered.
	_, err := imp.Import(t.Context(), opts)
	req.NoError(err)
	check.Equal(1, countChannelMessages(t, imp, "C01"))
	check.Equal(0, countChannelMessages(t, imp, "C02"))

	// Rename C02 without populating previous_names: remembered ID alone must keep it excluded.
	f.mu.Lock()
	f.conv("C02").Name = "people-team"
	f.conv("C01").Msgs = append(f.conv("C01").Msgs, fakeMsg{TS: tsFresh(10), User: "UALICE", Text: "after rename"})
	f.mu.Unlock()
	imp.now = func() time.Time { return time.Now().Add(time.Hour) }

	_, err = imp.Import(t.Context(), opts)
	req.NoError(err)
	check.Equal(2, countChannelMessages(t, imp, "C01"))
	check.Equal(0, countChannelMessages(t, imp, "C02"))

	// A --full repair run must preserve the remembered excluded ID.
	fullOpts := opts
	fullOpts.Full = true
	_, err = imp.Import(t.Context(), fullOpts)
	req.NoError(err)
	check.Equal(0, countChannelMessages(t, imp, "C02"))

	// Removing hr-private from exclude_channels allows archiving C02 again.
	opts.ExcludeChannels = nil
	_, err = imp.Import(t.Context(), opts)
	req.NoError(err)
	check.Equal(1, countChannelMessages(t, imp, "C02"))
}

func TestExcludeChannelMatchesPreviousNamesOnFirstSync(t *testing.T) {
	t.Parallel()
	req, check := require.New(t), assert.New(t)
	f := renameSelectionWorkspace(t)
	f.conv("C02").Name = "people-team"
	f.conv("C02").PreviousNames = []string{"hr-private"}

	imp, opts := testImporter(t, f)
	opts.ExcludeChannels = []string{"hr-private"}
	_, err := imp.Import(t.Context(), opts)
	req.NoError(err)
	check.Equal(1, countChannelMessages(t, imp, "C01"))
	check.Equal(0, countChannelMessages(t, imp, "C02"))
}

func TestIncludeChannelKeepsSyncingAfterRename(t *testing.T) {
	t.Parallel()
	req, check := require.New(t), assert.New(t)
	f := renameSelectionWorkspace(t)
	imp, opts := testImporter(t, f)
	opts.IncludeChannels = []string{"general"}

	_, err := imp.Import(t.Context(), opts)
	req.NoError(err)
	check.Equal(1, countChannelMessages(t, imp, "C01"))
	check.Equal(0, countChannelMessages(t, imp, "C02"))

	f.mu.Lock()
	f.conv("C01").Name = "announcements"
	f.conv("C01").Msgs = append(f.conv("C01").Msgs, fakeMsg{TS: tsFresh(10), User: "UALICE", Text: "renamed announcement"})
	f.mu.Unlock()
	imp.now = func() time.Time { return time.Now().Add(time.Hour) }

	_, err = imp.Import(t.Context(), opts)
	req.NoError(err)
	check.Equal(2, countChannelMessages(t, imp, "C01"))
	check.Equal(0, countChannelMessages(t, imp, "C02"))
}

func TestUnknownChannelsFailBeforeArchiving(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		include      []string
		exclude      []string
		renameBefore bool
		wantContains []string
	}{
		{
			name:         "typo in exclude_channels",
			exclude:      []string{"hr-privae"},
			wantContains: []string{"exclude_channels", `"hr-privae"`, `did you mean "hr-private"?`},
		},
		{
			name:         "typo in channels",
			include:      []string{"genral"},
			wantContains: []string{"channels", `"genral"`, `did you mean "general"?`},
		},
		{
			name:         "hash prefix suggests bare channel name",
			include:      []string{"#general"},
			wantContains: []string{`"#general"`, `did you mean "general"?`},
		},
		{
			name:         "renamed before first sync without previous_names fails closed",
			exclude:      []string{"hr-private"},
			renameBefore: true,
			wantContains: []string{"exclude_channels", `"hr-private"`},
		},
		{
			name:         "multiple unknown entries across both lists are all reported",
			include:      []string{"genral", "missing-a"},
			exclude:      []string{"hr-privae", "missing-b"},
			wantContains: []string{`"genral"`, `"missing-a"`, `"hr-privae"`, `"missing-b"`},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := renameSelectionWorkspace(t)
			if tc.renameBefore {
				f.conv("C02").Name = "people-team"
			}
			imp, opts := testImporter(t, f)
			opts.IncludeChannels = tc.include
			opts.ExcludeChannels = tc.exclude

			_, err := imp.Import(t.Context(), opts)
			require.Error(t, err)
			for _, want := range tc.wantContains {
				assert.Contains(t, err.Error(), want)
			}
			assert.Zero(t, countAllMessages(t, imp), "no messages may be archived when channel selection has unknown names")
		})
	}
}

func TestLeftExcludedChannelDoesNotBreakSyncAndStaysExcludedOnRejoin(t *testing.T) {
	t.Parallel()
	req, check := require.New(t), assert.New(t)
	f := renameSelectionWorkspace(t)
	imp, opts := testImporter(t, f)
	opts.ExcludeChannels = []string{"hr-private"}

	_, err := imp.Import(t.Context(), opts)
	req.NoError(err)
	check.Equal(0, countChannelMessages(t, imp, "C02"))

	// User leaves C02: it disappears from the listing.
	f.mu.Lock()
	saved := f.convs[1]
	f.convs = f.convs[:1]
	f.conv("C01").Msgs = append(f.conv("C01").Msgs, fakeMsg{TS: tsFresh(10), User: "UALICE", Text: "while left"})
	f.mu.Unlock()
	imp.now = func() time.Time { return time.Now().Add(time.Hour) }

	_, err = imp.Import(t.Context(), opts)
	req.NoError(err)
	check.Equal(2, countChannelMessages(t, imp, "C01"))

	// User later rejoins C02 after it was renamed: remembered ID still excludes it.
	saved.Name = "people-team"
	f.mu.Lock()
	f.convs = append(f.convs, saved)
	f.mu.Unlock()

	_, err = imp.Import(t.Context(), opts)
	req.NoError(err)
	check.Equal(0, countChannelMessages(t, imp, "C02"))
}

// All workspaces share the channel lists, so a name can belong to another one.
func TestChannelOfAnotherWorkspaceDoesNotStopSync(t *testing.T) {
	t.Parallel()
	f := renameSelectionWorkspace(t)
	imp, opts := testImporter(t, f)
	_, err := imp.store.GetOrCreateSource(sourceTypeSlack, "T02:UOTHER")
	require.NoError(t, err)
	opts.IncludeChannels = []string{"general", "elsewhere"}
	opts.ExcludeChannels = []string{"hr-private", "other-private"}

	_, err = imp.Import(t.Context(), opts)

	require.NoError(t, err)
	assert.Equal(t, 1, countChannelMessages(t, imp, "C01"))
	assert.Zero(t, countChannelMessages(t, imp, "C02"))
}
