package mime

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParse_FlowedText(t *testing.T) {
	const (
		fixed      = `text/plain; charset=utf-8; format=fixed`
		flowed     = `text/plain; charset=utf-8; format=flowed`
		flowedDel  = `text/plain; charset=utf-8; format=flowed; delsp=yes`
		upperParam = `text/plain; charset=utf-8; Format=Flowed; DelSp=Yes`
	)
	for _, tc := range []struct {
		name        string
		contentType string
		body        string
		want        string
	}{
		{"delsp joins a split URL", flowedDel, "See https://example.org/reser=20\r\nvation\r\nRegards\r\n", "See https://example.org/reservation\r\nRegards\r\n"},
		{"parameters ignore case", upperParam, "reser=20\r\nvation\r\n", "reservation\r\n"},
		{"delsp deletes only one space", flowedDel, "two =20\r\nwords\r\n", "two words\r\n"},
		{"default keeps the space", flowed, "one=20\r\ntwo=20\r\nthree\r\nfour\r\n", "one two three\r\nfour\r\n"},
		{"fixed is unchanged", fixed, "reser=20\r\nvation\r\n stuffed\r\n", "reser \r\nvation\r\n stuffed\r\n"},
		{"no format is unchanged", `text/plain; charset=utf-8`, "reser=20\r\nvation\r\n", "reser \r\nvation\r\n"},
		{"space-stuffing is removed", flowed, " From here\r\n  indented\r\nsoft=20\r\n >wrap\r\n", "From here\r\n indented\r\nsoft >wrap\r\n"},
		{"signature separator stays on its own line", flowedDel, "Regards=20\r\n--=20\r\nAlice\r\n", "Regards\r\n-- \r\nAlice\r\n"},
		{"quoted signature separator", flowed, "> Regards\r\n> --=20\r\n> Alice\r\n", "> Regards\r\n> -- \r\n> Alice\r\n"},
		{"quoted lines join under one marker", flowed, "> one=20\r\n> two\r\n> three\r\n", "> one two\r\n> three\r\n"},
		{"quote depth change ends the paragraph", flowedDel, ">> inner=20\r\n> outer=20\r\nreply\r\n", ">> inner\r\n> outer\r\nreply\r\n"},
		{"blank line ends the paragraph", flowed, "Hello=20\r\n\r\nNext\r\n", "Hello \r\n\r\nNext\r\n"},
		{"soft break at the end", flowed, "last=20\r\n", "last \r\n"},
		{"trailing space without a line ending is kept", flowedDel, "soft=20\r\nwrap\r\nlast=20", "softwrap\r\nlast "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg := parseEmail(t, emailOptions{
				ContentType: tc.contentType,
				Headers:     map[string]string{"Content-Transfer-Encoding": "quoted-printable"},
				Body:        tc.body,
			})
			assert.Equal(t, tc.want, msg.GetBodyText())
		})
	}
}

func TestParse_FlowedTextLeavesAttachmentBytes(t *testing.T) {
	msg := mustParse(t, []byte("From: sender@example.com\r\n"+
		"Content-Type: multipart/mixed; boundary=b\r\n\r\n"+
		"--b\r\nContent-Type: text/plain; format=flowed; delsp=yes\r\n\r\nbo \r\ndy\r\n"+
		"--b\r\nContent-Type: text/plain; format=flowed; delsp=yes\r\n"+
		"Content-Disposition: attachment; filename=notes.txt\r\n\r\nno \r\ntes\r\n"+
		"--b--\r\n"))

	assert.Equal(t, "body", msg.GetBodyText())
	require.Len(t, msg.Attachments, 1)
	assert.Equal(t, "no \r\ntes", string(msg.Attachments[0].Content))
}

func TestParse_FlowedMultipartKeepsFinalSpace(t *testing.T) {
	// The CRLF before the closing boundary belongs to the boundary, so the
	// decoded part ends in a space with no line break after it.
	msg := mustParse(t, []byte("From: sender@example.com\r\n"+
		"Content-Type: multipart/mixed; boundary=B\r\n\r\n"+
		"--B\r\nContent-Type: text/plain; charset=utf-8; format=flowed; delsp=yes\r\n"+
		"Content-Transfer-Encoding: quoted-printable\r\n\r\n"+
		"reser=20\r\nvation\r\nlast=20\r\n--B--\r\n"))

	assert.Equal(t, "reservation\r\nlast ", msg.GetBodyText())
}
