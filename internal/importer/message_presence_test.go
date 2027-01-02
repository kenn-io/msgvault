package importer

import (
	"bytes"
	"compress/gzip"
	"crypto/sha1" //nolint:gosec // notmuch names messages without a usable ID by SHA-1
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil/email"
)

func TestPlanMissingByMessageID(t *testing.T) {
	require := require.New(t)
	st, tmp := openTestStore(t)
	root := filepath.Join(tmp, "mail")
	email.Maildir(t, root)
	for i, id := range []string{"<a@example.com>", "<b@example.com>", "<c@example.com>", ""} {
		header := ""
		if id != "" {
			header = "Message-ID: " + id + "\r\n"
		}
		raw := fmt.Sprintf("From: alice@example.com\r\nTo: bob@example.com\r\nSubject: m%d\r\n%s\r\nBody %d.\r\n", i, header, i)
		require.NoError(os.WriteFile(filepath.Join(root, "new", fmt.Sprintf("m%d", i)), []byte(raw), 0o600))
	}
	_, err := ImportMaildir(t.Context(), st, root, MaildirImportOptions{Identifier: "alice@example.com"})
	require.NoError(err)
	var sourceID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id FROM sources WHERE source_type = 'maildir'`).Scan(&sourceID))
	deleted := func() []string {
		rows, err := st.DB().QueryContext(t.Context(),
			`SELECT subject FROM messages WHERE deleted_from_source_at IS NOT NULL ORDER BY subject`)
		require.NoError(err)
		defer func() { _ = rows.Close() }()
		var out []string
		for rows.Next() {
			var s string
			require.NoError(rows.Scan(&s))
			out = append(out, s)
		}
		require.NoError(rows.Err())
		return out
	}
	listing := func(lines ...string) MessagePresenceListing {
		ids, err := ReadMessageIDs(strings.NewReader(strings.Join(lines, "\n")), false)
		require.NoError(err)
		return ids
	}

	const limit = 0.5
	run := func(lines ...string) PresencePlan {
		plan, err := PlanMissingByMessageID(t.Context(), st, sourceID, listing(lines...), limit)
		require.NoError(err)
		require.NoError(plan.Apply(t.Context(), st))
		return plan
	}

	// b is gone; notmuch-style and bracketed forms both match; m3 has no Message-ID
	// and is kept unverifiable for a non-notmuch listing.
	plan, err := PlanMissingByMessageID(t.Context(), st, sourceID, listing("id:a@example.com", "<c@example.com>"), limit)
	require.NoError(err)
	assert.Equal(t, 4, plan.Live)
	assert.Equal(t, 1, plan.Unverifiable)
	assert.Len(t, plan.Missing, 1)
	assert.Empty(t, deleted(), "a plan changes nothing")
	require.NoError(plan.Apply(t.Context(), st))
	assert.Equal(t, []string{"m1"}, deleted())

	// A truncated listing is refused.
	_, err = PlanMissingByMessageID(t.Context(), st, sourceID, listing("x@example.com"), limit)
	require.ErrorIs(err, ErrTooManyMissing)

	// b is back while c goes missing in the same run: b stays restored and only c is marked.
	plan = run("a@example.com", "b@example.com")
	assert.Len(t, plan.Restored, 1)
	assert.Len(t, plan.Missing, 1)
	assert.Equal(t, []string{"m2"}, deleted())

	// c is back too: all marks are cleared.
	run("a@example.com", "b@example.com", "c@example.com")
	assert.Empty(t, deleted())

	// Invalid --max-fraction values are rejected instead of disabling the cap.
	for _, bad := range []float64{0, -0.1, 1.5, math.NaN()} {
		_, err = PlanMissingByMessageID(t.Context(), st, sourceID, listing("a@example.com"), bad)
		require.ErrorContains(err, "--max-fraction")
	}

	// History kept only in the archive after a source merge is not counted:
	// with m0 archive-only, the same listing stays under the limit.
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(
		`INSERT INTO source_merge_archive_only_messages (message_id)
		 SELECT id FROM messages WHERE source_id = ? AND subject = 'm0'`), sourceID)
	require.NoError(err)
	plan = run("b@example.com")
	assert.Equal(t, 3, plan.Live)
	assert.Equal(t, []string{"m2"}, deleted())

	// Live accounts and one-time exports are refused: mail absent from either
	// was not necessarily deleted by the owner.
	for _, sourceType := range []string{"gmail", "pst"} {
		src, err := st.GetOrCreateSource(sourceType, "alice@example.com")
		require.NoError(err)
		_, err = PlanMissingByMessageID(t.Context(), st, src.ID, listing("a@example.com"), limit)
		require.ErrorContains(err, "supports only")
	}
}

func testNotmuchSHA1(data []byte) string {
	return fmt.Sprintf("id:notmuch-sha1-%x", sha1.Sum(data)) //nolint:gosec // notmuch names messages by SHA-1
}

// Each message is still at the source, but its listed form differs from the
// archived Message-ID, so marking it would hide mail the owner kept.
func TestPlanMissingKeepsMailTheListingNamesDifferently(t *testing.T) {
	exact189 := strings.Repeat("b", 177) + "@example.com" // 189 bytes: not hashed by notmuch
	long190 := strings.Repeat("a", 178) + "@example.com"  // 190 bytes: hashed with trailing NUL
	long190Hash := testNotmuchSHA1(append([]byte(long190), 0))
	over2600 := strings.Repeat("z", 2600) + "@example.com"
	over2600Hash := testNotmuchSHA1(append([]byte(over2600), 0))

	// 180 ASCII bytes + 6 Latin-1 0xE9 bytes = 186 raw bytes, but 192 UTF-8 bytes
	// after GMime decodes ISO-8859-1, so notmuch hashes the UTF-8 string + NUL.
	nonUTF8LongRaw := strings.Repeat("c", 168) + strings.Repeat("\xe9", 6) + "@example.com"
	nonUTF8LongUTF8 := strings.Repeat("c", 168) + strings.Repeat("é", 6) + "@example.com"
	nonUTF8LongHash := testNotmuchSHA1(append([]byte(nonUTF8LongUTF8), 0))

	// Folded >189-byte header with two continuation spaces: notmuch removes the
	// first space and keeps the second before hashing with a trailing NUL.
	foldedLongRaw := "<" + strings.Repeat("d", 100) + "\r\n  " + strings.Repeat("e", 80) + "@example.com>"
	foldedLongParsed := strings.Repeat("d", 100) + " " + strings.Repeat("e", 80) + "@example.com"
	foldedLongHash := testNotmuchSHA1(append([]byte(foldedLongParsed), 0))

	st, tmp := openTestStore(t) // each case has its own source
	for _, tc := range []struct {
		name      string
		messageID string
		listed    string
	}{
		{"byte-order mark before the first line", "<first@example.com>", "\ufeff<first@example.com>"},
		{"notmuch drops spaces inside an ID", "<abc def@example.com>", "id:abcdef@example.com"},
		{"189-byte ID stays literal in notmuch", "<" + exact189 + ">", "id:" + exact189},
		{"190-byte ID matches notmuch NUL-terminated sha1", "<" + long190 + ">", long190Hash},
		{"190-byte ID still matches literal plain listing", "<" + long190 + ">", "<" + long190 + ">"},
		{"over-2600-byte ID matches notmuch hash", "<" + over2600 + ">", over2600Hash},
		{"non-UTF-8 Latin-1 bytes match GMime UTF-8 listing", "<caf\xe9@example.com>", "id:café@example.com"},
		{"non-UTF-8 C1 byte maps as ISO-8859-1, not cp1252", "<note-\x92@example.com>", "id:note-\u0092@example.com"},
		{"non-UTF-8 raw listing matches U+FFFD fallback", "<caf\xe9@example.com>", "<caf\xe9@example.com>"},
		{"non-UTF-8 ID pushed past 189 bytes in UTF-8 matches notmuch hash", "<" + nonUTF8LongRaw + ">", nonUTF8LongHash},
		{"RFC 2047 encoded word inside brackets", "<=?iso-8859-1?Q?caf=E9?=@example.com>", "id:café@example.com"},
		{"comment before bracketed ID", "(archive) <wrapped@example.com>", "id:wrapped@example.com"},
		{"comment after bracketed ID", "<trailing@example.com> (note)", "id:trailing@example.com"},
		{"run of non-UTF-8 bytes in a long ID", "<" + strings.Repeat("f", 180) + "\xe9\xe9@example.com>", strings.Repeat("f", 180) + "\xe9\xe9@example.com"},
		{"unpadded base64 word in an over-2600-byte ID", "<=?utf-8?B?YQ?=" + over2600 + ">", testNotmuchSHA1(append([]byte("a"+over2600), 0))},
		{"empty angle brackets", "<>", "id:<>"},
		{"single-character bracketed ID", "<x>", "id:<x>"},
		{"folded long ID with double continuation space", foldedLongRaw, foldedLongHash},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := filepath.Join(tmp, strings.ReplaceAll(tc.name, " ", "-"))
			email.Maildir(t, root)
			raw := "From: alice@example.com\r\nTo: bob@example.com\r\nSubject: kept\r\nMessage-ID: " + tc.messageID + "\r\n\r\nBody.\r\n"
			require.NoError(t, os.WriteFile(filepath.Join(root, "new", "kept"), []byte(raw), 0o600))
			_, err := ImportMaildir(t.Context(), st, root, MaildirImportOptions{Identifier: tc.name})
			require.NoError(t, err)
			src, err := st.GetOrCreateSource("maildir", tc.name)
			require.NoError(t, err)
			listed, err := ReadMessageIDs(strings.NewReader(tc.listed), strings.HasPrefix(tc.listed, "id:"))
			require.NoError(t, err)

			plan, err := PlanMissingByMessageID(t.Context(), st, src.ID, listed, 1)

			require.NoError(t, err)
			assert.Equal(t, 1, plan.Live)
			assert.Zero(t, plan.Unverifiable)
			assert.Empty(t, plan.Missing)
		})
	}
}

// A notmuch listing names messages with non-UTF-8, long, malformed, or missing
// Message-IDs deterministically, so kept mail stays live, deleted mail is
// marked, and reappearing mail is restored.
func TestPlanMissingNotmuchSpecialMessageIDsLifecycle(t *testing.T) {
	require := require.New(t)
	st, tmp := openTestStore(t)
	root := filepath.Join(tmp, "mail")
	email.Maildir(t, root)

	longID := strings.Repeat("a", 180) + "@example.com"
	rawNoID := "From: alice@example.com\r\nTo: bob@example.com\r\nSubject: no-id\r\n\r\nNo header body.\r\n"
	rawBlankID := "From: alice@example.com\r\nTo: bob@example.com\r\nSubject: blank-id\r\nMessage-ID:   \r\n\r\nBlank header body.\r\n"
	rawNonUTF8 := "From: alice@example.com\r\nTo: bob@example.com\r\nSubject: non-utf8\r\nMessage-ID: <caf\xe9@example.com>\r\n\r\nBody.\r\n"
	rawLong := "From: alice@example.com\r\nTo: bob@example.com\r\nSubject: long-id\r\nMessage-ID: <" + longID + ">\r\n\r\nBody.\r\n"
	rawCommented := "From: alice@example.com\r\nTo: bob@example.com\r\nSubject: commented\r\nMessage-ID: (legacy) <commented@example.com>\r\n\r\nBody.\r\n"
	rawNormal := "From: alice@example.com\r\nTo: bob@example.com\r\nSubject: normal\r\nMessage-ID: <normal@example.com>\r\n\r\nBody.\r\n"

	files := map[string]string{
		"01-no-id":     rawNoID,
		"02-blank-id":  rawBlankID,
		"03-non-utf8":  rawNonUTF8,
		"04-long-id":   rawLong,
		"05-commented": rawCommented,
		"06-normal":    rawNormal,
	}
	for name, content := range files {
		require.NoError(os.WriteFile(filepath.Join(root, "new", name), []byte(content), 0o600))
	}

	_, err := ImportMaildir(t.Context(), st, root, MaildirImportOptions{Identifier: "alice@example.com"})
	require.NoError(err)
	src, err := st.GetOrCreateSource("maildir", "alice@example.com")
	require.NoError(err)

	noIDLine := testNotmuchSHA1([]byte(rawNoID))
	blankIDLine := testNotmuchSHA1([]byte(rawBlankID))
	nonUTF8Line := "id:café@example.com"
	longIDLine := testNotmuchSHA1(append([]byte(longID), 0))
	commentedLine := "id:commented@example.com"
	normalLine := "id:normal@example.com"

	deletedSubjects := func() []string {
		rows, err := st.DB().QueryContext(t.Context(),
			`SELECT subject FROM messages WHERE deleted_from_source_at IS NOT NULL ORDER BY subject`)
		require.NoError(err)
		defer func() { _ = rows.Close() }()
		var out []string
		for rows.Next() {
			var s string
			require.NoError(rows.Scan(&s))
			out = append(out, s)
		}
		require.NoError(rows.Err())
		return out
	}
	readListing := func(notmuch bool, lines ...string) MessagePresenceListing {
		l, err := ReadMessageIDs(strings.NewReader(strings.Join(lines, "\n")), notmuch)
		require.NoError(err)
		return l
	}

	// Complete notmuch listing: nothing is marked and nothing is unverifiable.
	complete := readListing(true, noIDLine, blankIDLine, nonUTF8Line, longIDLine, commentedLine, normalLine)
	plan, err := PlanMissingByMessageID(t.Context(), st, src.ID, complete, 1)
	require.NoError(err)
	assert.Equal(t, 6, plan.Live)
	assert.Zero(t, plan.Unverifiable)
	assert.Empty(t, plan.Missing)

	// A sender can choose an ID that looks like one from notmuch, so without the
	// owner's word it says nothing about messages without a Message-ID.
	planted := readListing(false, "id:normal@example.com", testNotmuchSHA1(nil))
	plan, err = PlanMissingByMessageID(t.Context(), st, src.ID, planted, 1)
	require.NoError(err)
	assert.Equal(t, 3, plan.Unverifiable, "no-id, blank-id, and commented have no stored Message-ID")
	assert.Len(t, plan.Missing, 2)

	// Leaving all five special messages out of a notmuch listing marks every one
	// of them, even though no notmuch-sha1- entries remain in the listing.
	onlyNormal := readListing(true, normalLine)
	plan, err = PlanMissingByMessageID(t.Context(), st, src.ID, onlyNormal, 1)
	require.NoError(err)
	assert.Equal(t, 6, plan.Live)
	assert.Zero(t, plan.Unverifiable)
	assert.Len(t, plan.Missing, 5)
	require.NoError(plan.Apply(t.Context(), st))
	assert.Equal(t, []string{"blank-id", "commented", "long-id", "no-id", "non-utf8"}, deletedSubjects())

	// Listing them again restores all five.
	plan, err = PlanMissingByMessageID(t.Context(), st, src.ID, complete, 1)
	require.NoError(err)
	assert.Len(t, plan.Restored, 5)
	assert.Empty(t, plan.Missing)
	require.NoError(plan.Apply(t.Context(), st))
	assert.Empty(t, deletedSubjects())
}

// When raw MIME is missing for a message whose stored Message-ID lost bytes to
// U+FFFD or is empty, mark-missing skips it rather than falsely marking it.
func TestPlanMissingSkipsMessagesWithoutRawWhenRawIsNeeded(t *testing.T) {
	require := require.New(t)
	st, tmp := openTestStore(t)
	root := filepath.Join(tmp, "mail")
	email.Maildir(t, root)

	require.NoError(os.WriteFile(filepath.Join(root, "new", "nonutf8"),
		[]byte("From: alice@example.com\r\nTo: bob@example.com\r\nSubject: nonutf8\r\nMessage-ID: <caf\xe9@example.com>\r\n\r\nBody.\r\n"), 0o600))
	require.NoError(os.WriteFile(filepath.Join(root, "new", "noid"),
		[]byte("From: alice@example.com\r\nTo: bob@example.com\r\nSubject: noid\r\n\r\nBody.\r\n"), 0o600))
	require.NoError(os.WriteFile(filepath.Join(root, "new", "normal"),
		[]byte("From: alice@example.com\r\nTo: bob@example.com\r\nSubject: normal\r\nMessage-ID: <normal@example.com>\r\n\r\nBody.\r\n"), 0o600))

	_, err := ImportMaildir(t.Context(), st, root, MaildirImportOptions{Identifier: "alice@example.com"})
	require.NoError(err)
	src, err := st.GetOrCreateSource("maildir", "alice@example.com")
	require.NoError(err)

	_, err = st.DB().ExecContext(t.Context(), `DELETE FROM message_raw`)
	require.NoError(err)

	listed, err := ReadMessageIDs(strings.NewReader("id:normal@example.com\n"), true)
	require.NoError(err)
	plan, err := PlanMissingByMessageID(t.Context(), st, src.ID, listed, 1)
	require.NoError(err)
	assert.Equal(t, 3, plan.Live)
	assert.Equal(t, 2, plan.Unverifiable)
	assert.Empty(t, plan.Missing)
}

// notmuch never lists these files, so a listing cannot show that they are gone.
func TestPlanMissingKeepsMailThatNotmuchDoesNotList(t *testing.T) {
	for name, raw := range map[string]string{
		"no From, To, or Subject":             "Received: by example.com\r\n\r\nBody.\r\n",
		"the same with a Message-ID":          "Message-ID: <kept@example.com>\r\n\r\nBody.\r\n",
		"malformed multipart with Message-ID": "Message-ID: <kept@example.com>\r\nContent-Type: multipart mixed; boundary=outer\r\n\r\n--outer--\r\n",
		"empty Subject, folded other field":   "Subject:\r\nReceived:\r\n by example.com\r\n\r\nSubject: body\r\n",
		"mbox form":                           "From alice\r\nFrom: alice@example.com\r\n\r\nBody.\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			st, tmp := openTestStore(t)
			root := filepath.Join(tmp, "mail")
			email.Maildir(t, root)
			require.NoError(t, os.WriteFile(filepath.Join(root, "new", "kept"), []byte(raw), 0o600))
			_, err := ImportMaildir(t.Context(), st, root, MaildirImportOptions{Identifier: "alice@example.com"})
			require.NoError(t, err)
			src, err := st.GetOrCreateSource("maildir", "alice@example.com")
			require.NoError(t, err)
			listed, err := ReadMessageIDs(strings.NewReader("id:other@example.com"), true)
			require.NoError(t, err)

			plan, err := PlanMissingByMessageID(t.Context(), st, src.ID, listed, 1)

			require.NoError(t, err)
			assert.Equal(t, 1, plan.Unverifiable)
			assert.Empty(t, plan.Missing)
		})
	}
}

// notmuch hashes the whole file, and an mbox file holds many messages.
func TestPlanMissingKeepsMboxMailWithoutMessageID(t *testing.T) {
	st, tmp := openTestStore(t)
	path := filepath.Join(tmp, "mail.mbox")
	require.NoError(t, os.WriteFile(path, []byte("From alice@example.com Thu Mar  5 12:00:00 2026\nFrom: alice@example.com\nTo: bob@example.com\nSubject: kept\n\nBody.\n"), 0o600))
	_, err := ImportMbox(t.Context(), st, path, MboxImportOptions{Identifier: "alice@example.com"})
	require.NoError(t, err)
	src, err := st.GetOrCreateSource("mbox", "alice@example.com")
	require.NoError(t, err)
	listed, err := ReadMessageIDs(strings.NewReader("id:other@example.com"), true)
	require.NoError(t, err)

	plan, err := PlanMissingByMessageID(t.Context(), st, src.ID, listed, 1)

	require.NoError(t, err)
	assert.Equal(t, 1, plan.Live)
	assert.Equal(t, 1, plan.Unverifiable)
}

func TestReadMessageIDsRefusesOtherListingsAsNotmuch(t *testing.T) {
	_, err := ReadMessageIDs(strings.NewReader("id:a@example.com\nb@example.com\n"), true)
	require.ErrorContains(t, err, "not a notmuch listing")
}

func TestDeriveNotmuchIDsLeadingMboxFromLine(t *testing.T) {
	raw := []byte("From alice@example.com Thu Mar  5 12:00:00 2026\nFrom: alice@example.com\nSubject: hi\nMessage-ID: <caf\xe9@example.com>\n\nBody.\n")
	got := deriveNotmuchIDs(raw)
	assert.True(t, got.hasHeader)
	assert.Equal(t, "café@example.com", got.notmuchID)
}

func TestPlanMissingPlainListingKeepsLiteralIDPrefix(t *testing.T) {
	st, tmp := openTestStore(t)
	root := filepath.Join(tmp, "mail")
	email.Maildir(t, root)
	longLiteral := "id:" + strings.Repeat("a", 190) + "@example.com"
	raw := "From: alice@example.com\r\nTo: bob@example.com\r\nSubject: literal id prefix\r\nMessage-ID: <" + longLiteral + ">\r\n\r\nBody.\r\n"
	require.NoError(t, os.WriteFile(filepath.Join(root, "new", "kept"), []byte(raw), 0o600))
	_, err := ImportMaildir(t.Context(), st, root, MaildirImportOptions{Identifier: "alice@example.com"})
	require.NoError(t, err)
	src, err := st.GetOrCreateSource("maildir", "alice@example.com")
	require.NoError(t, err)
	listed, err := ReadMessageIDs(strings.NewReader(longLiteral+"\n"), false)
	require.NoError(t, err)

	plan, err := PlanMissingByMessageID(t.Context(), st, src.ID, listed, 1)

	require.NoError(t, err)
	assert.Equal(t, 1, plan.Live)
	assert.Zero(t, plan.Unverifiable)
	assert.Empty(t, plan.Missing)
}

func TestPlanMissingNotmuchCompressedAndBOMMaildir(t *testing.T) {
	require := require.New(t)
	st, tmp := openTestStore(t)
	root := filepath.Join(tmp, "mail")
	email.Maildir(t, root)

	// 1. Uncompressed BOM-prefixed message without Message-ID: raw bytes stay
	// unchanged on import, so notmuch's file SHA-1 matches the original file.
	bomNoID := append([]byte{0xef, 0xbb, 0xbf}, []byte("From: alice@example.com\r\nTo: bob@example.com\r\nSubject: bom-no-id\r\n\r\nBody.\r\n")...)
	require.NoError(os.WriteFile(filepath.Join(root, "new", "01-bom"), bomNoID, 0o600))

	// 2. Gzip-compressed message without Message-ID: decompressed bytes differ
	// from the on-disk compressed file, so mark-missing must treat it as
	// unverifiable rather than falsely marking it deleted.
	gzNoIDPlain := []byte("From: alice@example.com\r\nTo: bob@example.com\r\nSubject: gz-no-id\r\n\r\nBody.\r\n")
	var gzNoIDBuf bytes.Buffer
	gzw := gzip.NewWriter(&gzNoIDBuf)
	_, err := gzw.Write(gzNoIDPlain)
	require.NoError(err)
	require.NoError(gzw.Close())
	require.NoError(os.WriteFile(filepath.Join(root, "new", "02-gz-no-id"), gzNoIDBuf.Bytes(), 0o600))

	// 3. Gzip-compressed message with a normal Message-ID: verified via header.
	gzWithIDPlain := []byte("From: alice@example.com\r\nTo: bob@example.com\r\nSubject: gz-with-id\r\nMessage-ID: <gz-id@example.com>\r\n\r\nBody.\r\n")
	var gzWithIDBuf bytes.Buffer
	gzw2 := gzip.NewWriter(&gzWithIDBuf)
	_, err = gzw2.Write(gzWithIDPlain)
	require.NoError(err)
	require.NoError(gzw2.Close())
	require.NoError(os.WriteFile(filepath.Join(root, "new", "03-gz-with-id"), gzWithIDBuf.Bytes(), 0o600))

	_, err = ImportMaildir(t.Context(), st, root, MaildirImportOptions{Identifier: "alice@example.com"})
	require.NoError(err)
	src, err := st.GetOrCreateSource("maildir", "alice@example.com")
	require.NoError(err)

	// Complete notmuch listing using original on-disk file hashes.
	complete, err := ReadMessageIDs(strings.NewReader(strings.Join([]string{
		testNotmuchSHA1(bomNoID),
		testNotmuchSHA1(gzNoIDBuf.Bytes()),
		"id:gz-id@example.com",
	}, "\n")), true)
	require.NoError(err)

	plan, err := PlanMissingByMessageID(t.Context(), st, src.ID, complete, 1)
	require.NoError(err)
	assert.Equal(t, 3, plan.Live)
	assert.Equal(t, 1, plan.Unverifiable, "compressed Maildir without Message-ID must be unverifiable")
	assert.Empty(t, plan.Missing, "present compressed and BOM-prefixed mail must not be marked missing")
}
