package mime

import (
	"fmt"
	"strings"

	"github.com/jhillyerd/enmime/v2"
)

// envelopeFromPart builds the envelope with format=flowed text rejoined. The
// parts get their decoded content back afterward because attachments and part
// fingerprints read the same tree.
func envelopeFromPart(root *enmime.Part) (*enmime.Envelope, error) {
	for _, part := range root.BreadthMatchAll(func(part *enmime.Part) bool {
		return part.ContentType == defaultContentType
	}) {
		_, params, _, err := parseMediaTypeLenient(part.Header.Get("Content-Type"))
		if err != nil || !strings.EqualFold(params["format"], "flowed") {
			continue
		}
		decoded := part.Content
		defer func() { part.Content = decoded }()
		part.Content = []byte(unwrapFlowed(string(decoded), strings.EqualFold(params["delsp"], "yes")))
	}
	env, err := envelopeParser.EnvelopeFromPart(root)
	if err != nil {
		return nil, fmt.Errorf("read MIME envelope: %w", err)
	}
	// enmime applies HTML meta tags again to single-part messages.
	if env.HTML != "" && root.ContentType == "text/html" && root.Charset != "" {
		env.HTML = string(root.Content)
	}
	return env, nil
}

// unwrapFlowed joins the soft-wrapped lines of RFC 3676 text and removes its
// space-stuffing. Quoted lines keep their ">" marks and the space after them.
func unwrapFlowed(text string, delSp bool) string {
	var out strings.Builder
	out.Grow(len(text))
	softBreak := "" // line ending held back until the next line joins or not
	depth := 0
	for line := range strings.Lines(text) {
		body := strings.TrimRight(line, "\r\n")
		ending := line[len(body):]
		unquoted := strings.TrimLeft(body, ">")
		content := strings.TrimPrefix(unquoted, " ")
		lineDepth := len(body) - len(unquoted)
		signature := content == "-- "

		// Many senders leave a stray space before a blank line, so a blank line
		// ends the paragraph here although RFC 3676 would join it.
		if softBreak == "" || lineDepth != depth || signature || content == "" {
			out.WriteString(softBreak)
			if lineDepth > 0 {
				out.WriteString(body[:len(body)-len(content)])
			}
		}
		softBreak, depth = "", lineDepth
		// Only a space before a line break is a soft break. Text can end without
		// one, as when the last break belongs to a multipart boundary.
		if ending != "" && !signature && strings.HasSuffix(content, " ") {
			softBreak, ending = ending, ""
			if delSp {
				content = strings.TrimSuffix(content, " ")
			}
		}
		out.WriteString(content)
		out.WriteString(ending)
	}
	out.WriteString(softBreak)
	return out.String()
}
