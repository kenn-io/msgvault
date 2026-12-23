package cmd

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/carddav"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

// diagLostReply records a lost reply even when the caller retries it, and
// reports whether a new connection still works at that moment.
func diagLostReply(port int, path string, cause error) {
	if !errors.Is(cause, context.DeadlineExceeded) {
		return
	}
	stacks := make([]byte, 8<<20)
	stacks = stacks[:runtime.Stack(stacks, true)]
	transport := &http.Transport{}
	defer transport.CloseIdleConnections()
	start := time.Now()
	fresh := "ok"
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d%s", port, path), nil)
	if err == nil {
		var resp *http.Response
		if resp, err = (&http.Client{Timeout: 5 * time.Second, Transport: transport}).Do(req); err == nil {
			_ = resp.Body.Close()
		}
	}
	if err != nil {
		fresh = err.Error()
	}
	fmt.Fprintf(os.Stderr, "\nDIAGLOST path=%s cause=%v fresh=%q fresh_after=%s\n%s\nDIAGEND\n", path, cause, fresh, time.Since(start), stacks)
}

func assertEndpointOK(t *testing.T, port int, path string) http.Header {
	t.Helper()
	return requireEndpointOK(t.Context(), t, port, path)
}

func requireEndpointOK(ctx context.Context, t require.TestingT, port int, path string) http.Header {
	client := &http.Client{Timeout: 2 * time.Second}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d%s", port, path), nil)
	require.NoError(t, err)
	resp, err := client.Do(req)
	if err != nil {
		diagLostReply(port, path, err)
		// On Windows a reply has gone missing after the server logged it.
		// The goroutines show what the daemon was doing at that moment.
		var goroutines strings.Builder
		_ = pprof.Lookup("goroutine").WriteTo(&goroutines, 1)
		require.NoError(t, err, "GET %s\n%s", path, goroutines.String())
	}
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode, path)
	return resp.Header.Clone()
}

func TestServePingAndHealthRespondWhileArchiveUpgradeBlocked(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	dir := t.TempDir()
	dbPath := filepath.Join(dir, "msgvault.db")
	st, err := store.OpenForTest(t.Context(), dbPath)
	requirements.NoError(err)
	t.Cleanup(func() { _ = st.Close() })
	requirements.NoError(st.InitSchemaContext(t.Context()))

	src, err := st.GetOrCreateSource("gmail", "upgrade-serve@example.com")
	requirements.NoError(err)
	convID, err := st.EnsureConversation(t.Context(), src.ID, "thread-1", "Upgrade")
	requirements.NoError(err)
	msgID, err := st.UpsertMessage(&store.Message{
		SourceID:        src.ID,
		ConversationID:  convID,
		SourceMessageID: "msg-upgrade",
		MessageType:     "email",
		Subject:         sql.NullString{String: "Pending upgrade", Valid: true},
	})
	requirements.NoError(err)

	_, err = st.DB().ExecContext(t.Context(), `
		DROP INDEX IF EXISTS idx_message_recipients_email_from;
		DROP INDEX IF EXISTS idx_attachments_storage_path;
		DELETE FROM applied_migrations WHERE name = 'messages_content_changed_at_backfill';
		UPDATE messages SET content_changed_at = NULL WHERE id = ?;
		UPDATE archive_metadata SET value = ? WHERE key = 'schema_version';
	`, msgID, strconv.Itoa(store.SchemaVersion-1))
	requirements.NoError(err)

	cfg := config.NewDefaultConfig()
	cfg.HomeDir, cfg.Data.DataDir = dir, dir
	cfg.Data.DatabaseURL = dbPath
	cfg.Server.APIPort = freeTCPPort(t)
	cfg.Analytics.Engine = config.AnalyticsEngineSQL
	cfg.Analytics.AutoBuildCache = false
	cfg.Vector.Enabled = false
	requirements.NoError(cfg.Save())

	upgradeStarted := make(chan struct{})
	releaseUpgrade := make(chan struct{})
	oldPrepare := prepareServeSchema
	t.Cleanup(func() { prepareServeSchema = oldPrepare })
	prepareServeSchema = func(ctx context.Context, s *store.Store) (func(context.Context) error, error) {
		finish, err := oldPrepare(ctx, s)
		if err != nil || finish == nil {
			return finish, err
		}
		return func(ctx context.Context) error {
			select {
			case <-upgradeStarted:
			default:
				close(upgradeStarted)
			}
			select {
			case <-releaseUpgrade:
			case <-ctx.Done():
				return ctx.Err()
			}
			return finish(ctx)
		}, nil
	}

	ctx, cancel := context.WithCancel(testInvocationContext(t.Context(), cfg, invocationOptions{}))
	defer cancel()
	cmd := &cobra.Command{Use: "serve"}
	cmd.SetContext(ctx)
	done := make(chan error, 1)
	go func() { done <- runServe(cmd, nil) }()

	waitForServeHealthBounded(t, cfg.Server.APIPort, done)
	select {
	case <-upgradeStarted:
	case <-time.After(10 * time.Second):
		requirements.FailNow("background archive upgrade did not start")
	}

	pingHeaders := assertEndpointOK(t, cfg.Server.APIPort, "/api/ping")
	healthHeaders := assertEndpointOK(t, cfg.Server.APIPort, "/health")
	assertions.Equal("pending", pingHeaders.Get("X-Msgvault-Archive-Upgrade"))
	assertions.Equal("pending", healthHeaders.Get("X-Msgvault-Archive-Upgrade"))

	// Deferred indexes and backfill must not have completed while blocked.
	var idxCount int
	requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT count(*) FROM sqlite_master WHERE type='index' AND name IN ('idx_message_recipients_email_from', 'idx_attachments_storage_path')`).Scan(&idxCount))
	assertions.Zero(idxCount)

	close(releaseUpgrade)
	// A slow poll must not end the wait, so its failure goes to the collector.
	requirements.EventuallyWithT(func(c *assert.CollectT) {
		headers := requireEndpointOK(t.Context(), c, cfg.Server.APIPort, "/api/ping")
		assert.Empty(c, headers.Get("X-Msgvault-Archive-Upgrade"))
	}, 20*time.Second, 50*time.Millisecond, "archive upgrade header must clear after background upgrade finishes")

	requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT count(*) FROM sqlite_master WHERE type='index' AND name IN ('idx_message_recipients_email_from', 'idx_attachments_storage_path')`).Scan(&idxCount))
	assertions.Equal(2, idxCount)
	var contentChangedAt *string
	requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT content_changed_at FROM messages WHERE id = ?`, msgID).Scan(&contentChangedAt))
	assertions.NotNil(contentChangedAt)
	version, err := st.SchemaVersionContext(t.Context())
	requirements.NoError(err)
	assertions.Equal(store.SchemaVersion, version)

	cancel()
	select {
	case err := <-done:
		requirements.NoError(err)
	case <-time.After(20 * time.Second):
		requirements.FailNow("daemon did not stop")
	}
}

func TestServePingAndHealthRespondWhileCardDAVCredentialCommandBlocks(t *testing.T) {
	requirements := require.New(t)

	dir := t.TempDir()
	dbPath := filepath.Join(dir, "msgvault.db")
	st, err := store.OpenForTest(t.Context(), dbPath)
	requirements.NoError(err)
	t.Cleanup(func() { _ = st.Close() })
	requirements.NoError(st.InitSchemaContext(t.Context()))

	secrets := filepath.Join(dir, "client.json")
	requirements.NoError(os.WriteFile(secrets, []byte(`{"web":{"client_id":"synthetic-client","client_secret":"synthetic-secret","redirect_uris":["https://archive.example/"]}}`), 0600))

	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	requirements.NoError(err)
	t.Cleanup(func() { _ = ln.Close() })

	accepted := make(chan net.Conn, 1)
	acceptErr := make(chan error, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			acceptErr <- err
			return
		}
		accepted <- conn
	}()

	cfg := config.NewDefaultConfig()
	cfg.HomeDir, cfg.Data.DataDir = dir, dir
	cfg.Data.DatabaseURL = dbPath
	cfg.Server.APIPort = freeTCPPort(t)
	cfg.Analytics.Engine = config.AnalyticsEngineSQL
	cfg.Analytics.AutoBuildCache = false
	cfg.Vector.Enabled = false
	cfg.OAuth.ClientSecrets = secrets
	cfg.OAuth.Tokens = config.OAuthTokenCommands(testutil.SecretStoreFixture(t))
	cfg.OAuth.Tokens.ReadCommand = append(testutil.SecretCommand(t, "wait-tcp"), ln.Addr().String())
	cfg.CardDAV = config.CardDAVConfig{
		Provider: "google",
		BaseURL:  carddav.GoogleDiscoveryURL,
		Username: "carddav-wait@example.com",
		Enabled:  true,
		Schedule: "0 1 * * *",
	}
	requirements.NoError(cfg.Save())

	_, _, err = st.ReplaceCardDAVDiscoveryContext(t.Context(), store.CardDAVDiscoveryInput{
		BaseURL:      cfg.CardDAV.BaseURL,
		Username:     cfg.CardDAV.Username,
		PrincipalURL: "https://www.googleapis.com/principal/",
		HomeURL:      "https://www.googleapis.com/contacts/",
	})
	requirements.NoError(err)
	requirements.NoError(carddav.SaveCredential(cfg.TokensDir(), carddav.Credential{
		Google:               true,
		BaseURL:              cfg.CardDAV.BaseURL,
		Username:             cfg.CardDAV.Username,
		ConnectionGeneration: 1,
	}))

	ctx, cancel := context.WithCancel(testInvocationContext(t.Context(), cfg, invocationOptions{}))
	defer cancel()
	cmd := &cobra.Command{Use: "serve"}
	cmd.SetContext(ctx)
	done := make(chan error, 1)
	go func() { done <- runServe(cmd, nil) }()

	// Confirm the external credential command launches in the background and
	// hold its live TCP connection.
	var credConn net.Conn
	select {
	case credConn = <-accepted:
		t.Cleanup(func() { _ = credConn.Close() })
	case err := <-acceptErr:
		requirements.NoError(err, "accept CardDAV credential command connection")
	case err := <-done:
		requirements.NoError(err, "runServe exited before CardDAV credential command started")
		requirements.FailNow("runServe exited before CardDAV credential command started")
	case <-time.After(15 * time.Second):
		requirements.FailNow("CardDAV credential command did not start")
	}

	// HTTP /health and /api/ping must respond while the credential command is
	// still blocked in the background.
	waitForServeHealthBounded(t, cfg.Server.APIPort, done)
	assertEndpointOK(t, cfg.Server.APIPort, "/api/ping")
	assertEndpointOK(t, cfg.Server.APIPort, "/health")

	// Prove the very same credential command subprocess is still alive after
	// HTTP became ready: if HTTP waited for the command to finish or hit its
	// 30-second timeout, credConn would already be closed.
	requirements.NoError(credConn.SetDeadline(time.Now().Add(2 * time.Second)))
	_, err = credConn.Write([]byte{'p'})
	requirements.NoError(err, "write liveness probe to running CardDAV credential command")
	var pong [1]byte
	_, err = io.ReadFull(credConn, pong[:])
	requirements.NoError(err, "CardDAV credential command must still be running after HTTP became ready")
	requirements.Equal(byte('p'), pong[0])

	// Cancel while the credential command is demonstrably running, then confirm
	// shutdown exits cleanly and terminates the running command.
	cancel()
	select {
	case err := <-done:
		requirements.NoError(err)
	case <-time.After(20 * time.Second):
		requirements.FailNow("daemon did not stop while CardDAV credential command was blocked")
	}

	requirements.NoError(credConn.SetReadDeadline(time.Now().Add(5 * time.Second)))
	_, err = credConn.Read(pong[:])
	requirements.Error(err, "cancelling daemon must terminate the running CardDAV credential command")
	requirements.NotErrorIs(err, os.ErrDeadlineExceeded, "CardDAV credential command remained running after daemon shutdown")
}

func TestServePingAndHealthRespondWhileConversationPolicyRefreshBlocks(t *testing.T) {
	requirements := require.New(t)

	st, cfg, baseCtx, room := policyRuntimeFixture(t)
	_, err := st.DB().ExecContext(t.Context(), `UPDATE conversation_policy SET effective_tier='full'`)
	requirements.NoError(err)

	policyStarted := make(chan struct{})
	releasePolicy := make(chan struct{})
	oldInit := initializeServeConversationPolicy
	t.Cleanup(func() { initializeServeConversationPolicy = oldInit })
	initializeServeConversationPolicy = func(ctx context.Context, st *store.Store, cfg *config.Config, now time.Time) error {
		select {
		case <-policyStarted:
		default:
			close(policyStarted)
		}
		select {
		case <-releasePolicy:
		case <-ctx.Done():
			return ctx.Err()
		}
		return oldInit(ctx, st, cfg, now)
	}

	ctx, cancel := context.WithCancel(baseCtx)
	defer cancel()
	cmd := &cobra.Command{Use: "serve"}
	cmd.SetContext(ctx)
	done := make(chan error, 1)
	go func() { done <- runServe(cmd, nil) }()

	waitForServeHealthBounded(t, cfg.Server.APIPort, done)
	assertEndpointOK(t, cfg.Server.APIPort, "/api/ping")
	assertEndpointOK(t, cfg.Server.APIPort, "/health")

	select {
	case <-policyStarted:
	case <-time.After(10 * time.Second):
		requirements.FailNow("background conversation policy refresh did not start")
	}

	close(releasePolicy)
	requirements.Eventually(func() bool {
		rows, readErr := st.ListConversationPolicies(t.Context())
		return readErr == nil && len(rows) == 1 && rows[0].ConversationID == room && rows[0].EffectiveTier == conversationpolicy.Cold
	}, 20*time.Second, 20*time.Millisecond, "background conversation policy refresh must demote the quiet room")

	cancel()
	select {
	case err := <-done:
		requirements.NoError(err)
	case <-time.After(20 * time.Second):
		requirements.FailNow("daemon did not stop")
	}
}

func TestRunCardDAVScheduleReconcileRetriesOnFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		var attempts atomic.Int32
		done := make(chan struct{})
		go func() {
			defer close(done)
			runCardDAVScheduleReconcile(ctx, func(context.Context) error {
				if attempts.Add(1) < 3 {
					return errors.New("transient secret store error")
				}
				return nil
			}, slog.New(slog.DiscardHandler))
		}()

		<-done
		assert.Equal(t, int32(3), attempts.Load(), "reconcile must retry until it succeeds")
	})

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		firstAttempt := make(chan struct{})
		done := make(chan struct{})
		go func() {
			defer close(done)
			runCardDAVScheduleReconcile(ctx, func(context.Context) error {
				select {
				case <-firstAttempt:
				default:
					close(firstAttempt)
				}
				return errors.New("persistent error")
			}, slog.New(slog.DiscardHandler))
		}()

		<-firstAttempt
		cancel()
		<-done
	})
}
