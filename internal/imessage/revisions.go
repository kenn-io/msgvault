package imessage

import (
	"strconv"
	"strings"
	"unicode/utf16"

	"howett.net/plist"
)

// Messages stores original UTF-16 ranges and edit histories by decimal part index.
// The rp indexes and lo/le ranges must be plist integers. A summary with
// decimal strings in those fields is ignored.
type revisions struct {
	Parts map[string]struct {
		Location *int `plist:"lo"`
		Length   *int `plist:"le"`
	} `plist:"otr"`
	Edits map[string][]struct {
		// Validate only the latest surviving edit so bad history can't hide a retraction.
		Text any `plist:"t"`
	} `plist:"ec"`
	RetractedParts []int `plist:"rp"`

	hasEdits  bool
	retracted map[int]bool
}

func parseRevisions(blob []byte) revisions {
	var r revisions
	if len(blob) == 0 {
		return r
	}
	if _, err := plist.Unmarshal(blob, &r); err != nil || len(r.Parts) == 0 {
		return revisions{}
	}
	for _, events := range r.Edits {
		if len(events) > 0 {
			r.hasEdits = true
			break
		}
	}
	r.retracted = make(map[int]bool, len(r.RetractedParts))
	for _, i := range r.RetractedParts {
		if _, ok := r.Parts[strconv.Itoa(i)]; ok && i >= 0 && i < len(r.Parts) {
			r.retracted[i] = true
		}
	}
	return r
}

func (r revisions) changed() bool {
	return r.hasEdits || len(r.retracted) > 0
}

func (r revisions) fullyRetracted() bool {
	return len(r.Parts) > 0 && len(r.retracted) == len(r.Parts)
}

// current rebuilds the plain text column, whose offsets still refer to the
// original message even when a replacement changes the length of a part.
func (r revisions) current(original string) (string, bool) {
	for key, events := range r.Edits {
		if _, ok := r.Parts[key]; !ok && len(events) > 0 {
			return "", false
		}
	}
	units := utf16.Encode([]rune(original))
	// A boundary at a low surrogate would split an encoded rune.
	splitsPair := func(i int) bool {
		return i < len(units) && units[i] >= 0xDC00 && units[i] <= 0xDFFF
	}
	var body strings.Builder
	for i := range len(r.Parts) {
		if r.retracted[i] {
			continue
		}
		key := strconv.Itoa(i)
		part, ok := r.Parts[key]
		if !ok || part.Location == nil || part.Length == nil {
			return "", false
		}
		start, length := *part.Location, *part.Length
		if start < 0 || length < 0 {
			return "", false
		}
		if events, edited := r.Edits[key]; edited {
			if len(events) == 0 {
				return "", false
			}
			data, ok := events[len(events)-1].Text.([]byte)
			if !ok {
				return "", false
			}
			text, decoded := extractAttributedBodyTextWithStatus(data)
			if !decoded {
				return "", false
			}
			body.WriteString(text)
			continue
		}
		if start > len(units) || length > len(units)-start {
			return "", false
		}
		if splitsPair(start) || splitsPair(start+length) {
			return "", false
		}
		body.WriteString(string(utf16.Decode(units[start : start+length])))
	}
	return body.String(), true
}
