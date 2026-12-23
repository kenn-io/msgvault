package feeds

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"github.com/mmcdole/gofeed/rss"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/mmcdole/gofeed"
	"github.com/mmcdole/gofeed/atom"
	gofeedjson "github.com/mmcdole/gofeed/json"
	"golang.org/x/net/html/charset"
)

// gofeed's common item keeps an item's content and summary but drops whether
// each is HTML or plain text. parseFeed records plain text in the item's
// Custom map under these keys, so plain text isn't stripped as HTML.
const (
	customUnreadDate        = "msgvault.unread_date"
	customTitleIsHTML       = "msgvault.title_is_html"
	customContentIsText     = "msgvault.content_is_text"
	customDescriptionIsText = "msgvault.description_is_text"
)

// parseFeed parses an RSS, Atom or JSON feed document.
func parseFeed(body []byte) (*gofeed.Feed, error) {
	parser := gofeed.NewParser()
	parser.KeepOriginalFeed = true
	feed, err := parser.Parse(bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("parse feed: %w", err)
	}
	dropNUL(feed)
	switch original := feed.OriginalFeed().(type) {
	case *rss.Feed:
		for i, entry := range original.Items {
			if entry != nil && i < len(feed.Items) && feed.Items[i] != nil {
				item := feed.Items[i]
				checkDate(item, entry.PubDate, entry.PubDateParsed, &item.PublishedParsed)
			}
		}
	case *atom.Feed:
		normalizeAtomItems(original, feed)
		markAtomTextTypes(body, feed)
	case *gofeedjson.Feed:
		normalizeJSONItems(original, feed)
	}
	return feed, nil
}

// newFeedDecoder reads a feed document the way gofeed's parsers do: not
// strictly, so common mistakes still tokenize, and converting a declared
// non-UTF-8 charset. A pass of ours over the document then reads what
// gofeed read.
func newFeedDecoder(body []byte) *xml.Decoder {
	d := xml.NewDecoder(bytes.NewReader(body))
	d.Strict = false
	d.CharsetReader = charset.NewReaderLabel
	return d
}

const (
	xmlNamespace = "http://www.w3.org/XML/1998/namespace"
	// maxBaseExpansionBytes bounds what resolving a document's URLs against
	// its xml:base may cost while gofeed parses it.
	maxBaseExpansionBytes = 8 * DefaultMaxFeedBytes
)

// baseResolvedAttributes are the attributes gofeed resolves against
// xml:base: Atom's URI attributes, and HTML's in content it reads as HTML.
var baseResolvedAttributes = map[string]bool{
	"action": true, "background": true, "cite": true, "codebase": true,
	"data": true, "href": true, "poster": true, "profile": true,
	"scheme": true, "src": true, "uri": true, "usemap": true,
}

// checkBaseExpansion refuses a document whose xml:base would make gofeed
// allocate more than maxBaseExpansionBytes. While it parses, before any
// limit of ours applies, gofeed resolves against the xml:base in scope each
// URI attribute, each URI element's text, and each URL attribute of HTML in
// an element's text. A long base and many short references can turn a small
// document into gigabytes. The estimate never falls short: a resolved URL is
// at most as long as its base and its reference together, and each '<' in
// an element's text starts at most one HTML tag, which resolves at most one
// URL per attribute name.
func checkBaseExpansion(body []byte) error {
	d := newFeedDecoder(body)
	bases := []int{0} // per open element, the length bound of its xml:base
	total := int64(0)
	// The pass ends where the decoder stops. gofeed reads with the same
	// decoder, so it stops there too.
	for token, err := d.Token(); err == nil; token, err = d.Token() {
		cost := int64(0)
		base := bases[len(bases)-1]
		switch t := token.(type) {
		case xml.StartElement:
			for _, attr := range t.Attr {
				if attr.Name.Local != "base" || attr.Name.Space != xmlNamespace || attr.Value == "" {
					continue
				}
				if _, err := url.Parse(attr.Value); err == nil {
					base += len(attr.Value)
				}
			}
			bases = append(bases, base)
			if base == 0 {
				continue
			}
			cost = int64(base)
			for _, attr := range t.Attr {
				if baseResolvedAttributes[strings.ToLower(attr.Name.Local)] {
					cost += int64(base + len(attr.Value))
				}
			}
		case xml.EndElement:
			if len(bases) > 1 {
				bases = bases[:len(bases)-1]
			}
		case xml.CharData:
			if base > 0 {
				tags := int64(bytes.Count(t, []byte("<")))
				cost = tags * int64(len(baseResolvedAttributes)) * int64(base)
			}
		}
		if total += cost; total > maxBaseExpansionBytes {
			return fmt.Errorf("%w: expanded feed links exceed %d bytes", ErrFeedTooLarge, maxBaseExpansionBytes)
		}
	}
	return nil
}

// atomTextTypes reads Atom title and summary types, which gofeed's
// atom.Entry doesn't keep.
type atomTextTypes struct {
	Title   atomTitleType `xml:"http://www.w3.org/2005/Atom title"`
	Entries []struct {
		Title   atomTitleType `xml:"http://www.w3.org/2005/Atom title"`
		Summary *struct {
			Type string `xml:"type,attr"`
		} `xml:"summary"`
	} `xml:"entry"`
}

type atomTitleType struct {
	Type string `xml:"type,attr"`
}

func (title atomTitleType) isHTML() bool {
	switch strings.ToLower(strings.TrimSpace(title.Type)) {
	case "html", "xhtml", "text/html", "application/xhtml+xml":
		return true
	}
	return false
}

// markAtomTextTypes converts HTML feed titles and marks HTML entry titles and summaries whose type is text (RFC 4287
// §3.1.1: the type defaults to text). A document gofeed's decoder can't read
// leaves summaries as HTML.
func markAtomTextTypes(body []byte, feed *gofeed.Feed) {
	var doc atomTextTypes
	if err := newFeedDecoder(body).Decode(&doc); err != nil || len(doc.Entries) != len(feed.Items) {
		return
	}
	if doc.Title.isHTML() {
		feed.Title = plainTitle(feed.Title)
	}
	for i, entry := range doc.Entries {
		if entry.Title.isHTML() {
			markText(feed.Items[i], customTitleIsHTML)
		}
		if entry.Summary != nil && atomTextType(entry.Summary.Type) {
			markText(feed.Items[i], customDescriptionIsText)
		}
	}
}

// normalizeAtomItems marks content whose type is text (RFC 4287 §4.1.3:
// the type defaults to text).
func normalizeAtomItems(source *atom.Feed, feed *gofeed.Feed) {
	if len(source.Entries) != len(feed.Items) {
		return
	}
	for i, entry := range source.Entries {
		item := feed.Items[i]
		if entry == nil || item == nil {
			continue
		}
		checkDate(item, entry.Published, entry.PublishedParsed, &item.PublishedParsed)
		checkDate(item, entry.Updated, entry.UpdatedParsed, &item.UpdatedParsed)
		if entry.Content != nil && atomTextType(entry.Content.Type) {
			markText(feed.Items[i], customContentIsText)
		}
	}
}

func atomTextType(contentType string) bool {
	switch strings.ToLower(strings.TrimSpace(contentType)) {
	case "", "text", "text/plain":
		return true
	default:
		return false
	}
}

// normalizeJSONItems marks plain-text fields and uses external_url for a
// link-only item with an ID; it skips link-only items without an ID.
func normalizeJSONItems(source *gofeedjson.Feed, feed *gofeed.Feed) {
	if len(source.Items) != len(feed.Items) {
		return
	}
	for i, item := range source.Items {
		if item == nil {
			continue
		}
		if item.ContentHTML == "" && item.ContentText != "" {
			markText(feed.Items[i], customContentIsText)
		}
		markText(feed.Items[i], customDescriptionIsText)
		parsed := feed.Items[i]
		checkDate(parsed, parsed.Published, parsed.PublishedParsed, &parsed.PublishedParsed)
		checkDate(parsed, parsed.Updated, parsed.UpdatedParsed, &parsed.UpdatedParsed)
		if strings.TrimSpace(parsed.Title) == "" {
			if body, _ := itemBody(parsed); body == "" {
				if strings.TrimSpace(parsed.GUID) == "" {
					parsed.Link = ""
				} else if parsed.Link == "" {
					parsed.Link = strings.ReplaceAll(item.ExternalURL, "\x00", "")
				}
			}
		}
	}
}

var september = regexp.MustCompile(`(?i)\bSept\b`)

// Check the original date before gofeed's fallback to a different field.
// Keep the raw strings intact because itemKey hashes them.
func checkDate(item *gofeed.Item, raw string, parsed *time.Time, dest **time.Time) {
	if parsed != nil || strings.TrimSpace(raw) == "" {
		return
	}
	if september.MatchString(raw) {
		// The JSON translator exposes gofeed's date parser without an XML round trip.
		translator := gofeed.DefaultJSONTranslator{}
		feed, err := translator.Translate(&gofeedjson.Feed{Items: []*gofeedjson.Item{{DatePublished: september.ReplaceAllString(raw, "Sep")}}})
		if err == nil && feed.Items[0].PublishedParsed != nil {
			*dest = feed.Items[0].PublishedParsed
			return
		}
	}
	if item.Custom == nil {
		item.Custom = map[string]string{}
	}
	if item.Custom[customUnreadDate] == "" {
		item.Custom[customUnreadDate] = raw
	}
}

func markText(item *gofeed.Item, key string) {
	if item == nil {
		return
	}
	if item.Custom == nil {
		item.Custom = map[string]string{}
	}
	item.Custom[key] = "true"
}

// dropNUL removes NUL characters from every field msgvault reads. PostgreSQL
// can't store them, and a JSON feed can carry one as \u0000; one stray NUL
// would otherwise fail the item, or the whole feed when it's in an ID.
func dropNUL(feed *gofeed.Feed) {
	clean := func(value *string) {
		if strings.ContainsRune(*value, 0) {
			*value = strings.ReplaceAll(*value, "\x00", "")
		}
	}
	cleanPeople := func(people []*gofeed.Person) {
		for _, person := range people {
			if person != nil {
				clean(&person.Name)
				clean(&person.URL)
			}
		}
	}
	clean(&feed.Title)
	clean(&feed.Link)
	cleanPeople(feed.Authors)
	for _, item := range feed.Items {
		if item == nil {
			continue
		}
		for _, value := range []*string{
			&item.Title, &item.Link, &item.GUID, &item.Content, &item.Description,
			&item.Published, &item.Updated,
		} {
			clean(value)
		}
		cleanPeople(item.Authors)
		for i := range item.Categories {
			clean(&item.Categories[i])
		}
		for _, enclosure := range item.Enclosures {
			if enclosure != nil {
				clean(&enclosure.URL)
				clean(&enclosure.Type)
				clean(&enclosure.Length)
			}
		}
		if item.Image != nil {
			clean(&item.Image.URL)
		}
	}
}
