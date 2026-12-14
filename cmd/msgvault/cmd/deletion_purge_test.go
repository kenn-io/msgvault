package cmd

import (
	"bytes"
	"encoding/json/v2"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
)

func TestDeletionPurgeCanonicalGrammarRegistration(t *testing.T) {
	if helpTestSubprocess(t) {
		return
	}
	assert := assert.New(t)
	require := require.New(t)

	ensureCommandGrammar(rootCmd)
	ensureHelpLayout(rootCmd)
	ensureSilenceUsageWrapped(rootCmd)

	cmd, rest, err := rootCmd.Find([]string{"deletion", "purge"})
	require.NoError(err)
	assert.Empty(rest)
	assert.Equal("msgvault deletion purge", cmd.CommandPath())
	assert.False(cmd.Hidden)
}

func TestDeletionPurgeValidationErrors(t *testing.T) {
	cases := []struct {
		name     string
		args     []string
		wantExit int
		wantErr  string
	}{
		{
			name:     "no selector",
			args:     nil,
			wantExit: 2,
			wantErr:  "specify at least one --label or --ids",
		},
		{
			name:     "bare source-id points to account remove",
			args:     []string{"--source-id", "2"},
			wantExit: 2,
			wantErr:  "specify --label with --source-id or --account",
		},
		{
			name:     "bare account points to account remove",
			args:     []string{"--account", "old@example.com"},
			wantExit: 2,
			wantErr:  "specify --label with --source-id or --account",
		},
		{
			name:     "ids with label rejected",
			args:     []string{"--ids", "1,2", "--label", "IPCamera"},
			wantExit: 2,
			wantErr:  "--ids cannot be combined",
		},
		{
			name:     "json without dry-run or yes rejected",
			args:     []string{"--label", "IPCamera", "--json"},
			wantExit: 2,
			wantErr:  "--json requires --dry-run or --yes",
		},
		{
			name:     "non-positive source-id rejected",
			args:     []string{"--source-id", "0", "--label", "IPCamera"},
			wantExit: 3,
			wantErr:  "--source-id must be positive",
		},
		{
			name:     "invalid ids rejected",
			args:     []string{"--ids", "not-a-number"},
			wantExit: 3,
			wantErr:  "must be a positive integer",
		},
		{
			name:     "blank label rejected",
			args:     []string{"--label", "   "},
			wantExit: 3,
			wantErr:  "must not be empty",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := newDeletionPurgeCommand()
			cmd.SetContext(t.Context())
			cmd.SetArgs(tc.args)
			cmd.SetOut(&bytes.Buffer{})
			cmd.SetErr(&bytes.Buffer{})
			err := cmd.Execute()
			require.Error(t, err)
			require.ErrorContains(t, err, tc.wantErr)
			assert.Equal(t, tc.wantExit, ExitCode(err))
		})
	}
}

func TestDeletionPurgeEndToEndOverDaemonHTTP(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	homeDir := t.TempDir()
	cfg := config.NewDefaultConfig()
	cfg.HomeDir = homeDir
	cfg.Data.DataDir = homeDir

	st, err := store.Open(cfg.DatabaseDSN())
	require.NoError(err)
	t.Cleanup(func() { _ = st.Close() })
	require.NoError(st.InitSchema())

	// Seed an offline mbox source and a live synced gmail source.
	mboxSrc, err := st.GetOrCreateSource("mbox", "old@example.com")
	require.NoError(err)
	mboxConv, err := st.EnsureConversation(t.Context(), mboxSrc.ID, "mbox-conv", "Camera")
	require.NoError(err)

	gmailSrc, err := st.GetOrCreateSource("gmail", "live@example.com")
	require.NoError(err)
	gmailConv, err := st.EnsureConversation(t.Context(), gmailSrc.ID, "gmail-conv", "Camera")
	require.NoError(err)

	mboxCam1, err := st.UpsertMessage(&store.Message{
		SourceID:        mboxSrc.ID,
		ConversationID:  mboxConv,
		SourceMessageID: "mbox-cam-1",
		MessageType:     "email",
		SizeEstimate:    100_000,
	})
	require.NoError(err)
	mboxCam2, err := st.UpsertMessage(&store.Message{
		SourceID:        mboxSrc.ID,
		ConversationID:  mboxConv,
		SourceMessageID: "mbox-cam-2",
		MessageType:     "email",
		SizeEstimate:    50_000,
	})
	require.NoError(err)
	mboxKeep, err := st.UpsertMessage(&store.Message{
		SourceID:        mboxSrc.ID,
		ConversationID:  mboxConv,
		SourceMessageID: "mbox-keep",
		MessageType:     "email",
		SizeEstimate:    10_000,
	})
	require.NoError(err)
	gmailCam, err := st.UpsertMessage(&store.Message{
		SourceID:        gmailSrc.ID,
		ConversationID:  gmailConv,
		SourceMessageID: "gmail-cam-1",
		MessageType:     "email",
		SizeEstimate:    25_000,
	})
	require.NoError(err)

	mboxLabel, err := st.EnsureLabel(t.Context(), mboxSrc.ID, "IPCamera", "IPCamera", "user")
	require.NoError(err)
	require.NoError(st.ReplaceMessageLabels(mboxCam1, []int64{mboxLabel}))
	require.NoError(st.ReplaceMessageLabels(mboxCam2, []int64{mboxLabel}))

	gmailLabel, err := st.EnsureLabel(t.Context(), gmailSrc.ID, "IPCamera", "IPCamera", "user")
	require.NoError(err)
	require.NoError(st.ReplaceMessageLabels(gmailCam, []int64{gmailLabel}))

	// Seed one exclusive loose attachment blob on mboxCam1 and one shared blob
	// between mboxCam2 and mboxKeep.
	exclusiveHash := strings.Repeat("1a", 32)
	sharedHash := strings.Repeat("2b", 32)
	exclusiveBlob := seedGCLooseBlob(t, cfg, mboxCam1, exclusiveHash)
	sharedBlob := seedGCLooseBlob(t, cfg, mboxCam2, sharedHash)
	seedGCAttachmentRow(t, cfg, mboxKeep, sharedHash)

	adapter := &storeAPIAdapter{
		store:  st,
		config: cfg,
		logger: slog.New(slog.DiscardHandler),
	}
	srv := api.NewServerWithOptions(api.ServerOptions{
		Config: cfg,
		Store:  adapter,
		Logger: slog.New(slog.DiscardHandler),
	})
	httpSrv := httptest.NewServer(srv.Router())
	// Registered after st.Close() so the HTTP server drains before the DB closes.
	t.Cleanup(httpSrv.Close)

	testCtx := configureRemoteDaemonForTest(t, httpSrv.URL)

	runCmd := func(stdin string, args ...string) (string, error) {
		var stdout, stderr bytes.Buffer
		cmd := newDeletionPurgeCommand()
		cmd.SetContext(testCtx)
		cmd.SetArgs(args)
		cmd.SetIn(strings.NewReader(stdin))
		cmd.SetOut(&stdout)
		cmd.SetErr(&stderr)
		err := cmd.Execute()
		return stdout.String(), err
	}

	// 1. Dry-run JSON across both sources reports synced_active_count and deletes nothing.
	stdout, err := runCmd("", "--label", "IPCamera", "--dry-run", "--json")
	require.NoError(err)
	var dryOut deletionPurgeJSONOutput
	require.NoError(json.Unmarshal([]byte(stdout), &dryOut))
	assert.True(dryOut.DryRun)
	assert.True(dryOut.RequiresIncludeSynced)
	require.NotNil(dryOut.Plan)
	assert.Equal(int64(3), dryOut.Plan.Total)
	assert.Equal(int64(1), dryOut.Plan.SyncedActiveCount)
	assert.Len(dryOut.Plan.Sources, 2)
	assert.Nil(dryOut.Result)
	assert.True(gcMessageExists(t, cfg.DatabaseDSN(), mboxCam1))

	// 2. Executing without --include-synced refuses when a live synced source matches.
	_, err = runCmd("", "--label", "IPCamera", "--yes")
	require.Error(err)
	assert.Equal(6, ExitCode(err))
	require.ErrorContains(err, "synced source")
	assert.True(gcMessageExists(t, cfg.DatabaseDSN(), mboxCam1))
	assert.True(gcMessageExists(t, cfg.DatabaseDSN(), gmailCam))

	// 3. Declining interactive confirmation prints the plan and aborts without writes.
	stdout, err = runCmd("n\n", "--source-id", strconv.FormatInt(mboxSrc.ID, 10), "--label", "IPCamera")
	require.NoError(err)
	assert.Contains(stdout, "Messages to purge locally: 2")
	assert.Contains(stdout, "mbox:old@example.com")
	assert.Contains(stdout, "Aborted.")
	assert.True(gcMessageExists(t, cfg.DatabaseDSN(), mboxCam1))

	// 4. Confirming purges the mbox IPCamera messages, writes a backup, vacuums, and sweeps exclusive blobs.
	stdout, err = runCmd("y\n", "--source-id", strconv.FormatInt(mboxSrc.ID, 10), "--label", "IPCamera")
	require.NoError(err)
	assert.Contains(stdout, "Backed up database to")
	assert.Contains(stdout, "Deleted 2 message(s) from the local archive.")
	assert.Contains(stdout, "SQLite archive compacted.")
	assert.Contains(stdout, "Removed 1 unreferenced loose attachment blob(s).")
	assert.Contains(stdout, "msgvault cache build --full-rebuild")

	assert.False(gcMessageExists(t, cfg.DatabaseDSN(), mboxCam1))
	assert.False(gcMessageExists(t, cfg.DatabaseDSN(), mboxCam2))
	assert.True(gcMessageExists(t, cfg.DatabaseDSN(), mboxKeep))
	assert.True(gcMessageExists(t, cfg.DatabaseDSN(), gmailCam))
	assert.NoFileExists(exclusiveBlob)
	assert.FileExists(sharedBlob)

	backups, err := filepath.Glob(cfg.DatabaseDSN() + ".purge-backup-*")
	require.NoError(err)
	require.Len(backups, 1)
	assert.True(gcMessageExists(t, backups[0], mboxCam1), "backup must contain purged message")

	// 5. Purging the live gmail source with --include-synced --yes --no-backup --json succeeds.
	stdout, err = runCmd("", "--account", "live@example.com", "--label", "IPCamera", "--include-synced", "--yes", "--no-backup", "--json")
	require.NoError(err)
	var execOut deletionPurgeJSONOutput
	require.NoError(json.Unmarshal([]byte(stdout), &execOut))
	assert.False(execOut.DryRun)
	require.NotNil(execOut.Result)
	assert.Equal(int64(1), execOut.Result.Deleted)
	assert.True(execOut.Result.Vacuumed)
	assert.Empty(execOut.Result.BackupPath)
	assert.False(gcMessageExists(t, cfg.DatabaseDSN(), gmailCam))

	// Verify --no-backup did not create a second backup file.
	backupsAfter, err := filepath.Glob(cfg.DatabaseDSN() + ".purge-backup-*")
	require.NoError(err)
	assert.Len(backupsAfter, 1)

	// 6. Purging by explicit --ids reports missing IDs on dry-run and sweeps the last-referenced shared blob.
	keepIDStr := strconv.FormatInt(mboxKeep, 10)
	stdout, err = runCmd("", "--ids", keepIDStr+",999999", "--dry-run", "--json")
	require.NoError(err)
	var idsDryOut deletionPurgeJSONOutput
	require.NoError(json.Unmarshal([]byte(stdout), &idsDryOut))
	assert.Equal(int64(1), idsDryOut.Plan.Total)
	assert.Equal(int64(1), idsDryOut.Plan.MissingIDs)

	stdout, err = runCmd("", "--ids", keepIDStr, "--yes", "--no-backup")
	require.NoError(err)
	assert.Contains(stdout, "Deleted 1 message(s) from the local archive.")
	assert.Contains(stdout, "Removed 1 unreferenced loose attachment blob(s).")
	assert.False(gcMessageExists(t, cfg.DatabaseDSN(), mboxKeep))
	_, statErr := os.Stat(sharedBlob)
	assert.True(os.IsNotExist(statErr), "shared blob should be swept once its last referencing message is purged")
}
