package msmail

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/importer"
	"go.kenn.io/msgvault/internal/msgraph"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

// fakeGraph is a Graph mail server that applies what it is given. It holds
// folders and messages, and a change log. A deltaLink encodes a position in
// that log, so the next delta returns only the changes made after it.
type fakeGraph struct {
	t   *testing.T
	srv *httptest.Server

	mu         sync.Mutex
	folders    []string            // folder IDs, in list order
	names      map[string]string   // folder ID -> display name, when not derived from the ID
	folder     map[string]string   // message ID -> folder ID; absent when deleted
	log        []change            // one entry per change
	expired    map[string]bool     // folder IDs whose next delta reports an expired token
	gone       map[string]bool     // folder IDs whose every delta answers 410
	version    map[string]int      // message ID -> content version
	categories map[string][]string // present entries are authoritative category snapshots
	read       map[string]bool     // present entries are the message's isRead
	// omitReadInDelta answers delta pages without isRead, as cursors created
	// before isRead was selected do.
	omitReadInDelta bool

	draft          bool
	draftByID      map[string]bool
	omitIsDraft    bool
	rawByID        map[string]string
	beforeDelta    func(folder string)
	goneOnceValue  map[string]bool
	invite         bool
	withAttachment map[string]bool      // message IDs whose MIME carries a file
	shifted        map[string]bool      // message IDs whose file moves to another part
	attachmentBody map[string]string    // message ID -> base64 file content
	broken         map[string]bool      // message IDs whose MIME does not parse
	goneOnValue    map[string]bool      // message IDs deleted just before their $value
	badLookup      map[string]bool      // message IDs whose metadata lookup answers 400
	lookupErr      map[string]httpError // message IDs whose metadata lookup returns a custom error
	badValue       map[string]bool      // message IDs whose $value answers 400
	attachDir      string               // attachments directory; a fresh one when empty
	throttle       bool                 // answer the next $value with 429 once
	denied         bool                 // answer move and permanentDelete with 403
	moveInDelta    bool
	pageSize       int
	stopAt         int    // fail the delta page at this skip offset, when non-zero
	stopStatus     int    // HTTP status returned by stopAt
	stopInDelta    bool   // stopAt applies to incremental pages instead of a walk
	changeOnWalk   string // change this message's MIME when the next walk starts

	mimeCalls     atomic.Int32
	walkStarts    atomic.Int32 // delta requests with no token and no nextLink
	expiredStatus int
}

// change records a message and the folder it was in before the change.
type change struct{ id, from string }

type httpError struct {
	status int
	body   string
}

func newFakeGraph(t *testing.T) *fakeGraph {
	t.Helper()
	f := &fakeGraph{t: t, folder: map[string]string{}, expired: map[string]bool{}, gone: map[string]bool{}, version: map[string]int{}, withAttachment: map[string]bool{}, shifted: map[string]bool{}, attachmentBody: map[string]string{}, broken: map[string]bool{}, goneOnValue: map[string]bool{}, badValue: map[string]bool{}, pageSize: 2, stopStatus: http.StatusBadRequest}
	f.folders = []string{"inbox", "archive"}
	f.expiredStatus = http.StatusGone
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeGraph) put(id, folder string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log = append(f.log, change{id, f.folder[id]})
	f.folder[id] = folder
}

func (f *fakeGraph) remove(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log = append(f.log, change{id, f.folder[id]})
	delete(f.folder, id)
}

func raw(id string, version int) string {
	return "From: a@example.com\r\nTo: me@example.com\r\nSubject: " + id +
		"\r\nMessage-ID: <" + id + "@example.com>\r\nDate: Mon, 1 Jan 2024 10:00:00 +0000\r\n\r\nbody " + id +
		" v" + strconv.Itoa(version) + "\r\n"
}

// rawWithAttachment carries one file. When shifted, a second text part comes
// first, so the file gets another MIME part key.
func rawWithAttachment(id string, shifted bool, content string) string {
	switch content {
	case "":
		content = "aGVsbG8="
	case "-":
		content = "" // an empty file
	}
	extra := ""
	if shifted {
		extra = "--b\r\nContent-Type: text/plain\r\n\r\nnote\r\n"
	}
	return "From: a@example.com\r\nTo: me@example.com\r\nSubject: " + id +
		"\r\nMessage-ID: <" + id + "@example.com>\r\nDate: Mon, 1 Jan 2024 10:00:00 +0000\r\n" +
		"MIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n" +
		"--b\r\nContent-Type: text/plain\r\n\r\nbody " + id + "\r\n" + extra +
		"--b\r\nContent-Type: application/octet-stream\r\nContent-Disposition: attachment; filename=a.bin\r\n" +
		"Content-Transfer-Encoding: base64\r\n\r\n" + content + "\r\n--b--\r\n"
}

func (f *fakeGraph) writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	assert.NoError(f.t, json.MarshalWrite(w, v))
}

func (f *fakeGraph) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := r.URL.Path
	q := r.URL.Query()
	switch {
	case p == "/me/mailFolders":
		var out []map[string]any
		for _, id := range f.folders {
			name := f.names[id]
			if name == "" {
				name = strings.ToUpper(id[:1]) + id[1:]
			}
			out = append(out, map[string]any{"id": id, "displayName": name})
		}
		f.writeJSON(w, map[string]any{"value": out})
	case strings.HasPrefix(p, "/me/mailFolders/") && strings.HasSuffix(p, "/messages/delta"):
		folder := strings.Split(p, "/")[3]
		if f.beforeDelta != nil {
			f.beforeDelta(folder)
		}
		f.delta(w, folder, q)
	case strings.HasPrefix(p, "/me/mailFolders/"):
		id := strings.TrimPrefix(p, "/me/mailFolders/")
		if slices.Contains(f.folders, id) {
			f.writeJSON(w, map[string]any{"id": id})
			return
		}
		if id == "recoverableitemsdeletions" {
			f.writeJSON(w, map[string]any{"id": "deletions"})
			return
		}
		http.Error(w, `{"error":{"code":"ErrorFolderNotFound"}}`, http.StatusNotFound)
	case strings.HasPrefix(p, "/me/messages/") && strings.HasSuffix(p, "/$value"):
		f.mimeCalls.Add(1)
		if f.throttle {
			f.throttle = false
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		id := strings.Split(p, "/")[3]
		if f.badValue[id] {
			http.Error(w, "bad", http.StatusBadRequest)
			return
		}
		if f.goneOnceValue[id] {
			delete(f.goneOnceValue, id)
			http.Error(w, "gone once", http.StatusNotFound)
			return
		}
		if f.goneOnValue[id] {
			delete(f.folder, id)
		}
		if _, ok := f.folder[id]; !ok {
			http.Error(w, "gone", http.StatusNotFound)
			return
		}
		body := raw(id, f.version[id])
		if custom, ok := f.rawByID[id]; ok {
			body = custom
		}
		if f.invite {
			body = "From: a@example.com\r\nSubject: Tour\r\nMIME-Version: 1.0\r\nContent-Type: text/calendar; method=REQUEST\r\nContent-Disposition: attachment; filename=visit.ics\r\n\r\nBEGIN:VCALENDAR\r\nVERSION:2.0\r\nMETHOD:REQUEST\r\nBEGIN:VEVENT\r\nUID:visit@example.org\r\nORGANIZER:mailto:a@example.com\r\nDTSTAMP:20270101T120000Z\r\nDTSTART:20270102T120000Z\r\nSUMMARY:Tour\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
		}
		if f.withAttachment[id] {
			body = rawWithAttachment(id, f.shifted[id], f.attachmentBody[id])
		}
		if f.broken[id] {
			body = "From: a@example.com\r\nSubject: " + id + "\r\nMIME-Version: 1.0\r\n" +
				"Content-Type: multipart mixed; boundary=b\r\n\r\n--b\r\n\r\nbody\r\n--b--\r\n"
		}
		_, _ = w.Write([]byte(body)) //nolint:gosec // local test server returns fixture MIME
	case r.Method == http.MethodPost && strings.HasPrefix(p, "/me/messages/"):
		f.write(w, r)
	case strings.HasPrefix(p, "/me/messages/"):
		id := strings.TrimPrefix(p, "/me/messages/")
		if herr, ok := f.lookupErr[id]; ok {
			w.WriteHeader(herr.status)
			_, _ = w.Write([]byte(herr.body))
			return
		}
		if f.badLookup[id] {
			http.Error(w, "bad lookup", http.StatusBadRequest)
			return
		}
		folder, ok := f.folder[id]
		if !ok {
			http.Error(w, `{"error":{"code":"ErrorItemNotFound"}}`, http.StatusNotFound)
			return
		}
		item := map[string]any{"parentFolderId": folder, "receivedDateTime": "2024-01-01T10:00:00Z"}
		if !f.omitIsDraft {
			item["isDraft"] = f.isDraft(id)
		}
		if f.categories != nil {
			assert.Contains(f.t, strings.Split(q.Get("$select"), ","), "categories")
		}
		if f.read != nil {
			assert.Contains(f.t, strings.Split(q.Get("$select"), ","), "isRead")
		}
		if categories, ok := f.categories[id]; ok {
			item["categories"] = categories
		}
		if read, ok := f.read[id]; ok {
			item["isRead"] = read
		}
		f.writeJSON(w, item)
	default:
		http.Error(w, "unexpected "+p, http.StatusBadRequest)
	}
}

// write applies a move or a permanentDelete, as Graph does, so a later delta
// reports the change.
func (f *fakeGraph) write(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(r.URL.Path, "/") // "", "me", "messages", id, action
	id, action := parts[3], parts[4]
	if f.denied {
		w.WriteHeader(http.StatusForbidden) // no error code, so only the status classifies it
		return
	}
	if _, ok := f.folder[id]; !ok {
		http.Error(w, `{"error":{"code":"ErrorItemNotFound"}}`, http.StatusNotFound)
		return
	}
	f.log = append(f.log, change{id, f.folder[id]})
	switch action {
	case "move":
		var body struct {
			DestinationID string `json:"destinationId"`
		}
		assert.NoError(f.t, json.UnmarshalRead(r.Body, &body))
		f.folder[id] = body.DestinationID
		w.WriteHeader(http.StatusCreated)
	case "permanentDelete":
		delete(f.folder, id)
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "unexpected "+r.URL.Path, http.StatusBadRequest)
	}
}

func (f *fakeGraph) isDraft(id string) bool {
	if v, ok := f.draftByID[id]; ok {
		return v
	}
	return f.draft
}

// delta answers a walk (no token) or a round (token = log position).
func (f *fakeGraph) delta(w http.ResponseWriter, folder string, q map[string][]string) {
	get := func(k string) string {
		if v := q[k]; len(v) > 0 {
			return v[0]
		}
		return ""
	}
	if f.categories != nil && get("token") == "" && get("skip") == "" {
		assert.Contains(f.t, strings.Split(get("$select"), ","), "categories")
	}
	// Rounds follow opaque links, which carry the fields their walk selected.
	if f.read != nil && get("token") == "" && get("skip") == "" {
		assert.Contains(f.t, strings.Split(get("$select"), ","), "isRead")
	}
	if f.draft && get("token") == "" && get("skip") == "" {
		assert.Contains(f.t, strings.Split(get("$select"), ","), "isDraft")
	}
	if id := f.changeOnWalk; id != "" && get("token") == "" && get("skip") == "" {
		f.changeOnWalk = ""
		f.version[id]++
		f.log = append(f.log, change{id, f.folder[id]})
	}
	link := func(kind string, vals ...string) string {
		return f.srv.URL + "/me/mailFolders/" + folder + "/messages/delta?" + kind + "&" + strings.Join(vals, "&")
	}
	pos := get("pos")
	if pos == "" {
		pos = strconv.Itoa(len(f.log))
	}
	skip, _ := strconv.Atoi(get("skip"))
	if f.stopAt != 0 && skip == f.stopAt && (get("token") != "") == f.stopInDelta {
		f.stopAt = 0
		http.Error(w, "boom", f.stopStatus)
		return
	}
	if f.gone[folder] {
		http.Error(w, `{"error":{"code":"syncStateNotFound"}}`, http.StatusGone)
		return
	}
	if tok := get("token"); tok != "" {
		if f.expired[folder] {
			delete(f.expired, folder)
			http.Error(w, `{"error":{"code":"syncStateNotFound"}}`, f.expiredStatus)
			return
		}
		start, _ := strconv.Atoi(tok)
		stop, _ := strconv.Atoi(pos)
		seen := map[string]bool{}
		var out []map[string]any
		for _, c := range f.log[start:stop] {
			if f.moveInDelta && folder == "archive" {
				continue
			}
			id := c.id
			if seen[id] || (c.from != folder && f.folder[id] != folder) {
				continue
			}
			seen[id] = true
			if f.folder[id] == folder {
				item := map[string]any{"id": id}
				if !f.omitIsDraft {
					item["isDraft"] = f.isDraft(id)
				}
				if categories, ok := f.categories[id]; ok {
					item["categories"] = categories
				}
				if read, ok := f.read[id]; ok && !f.omitReadInDelta {
					item["isRead"] = read
				}
				out = append(out, item)
			} else {
				if f.moveInDelta {
					out = append(out, map[string]any{"id": id})
				}
				out = append(out, map[string]any{"id": id, "@removed": map[string]any{"reason": "deleted"}})
			}
		}
		end := min(skip+f.pageSize, len(out))
		resp := map[string]any{"value": out[skip:end]}
		if end < len(out) {
			resp["@odata.nextLink"] = link("t", "token="+tok, "skip="+strconv.Itoa(end), "pos="+pos)
		} else {
			resp["@odata.deltaLink"] = link("t", "token="+pos)
		}
		f.writeJSON(w, resp)
		return
	}
	// A walk lists the folder in log order. pos pins the log position that
	// the final deltaLink carries, taken when the walk started.
	if get("skip") == "" {
		f.walkStarts.Add(1)
	}
	var ids []string
	for _, c := range f.log {
		if id := c.id; f.folder[id] == folder && !slices.Contains(ids, id) {
			ids = append(ids, c.id)
		}
	}
	end := min(skip+f.pageSize, len(ids))
	var out []map[string]any
	for _, id := range ids[skip:end] {
		item := map[string]any{"id": id, "receivedDateTime": "2024-01-01T10:00:00Z"}
		if !f.omitIsDraft {
			item["isDraft"] = f.isDraft(id)
		}
		if categories, ok := f.categories[id]; ok {
			item["categories"] = categories
		}
		if read, ok := f.read[id]; ok {
			item["isRead"] = read
		}
		out = append(out, item)
	}
	resp := map[string]any{"value": out}
	if end < len(ids) {
		resp["@odata.nextLink"] = link("w", "skip="+strconv.Itoa(end), "pos="+pos)
	} else {
		resp["@odata.deltaLink"] = link("t", "token="+pos)
	}
	f.writeJSON(w, resp)
}

func (f *fakeGraph) sync(t *testing.T, st *store.Store) (*Summary, error) {
	t.Helper()
	c := NewClient(f.srv.URL, func(context.Context) (string, error) { return "tok", nil }, 1000)
	dir := f.attachDir
	if dir == "" {
		dir = f.t.TempDir()
	}
	return Import(t.Context(), st, c, Options{Email: "me@example.com", AttachmentsDir: dir}, slog.Default())
}

// state returns message ID -> "folder label name" or "deleted".
func state(t *testing.T, st *store.Store) map[string]string {
	t.Helper()
	rows, err := st.DB().QueryContext(t.Context(), `
		SELECT m.source_message_id, COALESCE(l.name, ''), m.deleted_from_source_at IS NOT NULL
		FROM messages m
		LEFT JOIN message_labels ml ON ml.message_id = m.id
		LEFT JOIN labels l ON l.id = ml.label_id`)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	out := map[string]string{}
	for rows.Next() {
		var id, label string
		var deleted bool
		require.NoError(t, rows.Scan(&id, &label, &deleted))
		if deleted {
			label = "deleted"
		}
		_, dup := out[id]
		assert.False(t, dup, "message %s has more than one row or label", id)
		out[id] = label
	}
	require.NoError(t, rows.Err())
	return out
}

func TestImportFirstSyncThenNoChange(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	f := newFakeGraph(t)
	f.put("m1", "inbox")
	f.put("m2", "inbox")
	f.put("m3", "inbox")
	f.put("m4", "archive")
	f.throttle = true

	sum, err := f.sync(t, st)
	require.NoError(err)
	assert.Equal(4, sum.Added)
	assert.Equal(map[string]string{"m1": "Inbox", "m2": "Inbox", "m3": "Inbox", "m4": "Archive"}, state(t, st))
	assert.EqualValues(5, f.mimeCalls.Load(), "four downloads plus one 429")

	var labelType string
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT label_type FROM labels WHERE source_label_id = 'inbox'`).Scan(&labelType))
	assert.Equal("system", labelType)

	var synced bool
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT last_sync_at IS NOT NULL FROM sources`).Scan(&synced))
	assert.True(synced, "a completed sync sets last_sync_at")

	f.mimeCalls.Store(0)
	sum, err = f.sync(t, st)
	require.NoError(err)
	assert.Equal(0, sum.Added)
	assert.EqualValues(0, f.mimeCalls.Load())
}

func TestImportMoveAndDelete(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	f := newFakeGraph(t)
	f.put("m1", "inbox")
	f.put("m2", "inbox")
	f.put("m3", "inbox")
	_, err := f.sync(t, st)
	require.NoError(err)

	f.put("m1", "archive")   // move
	f.remove("m2")           // purged
	f.put("m3", "deletions") // Shift+Delete: hidden Recoverable Items
	f.put("m5", "inbox")     // new
	f.mimeCalls.Store(0)

	sum, err := f.sync(t, st)
	require.NoError(err)
	assert.Equal(map[string]string{"m1": "Archive", "m2": "deleted", "m3": "deleted", "m5": "Inbox"}, state(t, st))
	assert.Equal(1, sum.Added)
	assert.Equal(1, sum.Moved)
	assert.Equal(2, sum.Deleted)
	assert.EqualValues(2, f.mimeCalls.Load(), "the new message, and the moved one again")
}

func TestImportResumesFromCheckpoint(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	f := newFakeGraph(t)
	for i := range 5 {
		f.put(fmt.Sprintf("m%d", i), "inbox")
	}
	f.stopAt = 4 // the third page fails

	_, err := f.sync(t, st)
	require.Error(err)
	assert.Len(state(t, st), 4)

	f.walkStarts.Store(0)
	sum, err := f.sync(t, st)
	require.NoError(err)
	assert.Equal(1, sum.Added)
	assert.EqualValues(2, f.walkStarts.Load(), "inbox starts its interrupted walk over; archive starts its first")
	assert.Len(state(t, st), 5)
}

func TestImportExpiredTokenWalksAgain(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	f := newFakeGraph(t)
	f.put("m1", "inbox")
	f.put("m2", "inbox")
	_, err := f.sync(t, st)
	require.NoError(err)

	f.put("m3", "inbox")
	f.expired["inbox"] = true
	f.mimeCalls.Store(0)
	f.walkStarts.Store(0)

	sum, err := f.sync(t, st)
	require.NoError(err)
	assert.Equal(1, sum.Added)
	assert.EqualValues(1, f.mimeCalls.Load())
	assert.EqualValues(1, f.walkStarts.Load(), "inbox walks again")
	assert.Equal(map[string]string{"m1": "Inbox", "m2": "Inbox", "m3": "Inbox"}, state(t, st))
}

// snippets returns message ID -> snippet, the stored body start.
func snippets(t *testing.T, st *store.Store) map[string]string {
	t.Helper()
	rows, err := st.DB().QueryContext(t.Context(), `SELECT source_message_id, COALESCE(snippet, '') FROM messages`)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	out := map[string]string{}
	for rows.Next() {
		var id, snippet string
		require.NoError(t, rows.Scan(&id, &snippet))
		out[id] = snippet
	}
	require.NoError(t, rows.Err())
	return out
}

func TestImportArchivedDraftMarks(t *testing.T) {
	require := require.New(t)
	st := testutil.NewTestStore(t)
	f := newFakeGraph(t)
	f.folders = append(f.folders, "drafts", "sentitems")
	f.put("sent", "drafts")
	f.put("sent-between-syncs", "drafts")
	initial, err := f.sync(t, st)
	require.NoError(err)
	ids, err := st.MessageExistsBatchContext(t.Context(), initial.SourceID, []string{"sent", "sent-between-syncs"})
	require.NoError(err)
	require.Len(ids, 2)
	f.put("sent", "sentitems")
	_, err = f.sync(t, st)
	require.NoError(err)
	f.put("sent", "archive")
	f.put("sent-between-syncs", "archive")
	_, err = f.sync(t, st)
	require.NoError(err)
	checkMarks := func() {
		t.Helper()
		marks, err := st.LoadMessageMarks(t.Context(), []int64{ids["sent"], ids["sent-between-syncs"]})
		require.NoError(err)
		require.Len(marks, 2)
		require.False(marks[ids["sent-between-syncs"]].IsDraft)
		require.False(marks[ids["sent"]].IsDraft)
	}
	checkMarks()
	f.remove("sent")
	f.remove("sent-between-syncs")
	sum, err := f.sync(t, st)
	require.NoError(err)
	require.Equal(2, sum.Deleted)
	checkMarks()
}

// An incremental round stores every changed message again. A walk after an
// expired cursor returns every message, so it downloads again only drafts,
// which keep their ID while they are edited.
func TestImportRefreshesChangedMessages(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	f := newFakeGraph(t)
	f.folders = append(f.folders, "drafts")
	f.put("d1", "drafts")
	f.put("m1", "inbox")
	_, err := f.sync(t, st)
	require.NoError(err)

	f.version["d1"], f.version["m1"] = 1, 1
	f.put("d1", "drafts")
	f.put("m1", "inbox")
	f.mimeCalls.Store(0)
	sum, err := f.sync(t, st)
	require.NoError(err)
	assert.Equal(2, sum.Updated)
	var runUpdated int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT messages_updated FROM sync_runs ORDER BY id DESC LIMIT 1`).Scan(&runUpdated))
	assert.EqualValues(2, runUpdated)
	assert.EqualValues(2, f.mimeCalls.Load())
	assert.Equal(map[string]string{"d1": "body d1 v1", "m1": "body m1 v1"}, snippets(t, st))

	f.version["d1"], f.version["m1"] = 2, 2
	f.expired["inbox"], f.expired["drafts"] = true, true
	f.mimeCalls.Store(0)
	_, err = f.sync(t, st)
	require.NoError(err)
	assert.EqualValues(1, f.mimeCalls.Load(), "the walk downloads only the draft again")
	assert.Equal(map[string]string{"d1": "body d1 v2", "m1": "body m1 v1"}, snippets(t, st))
}

// A message stored again replaces the attachments of its old MIME.
func TestImportRefreshReplacesAttachments(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	f := newFakeGraph(t)
	f.withAttachment["m1"] = true
	f.put("m1", "inbox")
	_, err := f.sync(t, st)
	require.NoError(err)
	assert.Equal([2]int{1, 1}, attachments(t, st))

	f.withAttachment["m1"] = false
	f.put("m1", "inbox")
	_, err = f.sync(t, st)
	require.NoError(err)
	assert.Equal([2]int{0, 0}, attachments(t, st))
}

// attachments returns the attachment row count and attachment_count of m1.
func attachments(t *testing.T, st *store.Store) [2]int {
	t.Helper()
	var rows, count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT (SELECT COUNT(*) FROM attachments a WHERE a.message_id = m.id), m.attachment_count
		FROM messages m WHERE m.source_message_id = 'm1'`)).Scan(&rows, &count))
	return [2]int{rows, count}
}

// A message deleted while no cursor covered its folder is marked deleted when
// the walk after an expired cursor does not return it.
func TestImportExpiredTokenReconcilesMissedDelete(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusGone} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			st := testutil.NewTestStore(t)
			f := newFakeGraph(t)
			f.expiredStatus = status
			f.put("m1", "inbox")
			f.put("m2", "inbox")
			f.put("m3", "inbox")
			_, err := f.sync(t, st)
			require.NoError(err)

			f.remove("m2")         // purged during the gap
			f.put("m3", "archive") // moved during the gap
			f.expired["inbox"] = true
			f.expired["archive"] = true
			sum, err := f.sync(t, st)
			require.NoError(err)
			assert.Equal(map[string]string{"m1": "Inbox", "m2": "deleted", "m3": "Archive"}, state(t, st))
			assert.Equal(1, sum.Deleted)
		})
	}
}

// A message restored from Recoverable Items loses its deletion mark.
func TestImportRestoredMessageClearsDeletion(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	f := newFakeGraph(t)
	f.put("m1", "inbox")
	_, err := f.sync(t, st)
	require.NoError(err)

	f.put("m1", "deletions")
	_, err = f.sync(t, st)
	require.NoError(err)
	require.Equal(map[string]string{"m1": "deleted"}, state(t, st))

	f.put("m1", "inbox")
	_, err = f.sync(t, st)
	require.NoError(err)
	assert.Equal(map[string]string{"m1": "Inbox"}, state(t, st))
}

// A folder that answers 410 even to a fresh walk fails the sync instead of
// walking again forever.
func TestImportRepeatedGoneFails(t *testing.T) {
	st := testutil.NewTestStore(t)
	f := newFakeGraph(t)
	f.gone["inbox"] = true
	_, err := f.sync(t, st)
	require.ErrorIs(t, err, msgraph.ErrGone)
}

// A message that fails to store stops the sync before its page cursor is
// saved, so the next sync stores it.
func TestImportStoreFailureDoesNotAdvanceCursor(t *testing.T) {
	testutil.SkipIfPostgres(t, "uses a SQLite trigger to fail one insert")
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	f := newFakeGraph(t)
	f.put("m1", "inbox")
	f.put("m2", "inbox")
	_, err := st.DB().ExecContext(t.Context(), `CREATE TRIGGER fail_m2 BEFORE INSERT ON messages
		WHEN NEW.source_message_id = 'm2' BEGIN SELECT RAISE(ABORT, 'boom'); END`)
	require.NoError(err)

	_, err = f.sync(t, st)
	require.Error(err)
	assert.Equal(int64(1), unresolvedTotal(t, st))

	_, err = st.DB().ExecContext(t.Context(), `DROP TRIGGER fail_m2`)
	require.NoError(err)
	_, err = f.sync(t, st)
	require.NoError(err)
	assert.Equal(map[string]string{"m1": "Inbox", "m2": "Inbox"}, state(t, st))
	assert.Zero(unresolvedTotal(t, st))
}

func TestImportStoreFailureThenMessageDisappears(t *testing.T) {
	testutil.SkipIfPostgres(t, "uses a SQLite trigger to fail one insert")
	st := testutil.NewTestStore(t)
	f := newFakeGraph(t)
	f.put("m1", "inbox")
	_, err := st.DB().ExecContext(t.Context(), `CREATE TRIGGER fail_m1 BEFORE INSERT ON messages
		WHEN NEW.source_message_id = 'm1' BEGIN SELECT RAISE(ABORT, 'boom'); END`)
	require.NoError(t, err)
	_, err = f.sync(t, st)
	require.Error(t, err)
	require.Equal(t, int64(1), unresolvedTotal(t, st))
	_, err = st.DB().ExecContext(t.Context(), `DROP TRIGGER fail_m1`)
	require.NoError(t, err)
	f.remove("m1")
	_, err = f.sync(t, st)
	require.NoError(t, err)
	assert.Zero(t, unresolvedTotal(t, st))
}

// A walk after an expired cursor that is interrupted starts over on the next
// sync, so its end still finds the messages that left during the gap.
func TestImportInterruptedRewalkStartsOver(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	f := newFakeGraph(t)
	for i := range 5 {
		f.put(fmt.Sprintf("m%d", i), "inbox")
	}
	_, err := f.sync(t, st)
	require.NoError(err)

	f.remove("m0") // purged during the gap
	f.expired["inbox"] = true
	f.stopAt = 2 // the second page of the walk fails
	_, err = f.sync(t, st)
	require.Error(err)

	f.walkStarts.Store(0)
	_, err = f.sync(t, st)
	require.NoError(err)
	assert.EqualValues(1, f.walkStarts.Load(), "inbox walks again from the start")
	assert.Equal("deleted", state(t, st)["m0"])
}

// When the attachment of a refreshed message cannot be written, the row of
// the old MIME stays, and the next sync downloads the message again.
func TestImportRefreshKeepsAttachmentWhenWriteFails(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	f := newFakeGraph(t)
	f.withAttachment["m1"] = true
	f.put("m1", "inbox")
	_, err := f.sync(t, st)
	require.NoError(err)

	blocker := filepath.Join(t.TempDir(), "file")
	require.NoError(os.WriteFile(blocker, nil, 0o600))
	f.attachDir = filepath.Join(blocker, "attachments") // cannot be created
	f.shifted["m1"] = true                              // the file gets a new part key
	f.put("m1", "inbox")
	sum, err := f.sync(t, st)
	require.NoError(err)
	assert.Equal(1, sum.Errors)
	assert.Equal([2]int{1, 1}, attachments(t, st))

	f.attachDir = ""
	_, err = f.sync(t, st)
	require.NoError(err)
	assert.Equal([2]int{1, 1}, attachments(t, st))
	assert.Equal("mime:3", attachmentKey(t, st), "the old row is replaced by the new part")
}

// A refreshed part with the same key but new bytes that cannot be written is
// retried on the next sync, so the old content is not kept as if current.
func TestImportRefreshRetriesChangedPartNotWritten(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	f := newFakeGraph(t)
	f.withAttachment["m1"] = true
	f.put("m1", "inbox")
	_, err := f.sync(t, st)
	require.NoError(err)
	before := attachmentHash(t, st)

	blocker := filepath.Join(t.TempDir(), "file")
	require.NoError(os.WriteFile(blocker, nil, 0o600))
	f.attachDir = filepath.Join(blocker, "attachments") // cannot be created
	f.attachmentBody["m1"] = "d29ybGQ="                 // same part, new bytes
	f.put("m1", "inbox")
	sum, err := f.sync(t, st)
	require.NoError(err)
	assert.Equal(1, sum.Errors)

	f.attachDir = ""
	_, err = f.sync(t, st)
	require.NoError(err)
	assert.NotEqual(before, attachmentHash(t, st))
	assert.Equal([2]int{1, 1}, attachments(t, st))
}

func attachmentKey(t *testing.T, st *store.Store) string {
	t.Helper()
	var key string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT a.source_part_key FROM attachments a JOIN messages m ON m.id = a.message_id
		WHERE m.source_message_id = 'm1'`)).Scan(&key))
	return key
}

func attachmentHash(t *testing.T, st *store.Store) string {
	t.Helper()
	var hash string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT a.content_hash FROM attachments a JOIN messages m ON m.id = a.message_id
		WHERE m.source_message_id = 'm1'`)).Scan(&hash))
	return hash
}

// Storing a message's content settles its earlier failure without a retry marker.
func TestImportStoredMessageSettlesFailureWithoutRetryMarker(t *testing.T) {
	st := testutil.NewTestStore(t)
	f := newFakeGraph(t)
	_, err := f.sync(t, st)
	require.NoError(t, err)
	var sourceID int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT id FROM sources`).Scan(&sourceID))
	run, err := st.StartSync(sourceID, "incremental")
	require.NoError(t, err)
	require.NoError(t, st.RecordSyncRunItemContext(t.Context(), store.SyncRunItem{SyncRunID: run, SourceMessageID: "m1", Phase: "fetch", Status: store.SyncRunItemStatusError, ErrorKind: "msmail_attachment"}))
	// m2 failed to download, then the server deleted it.
	require.NoError(t, st.RecordSyncRunItemContext(t.Context(), store.SyncRunItem{SyncRunID: run, SourceMessageID: "m2", Phase: "fetch", Status: store.SyncRunItemStatusError, ErrorKind: "msmail_download"}))
	require.NoError(t, st.CompleteSync(run, ""))
	require.Equal(t, int64(2), unresolvedTotal(t, st))
	f.put("m1", "inbox")
	_, err = f.sync(t, st)
	require.NoError(t, err)
	assert.Zero(t, unresolvedTotal(t, st))
}

// A file import's failure on the same source stays listed through Microsoft syncs.
func TestImportLeavesFileImportFailures(t *testing.T) {
	st := testutil.NewTestStore(t)
	f := newFakeGraph(t)
	_, err := f.sync(t, st)
	require.NoError(t, err)
	var sourceID int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT id FROM sources`).Scan(&sourceID))
	run, err := st.StartSync(sourceID, "import-mbox")
	require.NoError(t, err)
	require.NoError(t, st.RecordSyncRunItemContext(t.Context(), store.SyncRunItem{SyncRunID: run, SourceMessageID: `mbox:"/mail/export.mbox"#1`, Phase: "ingest", Status: store.SyncRunItemStatusError, ErrorKind: "mbox_too_large"}))
	require.NoError(t, st.FailSync(run, "completed with 1 errors"))
	sum, err := f.sync(t, st)
	require.NoError(t, err)
	assert.Zero(t, sum.Errors)
	assert.Equal(t, int64(1), unresolvedTotal(t, st))
}

// A download failure without a retry marker settles when the download finds the message gone.
func TestImportMarkerlessFailureSettlesWhenDownloadFindsMessageGone(t *testing.T) {
	st := testutil.NewTestStore(t)
	f := newFakeGraph(t)
	_, err := f.sync(t, st)
	require.NoError(t, err)
	var sourceID int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT id FROM sources`).Scan(&sourceID))
	run, err := st.StartSync(sourceID, "incremental")
	require.NoError(t, err)
	require.NoError(t, st.RecordSyncRunItemContext(t.Context(), store.SyncRunItem{SyncRunID: run, SourceMessageID: "m1", Phase: "fetch", Status: store.SyncRunItemStatusError, ErrorKind: "msmail_download"}))
	require.NoError(t, st.CompleteSync(run, ""))
	f.put("m1", "inbox")
	f.goneOnValue["m1"] = true
	_, err = f.sync(t, st)
	require.NoError(t, err)
	assert.Zero(t, unresolvedTotal(t, st))
}

// An archived message keeps its attachment failure after the provider removes it.
func TestImportAttachmentFailureOutlivesRemovedMessage(t *testing.T) {
	st := testutil.NewTestStore(t)
	f := newFakeGraph(t)
	blocker := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(blocker, nil, 0o600))
	f.attachDir = filepath.Join(blocker, "attachments") // cannot be created
	f.withAttachment["m1"] = true
	f.put("m1", "inbox")
	_, err := f.sync(t, st)
	require.NoError(t, err)
	require.Equal(t, int64(1), unresolvedTotal(t, st))
	f.remove("m1")
	_, err = f.sync(t, st)
	require.NoError(t, err)
	assert.Equal(t, int64(1), unresolvedTotal(t, st))
}

// A failure for a message removed from the archive settles once the provider removes it too.
func TestImportAttachmentFailureSettlesWhenLocallyRemovedMessageIsGone(t *testing.T) {
	st := testutil.NewTestStore(t)
	f := newFakeGraph(t)
	blocker := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(blocker, nil, 0o600))
	f.attachDir = filepath.Join(blocker, "attachments") // cannot be created
	f.withAttachment["m1"] = true
	f.put("m1", "inbox")
	_, err := f.sync(t, st)
	require.NoError(t, err)
	require.Equal(t, int64(1), unresolvedTotal(t, st))
	_, err = st.DB().ExecContext(t.Context(), `DELETE FROM messages WHERE source_message_id = 'm1'`)
	require.NoError(t, err)
	f.remove("m1")
	for range 2 {
		_, err = f.sync(t, st)
		require.NoError(t, err)
		assert.Zero(t, unresolvedTotal(t, st))
	}
}

// A new message whose attachment cannot be written is downloaded again on the
// next sync, even though a walk skips known messages.
func TestImportNewMessageAttachmentWriteFails(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	f := newFakeGraph(t)
	blocker := filepath.Join(t.TempDir(), "file")
	require.NoError(os.WriteFile(blocker, nil, 0o600))
	f.attachDir = filepath.Join(blocker, "attachments") // cannot be created
	f.withAttachment["m1"] = true
	f.put("m1", "inbox")
	sum, err := f.sync(t, st)
	require.NoError(err)
	assert.Equal(1, sum.Errors)
	assert.Equal([2]int{0, 0}, attachments(t, st))
	assert.Equal(int64(1), unresolvedTotal(t, st))
	f.badValue["m1"] = true
	_, err = f.sync(t, st)
	require.NoError(err)
	assert.Equal(int64(1), unresolvedTotal(t, st), "a failed download keeps the attachment failure")
	f.badValue["m1"] = false

	f.attachDir = ""
	f.expired["inbox"] = true // the next sync walks, and a walk skips known messages
	_, err = f.sync(t, st)
	require.NoError(err)
	assert.Equal([2]int{1, 1}, attachments(t, st))
	assert.Zero(unresolvedTotal(t, st))
	var hasDate bool
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT internal_date IS NOT NULL FROM messages WHERE source_message_id = 'm1'`).Scan(&hasDate))
	assert.True(hasDate, "the retry keeps the receipt time")
}

// Storage skips an empty attachment on purpose, so it does not fail the sync.
func TestImportEmptyAttachmentDoesNotFail(t *testing.T) {
	require := require.New(t)
	st := testutil.NewTestStore(t)
	f := newFakeGraph(t)
	f.withAttachment["m1"] = true
	f.attachmentBody["m1"] = "-"
	f.put("m1", "inbox")
	_, err := f.sync(t, st)
	require.NoError(err)

	f.put("m1", "inbox") // refresh
	_, err = f.sync(t, st)
	require.NoError(err)
}

// A refreshed message whose file became empty loses the old attachment row,
// because storage writes no row for an empty file.
func TestImportRefreshDropsAttachmentThatBecameEmpty(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	f := newFakeGraph(t)
	f.withAttachment["m1"] = true
	f.put("m1", "inbox")
	_, err := f.sync(t, st)
	require.NoError(err)
	assert.Equal([2]int{1, 1}, attachments(t, st))

	f.attachmentBody["m1"] = "-"
	f.put("m1", "inbox") // refresh
	_, err = f.sync(t, st)
	require.NoError(err)
	assert.Equal([2]int{0, 0}, attachments(t, st))
}

// A folder removed from the mailbox is retired: its messages that moved get
// their new folder, and the ones that are gone are marked deleted.
func TestImportRemovedFolderIsRetired(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	f := newFakeGraph(t)
	f.folders = append(f.folders, "old")
	f.put("m1", "old")
	f.put("m2", "old")
	_, err := f.sync(t, st)
	require.NoError(err)

	f.folders = []string{"inbox", "archive"} // "old" is removed
	f.remove("m1")
	f.folder["m2"] = "inbox" // moved before the removal, with no change log entry
	_, err = f.sync(t, st)
	require.NoError(err)
	assert.Equal(map[string]string{"m1": "deleted", "m2": "Inbox"}, state(t, st))
}

// A folder deleted and created again under the same name has a new ID. The
// removed folder keeps its provider ID so folder retirement reconciles its
// archived messages, while the new folder gets its own label for the name.
func TestImportRecreatedFolderReconcilesOldMessages(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	f := newFakeGraph(t)
	f.names = map[string]string{"old": "Projects", "new": "Projects"}
	f.folders = append(f.folders, "old")
	f.put("m1", "old")
	f.put("m2", "old")
	f.put("m3", "old")
	_, err := f.sync(t, st)
	require.NoError(err)

	f.folders = []string{"inbox", "archive", "new"} // "old" is deleted, "new" created
	f.remove("m1")
	f.folder["m2"] = "inbox" // moved before the deletion, with no change log entry
	f.folder["m3"] = "new"
	_, err = f.sync(t, st)
	require.NoError(err)
	assert.Equal(map[string]string{"m1": "deleted", "m2": "Inbox", "m3": "Projects"}, state(t, st))
	var sourceLabelID string
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT source_label_id FROM labels WHERE name = 'Projects'`).Scan(&sourceLabelID))
	assert.Equal("new", sourceLabelID, "the new folder took over the old label")
}

// A known message that delta reports but that is deleted before its $value is
// looked up and marked deleted.
func TestImportKnownMessageGoneBeforeDownload(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	f := newFakeGraph(t)
	f.put("m1", "inbox")
	_, err := f.sync(t, st)
	require.NoError(err)

	f.put("m1", "inbox") // changed, so the round downloads it again
	f.goneOnValue["m1"] = true
	_, err = f.sync(t, st)
	require.NoError(err)
	assert.Equal(map[string]string{"m1": "deleted"}, state(t, st))
}

// A refreshed MIME that does not parse keeps the attachment rows there.
func TestImportRefreshWithBrokenMIMEKeepsAttachments(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	f := newFakeGraph(t)
	f.withAttachment["m1"] = true
	f.put("m1", "inbox")
	_, err := f.sync(t, st)
	require.NoError(err)

	f.broken["m1"] = true
	f.put("m1", "inbox")
	_, err = f.sync(t, st)
	require.NoError(err)
	assert.Equal(1, attachments(t, st)[0])
}

// A retry whose download fails keeps its marker. The marker here comes from a
// sync that failed later, so no completed sync holds it, and the checkpoint of
// the failed run is the only place left for it. The next run can complete
// while retaining the marker for a failed download.
func TestImportFailedRetryKeepsMarker(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	f := newFakeGraph(t)
	blocker := filepath.Join(t.TempDir(), "file")
	require.NoError(os.WriteFile(blocker, nil, 0o600))
	f.attachDir = filepath.Join(blocker, "attachments") // cannot be created
	f.withAttachment["m1"] = true
	f.put("m1", "inbox")
	f.put("m2", "inbox")
	f.put("m3", "inbox")
	f.stopAt = 2 // the second page fails after m1 is stored
	_, err := f.sync(t, st)
	require.Error(err)

	f.attachDir = ""
	f.badValue["m1"] = true
	sum, err := f.sync(t, st)
	require.NoError(err)
	assert.Equal(1, sum.Errors)

	f.badValue["m1"] = false
	_, err = f.sync(t, st)
	require.NoError(err)
	assert.Equal([2]int{1, 1}, attachments(t, st))
}

// Failed new and refreshed messages remain retryable after a completed sync,
// while other messages and later folders continue to advance.
func TestImportDownloadFailureDoesNotBlockAccount(t *testing.T) {
	for _, archived := range []bool{false, true} {
		t.Run(fmt.Sprint("archived=", archived), func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			st := testutil.NewTestStore(t)
			f := newFakeGraph(t)
			f.put("bad", "inbox")
			if archived {
				_, err := f.sync(t, st)
				require.NoError(err)
				f.version["bad"] = 1
				f.put("bad", "inbox")
			}
			f.badValue["bad"] = true
			f.put("good1", "inbox")
			f.put("good2", "archive")
			sum, err := f.sync(t, st)
			require.NoError(err)
			assert.Equal(1, sum.Errors)
			wantUnresolved := int64(1)
			if archived {
				wantUnresolved = 0
			}
			assert.Equal(wantUnresolved, unresolvedTotal(t, st), "an older copy of the message is archived")
			assert.Equal("Archive", state(t, st)["good2"])
			assert.Equal("Inbox", state(t, st)["good1"])

			f.put("good3", "archive")
			sum, err = f.sync(t, st)
			require.NoError(err)
			assert.Equal(1, sum.Errors)
			assert.Equal("Archive", state(t, st)["good3"])

			f.badLookup = map[string]bool{"bad": true}
			f.put("good4", "archive")
			sum, err = f.sync(t, st)
			require.NoError(err)
			assert.Equal(1, sum.Errors)
			assert.Equal("Archive", state(t, st)["good4"])

			f.badLookup["bad"] = false
			f.badValue["bad"] = false
			f.folder["bad"] = "archive" // Retry must find its current folder, without a delta entry.
			sum, err = f.sync(t, st)
			require.NoError(err)
			assert.Zero(sum.Errors)
			assert.Zero(unresolvedTotal(t, st))
			assert.Equal("Archive", state(t, st)["bad"])
			want := "body bad v0"
			if archived {
				want = "body bad v1"
			}
			assert.Equal(want, snippets(t, st)["bad"])
			var hasDate bool
			require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT internal_date IS NOT NULL FROM messages WHERE source_message_id = 'bad'`).Scan(&hasDate))
			assert.True(hasDate)

			f.mimeCalls.Store(0)
			_, err = f.sync(t, st)
			require.NoError(err)
			assert.Zero(f.mimeCalls.Load(), "successful retries clear their markers")
		})
	}
}

func TestImportCanceledDownloadDoesNotAdvance(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	f := newFakeGraph(t)
	f.put("m1", "inbox")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/$value") {
			cancel()
			<-r.Context().Done()
			return
		}
		f.serve(w, r)
	}))
	defer srv.Close()
	c := NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, 1000)
	_, err := Import(ctx, st, c, Options{Email: "me@example.com", AttachmentsDir: t.TempDir()}, slog.Default())
	require.ErrorIs(err, context.Canceled)
	assert.Empty(state(t, st))
	sum, err := f.sync(t, st)
	require.NoError(err)
	assert.Equal(1, sum.Added)
}

func TestImportRetryDeletionErrorKeepsMarker(t *testing.T) {
	testutil.SkipIfPostgres(t, "uses a SQLite trigger to fail a deletion write")
	require := require.New(t)
	st := testutil.NewTestStore(t)
	f := newFakeGraph(t)
	blocker := filepath.Join(t.TempDir(), "file")
	require.NoError(os.WriteFile(blocker, nil, 0o600))
	f.attachDir = filepath.Join(blocker, "attachments")
	f.withAttachment["m1"] = true
	f.put("m1", "inbox")
	f.put("m2", "inbox")
	f.put("m3", "inbox")
	f.stopAt = 2
	_, err := f.sync(t, st)
	require.Error(err)

	f.goneOnValue["m1"] = true
	_, err = st.DB().ExecContext(t.Context(), `CREATE TRIGGER reject_delete BEFORE UPDATE OF deleted_from_source_at ON messages
 WHEN NEW.source_message_id = 'm1' BEGIN SELECT RAISE(ABORT, 'deletion failed'); END`)
	require.NoError(err)
	sum, err := f.sync(t, st)
	require.ErrorContains(err, "deletion failed")
	run, err := st.GetLatestCheckpointedSync(sum.SourceID)
	require.NoError(err)
	require.NotNil(run)
	var cursors map[string]string
	require.NoError(json.Unmarshal([]byte(run.CursorBefore.String), &cursors))
	assert.Equal(t, "inbox", cursors["retry:m1"])
}

func TestImportObservesProviderMailboxState(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	st := testutil.NewTestStore(t)
	f := newFakeGraph(t)
	f.read = map[string]bool{"mail-unread": false, "mail-read": true}
	f.put("mail-unread", "inbox")
	f.put("mail-read", "archive")
	f.put("mail-unknown", "inbox")
	_, err := f.sync(t, st)
	requirements.NoError(err)
	var sourceID int64
	requirements.NoError(st.DB().QueryRowContext(t.Context(), "SELECT id FROM sources WHERE source_type='msmail'").Scan(&sourceID))
	ids, err := st.MessageExistsBatch(sourceID, []string{"mail-unread", "mail-read", "mail-unknown"})
	requirements.NoError(err)
	for _, tc := range []struct{ id, inbox, read string }{{"mail-unread", "inbox", "unread"}, {"mail-read", "outside", "read"}, {"mail-unknown", "inbox", "unknown"}} {
		gotInbox, gotRead := providerMailboxState(t, st, ids[tc.id])
		assertions.Equal(tc.inbox, gotInbox)
		assertions.Equal(tc.read, gotRead)
	}
	f.read["mail-unread"] = true
	f.put("mail-unread", "inbox")
	_, err = f.sync(t, st)
	requirements.NoError(err)
	_, gotRead := providerMailboxState(t, st, ids["mail-unread"])
	assertions.Equal("read", gotRead)
}

func TestProviderMailboxUpgradeCategoryCursors(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	st := testutil.NewTestStore(t)
	f := newFakeGraph(t)
	f.read = map[string]bool{"old-mail": false}
	f.put("old-mail", "inbox")
	initial, err := f.sync(t, st)
	requirements.NoError(err)
	run, err := st.GetLastSuccessfulSync(initial.SourceID)
	requirements.NoError(err)
	legacy := strings.ReplaceAll(run.CursorAfter.String, categoryDeltaPrefix, "categories-v1:")
	syncID, err := st.StartSync(initial.SourceID, SourceType)
	requirements.NoError(err)
	requirements.NoError(st.ScopedToSync(initial.SourceID, syncID).CompleteSyncAndPreserveSourceCursorContext(t.Context(), syncID, initial.SourceID, legacy))
	_, err = st.DB().ExecContext(t.Context(), "DELETE FROM provider_mailbox_observations")
	requirements.NoError(err)
	f.read["old-mail"] = true
	f.put("old-mail", "inbox") // pending on the legacy cursor after the replacement walk
	f.omitReadInDelta = true
	downloads := f.mimeCalls.Load()
	_, err = f.sync(t, st)
	requirements.NoError(err)
	assertions.Equal(downloads+1, f.mimeCalls.Load(), "only the pending legacy delta refreshes MIME")
	ids, err := st.MessageExistsBatch(initial.SourceID, []string{"old-mail"})
	requirements.NoError(err)
	gotInbox, gotRead := providerMailboxState(t, st, ids["old-mail"])
	assertions.Equal("inbox", gotInbox)
	assertions.Equal("read", gotRead, "the legacy response must not erase isRead from the replacement walk")
}

// providerMailboxState reads a message's provider state the way the Explore
// cache projects it, reporting a missing row as unknown.
func providerMailboxState(t *testing.T, st *store.Store, id int64) (inbox, read string) {
	t.Helper()
	err := st.DB().QueryRowContext(t.Context(), st.Rebind(
		"SELECT inbox_state, read_state FROM ("+store.MailboxStateSelectSQL("")+") state WHERE message_id = ?"), id,
	).Scan(&inbox, &read)
	if errors.Is(err, sql.ErrNoRows) {
		return "unknown", "unknown"
	}
	require.NoError(t, err)
	return inbox, read
}

func TestImportSavesObservationsFromTheLastWalkEnd(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	f := newFakeGraph(t)
	f.read = map[string]bool{"moved-mail": false}
	f.put("moved-mail", "archive")
	initial, err := f.sync(t, st)
	require.NoError(err)
	ids, err := st.MessageExistsBatchContext(t.Context(), initial.SourceID, []string{"moved-mail"})
	require.NoError(err)
	_, read := providerMailboxState(t, st, ids["moved-mail"])
	require.Equal("unread", read)

	// Only the walk-end lookup of the last folder sees this move: the message
	// leaves for a folder the sync does not list.
	f.read["moved-mail"] = true
	f.put("moved-mail", "elsewhere")
	f.expired["archive"] = true
	_, err = f.sync(t, st)
	require.NoError(err)
	inbox, read := providerMailboxState(t, st, ids["moved-mail"])
	assert.Equal("outside", inbox)
	assert.Equal("read", read)
}

// A retried message's marker stays until its observation is saved, so a sync
// that fails after the retry stores it still replays the retry.
func TestImportRetryKeepsMarkerUntilObservationSaved(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	f := newFakeGraph(t)
	f.folders = append(f.folders, "old")
	f.read = map[string]bool{"retried": false, "stale": true}
	f.put("stale", "old")
	initial, err := f.sync(t, st)
	require.NoError(err)

	// The marker exists only in this interrupted run's checkpoint. The Inbox
	// cursor moves past the message before the archive round fails.
	f.badValue["retried"] = true
	f.put("retried", "inbox")
	f.put("a", "archive")
	f.put("b", "archive")
	f.put("c", "archive")
	f.stopAt, f.stopInDelta = 2, true
	_, err = f.sync(t, st)
	require.Error(err)

	// The retry stores the message, then retiring "old" fails.
	f.badValue["retried"] = false
	f.folders = []string{"inbox", "archive"}
	f.badLookup = map[string]bool{"stale": true}
	_, err = f.sync(t, st)
	require.ErrorContains(err, "retire removed folder")
	run, err := st.GetLatestCheckpointedSync(initial.SourceID)
	require.NoError(err)
	require.NotNil(run)
	var cursors map[string]string
	require.NoError(json.Unmarshal([]byte(run.CursorBefore.String), &cursors))
	assert.Equal("inbox", cursors["retry:retried"])

	f.badLookup = nil
	_, err = f.sync(t, st)
	require.NoError(err)
	ids, err := st.MessageExistsBatchContext(t.Context(), initial.SourceID, []string{"retried"})
	require.NoError(err)
	require.NotZero(ids["retried"])
	inbox, read := providerMailboxState(t, st, ids["retried"])
	assert.Equal("inbox", inbox)
	assert.Equal("unread", read)
}

// A removed folder's cursor stays until the observations its retirement
// queued are saved. Otherwise a failed save loses the only replay of where
// its messages went.
func TestImportRetiredFolderKeepsCursorUntilObservationSaved(t *testing.T) {
	testutil.SkipIfPostgres(t, "uses a SQLite trigger to fail an observation write")
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	f := newFakeGraph(t)
	initial, err := f.sync(t, st)
	require.NoError(err)

	// The "old" cursor exists only in this interrupted run's checkpoint.
	f.read = map[string]bool{"moved": false}
	f.folders = append(f.folders, "old", "later")
	f.put("moved", "old")
	for _, id := range []string{"l1", "l2", "l3"} {
		f.put(id, "later")
	}
	f.stopAt = 2
	_, err = f.sync(t, st)
	require.Error(err)
	ids, err := st.MessageExistsBatchContext(t.Context(), initial.SourceID, []string{"moved"})
	require.NoError(err)
	require.NotZero(ids["moved"])
	_, read := providerMailboxState(t, st, ids["moved"])
	require.Equal("unread", read)

	// "old" is removed; its message was read and moved to an unlisted folder.
	// Saving that observation fails once.
	f.folders = []string{"inbox", "archive", "later"}
	f.read["moved"] = true
	f.folder["moved"] = "elsewhere"
	_, err = st.DB().ExecContext(t.Context(), fmt.Sprintf(`CREATE TRIGGER reject_observation BEFORE UPDATE ON provider_mailbox_observations
 WHEN NEW.message_id = %d BEGIN SELECT RAISE(ABORT, 'observation failed'); END`, ids["moved"]))
	require.NoError(err)
	_, err = f.sync(t, st)
	require.ErrorContains(err, "observation failed")
	run, err := st.GetLatestCheckpointedSync(initial.SourceID)
	require.NoError(err)
	require.NotNil(run)
	var cursors map[string]string
	require.NoError(json.Unmarshal([]byte(run.CursorBefore.String), &cursors))
	assert.Contains(cursors, "old")

	_, err = st.DB().ExecContext(t.Context(), `DROP TRIGGER reject_observation`)
	require.NoError(err)
	_, err = f.sync(t, st)
	require.NoError(err)
	inbox, read := providerMailboxState(t, st, ids["moved"])
	assert.Equal("outside", inbox)
	assert.Equal("read", read)
}

func unresolvedTotal(t *testing.T, st *store.Store) int64 {
	t.Helper()
	var sourceID, total int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT id FROM sources`).Scan(&sourceID))
	unresolvedSummary, err := st.SummarizeUnresolved(t.Context(), sourceID)
	require.NoError(t, err)
	groups := unresolvedSummary.Groups
	for _, group := range groups {
		total += group.Count
	}
	return total
}

const hiddenRecoverableItem403Body = `{"error":{"code":"ErrorAccessDenied","message":"Access is denied. Check credentials and try again., The store ID provided isn't an ID of an item.","innerError":{"type":"Microsoft.Mapi.MapiExceptionNoAccess"}}}`

// When Outlook purges a message into a hidden Recoverable Items folder that
// delegated Mail.Read cannot open, Graph returns 403 ErrorAccessDenied with
// "The store ID provided isn't an ID of an item." during reconcileWalk. The
// message must be marked deleted, the folder's delta link saved, and later
// folders synced.
func TestImportReconcileWalkTreatsHiddenRecoverableItem403AsDeleted(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	f := newFakeGraph(t)
	f.folders = []string{"inbox", "deleteditems", "sentitems"}
	f.put("m1", "deleteditems")
	f.put("m2", "deleteditems")
	f.put("s1", "sentitems")
	_, err := f.sync(t, st)
	require.NoError(err)

	// m2 leaves Deleted Items for a hidden Recoverable Items folder while the
	// folder's delta token expires, and a new message arrives in Sent Items.
	f.remove("m2")
	f.lookupErr = map[string]httpError{
		"m2": {status: http.StatusForbidden, body: hiddenRecoverableItem403Body},
	}
	f.expired["deleteditems"] = true
	f.put("s2", "sentitems")

	sum, err := f.sync(t, st)
	require.NoError(err)
	assert.Equal(1, sum.Deleted)
	assert.Equal(1, sum.Added)
	assert.Equal(map[string]string{
		"m1": "Deleteditems",
		"m2": "deleted",
		"s1": "Sentitems",
		"s2": "Sentitems",
	}, state(t, st))

	// Deleted Items must have saved its new delta link instead of walking again.
	f.walkStarts.Store(0)
	_, err = f.sync(t, st)
	require.NoError(err)
	assert.Zero(f.walkStarts.Load())
}

// Incremental @removed lookups and retryMessages treat a hidden Recoverable
// Items 403 the same way as a 404.
func TestImportHiddenRecoverableItem403InDeltaAndRetry(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	f := newFakeGraph(t)
	f.put("m1", "inbox")
	f.put("retry1", "inbox")
	f.badValue["retry1"] = true
	sum, err := f.sync(t, st)
	require.NoError(err)
	require.Equal(1, sum.Errors)
	require.Equal(int64(1), unresolvedTotal(t, st))

	f.remove("m1")
	f.remove("retry1")
	f.lookupErr = map[string]httpError{
		"m1":     {status: http.StatusForbidden, body: hiddenRecoverableItem403Body},
		"retry1": {status: http.StatusForbidden, body: hiddenRecoverableItem403Body},
	}
	sum, err = f.sync(t, st)
	require.NoError(err)
	assert.Zero(sum.Errors)
	assert.Equal(1, sum.Deleted)
	assert.Zero(unresolvedTotal(t, st))
	assert.Equal(map[string]string{"m1": "deleted"}, state(t, st))
}

// Genuine permission 403s (such as a revoked Mail.Read scope or mailbox-wide
// access denial) and non-403 errors must still abort sync and leave the
// message unmarked.
func TestImportGenuinePermission403FailsSync(t *testing.T) {
	for _, tc := range []struct {
		name      string
		status    int
		body      string
		wantError error
	}{
		{
			name:      "revoked_mail_read",
			status:    http.StatusForbidden,
			body:      `{"error":{"code":"ErrorAccessDenied","message":"Access is denied. Check credentials and try again."}}`,
			wantError: msgraph.ErrForbidden,
		},
		{
			name:      "mailbox_mapi_no_access",
			status:    http.StatusForbidden,
			body:      `{"error":{"code":"ErrorAccessDenied","message":"Access is denied. Check credentials and try again., Unable to open message store.","innerError":{"type":"Microsoft.Mapi.MapiExceptionNoAccess"}}}`,
			wantError: msgraph.ErrForbidden,
		},
		{
			name:      "authorization_request_denied",
			status:    http.StatusForbidden,
			body:      `{"error":{"code":"Authorization_RequestDenied","message":"Insufficient privileges to complete the operation."}}`,
			wantError: msgraph.ErrForbidden,
		},
		{
			name:      "empty_403",
			status:    http.StatusForbidden,
			body:      "",
			wantError: msgraph.ErrForbidden,
		},
		{
			name:   "store_id_message_on_400",
			status: http.StatusBadRequest,
			body:   hiddenRecoverableItem403Body,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			st := testutil.NewTestStore(t)
			f := newFakeGraph(t)
			f.folders = []string{"inbox", "sentitems"}
			f.put("m1", "inbox")
			f.put("m2", "inbox")
			_, err := f.sync(t, st)
			require.NoError(err)

			f.remove("m2")
			f.expired["inbox"] = true
			f.lookupErr = map[string]httpError{
				"m2": {status: tc.status, body: tc.body},
			}
			f.put("s1", "sentitems")

			_, err = f.sync(t, st)
			require.Error(err)
			if tc.wantError != nil {
				require.ErrorIs(err, tc.wantError)
			}
			got := state(t, st)
			assert.Equal("Inbox", got["m2"], "message must not be marked deleted on a permission failure")
			assert.NotContains(got, "s1", "sync must abort before advancing to later folders")
		})
	}
}

func TestDraftInvitation(t *testing.T) {
	for _, tc := range []struct {
		name                                         string
		keep, walk, discarded, archived, draft, fail bool
		want                                         int
	}{
		{name: "failed send download", fail: true},
		{name: "sent then trashed", discarded: true, keep: true, want: 1},
		{name: "archived draft", archived: true, keep: true, draft: true},
		{name: "archived", archived: true, keep: true, want: 1},
		{name: "removed before full walk", walk: true},
		{name: "discarded", draft: true, discarded: true, keep: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := testutil.NewTestStore(t)
			f := newFakeGraph(t)
			f.folders = []string{"drafts", "sentitems", "deleteditems", "archive"}
			f.draft = true
			f.invite = true
			f.put("tour", "drafts")
			check := func(want int) {
				_, err := f.sync(t, st)
				require.NoError(t, err)
				var count int
				require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM calendar_events").Scan(&count))
				assert.Equal(t, want, count)
			}
			check(0)
			f.draft = tc.draft
			f.invite = tc.keep
			f.expired["sentitems"] = tc.walk
			folder := "sentitems"
			if tc.archived {
				folder = "archive"
			}
			if tc.discarded {
				folder = "deleteditems"
			}
			f.put("tour", folder)
			if tc.fail {
				f.badValue["tour"] = true
				sum, err := f.sync(t, st)
				require.NoError(t, err)
				require.Equal(t, 1, sum.Errors)
				f.badValue["tour"] = false
			}
			check(tc.want)
			wantCalls := 2
			if tc.fail {
				wantCalls++
			}
			require.EqualValues(t, wantCalls, f.mimeCalls.Load(), "sending a draft refreshes its MIME")
			check(tc.want)
		})
	}
}

func TestImportMoveOnFirstDelta(t *testing.T) {
	for _, size := range []int{1, 2} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			st := testutil.NewTestStore(t)
			f := newFakeGraph(t)
			f.pageSize = size
			f.moveInDelta = true
			_, err := f.sync(t, st)
			require.NoError(t, err)
			// Archive has already returned an empty delta when Inbox reports the move.
			f.mu.Lock()
			f.folder["pickup"] = "archive"
			f.log = append(f.log, change{"pickup", "inbox"})
			f.mu.Unlock()
			_, err = f.sync(t, st)
			require.NoError(t, err)
			assert.Equal(t, map[string]string{"pickup": "Archive"}, state(t, st))
		})
	}
}

// Sending a draft during the first sync (after Drafts is walked, before Sent
// Items is walked) refreshes the archived message with the final subject, body,
// recipients, attachments, and delivered RFC Message-ID.
func TestImportDraftSentDuringFirstSyncRefreshesContentAndMessageID(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	f := newFakeGraph(t)
	f.folders = []string{"drafts", "sentitems"}
	f.draftByID = map[string]bool{"m1": true}
	f.rawByID = map[string]string{
		"m1": "From: me@example.com\r\nTo: early@example.org\r\nSubject: Draft title\r\n" +
			"Message-ID: <note@example.org>\r\nDate: Mon, 1 Jan 2024 10:00:00 +0000\r\n" +
			"MIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n" +
			"--b\r\nContent-Type: text/plain\r\n\r\nunfinished draft text\r\n" +
			"--b\r\nContent-Type: text/plain\r\nContent-Disposition: attachment; filename=draft.txt\r\n" +
			"Content-Transfer-Encoding: base64\r\n\r\nZHJhZnQ=\r\n--b--\r\n",
	}
	f.put("m1", "drafts")
	sent := false
	f.beforeDelta = func(folder string) {
		if folder == "sentitems" && !sent {
			sent = true
			// User finishes and sends the draft while the first sync is still running.
			f.folder["m1"] = "sentitems"
			f.log = append(f.log, change{"m1", "drafts"})
			f.draftByID["m1"] = false
			f.rawByID["m1"] = "From: me@example.com\r\nTo: final@example.org\r\nSubject: Final title\r\n" +
				"Message-ID: <delivery@example.org>\r\nDate: Mon, 1 Jan 2024 10:05:00 +0000\r\n" +
				"MIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=b\r\n\r\n" +
				"--b\r\nContent-Type: text/plain\r\n\r\nfinal pickup directions\r\n" +
				"--b\r\nContent-Type: application/pdf\r\nContent-Disposition: attachment; filename=final.pdf\r\n" +
				"Content-Transfer-Encoding: base64\r\n\r\nZmluYWw=\r\n--b--\r\n"
		}
	}

	_, err := f.sync(t, st)
	require.NoError(err)
	assert.Equal(map[string]string{"m1": "Sentitems"}, state(t, st))

	var id int64
	var rfcID, subject, body string
	var isSent bool
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT m.id, COALESCE(m.rfc822_message_id, ''), COALESCE(m.subject, ''), COALESCE(b.body_text, ''), m.is_sent
		FROM messages m
		LEFT JOIN message_bodies b ON b.message_id = m.id
		WHERE m.source_message_id = ?`), "m1").Scan(&id, &rfcID, &subject, &body, &isSent))
	assert.True(isSent)
	assert.Equal("Final title", subject)
	assert.Contains(body, "final pickup directions")
	assert.NotContains(body, "unfinished draft text")
	assert.Equal("delivery@example.org", rfcID)

	detail, err := st.GetMessage(id)
	require.NoError(err)
	assert.Equal([]string{"final@example.org"}, detail.To)
	var attNames []string
	attRows, err := st.DB().QueryContext(t.Context(), st.Rebind(`SELECT filename FROM attachments WHERE message_id = ? ORDER BY filename`), id)
	require.NoError(err)
	defer func() { _ = attRows.Close() }()
	for attRows.Next() {
		var name string
		require.NoError(attRows.Scan(&name))
		attNames = append(attNames, name)
	}
	require.NoError(attRows.Err())
	assert.Equal([]string{"final.pdf"}, attNames)
	rfcMap, err := st.RFC822MessageIDsContext(t.Context(), []int64{id})
	require.NoError(err)
	assert.Equal("delivery@example.org", rfcMap[id])
}

// Sending an archived draft updates its stored RFC Message-ID on incremental
// sync while keeping its internal message ID intact.
func TestImportSentDraftUpdatesRFCMessageIDOnIncrementalSync(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	f := newFakeGraph(t)
	f.folders = []string{"drafts", "sentitems"}
	f.draftByID = map[string]bool{"m1": true}
	f.rawByID = map[string]string{
		"m1": "From: me@example.com\r\nTo: a@example.org\r\nSubject: Draft\r\n" +
			"Message-ID: <note@example.org>\r\nDate: Mon, 1 Jan 2024 10:00:00 +0000\r\n\r\n" +
			"draft body\r\n",
	}
	f.put("m1", "drafts")
	_, err := f.sync(t, st)
	require.NoError(err)

	var draftID int64
	var beforeRFC string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT id, COALESCE(rfc822_message_id, '') FROM messages WHERE source_message_id = ?`), "m1").Scan(&draftID, &beforeRFC))
	require.Equal("note@example.org", beforeRFC)

	f.mu.Lock()
	f.draftByID["m1"] = false
	f.rawByID["m1"] = "From: me@example.com\r\nTo: a@example.org\r\nSubject: Sent\r\n" +
		"Message-ID: <delivery@example.org>\r\nDate: Mon, 1 Jan 2024 10:05:00 +0000\r\n\r\n" +
		"updated pickup directions\r\n"
	f.mu.Unlock()
	f.put("m1", "sentitems")

	_, err = f.sync(t, st)
	require.NoError(err)

	var afterID int64
	var afterRFC string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT id, COALESCE(rfc822_message_id, '') FROM messages WHERE source_message_id = ?`), "m1").Scan(&afterID, &afterRFC))
	assert.Equal(draftID, afterID, "sending a draft keeps its internal archive ID")
	assert.Equal("delivery@example.org", afterRFC)

	detail, err := st.GetMessage(afterID)
	require.NoError(err)
	assert.Contains(detail.BodyText, "updated pickup directions")
	rfcMap, err := st.RFC822MessageIDsContext(t.Context(), []int64{afterID})
	require.NoError(err)
	assert.Equal("delivery@example.org", rfcMap[afterID])

	var lookedUp int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT id FROM messages WHERE rfc822_message_id = ?`), "delivery@example.org").Scan(&lookedUp))
	assert.Equal(draftID, lookedUp)
	var oldCount int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COUNT(*) FROM messages WHERE rfc822_message_id = ?`), "note@example.org").Scan(&oldCount))
	assert.Zero(oldCount)
}

// Deleting a folder with its mail and renaming another existing folder to that
// name between two syncs still retires the deleted folder by ID and marks its
// deleted mail as deleted from source.
func TestImportRemovedFolderReplacedByRenamedFolderMarksDeletedMail(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	f := newFakeGraph(t)
	f.names = map[string]string{
		"clients-old":  "Clients",
		"clients-2026": "Clients 2026",
	}
	f.folders = []string{"inbox", "clients-old", "clients-2026"}
	f.put("m1", "clients-old")
	f.put("m2", "clients-old")
	f.put("m3", "clients-2026")
	_, err := f.sync(t, st)
	require.NoError(err)

	// Delete "Clients" with m1 (m2 moved to Inbox), and rename "Clients 2026" to "Clients".
	f.mu.Lock()
	f.folders = []string{"inbox", "clients-2026"}
	f.names["clients-2026"] = "Clients"
	f.folder["m2"] = "inbox"
	delete(f.folder, "m1")
	f.badLookup = map[string]bool{"m1": true}
	f.mu.Unlock()

	// Even if retirement fails transiently after labels update, the removed
	// folder keeps its provider ID so the next sync still retires it.
	_, err = f.sync(t, st)
	require.Error(err)

	f.mu.Lock()
	delete(f.badLookup, "m1")
	f.mu.Unlock()

	_, err = f.sync(t, st)
	require.NoError(err)
	assert.Equal(map[string]string{"m1": "deleted", "m2": "Inbox", "m3": "Clients"}, state(t, st))

	var liveProviderID string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT source_label_id FROM labels WHERE name = ?`), "Clients").Scan(&liveProviderID))
	assert.Equal("clients-2026", liveProviderID)
}

// A removed folder after an interrupted first walk (where page 1 stored
// messages but observation storage failed before a delta cursor was saved)
// is still retired when deleted and replaced by a new folder with the same name.
func TestImportRemovedUncursoredFolderIsRetired(t *testing.T) {
	testutil.SkipIfPostgres(t, "uses a SQLite trigger to fail observation storage mid-walk")
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	f := newFakeGraph(t)
	f.names = map[string]string{"proj-old": "Project", "proj-new": "Project"}
	f.folders = []string{"inbox", "proj-old"}
	f.put("m1", "proj-old")

	_, err := st.DB().ExecContext(t.Context(), `
		CREATE TRIGGER fail_first_observation
		BEFORE INSERT ON provider_mailbox_observations
		BEGIN
			SELECT RAISE(ABORT, 'simulated observation write failure');
		END`)
	require.NoError(err)

	_, err = f.sync(t, st)
	require.ErrorContains(err, "simulated observation write failure")

	_, err = st.DB().ExecContext(t.Context(), `DROP TRIGGER fail_first_observation`)
	require.NoError(err)

	f.mu.Lock()
	f.folders = []string{"inbox", "proj-new"}
	delete(f.folder, "m1")
	f.mu.Unlock()

	_, err = f.sync(t, st)
	require.NoError(err)
	assert.Equal(map[string]string{"m1": "deleted"}, state(t, st))
}

// File-import labels sharing an msmail source (such as an MBOX import with
// --label LocalExport) must not be treated as removed Graph folders.
func TestImportFileImportLabelNotRetiredByMicrosoftSync(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	f := newFakeGraph(t)
	f.folders = []string{"inbox"}
	f.put("m1", "inbox")
	sum, err := f.sync(t, st)
	require.NoError(err)

	localLabel, err := st.EnsureLabel(t.Context(), sum.SourceID, "LocalExport", "LocalExport", "user")
	require.NoError(err)
	convID, err := st.EnsureConversation(t.Context(), sum.SourceID, "mbox-conv", "Imported")
	require.NoError(err)
	msgID, err := st.UpsertMessage(&store.Message{
		ConversationID:  convID,
		SourceID:        sum.SourceID,
		SourceMessageID: `mbox:"/exports/local.mbox"#1`,
		MessageType:     "email",
		Subject:         sql.NullString{String: "Imported", Valid: true},
	})
	require.NoError(err)
	require.NoError(st.ReplaceMessageLabels(msgID, []int64{localLabel}))

	_, err = f.sync(t, st)
	require.NoError(err)
	assert.Equal(map[string]string{
		"m1":                           "Inbox",
		`mbox:"/exports/local.mbox"#1`: "LocalExport",
	}, state(t, st))
}

// Importing an MBOX labelled "Inbox" into an msmail account must not cause
// EnsureMicrosoftMailFoldersContext to rename live mail to "Inbox (deleted)"
// on the next sync.
func TestImportMBOXInboxLabelNotRenamedToDeletedOnMicrosoftSync(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)

	f := newFakeGraph(t)
	f.folders = []string{"graph-inbox-id"}
	f.names = map[string]string{"graph-inbox-id": "Inbox"}
	f.put("m1", "graph-inbox-id")
	sum, err := f.sync(t, st)
	require.NoError(err)

	// Simulate an MBOX import with --label Inbox on the same msmail source
	// (EnsureLabel adopts source_label_id="Inbox" on the existing Inbox label).
	mboxInbox, err := st.EnsureLabel(t.Context(), sum.SourceID, "Inbox", "Inbox", "user")
	require.NoError(err)
	convID, err := st.EnsureConversation(t.Context(), sum.SourceID, "mbox-inbox-conv", "Imported Inbox")
	require.NoError(err)
	msgID, err := st.UpsertMessage(&store.Message{
		ConversationID:  convID,
		SourceID:        sum.SourceID,
		SourceMessageID: `mbox:"/exports/inbox.mbox"#1`,
		MessageType:     "email",
		Subject:         sql.NullString{String: "Imported Inbox Mail", Valid: true},
	})
	require.NoError(err)
	require.NoError(st.ReplaceMessageLabels(msgID, []int64{mboxInbox}))

	// Next incremental Microsoft sync must keep both live mail and MBOX mail
	// under "Inbox" instead of renaming the label to "Inbox (deleted)".
	_, err = f.sync(t, st)
	require.NoError(err)

	assert.Equal(map[string]string{
		"m1":                           "Inbox",
		`mbox:"/exports/inbox.mbox"#1`: "Inbox",
	}, state(t, st))

	var deletedLabelCount int
	require.NoError(st.DB().QueryRowContext(t.Context(), `
		SELECT COUNT(*) FROM labels WHERE name LIKE '%(deleted)%'`).Scan(&deletedLabelCount))
	assert.Zero(deletedLabelCount, "MBOX Inbox label must not be renamed to Inbox (deleted)")
}

// When an MBOX import overwrites a Graph folder's source_label_id, deleting
// that Graph folder and renaming another existing folder to its name still
// walks the renamed folder so deleted Outlook mail is marked deleted while
// the imported MBOX message remains live.
func TestImportSharedMBOXLabelAndRenamedFolderRetiresDeletedMail(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)

	f := newFakeGraph(t)
	f.folders = []string{"inbox", "clients-old", "other-id"}
	f.names = map[string]string{
		"clients-old": "Clients",
		"other-id":    "Other",
	}
	f.put("m1", "clients-old")
	f.put("m2", "other-id")
	_, err := f.sync(t, st)
	require.NoError(err)

	// Import a real MBOX file into the same msmail source with --label Clients,
	// which overwrites clients-old's source_label_id with "Clients".
	mboxPath := filepath.Join(t.TempDir(), "clients.mbox")
	rawMbox := "From sender@example.org Mon Jan  1 12:00:00 2024\r\n" +
		"From: sender@example.org\r\nTo: me@example.com\r\nSubject: Archived Client Mail\r\n" +
		"Message-ID: <mbox-client-1@example.org>\r\nDate: Mon, 1 Jan 2024 12:00:00 +0000\r\n\r\n" +
		"Imported from local mbox.\r\n"
	require.NoError(os.WriteFile(mboxPath, []byte(rawMbox), 0o600))
	_, err = importer.ImportMbox(t.Context(), st, mboxPath, importer.MboxImportOptions{
		SourceType: SourceType,
		Identifier: "me@example.com",
		Labels:     []string{"Clients"},
		NoResume:   true,
	})
	require.NoError(err)

	var mboxMsgID string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT source_message_id FROM messages WHERE rfc822_message_id = ?`), "mbox-client-1@example.org").Scan(&mboxMsgID))
	require.NotEmpty(mboxMsgID)

	// Delete clients-old (and m1) and rename other-id from Other -> Clients.
	// Fail LookupMessage on m1 during the first attempt to confirm the required
	// walk is persisted in the checkpoint and completes on the next sync.
	f.mu.Lock()
	f.folders = []string{"inbox", "other-id"}
	f.names["other-id"] = "Clients"
	delete(f.folder, "m1")
	f.badLookup = map[string]bool{"m1": true}
	f.mu.Unlock()

	_, err = f.sync(t, st)
	require.Error(err)

	f.mu.Lock()
	delete(f.badLookup, "m1")
	f.mu.Unlock()

	_, err = f.sync(t, st)
	require.NoError(err)
	assert.Equal(map[string]string{
		"m1":      "deleted",
		"m2":      "Clients",
		mboxMsgID: "Clients",
	}, state(t, st))
}

// If saving the rewalk checkpoint fails (even when FailSyncWithCheckpoint also
// fails), the label merge must not have committed yet so the next sync still
// performs the replacement walk and marks deleted Outlook mail deleted.
func TestImportMergedFolderCheckpointFailurePreservesRewalk(t *testing.T) {
	testutil.SkipIfPostgres(t, "uses a SQLite trigger to reject sync_runs updates")
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)

	f := newFakeGraph(t)
	f.folders = []string{"inbox", "clients-old", "other-id"}
	f.names = map[string]string{
		"clients-old": "Clients",
		"other-id":    "Other",
	}
	f.put("m1", "clients-old")
	f.put("m2", "other-id")
	_, err := f.sync(t, st)
	require.NoError(err)

	mboxPath := filepath.Join(t.TempDir(), "clients.mbox")
	rawMbox := "From sender@example.org Mon Jan  1 12:00:00 2024\r\n" +
		"From: sender@example.org\r\nTo: me@example.com\r\nSubject: Archived Client Mail\r\n" +
		"Message-ID: <mbox-client-cp@example.org>\r\nDate: Mon, 1 Jan 2024 12:00:00 +0000\r\n\r\n" +
		"Imported from local mbox.\r\n"
	require.NoError(os.WriteFile(mboxPath, []byte(rawMbox), 0o600))
	_, err = importer.ImportMbox(t.Context(), st, mboxPath, importer.MboxImportOptions{
		SourceType: SourceType,
		Identifier: "me@example.com",
		Labels:     []string{"Clients"},
		NoResume:   true,
	})
	require.NoError(err)

	var mboxMsgID string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT source_message_id FROM messages WHERE rfc822_message_id = ?`), "mbox-client-cp@example.org").Scan(&mboxMsgID))

	f.mu.Lock()
	f.folders = []string{"inbox", "other-id"}
	f.names["other-id"] = "Clients"
	delete(f.folder, "m1")
	f.mu.Unlock()

	// Reject only cursor_before updates so StartSyncContext succeeds and both
	// UpdateSyncCheckpoint and FailSyncWithCheckpoint fail when ensureLabels
	// persists the rewalk checkpoint.
	_, err = st.DB().ExecContext(t.Context(), `
		CREATE TRIGGER fail_sync_runs_checkpoint
		BEFORE UPDATE OF cursor_before ON sync_runs
		BEGIN
			SELECT RAISE(ABORT, 'simulated checkpoint failure');
		END`)
	require.NoError(err)

	_, err = f.sync(t, st)
	require.ErrorContains(err, "simulated checkpoint failure")

	// Confirm the label merge did not commit when the checkpoint write failed.
	var otherLabelCount int
	require.NoError(st.DB().QueryRowContext(t.Context(), `
		SELECT COUNT(*) FROM labels WHERE name = 'Other'`).Scan(&otherLabelCount))
	assert.Equal(1, otherLabelCount, "label merge must not commit if checkpoint persistence fails")

	_, err = st.DB().ExecContext(t.Context(), `DROP TRIGGER fail_sync_runs_checkpoint`)
	require.NoError(err)

	// Next sync must still see the unmerged label, run the replacement walk,
	// mark m1 deleted, and keep both m2 and the MBOX message live under Clients.
	_, err = f.sync(t, st)
	require.NoError(err)
	assert.Equal(map[string]string{
		"m1":      "deleted",
		"m2":      "Clients",
		mboxMsgID: "Clients",
	}, state(t, st))
}

// When an MBOX import with multiple labels overwrites both a removed folder's
// and a renamed surviving folder's source_label_id (--label Clients --label Other),
// deleting Clients and renaming Other -> Clients still walks the surviving
// folder so deleted mail is retired, surviving mail moves to Clients, and the
// imported MBOX message stays live.
func TestImportSharedMBOXOverwritingBothFolderLabelsReconcilesRename(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)

	f := newFakeGraph(t)
	f.folders = []string{"inbox", "clients-old", "other-id"}
	f.names = map[string]string{
		"clients-old": "Clients",
		"other-id":    "Other",
	}
	f.put("m1", "clients-old")
	f.put("m2", "other-id")
	_, err := f.sync(t, st)
	require.NoError(err)

	mboxPath := filepath.Join(t.TempDir(), "both.mbox")
	rawMbox := "From sender@example.org Mon Jan  1 12:00:00 2024\r\n" +
		"From: sender@example.org\r\nTo: me@example.com\r\nSubject: Shared Labels Mail\r\n" +
		"Message-ID: <mbox-both-labels@example.org>\r\nDate: Mon, 1 Jan 2024 12:00:00 +0000\r\n\r\n" +
		"Imported with both labels.\r\n"
	require.NoError(os.WriteFile(mboxPath, []byte(rawMbox), 0o600))
	_, err = importer.ImportMbox(t.Context(), st, mboxPath, importer.MboxImportOptions{
		SourceType: SourceType,
		Identifier: "me@example.com",
		Labels:     []string{"Clients", "Other"},
		NoResume:   true,
	})
	require.NoError(err)

	var mboxMsgID string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT source_message_id FROM messages WHERE rfc822_message_id = ?`), "mbox-both-labels@example.org").Scan(&mboxMsgID))
	require.NotEmpty(mboxMsgID)

	f.mu.Lock()
	f.folders = []string{"inbox", "other-id"}
	f.names["other-id"] = "Clients"
	delete(f.folder, "m1")
	f.mu.Unlock()

	_, err = f.sync(t, st)
	require.NoError(err)

	var m1Deleted, mboxDeleted bool
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT deleted_from_source_at IS NOT NULL FROM messages WHERE source_message_id = ?`), "m1").Scan(&m1Deleted))
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT deleted_from_source_at IS NOT NULL FROM messages WHERE source_message_id = ?`), mboxMsgID).Scan(&mboxDeleted))
	assert.True(m1Deleted, "deleted Outlook message m1 must be marked deleted")
	assert.False(mboxDeleted, "imported MBOX message must stay live")

	var m2Label string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT l.name FROM messages m
		JOIN message_labels ml ON ml.message_id = m.id
		JOIN labels l ON l.id = ml.label_id
		WHERE m.source_message_id = ?`), "m2").Scan(&m2Label))
	assert.Equal("Clients", m2Label, "surviving Outlook message m2 must move to renamed folder Clients")
}

func TestIsFileImportMessageID(t *testing.T) {
	hash64 := strings.Repeat("a1", 32)
	assert.True(t, isFileImportMessageID(store.MboxMessageKey(hash64, 1)))
	assert.True(t, isFileImportMessageID("mbox-"+hash64+"-42"))
	assert.True(t, isFileImportMessageID(`mbox:"/exports/local.mbox"#1`))
	assert.True(t, isFileImportMessageID("eml-"+hash64))
	assert.True(t, isFileImportMessageID("maildir-"+hash64))
	assert.True(t, isFileImportMessageID("emlx-"+hash64))
	assert.True(t, isFileImportMessageID("pst-0123456789ab-2097540"))

	assert.False(t, isFileImportMessageID("m1"))
	assert.False(t, isFileImportMessageID("AAMkAGI2TG93AAA-1_2"))
	assert.False(t, isFileImportMessageID("eml-not-a-sha256"))
	assert.False(t, isFileImportMessageID("pst-short-123"))
}

// Renaming an existing Outlook folder onto a label created by an MBOX import
// (when no Outlook folder was removed) must not mark the MBOX message deleted.
func TestImportMBOXLabelPreservedWhenExistingFolderRenamedOntoIt(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)

	f := newFakeGraph(t)
	f.folders = []string{"inbox", "other-id"}
	f.names = map[string]string{"other-id": "Other"}
	f.put("m2", "other-id")
	sum, err := f.sync(t, st)
	require.NoError(err)

	clientsLabel, err := st.EnsureLabel(t.Context(), sum.SourceID, "Clients", "Clients", "user")
	require.NoError(err)
	convID, err := st.EnsureConversation(t.Context(), sum.SourceID, "mbox-clients", "Imported")
	require.NoError(err)
	msgID, err := st.UpsertMessage(&store.Message{
		ConversationID:  convID,
		SourceID:        sum.SourceID,
		SourceMessageID: `mbox:"/exports/clients.mbox"#1`,
		MessageType:     "email",
		Subject:         sql.NullString{String: "MBOX Clients Mail", Valid: true},
	})
	require.NoError(err)
	require.NoError(st.ReplaceMessageLabels(msgID, []int64{clientsLabel}))

	// Rename other-id from Other -> Clients without deleting any Outlook folder.
	f.mu.Lock()
	f.names["other-id"] = "Clients"
	f.mu.Unlock()

	_, err = f.sync(t, st)
	require.NoError(err)
	assert.Equal(map[string]string{
		"m2":                             "Clients",
		`mbox:"/exports/clients.mbox"#1`: "Clients",
	}, state(t, st))
}

// A crash during retryMessages after setFolder moves a legacy draft out of
// Drafts (when the prior retry marker did not yet carry retryDraftPrefix) must
// still preserve draft delivery evidence for the next sync.
func TestImportExistingRetryPreservesDraftEvidenceBeforeSetFolder(t *testing.T) {
	testutil.SkipIfPostgres(t, "uses a SQLite trigger to fail message body write during retry")
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	f := newFakeGraph(t)
	f.folders = []string{"drafts", "sentitems"}
	f.draftByID = map[string]bool{"m1": true}
	f.rawByID = map[string]string{
		"m1": "From: me@example.com\r\nTo: a@example.org\r\nSubject: Draft\r\n" +
			"Message-ID: <note@example.org>\r\nDate: Mon, 1 Jan 2024 10:00:00 +0000\r\n\r\n" +
			"draft body\r\n",
	}
	f.put("m1", "drafts")
	_, err := f.sync(t, st)
	require.NoError(err)

	// Legacy draft: is_sent=TRUE, Drafts label is the only draft evidence.
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET is_sent = TRUE WHERE source_message_id = ?`), "m1")
	require.NoError(err)

	// Queue a non-draft retry marker (as from an earlier failed draft edit download).
	f.mu.Lock()
	f.badValue = map[string]bool{"m1": true}
	f.mu.Unlock()
	f.put("m1", "drafts")
	_, err = f.sync(t, st)
	require.NoError(err)

	// Deliver m1, clear badValue, and fail message_bodies update during retryMessages.
	f.mu.Lock()
	delete(f.badValue, "m1")
	f.draftByID["m1"] = false
	f.rawByID["m1"] = "From: me@example.com\r\nTo: a@example.org\r\nSubject: Sent\r\n" +
		"Message-ID: <delivery@example.org>\r\nDate: Mon, 1 Jan 2024 10:05:00 +0000\r\n\r\n" +
		"delivered from retry\r\n"
	f.folder["m1"] = "sentitems"
	f.log = append(f.log, change{"m1", "drafts"}, change{"m1", "sentitems"})
	f.mu.Unlock()

	_, err = st.DB().ExecContext(t.Context(), `
		CREATE TRIGGER fail_retry_body
		BEFORE UPDATE ON message_bodies
		BEGIN
			SELECT RAISE(ABORT, 'simulated retry crash');
		END`)
	require.NoError(err)

	_, err = f.sync(t, st)
	require.ErrorContains(err, "simulated retry crash")

	_, err = st.DB().ExecContext(t.Context(), `DROP TRIGGER fail_retry_body`)
	require.NoError(err)

	_, err = f.sync(t, st)
	require.NoError(err)

	var rfcID, body string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COALESCE(m.rfc822_message_id, ''), COALESCE(b.body_text, '')
		FROM messages m JOIN message_bodies b ON b.message_id = m.id
		WHERE m.source_message_id = ?`), "m1").Scan(&rfcID, &body))
	assert.Equal("delivery@example.org", rfcID)
	assert.Contains(body, "delivered from retry")
}

// A storage failure during MIME download after setFolder moves a legacy draft
// out of Drafts must still preserve the draft retry marker so the next sync
// refreshes its delivered body and RFC Message-ID.
func TestImportLegacyDraftStorageFailurePreservesRetryMarker(t *testing.T) {
	testutil.SkipIfPostgres(t, "uses a SQLite trigger to fail message body write mid-delivery")
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	f := newFakeGraph(t)
	f.folders = []string{"sentitems", "drafts"}
	f.draftByID = map[string]bool{"m1": true}
	f.rawByID = map[string]string{
		"m1": "From: me@example.com\r\nTo: a@example.org\r\nSubject: Draft\r\n" +
			"Message-ID: <note@example.org>\r\nDate: Mon, 1 Jan 2024 10:00:00 +0000\r\n\r\n" +
			"draft body\r\n",
	}
	f.put("m1", "drafts")
	_, err := f.sync(t, st)
	require.NoError(err)

	// Legacy draft: is_sent defaulted to TRUE, so only the Drafts label marks it.
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET is_sent = TRUE WHERE source_message_id = ?`), "m1")
	require.NoError(err)

	f.mu.Lock()
	f.draftByID["m1"] = false
	f.rawByID["m1"] = "From: me@example.com\r\nTo: a@example.org\r\nSubject: Sent\r\n" +
		"Message-ID: <delivery@example.org>\r\nDate: Mon, 1 Jan 2024 10:05:00 +0000\r\n\r\n" +
		"delivered after crash\r\n"
	f.mu.Unlock()
	f.put("m1", "sentitems")

	_, err = st.DB().ExecContext(t.Context(), `
		CREATE TRIGGER fail_delivered_body
		BEFORE UPDATE ON message_bodies
		BEGIN
			SELECT RAISE(ABORT, 'simulated body write failure');
		END`)
	require.NoError(err)

	_, err = f.sync(t, st)
	require.ErrorContains(err, "simulated body write failure")

	_, err = st.DB().ExecContext(t.Context(), `DROP TRIGGER fail_delivered_body`)
	require.NoError(err)

	// Even if Sent Items cursor expires, the checkpointed draft retry marker
	// persisted before setFolder ensures the next sync finishes the refresh.
	f.mu.Lock()
	f.expired["sentitems"] = true
	f.mu.Unlock()
	_, err = f.sync(t, st)
	require.NoError(err)

	var rfcID, body string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COALESCE(m.rfc822_message_id, ''), COALESCE(b.body_text, '')
		FROM messages m JOIN message_bodies b ON b.message_id = m.id
		WHERE m.source_message_id = ?`), "m1").Scan(&rfcID, &body))
	assert.Equal("delivery@example.org", rfcID)
	assert.Contains(body, "delivered after crash")
}

// A completed file-import sync run on a shared msmail source must not hide
// the prior Microsoft Graph cursor or pending draft-delivery retry.
func TestImportFileImportRunDoesNotHideMicrosoftCheckpoint(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	f := newFakeGraph(t)
	f.folders = []string{"sentitems", "drafts", "proj-old"}
	f.names = map[string]string{"proj-old": "Project", "proj-new": "Project"}
	f.draftByID = map[string]bool{"d1": true}
	f.rawByID = map[string]string{
		"d1": "From: me@example.com\r\nTo: a@example.org\r\nSubject: Draft\r\n" +
			"Message-ID: <note@example.org>\r\nDate: Mon, 1 Jan 2024 10:00:00 +0000\r\n\r\n" +
			"draft body\r\n",
	}
	f.put("d1", "drafts")
	f.put("p1", "proj-old")
	sum, err := f.sync(t, st)
	require.NoError(err)

	// Simulate a legacy draft delivered between Sent Items and Drafts.
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET is_sent = TRUE WHERE source_message_id = ?`), "d1")
	require.NoError(err)
	delivered := false
	f.beforeDelta = func(folder string) {
		if folder == "drafts" && !delivered {
			delivered = true
			f.draftByID["d1"] = false
			f.rawByID["d1"] = "From: me@example.com\r\nTo: a@example.org\r\nSubject: Sent\r\n" +
				"Message-ID: <delivery@example.org>\r\nDate: Mon, 1 Jan 2024 10:05:00 +0000\r\n\r\n" +
				"delivered body\r\n"
			f.folder["d1"] = "sentitems"
			f.log = append(f.log, change{"d1", "drafts"}, change{"d1", "sentitems"})
		}
	}
	_, err = f.sync(t, st)
	require.NoError(err)
	f.mu.Lock()
	f.beforeDelta = nil
	f.mu.Unlock()

	// Complete an intervening MBOX import run on the same source with empty cursor.
	mboxRun, err := st.StartSyncContext(t.Context(), sum.SourceID, "import-mbox")
	require.NoError(err)
	require.NoError(st.CompleteSyncContext(t.Context(), mboxRun, ""))

	// Delete proj-old and recreate Project as proj-new.
	f.mu.Lock()
	f.folders = []string{"sentitems", "drafts", "proj-new"}
	delete(f.folder, "p1")
	f.mu.Unlock()

	_, err = f.sync(t, st)
	require.NoError(err)

	assert.Equal("deleted", state(t, st)["p1"])
	var rfcID, body string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COALESCE(m.rfc822_message_id, ''), COALESCE(b.body_text, '')
		FROM messages m JOIN message_bodies b ON b.message_id = m.id
		WHERE m.source_message_id = ?`), "d1").Scan(&rfcID, &body))
	assert.Equal("delivery@example.org", rfcID)
	assert.Contains(body, "delivered body")
}

// Legacy drafts delivered between Sent Items and Drafts in sync 1 retain a
// persistent delivery retry so sync 2 refreshes content and RFC Message-ID
// whether sync 2 runs incrementally or after an expired Sent Items cursor.
func TestImportLegacyDraftSentBetweenSentItemsAndDraftsAcrossSyncs(t *testing.T) {
	for _, expireCursor := range []bool{false, true} {
		name := "incremental"
		if expireCursor {
			name = "expired_cursor"
		}
		t.Run(name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			st := testutil.NewTestStore(t)
			f := newFakeGraph(t)
			f.folders = []string{"sentitems", "drafts"}
			f.draftByID = map[string]bool{"m1": true}
			f.rawByID = map[string]string{
				"m1": "From: me@example.com\r\nTo: a@example.org\r\nSubject: Draft\r\n" +
					"Message-ID: <note@example.org>\r\nDate: Mon, 1 Jan 2024 10:00:00 +0000\r\n\r\n" +
					"draft body\r\n",
			}
			f.put("m1", "drafts")
			_, err := f.sync(t, st)
			require.NoError(err)

			// Simulate a legacy archive row where is_sent defaulted to TRUE.
			_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET is_sent = TRUE WHERE source_message_id = ?`), "m1")
			require.NoError(err)

			// Deliver m1 after Sent Items runs but before Drafts runs in sync 1.
			delivered := false
			f.beforeDelta = func(folder string) {
				if folder == "drafts" && !delivered {
					delivered = true
					f.draftByID["m1"] = false
					f.rawByID["m1"] = "From: me@example.com\r\nTo: a@example.org\r\nSubject: Sent\r\n" +
						"Message-ID: <delivery@example.org>\r\nDate: Mon, 1 Jan 2024 10:05:00 +0000\r\n\r\n" +
						"delivered body\r\n"
					f.folder["m1"] = "sentitems"
					f.log = append(f.log, change{"m1", "drafts"}, change{"m1", "sentitems"})
				}
			}
			_, err = f.sync(t, st)
			require.NoError(err)

			f.mu.Lock()
			f.beforeDelta = nil
			if expireCursor {
				f.expired["sentitems"] = true
			}
			f.mu.Unlock()

			_, err = f.sync(t, st)
			require.NoError(err)

			var rfcID, body string
			require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
				SELECT COALESCE(m.rfc822_message_id, ''), COALESCE(b.body_text, '')
				FROM messages m JOIN message_bodies b ON b.message_id = m.id
				WHERE m.source_message_id = ?`), "m1").Scan(&rfcID, &body))
			assert.Equal("delivery@example.org", rfcID)
			assert.Contains(body, "delivered body")
		})
	}
}

// Moving an unsent draft invitation to Deleted Items or Archive without an
// isDraft field from Graph must not flip is_sent to true or extract a calendar event.
func TestImportDiscardedDraftWithoutIsDraftDoesNotCreateCalendarEvent(t *testing.T) {
	inviteRaw := "From: me@example.com\r\nTo: guest@example.org\r\nSubject: Unsent Invite\r\n" +
		"Message-ID: <draft-invite@example.org>\r\nDate: Mon, 1 Jan 2024 10:00:00 +0000\r\n" +
		"MIME-Version: 1.0\r\nContent-Type: text/calendar; method=REQUEST; charset=UTF-8\r\n\r\n" +
		"BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Example//Test//EN\r\nMETHOD:REQUEST\r\n" +
		"BEGIN:VEVENT\r\nUID:unsent-invite-1@example.org\r\nDTSTAMP:20240101T100000Z\r\n" +
		"DTSTART:20240102T150000Z\r\nDTEND:20240102T160000Z\r\nSUMMARY:Unsent Invite\r\n" +
		"ORGANIZER:mailto:me@example.com\r\nATTENDEE:mailto:guest@example.org\r\n" +
		"END:VEVENT\r\nEND:VCALENDAR\r\n"

	for _, dest := range []string{"deleteditems", "archive"} {
		t.Run(dest, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			st := testutil.NewTestStore(t)
			f := newFakeGraph(t)
			f.folders = []string{"drafts", dest}
			f.omitIsDraft = true
			f.rawByID = map[string]string{"m1": inviteRaw}
			f.put("m1", "drafts")
			_, err := f.sync(t, st)
			require.NoError(err)

			f.put("m1", dest)
			_, err = f.sync(t, st)
			require.NoError(err)

			var isSent bool
			require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
				SELECT is_sent FROM messages WHERE source_message_id = ?`), "m1").Scan(&isSent))
			assert.False(isSent, "discarding a draft without isDraft must not mark it sent")

			var calCount int
			require.NoError(st.DB().QueryRowContext(t.Context(), `
				SELECT COUNT(*) FROM messages WHERE message_type = 'calendar_event'`).Scan(&calCount))
			assert.Zero(calCount, "discarded unsent invitation must not create a calendar event")
		})
	}
}

// Legacy drafts (archived before is_sent existed) and walks where Graph omits
// isDraft still refresh content and delivered RFC Message-ID on delivery.
func TestImportLegacyDraftAndMissingIsDraftRefreshOnDelivery(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	f := newFakeGraph(t)
	f.folders = []string{"drafts", "sentitems"}
	f.omitIsDraft = true
	f.rawByID = map[string]string{
		"m1": "From: me@example.com\r\nTo: a@example.org\r\nSubject: Draft\r\n" +
			"Message-ID: <note@example.org>\r\nDate: Mon, 1 Jan 2024 10:00:00 +0000\r\n\r\n" +
			"draft body\r\n",
	}
	f.put("m1", "drafts")
	_, err := f.sync(t, st)
	require.NoError(err)

	// Simulate a legacy archive row where is_sent defaulted to TRUE while still
	// carrying the Drafts folder label.
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET is_sent = TRUE WHERE source_message_id = ?`), "m1")
	require.NoError(err)

	f.mu.Lock()
	f.rawByID["m1"] = "From: me@example.com\r\nTo: a@example.org\r\nSubject: Sent\r\n" +
		"Message-ID: <delivery@example.org>\r\nDate: Mon, 1 Jan 2024 10:05:00 +0000\r\n\r\n" +
		"delivered body\r\n"
	f.expired["sentitems"] = true
	f.mu.Unlock()
	f.put("m1", "sentitems")

	_, err = f.sync(t, st)
	require.NoError(err)

	var rfcID, body string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COALESCE(m.rfc822_message_id, ''), COALESCE(b.body_text, '')
		FROM messages m JOIN message_bodies b ON b.message_id = m.id
		WHERE m.source_message_id = ?`), "m1").Scan(&rfcID, &body))
	assert.Equal("delivery@example.org", rfcID)
	assert.Contains(body, "delivered body")
}

// A transient 404 on $value while LookupMessage still finds the message keeps
// a retry marker so the next sync finishes refreshing its MIME and Message-ID.
func TestImportTransientMIME404RetriesRefreshOnNextSync(t *testing.T) {
	t.Run("inbox update", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		st := testutil.NewTestStore(t)
		f := newFakeGraph(t)
		f.folders = []string{"inbox"}
		f.rawByID = map[string]string{
			"m1": "From: a@example.org\r\nTo: me@example.com\r\nSubject: Original\r\n" +
				"Message-ID: <orig@example.org>\r\nDate: Mon, 1 Jan 2024 10:00:00 +0000\r\n\r\n" +
				"initial body\r\n",
		}
		f.put("m1", "inbox")
		_, err := f.sync(t, st)
		require.NoError(err)

		f.mu.Lock()
		f.rawByID["m1"] = "From: a@example.org\r\nTo: me@example.com\r\nSubject: Updated\r\n" +
			"Message-ID: <orig@example.org>\r\nDate: Mon, 1 Jan 2024 10:00:00 +0000\r\n\r\n" +
			"refreshed after transient 404\r\n"
		f.goneOnceValue = map[string]bool{"m1": true}
		f.mu.Unlock()
		f.put("m1", "inbox")

		_, err = f.sync(t, st)
		require.NoError(err)

		// Verify the 404 actually happened and Sync 2 left the old body intact.
		f.mu.Lock()
		assert.Empty(f.goneOnceValue, "transient 404 must have been triggered")
		f.mu.Unlock()
		var midBody string
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
			SELECT COALESCE(b.body_text, '') FROM messages m
			JOIN message_bodies b ON b.message_id = m.id
			WHERE m.source_message_id = ?`), "m1").Scan(&midBody))
		assert.Contains(midBody, "initial body")
		assert.Equal(map[string]string{"m1": "Inbox"}, state(t, st))

		// Next sync has no delta changes; only the queued retry refreshes m1.
		_, err = f.sync(t, st)
		require.NoError(err)

		var finalBody string
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
			SELECT COALESCE(b.body_text, '') FROM messages m
			JOIN message_bodies b ON b.message_id = m.id
			WHERE m.source_message_id = ?`), "m1").Scan(&finalBody))
		assert.Contains(finalBody, "refreshed after transient 404")
	})

	t.Run("delivered draft", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		st := testutil.NewTestStore(t)
		f := newFakeGraph(t)
		f.folders = []string{"drafts", "sentitems"}
		f.draftByID = map[string]bool{"m1": true}
		f.rawByID = map[string]string{
			"m1": "From: me@example.com\r\nTo: a@example.org\r\nSubject: Draft\r\n" +
				"Message-ID: <note@example.org>\r\nDate: Mon, 1 Jan 2024 10:00:00 +0000\r\n\r\n" +
				"draft body\r\n",
		}
		f.put("m1", "drafts")
		_, err := f.sync(t, st)
		require.NoError(err)

		// Deliver m1 only in Sent Items delta (no Drafts removal event) so the
		// Sent Items transient-404 path alone is responsible for queuing the retry.
		f.mu.Lock()
		f.draftByID["m1"] = false
		f.rawByID["m1"] = "From: me@example.com\r\nTo: a@example.org\r\nSubject: Sent\r\n" +
			"Message-ID: <delivery@example.org>\r\nDate: Mon, 1 Jan 2024 10:05:00 +0000\r\n\r\n" +
			"delivered after transient 404\r\n"
		f.folder["m1"] = "sentitems"
		f.log = append(f.log, change{"m1", "sentitems"})
		f.goneOnceValue = map[string]bool{"m1": true}
		f.mu.Unlock()

		_, err = f.sync(t, st)
		require.NoError(err)

		f.mu.Lock()
		assert.Empty(f.goneOnceValue, "transient 404 must have been triggered")
		f.mu.Unlock()
		var midRFC, midBody string
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
			SELECT COALESCE(m.rfc822_message_id, ''), COALESCE(b.body_text, '')
			FROM messages m JOIN message_bodies b ON b.message_id = m.id
			WHERE m.source_message_id = ?`), "m1").Scan(&midRFC, &midBody))
		assert.Equal("note@example.org", midRFC)
		assert.Contains(midBody, "draft body")

		// Next sync retries the queued draft MIME refresh.
		_, err = f.sync(t, st)
		require.NoError(err)

		var rfcID, body string
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
			SELECT COALESCE(m.rfc822_message_id, ''), COALESCE(b.body_text, '')
			FROM messages m JOIN message_bodies b ON b.message_id = m.id
			WHERE m.source_message_id = ?`), "m1").Scan(&rfcID, &body))
		assert.Equal("delivery@example.org", rfcID)
		assert.Contains(body, "delivered after transient 404")
	})
}
