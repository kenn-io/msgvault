package emlx

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/mime"
)

// writePartial writes Messages/<num>.partial.emlx with the given MIME body
// and, for each entry in attachments, Attachments/<num>/<partID>/<name>.
// It returns the path of the .partial.emlx file.
func writePartial(t *testing.T, root string, num int, mime string, attachments map[string][]byte) string {
	t.Helper()
	msgDir := filepath.Join(root, "Messages")
	require.NoError(t, os.MkdirAll(msgDir, 0o755))
	path := filepath.Join(msgDir, fmt.Sprintf("%d.partial.emlx", num))
	data := fmt.Sprintf("%d\n%s", len(mime), mime)
	require.NoError(t, os.WriteFile(path, []byte(data), 0o600))

	for rel, content := range attachments {
		p := filepath.Join(root, "Attachments", strconv.Itoa(num), filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, content, 0o600))
	}
	return path
}

// unwrapped returns raw with all line breaks removed, so a base64 payload
// that Raw wraps at 76 characters can be compared against EncodeToString.
func unwrapped(raw []byte) string {
	return strings.NewReplacer("\r\n", "", "\n", "").Replace(string(raw))
}

// placeholderMIME builds a two-part multipart/mixed message the way Apple Mail
// writes a .partial.emlx: a text body followed by an attachment part whose
// content is replaced by an X-Apple-Content-Length header and an empty body.
func placeholderMIME(nl, boundary, filename string, contentLength int) string {
	lines := []string{
		"From: alice@example.com",
		"Subject: Invoice",
		"MIME-Version: 1.0",
		`Content-Type: multipart/mixed; boundary="` + boundary + `"`,
		"",
		"--" + boundary,
		"Content-Type: text/plain; charset=utf-8",
		"",
		"Please find the invoice attached.",
		"",
		"--" + boundary,
		"Content-Transfer-Encoding: base64",
		"Content-Disposition: attachment;",
		"\tfilename=\"" + filename + "\"",
		"Content-Type: application/pdf;",
		"\tname=\"" + filename + "\"",
		fmt.Sprintf("X-Apple-Content-Length: %d", contentLength),
		"",
		"",
		"--" + boundary + "--",
		"",
	}
	return strings.Join(lines, nl)
}

func TestParseFile_PartialRestoresAttachmentFromSiblingDir(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	pdf := []byte("%PDF-1.6\n%fake pdf content for testing\n")
	mime := placeholderMIME("\n", "=-boundary42", "report.pdf", 60)
	path := writePartial(t, t.TempDir(), 42, mime, map[string][]byte{
		"2/report.pdf": pdf,
	})

	msg, err := ParseFile(path, 1<<20)
	require.NoError(err)

	raw := string(msg.Raw)
	assert.NotContains(raw, "X-Apple-Content-Length", "placeholder header must be removed")
	assert.Contains(raw, base64.StdEncoding.EncodeToString(pdf), "attachment bytes must be inlined as base64")
	assert.Contains(raw, "Content-Transfer-Encoding: base64")
	assert.Contains(raw, "Please find the invoice attached.", "text part must be untouched")
	assert.Equal(1, msg.RestoredAttachments)
}

func TestParseFile_RestoredAttachmentEncoding(t *testing.T) {
	for _, encoding := range []string{"base64", "quoted-printable", "7bit", ""} {
		t.Run(encoding, func(t *testing.T) {
			require := require.New(t)
			content := []byte("Meeting notes: bring a pen.\n")
			raw := placeholderMIME("\n", "boundary", "notes.txt", len(content))
			header := ""
			if encoding != "" {
				header = "content-transfer-encoding:\n\t" + encoding + "\n"
			}
			raw = strings.Replace(raw, "Content-Transfer-Encoding: base64\n", header, 1)
			raw = strings.Replace(raw, "application/pdf", "text/plain", 1)
			path := writePartial(t, t.TempDir(), 3, raw, map[string][]byte{"2/notes.txt": content})
			msg, err := ParseFile(path, 1<<20)
			require.NoError(err)
			parsed, err := mime.Parse(msg.Raw)
			require.NoError(err)
			require.Len(parsed.Attachments, 1)
			assert.Equal(t, content, parsed.Attachments[0].Content)
		})
	}
}

func TestParseFile_PartialWithoutAttachmentsDirIsUnchanged(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	mime := placeholderMIME("\n", "=-b", "report.pdf", 60)
	path := writePartial(t, t.TempDir(), 7, mime, nil)

	msg, err := ParseFile(path, 1<<20)
	require.NoError(err)
	assert.Equal(mime, string(msg.Raw), "no Attachments/ dir: bytes must be untouched")
	assert.Equal(0, msg.RestoredAttachments)
}

func TestParseFile_PartialMissingFileKeepsPlaceholder(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	mime := placeholderMIME("\n", "=-b", "report.pdf", 60)
	// Attachments/7 exists but holds a file for a different part.
	path := writePartial(t, t.TempDir(), 7, mime, map[string][]byte{
		"3/other.bin": []byte("x"),
	})

	msg, err := ParseFile(path, 1<<20)
	require.NoError(err)
	assert.Equal(mime, string(msg.Raw), "missing file: part must stay a placeholder")
	assert.Equal(0, msg.RestoredAttachments)
}

func TestParseFile_FullEmlxNextToAttachmentsDirIsNotTouched(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	root := t.TempDir()
	mime := placeholderMIME("\n", "=-b", "report.pdf", 60)
	writePartial(t, root, 7, mime, map[string][]byte{"2/report.pdf": []byte("pdf")})
	// A full .emlx with the same number must never be rewritten.
	full := filepath.Join(root, "Messages", "7.emlx")
	require.NoError(os.WriteFile(full, []byte(fmt.Sprintf("%d\n%s", len(mime), mime)), 0o600))

	msg, err := ParseFile(full, 1<<20)
	require.NoError(err)
	assert.Equal(mime, string(msg.Raw))
	assert.Equal(0, msg.RestoredAttachments)
}

func TestParseFile_PartIndexCountsTopLevelChildrenNotLeaves(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	// mixed -> [ alternative(text/plain, text/html), application/pdf ]
	// Apple names the pdf's directory "2" (second child of the top-level
	// multipart), not "3" (third leaf).
	nl := "\n"
	lines := []string{
		"From: alice@example.com",
		"Subject: Invoice",
		`Content-Type: multipart/mixed; boundary="outer"`,
		"",
		"--outer",
		`Content-Type: multipart/alternative; boundary="inner"`,
		"",
		"--inner",
		"Content-Type: text/plain",
		"",
		"plain body",
		"--inner",
		"Content-Type: text/html",
		"",
		"<p>html body</p>",
		"--inner--",
		"--outer",
		"Content-Transfer-Encoding: base64",
		"Content-Disposition: attachment;",
		"\tfilename=\"invoice.pdf\"",
		"Content-Type: application/pdf",
		"X-Apple-Content-Length: 12",
		"",
		"",
		"--outer--",
		"",
	}
	mime := strings.Join(lines, nl)
	pdf := []byte("%PDF-nested")
	path := writePartial(t, t.TempDir(), 9, mime, map[string][]byte{
		"2/invoice.pdf": pdf,
	})

	msg, err := ParseFile(path, 1<<20)
	require.NoError(err)
	raw := string(msg.Raw)
	assert.Equal(1, msg.RestoredAttachments)
	assert.Contains(raw, base64.StdEncoding.EncodeToString(pdf))
	assert.Contains(raw, "<p>html body</p>", "nested parts must be untouched")
	assert.Contains(raw, "--inner--", "inner boundary must survive")
}

func TestParseFile_RestoresTwoAttachments(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	nl := "\n"
	part := func(name string, n int) []string {
		return []string{
			"--b",
			"Content-Transfer-Encoding: base64",
			"Content-Disposition: attachment;",
			"\tfilename=\"" + name + "\"",
			"Content-Type: application/pdf",
			fmt.Sprintf("X-Apple-Content-Length: %d", n),
			"",
			"",
		}
	}
	lines := []string{
		"From: a@example.com",
		`Content-Type: multipart/mixed; boundary="b"`,
		"",
		"--b",
		"Content-Type: text/html",
		"",
		"<p>two invoices</p>",
	}
	lines = append(lines, part("one.pdf", 10)...)
	lines = append(lines, part("two.pdf", 10)...)
	lines = append(lines, "--b--", "")
	mime := strings.Join(lines, nl)
	one, two := []byte("%PDF-one"), []byte("%PDF-two")
	path := writePartial(t, t.TempDir(), 11, mime, map[string][]byte{
		"2/one.pdf": one,
		"3/two.pdf": two,
	})

	msg, err := ParseFile(path, 1<<20)
	require.NoError(err)
	raw := string(msg.Raw)
	assert.Equal(2, msg.RestoredAttachments)
	assert.Contains(raw, base64.StdEncoding.EncodeToString(one))
	assert.Contains(raw, base64.StdEncoding.EncodeToString(two))
	assert.NotContains(raw, "X-Apple-Content-Length")
}

func TestParseFile_RestoresAfterPaddedOpeningDelimiter(t *testing.T) {
	part := func(delimiter, name string) []string {
		return []string{
			delimiter,
			"Content-Disposition: attachment; filename=\"" + name + "\"",
			"Content-Type: application/pdf",
			"X-Apple-Content-Length: 10",
			"",
			"",
		}
	}
	invoice, credit := []byte("%PDF-invoice"), []byte("%PDF-credit")
	for _, tc := range []struct{ name, nl, padding string }{
		{"space", "\n", " "},
		{"tab CRLF", "\r\n", "\t "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			padded := "--pair" + tc.padding
			lines := []string{
				"From: a@example.com",
				`Content-Type: multipart/mixed; boundary="pair"`,
				"",
				"--pair" + tc.padding,
				"Content-Type: text/plain",
				"",
				"two documents",
			}
			lines = append(lines, part("--pair", "invoice.pdf")...)
			lines = append(lines, part(padded, "credit.pdf")...)
			lines = append(lines, "--pair--", "")
			path := writePartial(t, t.TempDir(), 12, strings.Join(lines, tc.nl), map[string][]byte{
				"2/invoice.pdf": invoice,
				"3/credit.pdf":  credit,
			})

			msg, err := ParseFile(path, 1<<20)
			require.NoError(err)
			assert.Equal(2, msg.RestoredAttachments)
			assert.Contains(string(msg.Raw), base64.StdEncoding.EncodeToString(invoice))
			assert.Contains(string(msg.Raw), tc.nl+padded+tc.nl+"Content-Disposition")
			assert.Contains(string(msg.Raw), base64.StdEncoding.EncodeToString(credit))

			parts, err := splitParts(msg.Raw)
			require.NoError(err)
			assert.Len(parts, 5, "preamble, three parts and the closing delimiter")
		})
	}
}

func TestParseFile_PreservesCRLF(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	pdf := []byte("%PDF-crlf")
	mime := placeholderMIME("\r\n", "=-b", "report.pdf", 12)
	path := writePartial(t, t.TempDir(), 13, mime, map[string][]byte{
		"2/report.pdf": pdf,
	})

	msg, err := ParseFile(path, 1<<20)
	require.NoError(err)
	raw := string(msg.Raw)
	assert.Equal(1, msg.RestoredAttachments)
	assert.NotContains(strings.ReplaceAll(raw, "\r\n", ""), "\n", "every line ending must stay CRLF")
	assert.Contains(raw, base64.StdEncoding.EncodeToString(pdf)+"\r\n")
}

func TestParseFile_RestoresWithMixedLineEndings(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	// iCloud has delivered LF messages carrying a single header folded with
	// CRLF; the rest of the message must not be read as one long line.
	pdf := []byte("%PDF-mixed")
	raw := placeholderMIME("\n", "=-b", "report.pdf", 10)
	stamp := "X-JNJ: AAAA\r\n BBBB\r\n"
	raw = strings.Replace(raw, "MIME-Version: 1.0\n", "MIME-Version: 1.0\n"+stamp, 1)
	path := writePartial(t, t.TempDir(), 14, raw, map[string][]byte{
		"2/report.pdf": pdf,
	})

	msg, err := ParseFile(path, 1<<20)
	require.NoError(err)
	assert.Equal(1, msg.RestoredAttachments)
	got := string(msg.Raw)
	assert.Contains(got, stamp, "the CRLF-folded header must be kept byte for byte")
	assert.Contains(got, base64.StdEncoding.EncodeToString(pdf)+"\n--=-b--")
	assert.NotContains(strings.ReplaceAll(got, stamp, ""), "\r", "LF parts must not gain CRs")
	parsed, err := mime.Parse(msg.Raw)
	require.NoError(err)
	require.Len(parsed.Attachments, 1)
	assert.Equal(pdf, parsed.Attachments[0].Content)
}

func TestParseFile_PicksSingleFileWhenNameDiffers(t *testing.T) {
	// Apple may decode the filename differently than the raw header spells
	// it. The encoded spelling can be invalid on Windows or exceed the
	// filesystem's filename limit even when the decoded name is valid.
	for _, tt := range []struct{ name, encoded, cached string }{
		{"encoded", "=?utf-8?Q?Rechnung=5F1.pdf?=", "Rechnung_1.pdf"},
		{"long_encoded", "=?utf-8?Q?" + strings.Repeat("=61", 100) + ".pdf?=", strings.Repeat("a", 100) + ".pdf"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			pdf := []byte("%PDF-renamed")
			raw := placeholderMIME("\n", "=-b", tt.encoded, 12)
			path := writePartial(t, t.TempDir(), 15, raw, map[string][]byte{
				"2/" + tt.cached: pdf,
			})
			msg, err := ParseFile(path, 1<<20)
			require.NoError(err)
			require.NoError(msg.RestorationError)
			assert.Equal(1, msg.RestoredAttachments)
			parsed, err := mime.Parse(msg.Raw)
			require.NoError(err)
			require.Len(parsed.Attachments, 1)
			assert.Equal(pdf, parsed.Attachments[0].Content)
		})
	}
}

func TestParseFile_IgnoresFinderMetadataInPartDirectory(t *testing.T) {
	pdf := []byte("%PDF-1.6\n%fake pdf content\n")
	finder := []byte("synthetic Finder metadata")
	tests := []struct {
		name        string
		attachments map[string][]byte
		want        []byte // nil: the placeholder must stay
	}{
		{"only .DS_Store", map[string][]byte{"2/.DS_Store": finder}, nil},
		{"only AppleDouble", map[string][]byte{"2/._invoice.pdf": finder}, nil},
		{"exact name", map[string][]byte{
			"2/.DS_Store": finder, "2/._invoice.pdf": finder, "2/invoice.pdf": pdf,
		}, pdf},
		{"different name", map[string][]byte{
			"2/.DS_Store": finder, "2/._Invoice 7.pdf": finder, "2/Invoice 7.pdf": pdf,
		}, pdf},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			raw := placeholderMIME("\n", "=-b", "invoice.pdf", 60)
			path := writePartial(t, t.TempDir(), 7, raw, tt.attachments)

			msg, err := ParseFile(path, 1<<20)
			require.NoError(err)
			if tt.want == nil {
				assert.Equal(0, msg.RestoredAttachments)
				assert.Equal(raw, string(msg.Raw), "part must stay a placeholder")
				return
			}
			assert.Equal(1, msg.RestoredAttachments)
			parsed, err := mime.Parse(msg.Raw)
			require.NoError(err)
			require.Len(parsed.Attachments, 1)
			assert.Equal(tt.want, parsed.Attachments[0].Content)
		})
	}
}

func TestParseFile_RejectsPathTraversalInFilename(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	root := t.TempDir()
	// A file outside the Attachments/ tree that a hostile sender must never
	// be able to pull into the archive via the filename header.
	secret := []byte("-----BEGIN PRIVATE KEY----- not for you")
	require.NoError(os.WriteFile(filepath.Join(root, "secret.txt"), secret, 0o600))

	mime := placeholderMIME("\n", "=-b", "../../../secret.txt", 12)
	// Attachments/17 exists so the lookup runs, but the part directory holds
	// nothing, so the single-file fallback cannot kick in either.
	path := writePartial(t, root, 17, mime, nil)
	require.NoError(os.MkdirAll(filepath.Join(root, "Attachments", "17", "2"), 0o755))

	msg, err := ParseFile(path, 1<<20)
	require.NoError(err)
	assert.Equal(0, msg.RestoredAttachments)
	assert.NotContains(string(msg.Raw), base64.StdEncoding.EncodeToString(secret), "traversal filename must not read outside the part directory")
	assert.Contains(string(msg.Raw), "X-Apple-Content-Length", "placeholder must survive when nothing is restored")
}

func TestParseFile_SkipsAttachmentThatExceedsBudget(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	big := bytes.Repeat([]byte("x"), 4000)
	mime := placeholderMIME("\n", "=-b", "big.bin", 5334)
	path := writePartial(t, t.TempDir(), 19, mime, map[string][]byte{
		"2/big.bin": big,
	})

	// Budget covers the emlx itself plus a little, but not the 4000-byte file
	// once base64-encoded.
	msg, err := ParseFile(path, int64(len(mime))+1000)
	require.NoError(err)
	assert.Equal(0, msg.RestoredAttachments)
	assert.NotContains(unwrapped(msg.Raw), base64.StdEncoding.EncodeToString(big), "over-budget bytes must not be read")
	assert.Contains(string(msg.Raw), "X-Apple-Content-Length", "over-budget part must stay a placeholder")
	assert.Equal(mime, string(msg.Raw))
}

func TestParseFile_BudgetCountsCRLFEndings(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	big := bytes.Repeat([]byte("x"), 4000)
	raw := placeholderMIME("\r\n", "=-b", "big.bin", 5334)
	path := writePartial(t, t.TempDir(), 20, raw, map[string][]byte{
		"2/big.bin": big,
	})

	full, err := ParseFile(path, 1<<20)
	require.NoError(err)
	require.Equal(1, full.RestoredAttachments)

	// One byte less than the restored message needs, counting the CR that
	// ends each base64 line, must leave the placeholder in place.
	msg, err := ParseFile(path, int64(len(full.Raw))-1)
	require.NoError(err)
	assert.Equal(0, msg.RestoredAttachments)
	assert.Equal(raw, string(msg.Raw))
}

func TestReadAttachment_FileChangesAfterSizeCheck(t *testing.T) {
	for _, replace := range []bool{false, true} {
		t.Run(fmt.Sprintf("replace=%t", replace), func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			dir := filepath.Join(t.TempDir(), "Attachments", "1")
			partDir := filepath.Join(dir, "2")
			require.NoError(os.MkdirAll(partDir, 0700))
			path := filepath.Join(partDir, "notes.txt")
			require.NoError(os.WriteFile(path, []byte("note"), 0600))
			resolved, size, err := resolveAttachment(dir, "2", "notes.txt")
			require.NoError(err)
			require.Equal(int64(4), size)

			// A completed size check cannot prevent a later cache update.
			larger := bytes.Repeat([]byte("x"), 4096)
			if replace {
				replacement := filepath.Join(dir, "replacement")
				require.NoError(os.WriteFile(replacement, larger, 0600))
				require.NoError(os.Rename(replacement, path))
			} else {
				require.NoError(os.WriteFile(path, larger, 0600))
			}
			content, err := readAttachment(dir, resolved, 8)
			require.NoError(err)
			require.Len(content, 9, "read only the budget plus one overflow byte")
			assert.Equal(bytes.Repeat([]byte("x"), 9), content, "read only the budget plus one overflow byte")

			require.NoError(os.WriteFile(path, []byte("12345678"), 0600))
			content, err = readAttachment(dir, resolved, 8)
			require.NoError(err)
			assert.Equal([]byte("12345678"), content, "an attachment that fits is read in full")
		})
	}
}

func TestParseFile_RestoresFirstAttachmentAndSkipsSecondWhenBudgetRunsOut(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	nl := "\n"
	part := func(name string, n int) []string {
		return []string{
			"--b",
			"Content-Transfer-Encoding: base64",
			"Content-Disposition: attachment;",
			"\tfilename=\"" + name + "\"",
			"Content-Type: application/octet-stream",
			fmt.Sprintf("X-Apple-Content-Length: %d", n),
			"",
			"",
		}
	}
	lines := []string{
		"From: a@example.com",
		`Content-Type: multipart/mixed; boundary="b"`,
		"",
		"--b",
		"Content-Type: text/plain",
		"",
		"two files",
	}
	lines = append(lines, part("one.bin", 1334)...)
	lines = append(lines, part("two.bin", 1334)...)
	lines = append(lines, "--b--", "")
	mime := strings.Join(lines, nl)
	one := bytes.Repeat([]byte("1"), 1000)
	two := bytes.Repeat([]byte("2"), 1000)
	path := writePartial(t, t.TempDir(), 21, mime, map[string][]byte{
		"2/one.bin": one,
		"3/two.bin": two,
	})

	// Room for one encoded file (~1370 bytes) but not two.
	msg, err := ParseFile(path, int64(len(mime))+2000)
	require.NoError(err)
	assert.Equal(1, msg.RestoredAttachments)
	assert.Contains(unwrapped(msg.Raw), base64.StdEncoding.EncodeToString(one))
	assert.NotContains(unwrapped(msg.Raw), base64.StdEncoding.EncodeToString(two))
	assert.Equal(1, strings.Count(string(msg.Raw), "X-Apple-Content-Length"), "second part keeps its placeholder")
}

func TestFindBoundary_ToleratesWhitespaceAroundEquals(t *testing.T) {
	assert := assert.New(t)
	for _, tc := range []struct{ header, want string }{
		{`Content-Type: multipart/mixed; boundary="=-b"`, "=-b"},
		{`Content-Type: multipart/mixed; name="boundary=wrong"; boundary="=-b"`, "=-b"},
		{`Content-Type: multipart/mixed; boundary=plain`, "plain"},
		{`Content-Type: multipart/mixed; boundary = "spaced"`, "spaced"},
		{`Content-Type: multipart/mixed; boundary= tab`, "tab"},
		{`Content-Type: multipart/mixed; charset=utf-8; BOUNDARY="upper"`, "upper"},
	} {
		assert.Equal(tc.want, findBoundary([]string{tc.header}), tc.header)
	}
}

func TestParseFile_NestedCachedAttachment(t *testing.T) {
	raw := "Content-Type: multipart/alternative; boundary=a\r\n\r\n--a\r\nContent-Type: text/plain\r\n\r\nplain\r\n--a\r\n" +
		placeholderMIME("\n", "inner", "invoice.pdf", 7) + "\r\n--a--\r\n"
	path := writePartial(t, t.TempDir(), 1, raw, map[string][]byte{"2.2/invoice.pdf": []byte("invoice")})
	msg, err := ParseFile(path, 1<<20)
	require.NoError(t, err)
	require.Equal(t, 1, msg.RestoredAttachments)
	assert.Equal(t, "2.2", msg.RestorationParts[0].Key)
	assert.Contains(t, string(msg.Raw), "aW52b2ljZQ==\n--inner--")
	assert.True(t, bytes.HasSuffix(msg.Raw, []byte("\r\n--a--\r\n")))
}

func TestParseFile_AttachedMessageAndQuotedBoundary(t *testing.T) {
	const wrapper = "Content-Type: message/rfc822\r\n\r\n"
	for _, tc := range []struct{ name, wrapper, boundary, key string }{
		{"quoted space", "", "inner boundary", "1.2"},
		{"attached email", wrapper, "inner", "1.2"},
		{"email inside attached email", wrapper + wrapper, "inner", "1.1.2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := "Content-Type: multipart/mixed; boundary=outer\r\n\r\n--outer\r\n" + tc.wrapper +
				placeholderMIME("\r\n", tc.boundary, "invoice.pdf", 7) + "\r\n--outer--\r\n"
			path := writePartial(t, t.TempDir(), 1, raw, map[string][]byte{tc.key + "/invoice.pdf": []byte("invoice")})
			msg, err := ParseFile(path, 1<<20)
			require.NoError(t, err)
			require.Equal(t, 1, msg.RestoredAttachments)
			assert.Equal(t, tc.key, msg.RestorationParts[0].Key)
			assert.Contains(t, string(msg.Raw), tc.wrapper+"From: alice@example.com")
			assert.Contains(t, string(msg.Raw), "aW52b2ljZQ==")
		})
	}
}

func TestCountPlaceholdersIgnoresMessageText(t *testing.T) {
	const text = "Content-Type: text/plain\n\nX-Apple-Content-Length: 42\n"
	assert.Zero(t, CountPlaceholders([]byte(text)))
	assert.Zero(t, CountPlaceholders([]byte("Content-Type: multipart/mixed; boundary=b\n\n--b\n"+text+"--b--\nX-Apple-Content-Length: 9\n")))
}

func TestAttachedMessageSingleAttachment(t *testing.T) {
	const raw = "Content-Type: multipart/mixed; boundary=b\r\n\r\n--b\r\nContent-Type: message/rfc822\r\n\r\nFrom: alice@example.com\r\nContent-Type: application/pdf\r\nX-Apple-Content-Length: 7\r\n\r\n--b--\r\n"
	path := writePartial(t, t.TempDir(), 1, raw, map[string][]byte{"1.1/invoice.pdf": []byte("invoice")})
	msg, err := ParseFile(path, 1<<20)
	require.NoError(t, err)
	require.Equal(t, 1, msg.RestoredAttachments)
	assert.Equal(t, "1.1", msg.RestorationParts[0].Key)
	assert.Equal(t, strings.Replace(raw, "X-Apple-Content-Length: 7\r\n\r\n", "Content-Transfer-Encoding: base64\r\n\r\naW52b2ljZQ==\r\n", 1), string(msg.Raw))
	other := strings.Replace(raw, "application/pdf", "image/png", 1)
	_, err = MergeAttachments([]byte(raw), msg.Raw, []byte(other), msg.RestorationParts, 1<<20, nil, nil)
	require.ErrorContains(t, err, "incompatible EMLX part")
}

func TestEmptyCacheKeepsPlaceholder(t *testing.T) {
	raw := placeholderMIME("\n", "inner", "invoice.pdf", 7)
	path := writePartial(t, t.TempDir(), 1, raw, map[string][]byte{"2/invoice.pdf": {}})
	msg, err := ParseFile(path, 1<<20)
	require.NoError(t, err)
	assert.Zero(t, msg.RestoredAttachments)
	assert.Equal(t, []RestorationPart{{Key: "2", State: RestorationMissing}}, msg.RestorationParts)
	assert.Equal(t, raw, string(msg.Raw))
}

func TestNestedMessageBoundaryAfterHeaders(t *testing.T) {
	const wrapper = "Content-Type: message/rfc822\n\n"
	raw := strings.Repeat(wrapper, 128) + "Content-Type: multipart/mixed; boundary=b\n--b--\n\n--b\nX-Apple-Content-Length: 7\n\n--b--\n"
	assert.Equal(t, int64(1), CountPlaceholders([]byte(raw)))
}
