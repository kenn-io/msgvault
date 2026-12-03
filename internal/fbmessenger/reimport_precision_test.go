package fbmessenger

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestImportDYI_JSONThenHTMLMinutePrecision(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	first := `{"sender_name":"Alice","timestamp_ms":1600000000123,"content":"first"}`
	second := `{"sender_name":"Alice","timestamp_ms":1600000060456,"content":"second"}`
	writeMessengerFile(t, dir, messengerJSON(first+","+second))
	importFixture(t, st, root)
	before := snapshotRowCounts(t, st)
	html := `<!DOCTYPE html><html><head><title>Alice</title></head><body><div>Participants: Alice, Bob</div><div><div>Alice</div><div>first</div><div>Sep 13, 2020, 12:26 PM</div></div><div><div>Alice</div><div>second</div><div>Sep 13, 2020, 12:27 PM</div></div></body></html>`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "message_1.html"), []byte(html), 0644))
	_, err := ImportDYI(t.Context(), st, ImportOptions{Me: Address("Test User").Email, RootDir: root, Format: "html", AttachmentsDir: t.TempDir()})
	require.NoError(t, err)
	assert.Equal(t, before, snapshotRowCounts(t, st))
	var sentAt time.Time
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT sent_at FROM messages WHERE snippet = 'first'`).Scan(&sentAt))
	assert.Equal(t, int64(1600000000123), sentAt.UnixMilli())
}

func TestImportDYI_HTMLMinuteCollisionRemainsUnassigned(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	first := `{"sender_name":"Alice","timestamp_ms":1600000000123,"content":"same"}`
	second := `{"sender_name":"Alice","timestamp_ms":1600000010456,"content":"same"}`
	writeMessengerFile(t, dir, messengerJSON(first+","+second))
	importFixture(t, st, root)
	html := `<!DOCTYPE html><html><head><title>Alice</title></head><body><div>Participants: Alice, Bob</div><div><div>Alice</div><div>same</div><div>Sep 13, 2020, 12:26 PM</div></div></body></html>`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "message_1.html"), []byte(html), 0644))
	summary, err := ImportDYI(t.Context(), st, ImportOptions{Me: Address("Test User").Email, RootDir: root, Format: "html", AttachmentsDir: t.TempDir()})
	require.NoError(t, err)
	assert.Equal(t, 2, countMessages(t, st, ""))
	assert.Equal(t, int64(1), summary.MessagesSkipped)
}

func TestImportDYI_HTMLThenJSONMinutePrecision(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	html := `<!DOCTYPE html><html><head><title>Alice</title></head><body><div>Participants: Alice, Bob</div><div><div>Alice</div><div>first</div><div>Sep 13, 2020, 12:26 PM</div></div><div><div>Alice</div><div>second</div><div>Sep 13, 2020, 12:27 PM</div></div></body></html>`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "message_1.html"), []byte(html), 0644))
	_, err := ImportDYI(t.Context(), st, ImportOptions{Me: Address("Test User").Email, RootDir: root, Format: "html", AttachmentsDir: t.TempDir()})
	require.NoError(t, err)
	before := snapshotRowCounts(t, st)
	first := `{"sender_name":"Alice","timestamp_ms":1600000000123,"content":"first"}`
	second := `{"sender_name":"Alice","timestamp_ms":1600000060456,"content":"second"}`
	writeMessengerFile(t, dir, messengerJSON(first+","+second))
	importFixture(t, st, root)
	assert.Equal(t, before, snapshotRowCounts(t, st))
}

func TestImportDYI_HTMLSecondPrecisionDistinguishesMessages(t *testing.T) {
	st := testutil.NewTestStore(t)
	root, dir := messengerThreadDir(t)
	first := `{"sender_name":"Alice","timestamp_ms":1600000000123,"content":"same"}`
	second := `{"sender_name":"Alice","timestamp_ms":1600000010456,"content":"same"}`
	writeMessengerFile(t, dir, messengerJSON(first+","+second))
	importFixture(t, st, root)
	html := `<!DOCTYPE html><html><head><title>Alice</title></head><body><div>Participants: Alice, Bob</div><div><div>Alice</div><div>same</div><div>Sep 13, 2020, 12:26:40 PM</div></div></body></html>`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "message_1.html"), []byte(html), 0644))
	summary, err := ImportDYI(t.Context(), st, ImportOptions{Me: Address("Test User").Email, RootDir: root, Format: "html", AttachmentsDir: t.TempDir()})
	require.NoError(t, err)
	assert.Equal(t, 2, countMessages(t, st, ""))
	assert.Zero(t, summary.MessagesSkipped)
}
