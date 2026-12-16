package pst

import (
	"bytes"
	"io"
	"testing"

	pstlib "github.com/mooijtech/go-pst/v6/pkg"
	"github.com/mooijtech/go-pst/v6/pkg/properties"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDecodeHTMLBody(t *testing.T) {
	const text = "<p>Grüße, café</p>"
	for _, tc := range []struct {
		name     string
		codepage int32
		data     string
		want     string
	}{
		{"UTF-8", 65001, text, text},
		{"Windows-1252", 1252, "<p>Gr\xfc\xdfe, caf\xe9</p>", text},
		{"ISO-8859-1 superset", 28591, "<p>\x93caf\xe9\x94</p>", "<p>\u201ccafé\u201d</p>"},
		{"Cyrillic", 1251, "<p>\xcf\xf0\xe8\xe2\xe5\xf2</p>", "<p>Привет</p>"},
		{"Shift_JIS 932", 932, "<p>\x93\xfa\x96\x7b</p>", "<p>日本</p>"},
		{"ISO-2022-JP", 50220, "<p>\x1b$BF|K\\\x1b(B</p>", "<p>日本</p>"},
		{"HZ-GB-2312", 52936, "<p>~{VPND~}</p>", "<p>中文</p>"},
		{"ASCII on UTF-8", 20127, text, text},
		{"no code page", 0, text, text},
		{"unknown code page", 12345, "<p>Gr\xfc\xdfe, caf\xe9</p>", text},
		{"trailing NUL", 1252, "<p>caf\xe9</p>\x00", "<p>café</p>"},
		{"UTF-8 BOM", 1252, "\xef\xbb\xbf" + text, text},
		{"UTF-16LE BOM", 0, "\xff\xfe<\x00p\x00>\x00\xe9\x00", "<p>é"},
		{"UTF-16BE BOM", 1252, "\xfe\xff\x00<\x00p\x00>\x4e\x00", "<p>\u4e00"},
		{"UTF-16LE zero low byte", 1200, "<\x00p\x00>\x00\x00\x4e", "<p>\u4e00"},
		{"UTF-16LE trailing NUL", 1200, "<\x00p\x00>\x00\x00\x00", "<p>"},
		{"UTF-16BE trailing NUL", 1201, "\x00<\x00p\x00>\x00\x00", "<p>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, decodeHTMLBody([]byte(tc.data), tc.codepage))
		})
	}
}

func TestReadPropertyBytes_ErrorsAndBounds(t *testing.T) {
	t.Run("missing reader", func(t *testing.T) {
		_, err := readPropertyBytes(pstlib.PropertyReader{}, 1024)
		require.Error(t, err)
	})
	t.Run("negative size", func(t *testing.T) {
		r := pstlib.PropertyReader{HeapOnNodeReader: &pstlib.HeapOnNodeReader{TotalBlockSize: -1}}
		_, err := readPropertyBytes(r, 1024)
		require.Error(t, err)
	})
	t.Run("exceeds limit before read", func(t *testing.T) {
		r := pstlib.PropertyReader{HeapOnNodeReader: &pstlib.HeapOnNodeReader{TotalBlockSize: 500}}
		_, err := readPropertyBytes(r, 100)
		require.ErrorIs(t, err, ErrBodyTooLarge)
	})
	t.Run("truncated ReadAt", func(t *testing.T) {
		short := io.NewSectionReader(bytes.NewReader([]byte("html")), 0, 16)
		r := pstlib.PropertyReader{HeapOnNodeReader: pstlib.NewHeapOnNodeReader(pstlib.EncryptionTypeNone, *short)}
		_, err := readPropertyBytes(r, 1024)
		require.Error(t, err)
	})
	t.Run("non-email returns ErrNotEmail", func(t *testing.T) {
		entry, err := ExtractMessage(&pstlib.Message{Identifier: 5, Properties: &properties.Appointment{}}, "Calendar", 0)
		require.ErrorIs(t, err, ErrNotEmail)
		assert.Nil(t, entry)
	})
	t.Run("empty HNID is empty body", func(t *testing.T) {
		msg := &pstlib.Message{
			Identifier:      6,
			Properties:      &properties.Message{},
			PropertyContext: &pstlib.PropertyContext{Properties: []pstlib.Property{{ID: propIDHTML, Type: pstlib.PropertyTypeBinary}}},
		}
		entry, err := ExtractMessage(msg, "Inbox", 0)
		require.NoError(t, err)
		assert.Empty(t, entry.BodyHTML)
	})
}
