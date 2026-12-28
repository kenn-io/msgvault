package senderauth

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestEvaluate(t *testing.T) {
	const pass = "mx.google.com; spf=pass smtp.mailfrom=sender@example.test; dkim=pass header.d=example.test; dmarc=pass header.from=example.test"
	for _, tc := range []struct {
		name, from, displayed, results string
		want                           Verdict
	}{
		{"folded comments", "Sender <sender@example.test>", "sender@example.test", "mx.google.com (receiver);\r\n\tspf=pass (sender (nested)) smtp.mailfrom=sender@example.test;\r\n\tdkim=pass header.d=example.test; dmarc=pass (policy) header.from=example.test", Verdict{true, "example.test", "mx.google.com", "pass", "pass", "pass"}},
		{"no-colon header", "sender@example.test", "sender@example.test", pass + "\r\nBroken header", Verdict{true, "example.test", "mx.google.com", "pass", "pass", "pass"}},
		{"quoted From domain", "sender@example.test", "sender@example.test", `mx.google.com; dmarc=pass header.from="example.test"`, Verdict{AuthservID: "mx.google.com", DMARC: "pass"}},
		{"windows-1252 name", "=?windows-1252?Q?Jos=E9?= <sender@example.test>", "sender@example.test", pass, Verdict{true, "example.test", "mx.google.com", "pass", "pass", "pass"}},
		{"quoted policy note", "sender@example.test", "sender@example.test", `mx.google.com; dmarc=pass header.from=other.test policy.note="details header.from=example.test here"`, Verdict{Domain: "other.test", AuthservID: "mx.google.com", DMARC: "pass"}},
		{"case insensitive pin", "sender@example.test", "sender@example.test", "MX.GOOGLE.COM; dmarc=pass header.from=EXAMPLE.TEST", Verdict{Verified: true, Domain: "example.test", AuthservID: "MX.GOOGLE.COM", DMARC: "pass"}},
		{"untrusted topmost", "sender@example.test", "sender@example.test", "untrusted.example.test; dmarc=pass header.from=example.test\r\nAuthentication-Results: " + pass, Verdict{}},
		{"lower same ID", "sender@example.test", "sender@example.test", "mx.google.com; spf=pass\r\nAuthentication-Results: " + pass, Verdict{AuthservID: "mx.google.com", SPF: "pass"}},
		{"wrong reported domain", "sender@example.test", "sender@example.test", "mx.google.com; dmarc=pass header.from=other.test", Verdict{Domain: "other.test", AuthservID: "mx.google.com", DMARC: "pass"}},
		{"wrong displayed domain", "sender@example.test", "sender@other.test", pass, Verdict{Domain: "example.test", AuthservID: "mx.google.com", SPF: "pass", DKIM: "pass", DMARC: "pass"}},
		{"two senders", "sender@example.test, other@example.test", "sender@example.test", pass, Verdict{Domain: "example.test", AuthservID: "mx.google.com", SPF: "pass", DKIM: "pass", DMARC: "pass"}},
		{"comment injection", "sender@example.test", "sender@example.test", "mx.google.com; spf=pass (ignored; dmarc=pass header.from=example.test)", Verdict{AuthservID: "mx.google.com", SPF: "pass"}},
		{"quoted semicolon", "sender@example.test", "sender@example.test", `mx.google.com; spf=pass smtp.mailfrom="a; dmarc=pass header.from=example.test"`, Verdict{AuthservID: "mx.google.com", SPF: "pass"}},
		{"policy and first results", "sender@example.test", "sender@example.test", "mx.google.com; dkim=policy; dkim=fail; dmarc=fail header.from=example.test; dmarc=pass header.from=example.test", Verdict{Domain: "example.test", AuthservID: "mx.google.com", DKIM: "policy", DMARC: "fail"}},
		{"any DKIM pass", "sender@example.test", "sender@example.test", "mx.google.com; dkim=fail header.d=third-party.test; dkim=pass header.d=example.test; dkim=fail header.d=other.test; dmarc=pass header.from=example.test", Verdict{Verified: true, Domain: "example.test", AuthservID: "mx.google.com", DKIM: "pass", DMARC: "pass"}},
		{"Unicode From domain", "sender@bücher.test", "sender@bücher.test", "mx.google.com; dmarc=pass header.from=xn--bcher-kva.test", Verdict{Verified: true, Domain: "xn--bcher-kva.test", AuthservID: "mx.google.com", DMARC: "pass"}},
		{"Unicode reported domain", "sender@xn--bcher-kva.test", "sender@xn--bcher-kva.test", "mx.google.com; dmarc=pass header.from=bücher.test", Verdict{Verified: true, Domain: "bücher.test", AuthservID: "mx.google.com", DMARC: "pass"}},
		{"punycode displayed domain", "sender@bücher.test", "sender@xn--bcher-kva.test", "mx.google.com; dmarc=pass header.from=bücher.test", Verdict{Verified: true, Domain: "bücher.test", AuthservID: "mx.google.com", DMARC: "pass"}},
		{"first empty result", "sender@example.test", "sender@example.test", "mx.google.com; dmarc= header.from=other.test; dmarc=pass header.from=example.test", Verdict{Domain: "other.test", AuthservID: "mx.google.com"}},
		{"quoted local part", `"a@b c"@example.test`, "a@b c@example.test", pass, Verdict{true, "example.test", "mx.google.com", "pass", "pass", "pass"}},
		{"UTF-8 and mailbox comment", "Séndér <sender@example.test>", "sender@example.test", "mx.google.com; spf=pass smtp.mailfrom=sender(comment)@example.test; dmarc=pass header.from=example.test", Verdict{Verified: true, Domain: "example.test", AuthservID: "mx.google.com", SPF: "pass", DMARC: "pass"}},
		{"unterminated comment", "sender@example.test", "sender@example.test", pass + " (", Verdict{}},
		{"missing results", "sender@example.test", "sender@example.test", "", Verdict{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			block := "From: " + tc.from + "\r\n"
			if tc.results != "" {
				block += "Authentication-Results: " + tc.results + "\r\n"
			}
			block += "\r\n"
			assert.Equal(t, &tc.want, Evaluate([]byte(block), []string{"mx.google.com"}, tc.displayed))
		})
	}
}

func TestVerifiedMailbox(t *testing.T) {
	const results = "\r\nAuthentication-Results: mx.example.test; dmarc=pass header.from=xn--bcher-kva.test\r\n\r\n"
	for _, tc := range []struct {
		from, displayed string
		want            bool
	}{
		{"Alice <Alice+work@bücher.test>", "alice+work@xn--bcher-kva.test", true},
		{"alice+work@bücher.test", "alice@bücher.test", false},
		{"alice@bücher.test", "bob@bücher.test", false},
		{`"a@b c"@bücher.test`, "a@b c@bücher.test", true},
	} {
		block := []byte("From: " + tc.from + results)
		pins := []string{"mx.example.test"}
		assert.True(t, Evaluate(block, pins, tc.displayed).Verified, tc.from)
		assert.Equal(t, tc.want, VerifiedMailbox(block, pins, tc.displayed), tc.from)
	}
}

func TestVerifiedMailboxMalformedHeaders(t *testing.T) {
	const from = "sender@example.test"
	pins := []string{"mx.example.test"}
	for _, dmarc := range []string{"pass", "fail"} {
		t.Run(dmarc, func(t *testing.T) {
			block := []byte("From: " + from + "\r\nAuthentication-Results: mx.example.test; dmarc=" +
				dmarc + " header.from=example.test\r\nBroken header\r\n\r\n")
			verdict := Evaluate(block, pins, from)
			assert.Equal(t, dmarc, verdict.DMARC)
			assert.Equal(t, dmarc == "pass", verdict.Verified)
			assert.False(t, VerifiedMailbox(block, pins, from))
		})
	}
}

func TestFailed(t *testing.T) {
	for results, want := range map[string]bool{
		"mx.google.com; spf=pass smtp.mailfrom=other.test; dmarc=fail (p=NONE sp=NONE dis=NONE) header.from=example.test": true,
		"spf=fail smtp.mailfrom=a.test; dkim=none; DMARC=Fail action=none header.from=example.test;compauth=fail":         true,
		"mx.google.com; dmarc=pass (was dmarc=fail) header.from=example.test":                                             false,
		`mx.google.com; spf=pass reason="dmarc=fail"; dmarc=pass`:                                                         false,
		"mx.google.com; spf=fail; dkim=fail":                                                                              false,
		"":                                                                                                                false,
	} {
		assert.Equal(t, want, Failed(results), results)
	}
}
