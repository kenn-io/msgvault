package cmd

import (
	"context"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/cliarchive"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
)

func TestDaemonCLIPolicyMutationFencesVectorPublication(t *testing.T) {
	requirements := require.New(t)

	dir := t.TempDir()
	path := filepath.Join(dir, "archive.db")
	s, err := store.OpenForTest(t.Context(), path)
	requirements.NoError(err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	requirements.NoError(s.InitSchemaContext(t.Context()))
	src, err := s.GetOrCreateSource("beeper", "account")
	requirements.NoError(err)
	_, err = s.EnsureConversation(t.Context(), src.ID, "room", "Room")
	requirements.NoError(err)
	owner, err := cliarchive.TryAcquireWriteOwnerLock(dir)
	requirements.NoError(err)
	defer func() { require.NoError(t, owner.Close()) }()
	r, err := s.AcquireSQLiteConversationPolicyFence(t.Context(), store.ConversationPolicyShared)
	requirements.NoError(err)
	defer r()
	adapter := &storeAPIAdapter{store: s, config: lifecycleTestConfig(dir)}
	req := api.CLIRunRequest{Args: []string{"policy", "set", strconv.FormatInt(src.ID, 10), "room", "full"}}
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond) //nolint:kennlint // deadlinetest: the shared publication fence prevents this mutation
	defer cancel()
	var output string
	err = adapter.RunCLICommand(ctx, req, func(event api.CLIRunEvent) error {
		output += event.Data
		return nil
	})
	requirements.EqualError(err, cliSubprocessExitSentinel)
	requirements.Contains(output, context.DeadlineExceeded.Error())
	requirements.Contains(output, "acquire conversation policy fence")
	r()
	requirements.NoError(adapter.RunCLICommand(t.Context(), req, nil))
	rows, err := s.ListConversationPolicies(t.Context())
	requirements.NoError(err)
	requirements.Len(rows, 1)
	assert.Equal(t, conversationpolicy.Full, rows[0].EffectiveTier)
}
