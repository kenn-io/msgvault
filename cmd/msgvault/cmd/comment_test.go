package cmd

import (
	"bytes"
	"os"
	"strconv"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/meta"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

// commentCommandFixture syncs comment 100_201 from the Facebook fixture and
// returns a runner for comment commands as the daemon runs them.
func commentCommandFixture(t *testing.T) (*config.Config, *store.Store, int64, func(*cobra.Command, ...string) (string, error)) {
	t.Helper()
	t.Setenv(daemonCLISubprocessEnv, strconv.Itoa(os.Getppid()))
	t.Setenv("EXAMPLE_FACEBOOK_PAGE_TOKEN", "synthetic-page-token")
	facebookHTTPFixture(t, false)
	cfg := lifecycleTestConfig(t.TempDir())
	cfg.Data.DataDir = t.TempDir()
	cfg.FacebookComments = []config.FacebookCommentsSource{facebookProfile()}
	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	source, err := registerFacebookCommentsProfile(t.Context(), st, cfg.FacebookComments[0])
	require.NoError(t, err)
	// The fixture denies ad posts; the comment on the organic post is archived.
	_, _ = testChatRunner(t, st).ImportFacebookComments(t.Context(), cfg.FacebookComments[0], meta.ImportOptions{})
	ids, err := st.MessageExistsBatch(source.ID, []string{"100_201"})
	require.NoError(t, err)
	require.NotZero(t, ids["100_201"])
	run := func(cmd *cobra.Command, args ...string) (string, error) {
		var output bytes.Buffer
		cmd.SetOut(&output)
		cmd.SetErr(&output)
		cmd.SetArgs(args)
		cmd.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{}))
		err := cmd.Execute()
		return output.String(), err
	}
	return cfg, st, ids["100_201"], run
}

func TestCommentModerateOptInAndConfirmation(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	cfg, st, messageID, runCommand := commentCommandFixture(t)
	id := strconv.FormatInt(messageID, 10)
	run := func(args ...string) (string, error) { return runCommand(newCommentModerateCmd(), args...) }
	hidden := func() bool {
		target, err := meta.ResolveCommentTarget(t.Context(), st, messageID)
		require.NoError(err)
		return target.Hidden
	}

	_, err := run(id, "--hide")
	var refused interface {
		error
		ExitCode() int
		Hint() string
	}
	require.ErrorAs(err, &refused)
	assert.Equal(5, refused.ExitCode())
	assert.Equal(`add "hide" to actions in that profile`, refused.Hint())
	assert.False(hidden(), "a profile without actions never changes the comment")

	cfg.FacebookComments[0].Actions = []string{"hide"}
	_, err = run(id, "--unhide=false")
	require.ErrorContains(err, "choose one of")
	assert.False(hidden(), "a false action flag does not fall back to hide")
	output, err := run(id, "--hide", "--dry-run")
	require.NoError(err)
	assert.Equal("Would hide Facebook comment 100_201 by Example Customer (message "+id+"): Example comment\n", output)
	assert.False(hidden(), "a dry run does not call Meta")

	output, err = run(id, "--unhide")
	require.NoError(err, "the hide opt-in also allows unhide")
	assert.Equal("Unhid Facebook comment 100_201 by Example Customer (message "+id+")\n", output)
	output, err = run(id, "--hide")
	require.NoError(err)
	assert.Equal("Hid Facebook comment 100_201 by Example Customer (message "+id+")\n", output)
	assert.True(hidden())

	_, err = run(id, "--delete", "--yes")
	require.ErrorAs(err, &refused, "hide does not opt in to delete")
	cfg.FacebookComments[0].Actions = []string{"hide", "delete"}
	_, err = run(id, "--delete")
	require.ErrorContains(err, "--yes")
	assert.True(hidden(), "delete without --yes leaves the comment alone")
	_, err = run(id, "--delete", "--yes")
	require.NoError(err)
	_, err = meta.ResolveCommentTarget(t.Context(), st, messageID)
	require.ErrorIs(err, store.ErrMessageNotFound)
}

func TestCommentReplyPreviewRespectsAccountRule(t *testing.T) {
	cfg, st, messageID, run := commentCommandFixture(t)
	cfg.FacebookComments[0].Actions = []string{"reply"}
	target, err := meta.ResolveCommentTarget(t.Context(), st, messageID)
	require.NoError(t, err)
	for i, policy := range []store.DeliveryPolicy{store.DeliveryOff, store.DeliveryDraftOnly} {
		_, err = st.SetDeliveryPolicyContext(t.Context(), store.DeliveryPolicyWrite{SourceID: target.SourceID, ExpectedRevision: int64(i + 1), Policy: policy, Actor: "owner", Reason: "pause"})
		require.NoError(t, err)
		out, err := run(newCommentReplyCmd(), strconv.FormatInt(messageID, 10), "--body", "Thanks", "--dry-run")
		require.ErrorContains(t, err, "set send_allowed or remove the account rule")
		assert.NotContains(t, out, "Would reply")
	}
}
