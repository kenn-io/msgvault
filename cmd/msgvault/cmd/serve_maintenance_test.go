package cmd

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/gofrs/flock"
	"github.com/mattn/go-sqlite3"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/cachebuild"
	"go.kenn.io/msgvault/internal/deletion"
	"go.kenn.io/msgvault/internal/deletioncmd"
	"go.kenn.io/msgvault/internal/repaircmd"
	"go.kenn.io/msgvault/internal/scheduler/attachmentjobs"
	"go.kenn.io/msgvault/internal/sqliteutil"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/packcatalog"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/clitest"
	"go.kenn.io/msgvault/internal/testutil/packfixture"
	"go.kenn.io/msgvault/internal/testutil/storetest"
	"go.uber.org/fx"
)

func stubMaintenanceCache(t *testing.T, build func(context.Context, func(api.CLICacheBuildEvent) error) error) {
	t.Helper()
	old := streamMaintenanceCache
	streamMaintenanceCache = func(ctx context.Context, mode buildCacheMode, emit func(api.CLICacheBuildEvent) error) error {
		assert.Equal(t, buildCacheModeAuto, mode)
		return build(ctx, emit)
	}
	t.Cleanup(func() { streamMaintenanceCache = old })
}

func maintenanceOutput(ctx context.Context, a *storeAPIAdapter, args ...string) (string, error) {
	var out strings.Builder
	err := a.RunCLICommand(ctx, api.CLIRunRequest{Args: args}, func(event api.CLIRunEvent) error {
		out.WriteString(event.Data)
		return nil
	})
	return out.String(), err
}

func TestMaintenanceDeduplicateAfterIdentityMigration(t *testing.T) {
	clearServerKeyEnvironment(t)
	const alias = "alias@example.test"
	for _, tc := range []struct {
		name      string
		addresses []string
		want      string
	}{
		{"no alias", nil, "inbox"},
		{"legacy alias", []string{alias}, "sent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			cfg, st := openTestDaemonAnalyticsStore(t)
			cfg.Server.APIPort = 0
			cfg.Identity.Addresses = tc.addresses
			src, err := st.GetOrCreateSource("gmail", "primary@example.test")
			require.NoError(t, err)
			conv, err := st.EnsureConversation(ctx, src.ID, "thread", "")
			require.NoError(t, err)
			// Without the alias the older copy wins. Neither copy has a SENT label.
			for _, key := range []string{"inbox", "sent"} {
				msg := storetest.NewMessage(src.ID, conv).WithSourceMessageID(key).Build()
				msg.RFC822MessageID = sql.NullString{String: "shared@example.test", Valid: true}
				id, err := st.UpsertMessage(msg)
				require.NoError(t, err)
				if key == "sent" {
					from, err := st.EnsureParticipant(alias, "Owner", "example.test")
					require.NoError(t, err)
					require.NoError(t, st.ReplaceMessageRecipientsContext(ctx, id, "from", []int64{from}, nil))
				}
			}
			require.NoError(t, st.Close())

			var archive *serveArchive
			state := testInvocationWithConfig(cfg)
			app, err := startCommandGraph(ctx, fx.Supply(state),
				fx.Provide(openServeEndpoint, openServeArchive), fx.Populate(&archive))
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, app.Stop(context.WithoutCancel(ctx))) })

			a := &storeAPIAdapter{store: archive.store, config: cfg, logger: state.logger}
			out, err := maintenanceOutput(ctx, a, "deduplicate", "--yes", "--no-backup")
			require.NoError(t, err, out)
			var count int
			var survivor string
			require.NoError(t, archive.store.DB().QueryRowContext(ctx,
				"SELECT COUNT(*), MIN(source_message_id) FROM messages WHERE deleted_at IS NULL").Scan(&count, &survivor))
			assert.Equal(t, 1, count, out)
			assert.Equal(t, tc.want, survivor)
		})
	}
}

func TestMaintenanceRemovalRepack(t *testing.T) {
	for _, tc := range []struct {
		args             []string
		removed, refused bool
	}{
		{[]string{"purge-excluded-media", "--yes"}, true, false},
		{[]string{"purge-excluded-media", "--dry-run"}, false, false},
		{[]string{"purge-excluded-media"}, false, true},
		{[]string{"gc", "--yes"}, true, false},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			f := packfixture.New(t, attachmentjobs.New, true)
			if tc.args[0] == "gc" && f.Store.IsPostgreSQL() {
				t.Skip("SQLite-only GC")
			}
			id := f.MakeZeroLivePack([]byte("unreferenced"))
			adapter := &storeAPIAdapter{store: f.Store, config: lifecycleTestConfig(t.TempDir()), attachmentMaintenance: f.Maintenance}
			out, err := maintenanceOutput(t.Context(), adapter, tc.args...)
			if tc.refused {
				require.Error(t, err)
				assert.Contains(t, out, "no confirmation input")
			} else {
				require.NoError(t, err, out)
			}
			has, err := packcatalog.New(f.Store).HasPackRecord(t.Context(), id)
			require.NoError(t, err)
			assert.Equal(t, !tc.removed, has)
		})
	}
}

func TestMaintenanceManifestDiagnostics(t *testing.T) {
	ensureCommandGrammar(rootCmd)
	list, _, err := rootCmd.Find([]string{"deletion", "list"})
	require.NoError(t, err)
	// A proxied failure sets SilenceErrors on the shared CLI command.
	silence := list.SilenceErrors
	t.Cleanup(func() { list.SilenceErrors = silence })
	cfg := lifecycleTestConfig(t.TempDir())
	a := &storeAPIAdapter{store: testutil.NewTestStore(t), config: cfg, logger: testDiscardLogger()}
	srv := api.NewServerWithOptions(api.ServerOptions{Config: cfg, Store: a, Logger: a.logger})
	home := resultCommandHome(t, srv.Router().ServeHTTP)
	run := func(args ...string) (string, string, error) {
		var out, stderr bytes.Buffer
		err := executeRootForTest(t.Context(), nil, &out, &stderr, append([]string{"--home", home}, args...)...)
		return out.String(), stderr.String(), err
	}

	// A regular file blocks directory creation even when the test runs as root.
	dir := filepath.Join(cfg.Data.DataDir, "deletions")
	require.NoError(t, os.WriteFile(dir, nil, 0o600))
	out, stderr, err := run("deletion", "list")
	require.ErrorIs(t, err, errCLISubprocessProxied)
	assert.Empty(t, out)
	assert.Contains(t, stderr, "Error: create manager:")
	assert.Equal(t, 1, strings.Count(stderr, "\n"), stderr)

	out, stderr, err = run("deletion", "list", "--json")
	require.ErrorIs(t, err, errCLISubprocessProxied)
	assert.Empty(t, out)
	var result struct {
		Error cliErrorRecord `json:"error"`
	}
	require.NoError(t, json.Unmarshal([]byte(stderr), &result), stderr)
	assert.Equal(t, "unavailable", result.Error.Code)
	assert.Equal(t, 7, result.Error.ExitCode)
	assert.Contains(t, result.Error.Message, "create manager:")
	assert.Empty(t, result.Error.Hint)

	require.NoError(t, os.Remove(dir))
	mgr, err := deletion.NewManager(dir)
	require.NoError(t, err)
	m, err := mgr.CreateManifest("valid", []string{"message"}, deletion.Filters{})
	require.NoError(t, err)
	for _, file := range []string{"bad id.json", "broken.json"} {
		require.NoError(t, os.WriteFile(filepath.Join(mgr.PendingDir(), file), []byte("{"), 0o600))
	}
	out, stderr, err = run("deletion", "list", "--verbose", "--json")
	require.NoError(t, err, stderr)
	var batches []struct {
		ID string `json:"id"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &batches))
	require.Len(t, batches, 1)
	assert.Equal(t, m.ID, batches[0].ID)
	assert.Contains(t, stderr, "skipping invalid manifest filename bad id.json")
	assert.Contains(t, stderr, "broken.json")
	assert.Equal(t, 2, strings.Count(stderr, "WARNING: skipping invalid manifest"))
	_, stderr, err = run("deletion", "list")
	require.NoError(t, err, stderr)
	assert.Empty(t, stderr)

	// The client keeps its own valid config while the daemon reloads a bad edit.
	require.NoError(t, os.WriteFile(cfg.ConfigFilePath(), []byte("[log]\nlevel = ]"), 0o600))
	out, stderr, err = run("deletion", "list", "--json")
	require.ErrorIs(t, err, errCLISubprocessProxied)
	assert.Empty(t, out)
	require.NoError(t, json.Unmarshal([]byte(stderr), &result), stderr)
	assert.Equal(t, "internal", result.Error.Code)
	assert.Equal(t, 1, result.Error.ExitCode)
	assert.Contains(t, result.Error.Message, "prepare command: load config: decode config:")
}

func TestMaintenanceMarkMissingRelativePathError(t *testing.T) {
	cfg := lifecycleTestConfig(t.TempDir())
	a := &storeAPIAdapter{store: testutil.NewTestStore(t), config: cfg}
	var stderr strings.Builder
	err := a.RunCLICommand(t.Context(), api.CLIRunRequest{
		Cwd: t.TempDir(), Args: []string{"deletion", "mark-missing", "missing.txt", "--source-id", "1"},
	}, func(event api.CLIRunEvent) error {
		stderr.WriteString(event.Data)
		return nil
	})
	require.EqualError(t, err, cliSubprocessExitSentinel)
	assert.Contains(t, stderr.String(), "Error: open missing.txt:")
	assert.NotContains(t, stderr.String(), "daemon status")
}

func TestMaintenanceMarkHelp(t *testing.T) {
	a := &storeAPIAdapter{store: testutil.NewTestStore(t), config: lifecycleTestConfig(t.TempDir())}
	out, err := maintenanceOutput(t.Context(), a, "deletion", "mark", "--ids=abc")
	require.Error(t, err)
	assert.Contains(t, out, "msgvault deletion mark --help")
}

func TestMaintenanceReservesSQLiteWriter(t *testing.T) {
	deletedID, id, _, cfg := clitest.SeedGCCommandArchive(t)
	ctx := t.Context()
	st, err := store.OpenContext(ctx, cfg.DatabaseDSN())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	a := &storeAPIAdapter{store: st, config: cfg}
	other, err := sql.Open(sqliteutil.DriverName(), cfg.DatabaseDSN()+"?_busy_timeout=0")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, other.Close()) })
	prune := func() error {
		_, err := other.ExecContext(ctx, "DELETE FROM cache_related_change_journal WHERE seq <= 0")
		return err
	}

	// As the scan finishes, try the cache builder's journal prune before
	// the command can write. The other connection must wait until commit.
	run := func(scan string, args ...string) {
		t.Helper()
		var pruneErr error
		req := api.CLIRunRequest{Args: append(args, "--log-sql")}
		err := a.RunCLICommand(ctx, req, func(ev api.CLIRunEvent) error {
			if strings.Contains(ev.Data, scan) {
				pruneErr = prune()
			}
			return nil
		})
		require.NoError(t, err)
		require.True(t, st.IsBusyError(pruneErr), "concurrent prune during validation returned %v", pruneErr)
		require.NoError(t, prune())
	}
	mark := []string{"deletion", "mark", "--ids", strconv.FormatInt(id, 10)}
	const validation = "SELECT id FROM messages WHERE id IN"
	run(validation, mark...)
	run(validation, append(mark, "--undo")...)
	run("SELECT DISTINCT conversation_id FROM messages", "gc", "--yes", "--no-backup")
	assert.False(t, clitest.GCMessageExists(t, cfg.DatabaseDSN(), deletedID))
	assert.True(t, clitest.GCMessageExists(t, cfg.DatabaseDSN(), id))
}

func TestMaintenanceConcurrentRequests(t *testing.T) {
	f := storetest.New(t)
	id := f.CreateMessage("mark")
	a := &storeAPIAdapter{store: f.Store, config: lifecycleTestConfig(t.TempDir())}
	args := []string{"deletion", "mark", "--ids", strconv.FormatInt(id, 10)}
	started, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	var trace strings.Builder
	go func() {
		done <- a.RunCLICommand(t.Context(), api.CLIRunRequest{Args: append(args, "--log-sql")}, func(ev api.CLIRunEvent) error {
			trace.WriteString(ev.Data)
			if ev.Type == "stdout" {
				close(started)
				<-release
			}
			return nil
		})
	}()
	select {
	case err := <-done:
		require.FailNow(t, "mark returned before reporting success", "%v: %s", err, trace.String())
	case <-started:
	}
	f.AssertMessageDeleted(id)
	out, err := maintenanceOutput(t.Context(), a, append(args, "--undo")...)
	close(release)
	require.NoError(t, <-done)
	require.NoError(t, err, out)
	assert.Contains(t, trace.String(), "msg=sql")
	assert.Equal(t, "Cleared the deleted mark on 1 message(s).\n", out)
	f.AssertMessageNotDeleted(id)
}

func TestMaintenanceGCStopsBeforeDelete(t *testing.T) {
	deleted, _, _, cfg := clitest.SeedGCCommandArchive(t)
	st, err := store.OpenContext(t.Context(), cfg.DatabaseDSN())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	a := &storeAPIAdapter{store: st, config: cfg}
	for _, cancelRequest := range []bool{false, true} {
		ctx, cancel := context.WithCancel(t.Context())
		err := a.RunCLICommand(ctx, api.CLIRunRequest{Args: []string{"gc", "--yes", "--no-backup"}}, func(ev api.CLIRunEvent) error {
			if ev.Type == "stdout" {
				if cancelRequest {
					cancel()
					return nil
				}
				return io.ErrClosedPipe
			}
			return nil
		})
		cancel()
		if cancelRequest {
			require.ErrorIs(t, err, context.Canceled)
		} else {
			require.ErrorIs(t, err, io.ErrClosedPipe)
		}
		assert.True(t, clitest.GCMessageExists(t, cfg.DatabaseDSN(), deleted))
	}
}

func TestMaintenanceDeleteStagedRequiresCallerConsent(t *testing.T) {
	cfg := lifecycleTestConfig(t.TempDir())
	cfg.Deletion.RemoteEnabled = true
	t.Setenv(deletioncmd.RemoteDeleteEnvVar, "1")
	mgr, err := deletion.NewManager(filepath.Join(cfg.Data.DataDir, "deletions"))
	require.NoError(t, err)
	m, err := mgr.CreateManifest("pending", []string{"remote-1"}, deletion.Filters{Account: "demo@example.com"})
	require.NoError(t, err)
	a := &storeAPIAdapter{store: testutil.NewTestStore(t), config: cfg}
	out, err := maintenanceOutput(t.Context(), a, "delete-staged", m.ID, "--yes")
	require.ErrorContains(t, err, cliSubprocessExitSentinel)
	assert.Contains(t, out, "remote deletion is gated")
	assert.FileExists(t, filepath.Join(mgr.PendingDir(), m.ID+".json"))
}

func TestMaintenancePack(t *testing.T) {
	f := packfixture.New(t, attachmentjobs.New, true)
	hash := f.AddLoose([]byte("synthetic attachment"))
	a := &storeAPIAdapter{store: f.Store, config: lifecycleTestConfig(t.TempDir()), attachmentMaintenance: f.Maintenance}
	out, err := maintenanceOutput(t.Context(), a, "pack-attachments")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Packed 1 blob(s)")
	assert.NotNil(t, f.PackedEntry(hash))
}

func stubLockedCache(t *testing.T) {
	t.Helper()
	old := streamMaintenanceCache
	t.Cleanup(func() { streamMaintenanceCache = old })
	streamMaintenanceCache = func(ctx context.Context, mode buildCacheMode, emit func(api.CLICacheBuildEvent) error) error {
		assert.Equal(t, buildCacheModeLocked, mode)
		cfg := invocationFromContext(ctx).cfg
		lock, err := cachebuild.CacheBuilderFileLock(cfg.AnalyticsDir())
		if err != nil {
			return err
		}
		held, err := lock.TryLock()
		if err != nil {
			return fmt.Errorf("probe builder lock: %w", err)
		}
		if held {
			return errors.Join(errors.New("builder lock released before publication"), lock.Unlock())
		}
		return emit(api.CLICacheBuildEvent{Type: cliStreamStdout, Data: "Building analytics cache..."})
	}
}

func TestDaemonArchiveRepairDates(t *testing.T) {
	cfg := sourceTestConfig(t)
	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	a := &storeAPIAdapter{store: st, config: cfg}
	t.Setenv("MSGVAULT_HOME", cfg.HomeDir)
	_, id, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "archive@example.test", "item", "Subject", "body")
	require.NoError(t, err)
	epoch := time.Unix(0, 0).UTC()
	actual := time.Date(2012, 4, 3, 10, 0, 0, 0, time.UTC)
	_, err = st.DB().ExecContext(t.Context(), "UPDATE messages SET sent_at=?,internal_date=? WHERE id=?", epoch, actual, id)
	require.NoError(t, err)
	checkDate := func(want time.Time) {
		t.Helper()
		var got time.Time
		require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT sent_at FROM messages WHERE id=?", id).Scan(&got))
		assert.True(t, want.Equal(got), "got %v, want %v", got, want)
	}
	out, err := maintenanceOutput(t.Context(), a, "repair-dates")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Dry run")
	checkDate(epoch)
	refused := errors.New("output closed")
	req := api.CLIRunRequest{Args: []string{"repair-dates", "--apply"}}
	err = a.RunCLICommand(t.Context(), req, func(api.CLIRunEvent) error { return refused })
	require.ErrorIs(t, err, refused)
	checkDate(epoch)
	// A regular builder can own BuildMu while waiting on our file lock.
	cachebuild.BuildMu.Lock()
	defer cachebuild.BuildMu.Unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	out, err = maintenanceOutput(ctx, a, req.Args...)
	require.NoError(t, err, out)
	assert.Contains(t, out, "Analytics cache rebuilt.")
	checkDate(actual)
	lock, err := cachebuild.CacheBuilderFileLock(cfg.AnalyticsDir())
	require.NoError(t, err)
	held, err := lock.TryLock()
	require.NoError(t, err)
	require.True(t, held)
	require.NoError(t, lock.Unlock())
	db, err := sql.Open("duckdb", "")
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	var year int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT year FROM read_parquet(?, hive_partitioning=true)", filepath.Join(cfg.AnalyticsDir(), "messages", "**", "*.parquet")).Scan(&year))
	assert.Equal(t, actual.Year(), year)
}

func TestDaemonArchiveEncodingRepair(t *testing.T) {
	cfg := sourceTestConfig(t)
	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	a := &storeAPIAdapter{store: st, config: cfg}
	stubLockedCache(t)
	_, id, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "archive@example.test", "item", "Subject", "body")
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), "UPDATE messages SET subject=?,embed_gen=4 WHERE id=?", "broken\x80", id)
	require.NoError(t, err)
	var output strings.Builder
	err = a.RunCLIRepairEncoding(t.Context(), func(event api.CLIRepairEncodingEvent) error {
		output.WriteString(event.Data)
		return nil
	})
	require.NoError(t, err, output.String())
	assert.Contains(t, output.String(), "Subjects:")
	assert.Contains(t, output.String(), "Analytics cache rebuilt.")
	var subject string
	var needsEmbedding bool
	require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT subject,embed_gen IS NULL FROM messages WHERE id=?", id).Scan(&subject, &needsEmbedding))
	assert.True(t, utf8.ValidString(subject))
	assert.True(t, needsEmbedding)
}

func TestDaemonArchiveCancelRepairWaitingForBuilder(t *testing.T) {
	cfg := sourceTestConfig(t)
	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	_, err := st.GetOrCreateSource("mbox", "fixture@example.test")
	require.NoError(t, err)
	a := &storeAPIAdapter{store: st, config: cfg}
	lock, err := cachebuild.AcquireCacheBuildLock(t.Context(), cfg.AnalyticsDir())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, lock.Unlock()) })
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	waiting := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- a.RunCLIRepairEncoding(ctx, func(e api.CLIRepairEncodingEvent) error {
			if strings.Contains(e.Data, "Waiting for another") {
				close(waiting)
			}
			return nil
		})
	}()
	select {
	case <-waiting:
	case err := <-done:
		require.FailNow(t, "repair returned before waiting", "%v", err)
	case <-t.Context().Done():
		require.FailNow(t, "repair never waited for the builder")
	}
	out, err := maintenanceOutput(t.Context(), a, "remove-account", "fixture@example.test", "--dry-run")
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	require.NoError(t, err, out)
}

func TestDaemonArchivePostgresRepairsSkipAnalytics(t *testing.T) {
	if !store.IsPostgresURL(os.Getenv("MSGVAULT_TEST_DB")) {
		t.Skip("requires PostgreSQL")
	}
	cfg := sourceTestConfig(t)
	st := testutil.NewTestStore(t)
	require.True(t, st.IsPostgreSQL())
	cfg.Data.DatabaseURL = os.Getenv("MSGVAULT_TEST_DB")
	a := &storeAPIAdapter{store: st, config: cfg}
	_, id, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "fixture@example.test", "test", "Subject", "Body")
	require.NoError(t, err)
	actual := time.Date(2012, 4, 3, 10, 0, 0, 0, time.UTC)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind("UPDATE messages SET sent_at=?,internal_date=? WHERE id=?"), time.Unix(0, 0).UTC(), actual, id)
	require.NoError(t, err)
	out, err := maintenanceOutput(t.Context(), a, "repair-dates", "--apply")
	require.NoError(t, err, out)
	assert.Contains(t, out, "Analytics cache not used for PostgreSQL.")
	var text strings.Builder
	err = a.RunCLIRepairEncoding(t.Context(), func(e api.CLIRepairEncodingEvent) error {
		text.WriteString(e.Data)
		return nil
	})
	require.NoError(t, err, text.String())
	assert.Contains(t, text.String(), "No text fields needed repair.")
	assert.NotContains(t, text.String(), "Analytics cache rebuilt.")
	var date time.Time
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT sent_at FROM messages WHERE id=?"), id).Scan(&date))
	assert.True(t, actual.Equal(date))
}

func TestDaemonArchiveCancelAccountCascade(t *testing.T) {
	cfg := sourceTestConfig(t)
	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	st.DB().SetMaxOpenConns(1)
	src, err := st.GetOrCreateSource("mbox", "archive@example.test")
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	conn, err := st.DB().Conn(ctx)
	require.NoError(t, err)
	err = conn.Raw(func(driver any) error {
		raw, ok := sqliteutil.SQLiteConnection(driver)
		if !ok {
			return fmt.Errorf("unexpected driver %T", driver)
		}
		raw.RegisterUpdateHook(func(op int, _, table string, id int64) {
			if op == sqlite3.SQLITE_DELETE && table == "sources" && id == src.ID {
				cancel()
			}
		})
		return nil
	})
	require.NoError(t, conn.Close())
	require.NoError(t, err)
	stubLockedCache(t)
	a := &storeAPIAdapter{store: st, config: cfg}
	out, err := maintenanceOutput(ctx, a, "remove-account", src.Identifier, "--yes")
	require.ErrorIs(t, err, context.Canceled, out)
	_, err = st.GetSourceByIDContext(t.Context(), src.ID)
	require.NoError(t, err)
	tx, err := st.DB().BeginTx(t.Context(), nil)
	require.NoError(t, err)
	_, err = tx.ExecContext(t.Context(), "UPDATE sources SET identifier=? WHERE id=?", "updated@example.test", src.ID)
	require.NoError(t, err)
	require.NoError(t, tx.Commit())
}

func TestDaemonAccountRemovalWarning(t *testing.T) {
	cfg := sourceTestConfig(t)
	st := testutil.NewTestStore(t)
	if st.IsPostgreSQL() {
		cfg.Data.DatabaseURL = os.Getenv("MSGVAULT_TEST_DB")
	}
	const email = "cleanup@example.test"
	hash := strings.Repeat("a", 64)
	path := "aa/" + hash
	seedMessageWithAttachment(t, st, email, "thread", "message", path, hash)
	// A nonempty directory at the blob path makes os.Remove fail even as root.
	kept := seedAttachmentFile(t, cfg.AttachmentsDir(), path+"/kept", "fixture")
	stubLockedCache(t)
	a := &storeAPIAdapter{store: st, config: cfg}
	out, stderr, err := runDaemonSource(t.Context(), t, a, "remove-account", email, "--yes")
	require.NoError(t, err, stderr)
	assert.Contains(t, out, "Account "+email+" removed.")
	assert.Contains(t, stderr, "Warning: could not remove 1 attachment file(s) from disk")
	assert.Contains(t, stderr, path)
	assert.FileExists(t, kept)
	_, err = st.GetSourceByIdentifier(t.Context(), email)
	assert.ErrorIs(t, err, store.ErrSourceNotFound)
}

func TestDaemonRepairAfterCacheLockPanic(t *testing.T) {
	for _, site := range []string{"policy fence", "invalidation"} {
		t.Run(site, func(t *testing.T) {
			cfg := sourceTestConfig(t)
			st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
			a := &storeAPIAdapter{store: st, config: cfg}
			stubLockedCache(t)
			dir := cfg.AnalyticsDir()
			newProbe := cachebuild.CacheBuilderFileLock
			if site == "invalidation" {
				newProbe = cachebuild.CacheBuildFileLock
			}
			probe, err := newProbe(dir)
			require.NoError(t, err)
			available := func() bool {
				ok, err := probe.TryLock()
				require.NoError(t, err)
				if ok {
					require.NoError(t, probe.Unlock())
				}
				return ok
			}
			// Panic only after observing that the command owns the lock.
			held := false
			fail := func() {
				held = !available()
				panic(site)
			}
			cmd := &cobra.Command{Use: "repair-encoding", RunE: func(cmd *cobra.Command, _ []string) error {
				if site == "invalidation" {
					return cachebuild.InvalidateCacheWithPublicationLock(cmd.Context(), dir, func(*flock.Flock) error {
						fail()
						return nil
					})
				}
				release, err := st.AcquireSQLiteConversationPolicyFence(cmd.Context(), store.ConversationPolicyExclusive)
				if err != nil {
					return err
				}
				defer release()
				ctx := onFileLockWait{cmd.Context(), fail}
				rt := repaircmd.Runtime{Store: st, Config: cfg}
				return rt.RepairEncoding(ctx, cmd.OutOrStdout(), cmd.ErrOrStderr())
			}}
			err = a.runMaintenance(t.Context(), cmd, []string{}, nil)
			require.EqualError(t, err, "archive maintenance failed unexpectedly")
			require.True(t, held)
			require.True(t, available(), "panic left the cache lock held")
			require.NoError(t, a.RunCLIRepairEncoding(t.Context(), nil))
		})
	}
}
