package cmd

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/activity"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/persontiers"
	"go.kenn.io/msgvault/internal/profilecmd"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/activityrepo"
	"go.kenn.io/msgvault/internal/testutil"
)

func executePersonTiersCommandContext(ctx context.Context, runtime profilecmd.TierRuntime, args ...string) (string, string, error) {
	root := &cobra.Command{Use: "msgvault", SilenceUsage: true, SilenceErrors: true}
	person := &cobra.Command{Use: "person"}
	person.AddCommand(runtime.Tiers())
	root.AddCommand(person)
	root.SetArgs(append([]string{"person", "tiers"}, args...))
	var stdout, stderr bytes.Buffer
	root.SetOut(&stdout)
	root.SetErr(&stderr)
	err := root.ExecuteContext(ctx)
	return stdout.String(), stderr.String(), err
}

func TestPersonTiersForwardTheCommandFromTheCLI(t *testing.T) {
	require := require.New(t)
	var forwarded [][]string
	runtime := personTierRuntime()
	runtime.IsDaemonSubprocess = func() bool { return false }
	runtime.Proxy = func(command *cobra.Command, runArgs []string) error {
		forwarded = append(forwarded, runArgs)
		_, _ = fmt.Fprintln(command.OutOrStdout(), "forwarded")
		return nil
	}
	stdout, _, err := executePersonTiersCommandContext(t.Context(), runtime, "preview", "--json")
	require.NoError(err)
	assert.Equal(t, "forwarded\n", stdout)
	_, _, err = executePersonTiersCommandContext(t.Context(), runtime, "explain", "7")
	require.NoError(err)
	assert.Equal(t, [][]string{
		{"person", "tiers", "preview", "--json"},
		{"person", "tiers", "explain", "7"},
	}, forwarded)
}

// The [people.tiers] and [activity] settings come from the invocation,
// so this runs the real command on a loaded config and a seeded archive. Mail
// on three days, both ways, is tier 2 by default.
func TestPersonTiersUseTheLoadedConfig(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	markDaemonCLISubprocessForTest(t)
	home := t.TempDir()
	st := testutil.NewSQLiteTestStoreAt(t, filepath.Join(home, "msgvault.db"))
	source, err := st.GetOrCreateSource("gmail", "owner@example.com")
	require.NoError(err)
	require.NoError(st.AddAccountIdentity(source.ID, "owner@example.com", "manual"))
	conversation, err := st.EnsureConversation(t.Context(), source.ID, "tier-thread", "Tier")
	require.NoError(err)
	owner, err := st.EnsureParticipant("owner@example.com", "Owner", "example.com")
	require.NoError(err)
	friend, err := st.EnsureParticipant("friend@example.com", "Friend", "example.com")
	require.NoError(err)
	person, _, err := st.CreatePersonFromParticipant(friend)
	require.NoError(err)
	for day, from := range []int64{owner, friend, friend} {
		to := owner + friend - from
		id, err := st.UpsertMessage(&store.Message{
			ConversationID: conversation, SourceID: source.ID, MessageType: "email",
			SourceMessageID: fmt.Sprintf("tier-%d", day),
			SentAt:          sql.NullTime{Time: time.Now().UTC().AddDate(0, 0, -day-1), Valid: true},
			SenderID:        sql.NullInt64{Int64: from, Valid: true},
		})
		require.NoError(err)
		require.NoError(st.ReplaceMessageRecipients(id, "from", []int64{from}, []string{""}))
		require.NoError(st.ReplaceMessageRecipients(id, "to", []int64{to}, []string{""}))
	}
	projector, err := activity.NewProjector(activityrepo.New(st), activity.Options{Timezone: "UTC", BatchSize: 100, MaxDirectCounterparts: 25})
	require.NoError(err)
	_, err = projector.RunOnce(t.Context())
	require.NoError(err)
	require.NoError(st.Close())
	preview := func(toml string) (store.PersonTierPreview, string) {
		path := filepath.Join(t.TempDir(), "config.toml")
		require.NoError(os.WriteFile(path, []byte(toml), 0o600))
		cfg, err := config.Load(path, home)
		require.NoError(err)
		ctx := testInvocationContext(t.Context(), cfg, invocationOptions{})
		stdout, stderr, err := executePersonTiersCommandContext(ctx, personTierRuntime(), "preview", "--json")
		require.NoError(err)
		var out store.PersonTierPreview
		require.NoError(json.Unmarshal([]byte(stdout), &out))
		return out, stderr
	}
	listed, _ := preview("")
	require.Len(listed.People, 1)
	assert.Equal(person.ID, listed.People[0].PersonID)
	assert.Equal(2, listed.People[0].Tier)
	raised, _ := preview("[people.tiers.tier2]\nmin_active_days_long = 4\n")
	assert.Empty(raised.People, "a raised threshold from [people.tiers] drops the person")
	_, warning := preview("[activity]\ntimezone = \"America/New_York\"\n")
	assert.Contains(warning, "settings_changed")

	// The daemon's CLI children load leniently, so a misspelled threshold must
	// stop the preview instead of falling back to the default.
	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(os.WriteFile(path, []byte("[people.tiers.tier2]\nmin_active_days_lng = 4\n"), 0o600))
	snapshot, err := config.ReadConfigFile(path)
	require.NoError(err)
	lenient, err := config.LoadClientConfigFile(snapshot, home)
	require.NoError(err)
	ctx := testInvocationContext(t.Context(), lenient, invocationOptions{})
	_, _, err = executePersonTiersCommandContext(ctx, personTierRuntime(), "preview", "--json")
	require.ErrorIs(err, persontiers.ErrInvalidConfig)
	assert.ErrorContains(err, "min_active_days_lng")
}
