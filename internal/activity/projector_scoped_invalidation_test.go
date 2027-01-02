package activity

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/activityrecord"
	"go.kenn.io/msgvault/internal/store/activityrepo"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

type recordingSourceProjectorStore struct {
	projectorStore

	projectedMessageIDs []int64
	recomputedPersons   []int64
}

func (r *recordingSourceProjectorStore) ProjectActivityBatchContext(
	ctx context.Context,
	items []activityrepo.Projection,
) (activityrepo.ProjectionResult, error) {
	for _, item := range items {
		r.projectedMessageIDs = append(r.projectedMessageIDs, item.Token.MessageID)
	}
	return r.projectorStore.ProjectActivityBatchContext(ctx, items)
}

func (r *recordingSourceProjectorStore) RecomputeContactStateContext(
	ctx context.Context,
	personIDs []int64,
	revisions activityrecord.Revisions,
) error {
	r.recomputedPersons = append(r.recomputedPersons, personIDs...)
	return r.projectorStore.RecomputeContactStateContext(ctx, personIDs, revisions)
}

func TestAccountIdentityChangeReprojectsOnlyAffectedSource(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	ctx := t.Context()

	f := storetest.New(t)
	imapSource, err := f.Store.GetOrCreateSource("imap", "imap-owner@example.com")
	require.NoError(err)
	chatSource, err := f.Store.GetOrCreateSource("chat", "chat-owner@example.com")
	require.NoError(err)
	require.NoError(f.Store.AddAccountIdentityContext(ctx, chatSource.ID, "chat-owner@example.com", "manual"))

	imapAlias := f.EnsureParticipant("imap-alias@example.com", "IMAP Alias", "example.com")
	imapCounterpart := f.EnsureParticipant("imap-friend@example.com", "IMAP Friend", "example.com")
	imapPerson, created, err := f.Store.CreatePersonFromParticipant(imapCounterpart)
	require.NoError(err)
	require.True(created)

	chatOwner := f.EnsureParticipant("chat-owner@example.com", "Chat Owner", "example.com")
	chatCounterpart := f.EnsureParticipant("chat-friend@example.com", "Chat Friend", "example.com")
	chatPerson, created, err := f.Store.CreatePersonFromParticipant(chatCounterpart)
	require.NoError(err)
	require.True(created)

	imapConv, err := f.Store.EnsureConversationWithType(imapSource.ID, "imap-thread", "email_thread", "IMAP Thread")
	require.NoError(err)
	chatConv, err := f.Store.EnsureConversationWithType(chatSource.ID, "chat-dm", "direct_chat", "Chat DM")
	require.NoError(err)

	baseTime := time.Date(2026, 7, 15, 10, 0, 0, 0, time.UTC)
	imapMsg := f.NewMessage().
		WithSourceMessageID("imap-older-1").
		WithSentAt(baseTime).
		Build()
	imapMsg.SourceID = imapSource.ID
	imapMsg.ConversationID = imapConv
	imapMsgID, err := f.Store.UpsertMessage(imapMsg)
	require.NoError(err)
	require.NoError(f.Store.ReplaceMessageRecipients(imapMsgID, "from", []int64{imapAlias}, []string{"IMAP Alias"}))
	require.NoError(f.Store.ReplaceMessageRecipients(imapMsgID, "to", []int64{imapCounterpart}, []string{"IMAP Friend"}))

	chatMsgIDs := make([]int64, 0, 4)
	for i := range 4 {
		chatMsg := f.NewMessage().
			WithSourceMessageID(fmt.Sprintf("chat-msg-%d", i)).
			WithSentAt(baseTime.Add(time.Duration(i+1) * time.Hour)).
			Build()
		chatMsg.SourceID = chatSource.ID
		chatMsg.ConversationID = chatConv
		id, upsertErr := f.Store.UpsertMessage(chatMsg)
		require.NoError(upsertErr)
		require.NoError(f.Store.ReplaceMessageRecipients(id, "from", []int64{chatOwner}, []string{"Chat Owner"}))
		require.NoError(f.Store.ReplaceMessageRecipients(id, "to", []int64{chatCounterpart}, []string{"Chat Friend"}))
		chatMsgIDs = append(chatMsgIDs, id)
	}

	initial, err := NewProjector(activityrepo.New(f.Store), Options{Timezone: "UTC", BatchSize: 10})
	require.NoError(err)
	_, err = initial.RunOnce(ctx)
	require.NoError(err)

	var imapDir string
	require.NoError(f.Store.DB().QueryRowContext(ctx, f.Store.Rebind(
		`SELECT direction FROM activity_events WHERE message_id = ?`), imapMsgID).Scan(&imapDir))
	assert.Equal("observed", imapDir)

	var chatAccountRevBefore int64
	require.NoError(f.Store.DB().QueryRowContext(ctx, f.Store.Rebind(
		`SELECT projected_account_identity_revision FROM activity_events WHERE message_id = ?`),
		chatMsgIDs[0]).Scan(&chatAccountRevBefore))

	// Confirming an identity on imapSource must reproject imapSource's older
	// event without scanning or reprojecting chatSource's unrelated events.
	require.NoError(f.Store.AddAccountIdentityContext(ctx, imapSource.ID, "imap-alias@example.com", "manual"))

	rec := &recordingSourceProjectorStore{projectorStore: activityrepo.New(f.Store)}
	projector, err := NewProjector(rec, Options{Timezone: "UTC", BatchSize: 10})
	require.NoError(err)
	_, err = projector.RunOnce(ctx)
	require.NoError(err)

	assert.Equal([]int64{imapMsgID}, rec.projectedMessageIDs,
		"only the affected source's events should be reprojected")
	assert.NotContains(rec.recomputedPersons, chatPerson.ID,
		"unrelated source contacts should not be recomputed")

	require.NoError(f.Store.DB().QueryRowContext(ctx, f.Store.Rebind(
		`SELECT direction FROM activity_events WHERE message_id = ?`), imapMsgID).Scan(&imapDir))
	assert.Equal("outbound", imapDir)

	var chatAccountRevAfter int64
	require.NoError(f.Store.DB().QueryRowContext(ctx, f.Store.Rebind(
		`SELECT projected_account_identity_revision FROM activity_events WHERE message_id = ?`),
		chatMsgIDs[0]).Scan(&chatAccountRevAfter))
	assert.Equal(chatAccountRevBefore, chatAccountRevAfter,
		"unrelated source's activity_events stamp should remain untouched")

	imapState, err := f.Store.ContactStateContext(ctx, imapPerson.ID, baseTime.Add(24*time.Hour))
	require.NoError(err)
	assert.False(imapState.Stale)
	assert.Equal(int64(1), imapState.InteractionCount)

	chatState, err := f.Store.ContactStateContext(ctx, chatPerson.ID, baseTime.Add(24*time.Hour))
	require.NoError(err)
	assert.False(chatState.Stale)
	assert.Equal(int64(len(chatMsgIDs)), chatState.InteractionCount)

	// Removing that account identity on imapSource must also stay scoped to imapSource.
	removed, err := f.Store.RemoveAccountIdentityContext(ctx, imapSource.ID, "imap-alias@example.com")
	require.NoError(err)
	require.Equal(int64(1), removed)

	recRemove := &recordingSourceProjectorStore{projectorStore: activityrepo.New(f.Store)}
	projectorRemove, err := NewProjector(recRemove, Options{Timezone: "UTC", BatchSize: 10})
	require.NoError(err)
	_, err = projectorRemove.RunOnce(ctx)
	require.NoError(err)

	assert.Equal([]int64{imapMsgID}, recRemove.projectedMessageIDs)
	assert.NotContains(recRemove.recomputedPersons, chatPerson.ID)
	require.NoError(f.Store.DB().QueryRowContext(ctx, f.Store.Rebind(
		`SELECT direction FROM activity_events WHERE message_id = ?`), imapMsgID).Scan(&imapDir))
	assert.Equal("observed", imapDir)

	// Batch identity confirmation on imapSource also stays scoped to imapSource.
	_, err = f.Store.AddAccountIdentitiesBatchContext(ctx, imapSource.ID, []store.IdentityConfirmation{
		{Identifier: "imap-alias@example.com", Signals: []string{"sent_header"}},
	})
	require.NoError(err)

	recBatch := &recordingSourceProjectorStore{projectorStore: activityrepo.New(f.Store)}
	projectorBatch, err := NewProjector(recBatch, Options{Timezone: "UTC", BatchSize: 10})
	require.NoError(err)
	_, err = projectorBatch.RunOnce(ctx)
	require.NoError(err)

	assert.Equal([]int64{imapMsgID}, recBatch.projectedMessageIDs)
	assert.NotContains(recBatch.recomputedPersons, chatPerson.ID)
	require.NoError(f.Store.DB().QueryRowContext(ctx, f.Store.Rebind(
		`SELECT direction FROM activity_events WHERE message_id = ?`), imapMsgID).Scan(&imapDir))
	assert.Equal("outbound", imapDir)

	// Updating imapSource's identifier also stays scoped to imapSource.
	require.NoError(f.Store.UpdateSourceIdentifier(ctx, imapSource.ID, "imap-renamed@example.com"))

	recRename := &recordingSourceProjectorStore{projectorStore: activityrepo.New(f.Store)}
	projectorRename, err := NewProjector(recRename, Options{Timezone: "UTC", BatchSize: 10})
	require.NoError(err)
	_, err = projectorRename.RunOnce(ctx)
	require.NoError(err)

	assert.Equal([]int64{imapMsgID}, recRename.projectedMessageIDs)
	assert.NotContains(recRename.recomputedPersons, chatPerson.ID)
}
