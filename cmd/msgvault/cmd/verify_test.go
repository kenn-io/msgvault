package cmd

import (
	"bytes"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/oauth"
	"go.kenn.io/msgvault/internal/store"
	syncer "go.kenn.io/msgvault/internal/sync"
)

// serial: http.DefaultTransport is a process global.
func TestDaemonVerifyRawSamples(t *testing.T) {
	// The configured path is separate from the open archive. Only Gmail's
	// profile response is simulated.
	savedTransport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = savedTransport })
	http.DefaultTransport = testTransport(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodGet || req.URL.String() != "https://gmail.googleapis.com/gmail/v1/users/me/profile" {
			return nil, fmt.Errorf("unexpected request: %s %s", req.Method, req.URL)
		}
		body := `{"emailAddress":"verify@example.test","messagesTotal":1,"historyId":"100"}`
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header),
			Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})

	malformed := []byte("Content-Type: multipart/mixed\r\n\r\nmissing boundary")
	st := lendTestArchive(t)
	for _, tc := range []struct {
		name           string
		raw            []byte
		wantVerified   int
		wantErrors     int
		wantError      string
		damage         bool
		extraMalformed int
	}{
		{
			name:         "valid_empty_body",
			raw:          []byte("From: sender@example.test\r\nSubject: Original\r\n\r\n"),
			wantVerified: 1,
		},
		{
			name:       "empty_zlib",
			raw:        []byte{},
			wantErrors: 1,
			wantError:  "empty raw MIME",
		},
		{name: "damaged", raw: []byte("original"), damage: true, wantErrors: 1, wantError: "db error"},
		{name: "mixed", extraMalformed: 6, wantErrors: 7, wantError: "missing raw MIME"},
		{
			name:       "malformed_mime",
			raw:        malformed,
			wantErrors: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			_, invocation := setupCommandOAuth(t)
			putCommandToken(t, invocation, "verify@example.test", oauth.Scopes)
			_, err := st.DB().ExecContext(t.Context(), `DELETE FROM sources`)
			require.NoError(err, "each case samples only its own messages")
			adapter := &storeAPIAdapter{store: st, config: invocation.cfg, logger: invocation.logger}
			source, err := st.GetOrCreateSource("gmail", "verify@example.test")
			require.NoError(err)
			conversationID, err := st.EnsureConversation(t.Context(), source.ID, "thread", "Original")
			require.NoError(err)
			add := func(i int, raw []byte) int64 {
				t.Helper()
				id, err := st.UpsertMessage(&store.Message{SourceID: source.ID, ConversationID: conversationID,
					SourceMessageID: fmt.Sprintf("synthetic-verify-%d", i), MessageType: store.MessageTypeEmail})
				require.NoError(err)
				if raw != nil {
					require.NoError(st.UpsertMessageRaw(id, raw))
				}
				return id
			}
			for i := range tc.extraMalformed {
				add(i, malformed)
			}
			id := add(tc.extraMalformed, tc.raw)
			if tc.damage {
				_, err = st.DB().ExecContext(t.Context(), st.Rebind("UPDATE message_raw SET raw_data = ? WHERE message_id = ?"), []byte("damaged"), id)
				require.NoError(err)
			}
			var buf bytes.Buffer
			req := api.CLIVerifyRequest{Email: "verify@example.test", SampleSize: 10, JSON: true}
			emit := func(event api.CLIVerifyEvent) error {
				if event.Type == "exit_code" {
					return nil
				}
				assert.Equal("stdout", event.Type)
				buf.WriteString(event.Data)
				return nil
			}
			err = adapter.RunCLIVerify(t.Context(), req, emit)
			output := buf.String()
			wantFailure := "1 checked message has no readable stored copy"
			if tc.extraMalformed > 0 {
				wantFailure = "1 of 7 checked messages has no readable stored copy"
			}
			if tc.wantError != "" {
				require.EqualError(err, wantFailure)
			} else {
				require.NoError(err)
			}
			var result syncer.Verification
			require.NoError(json.Unmarshal([]byte(output), &result))
			assert.Equal(!st.IsPostgreSQL(), result.DatabaseIntegrityChecked)
			assert.True(result.ArchiveAccountFound)
			assert.Equal(tc.wantVerified, result.SampleVerified)
			assert.Equal(tc.wantErrors, result.SampleErrors)
			if tc.wantError != "" {
				req.JSON = false
				buf.Reset()
				err = adapter.RunCLIVerify(t.Context(), req, emit)
				output = buf.String()
				require.EqualError(err, wantFailure)
				_, details, found := strings.Cut(output, "\n  - msg ")
				require.True(found, output)
				assert.True(strings.HasPrefix(details, fmt.Sprintf("%d: %s", id, tc.wantError)), output)
				if tc.extraMalformed > 0 {
					assert.Equal(5, strings.Count(output, "  - msg "))
					assert.Contains(output, "... and 2 more")
				}
			}
		})
	}
}

// TestIsFTSIntegrityError_Classification verifies that the hint-classifier
// cleanly separates FTS5 shadow-table errors (which rebuild-fts can fix)
// from core-table errors (which need .recover). Messages come from real
// PRAGMA integrity_check output; the shapes below are what users will see.
func TestIsFTSIntegrityError_Classification(t *testing.T) {
	tests := []struct {
		msg    string
		wantFT bool
	}{
		{
			msg:    "malformed inverted index for FTS5 table main.messages_fts",
			wantFT: true,
		},
		{
			msg:    "row 42 missing from index messages_fts_idx",
			wantFT: true,
		},
		{
			msg:    "Tree 26 page 8231140 cell 2: Rowid 421177 out of order",
			wantFT: false,
		},
		{
			msg:    "non-unique entry in index sqlite_autoindex_messages_1",
			wantFT: false,
		},
		{
			msg:    "",
			wantFT: false,
		},
	}

	for _, tc := range tests {
		got := isFTSIntegrityError(tc.msg)
		assert.Equal(t, tc.wantFT, got, "isFTSIntegrityError(%q)", tc.msg)
	}
}

func TestDaemonVerifyStreamFailureStopsBeforeGmail(t *testing.T) {
	_, state := setupCommandOAuth(t)
	adapter := &storeAPIAdapter{store: lendTestArchive(t), config: state.cfg, logger: state.logger}
	disconnected := errors.New("stream disconnected")
	err := adapter.RunCLIVerify(t.Context(), api.CLIVerifyRequest{Email: "--config=/tmp/other.toml"}, func(event api.CLIVerifyEvent) error {
		assert.Contains(t, event.Data, "integrity check")
		return disconnected
	})
	require.ErrorIs(t, err, disconnected)
}

// serial: http.DefaultTransport is a process global.
func TestDaemonVerifyAndRepairMessageNetworkFailureExitUnavailable(t *testing.T) {
	_, state := setupCommandOAuth(t)
	st := lendTestArchive(t)
	email := "verify-net@example.test"
	putCommandToken(t, state, email, oauth.Scopes)
	src, err := st.GetOrCreateSource("gmail", email)
	require.NoError(t, err)
	convID, err := st.EnsureConversation(t.Context(), src.ID, "thread-net", "Subject")
	require.NoError(t, err)
	_, err = st.UpsertMessage(&store.Message{
		ConversationID:  convID,
		SourceID:        src.ID,
		SourceMessageID: "gmail-net-1",
		MessageType:     "email",
		Subject:         sql.NullString{String: "Subject", Valid: true},
	})
	require.NoError(t, err)

	adapter := &storeAPIAdapter{store: st, config: state.cfg, logger: state.logger}
	router := api.NewServerWithOptions(api.ServerOptions{
		Config: state.cfg,
		Store:  adapter,
		Logger: state.logger,
	}).Router()

	savedTransport := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = savedTransport })
	http.DefaultTransport = testTransport(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "daemon.example.test" {
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			resp := rec.Result()
			resp.Request = req
			return resp, nil
		}
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
	})

	remoteCtx := configureRemoteSyncTest(t, "http://daemon.example.test")

	t.Run("verify", func(t *testing.T) {
		savedSkip := verifySkipDBCheck
		t.Cleanup(func() { verifySkipDBCheck = savedSkip })
		verifySkipDBCheck = true

		synctest.Test(t, func(t *testing.T) {
			cmd := &cobra.Command{Use: "verify"}
			cmd.SetContext(remoteCtx)
			cmd.SetOut(&bytes.Buffer{})
			cmd.SetErr(&bytes.Buffer{})

			err := runVerifyHTTP(cmd, email)
			require.Error(t, err)
			assert.False(t, cmd.SilenceErrors, "diagnostic error text must not be suppressed")
			assert.Contains(t, err.Error(), "connection refused")
			assert.Equal(t, 7, ExitCode(err))
		})
	})

	t.Run("repair-message", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			cmd := newRepairMessageCmd(defaultRepairMessageCommandDeps())
			cmd.SetContext(remoteCtx)
			cmd.SetOut(&bytes.Buffer{})
			cmd.SetErr(&bytes.Buffer{})
			cmd.SetArgs([]string{"gmail-net-1", "--source-id", strconv.FormatInt(src.ID, 10)})

			err := cmd.Execute()
			require.Error(t, err)
			assert.False(t, cmd.SilenceErrors, "diagnostic error text must not be suppressed")
			assert.Contains(t, err.Error(), "connection refused")
			assert.Equal(t, 7, ExitCode(err))
		})
	})
}
