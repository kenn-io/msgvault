package imessage

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"howett.net/plist"
)

type originalParts map[string]map[string]int
type editHistory map[string][]map[string]any

func revisionBlob(t *testing.T, parts originalParts, edits any, retracted ...int) []byte {
	t.Helper()
	root := map[string]any{"otr": parts}
	if edits != nil {
		root["ec"] = edits
	}
	if len(retracted) > 0 {
		root["rp"] = retracted
	}
	blob, err := plist.Marshal(root, plist.BinaryFormat)
	require.NoError(t, err)
	return blob
}

func TestParseRevisions(t *testing.T) {
	parts := originalParts{"0": {"lo": 0, "le": 2}, "1": {"lo": 2, "le": 3}}
	latest := map[string][]any{"1": {
		map[string]any{"t": makeStreamtypedBlob("first")},
		map[string]any{"t": map[string]any{}},
		42,
		map[string]any{"t": makeAttributedBodyBlob("last")},
	}}
	withdrawn := originalParts{"0": parts["0"], "1": {"lo": -1, "le": 99}}
	broken := editHistory{"1": {{"t": []byte("invalid")}}}
	for _, tc := range []struct {
		name                   string
		blob                   []byte
		want                   string
		edits, retracted, full bool
	}{
		{"latest edit", revisionBlob(t, parts, latest), "😀last", true, false, false},
		{"longer first part", revisionBlob(t, parts, editHistory{"0": {{"t": makeStreamtypedBlob("Hello")}}}), "Helloabc", true, false, false},
		{"same length", revisionBlob(t, parts, editHistory{"0": {{"t": makeStreamtypedBlob("Hi")}}}), "Hiabc", true, false, false},
		{"partial retraction", revisionBlob(t, parts, nil, -1, 0, 0, 2), "abc", false, true, false},
		{"retracted edit with negative location", revisionBlob(t, withdrawn, broken, 1), "😀", true, true, false},
		{"retracted malformed history", revisionBlob(t, parts, map[string]any{"0": "invalid"}, 0), "abc", true, true, false},
		{"full retraction", revisionBlob(t, parts, nil, 1, 0), "", false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := parseRevisions(tc.blob)
			assert.Equal(t, tc.edits, r.hasEdits)
			assert.Equal(t, tc.retracted, len(r.retracted) > 0)
			assert.Equal(t, tc.full, r.fullyRetracted())
			if tc.full {
				return
			}
			got, ok := r.current("😀abc")
			assert.True(t, ok)
			assert.Equal(t, tc.want, got)
		})
	}

	for name, blob := range map[string][]byte{
		"malformed":     []byte("broken"),
		"empty":         nil,
		"missing parts": revisionBlob(t, nil, latest),
		"no revisions":  revisionBlob(t, parts, editHistory{"1": {}}, 4),
	} {
		t.Run(name, func(t *testing.T) {
			r := parseRevisions(blob)
			assert.False(t, r.changed())
			assert.False(t, r.fullyRetracted())
		})
	}
}

func TestCurrentTextRejectsInvalidParts(t *testing.T) {
	parts := originalParts{"0": {"lo": 0, "le": 1}, "1": {"lo": 1, "le": 1}}
	overlap := originalParts{"0": {"lo": 0, "le": 2}, "1": parts["1"]}
	edit := editHistory{"0": {{"t": makeStreamtypedBlob("x")}}}
	for name, blob := range map[string][]byte{
		"missing part":             revisionBlob(t, originalParts{"0": parts["0"], "2": parts["1"]}, nil, 0),
		"invalid edit":             revisionBlob(t, parts, editHistory{"0": {{"t": []byte("broken")}}}),
		"malformed history":        revisionBlob(t, parts, map[string]any{"0": "invalid"}),
		"scalar latest edit":       revisionBlob(t, parts, map[string][]any{"0": {42}}),
		"malformed latest edit":    revisionBlob(t, parts, editHistory{"0": {{"t": map[string]any{}}}}),
		"empty edit history":       revisionBlob(t, parts, editHistory{"0": {}, "1": edit["0"]}),
		"overlapping retraction":   revisionBlob(t, overlap, nil, 1),
		"overlap after retraction": revisionBlob(t, overlap, nil, 0),
		"missing edited location":  revisionBlob(t, originalParts{"0": {"le": 1}}, edit),
	} {
		t.Run(name, func(t *testing.T) {
			r := parseRevisions(blob)
			require.True(t, r.changed())
			body, ok := r.current("ab")
			assert.False(t, ok)
			assert.Empty(t, body)
		})
	}
	for name, first := range map[string]map[string]int{
		"negative location":           {"lo": -1, "le": 1},
		"negative length":             {"lo": 0, "le": -1},
		"overflow":                    {"lo": 1, "le": math.MaxInt},
		"split surrogate":             {"lo": 0, "le": 1},
		"start inside surrogate pair": {"lo": 1, "le": 1},
		"missing length":              {"lo": 0},
	} {
		t.Run(name, func(t *testing.T) {
			parts := originalParts{"0": first, "1": {"lo": 2, "le": 3}}
			r := parseRevisions(revisionBlob(t, parts, nil, 1))
			body, ok := r.current("😀abc")
			assert.False(t, ok)
			assert.Empty(t, body)
		})
	}
}
