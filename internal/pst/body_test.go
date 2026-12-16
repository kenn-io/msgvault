package pst

import (
	"bytes"
	"encoding/binary"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	pstlib "github.com/mooijtech/go-pst/v6/pkg"
	"github.com/mooijtech/go-pst/v6/pkg/properties"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDecodeBodyBytes(t *testing.T) {
	const text = "<p>Grüße, café</p>"
	longHead := "<head><style>" + strings.Repeat("a", 1500) + "</style></head>"

	tests := []struct {
		name             string
		data             string
		primaryCP        int32
		fallbackCP       int32
		isHTML           bool
		fallbackIsLocale bool
		want             string
	}{
		{
			name:             "UTF-8",
			data:             text,
			primaryCP:        65001,
			fallbackCP:       1252,
			isHTML:           true,
			fallbackIsLocale: true,
			want:             text,
		},
		{
			name:             "Windows-1252",
			data:             "<p>Gr\xfc\xdfe, caf\xe9</p>",
			primaryCP:        1252,
			isHTML:           true,
			fallbackIsLocale: true,
			want:             text,
		},
		{
			name:             "ISO-8859-1 uses WHATWG Windows-1252 superset",
			data:             "<p>\x93quoted\x94 caf\xe9</p>",
			primaryCP:        28591,
			isHTML:           true,
			fallbackIsLocale: true,
			want:             "<p>\u201cquoted\u201d café</p>",
		},
		{
			name:             "Cyrillic Windows-1251",
			data:             "<p>\xcf\xf0\xe8\xe2\xe5\xf2</p>",
			primaryCP:        1251,
			isHTML:           true,
			fallbackIsLocale: true,
			want:             "<p>Привет</p>",
		},
		{
			name:             "Shift_JIS under code page 932",
			data:             "<p>\x93\xfa\x96\x7b</p>",
			primaryCP:        932,
			isHTML:           true,
			fallbackIsLocale: true,
			want:             "<p>日本</p>",
		},
		{
			name:             "ISO-2022-JP under code page 50220",
			data:             "<p>\x1b$BF|K\\\x1b(B</p>",
			primaryCP:        50220,
			isHTML:           true,
			fallbackIsLocale: true,
			want:             "<p>日本</p>",
		},
		{
			name:             "HZ-GB-2312 under code page 52936",
			data:             "<p>~{VPND~}</p>",
			primaryCP:        52936,
			isHTML:           true,
			fallbackIsLocale: true,
			want:             "<p>中文</p>",
		},
		{
			name:             "US-ASCII label on valid UTF-8 bytes",
			data:             text,
			primaryCP:        20127,
			fallbackCP:       1252,
			isHTML:           true,
			fallbackIsLocale: true,
			want:             text,
		},
		{
			name:             "US-ASCII label on Windows-1252 bytes falls back to message code page",
			data:             "<p>caf\xe9</p>",
			primaryCP:        20127,
			fallbackCP:       1252,
			isHTML:           true,
			fallbackIsLocale: true,
			want:             "<p>café</p>",
		},
		{
			name:             "UTF-8 label on mislabeled Cyrillic with meta charset",
			data:             "<meta charset=\"windows-1251\"><p>\xcf\xf0\xe8\xe2\xe5\xf2</p>",
			primaryCP:        65001,
			fallbackCP:       1252,
			isHTML:           true,
			fallbackIsLocale: true,
			want:             "<meta charset=\"windows-1251\"><p>Привет</p>",
		},
		{
			name:             "missing primary code page honors HTML meta over machine-locale fallback",
			data:             "<meta http-equiv=\"Content-Type\" content=\"text/html; charset=windows-1251;\"><p>\xcf\xf0\xe8\xe2\xe5\xf2</p>",
			primaryCP:        0,
			fallbackCP:       1252,
			isHTML:           true,
			fallbackIsLocale: true,
			want:             "<meta http-equiv=\"Content-Type\" content=\"text/html; charset=windows-1251;\"><p>Привет</p>",
		},
		{
			name:             "missing primary code page honors HTML meta GBK even when bytes are valid UTF-8",
			data:             "<meta charset=gbk><p>\xc3\xa9\xcc\xa8</p>",
			primaryCP:        0,
			fallbackCP:       1252,
			isHTML:           true,
			fallbackIsLocale: true,
			want:             "<meta charset=gbk><p>茅台</p>",
		},
		{
			name:             "missing primary code page honors meta ISO-2022-JP",
			data:             "<meta charset=\"iso-2022-jp\"><p>\x1b$BF|K\\\x1b(B</p>",
			primaryCP:        0,
			fallbackCP:       1252,
			isHTML:           true,
			fallbackIsLocale: true,
			want:             "<meta charset=\"iso-2022-jp\"><p>日本</p>",
		},
		{
			name:             "missing primary code page preserves valid UTF-8 past 1024-byte ASCII head",
			data:             longHead + text,
			primaryCP:        0,
			fallbackCP:       1252,
			isHTML:           true,
			fallbackIsLocale: true,
			want:             longHead + text,
		},
		{
			name:             "missing primary code page falls back to message code page for legacy bytes",
			data:             "<p>\xcf\xf0\xe8\xe2\xe5\xf2</p>",
			primaryCP:        0,
			fallbackCP:       1251,
			isHTML:           true,
			fallbackIsLocale: true,
			want:             "<p>Привет</p>",
		},
		{
			name:             "unknown code page recovers via EnsureUTF8",
			data:             "<p>Gr\xfc\xdfe, caf\xe9</p>",
			primaryCP:        12345,
			isHTML:           true,
			fallbackIsLocale: true,
			want:             text,
		},
		{
			name:             "UTF-8 BOM stripped even under mismatched code page",
			data:             "\xef\xbb\xbf" + text,
			primaryCP:        1252,
			isHTML:           true,
			fallbackIsLocale: true,
			want:             text,
		},
		{
			name:             "UTF-16LE BOM stripped even without code page",
			data:             "\xff\xfe<\x00p\x00>\x00\xe9\x00",
			primaryCP:        0,
			isHTML:           true,
			fallbackIsLocale: true,
			want:             "<p>é",
		},
		{
			name:             "UTF-16BE BOM stripped even under wrong code page",
			data:             "\xfe\xff\x00<\x00p\x00>\x4e\x00",
			primaryCP:        1252,
			isHTML:           true,
			fallbackIsLocale: true,
			want:             "<p>\u4e00",
		},
		{
			name:             "UTF-16LE without BOM preserves character ending in zero low byte",
			data:             "<\x00p\x00>\x00\x00\x4e",
			primaryCP:        1200,
			isHTML:           true,
			fallbackIsLocale: true,
			want:             "<p>\u4e00",
		},
		{
			name:             "UTF-16LE trailing NUL trimmed after decoding",
			data:             "<\x00p\x00>\x00\x00\x00",
			primaryCP:        1200,
			isHTML:           true,
			fallbackIsLocale: true,
			want:             "<p>",
		},
		{
			name:             "UTF-16BE trailing NUL trimmed after decoding",
			data:             "\x00<\x00p\x00>\x00\x00",
			primaryCP:        1201,
			isHTML:           true,
			fallbackIsLocale: true,
			want:             "<p>",
		},
		{
			name:             "trailing NUL trimmed for UTF-8 and single-byte code pages",
			data:             "<p>caf\xe9</p>\x00",
			primaryCP:        1252,
			isHTML:           true,
			fallbackIsLocale: true,
			want:             "<p>café</p>",
		},
		{
			name:             "String8 plain body prefers primary message code page",
			data:             "\xcf\xf0\xe8\xe2\xe5\xf2",
			primaryCP:        1251,
			fallbackCP:       1252,
			isHTML:           false,
			fallbackIsLocale: false,
			want:             "Привет",
		},
		{
			name:             "String8 plain body without message code page uses non-locale Internet code page even on valid UTF-8 bytes",
			data:             "\xc3\xa9\xcc\xa8",
			primaryCP:        0,
			fallbackCP:       936,
			isHTML:           false,
			fallbackIsLocale: false,
			want:             "茅台",
		},
		{
			name:             "first meta charset wins when utf-8 precedes another meta",
			data:             "<meta charset=\"utf-8\"><meta charset=\"windows-1251\"><p>caf\xe9</p>",
			primaryCP:        0,
			fallbackCP:       1252,
			isHTML:           true,
			fallbackIsLocale: true,
			want:             "<meta charset=\"utf-8\"><meta charset=\"windows-1251\"><p>café</p>",
		},
		{
			name:             "fallback UTF-16LE code page decodes even when bytes are ASCII-range",
			data:             "<\x00p\x00>\x00",
			primaryCP:        0,
			fallbackCP:       1200,
			isHTML:           true,
			fallbackIsLocale: true,
			want:             "<p>",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := decodeBodyBytes([]byte(tc.data), tc.primaryCP, tc.fallbackCP, tc.isHTML, tc.fallbackIsLocale)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestReadPropertyBytes_BoundsAndErrors(t *testing.T) {
	t.Run("missing HeapOnNodeReader returns error", func(t *testing.T) {
		r := pstlib.PropertyReader{
			Property: pstlib.Property{ID: propIDHTML, Type: pstlib.PropertyTypeBinary},
		}
		_, err := readPropertyBytes(r, 1024, true)
		require.Error(t, err)
	})

	t.Run("negative size returns error instead of panicking", func(t *testing.T) {
		r := pstlib.PropertyReader{
			Property:         pstlib.Property{ID: propIDHTML, Type: pstlib.PropertyTypeBinary},
			HeapOnNodeReader: &pstlib.HeapOnNodeReader{TotalBlockSize: -1},
		}
		_, err := readPropertyBytes(r, 1024, true)
		require.Error(t, err)
	})

	t.Run("size exceeding limit returns ErrBodyTooLarge before reading", func(t *testing.T) {
		r := pstlib.PropertyReader{
			Property:         pstlib.Property{ID: propIDHTML, Type: pstlib.PropertyTypeBinary},
			HeapOnNodeReader: &pstlib.HeapOnNodeReader{TotalBlockSize: 500},
		}
		_, err := readPropertyBytes(r, 100, true)
		require.ErrorIs(t, err, ErrBodyTooLarge)
	})

	t.Run("truncated ReadAt returns error", func(t *testing.T) {
		// SectionReader claims 16 bytes over a 4-byte buffer -> ReadAt fails with EOF.
		short := io.NewSectionReader(bytes.NewReader([]byte("html")), 0, 16)
		r := pstlib.PropertyReader{
			Property:         pstlib.Property{ID: propIDHTML, Type: pstlib.PropertyTypeBinary},
			HeapOnNodeReader: pstlib.NewHeapOnNodeReader(pstlib.EncryptionTypeNone, *short),
		}
		_, err := readPropertyBytes(r, 1024, true)
		require.Error(t, err)
	})
}

func int32Prop(id uint16, val int32) pstlib.Property {
	var buf [4]byte
	binary.LittleEndian.PutUint32(buf[:], uint32(val))
	return pstlib.Property{ID: id, Type: pstlib.PropertyTypeInteger32, Data: buf[:]}
}

func bodyReader(id uint16, typ pstlib.PropertyType, payload []byte) pstlib.PropertyReader {
	sec := io.NewSectionReader(bytes.NewReader(payload), 0, int64(len(payload)))
	return pstlib.PropertyReader{
		Property:         pstlib.Property{ID: id, Type: typ},
		HeapOnNodeReader: pstlib.NewHeapOnNodeReader(pstlib.EncryptionTypeNone, *sec),
	}
}

func TestDecodeBodyReader_CodepageWiringAndExpansionLimit(t *testing.T) {
	msgWithBothCPs := &pstlib.Message{
		PropertyContext: &pstlib.PropertyContext{
			Properties: []pstlib.Property{
				int32Prop(propIDInternetCodepage, 1251), // Cyrillic
				int32Prop(propIDMessageCodepage, 1252),  // Western European
			},
		},
	}

	t.Run("binary HTML prefers PidTagInternetCodepage over PidTagMessageCodepage", func(t *testing.T) {
		r := bodyReader(propIDHTML, pstlib.PropertyTypeBinary, []byte("\xcf\xf0\xe8\xe2\xe5\xf2"))
		got, err := decodeBodyReader(r, msgWithBothCPs, true, 0, false)
		require.NoError(t, err)
		assert.Equal(t, "Привет", got)
	})

	t.Run("String8 body prefers PidTagMessageCodepage over PidTagInternetCodepage", func(t *testing.T) {
		r := bodyReader(propIDBody, pstlib.PropertyTypeString8, []byte("caf\xe9"))
		got, err := decodeBodyReader(r, msgWithBothCPs, false, 0, false)
		require.NoError(t, err)
		assert.Equal(t, "café", got)
	})

	t.Run("decoded UTF-8 expansion past limit returns ErrBodyTooLarge", func(t *testing.T) {
		// 6 raw Windows-1251 bytes ("Привет") fit under limit=8, but expand to 12 UTF-8 bytes.
		r := bodyReader(propIDHTML, pstlib.PropertyTypeBinary, []byte("\xcf\xf0\xe8\xe2\xe5\xf2"))
		got, err := decodeBodyReader(r, msgWithBothCPs, true, 8, true)
		require.ErrorIs(t, err, ErrBodyTooLarge)
		assert.Empty(t, got)
	})
}

func TestReadMessageBodies_ErrorsAndBudget(t *testing.T) {
	t.Run("non-email message returns ErrNotEmail", func(t *testing.T) {
		entry, err := ExtractMessage(&pstlib.Message{Identifier: 5, Properties: &properties.Appointment{}}, "Calendar", 0)
		require.ErrorIs(t, err, ErrNotEmail)
		assert.Nil(t, entry)
	})

	t.Run("empty HNID (ErrPropertyNoData) returns empty body without error", func(t *testing.T) {
		msg := &pstlib.Message{
			Identifier: 6,
			Properties: &properties.Message{},
			PropertyContext: &pstlib.PropertyContext{
				Properties: []pstlib.Property{
					{ID: propIDHTML, Type: pstlib.PropertyTypeBinary, HNID: 0},
				},
			},
		}
		entry, err := ExtractMessage(msg, "Inbox", 0)
		require.NoError(t, err)
		require.NotNil(t, entry)
		assert.Empty(t, entry.BodyHTML)
	})

	t.Run("unsupported property type returns error", func(t *testing.T) {
		msg := &pstlib.Message{
			Identifier: 7,
			Properties: &properties.Message{},
			PropertyContext: &pstlib.PropertyContext{
				Properties: []pstlib.Property{
					int32Prop(propIDHTML, 42),
				},
			},
		}
		entry, err := ExtractMessage(msg, "Inbox", 0)
		require.ErrorContains(t, err, "unsupported type")
		require.NotNil(t, entry)
		assert.Equal(t, "7", entry.EntryID)
	})

	t.Run("binary PidTagBody is rejected", func(t *testing.T) {
		var four [4]byte
		binary.LittleEndian.PutUint32(four[:], 1)
		msg := &pstlib.Message{
			Identifier: 8,
			Properties: &properties.Message{},
			PropertyContext: &pstlib.PropertyContext{
				Properties: []pstlib.Property{
					{ID: propIDBody, Type: pstlib.PropertyTypeBinary, Data: four[:]},
				},
			},
		}
		_, err := ExtractMessage(msg, "Inbox", 0)
		require.ErrorContains(t, err, "unsupported type")
	})

	t.Run("combined body text and HTML enforces remaining budget", func(t *testing.T) {
		text := "12345" // 5 bytes
		html := "<p>"   // 3 bytes; individually <= 6, combined 8 > 6
		msg := &pstlib.Message{
			Identifier: 9,
			Properties: &properties.Message{Body: &text, BodyHtml: &html},
		}
		entry, err := ExtractMessage(msg, "Inbox", 6)
		require.ErrorIs(t, err, ErrBodyTooLarge)
		require.NotNil(t, entry)
		assert.Equal(t, "9", entry.EntryID)

		// Exhausted remaining budget (remaining == 0) must not become unlimited.
		_, err = ExtractMessage(msg, "Inbox", 5)
		require.ErrorIs(t, err, ErrBodyTooLarge)
	})
}

func TestExtractMessage_32BitANSIString8Bodies(t *testing.T) {
	// 32-bit.pst's folder walker currently cannot decode ANSI folder names,
	// so open the PST and fetch its normal message node (0x200024) directly
	// to verify both PtypString8 body properties (0x1000 and 0x1013) decode.
	f, err := os.Open(filepath.Join("testdata", "32-bit.pst"))
	require.NoError(t, err)
	defer func() { _ = f.Close() }()

	pf, err := pstlib.New(f)
	require.NoError(t, err)
	defer pf.Cleanup()

	msg, err := pf.GetMessage(pstlib.Identifier(0x200024))
	require.NoError(t, err)

	entry, err := ExtractMessage(msg, "Inbox", 0)
	require.NoError(t, err)
	require.NotNil(t, entry)
	assert.NotEmpty(t, entry.BodyText, "PtypString8 PidTagBody (0x1000) should be extracted")
	assert.NotEmpty(t, entry.BodyHTML, "PtypString8 PidTagBodyHtml (0x1013) should be extracted")
	assert.Contains(t, strings.ToLower(entry.BodyHTML), "<html")
}
