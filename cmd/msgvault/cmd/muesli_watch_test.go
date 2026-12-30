package cmd

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/muesli"
)

func TestMuesliWatchRejectsPartialOrForcedScans(t *testing.T) {
	cfg := config.NewDefaultConfig()
	cfg.Remote.URL = "https://archive.example.com"
	off := false
	cfg.Muesli = []config.MuesliSource{{DBPath: filepath.Join(t.TempDir(), "muesli.db"), Contacts: &off, Identifier: "recorder", AccountEmail: "user@example.com", Enabled: true, Schedule: "* * * * *"}}
	for _, flag := range []string{"limit", "after", "full", "build-cache", "meeting-id"} {
		t.Run(flag, func(t *testing.T) {
			command := newSyncMuesliCmd()
			command.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{}))
			require.NoError(t, command.Flags().Set("watch", "true"))
			values := map[string]string{"meeting-id": "42", "limit": "1", "after": "2026-09-01", "full": "true", "build-cache": "true"}
			require.NoError(t, command.Flags().Set(flag, values[flag]))
			err := command.RunE(command, nil)
			require.ErrorContains(t, err, "--watch cannot combine")
		})
	}
}

func TestMuesliWatchFailureReasonsDoNotEchoValues(t *testing.T) {
	const privateValue = "synthetic-contact@example.com"
	for _, tc := range []struct {
		name string
		err  error
		hint string
	}{
		{"credentials", &daemonclient.APIError{Status: http.StatusUnauthorized, Message: privateValue}, "credentials"},
		{"registration", &daemonclient.APIError{Status: http.StatusNotFound, Code: "source_not_found", Message: privateValue}, "add-muesli"},
		{"version", &daemonclient.APIError{Status: http.StatusNotFound, Message: privateValue}, "endpoint"},
		{"rejection", &daemonclient.APIError{Status: http.StatusUnprocessableEntity, Message: privateValue}, "registration"},
		{"validation", fmt.Errorf("%s: %w", privateValue, muesli.ErrRemoteValidation), "validation"},
		{"size", fmt.Errorf("%s: %w", privateValue, muesli.ErrRemoteTooLarge), "16 MiB"},
		{"recording size", fmt.Errorf("%s: %w", privateValue, muesli.ErrRecordingTooLarge), "recording_max_bytes"},
		{"mixed", errors.Join(muesli.ErrRemoteValidation, &daemonclient.APIError{Status: http.StatusUnauthorized, Message: privateValue}), "credentials"},
		{"local", errors.New(privateValue), "local files"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reason := recorderWatchFailureReason("muesli", tc.err, muesliRecordErrors, muesli.ErrRemoteTooLarge)
			assert.Contains(t, reason, tc.hint)
			assert.NotContains(t, reason, privateValue)
		})
	}
}

func TestMuesliWatchBusyMessageDoesNotEchoDaemonValues(t *testing.T) {
	synctest.Test(t, testMuesliWatchBusyMessage)
}

func testMuesliWatchBusyMessage(t *testing.T) {
	t.Helper()
	assert := assert.New(t)
	require := require.New(t)
	path := filepath.Join(t.TempDir(), "muesli.db")
	db, err := sql.Open("sqlite3", path)
	require.NoError(err)
	defer func() { _ = db.Close() }()
	_, err = db.ExecContext(t.Context(), `CREATE TABLE meetings (id INTEGER PRIMARY KEY,title TEXT,start_time TEXT,created_at TEXT,raw_transcript TEXT); INSERT INTO meetings VALUES(42,'Planning','2026-09-01T14:00:00Z','2026-09-01 14:00:03','Synthetic transcript')`)
	require.NoError(err)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	var requests atomic.Int32
	// Exercise the daemon's existing operation_in_progress HTTP contract.
	// A scheduled-sync gate label can contain account identity values.
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal("/api/v1/import/muesli", r.URL.Path)
		assert.Equal("synthetic-owner-key", r.Header.Get("X-Api-Key"))
		w.Header().Set("Content-Type", "application/json")
		if requests.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":"operation_in_progress","message":"scheduled sync of synthetic-private@example.com"}`))
			return
		}
		_, _ = w.Write([]byte(`{"status":"unchanged","source_id":1}`))
		cancel()
	}))
	previousTransport := http.DefaultTransport
	http.DefaultTransport = server.Client().Transport
	t.Cleanup(func() { http.DefaultTransport = previousTransport })
	cfg := config.NewDefaultConfig()
	cfg.Remote = config.RemoteConfig{URL: "http://127.0.0.1", APIKey: "synthetic-owner-key", AllowInsecure: true}
	off := false
	cfg.Muesli = []config.MuesliSource{{Identifier: "recorder", AccountEmail: "user@example.com", DBPath: path, Contacts: &off, Enabled: true, Schedule: "* * * * *"}}
	command := newSyncMuesliCmd()
	require.NoError(command.Flags().Set("watch", "true"))
	command.SetContext(testInvocationContext(ctx, cfg, invocationOptions{}))
	command.SetOut(io.Discard)
	var diagnostics bytes.Buffer
	command.SetErr(&diagnostics)
	err = command.RunE(command, []string{"recorder"})
	require.ErrorIs(err, context.Canceled)
	assert.Equal(int32(2), requests.Load())
	assert.Contains(diagnostics.String(), "daemon is busy; waiting to retry")
	assert.NotContains(diagnostics.String(), "synthetic-private@example.com")
}

func TestMuesliRemoteRejectsNegativeMeetingSelector(t *testing.T) {
	cfg := config.NewDefaultConfig()
	cfg.Remote.URL = "https://archive.example.com"
	off := false
	cfg.Muesli = []config.MuesliSource{{Identifier: "recorder", AccountEmail: "user@example.com", DBPath: filepath.Join(t.TempDir(), "missing.db"), Contacts: &off, Enabled: true, Schedule: "* * * * *"}}
	command := newSyncMuesliCmd()
	require.NoError(t, command.Flags().Set("watch", "true"))
	require.NoError(t, command.Flags().Set("meeting-id", "-1"))
	command.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{}))
	err := command.RunE(command, []string{"recorder"})
	require.ErrorContains(t, err, "--meeting-id must be positive")
}

func TestMuesliWatchCancellationDoesNotReportFailure(t *testing.T) {
	for _, cancelOnScan := range []int{1, 2} {
		t.Run(fmt.Sprintf("scan%d", cancelOnScan), func(t *testing.T) {
			require := require.New(t)
			sources, err := meetingWatchSources([]config.MuesliSource{{Identifier: "recorder", Enabled: true, Schedule: "* * * * *"}}, func(s config.MuesliSource) bool { return s.Enabled }, func(s config.MuesliSource) string { return s.Schedule })
			require.NoError(err)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			scans, reports := 0, 0
			err = runMeetingWatch(ctx, sources, func(context.Context, config.MuesliSource) error {
				scans++
				if scans == cancelOnScan {
					cancel()
					return context.Canceled
				}
				return nil
			}, func(context.Context, time.Time) error { return nil }, func(error) { reports++ })
			require.ErrorIs(err, context.Canceled)
			assert.Zero(t, reports, "deliberate cancellation must not claim a future retry")
		})
	}
}
