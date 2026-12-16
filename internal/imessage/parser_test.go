package imessage

import (
	"encoding/binary"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"howett.net/plist"
)

func TestAppleTimestampToTime(t *testing.T) {
	tests := []struct {
		name     string
		ts       int64
		wantYear int
		wantZero bool
	}{
		{
			name:     "zero returns zero time",
			ts:       0,
			wantZero: true,
		},
		{
			name:     "nanoseconds - 2024-01-01",
			ts:       725760000000000000, // 2024-01-01 00:00:00 UTC in Apple nanoseconds
			wantYear: 2024,
		},
		{
			name:     "seconds - 2024-01-01",
			ts:       725760000, // 2024-01-01 00:00:00 UTC in Apple seconds
			wantYear: 2024,
		},
		{
			name:     "nanoseconds - 2020-06-15",
			ts:       613872000000000000, // 2020-06-15 in Apple nanoseconds
			wantYear: 2020,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := appleTimestampToTime(tt.ts)
			if tt.wantZero {
				assert.True(t, got.IsZero(), "expected zero time, got %v", got)
				return
			}
			assert.Equal(t, tt.wantYear, got.Year(), "year (time: %v)", got)
		})
	}
}

// Rejecting sentinels and calendar overflow protects archive and cache dates.
func TestAppleTimestampToTimeArchiveDates(t *testing.T) {
	tests := []struct {
		name string
		ts   int64
		want string // empty means no date
	}{
		{"minimum sentinel", math.MinInt64, ""},
		{"maximum sentinel", math.MaxInt64, ""},
		{"minimum adjacent nanoseconds", math.MinInt64 + 1, "1708-09-22T00:12:43.145224193Z"},
		{"maximum adjacent nanoseconds", math.MaxInt64 - 1, "2293-04-11T23:47:16.854775806Z"},
		{"zero", 0, ""},
		{"negative seconds", -1, "2000-12-31T23:59:59Z"},
		{"negative nanosecond fraction", -978307200123456789, "1969-12-31T23:59:59.876543211Z"},
		{"positive nanosecond fraction", 725760000123456789, "2024-01-01T00:00:00.123456789Z"},
		{"positive seconds threshold", 1000000000000, ""},
		{"positive nanoseconds threshold", 1000000000001, "2001-01-01T00:16:40.000000001Z"},
		{"negative seconds threshold", -1000000000000, ""},
		{"negative nanoseconds threshold", -1000000000001, "2000-12-31T23:43:19.999999999Z"},
		{"Go zero instant", -63113904000, ""},
		{"first nonzero supported second", -63113903999, "0001-01-01T00:00:01Z"},
		{"before supported calendar", -63113904001, ""},
		{"last supported second", 252423993599, "9999-12-31T23:59:59Z"},
		{"after supported calendar", 252423993600, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := appleTimestampToTime(tt.ts)
			if tt.want == "" {
				assert.True(t, got.IsZero(), "got %v", got)
				return
			}
			want, err := time.Parse(time.RFC3339Nano, tt.want)
			require.NoError(t, err)
			assert.Equal(t, want, got)
		})
	}
}

// Every nonzero conversion must fit the archive's calendar and JSON dates.
func FuzzAppleTimestampToTimeArchiveRange(f *testing.F) {
	for _, ts := range []int64{math.MinInt64, math.MaxInt64, 0, -63113904001, 252423993600, -978307200123456789, math.MinInt64 + 1, math.MaxInt64 - 1} {
		f.Add(ts)
	}
	f.Fuzz(func(t *testing.T, ts int64) {
		got := appleTimestampToTime(ts)
		if ts == math.MinInt64 || ts == math.MaxInt64 || ts == 0 {
			assert.True(t, got.IsZero(), "sentinel %d became %v", ts, got)
		} else if !got.IsZero() {
			assert.GreaterOrEqual(t, got.Year(), 1)
			assert.LessOrEqual(t, got.Year(), 9999)
			_, err := got.MarshalJSON()
			assert.NoError(t, err, "timestamp %d became %v", ts, got)
		}
	})
}

func TestTimeToAppleTimestamp(t *testing.T) {
	// 2024-01-01 00:00:00 UTC
	tm := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)

	// In seconds
	gotSec := timeToAppleTimestamp(tm, false)
	assert.Equal(t, int64(725760000), gotSec, "seconds")

	// In nanoseconds
	gotNano := timeToAppleTimestamp(tm, true)
	assert.Equal(t, int64(725760000000000000), gotNano, "nanoseconds")
	assert.Equal(t, int64(math.MaxInt64), timeToAppleTimestamp(time.Date(2400, 1, 1, 0, 0, 0, 0, time.UTC), true))
	assert.Equal(t, int64(math.MinInt64), timeToAppleTimestamp(time.Date(1600, 1, 1, 0, 0, 0, 0, time.UTC), true))
}

func TestRoundTripTimestamp(t *testing.T) {
	original := time.Date(2024, 6, 15, 12, 30, 45, 0, time.UTC)

	// Round trip through nanoseconds
	appleNano := timeToAppleTimestamp(original, true)
	recovered := appleTimestampToTime(appleNano)
	assert.True(t, recovered.Equal(original), "nanosecond round trip: got %v, want %v", recovered, original)

	// Round trip through seconds (loses sub-second precision)
	appleSec := timeToAppleTimestamp(original, false)
	recoveredSec := appleTimestampToTime(appleSec)
	expected := time.Date(2024, 6, 15, 12, 30, 45, 0, time.UTC)
	assert.True(t, recoveredSec.Equal(expected), "second round trip: got %v, want %v", recoveredSec, expected)
}

func TestResolveHandle(t *testing.T) {
	tests := []struct {
		name            string
		handleID        string
		wantPhone       string
		wantEmail       string
		wantDisplayName string
	}{
		{
			name:      "email address",
			handleID:  "John@Example.com",
			wantEmail: "john@example.com",
		},
		{
			name:      "US phone with +1",
			handleID:  "+15551234567",
			wantPhone: "+15551234567",
		},
		{
			name:      "US phone 10 digits",
			handleID:  "5551234567",
			wantPhone: "+15551234567",
		},
		{
			name:      "US phone with formatting",
			handleID:  "(555) 123-4567",
			wantPhone: "+15551234567",
		},
		{
			name:      "US phone 11 digits with 1",
			handleID:  "15551234567",
			wantPhone: "+15551234567",
		},
		{
			name:      "international phone",
			handleID:  "+447911123456",
			wantPhone: "+447911123456",
		},
		{
			name: "empty string",
		},
		{
			name:            "short code (not a phone)",
			handleID:        "12345",
			wantDisplayName: "12345",
		},
		{
			name:            "handle with prefix falls to raw handle",
			handleID:        "p:+1555123",
			wantPhone:       "",
			wantDisplayName: "p:+1555123",
		},
		{
			name:            "system handle without digits",
			handleID:        "system",
			wantDisplayName: "system",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotPhone, gotEmail, gotDisplay := resolveHandle(tt.handleID)
			assert.Equal(t, tt.wantPhone, gotPhone, "phone")
			assert.Equal(t, tt.wantEmail, gotEmail, "email")
			assert.Equal(t, tt.wantDisplayName, gotDisplay, "displayName")
		})
	}
}

// makeAttributedBodyBlob builds a minimal NSKeyedArchiver binary plist blob
// equivalent to an NSAttributedString with the given text.
func makeAttributedBodyBlob(text string) []byte {
	archive := struct {
		Archiver string               `plist:"$archiver"`
		Version  uint64               `plist:"$version"`
		Top      map[string]plist.UID `plist:"$top"`
		Objects  []any                `plist:"$objects"`
	}{
		Archiver: "NSKeyedArchiver",
		Version:  100000,
		Top:      map[string]plist.UID{"root": 1},
		Objects: []any{
			"$null",
			map[string]any{
				"$class":    plist.UID(3),
				"NS.string": plist.UID(2),
			},
			text,
			map[string]any{
				"$classname": "NSAttributedString",
				"$classes":   []string{"NSAttributedString", "NSObject"},
			},
		},
	}
	data, err := plist.Marshal(archive, plist.BinaryFormat)
	if err != nil {
		panic("makeAttributedBodyBlob: " + err.Error())
	}
	return data
}

// streamtypedPrefix is the NSArchiver header, NSAttributedString class
// hierarchy, and NSString marker that precede the text length in chat.db.
const streamtypedPrefix = "\x04\x0bstreamtyped\x81\xe8\x03\x84\x01@\x84\x84\x84" +
	"\x12NSAttributedString" +
	"\x00\x84\x84\x08NSObject\x00\x85\x92\x84\x84\x84\x08NSString\x01\x94" +
	"\x84\x01+"

// makeStreamtypedBlob builds an NSArchiver "streamtyped" blob containing
// an NSAttributedString with the given text. The length uses typedstream
// integer encoding: one byte below 128, else 0x81 with a 2-byte or 0x82 with
// a 4-byte little-endian value. Attribute runs follow the text in real blobs,
// starting with 0x86.
func makeStreamtypedBlob(text string) []byte {
	buf := []byte(streamtypedPrefix)
	switch n := len(text); {
	case n < 128:
		buf = append(buf, byte(n))
	case n <= math.MaxUint16:
		buf = append(buf, 0x81)
		buf = binary.LittleEndian.AppendUint16(buf, uint16(n))
	default:
		buf = append(buf, 0x82)
		buf = binary.LittleEndian.AppendUint32(buf, uint32(n))
	}
	buf = append(buf, text...)
	return append(buf, 0x86)
}

func TestExtractAttributedBodyText(t *testing.T) {
	// Build a test string > 127 bytes to exercise multi-byte length encoding.
	longText := "This message is longer than one hundred and twenty-seven bytes " +
		"to exercise the multi-byte length encoding path in streamtyped format parsing. " +
		"Extra padding here."
	text146 := strings.Repeat("Synthetic ", 14) + "sample"
	accented300 := strings.Repeat("é", 150)
	text70000 := strings.Repeat("Synthetic ", 7000)

	tests := []struct {
		name  string
		input []byte
		want  string
	}{
		{"nil blob", nil, ""},
		{"empty blob", []byte{}, ""},
		{"invalid plist", []byte("not a plist"), ""},
		{"plain ASCII message", makeAttributedBodyBlob("Hello from iMessage"), "Hello from iMessage"},
		{"unicode and emoji", makeAttributedBodyBlob("Hey! \xf0\x9f\x98\x8a"), "Hey! \xf0\x9f\x98\x8a"},
		{"multiline", makeAttributedBodyBlob("Line one\nLine two"), "Line one\nLine two"},
		{"streamtyped short", makeStreamtypedBlob("Hello world"), "Hello world"},
		{"streamtyped long", makeStreamtypedBlob("This is a longer message that tests multi-byte length encoding and should work correctly"), "This is a longer message that tests multi-byte length encoding and should work correctly"},
		{"streamtyped multi-byte length >127", makeStreamtypedBlob(longText), longText},
		// 0x81 0x92 0x00 is the 146-byte length prefix seen in a real chat.db blob.
		{"streamtyped 146-byte length", []byte(streamtypedPrefix + "\x81\x92\x00" + text146 + "\x86"), text146},
		// 0x012c is 300; the old parser read only the low byte and kept 44 bytes.
		{"streamtyped 300-byte non-ASCII", []byte(streamtypedPrefix + "\x81\x2c\x01" + accented300 + "\x86"), accented300},
		// 0x011170 is 70000.
		{"streamtyped 4-byte length", []byte(streamtypedPrefix + "\x82\x70\x11\x01\x00" + text70000 + "\x86"), text70000},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := extractAttributedBodyText(tt.input)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestExtractAttributedBodyTextReportsDecodeStatus(t *testing.T) {
	tests := []struct {
		name        string
		input       []byte
		want        string
		wantDecoded bool
	}{
		{name: "unsupported blob", input: []byte("not an attributed body")},
		{name: "empty keyed archive", input: makeAttributedBodyBlob(""), wantDecoded: true},
		{name: "empty streamtyped archive", input: makeStreamtypedBlob(""), wantDecoded: true},
		{name: "streamtyped length past end", input: []byte(streamtypedPrefix + "\x81\x2c\x01" + "short")},
		{name: "streamtyped unknown length tag", input: []byte(streamtypedPrefix + "\x84\x05" + "hello")},
		// Synthetic eight-byte lengths for imsgcrawl compatibility (0x83) and typedstream (0x87).
		{name: "0x83 8-byte length", input: []byte(streamtypedPrefix + "\x83\x04\x00\x00\x00\x00\x00\x00\x00" + "\x00雪\x86"), want: "\x00雪", wantDecoded: true},
		{name: "0x83 truncated 8-byte length", input: []byte(streamtypedPrefix + "\x83\x00\x00\x00\x00\x00\x00\x00")},
		{name: "0x83 8-byte length past end", input: []byte(streamtypedPrefix + "\x83\x01\x00\x00\x00\x01\x00\x00\x00x")},
		{name: "0x83 8-byte length overflow", input: []byte(streamtypedPrefix + "\x83\xff\xff\xff\xff\xff\xff\xff\xff")},
		{name: "0x87 8-byte length", input: []byte(streamtypedPrefix + "\x87\x04\x00\x00\x00\x00\x00\x00\x00" + "\x00雪\x86"), want: "\x00雪", wantDecoded: true},
		{name: "0x87 truncated 8-byte length", input: []byte(streamtypedPrefix + "\x87\x00\x00\x00\x00\x00\x00\x00")},
		{name: "0x87 8-byte length past end", input: []byte(streamtypedPrefix + "\x87\x01\x00\x00\x00\x01\x00\x00\x00x")},
		{name: "0x87 8-byte length overflow", input: []byte(streamtypedPrefix + "\x87\xff\xff\xff\xff\xff\xff\xff\xff")},
		{name: "invalid UTF-8", input: makeStreamtypedBlob("bad\xc3")},
		{name: "UTF-16 little endian", input: makeStreamtypedBlob("\xff\xfe\x00\x00\xea\x96\x3d\xd8\x80\xde\xfd\xff"), want: "\x00雪🚀\ufffd", wantDecoded: true},
		{name: "UTF-16 big endian", input: makeStreamtypedBlob("\xfe\xff\x00\x00\x96\xea\xd8\x3d\xde\x80\xff\xfd"), want: "\x00雪🚀\ufffd", wantDecoded: true},
		{name: "empty UTF-16 little endian", input: makeStreamtypedBlob("\xff\xfe"), wantDecoded: true},
		{name: "empty UTF-16 big endian", input: makeStreamtypedBlob("\xfe\xff"), wantDecoded: true},
		{name: "odd UTF-16 byte count", input: makeStreamtypedBlob("\xff\xfeZ\x00x")},
		{name: "trailing high surrogate", input: makeStreamtypedBlob("\xfe\xff\x00Z\xd8\x00")},
		{name: "lone low surrogate", input: makeStreamtypedBlob("\xff\xfe\x00\xdc")},
		{name: "high surrogate before letter", input: makeStreamtypedBlob("\xfe\xff\xd8\x00\x00Z")},
		{name: "two high surrogates", input: makeStreamtypedBlob("\xff\xfe\x00\xd8\x01\xd8")},
		{name: "decoded text", input: makeAttributedBodyBlob("Synthetic text"), want: "Synthetic text", wantDecoded: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, decoded := extractAttributedBodyTextWithStatus(tt.input)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.wantDecoded, decoded)
		})
	}
}

func TestSnippet(t *testing.T) {
	tests := []struct {
		name   string
		input  string
		maxLen int
		want   string
	}{
		{"short text", "hello", 100, "hello"},
		{"long text", "hello world this is a long message", 10, "hello worl"},
		{"empty", "", 100, ""},
		{"multiline", "line1\nline2\nline3", 100, "line1 line2 line3"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := snippet(tt.input, tt.maxLen)
			assert.Equal(t, tt.want, got)
		})
	}
}
