package imessage

import (
	"math"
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
	// Decode only the latest surviving event so bad history can't hide a retraction.
	Edits          map[string]any `plist:"ec"`
	RetractedParts []int          `plist:"rp"`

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
	for _, history := range r.Edits {
		if hasEdit(history) {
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

// Only an empty event list confirms that a part has no edits.
func hasEdit(history any) bool {
	events, ok := history.([]any)
	return !ok || len(events) > 0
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
	for key, history := range r.Edits {
		if _, ok := r.Parts[key]; !ok && hasEdit(history) {
			return "", false
		}
	}
	units := utf16.Encode([]rune(original))
	// A boundary at a low surrogate would split an encoded rune.
	splitsPair := func(i int) bool {
		return i < len(units) && units[i] >= 0xDC00 && units[i] <= 0xDFFF
	}
	var body strings.Builder
	end := 0
	for i := range len(r.Parts) {
		// Without original text, complete replacements need no withdrawn ranges.
		if original == "" && r.retracted[i] {
			continue
		}
		key := strconv.Itoa(i)
		part, ok := r.Parts[key]
		if !ok || part.Location == nil || part.Length == nil {
			return "", false
		}
		start, length := *part.Location, *part.Length
		// Include withdrawn ranges so a surviving slice can't overlap them.
		if start < end || length < 0 || length > math.MaxInt-start {
			return "", false
		}
		end = start + length
		if r.retracted[i] {
			continue
		}
		if history, edited := r.Edits[key]; edited {
			events, ok := history.([]any)
			if !ok || len(events) == 0 {
				return "", false
			}
			event, _ := events[len(events)-1].(map[string]any)
			data, ok := event["t"].([]byte)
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
		if end > len(units) || splitsPair(start) || splitsPair(end) {
			return "", false
		}
		body.WriteString(string(utf16.Decode(units[start:end])))
	}
	return body.String(), true
}
