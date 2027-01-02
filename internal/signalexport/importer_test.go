package signalexport

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/packstore"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/signalandroid"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/packcatalog"
	"go.kenn.io/msgvault/internal/testutil"
)

const (
	testPhone = "+12025550123"
	header    = `{"version":"1","backupTimeMs":"1730000000000","currentAppVersion":"fictional-1"}`
	account   = `{"account":{}}`
	self      = `{"recipient":{"id":"1","self":{}}}`
	alice     = `{"recipient":{"id":"2","contact":{"aci":"AQEBAQEBAQEBAQEBAQEBAQ==","e164":"12025550101","profileGivenName":"Example"}}}`
	group     = `{"recipient":{"id":"3","group":{"masterKey":"AgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgI=","snapshot":{"title":{"title":"Fictional workshop"}}}}}`
	direct    = `{"chat":{"id":"7","recipientId":"2"}}`
	groupChat = `{"chat":{"id":"8","recipientId":"3"}}`
)

func fixture(t *testing.T) string {
	t.Helper()
	dst := t.TempDir()
	require.NoError(t, os.CopyFS(dst, os.DirFS("testdata/native-v1")))
	return dst
}

func options(t *testing.T, root string) ImportOptions {
	t.Helper()
	return ImportOptions{RootDir: root, Phone: testPhone, AttachmentsDir: t.TempDir()}
}

func writeLines(t *testing.T, root string, lines []string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(root, "metadata.json"), []byte(`{"version":1}`), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "main.jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0600))
}

func writeMedia(t *testing.T, root string, data []byte) (hashB64, hashHex string) {
	t.Helper()
	sum := sha256.Sum256(data)
	hashHex = hex.EncodeToString(sum[:])
	dir := filepath.Join(root, "files", hashHex[:2])
	require.NoError(t, os.MkdirAll(dir, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, hashHex+".txt"), data, 0600))
	return base64.StdEncoding.EncodeToString(sum[:]), hashHex
}

func messageCount(t *testing.T, st *store.Store) int {
	t.Helper()
	var n int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM messages").Scan(&n))
	return n
}

func TestImportNativeFixtureAndReplay(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	root := fixture(t)
	opts := options(t, root)

	// Invalid phone fails before opening archive.
	_, err := Import(t.Context(), st, ImportOptions{RootDir: root, Phone: "personal", AttachmentsDir: opts.AttachmentsDir})
	require.ErrorContains(err, "--phone")

	s, err := Import(t.Context(), st, opts)
	require.NoError(err)
	assert.EqualValues(3, s.MessagesAdded)
	assert.Equal(1, s.AttachmentsStored)
	assert.Zero(s.AttachmentsMissing)
	assert.Empty(s.Skipped)

	// Verify signal_aci participant uses signalandroid's canonical UUID identifier.
	pid, _, err := st.ParticipantByIdentifierContext(t.Context(), signalandroid.ACIIdentifierType, "01010101-0101-0101-0101-010101010101")
	require.NoError(err)
	assert.NotZero(pid)

	// Replay is idempotent even if device-local dateReceived differs.
	data, err := os.ReadFile(filepath.Join(root, "main.jsonl"))
	require.NoError(err)
	updated := strings.Replace(string(data), `"incoming":{}`, `"incoming":{"dateReceived":"1700000000999"}`, 1)
	require.NoError(os.WriteFile(filepath.Join(root, "main.jsonl"), []byte(updated), 0600))
	s, err = Import(t.Context(), st, opts)
	require.NoError(err)
	assert.Zero(s.MessagesAdded)
	assert.EqualValues(3, s.MessagesExisting)
	assert.Zero(s.MessagesChanged)
	assert.Equal(3, messageCount(t, st))
}

func TestImportReusesSignalAndroidIdentities(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)

	// Pre-seed a phone participant like signalandroid or WhatsApp would.
	existingPhoneID, err := st.EnsureParticipantByPhone(t.Context(), "+12025550101", "Example", signalandroid.SourceType)
	require.NoError(err)

	root := t.TempDir()
	pniOnly := `{"recipient":{"id":"4","contact":{"pni":"AwMDAwMDAwMDAwMDAwMDAw==","profileGivenName":"PNI Contact"}}}`
	pniChat := `{"chat":{"id":"10","recipientId":"4"}}`
	writeLines(t, root, []string{
		header, account, self, alice, pniOnly, direct, pniChat,
		`{"chatItem":{"chatId":"7","authorId":"2","dateSent":"1700000000000","incoming":{},"standardMessage":{"text":{"body":"Hello phone+ACI"}}}}`,
		`{"chatItem":{"chatId":"10","authorId":"4","dateSent":"1700000001000","incoming":{},"standardMessage":{"text":{"body":"Hello PNI"}}}}`,
	})
	s, err := Import(t.Context(), st, options(t, root))
	require.NoError(err)
	assert.EqualValues(2, s.MessagesAdded)

	// Contact with E.164+ACI reuses the existing phone participant and binds signal_aci.
	var senderID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT sender_id FROM messages WHERE sent_at = ?"), time.UnixMilli(1700000000000).UTC()).Scan(&senderID))
	assert.Equal(existingPhoneID, senderID)
	aciPID, _, err := st.ParticipantByIdentifierContext(t.Context(), signalandroid.ACIIdentifierType, "01010101-0101-0101-0101-010101010101")
	require.NoError(err)
	assert.Equal(existingPhoneID, aciPID)

	// PNI-only contact gets signal_pni identifier.
	pniPID, _, err := st.ParticipantByIdentifierContext(t.Context(), signalandroid.PNIIdentifierType, "03030303-0303-0303-0303-030303030303")
	require.NoError(err)
	assert.NotZero(pniPID)
}

func TestImportKeyVersionDecoupledAndFormatCheck(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	root := fixture(t)
	opts := options(t, root)

	s, err := Import(t.Context(), st, opts)
	require.NoError(err)
	assert.EqualValues(3, s.MessagesAdded)

	// Message keys use fixed messageKeyVersion ("v1"), independent of sync_cursor.
	var key string
	require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT source_message_id FROM messages LIMIT 1").Scan(&key))
	assert.True(strings.HasPrefix(key, `["v1",`))

	// Cursor state starts at format version 1 and rejects newer versions.
	src, err := st.GetSourceByID(s.SourceID)
	require.NoError(err)
	assert.JSONEq(`{"signal_export_format":1}`, src.SyncCursor.String)

	require.NoError(st.UpdateSourceSyncState(t.Context(), s.SourceID, `{"signal_export_format":2}`))
	_, err = Import(t.Context(), st, opts)
	require.ErrorIs(err, ErrNewerFormat)
}

func TestImportEditsOmissionsAndSkips(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	writeLines(t, root, []string{
		header, account, self, alice, group, direct, groupChat,
		`{}`,
		`{"adHocCall":{}}`,
		`{"futureFrame":{}}`,
		`{"chatItem":{"chatId":"7","authorId":"2","dateSent":"1700000001000","incoming":{},"sms":true,"expireStartDate":"1700000001000","expiresInMs":"3600000","revisions":[{"chatId":"7","authorId":"2","dateSent":"1700000000500","incoming":{},"standardMessage":{"text":{"body":"Original"}}}],"standardMessage":{"text":{"body":"Edited","bodyRanges":[{}]},"quote":{},"reactions":[{}]}}}`,
		`{"chatItem":{"chatId":"7","authorId":"2","dateSent":"1700000002000","incoming":{},"remoteDeletedMessage":{}}}`,
		`{"chatItem":{"chatId":"7","authorId":"1","dateSent":"1700000003000","incoming":{},"standardMessage":{"text":{"body":"Direction conflict"}}}}`,
		`{"chatItem":{"chatId":"8","authorId":"2","dateSent":"1700000004000","incoming":{},"standardMessage":{"text":{"body":"Group msg"}}}}`,
	})
	s, err := Import(t.Context(), st, options(t, root))
	require.NoError(err)
	assert.EqualValues(2, s.MessagesAdded)
	assert.EqualValues(1, s.EmptyFrames)
	assert.EqualValues(1, s.UnknownFrames)
	assert.Equal(int64(1), s.Skipped["remoteDeletedMessage"])
	assert.Equal(int64(1), s.Skipped["direction_conflict"])
	assert.Equal(int64(1), s.Omitted["adHocCall"])
	assert.Equal(int64(1), s.Omitted["sms"])
	assert.Equal(int64(1), s.Omitted["quote"])
	assert.Equal(int64(1), s.Omitted["reactions"])
	assert.Equal(int64(1), s.Omitted["revision_history"])

	// Edited message anchors to the oldest revision's sent_at.
	var body string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT mb.body_text FROM messages m JOIN message_bodies mb ON mb.message_id = m.id WHERE m.sent_at = ?"), time.UnixMilli(1700000000500).UTC()).Scan(&body))
	assert.Equal("Edited", body)
}

func TestImportSameMillisecondCollisionsAndAmbiguity(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	opts := options(t, root)

	mA := `{"chatItem":{"chatId":"7","authorId":"2","dateSent":"1700000000000","incoming":{},"standardMessage":{"text":{"body":"A"}}}}`
	mB := `{"chatItem":{"chatId":"7","authorId":"2","dateSent":"1700000000000","incoming":{},"standardMessage":{"text":{"body":"B"}}}}`
	writeLines(t, root, []string{header, account, self, alice, direct, mA, mB})
	s, err := Import(t.Context(), st, opts)
	require.NoError(err)
	assert.EqualValues(2, s.MessagesAdded)

	// Reordered collision skips both slots as ambiguous without modifying saved rows.
	writeLines(t, root, []string{header, account, self, alice, direct, mB, mA})
	s, err = Import(t.Context(), st, opts)
	require.NoError(err)
	assert.Zero(s.MessagesAdded)
	assert.EqualValues(2, s.Skipped["ambiguous_message"])
	assert.Equal(2, messageCount(t, st))
}

func TestImportReorderedAttachmentOnlyMessagesDoNotSwap(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	opts := options(t, root)

	dataA, dataB := []byte("attachment alpha"), []byte("attachment beta")
	sumA, sumB := sha256.Sum256(dataA), sha256.Sum256(dataB)
	hashA, hashB := base64.StdEncoding.EncodeToString(sumA[:]), base64.StdEncoding.EncodeToString(sumB[:])
	msgA := fmt.Sprintf(`{"chatItem":{"chatId":"7","authorId":"2","dateSent":"1700000000000","incoming":{},"standardMessage":{"attachments":[{"pointer":{"contentType":"text/plain","fileName":"a.txt","locatorInfo":{"plaintextHash":%q}}}]}}}`, hashA)
	msgB := fmt.Sprintf(`{"chatItem":{"chatId":"7","authorId":"2","dateSent":"1700000000000","incoming":{},"standardMessage":{"attachments":[{"pointer":{"contentType":"text/plain","fileName":"b.txt","locatorInfo":{"plaintextHash":%q}}}]}}}`, hashB)

	// First import has missing media for both attachment-only messages.
	writeLines(t, root, []string{header, account, self, alice, direct, msgA, msgB})
	s, err := Import(t.Context(), st, opts)
	require.NoError(err)
	assert.EqualValues(2, s.MessagesAdded)
	assert.Equal(2, s.AttachmentsMissing)

	// Reimporting in reverse order with both files present must skip both as
	// ambiguous instead of swapping their attachment files.
	writeMedia(t, root, dataA)
	writeMedia(t, root, dataB)
	writeLines(t, root, []string{header, account, self, alice, direct, msgB, msgA})
	s, err = Import(t.Context(), st, opts)
	require.NoError(err)
	assert.Zero(s.MessagesAdded)
	assert.EqualValues(2, s.Skipped["ambiguous_message"])
	assert.Zero(s.AttachmentsStored)
	var populated int
	require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM attachments WHERE COALESCE(content_hash, '') != ''").Scan(&populated))
	assert.Zero(populated)
}

func TestImportAttachmentEditDoesNotFillOriginalMissingSlot(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	opts := options(t, root)

	dataA, dataB := []byte("original file A"), []byte("replacement file B")
	sumA, sumB := sha256.Sum256(dataA), sha256.Sum256(dataB)
	hashA, hashB := base64.StdEncoding.EncodeToString(sumA[:]), base64.StdEncoding.EncodeToString(sumB[:])
	msgA := fmt.Sprintf(`{"chatItem":{"chatId":"7","authorId":"2","dateSent":"1700000000000","incoming":{},"standardMessage":{"text":{"body":"Caption"},"attachments":[{"pointer":{"contentType":"text/plain","fileName":"a.txt","locatorInfo":{"plaintextHash":%q}}}]}}}`, hashA)
	msgB := fmt.Sprintf(`{"chatItem":{"chatId":"7","authorId":"2","dateSent":"1700000000000","incoming":{},"standardMessage":{"text":{"body":"Caption"},"attachments":[{"pointer":{"contentType":"text/plain","fileName":"b.txt","locatorInfo":{"plaintextHash":%q}}}]}}}`, hashB)

	writeLines(t, root, []string{header, account, self, alice, direct, msgA})
	s, err := Import(t.Context(), st, opts)
	require.NoError(err)
	assert.EqualValues(1, s.MessagesAdded)
	assert.Equal(1, s.AttachmentsMissing)

	// Reimport with B present and A still missing: must NOT store B into A's slot.
	writeMedia(t, root, dataB)
	writeLines(t, root, []string{header, account, self, alice, direct, msgB})
	s, err = Import(t.Context(), st, opts)
	require.NoError(err)
	assert.EqualValues(1, s.MessagesExisting)
	assert.EqualValues(1, s.MessagesChanged)
	assert.Zero(s.AttachmentsStored)
	assert.Equal(1, s.AttachmentsMissing)

	// Supplying A repairs the original slot with A's hash.
	_, hexA := writeMedia(t, root, dataA)
	s, err = Import(t.Context(), st, opts)
	require.NoError(err)
	assert.Equal(1, s.AttachmentsStored)
	var storedHash string
	require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT content_hash FROM attachments").Scan(&storedHash))
	assert.Equal(hexA, storedHash)
}

func TestImportHashlessAttachmentRejectsConflictingLocatorKey(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	opts := options(t, root)

	// Saved attachment lacks plaintextHash but records ClientUUID U and locator key K1.
	saved := `{"chatItem":{"chatId":"7","authorId":"2","dateSent":"1700000000000","incoming":{},"standardMessage":{"text":{"body":"Hashless"},"attachments":[{"clientUuid":"AQEBAQEBAQEBAQEBAQEBAQ==","pointer":{"contentType":"text/plain","fileName":"a.txt","locatorInfo":{"key":"K1K1K1K1K1K1K1K1K1K1Kw=="}}}]}}}`
	writeLines(t, root, []string{header, account, self, alice, direct, saved})
	s, err := Import(t.Context(), st, opts)
	require.NoError(err)
	assert.EqualValues(1, s.MessagesAdded)
	assert.Equal(1, s.AttachmentsMissing)

	// Replacement shares UUID U but has a different locator key K2: must NOT fill the slot.
	replData := []byte("replacement payload for K2")
	replHashB64, _ := writeMedia(t, root, replData)
	conflict := fmt.Sprintf(`{"chatItem":{"chatId":"7","authorId":"2","dateSent":"1700000000000","incoming":{},"standardMessage":{"text":{"body":"Hashless"},"attachments":[{"clientUuid":"AQEBAQEBAQEBAQEBAQEBAQ==","pointer":{"contentType":"text/plain","fileName":"b.txt","locatorInfo":{"key":"K2K2K2K2K2K2K2K2K2K2Kw==","plaintextHash":%q}}}]}}}`, replHashB64)
	writeLines(t, root, []string{header, account, self, alice, direct, conflict})
	s, err = Import(t.Context(), st, opts)
	require.NoError(err)
	assert.EqualValues(1, s.MessagesExisting)
	assert.EqualValues(1, s.MessagesChanged)
	assert.Zero(s.AttachmentsStored)
	assert.Equal(1, s.AttachmentsMissing)

	// Matching both UUID U and locator key K1 repairs the slot.
	origData := []byte("original payload for K1")
	origHashB64, origHashHex := writeMedia(t, root, origData)
	compatible := fmt.Sprintf(`{"chatItem":{"chatId":"7","authorId":"2","dateSent":"1700000000000","incoming":{},"standardMessage":{"text":{"body":"Hashless"},"attachments":[{"clientUuid":"AQEBAQEBAQEBAQEBAQEBAQ==","pointer":{"contentType":"text/plain","fileName":"a.txt","locatorInfo":{"key":"K1K1K1K1K1K1K1K1K1K1Kw==","plaintextHash":%q}}}]}}}`, origHashB64)
	writeLines(t, root, []string{header, account, self, alice, direct, compatible})
	s, err = Import(t.Context(), st, opts)
	require.NoError(err)
	assert.Equal(1, s.AttachmentsStored)
	var storedHash string
	require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT content_hash FROM attachments").Scan(&storedHash))
	assert.Equal(origHashHex, storedHash)
}

func TestImportReconcilesACIWithLaterPhoneAndPreservesArchivedAliases(t *testing.T) {
	t.Run("replaying only archived messages reconciles ACI-only contact with phone contact from another source", func(t *testing.T) {
		assert, require := assert.New(t), require.New(t)
		st := testutil.NewTestStore(t)
		root := t.TempDir()
		opts := options(t, root)

		waPID, err := st.EnsureParticipantByPhone(t.Context(), "+12025550101", "Alice Other", "whatsapp")
		require.NoError(err)

		aciOnly := `{"recipient":{"id":"2","contact":{"aci":"AQEBAQEBAQEBAQEBAQEBAQ==","profileGivenName":"Example"}}}`
		msg := `{"chatItem":{"chatId":"7","authorId":"2","dateSent":"1700000000000","incoming":{},"standardMessage":{"text":{"body":"ACI only"}}}}`
		writeLines(t, root, []string{header, account, self, aciOnly, direct, msg})
		s, err := Import(t.Context(), st, opts)
		require.NoError(err)
		assert.EqualValues(1, s.MessagesAdded)

		// Replay only the already-archived message once the phone number becomes known.
		writeLines(t, root, []string{header, account, self, alice, direct, msg})
		s, err = Import(t.Context(), st, opts)
		require.NoError(err)
		assert.Zero(s.MessagesAdded)
		assert.EqualValues(1, s.MessagesExisting)

		aciPID, hasPhone, err := st.ParticipantByIdentifierContext(t.Context(), signalandroid.ACIIdentifierType, "01010101-0101-0101-0101-010101010101")
		require.NoError(err)
		assert.Equal(waPID, aciPID)
		assert.True(hasPhone)

		var senderID int64
		require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT sender_id FROM messages").Scan(&senderID))
		assert.Equal(waPID, senderID)

		// Stored-envelope FTS must reflect the merged phone immediately without RebuildFTS.
		_, phoneHits, err := st.SearchMessagesContext(t.Context(), "+12025550101", 0, 10)
		require.NoError(err)
		assert.EqualValues(1, phoneHits)
	})

	t.Run("phone-only history survives gaining ACI and changing phone number while recycled number stays separate", func(t *testing.T) {
		assert, require := assert.New(t), require.New(t)
		st := testutil.NewTestStore(t)
		root := t.TempDir()
		opts := options(t, root)

		phoneOnly := `{"recipient":{"id":"2","contact":{"e164":"12025550101","profileGivenName":"Example"}}}`
		directBefore := `{"chatItem":{"chatId":"7","authorId":"2","dateSent":"1700000000000","incoming":{},"standardMessage":{"text":{"body":"Direct before ACI"}}}}`
		groupBefore := `{"chatItem":{"chatId":"8","authorId":"2","dateSent":"1700000000500","incoming":{},"standardMessage":{"text":{"body":"Group before ACI"}}}}`
		writeLines(t, root, []string{header, account, self, phoneOnly, group, direct, groupChat, directBefore, groupBefore})
		s, err := Import(t.Context(), st, opts)
		require.NoError(err)
		assert.EqualValues(2, s.MessagesAdded)

		// Alice gains an ACI while keeping her phone number.
		directAfterACI := `{"chatItem":{"chatId":"7","authorId":"2","dateSent":"1700000001000","incoming":{},"standardMessage":{"text":{"body":"Direct after ACI"}}}}`
		writeLines(t, root, []string{header, account, self, alice, group, direct, groupChat, directBefore, groupBefore, directAfterACI})
		s, err = Import(t.Context(), st, opts)
		require.NoError(err)
		assert.EqualValues(1, s.MessagesAdded)
		assert.EqualValues(2, s.MessagesExisting)

		// Alice changes phone number (same ACI), while another Signal account takes the recycled number.
		aliceNewPhone := `{"recipient":{"id":"2","contact":{"aci":"AQEBAQEBAQEBAQEBAQEBAQ==","e164":"12025550199","profileGivenName":"Example"}}}`
		recycledHolder := `{"recipient":{"id":"9","contact":{"aci":"BAQEBBAQEBBAQEBBAQEBBA==","e164":"12025550101","profileGivenName":"New Holder"}}}`
		recycledChat := `{"chat":{"id":"10","recipientId":"9"}}`
		directAfterMove := `{"chatItem":{"chatId":"7","authorId":"2","dateSent":"1700000002000","incoming":{},"standardMessage":{"text":{"body":"Direct after move"}}}}`
		groupAfterMove := `{"chatItem":{"chatId":"8","authorId":"2","dateSent":"1700000002500","incoming":{},"standardMessage":{"text":{"body":"Group after move"}}}}`
		recycledMsg := `{"chatItem":{"chatId":"10","authorId":"9","dateSent":"1700000003000","incoming":{},"standardMessage":{"text":{"body":"Recycled number"}}}}`
		movedLines := []string{
			header, account, self, aliceNewPhone, recycledHolder, group, direct, groupChat, recycledChat,
			directBefore, groupBefore, directAfterACI, directAfterMove, groupAfterMove, recycledMsg,
		}
		writeLines(t, root, movedLines)
		s, err = Import(t.Context(), st, opts)
		require.NoError(err)
		assert.EqualValues(3, s.MessagesAdded)
		assert.EqualValues(3, s.MessagesExisting)
		assert.Equal(6, messageCount(t, st))

		// Replaying after the move remains idempotent without duplicating direct or group history.
		s, err = Import(t.Context(), st, opts)
		require.NoError(err)
		assert.Zero(s.MessagesAdded)
		assert.EqualValues(6, s.MessagesExisting)

		alicePID, _, err := st.ParticipantByIdentifierContext(t.Context(), signalandroid.ACIIdentifierType, "01010101-0101-0101-0101-010101010101")
		require.NoError(err)
		require.NotZero(alicePID)
		for _, ts := range []int64{1700000000000, 1700000000500, 1700000001000, 1700000002000, 1700000002500} {
			var senderID int64
			require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT sender_id FROM messages WHERE sent_at = ?"), time.UnixMilli(ts).UTC()).Scan(&senderID))
			assert.Equal(alicePID, senderID)
		}
		var recycledSender int64
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT sender_id FROM messages WHERE sent_at = ?"), time.UnixMilli(1700000003000).UTC()).Scan(&recycledSender))
		assert.NotEqual(alicePID, recycledSender)

		var convCount int
		require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM conversations").Scan(&convCount))
		assert.Equal(3, convCount)
	})

	t.Run("second account sharing an archived PNI keeps its own direct conversation", func(t *testing.T) {
		assert, require := assert.New(t), require.New(t)
		st := testutil.NewTestStore(t)
		root := t.TempDir()
		opts := options(t, root)

		pniOnly := `{"recipient":{"id":"2","contact":{"pni":"AwMDAwMDAwMDAwMDAwMDAw==","profileGivenName":"Alice"}}}`
		aliceMsg := `{"chatItem":{"chatId":"7","authorId":"2","dateSent":"1700000000000","incoming":{},"standardMessage":{"text":{"body":"Alice PNI"}}}}`
		writeLines(t, root, []string{header, account, self, pniOnly, direct, aliceMsg})
		s, err := Import(t.Context(), st, opts)
		require.NoError(err)
		assert.EqualValues(1, s.MessagesAdded)

		// Alice learns her ACI while keeping her archived PNI-keyed direct chat.
		aliceWithACI := `{"recipient":{"id":"2","contact":{"aci":"AQEBAQEBAQEBAQEBAQEBAQ==","pni":"AwMDAwMDAwMDAwMDAwMDAw==","profileGivenName":"Alice"}}}`
		writeLines(t, root, []string{header, account, self, aliceWithACI, direct, aliceMsg})
		s, err = Import(t.Context(), st, opts)
		require.NoError(err)
		assert.Zero(s.MessagesAdded)
		assert.EqualValues(1, s.MessagesExisting)

		// A second account (with another ACI) and a third contact (phone+PNI, no ACI)
		// sharing the same PNI must not mix into Alice's direct chat or overwrite her title.
		bob := `{"recipient":{"id":"9","contact":{"aci":"BAQEBBAQEBBAQEBBAQEBBA==","pni":"AwMDAwMDAwMDAwMDAwMDAw==","profileGivenName":"Bob"}}}`
		bobChat := `{"chat":{"id":"10","recipientId":"9"}}`
		bobMsg := `{"chatItem":{"chatId":"10","authorId":"9","dateSent":"1700000001000","incoming":{},"standardMessage":{"text":{"body":"Bob message"}}}}`
		carol := `{"recipient":{"id":"11","contact":{"pni":"AwMDAwMDAwMDAwMDAwMDAw==","e164":"12025550188","profileGivenName":"Carol"}}}`
		carolChat := `{"chat":{"id":"12","recipientId":"11"}}`
		carolMsg := `{"chatItem":{"chatId":"12","authorId":"11","dateSent":"1700000002000","incoming":{},"standardMessage":{"text":{"body":"Carol message"}}}}`
		writeLines(t, root, []string{header, account, self, aliceWithACI, bob, carol, direct, bobChat, carolChat, aliceMsg, bobMsg, carolMsg})
		s, err = Import(t.Context(), st, opts)
		require.NoError(err)
		assert.EqualValues(2, s.MessagesAdded)
		assert.EqualValues(1, s.MessagesExisting)

		var convCount int
		require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM conversations").Scan(&convCount))
		assert.Equal(3, convCount)

		var aliceTitle string
		var aliceConvCount int
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
			SELECT c.title, COUNT(m.id)
			FROM conversations c JOIN messages m ON m.conversation_id = c.id
			WHERE c.source_conversation_id = ?
			GROUP BY c.id, c.title`), "pni:03030303-0303-0303-0303-030303030303").Scan(&aliceTitle, &aliceConvCount))
		assert.Equal("Alice", aliceTitle)
		assert.Equal(1, aliceConvCount)
	})

	t.Run("replaying a Cold PNI+phone chat preserves the hidden chat without duplicating into a Full chat", func(t *testing.T) {
		assert, require := assert.New(t), require.New(t)
		st := testutil.NewTestStore(t)
		root := t.TempDir()
		opts := options(t, root)

		pniPhone := `{"recipient":{"id":"2","contact":{"pni":"AwMDAwMDAwMDAwMDAwMDAw==","e164":"12025550101","profileGivenName":"Alice"}}}`
		aliceMsg := `{"chatItem":{"chatId":"7","authorId":"2","dateSent":"1700000000000","incoming":{},"standardMessage":{"text":{"body":"Hidden chat message"}}}}`
		writeLines(t, root, []string{header, account, self, pniPhone, direct, aliceMsg})
		s, err := Import(t.Context(), st, opts)
		require.NoError(err)
		assert.EqualValues(1, s.MessagesAdded)

		source, err := st.GetSourceByIdentifier(t.Context(), testPhone)
		require.NoError(err)
		require.NotNil(source)
		const pniConvKey = "pni:03030303-0303-0303-0303-030303030303"
		require.NoError(st.SetConversationPolicyOverride(t.Context(), source.ID, pniConvKey, conversationpolicy.Cold))

		// Replaying the unchanged export must keep the single Cold conversation.
		s, err = Import(t.Context(), st, opts)
		require.NoError(err)
		assert.Zero(s.MessagesAdded)
		assert.EqualValues(1, s.MessagesExisting)
		assert.Equal(1, messageCount(t, st))

		// Later gaining an ACI while the chat is still Cold must also reuse the Cold chat.
		withACI := `{"recipient":{"id":"2","contact":{"aci":"AQEBAQEBAQEBAQEBAQEBAQ==","pni":"AwMDAwMDAwMDAwMDAwMDAw==","e164":"12025550101","profileGivenName":"Alice"}}}`
		writeLines(t, root, []string{header, account, self, withACI, direct, aliceMsg})
		s, err = Import(t.Context(), st, opts)
		require.NoError(err)
		assert.Zero(s.MessagesAdded)
		assert.EqualValues(1, s.MessagesExisting)
		assert.Equal(1, messageCount(t, st))

		var convCount int
		require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM conversations").Scan(&convCount))
		assert.Equal(1, convCount)
	})

	t.Run("two existing ACI contacts claiming an archived PNI-only chat stay separate regardless of message order", func(t *testing.T) {
		for _, reverse := range []bool{false, true} {
			name := "A_before_B"
			if reverse {
				name = "B_before_A"
			}
			t.Run(name, func(t *testing.T) {
				assert, require := assert.New(t), require.New(t)
				st := testutil.NewTestStore(t)
				root := t.TempDir()
				opts := options(t, root)

				pniOnly := `{"recipient":{"id":"2","contact":{"pni":"AwMDAwMDAwMDAwMDAwMDAw==","profileGivenName":"Original"}}}`
				origMsg := `{"chatItem":{"chatId":"7","authorId":"2","dateSent":"1700000000000","incoming":{},"standardMessage":{"text":{"body":"Original PNI"}}}}`
				writeLines(t, root, []string{header, account, self, pniOnly, direct, origMsg})
				s, err := Import(t.Context(), st, opts)
				require.NoError(err)
				assert.EqualValues(1, s.MessagesAdded)

				var origSender int64
				require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT sender_id FROM messages WHERE sent_at = ?"), time.UnixMilli(1700000000000).UTC()).Scan(&origSender))

				// Pre-existing independent ACI-only participants A and B (neither owns pni:...).
				pidA, err := st.EnsureParticipantByIdentifierContext(t.Context(), signalandroid.ACIIdentifierType, "01010101-0101-0101-0101-010101010101", "Account A")
				require.NoError(err)
				pidB, err := st.EnsureParticipantByIdentifierContext(t.Context(), signalandroid.ACIIdentifierType, "04040404-0404-0404-0404-040404040404", "Account B")
				require.NoError(err)

				contactA := `{"recipient":{"id":"9","contact":{"aci":"AQEBAQEBAQEBAQEBAQEBAQ==","pni":"AwMDAwMDAwMDAwMDAwMDAw==","profileGivenName":"Account A"}}}`
				contactB := `{"recipient":{"id":"11","contact":{"aci":"BAQEBAQEBAQEBAQEBAQEBA==","pni":"AwMDAwMDAwMDAwMDAwMDAw==","profileGivenName":"Account B"}}}`
				chatA := `{"chat":{"id":"10","recipientId":"9"}}`
				chatB := `{"chat":{"id":"12","recipientId":"11"}}`
				msgA := `{"chatItem":{"chatId":"10","authorId":"9","dateSent":"1700000001000","incoming":{},"standardMessage":{"text":{"body":"From A"}}}}`
				msgB := `{"chatItem":{"chatId":"12","authorId":"11","dateSent":"1700000002000","incoming":{},"standardMessage":{"text":{"body":"From B"}}}}`
				lines := []string{header, account, self, contactA, contactB, chatA, chatB, msgA, msgB}
				if reverse {
					lines = []string{header, account, self, contactA, contactB, chatA, chatB, msgB, msgA}
				}
				writeLines(t, root, lines)
				s, err = Import(t.Context(), st, opts)
				require.NoError(err)
				assert.EqualValues(2, s.MessagesAdded)

				var convCount int
				require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM conversations").Scan(&convCount))
				assert.Equal(3, convCount)

				// Original PNI participant and historical attribution must remain unchanged.
				var origSenderAfter int64
				require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT sender_id FROM messages WHERE sent_at = ?"), time.UnixMilli(1700000000000).UTC()).Scan(&origSenderAfter))
				assert.Equal(origSender, origSenderAfter)
				pniOwner, _, err := st.ParticipantByIdentifierContext(t.Context(), signalandroid.PNIIdentifierType, "03030303-0303-0303-0303-030303030303")
				require.NoError(err)
				assert.Equal(origSender, pniOwner)

				var senderA, senderB int64
				var convA, convB string
				require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
					SELECT m.sender_id, c.source_conversation_id FROM messages m
					JOIN conversations c ON c.id = m.conversation_id WHERE m.sent_at = ?`), time.UnixMilli(1700000001000).UTC()).Scan(&senderA, &convA))
				require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
					SELECT m.sender_id, c.source_conversation_id FROM messages m
					JOIN conversations c ON c.id = m.conversation_id WHERE m.sent_at = ?`), time.UnixMilli(1700000002000).UTC()).Scan(&senderB, &convB))
				assert.Equal(pidA, senderA)
				assert.Equal(pidB, senderB)
				assert.NotEqual(convA, convB)
				assert.Equal("aci:01010101-0101-0101-0101-010101010101", convA)
				assert.Equal("aci:04040404-0404-0404-0404-040404040404", convB)
			})
		}
	})

	t.Run("phone-only replay reuses archived ACI+phone and PNI+phone direct conversations", func(t *testing.T) {
		for _, tc := range []struct {
			name, initialPeer string
		}{
			{name: "ACI+phone", initialPeer: alice},
			{name: "PNI+phone", initialPeer: `{"recipient":{"id":"2","contact":{"pni":"AwMDAwMDAwMDAwMDAwMDAw==","e164":"12025550101","profileGivenName":"Example"}}}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				assert, require := assert.New(t), require.New(t)
				st := testutil.NewTestStore(t)
				root := t.TempDir()
				opts := options(t, root)

				directMsg := `{"chatItem":{"chatId":"7","authorId":"2","dateSent":"1700000000000","incoming":{},"standardMessage":{"text":{"body":"Direct initial"}}}}`
				groupMsg := `{"chatItem":{"chatId":"8","authorId":"2","dateSent":"1700000000500","incoming":{},"standardMessage":{"text":{"body":"Group initial"}}}}`
				writeLines(t, root, []string{header, account, self, tc.initialPeer, group, direct, groupChat, directMsg, groupMsg})
				s, err := Import(t.Context(), st, opts)
				require.NoError(err)
				assert.EqualValues(2, s.MessagesAdded)

				// Replaying overlapping history from a phone-only export must reuse the archived chat.
				phoneOnly := `{"recipient":{"id":"2","contact":{"e164":"12025550101","profileGivenName":"Example"}}}`
				writeLines(t, root, []string{header, account, self, phoneOnly, group, direct, groupChat, directMsg, groupMsg})
				s, err = Import(t.Context(), st, opts)
				require.NoError(err)
				assert.Zero(s.MessagesAdded)
				assert.EqualValues(2, s.MessagesExisting)
				assert.Equal(2, messageCount(t, st))

				var convCount int
				require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM conversations").Scan(&convCount))
				assert.Equal(2, convCount)
			})
		}
	})

	t.Run("first import checks conflicting PNI owner from another source and stays idempotent on replay", func(t *testing.T) {
		assert, require := assert.New(t), require.New(t)
		st := testutil.NewTestStore(t)
		root := t.TempDir()
		opts := options(t, root)

		// Pre-existing Android-backup participant owns this PNI under a different Signal ACI.
		otherPID, err := st.EnsureParticipantByIdentifierContext(t.Context(), signalandroid.ACIIdentifierType, "04040404-0404-0404-0404-040404040404", "Other Android Account")
		require.NoError(err)
		require.NoError(st.SetParticipantIdentifierContext(t.Context(), otherPID, signalandroid.PNIIdentifierType, "03030303-0303-0303-0303-030303030303"))

		pniPhone := `{"recipient":{"id":"2","contact":{"pni":"AwMDAwMDAwMDAwMDAwMDAw==","e164":"12025550101","profileGivenName":"Alice"}}}`
		msg := `{"chatItem":{"chatId":"7","authorId":"2","dateSent":"1700000000000","incoming":{},"standardMessage":{"text":{"body":"First import with conflicting PNI"}}}}`
		writeLines(t, root, []string{header, account, self, pniPhone, direct, msg})

		s, err := Import(t.Context(), st, opts)
		require.NoError(err)
		assert.EqualValues(1, s.MessagesAdded)

		// Unchanged replay must not switch conversation keys or duplicate the message.
		s, err = Import(t.Context(), st, opts)
		require.NoError(err)
		assert.Zero(s.MessagesAdded)
		assert.EqualValues(1, s.MessagesExisting)
		assert.Equal(1, messageCount(t, st))

		var convCount int
		var convKey string
		require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM conversations").Scan(&convCount))
		assert.Equal(1, convCount)
		require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT source_conversation_id FROM conversations").Scan(&convKey))
		assert.Equal("tel:+12025550101", convKey)
	})

	t.Run("first import separates two non-ACI contacts sharing a PNI into distinct phone chats", func(t *testing.T) {
		assert, require := assert.New(t), require.New(t)
		st := testutil.NewTestStore(t)
		root := t.TempDir()
		opts := options(t, root)

		c1 := `{"recipient":{"id":"2","contact":{"pni":"AwMDAwMDAwMDAwMDAwMDAw==","e164":"12025550101","profileGivenName":"Contact One"}}}`
		c2 := `{"recipient":{"id":"9","contact":{"pni":"AwMDAwMDAwMDAwMDAwMDAw==","e164":"12025550202","profileGivenName":"Contact Two"}}}`
		chat2 := `{"chat":{"id":"10","recipientId":"9"}}`
		m1 := `{"chatItem":{"chatId":"7","authorId":"2","dateSent":"1700000000000","incoming":{},"standardMessage":{"text":{"body":"From one"}}}}`
		m2 := `{"chatItem":{"chatId":"10","authorId":"9","dateSent":"1700000001000","incoming":{},"standardMessage":{"text":{"body":"From two"}}}}`
		writeLines(t, root, []string{header, account, self, c1, c2, direct, chat2, m1, m2})

		s, err := Import(t.Context(), st, opts)
		require.NoError(err)
		assert.EqualValues(2, s.MessagesAdded)

		var convCount int
		require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM conversations").Scan(&convCount))
		assert.Equal(2, convCount)

		var s1, s2 int64
		var k1, k2 string
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
			SELECT m.sender_id, c.source_conversation_id FROM messages m
			JOIN conversations c ON c.id = m.conversation_id WHERE m.sent_at = ?`), time.UnixMilli(1700000000000).UTC()).Scan(&s1, &k1))
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
			SELECT m.sender_id, c.source_conversation_id FROM messages m
			JOIN conversations c ON c.id = m.conversation_id WHERE m.sent_at = ?`), time.UnixMilli(1700000001000).UTC()).Scan(&s2, &k2))
		assert.NotEqual(s1, s2)
		assert.Equal("tel:+12025550101", k1)
		assert.Equal("tel:+12025550202", k2)
	})

	t.Run("competing PNI claims in a group report ambiguous_message instead of swallowing a second author", func(t *testing.T) {
		assert, require := assert.New(t), require.New(t)
		st := testutil.NewTestStore(t)
		root := t.TempDir()
		opts := options(t, root)

		pniOnly := `{"recipient":{"id":"2","contact":{"pni":"AwMDAwMDAwMDAwMDAwMDAw==","profileGivenName":"Original"}}}`
		origGroup := `{"chatItem":{"chatId":"8","authorId":"2","dateSent":"1700000000000","incoming":{},"standardMessage":{"text":{"body":"Same text"}}}}`
		writeLines(t, root, []string{header, account, self, pniOnly, group, groupChat, origGroup})
		s, err := Import(t.Context(), st, opts)
		require.NoError(err)
		assert.EqualValues(1, s.MessagesAdded)

		contactA := `{"recipient":{"id":"9","contact":{"aci":"AQEBAQEBAQEBAQEBAQEBAQ==","pni":"AwMDAwMDAwMDAwMDAwMDAw==","profileGivenName":"Account A"}}}`
		contactB := `{"recipient":{"id":"11","contact":{"aci":"BAQEBAQEBAQEBAQEBAQEBA==","pni":"AwMDAwMDAwMDAwMDAwMDAw==","profileGivenName":"Account B"}}}`
		msgA := `{"chatItem":{"chatId":"8","authorId":"9","dateSent":"1700000000000","incoming":{},"standardMessage":{"text":{"body":"Same text"}}}}`
		msgB := `{"chatItem":{"chatId":"8","authorId":"11","dateSent":"1700000000000","incoming":{},"standardMessage":{"text":{"body":"Same text"}}}}`
		writeLines(t, root, []string{header, account, self, contactA, contactB, group, groupChat, msgA, msgB})
		s, err = Import(t.Context(), st, opts)
		require.NoError(err)
		assert.Zero(s.MessagesAdded)
		assert.Zero(s.MessagesExisting)
		assert.Equal(int64(2), s.Skipped["ambiguous_message"])
	})

	t.Run("PNI-only replay reuses archived ACI+PNI direct conversation and group history", func(t *testing.T) {
		assert, require := assert.New(t), require.New(t)
		st := testutil.NewTestStore(t)
		root := t.TempDir()
		opts := options(t, root)

		aciPNI := `{"recipient":{"id":"2","contact":{"aci":"AQEBAQEBAQEBAQEBAQEBAQ==","pni":"AwMDAwMDAwMDAwMDAwMDAw==","profileGivenName":"Alice"}}}`
		directMsg := `{"chatItem":{"chatId":"7","authorId":"2","dateSent":"1700000000000","incoming":{},"standardMessage":{"text":{"body":"Direct ACI+PNI"}}}}`
		groupMsg := `{"chatItem":{"chatId":"8","authorId":"2","dateSent":"1700000000500","incoming":{},"standardMessage":{"text":{"body":"Group ACI+PNI"}}}}`
		writeLines(t, root, []string{header, account, self, aciPNI, group, direct, groupChat, directMsg, groupMsg})
		s, err := Import(t.Context(), st, opts)
		require.NoError(err)
		assert.EqualValues(2, s.MessagesAdded)

		pniOnly := `{"recipient":{"id":"2","contact":{"pni":"AwMDAwMDAwMDAwMDAwMDAw==","profileGivenName":"Alice"}}}`
		writeLines(t, root, []string{header, account, self, pniOnly, group, direct, groupChat, directMsg, groupMsg})
		s, err = Import(t.Context(), st, opts)
		require.NoError(err)
		assert.Zero(s.MessagesAdded)
		assert.EqualValues(2, s.MessagesExisting)
		assert.Equal(2, messageCount(t, st))

		var convCount int
		require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM conversations").Scan(&convCount))
		assert.Equal(2, convCount)
	})

	t.Run("phone-only replay for recycled number holder reuses holder's chat instead of former owner's tel chat", func(t *testing.T) {
		assert, require := assert.New(t), require.New(t)
		st := testutil.NewTestStore(t)
		root := t.TempDir()
		opts := options(t, root)

		// Alice starts phone-only on N, learns ACI, then moves to M while Bob acquires N.
		alicePhoneOnly := `{"recipient":{"id":"2","contact":{"e164":"12025550101","profileGivenName":"Alice"}}}`
		aliceMsg := `{"chatItem":{"chatId":"7","authorId":"2","dateSent":"1700000000000","incoming":{},"standardMessage":{"text":{"body":"Alice on N"}}}}`
		writeLines(t, root, []string{header, account, self, alicePhoneOnly, direct, aliceMsg})
		_, err := Import(t.Context(), st, opts)
		require.NoError(err)

		writeLines(t, root, []string{header, account, self, alice, direct, aliceMsg})
		_, err = Import(t.Context(), st, opts)
		require.NoError(err)

		aliceMoved := `{"recipient":{"id":"2","contact":{"aci":"AQEBAQEBAQEBAQEBAQEBAQ==","e164":"12025550199","profileGivenName":"Alice"}}}`
		bobOnN := `{"recipient":{"id":"9","contact":{"aci":"BAQEBAQEBAQEBAQEBAQEBA==","e164":"12025550101","profileGivenName":"Bob"}}}`
		bobChat := `{"chat":{"id":"10","recipientId":"9"}}`
		bobMsg := `{"chatItem":{"chatId":"10","authorId":"9","dateSent":"1700000001000","incoming":{},"standardMessage":{"text":{"body":"Bob on N"}}}}`
		writeLines(t, root, []string{header, account, self, aliceMoved, bobOnN, direct, bobChat, aliceMsg, bobMsg})
		s, err := Import(t.Context(), st, opts)
		require.NoError(err)
		assert.EqualValues(1, s.MessagesAdded)

		// Phone-only replay for Bob on N must match Bob's archived ACI chat, not Alice's tel:N chat.
		bobPhoneOnly := `{"recipient":{"id":"9","contact":{"e164":"12025550101","profileGivenName":"Bob"}}}`
		writeLines(t, root, []string{header, account, self, bobPhoneOnly, bobChat, bobMsg})
		s, err = Import(t.Context(), st, opts)
		require.NoError(err)
		assert.Zero(s.MessagesAdded)
		assert.EqualValues(1, s.MessagesExisting)
		assert.Equal(2, messageCount(t, st))

		var convCount int
		require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM conversations").Scan(&convCount))
		assert.Equal(2, convCount)
	})

	t.Run("phone-only contact on former number does not inherit moved ACI contact's conversation in same export", func(t *testing.T) {
		assert, require := assert.New(t), require.New(t)
		st := testutil.NewTestStore(t)
		root := t.TempDir()
		opts := options(t, root)

		aliceMsg := `{"chatItem":{"chatId":"7","authorId":"2","dateSent":"1700000000000","incoming":{},"standardMessage":{"text":{"body":"Alice on N"}}}}`
		writeLines(t, root, []string{header, account, self, alice, direct, aliceMsg})
		s, err := Import(t.Context(), st, opts)
		require.NoError(err)
		assert.EqualValues(1, s.MessagesAdded)

		// In the next export, Alice moved to M (keeping ACI A) while a phone-only Bob now holds N.
		aliceMoved := `{"recipient":{"id":"2","contact":{"aci":"AQEBAQEBAQEBAQEBAQEBAQ==","e164":"12025550199","profileGivenName":"Alice"}}}`
		aliceMsg2 := `{"chatItem":{"chatId":"7","authorId":"2","dateSent":"1700000001000","incoming":{},"standardMessage":{"text":{"body":"Alice on M"}}}}`
		bobPhoneOnly := `{"recipient":{"id":"9","contact":{"e164":"12025550101","profileGivenName":"Bob"}}}`
		bobChat := `{"chat":{"id":"10","recipientId":"9"}}`
		bobMsg := `{"chatItem":{"chatId":"10","authorId":"9","dateSent":"1700000002000","incoming":{},"standardMessage":{"text":{"body":"Bob on N"}}}}`
		writeLines(t, root, []string{header, account, self, aliceMoved, bobPhoneOnly, direct, bobChat, aliceMsg, aliceMsg2, bobMsg})
		s, err = Import(t.Context(), st, opts)
		require.NoError(err)
		assert.EqualValues(1, s.MessagesAdded)
		assert.EqualValues(1, s.MessagesExisting)
		assert.Equal(int64(1), s.Skipped["ambiguous_message"])
		assert.Equal(2, messageCount(t, st))
	})

	t.Run("recycled number holder with new ACI does not match former owner's tel group message", func(t *testing.T) {
		assert, require := assert.New(t), require.New(t)
		st := testutil.NewTestStore(t)
		root := t.TempDir()
		opts := options(t, root)

		// Alice starts phone-only on N in a group, learns ACI A, then moves to M while Bob (ACI B) acquires N.
		alicePhoneOnly := `{"recipient":{"id":"2","contact":{"e164":"12025550101","profileGivenName":"Alice"}}}`
		aliceGroupMsg := `{"chatItem":{"chatId":"8","authorId":"2","dateSent":"1700000000000","incoming":{},"standardMessage":{"text":{"body":"Shared text"}}}}`
		writeLines(t, root, []string{header, account, self, alicePhoneOnly, group, groupChat, aliceGroupMsg})
		_, err := Import(t.Context(), st, opts)
		require.NoError(err)

		writeLines(t, root, []string{header, account, self, alice, group, groupChat, aliceGroupMsg})
		_, err = Import(t.Context(), st, opts)
		require.NoError(err)

		aliceMoved := `{"recipient":{"id":"2","contact":{"aci":"AQEBAQEBAQEBAQEBAQEBAQ==","e164":"12025550199","profileGivenName":"Alice"}}}`
		bobOnN := `{"recipient":{"id":"9","contact":{"aci":"BAQEBAQEBAQEBAQEBAQEBA==","e164":"12025550101","profileGivenName":"Bob"}}}`
		bobInit := `{"chatItem":{"chatId":"8","authorId":"9","dateSent":"1700000001000","incoming":{},"standardMessage":{"text":{"body":"Bob init"}}}}`
		writeLines(t, root, []string{header, account, self, aliceMoved, bobOnN, group, groupChat, aliceGroupMsg, bobInit})
		s, err := Import(t.Context(), st, opts)
		require.NoError(err)
		assert.EqualValues(1, s.MessagesAdded)

		// Now Bob has phone_number = N (curPID = Bob) while Alice retains historical signal:N.
		// A group message from Bob at Alice's timestamp with matching text must NOT consume Alice's tel:N row.
		bobSameTS := `{"chatItem":{"chatId":"8","authorId":"9","dateSent":"1700000000000","incoming":{},"standardMessage":{"text":{"body":"Shared text"}}}}`
		writeLines(t, root, []string{header, account, self, aliceMoved, bobOnN, group, groupChat, aliceGroupMsg, bobInit, bobSameTS})
		s, err = Import(t.Context(), st, opts)
		require.NoError(err)
		assert.EqualValues(1, s.MessagesAdded)
		assert.EqualValues(2, s.MessagesExisting)
		assert.Equal(3, messageCount(t, st))

		// A phone-only replay for Bob in the group must resolve to Bob's ACI key
		// instead of keeping tel:N and colliding with Alice's archived tel:N row.
		bobPhoneOnly := `{"recipient":{"id":"9","contact":{"e164":"12025550101","profileGivenName":"Bob"}}}`
		writeLines(t, root, []string{header, account, self, bobPhoneOnly, group, groupChat, bobInit, bobSameTS})
		s, err = Import(t.Context(), st, opts)
		require.NoError(err)
		assert.Zero(s.MessagesAdded)
		assert.EqualValues(2, s.MessagesExisting)
		assert.Equal(3, messageCount(t, st))
	})

	t.Run("contact with recycled phone, unseen PNI, and no ACI stays separate from moved ACI owner", func(t *testing.T) {
		assert, require := assert.New(t), require.New(t)
		st := testutil.NewTestStore(t)
		root := t.TempDir()
		opts := options(t, root)

		aliceMsg := `{"chatItem":{"chatId":"7","authorId":"2","dateSent":"1700000000000","incoming":{},"standardMessage":{"text":{"body":"Alice on N"}}}}`
		writeLines(t, root, []string{header, account, self, alice, direct, aliceMsg})
		_, err := Import(t.Context(), st, opts)
		require.NoError(err)

		// Next export: Alice moved to M (keeping ACI A), while Bob has recycled phone N + unseen PNI B (no ACI).
		// Run Bob's message BEFORE Alice's so P_Alice still holds phone_number = N when Bob resolves.
		aliceMoved := `{"recipient":{"id":"2","contact":{"aci":"AQEBAQEBAQEBAQEBAQEBAQ==","e164":"12025550199","profileGivenName":"Alice"}}}`
		aliceMsg2 := `{"chatItem":{"chatId":"7","authorId":"2","dateSent":"1700000002000","incoming":{},"standardMessage":{"text":{"body":"Alice on M"}}}}`
		bobPNIPhone := `{"recipient":{"id":"9","contact":{"pni":"AwMDAwMDAwMDAwMDAwMDAw==","e164":"12025550101","profileGivenName":"Bob"}}}`
		bobChat := `{"chat":{"id":"10","recipientId":"9"}}`
		bobMsg := `{"chatItem":{"chatId":"10","authorId":"9","dateSent":"1700000001000","incoming":{},"standardMessage":{"text":{"body":"Bob on N"}}}}`
		writeLines(t, root, []string{header, account, self, aliceMoved, bobPNIPhone, direct, bobChat, bobMsg, aliceMsg, aliceMsg2})
		s, err := Import(t.Context(), st, opts)
		require.NoError(err)
		assert.EqualValues(2, s.MessagesAdded)
		assert.EqualValues(1, s.MessagesExisting)

		alicePID, _, err := st.ParticipantByIdentifierContext(t.Context(), signalandroid.ACIIdentifierType, "01010101-0101-0101-0101-010101010101")
		require.NoError(err)
		bobPNIPID, _, err := st.ParticipantByIdentifierContext(t.Context(), signalandroid.PNIIdentifierType, "03030303-0303-0303-0303-030303030303")
		require.NoError(err)
		assert.NotZero(alicePID)
		assert.NotZero(bobPNIPID)
		assert.NotEqual(alicePID, bobPNIPID)

		var bobSender int64
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT sender_id FROM messages WHERE sent_at = ?"), time.UnixMilli(1700000001000).UTC()).Scan(&bobSender))
		assert.Equal(bobPNIPID, bobSender)
	})

	t.Run("two distinct ACI contacts claiming an archived phone-only group participant report ambiguous_message", func(t *testing.T) {
		assert, require := assert.New(t), require.New(t)
		st := testutil.NewTestStore(t)
		root := t.TempDir()
		opts := options(t, root)

		phoneOnly := `{"recipient":{"id":"2","contact":{"e164":"12025550101","profileGivenName":"Original"}}}`
		origGroup := `{"chatItem":{"chatId":"8","authorId":"2","dateSent":"1700000000000","incoming":{},"standardMessage":{"text":{"body":"Same text"}}}}`
		writeLines(t, root, []string{header, account, self, phoneOnly, group, groupChat, origGroup})
		s, err := Import(t.Context(), st, opts)
		require.NoError(err)
		assert.EqualValues(1, s.MessagesAdded)

		contactA := `{"recipient":{"id":"9","contact":{"aci":"AQEBAQEBAQEBAQEBAQEBAQ==","e164":"12025550101","profileGivenName":"Account A"}}}`
		contactB := `{"recipient":{"id":"11","contact":{"aci":"BAQEBAQEBAQEBAQEBAQEBA==","e164":"12025550101","profileGivenName":"Account B"}}}`
		msgA := `{"chatItem":{"chatId":"8","authorId":"9","dateSent":"1700000000000","incoming":{},"standardMessage":{"text":{"body":"Same text"}}}}`
		msgB := `{"chatItem":{"chatId":"8","authorId":"11","dateSent":"1700000000000","incoming":{},"standardMessage":{"text":{"body":"Same text"}}}}`
		writeLines(t, root, []string{header, account, self, contactA, contactB, group, groupChat, msgA, msgB})
		s, err = Import(t.Context(), st, opts)
		require.NoError(err)
		assert.Zero(s.MessagesAdded)
		assert.Zero(s.MessagesExisting)
		assert.Equal(int64(2), s.Skipped["ambiguous_message"])

		// Even though both competing accounts' messages were skipped, the phone
		// conflict must be remembered so a later phone-only import does not
		// misattribute new messages to Original.
		newPhoneMsg := `{"chatItem":{"chatId":"8","authorId":"2","dateSent":"1700000001000","incoming":{},"standardMessage":{"text":{"body":"Later phone-only"}}}}`
		writeLines(t, root, []string{header, account, self, phoneOnly, group, groupChat, origGroup, newPhoneMsg})
		s, err = Import(t.Context(), st, opts)
		require.NoError(err)
		assert.Zero(s.MessagesAdded)
		assert.Zero(s.MessagesExisting)
		assert.Equal(int64(2), s.Skipped["ambiguous_message"])
		assert.Equal(1, messageCount(t, st))

		// Later single-account imports with ACI stay separate from Original and
		// from each other rather than hijacking the ambiguous phone-only contact.
		origPID, err := st.ParticipantByPhoneContext(t.Context(), "+12025550101")
		require.NoError(err)
		msgANew := `{"chatItem":{"chatId":"8","authorId":"9","dateSent":"1700000002000","incoming":{},"standardMessage":{"text":{"body":"Account A new"}}}}`
		writeLines(t, root, []string{header, account, self, contactA, group, groupChat, msgANew})
		s, err = Import(t.Context(), st, opts)
		require.NoError(err)
		assert.EqualValues(1, s.MessagesAdded)
		assert.Empty(s.Skipped)
		pidA, _, err := st.ParticipantByIdentifierContext(t.Context(), signalandroid.ACIIdentifierType, "01010101-0101-0101-0101-010101010101")
		require.NoError(err)
		require.NotZero(pidA)
		assert.NotEqual(origPID, pidA)

		msgBNew := `{"chatItem":{"chatId":"8","authorId":"11","dateSent":"1700000003000","incoming":{},"standardMessage":{"text":{"body":"Account B new"}}}}`
		writeLines(t, root, []string{header, account, self, contactB, group, groupChat, msgBNew})
		s, err = Import(t.Context(), st, opts)
		require.NoError(err)
		assert.EqualValues(1, s.MessagesAdded)
		assert.Empty(s.Skipped)
		pidB, _, err := st.ParticipantByIdentifierContext(t.Context(), signalandroid.ACIIdentifierType, "04040404-0404-0404-0404-040404040404")
		require.NoError(err)
		require.NotZero(pidB)
		assert.NotEqual(origPID, pidB)
		assert.NotEqual(pidA, pidB)
	})

	t.Run("nonoverlapping phone-only and PNI-only direct chats deduplicate across both chats when later linked", func(t *testing.T) {
		assert, require := assert.New(t), require.New(t)
		st := testutil.NewTestStore(t)
		root := t.TempDir()
		opts := options(t, root)

		phoneOnly := `{"recipient":{"id":"2","contact":{"e164":"12025550101","profileGivenName":"Alice"}}}`
		pniOnly := `{"recipient":{"id":"2","contact":{"pni":"AgICAgICAgICAgICAgICAg==","profileGivenName":"Alice"}}}`
		linked := `{"recipient":{"id":"2","contact":{"pni":"AgICAgICAgICAgICAgICAg==","e164":"12025550101","profileGivenName":"Alice"}}}`

		phoneIn := `{"chatItem":{"chatId":"7","authorId":"2","dateSent":"1700000000000","incoming":{},"standardMessage":{"text":{"body":"Phone incoming"}}}}`
		phoneOut := `{"chatItem":{"chatId":"7","authorId":"1","dateSent":"1700000001000","outgoing":{},"standardMessage":{"text":{"body":"Phone outgoing"}}}}`
		pniIn := `{"chatItem":{"chatId":"7","authorId":"2","dateSent":"1700000002000","incoming":{},"standardMessage":{"text":{"body":"PNI incoming"}}}}`
		pniOut := `{"chatItem":{"chatId":"7","authorId":"1","dateSent":"1700000003000","outgoing":{},"standardMessage":{"text":{"body":"PNI outgoing"}}}}`
		afterLink := `{"chatItem":{"chatId":"7","authorId":"2","dateSent":"1700000004000","incoming":{},"standardMessage":{"text":{"body":"After link"}}}}`

		writeLines(t, root, []string{header, account, self, phoneOnly, direct, phoneIn, phoneOut})
		s, err := Import(t.Context(), st, opts)
		require.NoError(err)
		assert.EqualValues(2, s.MessagesAdded)

		writeLines(t, root, []string{header, account, self, pniOnly, direct, pniIn, pniOut})
		s, err = Import(t.Context(), st, opts)
		require.NoError(err)
		assert.EqualValues(2, s.MessagesAdded)

		// Later export linking both identifiers must match history in both
		// archived direct chats without duplicating any message.
		writeLines(t, root, []string{header, account, self, linked, direct, phoneIn, phoneOut, pniIn, pniOut, afterLink})
		s, err = Import(t.Context(), st, opts)
		require.NoError(err)
		assert.EqualValues(4, s.MessagesExisting)
		assert.EqualValues(1, s.MessagesAdded)
		assert.Zero(s.MessagesChanged)
		assert.Empty(s.Skipped)

		var total int
		require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM messages").Scan(&total))
		assert.Equal(5, total)

		var phoneConvKey, pniConvKey string
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT c.source_conversation_id FROM messages m JOIN conversations c ON c.id = m.conversation_id WHERE m.sent_at = ?"), time.UnixMilli(1700000000000).UTC()).Scan(&phoneConvKey))
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT c.source_conversation_id FROM messages m JOIN conversations c ON c.id = m.conversation_id WHERE m.sent_at = ?"), time.UnixMilli(1700000002000).UTC()).Scan(&pniConvKey))
		assert.Equal("tel:+12025550101", phoneConvKey)
		assert.Equal("pni:02020202-0202-0202-0202-020202020202", pniConvKey)

		// Participants merged into one identity owning both identifiers.
		phonePID, err := st.ParticipantByPhoneContext(t.Context(), "+12025550101")
		require.NoError(err)
		pniPID, _, err := st.ParticipantByIdentifierContext(t.Context(), signalandroid.PNIIdentifierType, "02020202-0202-0202-0202-020202020202")
		require.NoError(err)
		assert.Equal(phonePID, pniPID)

		// Replaying after the participant merge stays idempotent.
		s, err = Import(t.Context(), st, opts)
		require.NoError(err)
		assert.EqualValues(5, s.MessagesExisting)
		assert.Zero(s.MessagesAdded)
		assert.Empty(s.Skipped)
	})

	t.Run("colliding timestamps across linked phone-only and PNI-only direct chats report ambiguous_message", func(t *testing.T) {
		assert, require := assert.New(t), require.New(t)
		st := testutil.NewTestStore(t)
		root := t.TempDir()
		opts := options(t, root)

		phoneOnly := `{"recipient":{"id":"2","contact":{"e164":"12025550101","profileGivenName":"Alice"}}}`
		pniOnly := `{"recipient":{"id":"2","contact":{"pni":"AgICAgICAgICAgICAgICAg==","profileGivenName":"Alice"}}}`
		linked := `{"recipient":{"id":"2","contact":{"pni":"AgICAgICAgICAgICAgICAg==","e164":"12025550101","profileGivenName":"Alice"}}}`

		msgPhone := `{"chatItem":{"chatId":"7","authorId":"2","dateSent":"1700000000000","incoming":{},"standardMessage":{"text":{"body":"From phone"}}}}`
		msgPNI := `{"chatItem":{"chatId":"7","authorId":"2","dateSent":"1700000000000","incoming":{},"standardMessage":{"text":{"body":"From PNI"}}}}`

		writeLines(t, root, []string{header, account, self, phoneOnly, direct, msgPhone})
		s, err := Import(t.Context(), st, opts)
		require.NoError(err)
		assert.EqualValues(1, s.MessagesAdded)

		writeLines(t, root, []string{header, account, self, pniOnly, direct, msgPNI})
		s, err = Import(t.Context(), st, opts)
		require.NoError(err)
		assert.EqualValues(1, s.MessagesAdded)

		writeLines(t, root, []string{header, account, self, linked, direct, msgPhone, msgPNI})
		s, err = Import(t.Context(), st, opts)
		require.NoError(err)
		assert.Zero(s.MessagesAdded)
		assert.Zero(s.MessagesExisting)
		assert.Equal(int64(2), s.Skipped["ambiguous_message"])
	})

	t.Run("conflicting accounts sharing an unchanged phone stay separate across phone-only and PNI-proven replays", func(t *testing.T) {
		assert, require := assert.New(t), require.New(t)
		st := testutil.NewTestStore(t)
		root := t.TempDir()
		opts := options(t, root)

		accountA := `{"recipient":{"id":"2","contact":{"aci":"AQEBAQEBAQEBAQEBAQEBAQ==","pni":"AgICAgICAgICAgICAgICAg==","e164":"12025550101","profileGivenName":"Account A"}}}`
		accountB := `{"recipient":{"id":"9","contact":{"aci":"BAQEBAQEBAQEBAQEBAQEBA==","pni":"AwMDAwMDAwMDAwMDAwMDAw==","e164":"12025550101","profileGivenName":"Account B"}}}`
		chatB := `{"chat":{"id":"10","recipientId":"9"}}`
		msgA := `{"chatItem":{"chatId":"7","authorId":"2","dateSent":"1700000000000","incoming":{},"standardMessage":{"text":{"body":"Message from A"}}}}`
		msgB1 := `{"chatItem":{"chatId":"10","authorId":"9","dateSent":"1700000001000","incoming":{},"standardMessage":{"text":{"body":"Message from B"}}}}`
		msgB2 := `{"chatItem":{"chatId":"10","authorId":"9","dateSent":"1700000002000","incoming":{},"standardMessage":{"text":{"body":"New message from B"}}}}`

		// Import 1: Account A owns +12025550101.
		writeLines(t, root, []string{header, account, self, accountA, direct, msgA})
		s, err := Import(t.Context(), st, opts)
		require.NoError(err)
		assert.EqualValues(1, s.MessagesAdded)

		// Import 2: Account B arrives with the same unchanged phone number;
		// both accounts stay separate and the conflict is remembered.
		writeLines(t, root, []string{header, account, self, accountB, chatB, msgB1})
		s, err = Import(t.Context(), st, opts)
		require.NoError(err)
		assert.EqualValues(1, s.MessagesAdded)

		pidA, _, err := st.ParticipantByIdentifierContext(t.Context(), signalandroid.ACIIdentifierType, "01010101-0101-0101-0101-010101010101")
		require.NoError(err)
		pidB, _, err := st.ParticipantByIdentifierContext(t.Context(), signalandroid.ACIIdentifierType, "04040404-0404-0404-0404-040404040404")
		require.NoError(err)
		require.NotZero(pidA)
		require.NotZero(pidB)
		assert.NotEqual(pidA, pidB)

		// Import 3: Replaying B by phone alone (without ACI or PNI) cannot prove
		// ownership and must report ambiguous_message instead of duplicating B
		// under A or attributing B's new message to A.
		phoneOnlyB := `{"recipient":{"id":"9","contact":{"e164":"12025550101","profileGivenName":"Account B"}}}`
		writeLines(t, root, []string{header, account, self, phoneOnlyB, chatB, msgB1, msgB2})
		s, err = Import(t.Context(), st, opts)
		require.NoError(err)
		assert.Zero(s.MessagesAdded)
		assert.Zero(s.MessagesExisting)
		assert.Equal(int64(2), s.Skipped["ambiguous_message"])
		assert.Equal(2, messageCount(t, st))

		// Replaying B with its proven PNI + conflicted phone reuses B's chat and
		// participant without touching A.
		pniPhoneB := `{"recipient":{"id":"9","contact":{"pni":"AwMDAwMDAwMDAwMDAwMDAw==","e164":"12025550101","profileGivenName":"Account B"}}}`
		writeLines(t, root, []string{header, account, self, pniPhoneB, chatB, msgB1, msgB2})
		s, err = Import(t.Context(), st, opts)
		require.NoError(err)
		assert.EqualValues(1, s.MessagesExisting)
		assert.EqualValues(1, s.MessagesAdded)
		assert.Empty(s.Skipped)
		assert.Equal(3, messageCount(t, st))

		var senderB2 int64
		var convB2 string
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT m.sender_id, c.source_conversation_id FROM messages m JOIN conversations c ON c.id = m.conversation_id WHERE m.sent_at = ?"), time.UnixMilli(1700000002000).UTC()).Scan(&senderB2, &convB2))
		assert.Equal(pidB, senderB2)
		assert.Equal("aci:04040404-0404-0404-0404-040404040404", convB2)

		// Replaying A with its ACI + phone still matches A's chat cleanly.
		writeLines(t, root, []string{header, account, self, accountA, direct, msgA})
		s, err = Import(t.Context(), st, opts)
		require.NoError(err)
		assert.EqualValues(1, s.MessagesExisting)
		assert.Zero(s.MessagesAdded)
		assert.Empty(s.Skipped)
	})

	t.Run("conflicting account with only skipped sticker messages records phone conflict before later phone-only import", func(t *testing.T) {
		assert, require := assert.New(t), require.New(t)
		st := testutil.NewTestStore(t)
		root := t.TempDir()
		opts := options(t, root)

		accountA := `{"recipient":{"id":"2","contact":{"aci":"AQEBAQEBAQEBAQEBAQEBAQ==","e164":"12025550101","profileGivenName":"Account A"}}}`
		accountB := `{"recipient":{"id":"9","contact":{"aci":"BAQEBAQEBAQEBAQEBAQEBA==","e164":"12025550101","profileGivenName":"Account B"}}}`
		chatB := `{"chat":{"id":"10","recipientId":"9"}}`
		msgA := `{"chatItem":{"chatId":"7","authorId":"2","dateSent":"1700000000000","incoming":{},"standardMessage":{"text":{"body":"Message from A"}}}}`
		stickerB := `{"chatItem":{"chatId":"10","authorId":"9","dateSent":"1700000001000","incoming":{},"stickerMessage":{}}}`
		msgBPhoneOnly := `{"chatItem":{"chatId":"10","authorId":"9","dateSent":"1700000002000","incoming":{},"standardMessage":{"text":{"body":"Later phone-only B"}}}}`

		// Import 1: Archive A on +12025550101.
		writeLines(t, root, []string{header, account, self, accountA, direct, msgA})
		s, err := Import(t.Context(), st, opts)
		require.NoError(err)
		assert.EqualValues(1, s.MessagesAdded)

		// Import 2: Import B with a different ACI, the same phone, and only a
		// skipped stickerMessage.
		writeLines(t, root, []string{header, account, self, accountB, chatB, stickerB})
		s, err = Import(t.Context(), st, opts)
		require.NoError(err)
		assert.Zero(s.MessagesAdded)
		assert.Equal(int64(1), s.Skipped["stickerMessage"])

		// Import 3: Later phone-only import for B must report ambiguous_message
		// rather than filing B's message under A's contact and direct chat.
		phoneOnlyB := `{"recipient":{"id":"9","contact":{"e164":"12025550101","profileGivenName":"Account B"}}}`
		writeLines(t, root, []string{header, account, self, phoneOnlyB, chatB, msgBPhoneOnly})
		s, err = Import(t.Context(), st, opts)
		require.NoError(err)
		assert.Zero(s.MessagesAdded)
		assert.Zero(s.MessagesExisting)
		assert.Equal(int64(1), s.Skipped["ambiguous_message"])
		assert.Equal(1, messageCount(t, st))

		// Replaying A with its ACI + phone still matches A cleanly.
		writeLines(t, root, []string{header, account, self, accountA, direct, msgA})
		s, err = Import(t.Context(), st, opts)
		require.NoError(err)
		assert.EqualValues(1, s.MessagesExisting)
		assert.Zero(s.MessagesAdded)
		assert.Empty(s.Skipped)
	})

	t.Run("phone-only contact sharing archived owner's number with sticker-only conflicting account is rejected in same export", func(t *testing.T) {
		assert, require := assert.New(t), require.New(t)
		st := testutil.NewTestStore(t)
		root := t.TempDir()
		opts := options(t, root)

		accountA := `{"recipient":{"id":"2","contact":{"aci":"AQEBAQEBAQEBAQEBAQEBAQ==","e164":"12025550101","profileGivenName":"Account A"}}}`
		phoneOnlyC := `{"recipient":{"id":"3","contact":{"e164":"12025550101","profileGivenName":"Phone Only"}}}`
		chatC := `{"chat":{"id":"11","recipientId":"3"}}`
		accountB := `{"recipient":{"id":"9","contact":{"aci":"BAQEBAQEBAQEBAQEBAQEBA==","e164":"12025550101","profileGivenName":"Account B"}}}`
		chatB := `{"chat":{"id":"10","recipientId":"9"}}`
		msgA := `{"chatItem":{"chatId":"7","authorId":"2","dateSent":"1700000000000","incoming":{},"standardMessage":{"text":{"body":"Message from A"}}}}`
		msgC := `{"chatItem":{"chatId":"11","authorId":"3","dateSent":"1700000001000","incoming":{},"standardMessage":{"text":{"body":"Phone-only C"}}}}`
		stickerB := `{"chatItem":{"chatId":"10","authorId":"9","dateSent":"1700000002000","incoming":{},"stickerMessage":{}}}`

		// Import 1: Archive owner A on +12025550101.
		writeLines(t, root, []string{header, account, self, accountA, direct, msgA})
		s, err := Import(t.Context(), st, opts)
		require.NoError(err)
		assert.EqualValues(1, s.MessagesAdded)

		// Import 2: A is absent; phone-only C has a standard message while
		// conflicting account B appears (even after C's message) with only a
		// skipped sticker. C must be rejected as ambiguous_message, not filed
		// under A.
		writeLines(t, root, []string{header, account, self, phoneOnlyC, chatC, msgC, accountB, chatB, stickerB})
		s, err = Import(t.Context(), st, opts)
		require.NoError(err)
		assert.Zero(s.MessagesAdded)
		assert.Zero(s.MessagesExisting)
		assert.Equal(int64(1), s.Skipped["ambiguous_message"])
		assert.Equal(int64(1), s.Skipped["stickerMessage"])
		assert.Equal(1, messageCount(t, st))

		// Import 3: Later phone-only replay for C alone stays rejected.
		writeLines(t, root, []string{header, account, self, phoneOnlyC, chatC, msgC})
		s, err = Import(t.Context(), st, opts)
		require.NoError(err)
		assert.Zero(s.MessagesAdded)
		assert.Equal(int64(1), s.Skipped["ambiguous_message"])
		assert.Equal(1, messageCount(t, st))
	})

	t.Run("skipped number-change export retains phone conflict until former owner's move is committed", func(t *testing.T) {
		assert, require := assert.New(t), require.New(t)
		st := testutil.NewTestStore(t)
		root := t.TempDir()
		opts := options(t, root)

		accountA := `{"recipient":{"id":"2","contact":{"aci":"AQEBAQEBAQEBAQEBAQEBAQ==","e164":"12025550101","profileGivenName":"Account A"}}}`
		accountAMoved := `{"recipient":{"id":"2","contact":{"aci":"AQEBAQEBAQEBAQEBAQEBAQ==","e164":"12025550199","profileGivenName":"Account A"}}}`
		accountB := `{"recipient":{"id":"9","contact":{"aci":"BAQEBAQEBAQEBAQEBAQEBA==","e164":"12025550101","profileGivenName":"Account B"}}}`
		chatB := `{"chat":{"id":"10","recipientId":"9"}}`
		msgA1 := `{"chatItem":{"chatId":"7","authorId":"2","dateSent":"1700000000000","incoming":{},"standardMessage":{"text":{"body":"A on old number"}}}}`
		stickerA := `{"chatItem":{"chatId":"7","authorId":"2","dateSent":"1700000001000","incoming":{},"stickerMessage":{}}}`
		stickerB := `{"chatItem":{"chatId":"10","authorId":"9","dateSent":"1700000002000","incoming":{},"stickerMessage":{}}}`
		msgBPhoneOnly := `{"chatItem":{"chatId":"10","authorId":"9","dateSent":"1700000003000","incoming":{},"standardMessage":{"text":{"body":"B phone-only"}}}}`
		msgA2 := `{"chatItem":{"chatId":"7","authorId":"2","dateSent":"1700000004000","incoming":{},"standardMessage":{"text":{"body":"A on new number"}}}}`
		msgB1 := `{"chatItem":{"chatId":"10","authorId":"9","dateSent":"1700000005000","incoming":{},"standardMessage":{"text":{"body":"B with ACI"}}}}`

		// Import 1: Archive A on +12025550101.
		writeLines(t, root, []string{header, account, self, accountA, direct, msgA1})
		s, err := Import(t.Context(), st, opts)
		require.NoError(err)
		assert.EqualValues(1, s.MessagesAdded)

		// Import 2: A appears with a new number and B appears with the old
		// number, but neither has importable messages, so A still owns the old
		// phone in the store.
		writeLines(t, root, []string{header, account, self, accountAMoved, accountB, direct, chatB, stickerA, stickerB})
		s, err = Import(t.Context(), st, opts)
		require.NoError(err)
		assert.Zero(s.MessagesAdded)
		assert.Equal(int64(2), s.Skipped["stickerMessage"])

		// Import 3: Later phone-only import on the old number must NOT file B's
		// message under A while A still holds the old phone.
		phoneOnlyB := `{"recipient":{"id":"9","contact":{"e164":"12025550101","profileGivenName":"Account B"}}}`
		writeLines(t, root, []string{header, account, self, phoneOnlyB, chatB, msgBPhoneOnly})
		s, err = Import(t.Context(), st, opts)
		require.NoError(err)
		assert.Zero(s.MessagesAdded)
		assert.Equal(int64(1), s.Skipped["ambiguous_message"])
		assert.Equal(1, messageCount(t, st))

		// Import 4: Once A's move to the new number and B's claim on the old
		// number actually commit, B owns +12025550101 cleanly.
		writeLines(t, root, []string{header, account, self, accountAMoved, accountB, direct, chatB, msgA2, msgB1})
		s, err = Import(t.Context(), st, opts)
		require.NoError(err)
		assert.EqualValues(2, s.MessagesAdded)
		assert.Empty(s.Skipped)
		assert.Equal(3, messageCount(t, st))

		// Import 5: Phone-only replay for B now matches B's chat cleanly.
		writeLines(t, root, []string{header, account, self, phoneOnlyB, chatB, msgB1})
		s, err = Import(t.Context(), st, opts)
		require.NoError(err)
		assert.Zero(s.MessagesAdded)
		assert.EqualValues(1, s.MessagesExisting)
		assert.Empty(s.Skipped)
		assert.Equal(3, messageCount(t, st))
	})
}

func TestImportSlotCounterLimit(t *testing.T) {
	orig := defaultMaxSlots
	defaultMaxSlots = 1
	t.Cleanup(func() { defaultMaxSlots = orig })

	st := testutil.NewTestStore(t)
	root := t.TempDir()
	writeLines(t, root, []string{
		header, account, self, alice, direct,
		`{"chatItem":{"chatId":"7","authorId":"2","dateSent":"1700000000000","incoming":{},"standardMessage":{"text":{"body":"One"}}}}`,
		`{"chatItem":{"chatId":"7","authorId":"2","dateSent":"1700000001000","incoming":{},"standardMessage":{"text":{"body":"Two"}}}}`,
	})
	_, err := Import(t.Context(), st, options(t, root))
	require.ErrorIs(t, err, errSlotLimit)
}

func TestImportMediaVerificationContainmentAndRepair(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	opts := options(t, root)

	payload := []byte("fictional verified attachment bytes")
	sum := sha256.Sum256(payload)
	hashB64 := base64.StdEncoding.EncodeToString(sum[:])
	hashHex := hex.EncodeToString(sum[:])

	item := fmt.Sprintf(`{"chatItem":{"chatId":"7","authorId":"2","dateSent":"1700000000000","incoming":{},"standardMessage":{"text":{"body":"With file"},"attachments":[{"pointer":{"contentType":"text/plain","fileName":"../../escape.txt","locatorInfo":{"plaintextHash":%q}}}]}}}`, hashB64)
	writeLines(t, root, []string{header, account, self, alice, direct, item})

	// First import with missing file records placeholder slot.
	s, err := Import(t.Context(), st, opts)
	require.NoError(err)
	assert.EqualValues(1, s.MessagesAdded)
	assert.Equal(1, s.AttachmentsMissing)
	assert.Equal(int64(1), s.MediaMissing["missing"])

	// Symlink escaping export root is rejected.
	outside := filepath.Join(t.TempDir(), "outside.txt")
	require.NoError(os.WriteFile(outside, payload, 0600))
	dir := filepath.Join(root, "files", hashHex[:2])
	require.NoError(os.MkdirAll(dir, 0700))
	require.NoError(os.Symlink(outside, filepath.Join(dir, hashHex+".txt")))
	s, err = Import(t.Context(), st, opts)
	require.NoError(err)
	assert.Equal(int64(1), s.MediaMissing["unsafe_or_nonregular"])

	// Corrupt file fails hash verification.
	require.NoError(os.Remove(filepath.Join(dir, hashHex+".txt")))
	require.NoError(os.WriteFile(filepath.Join(dir, hashHex+".txt"), []byte("corrupt"), 0600))
	s, err = Import(t.Context(), st, opts)
	require.NoError(err)
	assert.Equal(int64(1), s.MediaMissing["hash_mismatch"])

	// Supplying the authentic file repairs the missing slot and sanitizes filename.
	writeMedia(t, root, payload)
	s, err = Import(t.Context(), st, opts)
	require.NoError(err)
	assert.EqualValues(1, s.MessagesExisting)
	assert.Equal(1, s.AttachmentsStored)
	var filename, contentHash string
	require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT filename, content_hash FROM attachments").Scan(&filename, &contentHash))
	assert.Equal("escape.txt", filename)
	assert.Equal(hashHex, contentHash)
}

func TestImportLongTextAndRepair(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	opts := options(t, root)

	longBody := []byte("full fictional long text body beyond inline preview")
	hashB64, hashHex := writeMedia(t, root, longBody)
	item := fmt.Sprintf(`{"chatItem":{"chatId":"7","authorId":"2","dateSent":"1700000000000","incoming":{},"standardMessage":{"text":{"body":"preview"},"longText":{"contentType":"text/plain","fileName":"long.txt","locatorInfo":{"plaintextHash":%q}}}}}`, hashB64)
	writeLines(t, root, []string{header, account, self, alice, direct, item})

	s, err := Import(t.Context(), st, opts)
	require.NoError(err)
	assert.EqualValues(1, s.MessagesAdded)
	assert.Equal(1, s.AttachmentsStored)
	var body, storedHash string
	require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT mb.body_text, a.content_hash FROM message_bodies mb JOIN attachments a ON a.message_id = mb.message_id").Scan(&body, &storedHash))
	assert.Equal(string(longBody), body)
	assert.Equal(hashHex, storedHash)

	// Replaying without the file still matches the archived long text.
	require.NoError(os.RemoveAll(filepath.Join(root, "files")))
	s, err = Import(t.Context(), st, opts)
	require.NoError(err)
	assert.Zero(s.MessagesChanged)
	assert.EqualValues(1, s.MessagesExisting)
}

func TestImportMissingLongTextHydratesOnRepair(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	root := t.TempDir()
	opts := options(t, root)

	origBody := []byte("full hydrated long text body with unique_search_needle_token")
	origSum := sha256.Sum256(origBody)
	origHashB64 := base64.StdEncoding.EncodeToString(origSum[:])
	origHashHex := hex.EncodeToString(origSum[:])
	origItem := fmt.Sprintf(`{"chatItem":{"chatId":"7","authorId":"2","dateSent":"1700000000000","incoming":{},"standardMessage":{"text":{"body":"preview"},"longText":{"contentType":"text/plain","fileName":"long.txt","locatorInfo":{"plaintextHash":%q}}}}}`, origHashB64)

	// Initial import lacks the longText file and stores the inline preview.
	writeLines(t, root, []string{header, account, self, alice, direct, origItem})
	s, err := Import(t.Context(), st, opts)
	require.NoError(err)
	assert.EqualValues(1, s.MessagesAdded)
	assert.Equal(1, s.AttachmentsMissing)
	var body string
	require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT body_text FROM message_bodies").Scan(&body))
	assert.Equal("preview", body)

	// Later edit with replacement longText must NOT fill the original missing slot.
	replacement := []byte("replacement long text content")
	replHashB64, _ := writeMedia(t, root, replacement)
	replItem := fmt.Sprintf(`{"chatItem":{"chatId":"7","authorId":"2","dateSent":"1700000000000","incoming":{},"standardMessage":{"text":{"body":"preview"},"longText":{"contentType":"text/plain","fileName":"long.txt","locatorInfo":{"plaintextHash":%q}}}}}`, replHashB64)
	writeLines(t, root, []string{header, account, self, alice, direct, replItem})
	s, err = Import(t.Context(), st, opts)
	require.NoError(err)
	assert.EqualValues(1, s.MessagesExisting)
	assert.EqualValues(1, s.MessagesChanged)
	assert.Zero(s.AttachmentsStored)
	require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT body_text FROM message_bodies").Scan(&body))
	assert.Equal("preview", body)

	// Supplying the original verified longText repairs the attachment, body, snippet, and FTS.
	writeMedia(t, root, origBody)
	writeLines(t, root, []string{header, account, self, alice, direct, origItem})
	s, err = Import(t.Context(), st, opts)
	require.NoError(err)
	assert.EqualValues(1, s.MessagesExisting)
	assert.Zero(s.MessagesChanged)
	assert.Equal(1, s.AttachmentsStored)

	var storedHash, snippet string
	require.NoError(st.DB().QueryRowContext(t.Context(), `
		SELECT mb.body_text, m.snippet, a.content_hash
		FROM messages m
		JOIN message_bodies mb ON mb.message_id = m.id
		JOIN attachments a ON a.message_id = m.id`).Scan(&body, &snippet, &storedHash))
	assert.Equal(string(origBody), body)
	assert.Equal(string(origBody), snippet)
	assert.Equal(origHashHex, storedHash)

	_, ftsHits, err := st.SearchMessagesContext(t.Context(), "unique_search_needle_token", 0, 10)
	require.NoError(err)
	assert.EqualValues(1, ftsHits)

	// Canonical FTS envelope preserves sender phone search and survives RebuildFTS.
	_, phoneHits, err := st.SearchMessagesContext(t.Context(), "+12025550101", 0, 10)
	require.NoError(err)
	assert.EqualValues(1, phoneHits)
	_, err = st.RebuildFTSContext(t.Context(), nil)
	require.NoError(err)

	// Subsequent unchanged replay reports zero changed messages even after RebuildFTS and removing files/.
	require.NoError(os.RemoveAll(filepath.Join(root, "files")))
	s, err = Import(t.Context(), st, opts)
	require.NoError(err)
	assert.EqualValues(1, s.MessagesExisting)
	assert.Zero(s.MessagesChanged)
}

func TestReaderBoundsAndValidation(t *testing.T) {
	t.Run("metadata limit", func(t *testing.T) {
		root := fixture(t)
		padded := `{"version":1}` + strings.Repeat(" ", maxMetadata)
		require.NoError(t, os.WriteFile(filepath.Join(root, "metadata.json"), []byte(padded), 0600))
		_, err := openReader(t.Context(), root)
		require.ErrorContains(t, err, "signal export: metadata limit (64 KiB)")
	})
	t.Run("unsupported metadata version", func(t *testing.T) {
		root := fixture(t)
		require.NoError(t, os.WriteFile(filepath.Join(root, "metadata.json"), []byte(`{"version":2}`), 0600))
		_, err := openReader(t.Context(), root)
		require.ErrorContains(t, err, "unsupported version 2")
	})
	t.Run("lookup entry limit", func(t *testing.T) {
		root := t.TempDir()
		writeLines(t, root, []string{header, account, self, alice})
		r, err := openReader(t.Context(), root)
		require.NoError(t, err)
		defer func() { _ = r.Close() }()
		r.maxEntries = 1
		err = r.frames(t.Context(), func(*chatItem, []byte, int) error { return nil })
		require.ErrorContains(t, err, "lookup entries limit")
	})
	t.Run("canceled context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err := openReader(ctx, fixture(t))
		require.ErrorIs(t, err, context.Canceled)
	})
}

func TestImportSignalExportMentions(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	root := t.TempDir()

	// Bob's 16-byte ACI: 02020202-0202-0202-0202-020202020202 -> base64 "AgICAgICAgICAgICAgICAg==".
	const bob = `{"recipient":{"id":"3","contact":{"aci":"AgICAgICAgICAgICAgICAg==","e164":"12025550102","profileGivenName":"Bob","profileFamilyName":"Wine"}}}`
	const group = `{"recipient":{"id":"4","group":{"masterKey":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=","snapshot":{"title":{"title":"Dinner"}}}}}`
	const groupChat = `{"chat":{"id":"5","recipientId":"4"}}`
	// Include an emoji (2 UTF-16 code units) before the second mention and a non-mention style range.
	const msg = `{"chatItem":{"chatId":"5","authorId":"2","dateSent":"1700000001000","incoming":{},"standardMessage":{"text":{"body":"\ufffc and 🍷 \ufffc can bring wine","bodyRanges":[{"start":0,"length":1,"mentionAci":"AgICAgICAgICAgICAgICAg=="},{"start":9,"length":1,"mentionAci":"AQEBAQEBAQEBAQEBAQEBAQ=="},{"start":11,"length":3,"style":"BOLD"}]}}}}`
	writeLines(t, root, []string{header, account, self, alice, bob, group, groupChat, msg})

	opts := ImportOptions{Phone: "+12025550100", RootDir: root, AttachmentsDir: t.TempDir()}
	s, err := Import(t.Context(), st, opts)
	require.NoError(err)
	assert.EqualValues(1, s.MessagesAdded)
	// Only the BOLD formatting range is omitted; mention ranges are resolved into body text.
	assert.EqualValues(1, s.Omitted["formatting"])

	var id int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages`).Scan(&id))
	body, err := st.GetMessageBodyText(t.Context(), id)
	require.NoError(err)
	assert.Equal("@Bob Wine and 🍷 @Example can bring wine", body)

	_, hits, err := st.SearchMessagesContext(t.Context(), "Bob", 0, 10)
	require.NoError(err)
	assert.EqualValues(1, hits)
}

func TestImportSignalExportPhoneTakeoverDoesNotMergeDistinctContacts(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)

	// Bob exists from another source (SMS) with his own phone number.
	const bobPhone = "+12025550199"
	bobPID, err := st.EnsureParticipantByPhone(t.Context(), bobPhone, "Bob SMS", "sms")
	require.NoError(err)
	smsSource, err := st.GetOrCreateSourceContext(t.Context(), "sms", "+12025550100")
	require.NoError(err)
	smsConvID, err := st.EnsureConversationWithTypeContext(t.Context(), smsSource.ID, "sms:bob", "direct_chat", "Bob SMS")
	require.NoError(err)
	_, err = st.PersistMessageContext(t.Context(), &store.MessagePersistData{
		Message: &store.Message{
			SourceID:        smsSource.ID,
			ConversationID:  smsConvID,
			SourceMessageID: "sms-bob-1",
			MessageType:     "sms",
			SenderID:        sql.NullInt64{Int64: bobPID, Valid: true},
		},
		BodyText: sql.NullString{String: "Bob SMS note", Valid: true},
	})
	require.NoError(err)

	// Export 1: Ann has her own phone number (+12025550101) and ACI (0101...).
	first := t.TempDir()
	const chatAlice = `{"chat":{"id":"10","recipientId":"2"}}`
	const msg1 = `{"chatItem":{"chatId":"10","authorId":"2","dateSent":"1700000001000","incoming":{},"standardMessage":{"text":{"body":"Ann before move"}}}}`
	writeLines(t, first, []string{header, account, self, alice, chatAlice, msg1})
	opts := ImportOptions{Phone: "+12025550100", RootDir: first, AttachmentsDir: t.TempDir()}
	s, err := Import(t.Context(), st, opts)
	require.NoError(err)
	assert.EqualValues(1, s.MessagesAdded)

	annPID, _, err := st.ParticipantByIdentifierContext(t.Context(), signalandroid.ACIIdentifierType, "01010101-0101-0101-0101-010101010101")
	require.NoError(err)
	require.NotZero(annPID)
	require.NotEqual(bobPID, annPID)

	// Export 2: Ann takes over Bob's old number (+12025550199).
	second := t.TempDir()
	const aliceMoved = `{"recipient":{"id":"2","contact":{"aci":"AQEBAQEBAQEBAQEBAQEBAQ==","e164":"12025550199","profileGivenName":"Example"}}}`
	const msg2 = `{"chatItem":{"chatId":"10","authorId":"2","dateSent":"1700000002000","incoming":{},"standardMessage":{"text":{"body":"Ann after move"}}}}`
	writeLines(t, second, []string{header, account, self, aliceMoved, chatAlice, msg1, msg2})
	opts.RootDir = second
	s, err = Import(t.Context(), st, opts)
	require.NoError(err)
	assert.EqualValues(1, s.MessagesAdded)

	// Both contacts stay separate with their own names and messages.
	var bobName, annName string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT display_name FROM participants WHERE id = ?`), bobPID).Scan(&bobName))
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT display_name FROM participants WHERE id = ?`), annPID).Scan(&annName))
	assert.Equal("Bob SMS", bobName)
	assert.Equal("Example", annName)

	var bobCount, annCount int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM messages WHERE sender_id = ?`), bobPID).Scan(&bobCount))
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM messages WHERE sender_id = ?`), annPID).Scan(&annCount))
	assert.Equal(1, bobCount)
	assert.Equal(2, annCount)
}

func TestImportSignalExportPNIOwnerNotAbsorbedOrCombined(t *testing.T) {
	for _, aliceKind := range []string{"email-backed", "phone-backed"} {
		t.Run(aliceKind, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			st := testutil.NewTestStore(t)
			attachDir := t.TempDir()

			const aliceACI = "01010101-0101-0101-0101-010101010101"
			const bobPhone = "+12025550199"
			const bobPNIB64 = "CQkJCQkJCQkJCQkJCQkJCQ==" // 09090909-0909-0909-0909-090909090909

			// Seed Alice with her own email or phone and ACI.
			var alicePID int64
			var err error
			if aliceKind == "email-backed" {
				alicePID, err = st.EnsureParticipantContext(t.Context(), "alice@example.com", "Alice Email", "")
			} else {
				alicePID, err = st.EnsureParticipantByPhone(t.Context(), "+12025550101", "Alice Phone", "sms")
			}
			require.NoError(err)
			require.NoError(st.SetParticipantIdentifierContext(t.Context(), alicePID, signalandroid.ACIIdentifierType, aliceACI))

			// Export 1: Bob has phone + PNI (no ACI) and his own direct chat.
			first := t.TempDir()
			const bobContact = `{"recipient":{"id":"3","contact":{"e164":"12025550199","pni":"` + bobPNIB64 + `","profileGivenName":"Bob"}}}`
			const bobChat = `{"chat":{"id":"11","recipientId":"3"}}`
			const bobMsg = `{"chatItem":{"chatId":"11","authorId":"3","dateSent":"1700000001000","incoming":{},"standardMessage":{"text":{"body":"Bob earlier chat"}}}}`
			writeLines(t, first, []string{header, account, self, bobContact, bobChat, bobMsg})
			s, err := Import(t.Context(), st, ImportOptions{Phone: "+12025550100", RootDir: first, AttachmentsDir: attachDir})
			require.NoError(err)
			require.EqualValues(1, s.MessagesAdded)

			bobPID, err := st.ParticipantByPhoneContext(t.Context(), bobPhone)
			require.NoError(err)
			require.NotZero(bobPID)
			require.NotEqual(alicePID, bobPID)

			// Export 2: Alice's ACI appears with Bob's phone and PNI.
			second := t.TempDir()
			const aliceConflicted = `{"recipient":{"id":"2","contact":{"aci":"AQEBAQEBAQEBAQEBAQEBAQ==","e164":"12025550199","pni":"` + bobPNIB64 + `","profileGivenName":"Alice"}}}`
			const aliceChat = `{"chat":{"id":"10","recipientId":"2"}}`
			const aliceMsg = `{"chatItem":{"chatId":"10","authorId":"2","dateSent":"1700000002000","incoming":{},"standardMessage":{"text":{"body":"Alice chat"}}}}`
			writeLines(t, second, []string{header, account, self, aliceConflicted, aliceChat, aliceMsg})
			s, err = Import(t.Context(), st, ImportOptions{Phone: "+12025550100", RootDir: second, AttachmentsDir: attachDir})
			require.NoError(err)
			require.EqualValues(1, s.MessagesAdded)

			// Both contacts and both direct chats must stay separate.
			var pCount, convCount int
			require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM participants WHERE id IN (?, ?)`), alicePID, bobPID).Scan(&pCount))
			require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM conversations`).Scan(&convCount))
			assert.Equal(2, pCount)
			assert.Equal(2, convCount)
		})
	}
}

func TestImportSignalExportLongTextMentionRepairAndIntegrity(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	root, attachDir := t.TempDir(), t.TempDir()
	opts := ImportOptions{Phone: "+12025550100", RootDir: root, AttachmentsDir: attachDir}

	const bob = `{"recipient":{"id":"3","contact":{"aci":"AgICAgICAgICAgICAgICAg==","e164":"12025550102","profileGivenName":"Bob","profileFamilyName":"Wine"}}}`
	const chatAlice = `{"chat":{"id":"7","recipientId":"2"}}`
	origBody := []byte("Long body mentioning \ufffc in full")
	origSum := sha256.Sum256(origBody)
	origHashB64 := base64.StdEncoding.EncodeToString(origSum[:])

	// First import has missing long_text file and mentions Alice (AQEB...).
	origItem := fmt.Sprintf(`{"chatItem":{"chatId":"7","authorId":"2","dateSent":"1700000000000","incoming":{},"standardMessage":{"text":{"body":"Preview \ufffc","bodyRanges":[{"start":21,"length":1,"mentionAci":"AQEBAQEBAQEBAQEBAQEBAQ=="}]},"longText":{"contentType":"text/plain","fileName":"long.txt","locatorInfo":{"plaintextHash":%q}}}}}`, origHashB64)
	writeLines(t, root, []string{header, account, self, alice, bob, chatAlice, origItem})
	s, err := Import(t.Context(), st, opts)
	require.NoError(err)
	require.EqualValues(1, s.MessagesAdded)
	require.Equal(1, s.AttachmentsMissing)

	// Replay supplies the original long_text file, but incoming mentionAci was mutated to Bob (AgIC...).
	writeMedia(t, root, origBody)
	mutatedItem := fmt.Sprintf(`{"chatItem":{"chatId":"7","authorId":"2","dateSent":"1700000000000","incoming":{},"standardMessage":{"text":{"body":"Preview \ufffc","bodyRanges":[{"start":21,"length":1,"mentionAci":"AgICAgICAgICAgICAgICAg=="}]},"longText":{"contentType":"text/plain","fileName":"long.txt","locatorInfo":{"plaintextHash":%q}}}}}`, origHashB64)
	writeLines(t, root, []string{header, account, self, alice, bob, chatAlice, mutatedItem})
	s, err = Import(t.Context(), st, opts)
	require.NoError(err)
	assert.EqualValues(1, s.MessagesChanged)
	assert.Equal(1, s.AttachmentsStored)

	var body string
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT body_text FROM message_bodies`).Scan(&body))
	assert.Equal("Long body mentioning @Example in full", body, "repair must use saved mention ranges, not mutated incoming ranges")

	// Tampering with the stored body must be detected on an unchanged replay even when mentions exist.
	_, err = st.DB().ExecContext(t.Context(), `UPDATE message_bodies SET body_text = 'Tampered text'`)
	require.NoError(err)
	writeLines(t, root, []string{header, account, self, alice, bob, chatAlice, origItem})
	s, err = Import(t.Context(), st, opts)
	require.NoError(err)
	assert.EqualValues(1, s.MessagesChanged)
}

func TestImportSignalExportLateRecipientAndPreFixPlaceholderRepair(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	root, attachDir := t.TempDir(), t.TempDir()
	opts := ImportOptions{Phone: "+12025550100", RootDir: root, AttachmentsDir: attachDir}

	const bob = `{"recipient":{"id":"3","contact":{"aci":"AgICAgICAgICAgICAgICAg==","e164":"12025550102","profileGivenName":"Bob","profileFamilyName":"Wine"}}}`
	const group = `{"recipient":{"id":"4","group":{"masterKey":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=","snapshot":{"title":{"title":"Dinner"}}}}}`
	const groupChat = `{"chat":{"id":"5","recipientId":"4"}}`
	const mentionMsg = `{"chatItem":{"chatId":"5","authorId":"2","dateSent":"1700000001000","incoming":{},"standardMessage":{"text":{"body":"Hello \ufffc","bodyRanges":[{"start":6,"length":1,"mentionAci":"AgICAgICAgICAgICAgICAg=="}]}}}}`

	// Place Bob's recipient record after >250 messages (first batch boundary).
	lines := []string{header, account, self, alice, group, groupChat, mentionMsg}
	for i := range 260 {
		lines = append(lines, fmt.Sprintf(`{"chatItem":{"chatId":"5","authorId":"2","dateSent":"%d","incoming":{},"standardMessage":{"text":{"body":"filler %d"}}}}`, 1700000002000+i*1000, i))
	}
	lines = append(lines, bob)
	writeLines(t, root, lines)

	s, err := Import(t.Context(), st, opts)
	require.NoError(err)
	require.EqualValues(261, s.MessagesAdded)

	var msgID int64
	var body string
	require.NoError(st.DB().QueryRowContext(t.Context(), `
		SELECT m.id, mb.body_text
		FROM messages m
		JOIN message_bodies mb ON mb.message_id = m.id
		WHERE mb.body_text LIKE 'Hello%'`).Scan(&msgID, &body))
	assert.Equal("Hello @Bob Wine", body)

	// Simulate a pre-fix archived body with raw U+FFFC placeholder and replay.
	require.NoError(st.RepairMessageBodyContext(t.Context(), msgID, sql.NullString{String: "Hello \ufffc", Valid: true}, sql.NullString{String: "Hello \ufffc", Valid: true}))
	s, err = Import(t.Context(), st, opts)
	require.NoError(err)
	assert.Zero(s.MessagesChanged)

	repaired, err := st.GetMessageBodyText(t.Context(), msgID)
	require.NoError(err)
	assert.Equal("Hello @Bob Wine", repaired)
	_, hits, err := st.SearchMessagesContext(t.Context(), "Bob", 0, 10)
	require.NoError(err)
	assert.EqualValues(1, hits)
}

func TestImportSignalExportRecordedPhoneConflictPreservesOriginalPNIOwner(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	attachDir := t.TempDir()

	const bobPNIB64 = "CQkJCQkJCQkJCQkJCQkJCQ==" // 09090909-0909-0909-0909-090909090909

	// Seed Alice with her own phone and ACI.
	alicePID, err := st.EnsureParticipantByPhone(t.Context(), "+12025550101", "Alice", "sms")
	require.NoError(err)
	require.NoError(st.SetParticipantIdentifierContext(t.Context(), alicePID, signalandroid.ACIIdentifierType, "01010101-0101-0101-0101-010101010101"))

	// Export 1: Bob has phone +12025550199 + PNI (no ACI).
	first := t.TempDir()
	const bobContact = `{"recipient":{"id":"3","contact":{"e164":"12025550199","pni":"` + bobPNIB64 + `","profileGivenName":"Bob"}}}`
	const bobChat = `{"chat":{"id":"11","recipientId":"3"}}`
	const bobMsg1 = `{"chatItem":{"chatId":"11","authorId":"3","dateSent":"1700000001000","incoming":{},"standardMessage":{"text":{"body":"Bob first"}}}}`
	writeLines(t, first, []string{header, account, self, bobContact, bobChat, bobMsg1})
	s, err := Import(t.Context(), st, ImportOptions{Phone: "+12025550100", RootDir: first, AttachmentsDir: attachDir})
	require.NoError(err)
	require.EqualValues(1, s.MessagesAdded)

	// Export 2: Alice also claims +12025550199, recording a phone conflict.
	second := t.TempDir()
	const aliceConflicted = `{"recipient":{"id":"2","contact":{"aci":"AQEBAQEBAQEBAQEBAQEBAQ==","e164":"12025550199","profileGivenName":"Alice"}}}`
	const aliceChat = `{"chat":{"id":"10","recipientId":"2"}}`
	const aliceMsg = `{"chatItem":{"chatId":"10","authorId":"2","dateSent":"1700000002000","incoming":{},"standardMessage":{"text":{"body":"Alice conflicted"}}}}`
	writeLines(t, second, []string{header, account, self, aliceConflicted, aliceChat, aliceMsg})
	s, err = Import(t.Context(), st, ImportOptions{Phone: "+12025550100", RootDir: second, AttachmentsDir: attachDir})
	require.NoError(err)
	require.EqualValues(1, s.MessagesAdded)

	// Export 3: Original PNI owner Bob (still no ACI) replays msg1 and adds msg2.
	third := t.TempDir()
	const bobMsg2 = `{"chatItem":{"chatId":"11","authorId":"3","dateSent":"1700000003000","incoming":{},"standardMessage":{"text":{"body":"Bob second"}}}}`
	writeLines(t, third, []string{header, account, self, bobContact, bobChat, bobMsg1, bobMsg2})
	s, err = Import(t.Context(), st, ImportOptions{Phone: "+12025550100", RootDir: third, AttachmentsDir: attachDir})
	require.NoError(err)
	assert.Zero(s.Skipped["ambiguous_message"])
	assert.EqualValues(1, s.MessagesExisting)
	assert.EqualValues(1, s.MessagesAdded)
}

func TestImportSignalExportMixedMentionRepairAndPackedLongText(t *testing.T) {
	t.Run("partially resolved mentions repair once missing recipient appears", func(t *testing.T) {
		assert, require := assert.New(t), require.New(t)
		st := testutil.NewTestStore(t)
		root, attachDir := t.TempDir(), t.TempDir()
		opts := ImportOptions{Phone: "+12025550100", RootDir: root, AttachmentsDir: attachDir}

		const bob = `{"recipient":{"id":"3","contact":{"aci":"AgICAgICAgICAgICAgICAg==","e164":"12025550102","profileGivenName":"Bob","profileFamilyName":"Wine"}}}`
		const group = `{"recipient":{"id":"4","group":{"masterKey":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=","snapshot":{"title":{"title":"Dinner"}}}}}`
		const groupChat = `{"chat":{"id":"5","recipientId":"4"}}`
		const msg = `{"chatItem":{"chatId":"5","authorId":"2","dateSent":"1700000001000","incoming":{},"standardMessage":{"text":{"body":"Hi \ufffc and \ufffc","bodyRanges":[{"start":3,"length":1,"mentionAci":"AQEBAQEBAQEBAQEBAQEBAQ=="},{"start":9,"length":1,"mentionAci":"AgICAgICAgICAgICAgICAg=="}]}}}}`

		// First import lacks Bob's recipient record, producing mixed "@Example and @Signal user".
		writeLines(t, root, []string{header, account, self, alice, group, groupChat, msg})
		s, err := Import(t.Context(), st, opts)
		require.NoError(err)
		require.EqualValues(1, s.MessagesAdded)
		var body string
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT body_text FROM message_bodies`).Scan(&body))
		assert.Equal("Hi @Example and @Signal user", body)

		// Replay with Bob present repairs the remaining "@Signal user" placeholder.
		writeLines(t, root, []string{header, account, self, alice, bob, group, groupChat, msg})
		s, err = Import(t.Context(), st, opts)
		require.NoError(err)
		assert.Zero(s.MessagesChanged)
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT body_text FROM message_bodies`).Scan(&body))
		assert.Equal("Hi @Example and @Bob Wine", body)
	})

	t.Run("packed long text verifies and repairs even without export files", func(t *testing.T) {
		assert, require := assert.New(t), require.New(t)
		st := testutil.NewTestStore(t)
		root, attachDir := t.TempDir(), t.TempDir()
		opts := ImportOptions{Phone: "+12025550100", RootDir: root, AttachmentsDir: attachDir}

		const chatAlice = `{"chat":{"id":"7","recipientId":"2"}}`
		origBody := []byte("Packed long text for \ufffc")
		origHashB64, _ := writeMedia(t, root, origBody)
		item := fmt.Sprintf(`{"chatItem":{"chatId":"7","authorId":"2","dateSent":"1700000000000","incoming":{},"standardMessage":{"text":{"body":"Preview \ufffc","bodyRanges":[{"start":21,"length":1,"mentionAci":"AQEBAQEBAQEBAQEBAQEBAQ=="}]},"longText":{"contentType":"text/plain","fileName":"long.txt","locatorInfo":{"plaintextHash":%q}}}}}`, origHashB64)
		writeLines(t, root, []string{header, account, self, alice, chatAlice, item})

		s, err := Import(t.Context(), st, opts)
		require.NoError(err)
		require.EqualValues(1, s.MessagesAdded)

		// Seal loose attachment into a pack and delete export files/.
		layout, err := packstore.NewLayout(attachDir, packstore.LayoutOptions{Staging: packstore.StagingSameDirectory})
		require.NoError(err)
		maintainer, err := packstore.NewMaintainer(packcatalog.New(st), layout, packstore.MaintainerOptions{})
		require.NoError(err)
		t.Cleanup(func() { require.NoError(maintainer.Close()) })
		stats, err := maintainer.Pack(t.Context(), packstore.PackOptions{})
		require.NoError(err)
		require.Equal(1, stats.BlobsPacked)
		require.NoError(os.RemoveAll(filepath.Join(root, "files")))

		// Pre-fix raw U+FFFC body must repair from the sealed pack.
		var msgID int64
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages`).Scan(&msgID))
		require.NoError(st.RepairMessageBodyContext(t.Context(), msgID, sql.NullString{String: string(origBody), Valid: true}, sql.NullString{String: string(origBody), Valid: true}))
		s, err = Import(t.Context(), st, opts)
		require.NoError(err)
		assert.Zero(s.MessagesChanged)
		repaired, err := st.GetMessageBodyText(t.Context(), msgID)
		require.NoError(err)
		assert.Equal("Packed long text for @Example", repaired)

		// Tampered body must be detected against the sealed pack bytes.
		_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE message_bodies SET body_text = 'Corrupted' WHERE message_id = ?`), msgID)
		require.NoError(err)
		s, err = Import(t.Context(), st, opts)
		require.NoError(err)
		assert.EqualValues(1, s.MessagesChanged)
	})
}

func TestMediaPrefixLinksToOwnFolder(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, "files"), 0o700))
	if err := os.Symlink(".", filepath.Join(dir, "files/aa")); err != nil {
		t.Skipf("symbolic links are not available: %v", err)
	}
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, root.Close()) })

	r := reader{root: root, media: make(map[string]map[string]string)}
	name, reason := r.mediaName(strings.Repeat("a", 64))
	assert.Empty(t, name)
	if runtime.GOOS == "windows" {
		assert.Equal(t, "missing_or_unsafe", reason)
	} else {
		assert.Equal(t, "missing", reason)
	}
}
