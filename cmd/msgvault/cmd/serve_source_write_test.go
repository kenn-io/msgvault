package cmd

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/gmail"
	imaplib "go.kenn.io/msgvault/internal/imap"
	"go.kenn.io/msgvault/internal/store"
)

// Every draft change waits for nothing: while a sync owns the source, it is
// refused before the provider is contacted and the draft stays as it was.
func TestDraftWritesRefuseWhileSourceSyncs(t *testing.T) {
	refused := func(t *testing.T, st *store.Store, sourceID int64, adapter *storeAPIAdapter, args ...string) {
		t.Helper()
		execution, err := st.AcquireSyncExecutionContext(t.Context(), sourceID)
		require.NoError(t, err)
		var events []api.CLIRunEvent
		err = adapter.RunDraft(t.Context(), testDraftRequest(t, append(args, "--json")), nil, func(event api.CLIRunEvent) error {
			events = append(events, event)
			return nil
		})
		require.EqualError(t, err, "sync_active")
		require.ErrorIs(t, err, store.ErrSyncAlreadyActive)
		assert.Empty(t, events)
		require.NoError(t, execution.Release())
	}

	t.Run("imap", func(t *testing.T) {
		f, _ := newDraftRecoveryFixture(t)
		f.adapter.draftClientFactory = func(context.Context, *store.Source) (*imaplib.Client, error) {
			return nil, errors.New("a refused change must not connect")
		}
		refused(t, f.store, f.source.ID, f.adapter, api.DraftEdit, f.draft.DraftID, "--revision", "1", "--body", "new")
		refused(t, f.store, f.source.ID, f.adapter, api.DraftDelete, f.draft.DraftID, "--revision", "1")
		_, err := f.store.ClaimIMAPDraftContext(t.Context(), f.draft.DraftID, 1, store.IMAPDraftOperationDelete, nil)
		require.NoError(t, err)
		refused(t, f.store, f.source.ID, f.adapter, api.DraftRecover, f.draft.DraftID, "--revision", "1")
	})
	t.Run("gmail", func(t *testing.T) {
		f := newGmailDraftTestFixture(t)
		draft := f.seedDraft(t)
		f.adapter.gmailDraftClientFactory = func(context.Context, *store.Source) (gmail.DraftAPI, error) {
			return nil, errors.New("a refused change must not connect")
		}
		refused(t, f.store, f.source.ID, f.adapter, api.DraftCompose, "--account", f.source.Identifier, "--to", "a@example.test", "--body", "new")
		refused(t, f.store, f.source.ID, f.adapter, api.DraftEdit, draft.DraftID, "--revision", "1", "--body", "new")
		refused(t, f.store, f.source.ID, f.adapter, api.DraftDelete, draft.DraftID, "--revision", "1")
		_, err := f.store.ClaimGmailDraftContext(t.Context(), draft.DraftID, 1, store.GmailDraftOperationDelete, nil)
		require.NoError(t, err)
		require.NoError(t, f.store.RecordGmailDraftOutcomeContext(t.Context(), draft.DraftID, 1, gmailDraftDeleteOutcome, ""))
		refused(t, f.store, f.source.ID, f.adapter, api.DraftDelete, draft.DraftID, "--revision", "1")
	})
	t.Run("beeper", func(t *testing.T) {
		f := newBeeperDraftFixture(t)
		created, err := f.run(t, nil, api.DraftCompose, "--account", f.source.Identifier, "--to", beeperDraftTestChat, "--body", "first")
		require.NoError(t, err)
		refused(t, f.store, f.source.ID, f.adapter, api.DraftEdit, created.DraftID, "--revision", "1", "--body", "second")
		refused(t, f.store, f.source.ID, f.adapter, api.DraftDelete, created.DraftID, "--revision", "1")
		read, err := f.run(t, nil, api.DraftGet, created.DraftID)
		require.NoError(t, err)
		require.NotNil(t, read.Content)
		assert.Equal(t, "<p>first</p>", *read.Content)
	})
}
