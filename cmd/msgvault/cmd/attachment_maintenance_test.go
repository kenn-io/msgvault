package cmd

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/scheduler/attachmentjobs"
	"go.kenn.io/msgvault/internal/testutil/packfixture"
)

func TestRegisterScheduledBeeperJobDefersPackToPackJob(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := packfixture.New(t, attachmentjobs.New, true)
	sched := scheduler.New(func(context.Context, string) error { return nil }).WithLogger(f.Logger)
	t.Cleanup(func() {
		ctx := sched.Stop()
		<-ctx.Done()
	})
	var hash string

	require.NoError(registerScheduledBeeperJob(sched, "*/30 * * * *", f.Maintenance,
		func(context.Context) error {
			hash = f.IngestLoose(t.Context(), []byte("scheduled beeper payload"))
			return nil
		}))
	require.NoError(attachmentjobs.RegisterPack(sched, f.Maintenance))
	require.True(sched.IsJobScheduled("beeper"))
	require.True(sched.IsJobScheduled("attachment-pack"))

	require.NoError(sched.TriggerJob("beeper"))
	assert.Nil(f.PackedEntry(hash), "Beeper sync leaves packing to the pack job")
	require.NoError(sched.TriggerJob("attachment-pack"))
	assert.NotNil(f.PackedEntry(hash))
}

func TestAttachmentProducingCommandExactAllowlist(t *testing.T) {
	allowlisted := []string{
		"backfill-beeper-media",
		"backfill-discord-media",
		"backfill-slack-media",
		"backfill-teams-media",
		"import",
		"import-maildir",
		"import-eml",
		"import-emlx",
		"import-gvoice",
		"import-imazing-csv",
		"import-imessage",
		importMboxCommand,
		"import-messages",
		"import-messenger",
		"import-pst",
		"import-signal",
		"import-slackdump",
		"import-synctech-sms",
		"import-telegram",
		"import-x",
		"import-whatsapp",
		"sync-beeper",
		"sync-chatwoot",
		"sync-discord",
		"sync-matrix",
		"sync-slack",
		"sync-synctech-sms",
		"sync-teams",
		"sync-telegram",
		"sync-twilio",
		"sync-bland",
	}
	for _, command := range allowlisted {
		t.Run("allows "+command, func(t *testing.T) {
			assert.True(t, attachmentProducingCommand([]string{command, "--example"}))
		})
	}

	for _, command := range []string{
		"pack-attachments",
		"sync-calendar",
		"add-account",
		"remove-account",
		"build-cache",
		"unrelated-command",
	} {
		t.Run("rejects "+command, func(t *testing.T) {
			assert.False(t, attachmentProducingCommand([]string{command}))
		})
	}
	assert.False(t, attachmentProducingCommand(nil))
}
