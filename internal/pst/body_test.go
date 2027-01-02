package pst

import (
	"bytes"
	"encoding/binary"
	"io"
	"strings"
	"testing"

	pstlib "github.com/mooijtech/go-pst/v6/pkg"
	"github.com/mooijtech/go-pst/v6/pkg/properties"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/text/encoding/japanese"
)

func TestDecodeHTMLBody(t *testing.T) {
	want := "<meta charset=windows-1252>" + strings.Repeat("こんにちは世界。今日はいい天気ですね。", 10)
	body, err := japanese.ShiftJIS.NewEncoder().String(want)
	require.NoError(t, err)
	const text = "<p>Grüße, café</p>"
	for _, tc := range []struct {
		name     string
		codepage int32
		data     string
		want     string
	}{
		{"default meta without code page", 0, body, want},
		{"missing code page", 0, "<meta charset=koi8-r>\xf0\xd2\xc9\xd7\xc5\xd4\x00", "<meta charset=koi8-r>Привет"},
		{"unknown code page", 12345, "<meta charset=koi8-r>\xf0\xd2\xc9\xd7\xc5\xd4", "<meta charset=koi8-r>Привет"},
		{"code page wins", 1251, "<meta charset=koi8-r>\xcf\xf0\xe8\xe2\xe5\xf2", "<meta charset=koi8-r>Привет"},
		{"ASCII escape sequences", 0, "<meta charset=iso-2022-jp>\x1b$BF|K\\\x1b(B", "<meta charset=iso-2022-jp>日本"},
		{"stale meta", 0, "<meta charset=koi8-r>Привет\x00", "<meta charset=koi8-r>Привет"},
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
	t.Run("unsupported HTML property type returns error with metadata", func(t *testing.T) {
		msg := &pstlib.Message{
			Identifier:      7,
			Properties:      &properties.Message{},
			PropertyContext: &pstlib.PropertyContext{Properties: []pstlib.Property{{ID: propIDHTML, Type: pstlib.PropertyTypeInteger32, Data: []byte{1, 0, 0, 0}}}},
		}
		entry, err := ExtractMessage(msg, "Inbox", 0)
		require.Error(t, err)
		require.NotNil(t, entry)
		assert.Equal(t, "7", entry.EntryID)
	})
	t.Run("empty Unicode HTML property is empty body", func(t *testing.T) {
		msg := &pstlib.Message{
			Identifier:      8,
			Properties:      &properties.Message{},
			PropertyContext: &pstlib.PropertyContext{Properties: []pstlib.Property{{ID: propIDHTML, Type: pstlib.PropertyTypeString, Data: []byte{0, 0}}}},
		}
		entry, err := ExtractMessage(msg, "Inbox", 0)
		require.NoError(t, err)
		assert.Empty(t, entry.BodyHTML)
	})
}

func TestHTMLCodepage_MessageFallback(t *testing.T) {
	cpProp := func(id uint16, cp int32) pstlib.Property {
		return pstlib.Property{
			ID:   id,
			Type: pstlib.PropertyTypeInteger32,
			Data: binary.LittleEndian.AppendUint32(nil, uint32(cp)),
		}
	}
	msgWith := func(internetCP, messageCP int32) *pstlib.Message {
		var props []pstlib.Property
		if internetCP != 0 {
			props = append(props, cpProp(propIDInternetCodepage, internetCP))
		}
		if messageCP != 0 {
			props = append(props, cpProp(propIDMessageCodepage, messageCP))
		}
		return &pstlib.Message{PropertyContext: &pstlib.PropertyContext{Properties: props}}
	}

	for _, tc := range []struct {
		name       string
		internetCP int32
		messageCP  int32
		data       string
		want       string
	}{
		{"message CP ISO-2022-JP", 0, 50220, "<p>\x1b$BF|K\\\x1b(B</p>", "<p>日本</p>"},
		{"message CP HZ-GB-2312", 0, 52936, "<p>~{VPND~}</p>", "<p>中文</p>"},
		{"message CP UTF-16LE without BOM", 0, 1200, "<\x00p\x00>\x00\xe9\x00", "<p>é"},
		{"message CP UTF-16BE without BOM", 0, 1201, "\x00<\x00p\x00>\x4e\x00", "<p>\u4e00"},
		{"message CP 1252 preserves valid UTF-8", 0, 1252, "<p>café</p>", "<p>café</p>"},
		{"message CP 1252 decodes invalid UTF-8", 0, 1252, "<p>caf\xe9</p>", "<p>café</p>"},
		{"internet CP beats message CP", 65001, 50220, "<p>\x1b$BF|K\\\x1b(B</p>", "<p>\x1b$BF|K\\\x1b(B</p>"},
		{"UTF-8 BOM beats message CP", 0, 1200, "\xef\xbb\xbf<p>café</p>", "<p>café</p>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := []byte(tc.data)
			got := decodeHTMLBody(data, htmlCodepage(msgWith(tc.internetCP, tc.messageCP), data))
			assert.Equal(t, tc.want, got)
		})
	}
}
