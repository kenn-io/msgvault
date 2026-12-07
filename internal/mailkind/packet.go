package mailkind

import (
	"bytes"
	"mime"
	"net/mail"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"go.kenn.io/msgvault/internal/identityindex"
	"go.kenn.io/msgvault/internal/mailrecords"
	"go.kenn.io/msgvault/internal/msgsegment"
	"go.kenn.io/msgvault/internal/verification"
	"golang.org/x/net/html"
	"golang.org/x/net/idna"
)

// Input is local-only evidence. Only BuildPacket's fixed projection may leave
// the archive. Attachments contains MIME types, never filenames or bytes.
type Input struct {
	MessageType, ConversationType        string
	Subject, Snippet, BodyText, BodyHTML string
	SenderEmail, SenderPhone, ListID     string
	AttachmentMIMETypes                  []string
	IsFromMe                             bool
}

// Packet is the complete mail-kind-packet-v2 disclosure. It carries no archive
// IDs, recipients, attachment names, links extracted from HTML, or raw markup.
type Packet struct {
	SchemaVersion string         `json:"schema_version"`
	SenderDomain  string         `json:"sender_domain"`
	Subject       string         `json:"subject"`
	Excerpt       string         `json:"excerpt"`
	Attachments   map[string]int `json:"attachments_by_mime_type"`
}

// BuildPacket fails closed for non-mail (including untyped chat messages),
// detected credentials, oversized or incompletely segmented content, and
// messages with a deterministic kind.
// Quote segmentation recognizes markers; it cannot prove authorship.
func BuildPacket(in Input) (Packet, bool) {
	if (in.MessageType != "" && in.MessageType != "email") || identityindex.IsChat(in.MessageType, in.ConversationType) || in.IsFromMe ||
		len(in.BodyText) > msgsegment.MaxBodyBytes || len(in.BodyHTML) > msgsegment.MaxBodyBytes ||
		len(in.Subject) > 16<<10 || len(in.AttachmentMIMETypes) > 1000 {
		return Packet{}, false
	}
	if verification.Is(verification.Content{Subject: in.Subject, Snippet: in.Snippet,
		Text: in.BodyText, HTML: in.BodyHTML}) {
		return Packet{}, false
	}

	records := mailrecords.Extract(mailrecords.Input{HTML: in.BodyHTML, Text: in.BodyText})
	if records.Kind != "none" && records.Kind != "" {
		return Packet{}, false
	}
	body := in.BodyText
	if in.BodyHTML != "" {
		var complete bool
		body, complete = htmlText(in.BodyHTML)
		if !complete {
			return Packet{}, false
		}
	}
	segments := msgsegment.Split(body)
	if segments.Truncated {
		return Packet{}, false
	}
	var authored strings.Builder
	for _, segment := range segments.Segments {
		if segment.Kind == msgsegment.Authored {
			authored.WriteString(body[segment.Start:segment.End])
		}
	}
	excerpt := authored.String()

	packet := Packet{SchemaVersion: PacketSchema, SenderDomain: senderDomain(in.SenderEmail),
		Subject: boundedMasked(in.Subject, 256), Excerpt: boundedMasked(excerpt, 1500),
		Attachments: map[string]int{}}
	for _, value := range in.AttachmentMIMETypes {
		mediaType, _, err := mime.ParseMediaType(value)
		if err != nil || len(mediaType) > 127 || !strings.Contains(mediaType, "/") {
			mediaType = "application/octet-stream"
		}
		packet.Attachments[strings.ToLower(mediaType)]++
	}

	return packet, packet.Subject != "" || packet.Excerpt != ""
}

func senderDomain(value string) string {
	address, err := mail.ParseAddress(value)
	if err != nil {
		return ""
	}
	i := strings.LastIndexByte(address.Address, '@')
	if i < 0 {
		return ""
	}
	domain, err := idna.Lookup.ToASCII(address.Address[i+1:])
	if err != nil || len(domain) > 253 || strings.ContainsAny(domain, "[]:/\\ \t\r\n") {
		return ""
	}
	return strings.ToLower(domain)
}

var urlInText = regexp.MustCompile(`(?i)(?:(?:[a-z][a-z0-9+.-]*://|//|mailto:|www\.)[^\s<>"]+|(?:[\pL\pN](?:[\pL\pN-]*[\pL\pN])?\.)+[\pL\pN-]+(?::[0-9]+)?[/?#][^\s<>"]*)`)

var emailInText = regexp.MustCompile(`(?:"(?:[^"\\]|\\.)+"|[^\s@<>()\[\]"\\,;:]+)@((?:\[[^\]\s]+\])|(?:[\pL\pN](?:[\pL\pN\pM.-]*[\pL\pN\pM])?))`)

func boundedMasked(value string, limit int) string {
	value = urlInText.ReplaceAllString(strings.ToValidUTF8(value, ""), "[url]")
	value = emailInText.ReplaceAllStringFunc(value, func(match string) string {
		domain := emailInText.FindStringSubmatch(match)[1]
		if strings.HasPrefix(domain, "[") {
			return "[local]@[address]"
		}
		return "[local]@" + domain
	})
	runes := []rune(value)
	var b strings.Builder
	for i := 0; i < len(runes); {
		if unicode.IsDigit(runes[i]) {
			end := i + 1
			for end < len(runes) && unicode.IsDigit(runes[end]) {
				end++
			}
			if end-i >= 4 {
				b.WriteString("[digits]")
			} else {
				b.WriteString(string(runes[i:end]))
			}
			i = end
			continue
		}
		if !unicode.IsControl(runes[i]) || unicode.IsSpace(runes[i]) {
			b.WriteRune(runes[i])
		}
		i++
	}
	value = strings.Join(strings.Fields(b.String()), " ")
	if utf8.RuneCountInString(value) > limit {
		value = string([]rune(value)[:limit])
	}
	return value
}

// htmlBlocks are the elements a browser starts on a new line.
var htmlBlocks = []string{"address", "article", "aside", "blockquote", "body", "caption", "center",
	"dd", "details", "dialog", "dir", "div", "dl", "dt", "fieldset", "figcaption", "figure", "footer",
	"form", "h1", "h2", "h3", "h4", "h5", "h6", "header", "hgroup", "hr", "html", "li", "main", "menu",
	"nav", "ol", "p", "pre", "section", "summary", "table", "tbody", "tfoot", "thead", "tr", "ul"}

// htmlText renders bounded text without resolving links, laid out as lines the
// way a browser shows them, so main's plain-text segmenter can recognize reply
// headers and attributions. Explicit quote containers are dropped and leave a
// single ">" line, which marks an attribution line before them as quoted.
func htmlText(body string) (string, bool) {
	root, err := html.Parse(strings.NewReader(body))
	if err != nil {
		return "", false
	}
	var out []byte
	lineBreak := func() {
		out = bytes.TrimRight(out, " ")
		if len(out) > 0 && out[len(out)-1] != '\n' {
			out = append(out, '\n')
		}
	}
	nodes, pre := 0, 0
	complete := true
	// Outlook's reply marker starts quoted history, which runs to the end of
	// the document even when the marker sits inside wrapper elements.
	quoted := false
	var walk func(*html.Node, int)
	walk = func(n *html.Node, depth int) {
		if quoted {
			return
		}
		nodes++
		if nodes > 16384 || depth > 128 {
			complete = false
			return
		}
		block := n.Type == html.ElementNode && slices.Contains(htmlBlocks, n.Data)
		if n.Type == html.ElementNode {
			omit := slices.Contains([]string{"head", "script", "style", "template", "title"}, n.Data)
			quote := n.Data == "blockquote"
			for _, attr := range n.Attr {
				for class := range strings.FieldsSeq(attr.Val) {
					omit = omit || attr.Key == "class" && slices.Contains([]string{"gmail_signature", "moz-signature"}, class)
					quote = quote || attr.Key == "class" && slices.Contains([]string{"gmail_quote", "yahoo_quoted"}, class)
				}
			}
			switch {
			case quote:
				lineBreak()
				out = append(out, ">\n"...)
				return
			case omit && block:
				lineBreak()
				return
			case omit:
				out = append(out, ' ')
				return
			case n.Data == "br":
				out = append(bytes.TrimRight(out, " "), '\n')
				return
			}
		}
		if block {
			lineBreak()
		}
		if n.Type == html.TextNode && pre > 0 {
			out = append(out, n.Data...)
		} else if n.Type == html.TextNode {
			// Source whitespace, including newlines, renders as one space.
			space := func() {
				if len(out) > 0 && out[len(out)-1] != ' ' && out[len(out)-1] != '\n' {
					out = append(out, ' ')
				}
			}
			first, _ := utf8.DecodeRuneInString(n.Data)
			last, _ := utf8.DecodeLastRuneInString(n.Data)
			if unicode.IsSpace(first) {
				space()
			}
			fields := strings.Fields(n.Data)
			out = append(out, strings.Join(fields, " ")...)
			if len(fields) > 0 && unicode.IsSpace(last) {
				space()
			}
		}
		if n.Type == html.ElementNode && n.Data == "pre" {
			pre++
			defer func() { pre-- }()
		}
		for child := n.FirstChild; child != nil && complete && !quoted; child = child.NextSibling {
			for _, attr := range child.Attr {
				quoted = quoted || attr.Key == "id" && attr.Val == "divRplyFwdMsg"
			}
			walk(child, depth+1)
		}
		if block {
			lineBreak()
		}
	}
	walk(root, 0)
	return string(out), complete
}
