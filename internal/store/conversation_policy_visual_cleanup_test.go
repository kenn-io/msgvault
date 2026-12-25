package store_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestRevokeIneligibleVisualTokensJudgesEachTokenInAPage(t *testing.T) {
	require := require.New(t)
	f := storetest.New(t)
	ctx := t.Context()
	generation := createVisualGeneration(t, f)
	prepare := func(sourceMessageID string) (store.VisualWorkClaim, string) {
		owner, attachmentID, fence := createVisualOwner(t, f, sourceMessageID)
		claim := claimVisualOwner(t, f, generation.ID, owner, "revision", fence)
		token, err := f.Store.PrepareVisualPublication(ctx, store.PreparedVisualPublication{
			Claim: claim, RepresentativeAttachmentID: attachmentID,
			Role: store.AttachmentRoleStandalone, RoleSource: store.AttachmentRoleSourceImporterSemantics,
		})
		require.NoError(err)
		return claim, token
	}
	publishedClaim, published := prepare("published")
	require.NoError(f.Store.CommitVisualPublication(ctx, publishedClaim, published))
	_, pending := prepare("pending")
	unclaimed, abandoned := prepare("abandoned")
	_, err := f.Store.DB().ExecContext(ctx, f.Store.Rebind(`DELETE FROM visual_work_claims WHERE message_id = ?`), unclaimed.Owner.MessageID)
	require.NoError(err)
	f.ConvID, err = f.Store.EnsureConversation(ctx, f.Source.ID, "cold-thread", "Cold")
	require.NoError(err)
	coldClaim, cold := prepare("cold")
	require.NoError(f.Store.CommitVisualPublication(ctx, coldClaim, cold))
	require.NoError(f.Store.SetConversationPolicyOverride(ctx, f.Source.ID, "cold-thread", conversationpolicy.Cold))

	page, err := f.Store.RevokeIneligibleVisualTokens(ctx, nil, store.VisualPolicyCleanupCursor{})
	require.NoError(err)
	assert.Equal(t, []store.VisualPolicyToken{
		{GenerationID: generation.ID, Token: abandoned},
		{GenerationID: generation.ID, Token: cold},
	}, page.Tokens)

	current, err := f.Store.VisualPolicyTokensCurrent(ctx, nil, []store.VisualPolicyToken{
		{Token: published}, {Token: pending}, {Token: abandoned}, {Token: cold}, {Token: "unknown"},
	})
	require.NoError(err)
	assert.Equal(t, map[string]bool{published: true, pending: true}, current)
}
