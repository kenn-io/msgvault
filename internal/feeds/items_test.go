package feeds

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAtomTitles(t *testing.T) {
	feed, err := parseFeed([]byte(`<feed xmlns="http://www.w3.org/2005/Atom" xmlns:media="http://search.yahoo.com/mrss/">
<title type="html">News &amp;amp; views</title>
<entry><title type="html">It&amp;#8217;s here &amp;amp; now</title><media:title>Other</media:title></entry>
<entry><title type="html"><![CDATA[<b>A</b> &amp; B]]></title></entry>
<entry><title type="xhtml"><div xmlns="http://www.w3.org/1999/xhtml">One <b>two</b></div></title></entry>
<entry><title>A &amp;amp; B</title></entry>
<entry><title type="html"><![CDATA[I <3 Go -> now]]></title></entry>
<entry><title type="html"><![CDATA[One<br>Two<script>hidden</script>]]></title></entry></feed>`))
	require.NoError(t, err)
	require.Len(t, feed.Items, 6)
	assert.Equal(t, "News & views", feed.Title)
	for i, want := range []string{"It’s here & now", "A & B", "One two", "A &amp; B", "I <3 Go -> now", "One Two"} {
		assert.Equal(t, want, itemMessage("https://example.org", "", feed, feed.Items[i], time.Time{}).Title)
	}
}

func TestLegacyAtomTitles(t *testing.T) {
	for _, attrs := range []string{`xmlns="http://purl.org/atom/ns#" version="0.3"`, ""} {
		feed, err := parseFeed([]byte(`<feed ` + attrs + `>
<title type="text/html">News &amp;amp; views</title>
<entry><title type="html">A &amp;amp; B</title></entry></feed>`))
		require.NoError(t, err)
		require.Len(t, feed.Items, 1)
		assert.Equal(t, "News & views", feed.Title)
		assert.Equal(t, "A & B", itemMessage("https://example.org", "", feed, feed.Items[0], time.Time{}).Title)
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
	for _, doc := range []string{
		`<rss version="2.0" xmlns:dc="http://purl.org/dc/elements/1.1/"><channel><item><title>Post</title><pubDate>` + date + `</pubDate><dc:date>2025-10-01T00:00:00Z</dc:date></item></channel></rss>`,
		`<rss version="2.0" xmlns:dc="http://purl.org/dc/elements/1.1/"><channel><item><dc:date>` + date + `</dc:date></item></channel></rss>`,
		`<feed xmlns="http://www.w3.org/2005/Atom"><entry><title>Post</title><published>` + date + `</published><updated>2025-10-01T00:00:00Z</updated></entry></feed>`,
	} {
		feed, err := parseFeed([]byte(doc))
		require.NoError(t, err)
		require.Len(t, feed.Items, 1)
		item := feed.Items[0]
		assert.Equal(t, date, item.Published)
		assert.Equal(t, "2025-09-05T10:00:00Z", itemMessage("https://example.org", "", feed, item, time.Time{}).SentAt)
	}
}
