package mailkind

import (
	"encoding/json/v2"
	"reflect"
	"strings"
	"testing"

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
		Subject: "receipt [other]", Excerpt: "paid [other]",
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
				expected := map[string]string{"Current note": "[other]", "Current note Lead": "[other]", "Alpha Beta": "[other]", "Purchase": "purchase", "": "", "Paid, thanks.": "paid [other]", "Paid 12 EUR Thanks": "paid [other]"}
				assert.Equal(t, expected[tc.excerpt], packet.Excerpt)
			}
		})
	}
	packet, ok := BuildPacket(Input{Subject: "Your receipt", BodyHTML: `<div>Paid <b>12</b> EUR.<script>script private</script><style>style private</style><div class="gmail_quote">quoted private</div></div>`})
	require.True(t, ok)
	assert.Equal(t, "paid [other]", packet.Excerpt)
	packet, ok = BuildPacket(Input{BodyHTML: `<head><title>Hidden title</title><style>hidden style</style><p>Visible receipt body</p>`})
	require.True(t, ok)
	assert.Equal(t, "[other] receipt [other]", packet.Excerpt)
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
	packet, ok = BuildPacket(Input{Subject: strings.Repeat("order ", 100), BodyText: strings.Repeat("receipt ", 300)})
	require.True(t, ok)
	assert.LessOrEqual(t, len(packet.Subject), 256)
	assert.LessOrEqual(t, len(packet.Excerpt), 1500)
	assert.Equal(t, "order", strings.Fields(packet.Subject)[len(strings.Fields(packet.Subject))-1])
	assert.Equal(t, "receipt", strings.Fields(packet.Excerpt)[len(strings.Fields(packet.Excerpt))-1])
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
// fields that reach the packet are tokenized.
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
	assert.Equal(t, Packet{SchemaVersion: PacketSchema, SenderDomain: "shop.example", Subject: "order [other]",
		Excerpt: "paid [other]", Attachments: map[string]int{"application/pdf": 1, "other": 1}}, packet)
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
