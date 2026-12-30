package cmd

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"go.kenn.io/msgvault/internal/api/idletrack"
	"go.kenn.io/msgvault/internal/scheduler/attachmentjobs"
	"go.kenn.io/msgvault/internal/store/packcatalog"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/vector/visual"
)

func policyRuntimeFixture(t *testing.T) (*store.Store, *config.Config, context.Context, int64) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	require.NoError(t, os.WriteFile(path, []byte("[conversation_policy]\nactivity_window_days = 1\n[beeper]\nmax_participants = 7\n"), 0600))
	cfg, err := config.Load(path, dir)
	require.NoError(t, err)
	cfg.Server.APIPort = 0
	cfg.Analytics.Engine = config.AnalyticsEngineSQL
	cfg.Analytics.AutoBuildCache = false
	cfg.Vector.Enabled = false
	st := testutil.NewTestStore(t)
	if st.IsPostgreSQL() {
		connection, err := url.Parse(os.Getenv("MSGVAULT_TEST_DB"))
		require.NoError(t, err)
		var database, schema string
		require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT current_database(),current_schema()`).Scan(&database, &schema))
		connection.Path = "/" + database
		query := connection.Query()
		query.Set("search_path", schema+",public")
		connection.RawQuery = query.Encode()
		cfg.Data.DatabaseURL = connection.String()
	} else {
		require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT file FROM pragma_database_list WHERE name='main'`).Scan(&cfg.Data.DatabaseURL))
	}
	src, err := st.GetOrCreateSource("beeper", "quiet-account")
	require.NoError(t, err)
	room, err := st.EnsureConversation(t.Context(), src.ID, "quiet-room", "Synthetic quiet room")
	require.NoError(t, err)
	return st, cfg, testInvocationContext(t.Context(), cfg, invocationOptions{}), room
}

func TestServeConversationPolicyBeforeConsumers(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	st, cfg, ctx, room := policyRuntimeFixture(t)
	starts := observePolicyConsumers(t)
	// A prior staged archive must be bootstrapped even with no scheduled source.
	_, err := st.DB().ExecContext(t.Context(), `UPDATE conversation_policy SET effective_tier='full'`)
	requirements.NoError(err)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := &cobra.Command{Use: "serve"}
	cmd.SetContext(ctx)
	done := make(chan error, 1)
	go func() { done <- runServe(cmd, nil) }()
	waitForServeHealth(t, cfg.Data.DataDir, done)
	select {
	case tier := <-starts:
		assertions.Equal(conversationpolicy.Cold, tier, "policy-gated consumer must observe refreshed Cold policy")
	case <-time.After(60 * time.Second):
		requirements.FailNow("policy-gated consumer did not start")
	}
	rows, err := st.ListConversationPolicies(ctx)
	requirements.NoError(err)
	requirements.Len(rows, 1)
	assertions.Equal(room, rows[0].ConversationID)
	assertions.Equal(conversationpolicy.Cold, rows[0].EffectiveTier)
	_, pending, err := st.ConversationPolicyCleanupPending(ctx)
	requirements.NoError(err)
	assertions.False(pending, "startup must reach real cleanup without vector credentials")
	cancel()
	select {
	case err := <-done:
		requirements.NoError(err)
	case <-time.After(20 * time.Second):
		requirements.FailNow("daemon did not stop")
	}
}

func TestConversationPolicyStartupRepairsOldSlackOwnerReassignment(t *testing.T) {
	for _, runtime := range []bool{false, true} {
		t.Run(map[bool]string{false: "startup", true: "runtime"}[runtime], func(t *testing.T) {
			st, _, ctx, _ := policyRuntimeFixture(t)
			now := time.Now().UTC()
			source, err := st.GetOrCreateSource("slack", "team:owner")
			require.NoError(t, err)
			room, err := st.EnsureConversation(ctx, source.ID, "room", "Room")
			require.NoError(t, err)
			owner, err := st.EnsureParticipant("owner@example.test", "Owner", "example.test")
			require.NoError(t, err)
			other, err := st.EnsureParticipant("other@example.test", "Other", "example.test")
			require.NoError(t, err)
			require.NoError(t, st.SetParticipantIdentifierContext(ctx, owner, "slack", "team:owner"))
			message, err := st.UpsertMessage(&store.Message{SourceID: source.ID, ConversationID: room, SourceMessageID: "mention", MessageType: "slack", SentAt: sql.NullTime{Time: now.Add(-time.Hour), Valid: true}})
			require.NoError(t, err)
			require.NoError(t, st.ReplaceMessageRecipientsContext(ctx, message, "mention", []int64{owner}, nil))
			settings := conversationpolicy.RecommendedSettings()
			_, err = st.ConfigureConversationPolicy(ctx, settings, now)
			require.NoError(t, err)
			_, err = st.ExpireConversationPolicy(ctx, now)
			require.NoError(t, err)
			rows, err := st.ListConversationPolicies(ctx)
			require.NoError(t, err)
			for _, row := range rows {
				if row.ConversationID == room {
					require.Equal(t, conversationpolicy.Full, row.EffectiveTier)
				}
			}
			_, err = st.DB().ExecContext(ctx, st.Rebind(`UPDATE participant_identifiers SET participant_id=? WHERE identifier_type='slack' AND identifier_value='team:owner'`), other)
			require.NoError(t, err)
			_, err = st.DB().ExecContext(ctx, `DELETE FROM archive_metadata WHERE key='conversation_policy_slack_owner_backfilled'`)
			require.NoError(t, err)
			if runtime {
				require.NoError(t, refreshConversationPolicyRuntime(ctx, st, settings, now))
			} else {
				require.NoError(t, initializeConversationPolicySettings(ctx, st, settings, now))
			}
			rows, err = st.ListConversationPolicies(ctx)
			require.NoError(t, err)
			for _, row := range rows {
				if row.ConversationID == room {
					assert.Equal(t, conversationpolicy.Cold, row.EffectiveTier)
					return
				}
			}
			require.FailNow(t, "missing Slack room policy")
		})
	}
}

func TestConversationPolicyRuntimeMalformedReloadStillExpires(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	st, cfg, ctx, room := policyRuntimeFixture(t)
	now := time.Now().UTC()
	_, err := st.UpsertMessage(&store.Message{SourceID: 1, ConversationID: room, SourceMessageID: "own", MessageType: "beeper", IsFromMe: true, SentAt: sql.NullTime{Time: now, Valid: true}})
	requirements.NoError(err)
	requirements.NoError(initializeConversationPolicy(ctx, st, cfg, now))
	before, err := st.ConversationPolicySettingsContext(ctx)
	requirements.NoError(err)
	requirements.NoError(os.WriteFile(cfg.ConfigFilePath(), []byte("[broken"), 0600))
	ticks := make(chan time.Time)
	observed := make(chan error, 1)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		runConversationPolicyRuntime(ctx, st, nil, currentConversationPolicySettingsSource(invocationFromContext(ctx)), ticks, nil, func(err error) { observed <- err })
	}()
	ticks <- now.Add(24*time.Hour + time.Minute)
	select {
	case err := <-observed:
		requirements.Error(err)
	case <-time.After(20 * time.Second):
		requirements.FailNow("policy pass did not finish")
	}
	rows, err := st.ListConversationPolicies(ctx)
	requirements.NoError(err)
	assertions.Equal(conversationpolicy.Cold, rows[0].EffectiveTier)
	after, err := st.ConversationPolicySettingsContext(ctx)
	requirements.NoError(err)
	assertions.Equal(before, after)
	_, pending, err := st.ConversationPolicyCleanupPending(ctx)
	requirements.NoError(err)
	assertions.False(pending)
	cancel()
	<-done
}

// A room aging out of the activity window is routine: the tick's refresh
// demotes it, and the background check must not report it as stale.
func TestConversationPolicyRuntimeAgingRoomIsNotReportedStale(t *testing.T) {
	requirements := require.New(t)
	st, cfg, ctx, room := policyRuntimeFixture(t)
	var logs bytes.Buffer
	invocationFromContext(ctx).logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn}))
	now := time.Now().UTC()
	_, err := st.UpsertMessage(&store.Message{SourceID: 1, ConversationID: room, SourceMessageID: "own", MessageType: "beeper", IsFromMe: true, SentAt: sql.NullTime{Time: now, Valid: true}})
	requirements.NoError(err)
	requirements.NoError(initializeConversationPolicy(ctx, st, cfg, now))
	ticks := make(chan time.Time)
	observed := make(chan error, 1)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		runConversationPolicyRuntime(ctx, st, nil, currentConversationPolicySettingsSource(invocationFromContext(ctx)), ticks, nil, func(err error) { observed <- err })
	}()
	ticks <- now.Add(24*time.Hour + time.Minute)
	select {
	case err := <-observed:
		requirements.NoError(err)
	case <-time.After(20 * time.Second):
		requirements.FailNow("policy pass did not finish")
	}
	rows, err := st.ListConversationPolicies(ctx)
	requirements.NoError(err)
	assert.Equal(t, conversationpolicy.Cold, rows[0].EffectiveTier)
	assert.Empty(t, logs.String())
	cancel()
	<-done
}

func failPolicyMetadataWrites(t *testing.T, st *store.Store, name, message string) func() {
	t.Helper()
	requirements := require.New(t)
	if st.IsPostgreSQL() {
		_, err := st.DB().ExecContext(t.Context(), `CREATE FUNCTION `+name+`() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN IF NEW.key LIKE 'conversation_policy%' THEN RAISE EXCEPTION '`+message+`'; END IF; RETURN NEW; END $$`)
		requirements.NoError(err)
		_, err = st.DB().ExecContext(t.Context(), `CREATE TRIGGER `+name+` BEFORE INSERT OR UPDATE ON archive_metadata FOR EACH ROW EXECUTE FUNCTION `+name+`()`)
		requirements.NoError(err)
		return func() {
			_, err := st.DB().ExecContext(t.Context(), `DROP TRIGGER `+name+` ON archive_metadata`)
			requirements.NoError(err)
			_, err = st.DB().ExecContext(t.Context(), `DROP FUNCTION `+name+`()`)
			requirements.NoError(err)
		}
	}
	for _, event := range []string{"INSERT", "UPDATE"} {
		_, err := st.DB().ExecContext(t.Context(), `CREATE TRIGGER `+name+`_`+strings.ToLower(event)+` BEFORE `+event+` ON archive_metadata
			WHEN NEW.key LIKE 'conversation_policy%' BEGIN SELECT RAISE(ABORT, '`+message+`'); END`)
		requirements.NoError(err)
	}
	return func() {
		for _, event := range []string{"INSERT", "UPDATE"} {
			_, err := st.DB().ExecContext(t.Context(), `DROP TRIGGER `+name+`_`+strings.ToLower(event))
			requirements.NoError(err)
		}
	}
}
func TestServeConversationPolicyBootstrapFailureBlocksConsumers(t *testing.T) {
	requirements := require.New(t)
	st, cfg, ctx, _ := policyRuntimeFixture(t)
	starts := observePolicyConsumers(t)
	// The configuration is valid; the archive rejects the policy write.
	failPolicyMetadataWrites(t, st, "fail_policy_bootstrap", "synthetic policy bootstrap failure")
	attempted := make(chan struct{}, 1)
	oldInit := initializeServeConversationPolicy
	t.Cleanup(func() { initializeServeConversationPolicy = oldInit })
	initializeServeConversationPolicy = func(ctx context.Context, st *store.Store, cfg *config.Config, now time.Time) error {
		err := oldInit(ctx, st, cfg, now)
		select {
		case attempted <- struct{}{}:
		default:
		}
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := &cobra.Command{Use: "serve"}
	cmd.SetContext(ctx)
	done := make(chan error, 1)
	go func() { done <- runServe(cmd, nil) }()
	// HTTP readiness must still answer while background policy initialization fails.
	waitForServeHealth(t, cfg.Data.DataDir, done)
	select {
	case <-attempted:
	case <-time.After(20 * time.Second):
		requirements.FailNow("initial conversation policy pass did not run")
	}
	assert.Empty(t, starts, "policy-gated consumers must stay blocked until policy bootstrap succeeds")
	cancel()
	select {
	case err := <-done:
		requirements.NoError(err)
	case <-time.After(20 * time.Second):
		requirements.FailNow("daemon did not stop")
	}
}

func TestConversationPolicyRuntimeConfigReloadAndOverrides(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	st, cfg, ctx, _ := policyRuntimeFixture(t)
	now := time.Now().UTC()
	requirements.NoError(initializeConversationPolicy(ctx, st, cfg, now))
	requirements.NoError(st.SetConversationPolicyOverride(ctx, 1, "quiet-room", conversationpolicy.Cold))
	body := "[beeper]\nmax_participants = 0\n[conversation_policy]\nactivity_window_days = 9\n[[conversation_policy.overrides]]\nsource_type = 'beeper'\nsource_identifier = 'quiet-account'\nconversation_id = 'quiet-room'\ntier = 'full'\n"
	requirements.NoError(os.WriteFile(cfg.ConfigFilePath(), []byte(body), 0600))
	source := currentConversationPolicySettingsSource(invocationFromContext(ctx))
	requirements.NoError(refreshConversationPolicyFromSource(ctx, st, source, now))
	settings, err := st.ConversationPolicySettingsContext(ctx)
	requirements.NoError(err)
	assertions.Zero(settings.MaxParticipants["beeper"])
	assertions.Equal(9, settings.ActivityWindowDays)
	rows, err := st.ListConversationPolicies(ctx)
	requirements.NoError(err)
	assertions.Equal(conversationpolicy.Cold, rows[0].EffectiveTier, "persisted CLI override wins")
	requirements.NoError(st.SetConversationPolicyOverride(ctx, 1, "quiet-room", ""))
	requirements.NoError(refreshConversationPolicyFromSource(ctx, st, source, now))
	rows, err = st.ListConversationPolicies(ctx)
	requirements.NoError(err)
	assertions.Equal(conversationpolicy.Full, rows[0].EffectiveTier)
	// Reopen the actual archive to verify persisted settings and effective state.
	reopened, err := store.Open(cfg.DatabaseDSN())
	requirements.NoError(err)
	defer func() { _ = reopened.Close() }()
	persisted, err := reopened.ConversationPolicySettingsContext(ctx)
	requirements.NoError(err)
	assertions.Equal(settings, persisted)
	rows, err = reopened.ListConversationPolicies(ctx)
	requirements.NoError(err)
	assertions.Equal(conversationpolicy.Full, rows[0].EffectiveTier)
}

func TestConversationPolicyPreviewPreservesArchive(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	st, cfg, ctx, room := policyRuntimeFixture(t)
	message, err := st.UpsertMessage(&store.Message{SourceID: 1, ConversationID: room, SourceMessageID: "preview-own", MessageType: "beeper", IsFromMe: true, SentAt: sql.NullTime{Time: time.Now().UTC(), Valid: true}})
	requirements.NoError(err)
	addBlob := func(content string) string {
		sum := sha256.Sum256([]byte(content))
		hash := hex.EncodeToString(sum[:])
		relative := hash[:2] + "/" + hash
		path := filepath.Join(cfg.AttachmentsDir(), relative)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
		require.NoError(t, os.WriteFile(path, []byte(content), 0600))
		require.NoError(t, st.UpsertAttachment(t.Context(), message, hash+".bin", "application/octet-stream", relative, hash, len(content)))
		return hash
	}
	packedHash := addBlob("synthetic packed preview content")
	maintenance, err := attachmentjobs.New(st, cfg.AttachmentsDir(), nil, true)
	requirements.NoError(err)
	packed, err := maintenance.Pack(ctx, 0)
	requirements.NoError(err)
	requirements.Equal(1, packed.BlobsPacked)
	requirements.NoError(maintenance.Close())
	addBlob("synthetic loose preview content")
	files := func() map[string][32]byte {
		result := make(map[string][32]byte)
		require.NoError(t, filepath.WalkDir(cfg.AttachmentsDir(), func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() {
				return nil
			}
			content, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			result[path] = sha256.Sum256(content)
			return nil
		}))
		return result
	}
	beforeFiles := files()
	packBefore, err := packcatalog.New(st).GetAttachmentPackEntry(t.Context(), packedHash)
	requirements.NoError(err)
	metadata := func() map[string]string {
		result := make(map[string]string)
		rows, err := st.DB().QueryContext(t.Context(), `SELECT key,value FROM archive_metadata`)
		require.NoError(t, err)
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var key, value string
			require.NoError(t, rows.Scan(&key, &value))
			result[key] = value
		}
		require.NoError(t, rows.Err())
		return result
	}
	beforeMetadata := metadata()
	_, err = st.DB().ExecContext(t.Context(), `UPDATE conversation_policy SET effective_tier='full'`)
	requirements.NoError(err)
	before, err := st.ListConversationPolicies(ctx)
	requirements.NoError(err)
	revision, err := st.ConversationPolicyRevision(ctx)
	requirements.NoError(err)
	target, pending, err := st.ConversationPolicyCleanupPending(ctx)
	requirements.NoError(err)
	out, err := maintenanceOutput(ctx, &storeAPIAdapter{store: st, config: cfg}, "purge-excluded-media", "--dry-run")
	requirements.NoError(err, out)
	assertions.Contains(out, "Would exclude")
	after, err := st.ListConversationPolicies(ctx)
	requirements.NoError(err)
	assertions.Equal(before, after)
	afterRevision, err := st.ConversationPolicyRevision(ctx)
	requirements.NoError(err)
	assertions.Equal(revision, afterRevision)
	afterTarget, afterPending, err := st.ConversationPolicyCleanupPending(ctx)
	requirements.NoError(err)
	assertions.Equal(target, afterTarget)
	assertions.Equal(pending, afterPending)
	assertions.Equal(beforeMetadata, metadata(), "preview must not drain dirty hints or write metadata")
	assertions.Equal(beforeFiles, files(), "preview must not remove loose blobs or repack sealed files")
	packAfter, err := packcatalog.New(st).GetAttachmentPackEntry(t.Context(), packedHash)
	requirements.NoError(err)
	assertions.Equal(packBefore, packAfter)
}

func TestConversationPolicyEndToEndScratchArchive(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	st, _, ctx, _ := policyRuntimeFixture(t)
	_, err := st.DB().ExecContext(t.Context(), `UPDATE conversation_policy SET effective_tier='full'`)
	requirements.NoError(err)
	writer, closeWriter, err := openWritableStoreAndInitForIngestInvocation(t.Context(), invocationFromContext(ctx))
	requirements.NoError(err)
	rows, err := writer.ListConversationPolicies(ctx)
	requirements.NoError(err)
	assertions.Equal(conversationpolicy.Cold, rows[0].EffectiveTier, "standalone writer bootstraps before admitting messages or workers")
	_, pending, err := writer.ConversationPolicyCleanupPending(ctx)
	requirements.NoError(err)
	assertions.False(pending)
	closeWriter()
	rows, err = st.ListConversationPolicies(ctx)
	requirements.NoError(err)
	assertions.Equal(conversationpolicy.Cold, rows[0].EffectiveTier)
}

// Wrap the real policy-gated background consumer factory; report admission as
// soon as tracker.BeginWorkContext returns ok along with the tier it observed.
func observePolicyConsumers(t *testing.T) <-chan conversationpolicy.Tier {
	t.Helper()
	starts := make(chan conversationpolicy.Tier, 1)
	oldVector := startServeVectorInit
	t.Cleanup(func() {
		startServeVectorInit = oldVector
	})
	startServeVectorInit = func(ctx context.Context, st *store.Store, path string, tracker scheduler.WorkTracker, server *api.Server, sched *scheduler.Scheduler, openers ...visual.StreamOpener) *vectorInitHandle {
		h := oldVector(ctx, st, path, tracker, server, sched, openers...)
		go func() {
			if tracker == nil {
				return
			}
			release, ok := tracker.BeginWorkContext(ctx)
			if !ok {
				return
			}
			defer release()
			var tier conversationpolicy.Tier
			rows, err := st.ListConversationPolicies(ctx)
			if err != nil {
				assert.NoError(t, err)
			} else if len(rows) == 1 {
				tier = rows[0].EffectiveTier
			}
			_, pending, err := st.ConversationPolicyCleanupPending(ctx)
			assert.NoError(t, err)
			assert.False(t, pending, "vector")
			starts <- tier
		}()
		return h
	}
	return starts
}

func TestRunConversationPolicyBackgroundRetriesAndRecovers(t *testing.T) {
	t.Run("missing config file falls back to validated startup config", func(t *testing.T) {
		requirements := require.New(t)
		assertions := assert.New(t)

		st, cfg, baseCtx, room := policyRuntimeFixture(t)
		_, err := st.DB().ExecContext(t.Context(), `UPDATE conversation_policy SET effective_tier='full'`)
		requirements.NoError(err)
		restore := failPolicyMetadataWrites(t, st, "fail_retry_policy", "transient failure")

		ctx, cancel := context.WithCancel(baseCtx)
		defer cancel()
		upgradeReady := make(chan struct{})
		close(upgradeReady)
		policyReady := make(chan struct{})
		ticks := make(chan time.Time)
		observed := make(chan error, 4)
		done := make(chan struct{})
		go func() {
			defer close(done)
			runConversationPolicyBackground(ctx, st, cfg, nil, upgradeReady, policyReady, currentConversationPolicySettingsSource(invocationFromContext(ctx)), ticks, func(err error) {
				observed <- err
			})
		}()

		select {
		case err := <-observed:
			requirements.Error(err, "initial pass must report the transient failure")
		case <-time.After(10 * time.Second):
			requirements.FailNow("initial policy pass did not run")
		}
		select {
		case <-policyReady:
			requirements.FailNow("policyReady must stay closed until a pass succeeds")
		default:
		}

		// Remove the failure trigger and delete config.toml to simulate a
		// config-less daemon retrying after a transient DB error.
		restore()
		requirements.NoError(os.Remove(cfg.ConfigFilePath()))

		ticks <- time.Now().UTC()
		select {
		case err := <-observed:
			requirements.NoError(err, "successful startup-settings fallback must not report a refresh failure")
		case <-time.After(10 * time.Second):
			requirements.FailNow("retry pass did not run")
		}
		select {
		case <-policyReady:
		case <-time.After(5 * time.Second):
			requirements.FailNow("policyReady must open once startup settings succeed on retry")
		}
		rows, err := st.ListConversationPolicies(ctx)
		requirements.NoError(err)
		requirements.Len(rows, 1)
		assertions.Equal(room, rows[0].ConversationID)
		assertions.Equal(conversationpolicy.Cold, rows[0].EffectiveTier)

		cancel()
		<-done
	})

	t.Run("edited config file applies live settings on retry", func(t *testing.T) {
		requirements := require.New(t)
		assertions := assert.New(t)

		st, cfg, baseCtx, room := policyRuntimeFixture(t)
		restore := failPolicyMetadataWrites(t, st, "fail_retry_live", "transient failure")

		ctx, cancel := context.WithCancel(baseCtx)
		defer cancel()
		upgradeReady := make(chan struct{})
		close(upgradeReady)
		policyReady := make(chan struct{})
		ticks := make(chan time.Time)
		observed := make(chan error, 4)
		done := make(chan struct{})
		go func() {
			defer close(done)
			runConversationPolicyBackground(ctx, st, cfg, nil, upgradeReady, policyReady, currentConversationPolicySettingsSource(invocationFromContext(ctx)), ticks, func(err error) {
				observed <- err
			})
		}()

		select {
		case err := <-observed:
			requirements.Error(err)
		case <-time.After(10 * time.Second):
			requirements.FailNow("initial policy pass did not run")
		}

		restore()
		updated := "[conversation_policy]\nactivity_window_days = 1\n[beeper]\nmax_participants = 7\n[[conversation_policy.overrides]]\nsource_type = 'beeper'\nsource_identifier = 'quiet-account'\nconversation_id = 'quiet-room'\ntier = 'full'\n"
		requirements.NoError(os.WriteFile(cfg.ConfigFilePath(), []byte(updated), 0600))

		ticks <- time.Now().UTC()
		select {
		case err := <-observed:
			requirements.NoError(err)
		case <-time.After(10 * time.Second):
			requirements.FailNow("retry pass did not run")
		}
		select {
		case <-policyReady:
		case <-time.After(5 * time.Second):
			requirements.FailNow("policyReady must open after live retry succeeds")
		}
		rows, err := st.ListConversationPolicies(ctx)
		requirements.NoError(err)
		requirements.Len(rows, 1)
		assertions.Equal(room, rows[0].ConversationID)
		assertions.Equal(conversationpolicy.Full, rows[0].EffectiveTier, "retry must apply live edited config directly")

		cancel()
		<-done
	})
}

// A broken config reload must not freeze self attribution. Removing the self
// identity that kept a room full has to take effect on the next minute tick,
// using the last validated settings.
func TestConversationPolicyRuntimeMalformedReloadReattributesSelf(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	st, cfg, _, _ := policyRuntimeFixture(t)
	requirements.NoError(os.WriteFile(cfg.ConfigFilePath(), []byte("[conversation_policy]\nactivity_window_days = 1\n[slack]\nmax_participants = 7\n"), 0600))
	reloaded, err := config.Load(cfg.ConfigFilePath(), cfg.Data.DataDir)
	requirements.NoError(err)
	reloaded.Data.DatabaseURL = cfg.Data.DatabaseURL
	ctx := testInvocationContext(t.Context(), reloaded, invocationOptions{})
	source, err := st.GetOrCreateSource("slack", "team:self")
	requirements.NoError(err)
	room, err := st.EnsureConversation(t.Context(), source.ID, "large-room", "Synthetic large room")
	requirements.NoError(err)
	self, err := st.EnsureParticipant("self@example.test", "Self", "example.test")
	requirements.NoError(err)
	requirements.NoError(st.AddAccountIdentity(source.ID, "self@example.test", "manual"))
	now := time.Now().UTC()
	message, err := st.UpsertMessage(&store.Message{SourceID: source.ID, ConversationID: room, SourceMessageID: "mention", MessageType: "slack", SentAt: sql.NullTime{Time: now.Add(-time.Hour), Valid: true}})
	requirements.NoError(err)
	requirements.NoError(st.ReplaceMessageRecipients(message, "mention", []int64{self}, []string{""}))
	requirements.NoError(initializeConversationPolicy(ctx, st, reloaded, now))
	tier := func() conversationpolicy.Tier {
		rows, err := st.ListConversationPolicies(ctx)
		requirements.NoError(err)
		for _, row := range rows {
			if row.ConversationID == room {
				return row.EffectiveTier
			}
		}
		requirements.FailNow("missing policy row")
		return ""
	}
	requirements.Equal(conversationpolicy.Full, tier(), "a recent mention of the user keeps the room full")

	requirements.NoError(os.WriteFile(reloaded.ConfigFilePath(), []byte("[broken"), 0600))
	_, err = st.RemoveAccountIdentity(source.ID, "self@example.test")
	requirements.NoError(err)
	err = refreshConversationPolicyFromSource(ctx, st, currentConversationPolicySettingsSource(invocationFromContext(ctx)), now.Add(time.Minute))
	requirements.Error(err, "the reload failure is still reported")
	assertions.Equal(conversationpolicy.Cold, tier(), "the removed identity no longer counts as the user's activity")
}

func TestInitializeConversationPolicySkipsWritesWhenCurrent(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	st, cfg, ctx, room := policyRuntimeFixture(t)
	now := time.Now().UTC().Truncate(time.Second)
	_, err := st.UpsertMessage(&store.Message{
		SourceID: 1, ConversationID: room, SourceMessageID: "own", MessageType: "beeper",
		IsFromMe: true, SentAt: sql.NullTime{Time: now.Add(-time.Hour), Valid: true},
	})
	requirements.NoError(err)
	requirements.NoError(initializeConversationPolicy(ctx, st, cfg, now))

	readMetadata := func() map[string]string {
		t.Helper()
		rows, err := st.DB().QueryContext(t.Context(), `SELECT key, value FROM archive_metadata`)
		require.NoError(t, err)
		defer func() { _ = rows.Close() }()
		out := make(map[string]string)
		for rows.Next() {
			var key, value string
			require.NoError(t, rows.Scan(&key, &value))
			out[key] = value
		}
		require.NoError(t, rows.Err())
		return out
	}
	beforeMetadata := readMetadata()

	// Block all writes to archive_metadata and conversation_policy so a
	// steady-state restart proves it neither takes the identity write lock
	// nor rewrites the expiry checkpoint.
	if st.IsPostgreSQL() {
		_, err = st.DB().ExecContext(t.Context(), `CREATE FUNCTION reject_policy_write() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN RAISE EXCEPTION 'unexpected policy write on steady-state startup'; END $$`)
		requirements.NoError(err)
		_, err = st.DB().ExecContext(t.Context(), `CREATE TRIGGER reject_metadata_write BEFORE INSERT OR UPDATE OR DELETE ON archive_metadata FOR EACH ROW EXECUTE FUNCTION reject_policy_write()`)
		requirements.NoError(err)
		_, err = st.DB().ExecContext(t.Context(), `CREATE TRIGGER reject_policy_row_write BEFORE INSERT OR UPDATE OR DELETE ON conversation_policy FOR EACH ROW EXECUTE FUNCTION reject_policy_write()`)
		requirements.NoError(err)
	} else {
		for _, table := range []string{"archive_metadata", "conversation_policy"} {
			for _, event := range []string{"INSERT", "UPDATE", "DELETE"} {
				_, err = st.DB().ExecContext(t.Context(), `CREATE TRIGGER reject_`+table+`_`+strings.ToLower(event)+` BEFORE `+event+` ON `+table+` BEGIN SELECT RAISE(ABORT, 'unexpected policy write on steady-state startup'); END`)
				requirements.NoError(err)
			}
		}
	}

	requirements.NoError(initializeConversationPolicy(ctx, st, cfg, now.Add(time.Second)))
	assertions.Equal(beforeMetadata, readMetadata(), "steady-state startup must leave archive_metadata untouched")

	if st.IsPostgreSQL() {
		_, err = st.DB().ExecContext(t.Context(), `DROP TRIGGER reject_metadata_write ON archive_metadata`)
		requirements.NoError(err)
		_, err = st.DB().ExecContext(t.Context(), `DROP TRIGGER reject_policy_row_write ON conversation_policy`)
		requirements.NoError(err)
		_, err = st.DB().ExecContext(t.Context(), `DROP FUNCTION reject_policy_write()`)
		requirements.NoError(err)
	} else {
		for _, table := range []string{"archive_metadata", "conversation_policy"} {
			for _, event := range []string{"INSERT", "UPDATE", "DELETE"} {
				_, err = st.DB().ExecContext(t.Context(), `DROP TRIGGER reject_`+table+`_`+strings.ToLower(event))
				requirements.NoError(err)
			}
		}
	}

	// Once activity ages past the 1-day window, startup must detect that a
	// refresh is due and demote the room to cold.
	requirements.NoError(initializeConversationPolicy(ctx, st, cfg, now.Add(24*time.Hour+time.Minute)))
	rows, err := st.ListConversationPolicies(ctx)
	requirements.NoError(err)
	requirements.Len(rows, 1)
	assertions.Equal(conversationpolicy.Cold, rows[0].EffectiveTier)
}

func TestInitializeConversationPolicyRefreshesAfterClockRollback(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	st, cfg, ctx, room := policyRuntimeFixture(t)
	initialNow := time.Now().UTC().Truncate(time.Second)
	_, err := st.UpsertMessage(&store.Message{
		SourceID: 1, ConversationID: room, SourceMessageID: "recent-own", MessageType: "beeper",
		IsFromMe: true, SentAt: sql.NullTime{Time: initialNow.Add(-10 * time.Minute), Valid: true},
	})
	requirements.NoError(err)
	requirements.NoError(initializeConversationPolicy(ctx, st, cfg, initialNow))
	rows, err := st.ListConversationPolicies(ctx)
	requirements.NoError(err)
	requirements.Len(rows, 1)
	requirements.Equal(conversationpolicy.Full, rows[0].EffectiveTier, "recent own activity admits the room")

	// Restarting after the clock steps behind the activity timestamp must run
	// a refresh and demote the room, because future activity cannot admit it.
	rolledBack := initialNow.Add(-20 * time.Minute)
	requirements.NoError(initializeConversationPolicy(ctx, st, cfg, rolledBack))
	rows, err = st.ListConversationPolicies(ctx)
	requirements.NoError(err)
	requirements.Len(rows, 1)
	assertions.Equal(conversationpolicy.Cold, rows[0].EffectiveTier, "future-dated activity after clock rollback must demote the room")

	// Once wall time moves past the message again, startup re-admits the room.
	requirements.NoError(initializeConversationPolicy(ctx, st, cfg, initialNow))
	rows, err = st.ListConversationPolicies(ctx)
	requirements.NoError(err)
	requirements.Len(rows, 1)
	assertions.Equal(conversationpolicy.Full, rows[0].EffectiveTier)
}

func TestConversationPolicyBackgroundTracksIdleMaintenanceWork(t *testing.T) {
	t.Run("initial refresh blocks idle shutdown until completion", func(t *testing.T) {
		prevInit := initializeServeConversationPolicy
		t.Cleanup(func() { initializeServeConversationPolicy = prevInit })

		synctest.Test(t, func(t *testing.T) {
			requirements := require.New(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			started := make(chan struct{})
			release := make(chan struct{})
			initializeServeConversationPolicy = func(ctx context.Context, _ *store.Store, _ *config.Config, _ time.Time) error {
				close(started)
				select {
				case <-release:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}

			idleFired := make(chan struct{}, 1)
			idle := idletrack.New(50*time.Millisecond, func() { idleFired <- struct{}{} })

			upgradeReady := make(chan struct{})
			close(upgradeReady)
			policyReady := make(chan struct{})
			ticks := make(chan time.Time)
			bgDone := make(chan struct{})
			go func() {
				defer close(bgDone)
				runConversationPolicyBackground(ctx, nil, config.NewDefaultConfig(), idle, upgradeReady, policyReady, func() (conversationpolicy.Settings, error) {
					return conversationpolicy.Settings{}, nil
				}, ticks, func(error) {})
			}()

			<-started
			idleDone := make(chan struct{})
			go func() {
				defer close(idleDone)
				idle.Run(ctx)
			}()

			time.Sleep(200 * time.Millisecond)
			select {
			case <-idleFired:
				requirements.FailNow("idle shutdown must not fire while initial conversation policy refresh is in flight")
			default:
			}

			close(release)
			<-policyReady

			select {
			case <-idleFired:
			case <-time.After(100 * time.Millisecond):
				requirements.FailNow("idle shutdown must fire once initial conversation policy refresh completes")
			}

			cancel()
			<-bgDone
			<-idleDone
		})
	})

	t.Run("periodic refresh holds idle maintenance work only while running", func(t *testing.T) {
		st, cfg, baseCtx, _ := policyRuntimeFixture(t)
		settings := cfg.ConversationPolicySettings()
		require.NoError(t, initializeConversationPolicy(baseCtx, st, cfg, time.Now().UTC()))

		synctest.Test(t, func(t *testing.T) {
			requirements := require.New(t)
			ctx, cancel := context.WithCancel(testInvocationContext(t.Context(), cfg, invocationOptions{}))
			defer cancel()

			tickStarted := make(chan struct{})
			tickRelease := make(chan struct{})
			tickFinished := make(chan error, 1)
			idleFired := make(chan struct{}, 1)
			idle := idletrack.New(50*time.Millisecond, func() { idleFired <- struct{}{} })

			ticks := make(chan time.Time)
			done := make(chan struct{})
			go func() {
				defer close(done)
				runConversationPolicyRuntime(ctx, st, idle, func() (conversationpolicy.Settings, error) {
					close(tickStarted)
					<-tickRelease
					return settings, nil
				}, ticks, nil, func(err error) { tickFinished <- err })
			}()

			idleDone := make(chan struct{})
			go func() {
				defer close(idleDone)
				idle.Run(ctx)
			}()

			ticks <- time.Now().UTC()
			<-tickStarted

			time.Sleep(200 * time.Millisecond)
			select {
			case <-idleFired:
				requirements.FailNow("idle shutdown must not fire while periodic conversation policy refresh is running")
			default:
			}

			close(tickRelease)
			requirements.NoError(<-tickFinished)

			select {
			case <-idleFired:
			case <-time.After(100 * time.Millisecond):
				requirements.FailNow("idle shutdown must fire after periodic refresh releases maintenance work")
			}

			cancel()
			<-done
			<-idleDone
		})
	})
}

func TestConversationPolicyBackgroundStartsTickerAfterInitialPass(t *testing.T) {
	st, cfg, _, room := policyRuntimeFixture(t)
	settings := cfg.ConversationPolicySettings()

	synctest.Test(t, func(t *testing.T) {
		requirements := require.New(t)
		assertions := assert.New(t)
		ctx, cancel := context.WithCancel(testInvocationContext(t.Context(), cfg, invocationOptions{}))
		defer cancel()

		// Seed a message whose 1-day activity window expires 90 seconds into
		// virtual time (during a >1 minute archive upgrade).
		start := time.Now().UTC()
		_, err := st.UpsertMessage(&store.Message{
			SourceID:        1,
			ConversationID:  room,
			SourceMessageID: "expiring-during-upgrade",
			MessageType:     "beeper",
			IsFromMe:        true,
			SentAt:          sql.NullTime{Time: start.Add(-24*time.Hour + 90*time.Second), Valid: true},
		})
		requirements.NoError(err)
		requirements.NoError(initializeConversationPolicy(ctx, st, cfg, start))

		upgradeReady := make(chan struct{})
		policyReady := make(chan struct{})
		refreshes := make(chan error, 4)
		done := make(chan struct{})
		go func() {
			defer close(done)
			runConversationPolicyBackground(ctx, st, cfg, nil, upgradeReady, policyReady, func() (conversationpolicy.Settings, error) {
				return settings, nil
			}, nil, func(err error) {
				refreshes <- err
			})
		}()

		// Simulate a 2-minute upgrade: the message expires at +90s, before
		// upgradeReady closes at +120s.
		time.Sleep(2 * time.Minute)
		close(upgradeReady)

		requirements.NoError(<-refreshes)
		<-policyReady

		// Wait 10 seconds after policyReady: no queued startup tick may fire
		// immediately with a stale pre-expiry timestamp and revert the room to Full.
		time.Sleep(10 * time.Second)
		select {
		case err := <-refreshes:
			requirements.FailNowf("unexpected immediate refresh after initial pass", "err=%v", err)
		default:
		}
		rows, err := st.ListConversationPolicies(ctx)
		requirements.NoError(err)
		requirements.Len(rows, 1)
		assertions.Equal(conversationpolicy.Cold, rows[0].EffectiveTier, "expired room must remain Cold after >1m upgrade")

		// Advance past the 1-minute ticker interval from policyReady and verify
		// that the scheduled periodic refresh runs.
		time.Sleep(55 * time.Second)
		requirements.NoError(<-refreshes)

		cancel()
		<-done
	})
}
