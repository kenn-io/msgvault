package feeds

import (
	"testing"
	"time"

	"github.com/mmcdole/gofeed"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAtomTitles(t *testing.T) {
	feed, err := parseFeed([]byte(`<feed xmlns="http://www.w3.org/2005/Atom" xmlns:media="http://search.yahoo.com/mrss/">
<title type="html">News &amp;amp; views</title>
<entry><title type="html">It&amp;#8217;s here &amp;amp; now</title></entry>
<entry><title type="html"><![CDATA[<b>A</b> &amp; B]]></title></entry>
<entry><title type="xhtml"><div xmlns="http://www.w3.org/1999/xhtml">One <b>two</b></div></title></entry>
<entry><title>A &amp;amp; B</title><media:title type="html">Other</media:title></entry>
<entry><title type="html"><![CDATA[I <3 Go -> now]]></title></entry>
<entry><title type="html"><![CDATA[News <!-- A > B --> today]]></title></entry>
<entry><title type="html"><![CDATA[One<br>Two<script>hidden</script>]]></title></entry></feed>`))
	require.NoError(t, err)
	require.Len(t, feed.Items, 7)
	assert.Equal(t, "News & views", feed.Title)
	for i, want := range []string{"It’s here & now", "A & B", "One two", "A &amp; B", "I <3 Go -> now", "News today", "One Two"} {
		assert.Equal(t, want, itemMessage("https://example.org", "", "", feed, feed.Items[i], time.Time{}, new(maxItemHTMLBytes)).Title)
	}

	for _, attrs := range []string{`xmlns="http://purl.org/atom/ns#" version="0.3"`, ""} {
		feed, err := parseFeed([]byte(`<feed ` + attrs + `>
<title type="text/html">News &amp;amp; views</title>
<entry><title type="html">A &amp;amp; B</title></entry></feed>`))
		require.NoError(t, err)
		require.Len(t, feed.Items, 1)
		assert.Equal(t, "News & views", feed.Title)
		assert.Equal(t, "A & B", itemMessage("https://example.org", "", "", feed, feed.Items[0], time.Time{}, new(maxItemHTMLBytes)).Title)
	}
}

func TestMediaDescription(t *testing.T) {
	feed, err := parseFeed([]byte(`<feed xmlns="http://www.w3.org/2005/Atom" xmlns:media="http://search.yahoo.com/mrss/">
<entry><media:group><media:description>First line
Second &amp; last</media:description></media:group></entry>
<entry><summary>Summary</summary><media:description>Ignored</media:description></entry>
<entry><media:description> </media:description><media:description type="html">&lt;b&gt;Video&lt;/b&gt;</media:description></entry>
<entry><media:content><media:group><media:description>Nested</media:description></media:group></media:content></entry></feed>`))
	require.NoError(t, err)
	require.Len(t, feed.Items, 4)
	assert.Equal(t, hashParts("feed")[:feedPrefixChars]+":sha256:"+hashParts("", "", "", "", "First line\nSecond & last"), itemKey("feed", feed.Items[0], ""))
	for i, want := range []string{"First line\nSecond & last", "Summary", "<b>Video</b>", "Nested"} {
		body, plain := itemBody(feed.Items[i])
		assert.Equal(t, want, body)
		assert.Equal(t, i != 2, plain)
	}
}

func TestSeptemberDates(t *testing.T) {
	const date = "Fri, 05 Sept 2025 12:00:00 +0200"
	const sentAt = "2025-09-05T10:00:00Z"
	rss, err := parseFeed([]byte(`<rss version="2.0" xmlns:dc="http://purl.org/dc/elements/1.1/"><channel><item><title>Post</title><pubDate>` + date + `</pubDate><dc:date>2025-10-01T00:00:00Z</dc:date></item></channel></rss>`))
	require.NoError(t, err)
	require.Len(t, rss.Items, 1)
	assert.Equal(t, date, rss.Items[0].Published)
	assert.Equal(t, sentAt, itemMessage("https://example.org", "", "", rss, rss.Items[0], time.Time{}, new(maxItemHTMLBytes)).SentAt)

	atom, err := parseFeed([]byte(`<feed xmlns="http://www.w3.org/2005/Atom"><entry><title>Post</title><updated>` + date + `</updated></entry></feed>`))
	require.NoError(t, err)
	require.Len(t, atom.Items, 1)
	assert.Equal(t, date, atom.Items[0].Updated)
	assert.Equal(t, sentAt, itemMessage("https://example.org", "", "", atom, atom.Items[0], time.Time{}, new(maxItemHTMLBytes)).SentAt)
}

func TestItemLinksShareOneFeedAllowance(t *testing.T) {
	const (
		base        = "https://example.org/feed/"
		published   = `<a href="x">read</a> and some text after it`
		absolute    = `<a href="` + base + `x">read</a> and some text after it`
		enclosure   = "clip.mp3"
		resolvedMP3 = base + enclosure
	)
	build := func(room *int) (string, any) {
		item := &gofeed.Item{Authors: []*gofeed.Person{{Name: "Alice"}}, Content: published, Enclosures: []*gofeed.Enclosure{{URL: enclosure}}}
		message := itemMessage(base, "", "", &gofeed.Feed{}, item, time.Time{}, room)
		enclosures, ok := message.Metadata["enclosures"].([]map[string]any)
		require.True(t, ok)
		return message.BodyHTML, enclosures[0]["url"]
	}
	for _, tc := range []struct {
		name               string
		room, left         int
		wantHTML, wantFile string
	}{
		{"room for both", 100, 100 - 2*len(base), absolute, resolvedMP3},
		{"room for one", len(base), 0, published, resolvedMP3},
		{"one byte short", len(base) - 1, len(base) - 1, published, enclosure},
		{"used up", 0, 0, published, enclosure},
	} {
		t.Run(tc.name, func(t *testing.T) {
			room := tc.room
			html, file := build(&room)
			assert.Equal(t, tc.wantHTML, html)
			assert.Equal(t, tc.wantFile, file)
			assert.Equal(t, tc.left, room)
		})
	}
}
