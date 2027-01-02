package gvoice

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"

	"go.kenn.io/kit/textcut"
	"go.kenn.io/msgvault/internal/textimport"
	"golang.org/x/net/html"
)

var shortCode = regexp.MustCompile(`^[0-9]{5,6}$`)

// Filename classification patterns. An optional duplicate suffix such as " (1)"
// may appear before ".html" when Google Takeout disambiguates colliding names.
var (
	// "{Name} - Text - {Timestamp}.html".
	reText = regexp.MustCompile(`^(.+) - Text - (\d{4}-\d{2}-\d{2}T\d{2}_\d{2}_\d{2}Z?)(?: \(\d+\))?(?i:\.html)$`)
	// "{Name} - Received - {Timestamp}.html".
	reReceived = regexp.MustCompile(`^(.+) - Received - (\d{4}-\d{2}-\d{2}T\d{2}_\d{2}_\d{2}Z?)(?: \(\d+\))?(?i:\.html)$`)
	// "{Name} - Placed - {Timestamp}.html".
	rePlaced = regexp.MustCompile(`^(.+) - Placed - (\d{4}-\d{2}-\d{2}T\d{2}_\d{2}_\d{2}Z?)(?: \(\d+\))?(?i:\.html)$`)
	// "{Name} - Missed - {Timestamp}.html".
	reMissed = regexp.MustCompile(`^(.+) - Missed - (\d{4}-\d{2}-\d{2}T\d{2}_\d{2}_\d{2}Z?)(?: \(\d+\))?(?i:\.html)$`)
	// "{Name} - Voicemail - {Timestamp}.html".
	reVoicemail = regexp.MustCompile(`^(.+) - Voicemail - (\d{4}-\d{2}-\d{2}T\d{2}_\d{2}_\d{2}Z?)(?: \(\d+\))?(?i:\.html)$`)
	// "{Name} - Recorded - {Timestamp}.html".
	reRecorded = regexp.MustCompile(`^(.+) - Recorded - (\d{4}-\d{2}-\d{2}T\d{2}_\d{2}_\d{2}Z?)(?: \(\d+\))?(?i:\.html)$`)
	// "Group Conversation - {Timestamp}.html".
	reGroup = regexp.MustCompile(`^Group Conversation - (\d{4}-\d{2}-\d{2}T\d{2}_\d{2}_\d{2}Z?)(?: \(\d+\))?(?i:\.html)$`)
	// "{Name} - {Timestamp}.html" (call files without explicit type — classify from HTML title).
	reNameOnly = regexp.MustCompile(`^(.+) - (\d{4}-\d{2}-\d{2}T\d{2}_\d{2}_\d{2}Z?)(?: \(\d+\))?(?i:\.html)$`)
)

// classifyFile classifies a Google Voice Takeout filename.
// Returns the contact name (empty for groups), the file type, and any error.
// Returns an error for non-HTML files or files to skip (e.g., Bills.html).
func classifyFile(filename string) (name string, ft fileType, err error) {
	name, ft, _, err = classifyFileDetail(filename)
	return name, ft, err
}

// classifyFileDetail classifies a Google Voice Takeout filename and reports
// whether the filename explicitly named the entry type.
func classifyFileDetail(filename string) (name string, ft fileType, explicit bool, err error) {
	if !strings.EqualFold(filepath.Ext(filename), ".html") {
		return "", fileTypeUnknown, false, fmt.Errorf("not an HTML file: %s", filename)
	}

	// Skip known non-message files
	base := filename
	if strings.EqualFold(base, "Bills.html") {
		return "", fileTypeUnknown, false, errors.New("skipping Bills.html")
	}

	if m := reText.FindStringSubmatch(base); m != nil {
		return m[1], fileTypeText, true, nil
	}
	if m := reReceived.FindStringSubmatch(base); m != nil {
		return m[1], fileTypeReceived, true, nil
	}
	if m := rePlaced.FindStringSubmatch(base); m != nil {
		return m[1], fileTypePlaced, true, nil
	}
	if m := reMissed.FindStringSubmatch(base); m != nil {
		return m[1], fileTypeMissed, true, nil
	}
	if m := reVoicemail.FindStringSubmatch(base); m != nil {
		return m[1], fileTypeVoicemail, true, nil
	}
	if m := reRecorded.FindStringSubmatch(base); m != nil {
		return m[1], fileTypeRecorded, true, nil
	}
	if m := reGroup.FindStringSubmatch(base); m != nil {
		_ = m[1] // timestamp
		return "", fileTypeGroup, true, nil
	}

	// Fallback: "{Name} - {Timestamp}.html" — these are call files without
	// the explicit type keyword. Return explicit=false so the caller determines
	// the type from HTML content.
	if m := reNameOnly.FindStringSubmatch(base); m != nil {
		return m[1], fileTypePlaced, false, nil
	}

	return "", fileTypeUnknown, false, fmt.Errorf("unrecognized filename pattern: %s", filename)
}

// explicitTypeFromStem checks whether a truncated Takeout filename still
// preserves its explicit " - <Type> - " keyword even if the timestamp suffix
// was cut off.
func explicitTypeFromStem(stem string) (name string, ft fileType, ok bool) {
	markers := []struct {
		sep string
		ft  fileType
	}{
		{" - Text - ", fileTypeText},
		{" - Received - ", fileTypeReceived},
		{" - Placed - ", fileTypePlaced},
		{" - Missed - ", fileTypeMissed},
		{" - Voicemail - ", fileTypeVoicemail},
		{" - Recorded - ", fileTypeRecorded},
	}
	for _, m := range markers {
		if before, _, found := strings.Cut(stem, m.sep); found {
			return strings.TrimSpace(before), m.ft, true
		}
	}
	return "", fileTypeUnknown, false
}

// classifyHTMLContent determines the Google Voice entry type from HTML
// structure when Google Takeout truncated or otherwise altered the filename.
func classifyHTMLContent(filename string, r io.Reader) (name string, ft fileType, explicit bool, err error) {
	doc, err := html.Parse(r)
	if err != nil {
		return "", fileTypeUnknown, false, fmt.Errorf("parse HTML: %w", err)
	}
	var hasParticipants, hasMessage, hasHaudio bool
	var title string
	var tags []string
	walkNodes(doc, func(n *html.Node) bool {
		if n.Type != html.ElementNode {
			return false
		}
		switch {
		case n.Data == "title" && title == "":
			title = textContent(n)
		case n.Data == "div" && hasClass(n, "participants"):
			hasParticipants = true
		case n.Data == "div" && hasClass(n, "message"):
			hasMessage = true
		case n.Data == "div" && hasClass(n, "haudio"):
			hasHaudio = true
		case n.Data == "div" && hasClass(n, "tags"):
			walkNodes(n, func(link *html.Node) bool {
				if link.Type == html.ElementNode && link.Data == "a" {
					tags = append(tags, strings.ToLower(textContent(link)))
				}
				return false
			})
		}
		return false
	})

	// Extract a contact hint and any intact explicit type keyword from
	// "<Name> - <Type> - <truncated>.html" or "<Name> - <truncated>.html".
	stem := filename
	if ext := filepath.Ext(filename); strings.EqualFold(ext, ".html") {
		stem = filename[:len(filename)-len(ext)]
	}
	stemName, stemType, hasExplicitStem := explicitTypeFromStem(stem)
	if hasExplicitStem {
		name = stemName
	} else if idx := strings.LastIndex(stem, " - "); idx > 0 {
		candidate := strings.TrimSpace(stem[:idx])
		if !strings.EqualFold(candidate, "Group Conversation") {
			name = candidate
		}
	}

	switch {
	case hasParticipants && hasMessage:
		return "", fileTypeGroup, false, nil
	case hasMessage:
		return name, fileTypeText, hasExplicitStem && stemType == fileTypeText, nil
	case hasHaudio:
		if hasExplicitStem && stemType != fileTypeText && stemType != fileTypeGroup {
			return name, stemType, true, nil
		}
		ft := callTypeFromTitle(title)
		if ft == fileTypeUnknown {
			ft = callTypeFromTags(tags)
		}
		if ft == fileTypeUnknown {
			ft = fileTypePlaced
		}
		return name, ft, false, nil
	default:
		return "", fileTypeUnknown, false, fmt.Errorf("unrecognized Google Voice HTML file: %s", filename)
	}
}

// parseVCF parses a Google Voice Phones.vcf file to extract phone numbers.
// The VCF uses itemN.TEL and itemN.X-ABLabel pairs where the label may
// appear before or after the TEL line, so we collect all items first.
func parseVCF(data []byte) (ownerPhones, error) {
	var phones ownerPhones
	scanner := bufio.NewScanner(bytes.NewReader(data))

	// Collect itemN.TEL and itemN.X-ABLabel pairs
	itemTels := make(map[string]string)   // "item1" -> phone
	itemLabels := make(map[string]string) // "item1" -> label

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())

		// Match itemN.TEL:value
		if idx := strings.Index(line, ".TEL:"); idx > 0 {
			prefix := line[:idx] // e.g., "item1"
			value := line[idx+5:]
			itemTels[prefix] = value
		}
		// Match itemN.X-ABLabel:value
		if idx := strings.Index(line, ".X-ABLabel:"); idx > 0 {
			prefix := line[:idx]
			value := line[idx+11:]
			itemLabels[prefix] = value
		}

		if raw, ok := strings.CutPrefix(line, "TEL;TYPE=CELL:"); ok {
			if p, err := textimport.NormalizePhone(raw); err == nil {
				phones.Cell = p
			}
		}
	}

	// Match items: find the TEL with "Google Voice" label
	for prefix, label := range itemLabels {
		if label == "Google Voice" {
			if tel, ok := itemTels[prefix]; ok {
				if p, err := textimport.NormalizePhone(tel); err == nil {
					phones.GoogleVoice = p
				}
				break
			}
		}
	}

	if phones.GoogleVoice == "" {
		return phones, errors.New("google Voice number not found in VCF")
	}

	return phones, scanner.Err()
}

// parseTextHTML parses a Google Voice text/SMS conversation HTML file.
// Returns the individual messages, group participant phones (if any), the raw
// timestamps of messages skipped because their timestamp could not be read,
// and any error.
func parseTextHTML(r io.Reader) ([]textMessage, []string, []string, error) {
	doc, err := html.Parse(r)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("parse HTML: %w", err)
	}

	var messages []textMessage
	var groupParticipants []string
	var unreadableTimestamps []string

	// Find participants div (group conversations)
	walkNodes(doc, func(n *html.Node) bool {
		if n.Type == html.ElementNode && n.Data == "div" && hasClass(n, "participants") {
			// Extract phone numbers from participant links
			walkNodes(n, func(link *html.Node) bool {
				if link.Type == html.ElementNode && link.Data == "a" && hasClass(link, "tel") {
					href := getAttr(link, "href")
					if raw, ok := strings.CutPrefix(href, "tel:"); ok {
						if p, err := textimport.NormalizePhone(raw); err == nil {
							groupParticipants = append(groupParticipants, p)
						}
					}
				}
				return false
			})
		}
		return false
	})

	// Find message divs
	walkNodes(doc, func(n *html.Node) bool {
		if n.Type == html.ElementNode && n.Data == "div" && hasClass(n, "message") {
			msg, rawTimestamp := parseMessageDiv(n)
			if msg.Timestamp.IsZero() {
				unreadableTimestamps = append(unreadableTimestamps, rawTimestamp)
			} else {
				messages = append(messages, msg)
			}
			return true // don't recurse into message divs
		}
		return false
	})

	return messages, groupParticipants, unreadableTimestamps, nil
}

// parseMessageDiv extracts a single textMessage from a div.message node,
// along with the raw timestamp title it found.
func parseMessageDiv(div *html.Node) (msg textMessage, rawTimestamp string) {
	walkNodes(div, func(n *html.Node) bool {
		if n.Type != html.ElementNode {
			return false
		}

		switch {
		case n.Data == "abbr" && hasClass(n, "dt"):
			// Timestamp
			rawTimestamp = getAttr(n, "title")
			// RFC 3339 parsing accepts optional fractional seconds and
			// either a Z or numeric offset.
			if t, err := time.Parse(time.RFC3339, rawTimestamp); err == nil {
				msg.Timestamp = t.UTC()
			}

		case n.Data == "a" && hasClass(n, "tel"):
			// Sender phone
			href := getAttr(n, "href")
			if raw, ok := strings.CutPrefix(href, "tel:"); ok {
				address := textimport.NormalizeAddress(raw)
				if address.Kind == textimport.AddressPhone || shortCode.MatchString(address.Value) {
					msg.SenderPhone = address.Value
				}
			}
			// Sender name from child <span class="fn"> or <abbr class="fn">
			walkNodes(n, func(child *html.Node) bool {
				if child.Type == html.ElementNode && (child.Data == "span" || child.Data == "abbr") && hasClass(child, "fn") {
					name := textContent(child)
					if name == "Me" {
						msg.IsMe = true
						msg.SenderName = "Me"
					} else {
						msg.SenderName = name
					}
					return true
				}
				return false
			})

		case n.Data == "q":
			// Message body
			msg.Body = extractQBody(n)
			msg.idBody = messageIDBody(n)
			return true // don't recurse further

		case n.Data == "a" && hasClass(n, "video"):
			// Video attachment
			if href := getAttr(n, "href"); href != "" {
				msg.Attachments = append(msg.Attachments, attachmentRef{
					HrefInHTML: href,
					MediaType:  "video",
				})
			}

		case n.Data == "a" && hasClass(n, "vcard"):
			// Contact card (vCard) attachment
			if href := getAttr(n, "href"); href != "" {
				msg.Attachments = append(msg.Attachments, attachmentRef{
					HrefInHTML: href,
					MediaType:  "contact",
				})
			}

		case n.Data == "img":
			// Image attachment (MMS)
			src := getAttr(n, "src")
			if src != "" {
				msg.Attachments = append(msg.Attachments, attachmentRef{
					HrefInHTML: src,
					MediaType:  "image",
				})
			}
		}

		return false
	})

	return msg, rawTimestamp
}

// extractQBody extracts text content from a <q> element, converting <br> to
// newlines, including those nested in inline elements.
func extractQBody(q *html.Node) string {
	var b strings.Builder
	walkNodes(q, func(n *html.Node) bool {
		switch {
		case n.Type == html.TextNode:
			b.WriteString(n.Data)
		case n.Type == html.ElementNode && n.Data == "br":
			b.WriteString("\n")
		}
		return false
	})
	// Drop trailing whitespace only when it holds the trailing <br> of GV HTML.
	body := b.String()
	trimmed := strings.TrimRightFunc(body, unicode.IsSpace)
	if strings.Contains(body[len(trimmed):], "\n") {
		return trimmed
	}
	return body
}

// messageIDBody is the body text hashed into message IDs. It trims inline
// elements and drops their line breaks; changing its output would duplicate
// already-imported messages on re-import.
func messageIDBody(q *html.Node) string {
	var b strings.Builder
	for c := q.FirstChild; c != nil; c = c.NextSibling {
		switch {
		case c.Type == html.TextNode:
			b.WriteString(c.Data)
		case c.Type == html.ElementNode && c.Data == "br":
			if c.NextSibling != nil && (c.NextSibling.Type != html.TextNode || strings.TrimSpace(c.NextSibling.Data) != "") {
				b.WriteString("\n")
			}
		case c.Type == html.ElementNode:
			b.WriteString(textContent(c))
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// parseCallHTML parses a Google Voice call log HTML file.
func parseCallHTML(r io.Reader) (*callRecord, error) {
	doc, err := html.Parse(r)
	if err != nil {
		return nil, fmt.Errorf("parse HTML: %w", err)
	}

	record := &callRecord{}

	// Determine call type from the start of the title so contact names
	// containing words like "Replaced" never override the entry type.
	walkNodes(doc, func(n *html.Node) bool {
		if n.Type == html.ElementNode && n.Data == "title" {
			record.CallType = callTypeFromTitle(textContent(n))
			return true
		}
		return false
	})

	// Find the haudio div
	walkNodes(doc, func(n *html.Node) bool {
		if n.Type == html.ElementNode && n.Data == "div" && hasClass(n, "haudio") {
			// Extract phone and name from contributor vcard
			walkNodes(n, func(child *html.Node) bool {
				if child.Type == html.ElementNode && child.Data == "div" && hasClass(child, "contributor") {
					walkNodes(child, func(link *html.Node) bool {
						if link.Type == html.ElementNode && link.Data == "a" && hasClass(link, "tel") {
							href := getAttr(link, "href")
							if raw, ok := strings.CutPrefix(href, "tel:"); ok {
								if p, err := textimport.NormalizePhone(raw); err == nil {
									record.Phone = p
								}
							}
							walkNodes(link, func(fn *html.Node) bool {
								if fn.Type == html.ElementNode && fn.Data == "span" && hasClass(fn, "fn") {
									record.Name = textContent(fn)
									return true
								}
								return false
							})
						}
						return false
					})
					return true
				}
				return false
			})

			// Extract timestamp
			walkNodes(n, func(child *html.Node) bool {
				if child.Type == html.ElementNode && child.Data == "abbr" && hasClass(child, "published") {
					title := getAttr(child, "title")
					if t, err := time.Parse(time.RFC3339Nano, title); err == nil {
						record.Timestamp = t.UTC()
					} else if t, err := time.Parse("2006-01-02T15:04:05.000-07:00", title); err == nil {
						record.Timestamp = t.UTC()
					}
					return true
				}
				return false
			})

			// Extract duration
			walkNodes(n, func(child *html.Node) bool {
				if child.Type == html.ElementNode && child.Data == "abbr" && hasClass(child, "duration") {
					record.Duration = getAttr(child, "title")
					return true
				}
				return false
			})

			var audioSrcs []string
			walkNodes(n, func(child *html.Node) bool {
				if child.Type == html.ElementNode && child.Data == "audio" {
					if src := getAttr(child, "src"); strings.TrimSpace(src) != "" {
						audioSrcs = append(audioSrcs, src)
					}
					return true
				}
				return false
			})
			if len(audioSrcs) == 1 {
				record.AudioSrc = audioSrcs[0]
			}

			// Extract labels
			walkNodes(n, func(child *html.Node) bool {
				if child.Type == html.ElementNode && child.Data == "div" && hasClass(child, "tags") {
					walkNodes(child, func(link *html.Node) bool {
						if link.Type == html.ElementNode && link.Data == "a" {
							label := strings.ToLower(textContent(link))
							record.Labels = append(record.Labels, label)
						}
						return false
					})
					return true
				}
				return false
			})

			return true
		}
		return false
	})

	if record.CallType == fileTypeUnknown {
		record.CallType = callTypeFromTags(record.Labels)
	}

	if record.Phone == "" && record.Timestamp.IsZero() {
		return nil, errors.New("failed to parse call record")
	}

	return record, nil
}

func callTypeFromTitle(raw string) fileType {
	title := strings.ToLower(strings.TrimSpace(raw))
	switch {
	case strings.HasPrefix(title, "received"):
		return fileTypeReceived
	case strings.HasPrefix(title, "placed"):
		return fileTypePlaced
	case strings.HasPrefix(title, "missed"):
		return fileTypeMissed
	case strings.HasPrefix(title, "voicemail"):
		return fileTypeVoicemail
	case strings.HasPrefix(title, "recorded"):
		return fileTypeRecorded
	default:
		return fileTypeUnknown
	}
}

func callTypeFromTags(tags []string) fileType {
	for _, tag := range tags {
		switch strings.ToLower(strings.TrimSpace(tag)) {
		case "voicemail":
			return fileTypeVoicemail
		case "recorded":
			return fileTypeRecorded
		case "received":
			return fileTypeReceived
		case "placed":
			return fileTypePlaced
		case "missed":
			return fileTypeMissed
		}
	}
	return fileTypeUnknown
}

// snippetMaxLen bounds the message-preview length produced by snippet.
const snippetMaxLen = 100

// snippet returns the first snippetMaxLen characters of s, suitable for
// message preview.
func snippet(s string) string {
	return textcut.PrefixRunes(strings.Join(strings.Fields(s), " "), snippetMaxLen)
}

// computeMessageID computes a deterministic 16-char hex ID from the given parts.
func computeMessageID(parts ...string) string {
	h := sha256.Sum256([]byte(strings.Join(parts, "|")))
	return hex.EncodeToString(h[:8])
}

// computeThreadID computes the conversation thread ID for a set of participant phones.
// For 1:1 texts, uses the other party's normalized phone.
// For group texts, uses "group:" + sorted(all participant phones).
// For calls, uses "calls:" + normalizedPhone.
func computeThreadID(ft fileType, contactPhone string, groupParticipants []string) string {
	switch ft {
	case fileTypeGroup:
		phones := make([]string, len(groupParticipants))
		copy(phones, groupParticipants)
		sort.Strings(phones)
		return "group:" + strings.Join(phones, ",")
	case fileTypeReceived, fileTypePlaced, fileTypeMissed, fileTypeVoicemail, fileTypeRecorded:
		return "calls:" + contactPhone
	default:
		// 1:1 text — use the other party's phone
		return contactPhone
	}
}

// HTML parsing helpers

// walkNodes recursively walks the HTML node tree, calling fn for each node.
// If fn returns true, the children of that node are skipped.
func walkNodes(n *html.Node, fn func(*html.Node) bool) {
	if fn(n) {
		return
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		walkNodes(c, fn)
	}
}

// hasClass checks if an HTML element has the given class.
func hasClass(n *html.Node, class string) bool {
	for _, a := range n.Attr {
		if a.Key == "class" && slices.Contains(strings.Fields(a.Val), class) {
			return true
		}
	}
	return false
}

// getAttr returns the value of the named attribute, or empty string.
func getAttr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}

// textContent returns the concatenated text content of a node and its children.
func textContent(n *html.Node) string {
	if n.Type == html.TextNode {
		return n.Data
	}
	var b strings.Builder
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		b.WriteString(textContent(c))
	}
	return strings.TrimSpace(b.String())
}
