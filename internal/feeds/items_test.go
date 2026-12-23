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
<entry><title>A &amp;amp; B</title></entry></feed>`))
	require.NoError(t, err)
	require.Len(t, feed.Items, 4)
	assert.Equal(t, "News & views", feed.Title)
	for i, want := range []string{"It’s here & now", "A & B", "One two", "A &amp; B"} {
		assert.Equal(t, want, itemMessage("https://example.org", "", feed, feed.Items[i], time.Time{}).Title)
	}
}
