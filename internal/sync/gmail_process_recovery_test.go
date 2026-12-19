//go:build unix

package sync

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/gmail"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	testemail "go.kenn.io/msgvault/internal/testutil/email"
)

// This complements the provider-boundary exits in gmail_recovery_state_test.go:
// kill a live writer after the page commit, before its checkpoint, using the
// production SQLite opener. It proves process recovery, not power-loss safety.
func TestGmailPagePersistenceProcessRecovery(t *testing.T) {
	testutil.SkipIfPostgres(t, "production SQLite WAL/FULL process recovery")
	require := require.New(t)
	path := filepath.Join(t.TempDir(), "archive.db")
	st := openPageRecoveryStore(t, path)
	_, err := New(pageRecoveryMock(false), st, nil).Full(t.Context(), testEmail)
	require.NoError(err)
	source, err := st.GetSourceByIdentifier(t.Context(), testEmail)
	require.NoError(err)
	baseline, err := st.MessageExistsBatchContext(t.Context(), source.ID, []string{"m0"})
	require.NoError(err)
	require.Len(baseline, 1)
	require.NoError(st.Close(), "parent must release all archive handles before the child starts")

	seen := killPageRecoveryChild(t, path)
	require.Equal(baseline["m0"], seen.IDs["m0"])

	// Reopen before startup repair; observe what survived the process, rather
	// than inferring durability from the child's progress notification alone.
	info, err := os.Stat(path + "-wal")
	require.NoError(err)
	require.Positive(info.Size())
	st, err = store.OpenReadOnlyContext(t.Context(), path)
	require.NoError(err)
	readOnly := st
	t.Cleanup(func() { require.NoError(readOnly.Close()) })
	afterKill := readPageRecoveryState(t, st, source.ID)
	require.Equal(seen, afterKill)
	assertPageRecoveryBoundary(t, afterKill)
	require.Equal("1000", afterKill.SourceCursor)
	// Each integrity query runs once on this fresh, read-only handle.
	var integrity string
	require.NoError(st.DB().QueryRowContext(t.Context(), "PRAGMA integrity_check").Scan(&integrity))
	require.Equal("ok", integrity)
	fk, err := st.DB().QueryContext(t.Context(), "PRAGMA foreign_key_check")
	require.NoError(err)
	defer func() { _ = fk.Close() }()
	require.False(fk.Next())
	require.NoError(fk.Err())
	require.NoError(fk.Close())
	require.NoError(st.Close())
	st, err = store.OpenContext(t.Context(), path)
	require.NoError(err)
	t.Cleanup(func() { require.NoError(st.Close()) })

	recovered, err := st.RecoverSyncRunsContext(t.Context(), time.Now().UTC())
	require.NoError(err)
	require.Equal(int64(1), recovered)
	failed := readPageRecoveryState(t, st, source.ID)
	require.Equal(store.SyncStatusFailed, failed.Run.Status)
	require.Equal(afterKill.Run.ID, failed.Run.ID)
	require.Equal(afterKill.Run.CursorBefore, failed.Run.CursorBefore)
	require.Equal(afterKill.Run.CursorAfter, failed.Run.CursorAfter)
	require.Equal(afterKill.Run.MessagesProcessed, failed.Run.MessagesProcessed)
	require.Equal(afterKill.Run.MessagesAdded, failed.Run.MessagesAdded)
	require.Equal(afterKill.IDs, failed.IDs)
	require.Equal(afterKill.RAW, failed.RAW)
	require.NoError(st.InitSchema())

	api := &pageRecoveryAPI{MockAPI: pageRecoveryMock(true)}
	summary, err := New(api, st, nil).Full(t.Context(), testEmail)
	require.NoError(err)
	require.True(summary.WasResumed)
	require.Equal("page_1", summary.ResumedFromToken)
	require.Zero(summary.Errors)
	require.Equal([]string{"page_1", "page_2"}, api.tokens, "re-read the committed, uncheckpointed page")
	require.Equal([]string{"m2"}, api.GetMessageCalls, "verified local RAW needs no second download")
	ids := assertPageRecoveryMessages(t, st, source.ID, 3)
	for id, localID := range afterKill.IDs {
		require.Equal(localID, ids[id], "preserve the local ID for %s", id)
	}
	latest, err := st.GetLatestSyncContext(t.Context(), source.ID, 0)
	require.NoError(err)
	require.Equal(store.SyncStatusCompleted, latest.Status)
	require.Equal(int64(3), latest.MessagesProcessed)
	_, err = st.GetLatestCheckpointedSyncContext(t.Context(), source.ID)
	require.ErrorIs(err, store.ErrSyncRunNotFound, "completion supersedes the abandoned checkpoint")
	source, err = st.GetSourceByIDContext(t.Context(), source.ID)
	require.NoError(err)
	require.Equal("1000", source.SyncCursor.String, "ordinary Full preserves the consumed History cursor")

	// Only Incremental consumes History; the completed full scan cannot skip it.
	api = &pageRecoveryAPI{MockAPI: pageRecoveryMock(true)}
	summary, err = New(api, st, nil).Incremental(t.Context(), source)
	require.NoError(err)
	require.Zero(summary.Errors)
	require.Equal([]uint64{1000}, api.HistoryCalls)
	require.Empty(api.GetMessageCalls)
	source, err = st.GetSourceByIDContext(t.Context(), source.ID)
	require.NoError(err)
	require.Equal("2000", source.SyncCursor.String)
	require.Equal(ids, assertPageRecoveryMessages(t, st, source.ID, 3))

	api = &pageRecoveryAPI{MockAPI: pageRecoveryMock(true)}
	summary, err = New(api, st, nil).Full(t.Context(), testEmail)
	require.NoError(err)
	require.False(summary.WasResumed)
	require.Zero(summary.Errors)
	require.Equal([]string{"", "page_1", "page_2"}, api.tokens)
	require.Empty(api.GetMessageCalls, "a further full replay must reuse retained RAW")
	require.Equal(ids, assertPageRecoveryMessages(t, st, source.ID, 3))
	source, err = st.GetSourceByIDContext(t.Context(), source.ID)
	require.NoError(err)
	require.Equal("2000", source.SyncCursor.String)
	t.Log("page recovery: boundary verified, SIGKILL reaped, archive reopened, resume and replay converged")
}

type pageRecoveryAPI struct {
	*gmail.MockAPI

	tokens []string
}

func (a *pageRecoveryAPI) ListMessages(ctx context.Context, query, token string) (*gmail.MessageListResponse, error) {
	a.tokens = append(a.tokens, token)
	return a.MockAPI.ListMessages(ctx, query, token)
}

func pageRecoveryMock(complete bool) *gmail.MockAPI {
	api := gmail.NewMockAPI()
	api.Profile = &gmail.Profile{EmailAddress: testEmail, HistoryID: 1000}
	api.HistoryID = 1000
	ids := []string{"m0"}
	if complete {
		api.Profile.HistoryID, api.HistoryID = 2000, 2000
		ids = append(ids, "m1", "m2")
	}
	for _, id := range ids {
		api.AddMessage(id, pageRecoveryRAW(id), []string{"INBOX"})
		api.MessagePages = append(api.MessagePages, []string{id})
	}
	return api
}

func pageRecoveryRAW(id string) []byte {
	return testemail.NewMessage().Subject("Page recovery " + id).
		Body("Synthetic payload for " + id).Bytes()
}

func openPageRecoveryStore(t *testing.T, path string) *store.Store {
	t.Helper()
	require := require.New(t)
	st, err := store.OpenContext(t.Context(), path)
	require.NoError(err)
	// Also close on a failed precondition. Close is idempotent when the parent
	// explicitly closes this handle before spawning the child.
	t.Cleanup(func() { require.NoError(st.Close()) })
	var mode string
	var synchronous, foreignKeys int
	require.NoError(st.DB().QueryRowContext(t.Context(), "PRAGMA journal_mode").Scan(&mode))
	require.NoError(st.DB().QueryRowContext(t.Context(), "PRAGMA synchronous").Scan(&synchronous))
	require.NoError(st.DB().QueryRowContext(t.Context(), "PRAGMA foreign_keys").Scan(&foreignKeys))
	require.Equal("wal", mode)
	require.Equal(2, synchronous, "use product FULL, not OpenForTest's OFF")
	require.Equal(1, foreignKeys)
	require.NoError(st.InitSchema())
	return st
}

type pageRecoveryState struct {
	PID          int                    `json:"PID"`
	SourceCursor string                 `json:"SourceCursor"`
	IDs          map[string]int64       `json:"IDs"`
	RAW          map[string][]byte      `json:"RAW"`
	Run          pageRecoveryCheckpoint `json:"Run"`
}

// Compare the durable resume contract across the JSON barrier and reopen,
// without coupling it to timestamp serialization or recovery's terminal time.
type pageRecoveryCheckpoint struct {
	ID                int64  `json:"ID"`
	SourceID          int64  `json:"SourceID"`
	Status            string `json:"Status"`
	CursorBefore      string `json:"CursorBefore"`
	CursorAfter       string `json:"CursorAfter"`
	MessagesProcessed int64  `json:"MessagesProcessed"`
	MessagesAdded     int64  `json:"MessagesAdded"`
}

func readPageRecoveryState(t *testing.T, st *store.Store, sourceID int64) pageRecoveryState {
	t.Helper()
	require := require.New(t)
	source, err := st.GetSourceByIDContext(t.Context(), sourceID)
	require.NoError(err)
	ids, err := st.MessageExistsBatchContext(t.Context(), sourceID, []string{"m0", "m1", "m2"})
	require.NoError(err)
	raw := make(map[string][]byte, len(ids))
	for id, localID := range ids {
		raw[id], err = st.GetMessageRawContext(t.Context(), localID)
		require.NoError(err)
	}
	run, err := st.GetLatestCheckpointedSyncContext(t.Context(), sourceID)
	require.NoError(err)
	return pageRecoveryState{
		SourceCursor: source.SyncCursor.String, IDs: ids, RAW: raw,
		Run: pageRecoveryCheckpoint{
			ID: run.ID, SourceID: run.SourceID, Status: run.Status,
			CursorBefore: run.CursorBefore.String, CursorAfter: run.CursorAfter.String,
			MessagesProcessed: run.MessagesProcessed, MessagesAdded: run.MessagesAdded,
		},
	}
}

func assertPageRecoveryBoundary(t *testing.T, state pageRecoveryState) {
	t.Helper()
	require := require.New(t)
	require.Len(state.IDs, 2)
	require.Contains(state.IDs, "m0")
	require.Contains(state.IDs, "m1")
	require.NotContains(state.IDs, "m2")
	for id := range state.IDs {
		require.Equal(pageRecoveryRAW(id), state.RAW[id], "RAW persisted for %s", id)
	}
	require.Equal(store.SyncStatusRunning, state.Run.Status)
	require.Equal("page_1", state.Run.CursorBefore)
	require.Equal("2000", state.Run.CursorAfter, "starting Full History boundary is durable")
	require.Equal(int64(1), state.Run.MessagesProcessed)
	require.Zero(state.Run.MessagesAdded, "page one already existed; page two is not checkpointed")
}

func assertPageRecoveryMessages(t *testing.T, st *store.Store, sourceID int64, count int) map[string]int64 {
	t.Helper()
	require := require.New(t)
	ids, err := st.MessageExistsBatchContext(t.Context(), sourceID, []string{"m0", "m1", "m2"})
	require.NoError(err)
	require.Len(ids, count)
	var rows int
	require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM messages WHERE source_id=?", sourceID).Scan(&rows))
	require.Equal(count, rows, "no duplicate or unexpected archive rows")
	for id, localID := range ids {
		raw, err := st.GetMessageRawContext(t.Context(), localID)
		require.NoError(err)
		require.Equal(pageRecoveryRAW(id), raw, "RAW preserved for %s", id)
	}
	debt, err := st.ListUnresolvedSyncItemErrors(t.Context(), sourceID)
	require.NoError(err)
	require.Empty(debt)
	return ids
}

type pageRecoveryProgress struct {
	recoveryProgress

	t        *testing.T
	st       *store.Store
	sourceID int64
	ready    *os.File
}

func (p *pageRecoveryProgress) OnProgress(processed, _, _ int64) {
	if processed != 2 {
		return
	}
	state := readPageRecoveryState(p.t, p.st, p.sourceID)
	assertPageRecoveryBoundary(p.t, state)
	state.PID = os.Getpid()
	require.NoError(p.t, json.NewEncoder(p.ready).Encode(state))
	// Hold the production OnProgress callback before saveFullCheckpoint. EOF
	// means the parent went away; fail rather than continuing the sync.
	_, err := io.ReadFull(os.Stdin, make([]byte, 1))
	require.FailNow(p.t, "page recovery worker must be killed while parked", "stdin: %v", err)
}

func TestGmailPagePersistenceCrashWorker(t *testing.T) {
	path := os.Getenv("MSGVAULT_TEST_PAGE_CRASH_DB")
	if path == "" {
		return
	}
	st := openPageRecoveryStore(t, path)
	source, err := st.GetSourceByIdentifier(t.Context(), testEmail)
	require.NoError(t, err)
	ready := os.NewFile(3, "page-persisted")
	require.NotNil(t, ready)
	t.Cleanup(func() { require.NoError(t, ready.Close()) })
	_, err = New(pageRecoveryMock(true), st, nil).WithProgress(&pageRecoveryProgress{
		t: t, st: st, sourceID: source.ID, ready: ready,
	}).Full(t.Context(), testEmail)
	require.FailNow(t, "worker did not reach the uncheckpointed page", "sync: %v", err)
}

func killPageRecoveryChild(t *testing.T, path string) pageRecoveryState {
	t.Helper()
	require := require.New(t)
	reader, writer, err := os.Pipe()
	require.NoError(err)
	t.Cleanup(func() { _ = reader.Close() })
	t.Cleanup(func() { _ = writer.Close() })
	// A pipe deadline bounds the real subprocess barrier; no timing estimate
	// determines when the child is killed. Closing reader also unblocks Decode.
	require.NoError(reader.SetReadDeadline(time.Now().Add(45 * time.Second)))
	executable, err := os.Executable()
	require.NoError(err)
	cmd := exec.CommandContext(t.Context(), executable, "-test.run=^TestGmailPagePersistenceCrashWorker$", "-test.v", "-test.timeout=60s")
	cmd.WaitDelay = 5 * time.Second
	cmd.Env = append(os.Environ(), "MSGVAULT_TEST_PAGE_CRASH_DB="+path)
	cmd.ExtraFiles = []*os.File{writer}
	stdin, err := cmd.StdinPipe()
	require.NoError(err)
	t.Cleanup(func() { _ = stdin.Close() })
	output, err := os.Create(filepath.Join(filepath.Dir(path), "child.log"))
	require.NoError(err)
	t.Cleanup(func() { require.NoError(output.Close()) })
	cmd.Stdout, cmd.Stderr = output, output
	require.NoError(cmd.Start())
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
		log, err := os.ReadFile(output.Name())
		require.NoError(err)
		t.Logf("page recovery child: %s", log)
	})
	require.NoError(writer.Close())
	var seen pageRecoveryState
	require.NoError(json.NewDecoder(reader).Decode(&seen), "child did not attest the persistence boundary")
	require.Equal(cmd.Process.Pid, seen.PID)
	assertPageRecoveryBoundary(t, seen)
	seen.PID = 0 // The persisted state is independent of the observing process.
	observer, err := store.OpenReadOnlyContext(t.Context(), path)
	require.NoError(err)
	t.Cleanup(func() { require.NoError(observer.Close()) })
	require.Equal(seen, readPageRecoveryState(t, observer, seen.Run.SourceID), "independent reader sees committed data before kill")
	require.NoError(observer.Close())
	// Kill only the exact child whose completed writes were attested above.
	require.NoError(cmd.Process.Kill())
	var exit *exec.ExitError
	require.ErrorAs(cmd.Wait(), &exit)
	status, ok := exit.Sys().(syscall.WaitStatus)
	require.True(ok)
	require.True(status.Signaled())
	require.Equal(syscall.SIGKILL, status.Signal())
	return seen
}
