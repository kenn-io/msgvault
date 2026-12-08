package mailkind

import (
	"cmp"
	"encoding/json/v2"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuildPacketProjection(t *testing.T) {
	in := Input{MessageType: "email", SenderEmail: "Merchant <orders@shop.example>", Subject: `Receipt for 123456 from "avery@team"@example.com`,
		BodyText:            "Paid 123456 for buyer@example.com and \"avery@team\"@example.com.\n> old quoted private text\n-- \nSignature private text",
		AttachmentMIMETypes: []string{"application/pdf; name=private-invoice.pdf", "application/pdf", "bad type"}}
	packet, ok := BuildPacket(in)
	require.True(t, ok)
	assert.Equal(t, Packet{SchemaVersion: PacketSchema, SenderDomain: "shop.example",
		Subject: "Receipt for [digits] from [local]@example.com", Excerpt: "Paid [digits] for [local]@example.com and [local]@example.com.",
		Attachments: map[string]int{"application/pdf": 2, "other": 1}}, packet)
	encoded, err := json.Marshal(packet)
	require.NoError(t, err)
	for _, private := range []string{"123456", "buyer@", "avery", "team", "quoted private", "Signature", "private-invoice", "Merchant"} {
		assert.NotContains(t, string(encoded), private)
	}
}

func TestBuildPacketHTMLAndBounds(t *testing.T) {
	for _, tc := range []struct{ name, body, excerpt string }{
		{"flat outlook", `<p>Current note</p><div id="divRplyFwdMsg">From: Sender<br>Sent: Tuesday</div><p>Old note</p>`, "Current note"},
		{"nested outlook", `<div><p>Current note</p><div><p>Lead</p><div><div id="divRplyFwdMsg">From: Sender</div></div><p>Old note</p></div><p>Older note</p></div><p>Oldest note</p>`, "Current note Lead"},
		{"omitted blockquote boundary", `Alpha<blockquote>old</blockquote>Beta`, "Alpha Beta"},
		{"omitted quote class boundary", `Alpha<span class="gmail_quote">old</span>Beta`, "Alpha Beta"},
		{"inline word", `<p>Pur<b>chase</b></p>`, "Purchase"},
		{"signature", `<p>Current note</p><div class="gmail_signature">Private signature</div>`, "Current note"},
		{"all quoted", `<blockquote>Private history</blockquote>`, ""},
		{"all omitted", `<div class="gmail_signature">Private signature</div>`, ""},
		{"outlook header block", "<div class=\"WordSection1\"><p class=\"MsoNormal\">Paid, thanks.</p>\n" +
			"<div style=\"border:none;border-top:solid #E1E1E1 1.0pt\">\n<p class=\"MsoNormal\"><b>From:</b> Alex &lt;alex@example.test&gt;<br>\n" +
			"<b>Sent:</b> Monday, December 1, 2026 10:00 AM<br>\n<b>To:</b> Sam &lt;sam@example.test&gt;<br>\n<b>Subject:</b> Invoice</p>\n" +
			"</div>\n<p class=\"MsoNormal\">Private quoted history</p></div>", "Paid, thanks."},
		{"outlook header divs", `<div>Paid, thanks.</div><div><b>From:</b> Alex</div><div><b>Sent:</b> Monday, December 1, 2026 10:00 AM</div>` +
			`<div><b>Subject:</b> Invoice</div><div>Private quoted history</div>`, "Paid, thanks."},
		{"inline text before outlook header", `Paid, thanks.<div><b>From:</b> Alex<br><b>Sent:</b> Monday, December 1, 2026 10:00 AM<br>` +
			`<b>Subject:</b> Invoice</div><div>Private quoted history</div>`, "Paid, thanks."},
		{"gmail quote", `<div dir="ltr">Paid, thanks.</div><br><div class="gmail_quote gmail_quote_container"><div dir="ltr" class="gmail_attr">` +
			`On Mon, Dec 1, 2026 at 10:00 AM Alex &lt;alex@example.test&gt; wrote:<br></div><blockquote class="gmail_quote">Private quoted history</blockquote></div>`, "Paid, thanks."},
		{"gmail attribution outside quote", `<div dir="ltr">Paid, thanks.</div><div>On Mon, Dec 1, 2026 at 10:00 AM Alex &lt;alex@example.test&gt; wrote:</div>` +
			`<blockquote class="gmail_quote">Private quoted history</blockquote>`, "Paid, thanks."},
		{"apple mail quote", `<div>Paid, thanks.</div><div><br><div>On Dec 1, 2026, at 10:00, Alex &lt;alex@example.test&gt; wrote:</div><br>` +
			`<blockquote type="cite"><div>Private quoted history</div></blockquote></div>`, "Paid, thanks."},
		{"signature after line break", `<div>Paid, thanks.<br>-- <br>Alex Example<br>Billing team</div>`, "Paid, thanks."},
		{"signature block", `<div>Paid, thanks.</div><div>--&nbsp;</div><div>Alex Example</div>`, "Paid, thanks."},
		{"signature and quoted history", `<div>Paid, thanks.</div><div>-- <br>Alex Example</div><div><b>From:</b> Sam<br>` +
			`<b>Sent:</b> Monday, December 1, 2026 10:00 AM<br><b>Subject:</b> Invoice</div><div>Private quoted history</div>`, "Paid, thanks."},
		{"preformatted", "<pre>Paid\n  12 EUR</pre><p>Thanks</p>", "Paid 12 EUR Thanks"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, plain := range []string{"", tc.excerpt + " Private flattened history"} {
				packet, ok := BuildPacket(Input{Subject: "Purchase notice", BodyText: plain, BodyHTML: tc.body})
				require.True(t, ok)
				assert.Equal(t, tc.excerpt, packet.Excerpt)
			}
		})
	}
	packet, ok := BuildPacket(Input{Subject: "Your receipt", BodyHTML: `<div>Paid <b>12</b> EUR.<script>script private</script><style>style private</style><div class="gmail_quote">quoted private</div></div>`})
	require.True(t, ok)
	assert.Equal(t, "Paid 12 EUR.", packet.Excerpt)
	packet, ok = BuildPacket(Input{BodyHTML: `<head><title>Hidden title</title><style>hidden style</style><p>Visible receipt body</p>`})
	require.True(t, ok)
	assert.Equal(t, "Visible receipt body", packet.Excerpt)
	for _, in := range []Input{
		{MessageType: "chat", Subject: "receipt"},
		{ConversationType: "direct_chat", Subject: "receipt", BodyText: "Paid 12 EUR."},
		{IsFromMe: true, Subject: "receipt"},
		{Subject: "Your verification code", BodyText: "Use code 432198 to sign in."},
		{Subject: "Order", BodyHTML: `<script type="application/ld+json">{"@context":"https://schema.org","@type":"Order","orderNumber":"ORD-A"}</script>`},
		{Subject: "receipt", BodyText: strings.Repeat("x", (1<<20)+1)},
		{Subject: "receipt", BodyHTML: strings.Repeat("<b></b>", 17000)},
	} {
		_, ok := BuildPacket(in)
		assert.False(t, ok)
	}
	packet, ok = BuildPacket(Input{Subject: strings.Repeat("界", 300), BodyText: strings.Repeat("界", 1600)})
	require.True(t, ok)
	assert.Equal(t, 256, utf8.RuneCountInString(packet.Subject))
	assert.Equal(t, 1500, utf8.RuneCountInString(packet.Excerpt))
}

func TestPacketMasksBeforeTruncation(t *testing.T) {
	masked := func(value string, limit int) string {
		out, clean := boundedMasked(outboundNormalize(value), limit)
		require.True(t, clean, value)
		return out
	}
	assert.Equal(t, "[local]@example.com [local]@example.org [digits]", masked(`"Example Person"@example.com 例子@example.org １２３４５`, 100))
	assert.Equal(t, "[local]@ex", masked("longprivatepart@example.com", 10))
	assert.Equal(t, "[local]@例子.example.test [local]@[address]", masked("recipient@例子.example.test admin@[IPv6:2001:db8::1]", 100))

	packet, ok := BuildPacket(Input{
		Subject:  strings.Repeat("x", 245) + "recipient@例子.example.test",
		BodyText: "Contact admin@[IPv6:2001:db8::1] about this notice.",
	})
	require.True(t, ok)
	assert.NotContains(t, packet.Subject, "recipient")
	assert.Contains(t, packet.Subject, "[local]@")
	assert.NotContains(t, packet.Excerpt, "admin")
	assert.Contains(t, packet.Excerpt, "[local]@[address]")

	// Control characters are removed before masking, so they cannot split an
	// address or a digit run past it.
	packet, ok = BuildPacket(Input{Subject: "Order 12\x0134 for alice@\x01example.test", BodyText: "Ship to bob\x01@example.test, ref 98\x0076."})
	require.True(t, ok)
	assert.Equal(t, "Order [digits] for [local]@example.test", packet.Subject)
	assert.Equal(t, "Ship to [local]@example.test, ref [digits].", packet.Excerpt)
}

func TestPacketMasksLinkTokensBeforeBounds(t *testing.T) {
	for _, in := range []Input{
		{Subject: "Purchase //intranet/r?ticket=AbCdEfGhIj", BodyText: "Track //intranet/r?ticket=AbCdEfGhIj"},
		{Subject: "Purchase https://shop.example/r?ref=abc'SecretPart", BodyText: "Track shop.example/r?ref=abc'SecretPart"},
		{Subject: "Purchase (track.shop.example/r?t=AbCdEfGhIj).", BodyText: "Track shop.example/AbCdEfGhIj?q=secret#token; contact mailto:buyer@example.test?subject=private"},
		{Subject: "Purchase https://shop.example/r?t=AbCdEfGhIj", BodyText: "Track https://shop.example/AbCdEfGhIj?q=secret#token and www.example.test/x?key=private"},
		{BodyHTML: `<p>Track <a href="https://shop.example/r?t=AbCdEfGhIj">your shipment</a> https://shop.example/AbCdEfGhIj</p>`},
	} {
		packet, ok := BuildPacket(in)
		require.True(t, ok)
		data, err := json.Marshal(packet)
		require.NoError(t, err)
		for _, token := range []string{"AbCdEfGhIj", "SecretPart", "secret", "private", "https://", "www.example"} {
			assert.NotContains(t, string(data), token)
		}
	}
	for _, in := range []Input{
		{Subject: "Sign in", BodyText: "Use https://login.example.test/auth?t=AbCdEfGhIjKlMnOpQrStUvWxYzAbCdEfGh to sign in"},
		{BodyHTML: `<p>Reset your password <a href="https://login.example.test/reset?t=AbCdEfGhIjKlMnOpQrStUvWxYzAbCdEfGh">here</a></p>`},
	} {
		_, ok := BuildPacket(in)
		assert.False(t, ok)
	}
}

// Every text field of Input must be routed through evidenceFields, so a new
// field cannot skip the credential check.
func TestEvidenceFieldsCoverInput(t *testing.T) {
	listed := map[string]bool{}
	for _, field := range (Input{}).evidenceFields() {
		listed[field.name] = true
	}
	inputType := reflect.TypeFor[Input]()
	for field := range inputType.Fields() {
		if field.Type.Kind() == reflect.String || field.Type == reflect.TypeFor[[]string]() {
			assert.True(t, listed[field.Name], "evidenceFields must list %s", field.Name)
		}
	}
}

// A credential in any single evidence field makes the message ineligible;
// fields that reach the packet still show their masking.
func TestBuildPacketChecksEveryEvidenceField(t *testing.T) {
	const credential = "Your verification code is 482913"
	base := Input{Subject: "Purchase notice", BodyText: "Your purchase has been paid."}
	_, ok := BuildPacket(base)
	require.True(t, ok)
	for _, field := range base.evidenceFields() {
		t.Run(field.name, func(t *testing.T) {
			in := base
			value := reflect.ValueOf(&in).Elem().FieldByName(field.name)
			if value.Kind() == reflect.String {
				value.SetString(credential)
			} else {
				value.Set(reflect.ValueOf([]string{credential}))
			}
			_, ok := BuildPacket(in)
			assert.False(t, ok)
		})
	}
	packet, ok := BuildPacket(Input{Subject: "Order 48291377 for alice@example.test", SenderEmail: "Shop <billing@shop.example>",
		BodyText: "Paid at https://shop.example/r?t=AbCdEfGh.\n-- \nAlice Example\n", AttachmentMIMETypes: []string{"application/PDF", "bogus"},
		AttachmentNames: []string{"alice-private.pdf"}, Recipients: []string{"Alice", "alice@example.test"}, Labels: []string{"Private label"},
		ConversationTitle: "Private title", SenderName: "Private sender", ListID: "private.list.example"})
	require.True(t, ok)
	assert.Equal(t, Packet{SchemaVersion: PacketSchema, SenderDomain: "shop.example", Subject: "Order [digits] for [local]@example.test",
		Excerpt: "Paid at [url]", Attachments: map[string]int{"application/pdf": 1, "other": 1}}, packet)
}

// HTML layout can join a credential cue and its code that the raw markup
// keeps in separate blocks; the outbound text is checked as well.
func TestBuildPacketChecksOutboundText(t *testing.T) {
	_, ok := BuildPacket(Input{Subject: "Account notice", BodyHTML: "<div>Your verification</div><div>code is AB12CD</div>"})
	assert.False(t, ok)
	packet, ok := BuildPacket(Input{Subject: "Account notice", BodyHTML: "<div>Your order</div><div>ships today</div>"})
	require.True(t, ok)
	assert.Equal(t, "Your order ships today", packet.Excerpt)
}

// One row per bypass class from the adversarial review: each input must be
// ineligible, or reach the packet only as the masked text shown.
func TestBuildPacketOutboundBypasses(t *testing.T) {
	const ineligible = "<ineligible>"
	for _, tc := range []struct{ name, body, html, excerpt string }{
		{"cue split by punctuation", "Your verification -- code: AB12CD", "", ineligible},
		{"cue split by zero-width space", "Your verifi\u200bcation code is below", "", ineligible},
		{"cue in fullwidth letters", "Ｙｏｕｒ ｐａｓｓｗｏｒｄ was changed", "", ineligible},
		{"cue split across HTML blocks", "", "<div>Your sign-</div><div>in code follows</div>", ineligible},
		{"backup codes without a code", "Keep your backup codes somewhere safe", "", ineligible},
		{"API key", "Your new API key is ready", "", ineligible},
		{"PIN", "Your card PIN was reset", "", ineligible},
		{"access token", "The access token expires soon", "", ineligible},
		{"digits split by separators", "Call 555-123-4567 or (555) 123 4567, ref 12.34.56", "", "Call [digits] or ([digits], ref [digits]"},
		{"digits split by invisible characters", "Ref 12\u200b34 and 56\u00ad78 and 9\x0101\u20602", "", "Ref [digits] and [digits] and [digits]"},
		{"non-ASCII decimal digits", "Ref \u0664\u0665\u0666\u0667 and ١٢٣٤", "", "Ref [digits] and [digits]"},
		{"IPv4 address", "Sign-ups from 192.168.10.20 today", "", "Sign-ups from [ip] today"},
		{"letter-digit token", "Order AB12CD shipped", "", "Order [code] shipped"},
		{"spaced email", "Write to alice @ example.test", "", "Write to [local]@example.test"},
		{"bracketed email", "Write to alice [at] example [dot] test", "", "Write to [email]"},
		{"spelled-out email", "Write to alice at example dot test", "", "Write to [email]"},
		{"email split by invisible characters", "Write to alice@\u200bexample.test", "", "Write to [local]@example.test"},
		{"email in leftover entities", "Write to alice&#64;example.test or bob&amp;#64;example.test", "", "Write to [local]@example.test or [local]@example.test"},
		{"path-only link", "Open /account/reset/AbCdEfGhIjKl now", "", "Open [url] now"},
		{"wrapped link", "Open https://shop.example/r?t=AbCd\nEfGh_1234 now", "", "Open [url] now"},
		{"raw-text HTML elements", "", "<p>Thanks</p><noscript>alice@example.test</noscript><xmp>Private xmp</xmp><noembed>Private</noembed><iframe>Private</iframe>", "Thanks"},
		{"harmless text", "Your order ships today", "", "Your order ships today"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			packet, ok := BuildPacket(Input{Subject: "Account notice", SenderEmail: "Shop <billing@mail.shop.example>", BodyText: tc.body, BodyHTML: tc.html})
			if tc.excerpt == ineligible {
				assert.False(t, ok, packet.Excerpt)
				return
			}
			require.True(t, ok)
			assert.Equal(t, tc.excerpt, packet.Excerpt)
			assert.Equal(t, "shop.example", packet.SenderDomain)
		})
	}
}

// The final invariant fails closed without relying on the masks.
func TestOutboundCleanInvariant(t *testing.T) {
	clean := Packet{SenderDomain: "mail2024.example", Subject: "[local]@example.test [url] [digits] [code]", Attachments: map[string]int{"application/pdf": 1, "other": 1}}
	assert.True(t, outboundClean(clean))
	for _, packet := range []Packet{
		{Subject: "alice@example.test"},
		{Excerpt: "write to alice @ example.test"},
		{Excerpt: "see https://example.test/r"},
		{Excerpt: "see WWW.example.test"},
		{Excerpt: "ref 1 2 3 4"},
		{Excerpt: "ref 12-34"},
		{Excerpt: "code ab12"},
		{Excerpt: "track /r?t=abcdef"},
		{Excerpt: "track ?t=abcdef"},
		{Excerpt: "open [url] tail_part"},
		{Excerpt: "open [url] [url] tail_part"},
		{Excerpt: "open /aBcDeFgHiJkL"},
		{Excerpt: "track r?t=AbCdEf"},
		{SenderDomain: "shop.example/path"},
		{Attachments: map[string]int{"application/x-private-name": 1}},
	} {
		assert.False(t, outboundClean(packet), "%+v", packet)
	}
}

// Round two of the adversarial review: one row per input it traced through the
// first fix.
func TestBuildPacketOutboundRoundTwo(t *testing.T) {
	const ineligible = "<ineligible>"
	for _, tc := range []struct{ name, subject, body, html, excerpt string }{
		// Codes after a bare "code".
		{"letters-only code", "", "Your code is QXRTWM", "", ineligible},
		{"Steam Guard letters", "", "Your Steam Guard code: FKQRT", "", ineligible},
		{"Steam Guard mixed", "", "Steam Guard code: F7K2Q", "", ineligible},
		{"French verification code", "", "Votre code de vérification est « QXRTWM »", "", ineligible},
		{"French quoted mixed code", "", "Votre code « K7X3Q2P »", "", ineligible},
		{"French quoted letters code", "", "Votre code est « QXRTWM »", "", ineligible},
		{"confirmation code with hyphen", "", "confirmation code: QXR-TWM", "", ineligible},
		{"hyphen-split code", "", "Your code is X7K-2QP", "", ineligible},
		{"lowercase letters code", "", "Your code is qxrtwm", "", ineligible},
		{"spaced letters code", "", "Your code is Q X R T W M", "", ineligible},
		{"cue in subject, code in body", "Your code", "qxrtwm", "", ineligible},
		{"long hyphenated code", "", "Your code: qxrt-wmpl-zkab", "", ineligible},
		{"code that is not a secret", "", "Your code is ready", "", ineligible},
		{"en-dash digits after a cue", "", "Your code is 48\u201329\u201313", "", ineligible},
		{"spaced five-letter code", "", "Your code: Q X R T W", "", ineligible},
		{"mixed-case letters code", "", "Your code: QxRtWm", "", ineligible},
		{"short code after colon", "", "code: K7XQ", "", ineligible},
		{"em-dash gap", "", "code — K7X3Q2P", "", ineligible},
		{"bidi isolates around digits", "", "Your code is \u2068482 913\u2069", "", ineligible},
		{"bidi isolates around mixed code", "", "Your code is \u2068K7X3Q2P\u2069", "", ineligible},
		{"marks inside digits", "", "Your code is 48\u200e29\u200e13", "", ineligible},
		{"subject cue with code in body", "Your verification code", "K7X3Q2P", "", ineligible},
		// Secrets named by other words.
		{"temporary password", "", "Your temporary password is Xq7mPz2Lk9Wb", "", ineligible},
		{"API token", "", "API token ghp_aB1cD2eF3gH4iJ5kL6", "", ineligible},
		{"CVV", "", "CVV 123", "", ineligible},
		{"cue only in title", "Account update", "", "<title>Your recovery codes</title><p>qxrt-wmpl-zkab</p>", ineligible},
		{"cue only in quoted text", "", "Thanks for your order.\n> Your recovery codes: qxrt-wmpl", "", ineligible},
		{"comment in address", "", "Write to alice(comment)@example.test", "", ineligible},
		// Masks.
		{"code without a cue", "", "Use Tr4#bQ9z today", "", "Use [code] today"},
		{"all-caps code", "", "Shipped by FKQRTX", "", "Shipped by [code]"},
		{"hyphen-split token", "", "Ref K7-XQ2 and X7K-2QP", "", "Ref [code] and [code]"},
		{"bidi isolates around a reference", "", "Ref \u2068482 913\u2069", "", "Ref [digits]"},
		{"colon digits", "", "Ref 48:29:13", "", "Ref [digits]"},
		{"pipe digits", "", "Ref 48|29|13", "", "Ref [digits]"},
		{"underscore digits", "", "Ref 48_29_13", "", "Ref [digits]"},
		{"comma digits", "", "Ref 4, 8, 2, 9", "", "Ref [digits]"},
		{"superscript digits", "", "Ref ⁴⁸²⁹¹³", "", "Ref [digits]"},
		{"keycap digits", "", "Ref 4\ufe0f\u20e38\ufe0f\u20e32\ufe0f\u20e39\ufe0f\u20e3", "", "Ref [digits]"},
		{"fullwidth code", "", "Ref ＡＢ１２ＣＤ", "", "Ref [code]"},
		{"numeric entities", "", "Ref &#52;&#56;&#50;&#57;&#49;&#51;", "", "Ref [digits]"},
		{"fullwidth at sign", "", "Write to alice＠example.test", "", "Write to [local]@example.test"},
		{"no-break space after at sign", "", "Write to alice@\u00a0example.test", "", "Write to [local]@example.test"},
		{"zero-width space before path", "", "Open login.example.test\u200b/reset?t=AbCdEf now", "", "Open [url] now"},
		{"letters-only wrapped tail", "", "Open https://x.test/reset?t=AbCdEf\nGhIjKlMn now", "", "Open [url] now"},
		{"link wrapped over three lines", "", "Open https://x.test/reset?t=AbCd\nEfGhIjKl\nMnOpQrSt now", "", "Open [url] now"},
		{"adjacent links before a wrapped tail", "", "Open https://shop.example/a https://shop.example/b?t=part\nprivate_tail now", "", "Open [url] now"},
		{"adjacent links before a letters-only tail", "", "Open https://shop.example/a\nhttps://shop.example/b?t=part\nPrivateTail now", "", "Open [url] now"},
		{"wrapped tail after a link on the line before", "", "Track https://shop.example/a\nhttps://shop.example/b?ref=AbCd\nEfGhIjKlMnOpQrSt", "", "Track [url]"},
		{"wrapped tail after two links on one line", "", "Track https://shop.example/a https://shop.example/r?t=abc\nprivate_tail", "", "Track [url]"},
		{"many wrapped tails", "", "Track https://shop.example/a" + strings.Repeat("\nabcdefgh", 1000) + " today", "", "Track [url] today"},
		{"query parameter without a leading slash", "", "Track r?t=AbCdEfGhIj", "", "Track [url]"},
		{"query parameter after an ampersand", "", "Use x&ref=AbCd now", "", "Use [url] now"},
		{"short wrapped tail", "", "Track https://shop.example/r?t=AbCd\nEfGhIj", "", "Track [url]"},
		{"en-dash digits", "", "Ref 48\u201329\u201313", "", "Ref [digits]"},
		{"em-dash digits", "", "Ref 48\u201429\u201413", "", "Ref [digits]"},
		{"single-segment path", "", "Open /aBcDeFgHiJkL now", "", "Open [url] now"},
		{"single-segment path in a link", "", "", `<p>Open <a href="/aBcDeFgHiJkL">/aBcDeFgHiJkL</a> now</p>`, "Open [url] now"},
		{"single-segment path after a colon", "", "Link:/aBcDeF now", "", "Link:[url] now"},
		{"link wrapped over four lines", "", "Open https://x.test/reset?t=AbCd\nEfGhIjKl\nMnOpQrSt\nUvWxYzAb now", "", "Open [url] now"},
		{"quote inside a link", "", "Open https://shop.example/r?ref=abc\"SecretPart now", "", "Open [url] now"},
		{"short path-only link", "", "Open /r/AbCdEfGhIj now", "", "Open [url] now"},
		{"one-segment link with a query", "", "Track /r?t=abcdef now", "", "Track [url] now"},
		{"query without a path", "", "Track ?t=abcdef now", "", "Track [url] now"},
		{"bracketed relative link", "", "Track (/r?t=abcdef) now", "", "Track ([url] now"},
		{"plaintext element", "", "", "<p>Thanks</p><plaintext>alice@example.test", "Thanks"},
		{"noframes element", "", "", "<p>Thanks</p><noframes>Private</noframes>", "Thanks"},
		// Coverage: these still send.
		{"promo code", "", "Use promo code SAVE10 at checkout", "", "Use promo code [code] at checkout"},
		{"zip code", "", "Enter your zip code to see delivery times", "", "Enter your zip code to see delivery times"},
		{"word starting with code", "", "Codex shipped your order", "", "Codex shipped your order"},
		{"social handle", "", "Follow @shop for updates", "", "Follow @[handle] for updates"},
		{"lone at sign", "", "Price @ $5", "", "Price at $5"},
		{"time after at", "", "Arriving at 10.30", "", "Arriving at [digits]"},
		{"domain after at", "", "Look at example.test", "", "Look at example.test"},
		{"text in a script without case", "", "ご注文の商品を発送しました", "", "ご注文の商品を発送しました"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			subject := cmp.Or(tc.subject, "Account notice")
			packet, ok := BuildPacket(Input{Subject: subject, BodyText: tc.body, BodyHTML: tc.html})
			if tc.excerpt == ineligible {
				assert.False(t, ok, packet.Excerpt)
				return
			}
			require.True(t, ok)
			assert.Equal(t, tc.excerpt, packet.Excerpt)
		})
	}
	for _, cue := range []string{"Your api token rotated", "The client secret changed", "Store the secret key", "Write down your recovery phrase",
		"Keep the seed phrase", "new pwd attached", "passwd reset", "Ihr Kennwort", "Ihr Passwort", "Tu contraseña", "Votre mot de passe",
		"Tu código de verificación", "Votre code de vérification", "Ihr Bestätigungscode", "Ihr Sicherheitscode"} {
		_, ok := BuildPacket(Input{Subject: "Account notice", BodyText: cue})
		assert.False(t, ok, cue)
	}
}

// Privately run public suffixes such as github.io would disclose a tenant
// name, so the packet keeps the ICANN registrable domain.
func TestRegistrableDomain(t *testing.T) {
	for host, want := range map[string]string{
		"mail.shop.example": "shop.example", "shop.example": "shop.example", "alice.github.io": "github.io",
		"alice.blogspot.com": "blogspot.com", "mail.shop.co.uk": "shop.co.uk", "co.uk": "", "example": "", "": "",
	} {
		assert.Equal(t, want, registrableDomain(host), host)
	}
}
