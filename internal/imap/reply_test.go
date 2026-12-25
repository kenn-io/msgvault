package imap

import (
	"net/mail"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuildReply(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	parent := "From: Test User <user@example.com>\r\n" +
		"To: alice@example.com\r\n" +
		"Reply-To: Test User <user@example.com>\r\n" +
		"Subject: Re: Café notes\r\n" +
		"Message-ID: <parent@example.com>\r\n" +
		"References: <root@example.com>\r\n" +
		"\r\nparent body\r\n"
	draft, err := BuildReply([]byte(parent), "alice@example.com", "body-secret-731\nsecond line", time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC), "reply@example.com")
	requirements.NoError(err)
	t.Log(`reply composition accepts --body= and emits full References plus CRLF text/plain MIME`)
	assertions.Contains(string(draft.Raw), "In-Reply-To: <parent@example.com>")
	assertions.Contains(string(draft.Raw), "References: <root@example.com> <parent@example.com>")
	assertions.Contains(string(draft.Raw), "Subject: =?UTF-8?")
	assertions.Contains(string(draft.Raw), "Content-Transfer-Encoding: quoted-printable")
	assertions.Equal("Re: Café notes", draft.Parsed.Subject)
	assertions.Equal("body-secret-731\nsecond line", strings.TrimSpace(strings.ReplaceAll(draft.Parsed.BodyText, "\r\n", "\n")))
}

func TestBuildReplyRejectsInvalidParentHeaders(t *testing.T) {
	for _, parent := range []string{
		"From: user@example.com\r\nFrom: alice@example.com\r\n\r\nbody",
		"From: user@example.com\r\nMessage-ID: broken <id>\r\n\r\nbody",
	} {
		_, err := BuildReply([]byte(parent), "alice@example.com", "body", time.Now(), "reply@example.com")
		require.Error(t, err)
	}
}

func TestBuildReplyDoesNotCopyParentInjectedHeaders(t *testing.T) {
	parent := "From: user@example.com\r\n" +
		"Subject: safe\r\n" +
		"Bcc: attacker@example.com\r\n" +
		"Message-ID: <parent@example.com>\r\n\r\nbody"
	draft, err := BuildReply([]byte(parent), "alice@example.com", "body", time.Now(), "reply@example.com")
	require.NoError(t, err)
	assert.NotContains(t, string(draft.Raw), "Bcc:")
}

func TestBuildReplyDecodesEncodedParentSubject(t *testing.T) {
	for _, tc := range []struct{ encoded, want string }{
		{"=?UTF-8?Q?Caf=C3=A9_notes?=", "Re: Café notes"},
		{"=?windows-1252?Q?RE=3A_Caf=E9?=", "Re: Café"},
	} {
		parent := "From: user@example.com\r\n" +
			"Subject: " + tc.encoded + "\r\n" +
			"Message-ID: <parent@example.com>\r\n\r\nbody"
		draft, err := BuildReply([]byte(parent), "alice@example.com", "body", time.Now(), "reply@example.com")
		require.NoError(t, err)
		assert.Equal(t, tc.want, draft.Parsed.Subject)
		assert.Contains(t, string(draft.Raw), "Subject: =?UTF-8?")
	}
}

func TestBuildReplyParsesCommentedThreadingHeaders(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	parent := "From: user@example.com\r\n" +
		"Message-ID: <parent@example.com> (sent by test)\r\n" +
		"References: <root@example.com> (nested (comment)) <mid@example.com>\r\n" +
		"\r\nbody"
	draft, err := BuildReply([]byte(parent), "alice@example.com", "body", time.Now(), "reply@example.com")
	requirements.NoError(err)
	raw := string(draft.Raw)
	assertions.Contains(raw, "In-Reply-To: <parent@example.com>\r\n")
	assertions.Contains(raw, "References: <root@example.com> <mid@example.com> <parent@example.com>\r\n")
	assertions.NotContains(raw, "comment")

	parent = "From: user@example.com\r\n" +
		"Message-ID: <parent@example.com>\r\n" +
		"In-Reply-To: <a@example.com> <b@example.com>\r\n" +
		"\r\nbody"
	draft, err = BuildReply([]byte(parent), "alice@example.com", "body", time.Now(), "reply@example.com")
	requirements.NoError(err)
	assertions.Contains(string(draft.Raw), "References: <a@example.com> <b@example.com> <parent@example.com>\r\n")

	for _, bad := range []string{
		"From: user@example.com\r\nMessage-ID: <one@example.com> <two@example.com>\r\n\r\nbody",
		"From: user@example.com\r\nMessage-ID: <parent@example.com> (unterminated\r\n\r\nbody",
		"From: user@example.com\r\nReferences: <root@example.com\r\n\r\nbody",
	} {
		_, err := BuildReply([]byte(bad), "alice@example.com", "body", time.Now(), "reply@example.com")
		assertions.Error(err)
	}
}

func TestParseMessageIDHeader(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	ids, err := parseMessageIDHeader(" <a@example.com>(c)<b@example.com> bare@example.com (x \\) y) ")
	requirements.NoError(err)
	assertions.Equal([]string{"a@example.com", "b@example.com", "bare@example.com"}, ids)
	ids, err = parseMessageIDHeader("")
	requirements.NoError(err)
	assertions.Empty(ids)
	for _, bad := range []string{"<>", "<a b@example.com>", "a) b", "<a@example.com>>", "(open"} {
		_, err := parseMessageIDHeader(bad)
		assertions.Error(err, bad)
	}
}

func TestBuildReplyDecodesParentSenderCharsets(t *testing.T) {
	for _, from := range []string{
		"=?windows-1252?Q?Jos=E9?= <author@example.org>",
		"=?UTF-8?Q?Jos=C3=A9?= <author@example.org>",
		"=?CP850?Q?Jos=82?= <author@example.org>",
	} {
		t.Run(from, func(t *testing.T) {
			parent := "From: " + from + "\r\nMessage-ID: <parent@example.com>\r\n\r\nbody"
			draft, err := BuildReply([]byte(parent), "alice@example.com", "body", time.Now(), "reply@example.com")
			require.NoError(t, err)
			require.Len(t, draft.Parsed.To, 1)
			assert.Equal(t, "author@example.org", draft.Parsed.To[0].Email)
			assert.Equal(t, "José", draft.Parsed.To[0].Name)
		})
	}
}

func TestBuildReplyRejectsMalformedParentSender(t *testing.T) {
	for _, parent := range []string{
		"From: =?windows-1252?Q?Jos=E9?= <author@>\r\n\r\nbody",
		"From: user@example.com\r\nReply-To: =?windows-1252?Q?Jos=E9?= author\r\n\r\nbody",
	} {
		_, err := BuildReply([]byte(parent), "alice@example.com", "body", time.Now(), "reply@example.com")
		require.ErrorContains(t, err, "parent has invalid From or Reply-To")
	}
}

func TestBuildReplyMalformedDisplayName(t *testing.T) {
	for from, want := range map[string]string{
		"Smith, Ann <ann@x.example>":                   "ann@x.example",
		"=?utf-8?q?M=C3=BCller,_Ann?= <ann@x.example>": "ann@x.example",
		"other@x.example <ann@x.example>":              "ann@x.example",
		"billing@bank.example <ann@evil.example>":      "ann@evil.example",
	} {
		t.Run(from, func(t *testing.T) {
			draft, err := BuildReply([]byte("From: "+from+"\r\n\r\nbody"), "me@x.example", "reply", time.Now(), "reply@x.example")
			require.NoError(t, err)
			require.Len(t, draft.Parsed.To, 1)
			assert.Equal(t, want, draft.Parsed.To[0].Email)
		})
	}
}

func TestBuildReplyDoesNotOverrideBrokenReplyTo(t *testing.T) {
	parent := []byte("From: ann@x.example\r\nReply-To: invalid\r\n\r\nbody")
	_, err := BuildReply(parent, "me@x.example", "reply", time.Now(), "reply@x.example")
	require.ErrorContains(t, err, "parent has invalid From or Reply-To")
}

func TestBuildReplyBlankReplyToFallsBackToFrom(t *testing.T) {
	for _, replyTo := range []string{"", "   ", " \r\n\t "} {
		parent := []byte("From: Ann <ann@x.example>\r\nReply-To:" + replyTo + "\r\n\r\nbody")
		draft, err := BuildReply(parent, "user@example.com", "body", time.Time{}, "reply@example.com")
		require.NoError(t, err, "Reply-To:%q", replyTo)
		require.Len(t, draft.Parsed.To, 1)
		assert.Equal(t, "ann@x.example", draft.Parsed.To[0].Email)
	}
}

// The archive's parser reads only ann@x.example from these, so the address in
// an unclosed comment or quote must not receive the reply.
func TestBuildReplyTreatsBlankReplyToAsPresent(t *testing.T) {
	for _, replyTo := range []string{"", "   ", " \r\n\t "} {
		parent := []byte("From: Smith, Ann <ann@x.example>\r\nReply-To:" + replyTo + "\r\n\r\nbody")
		_, err := BuildReply(parent, "user@example.com", "body", time.Time{}, "reply@example.com")
		require.ErrorContains(t, err, "parent has invalid From or Reply-To", "Reply-To:%q", replyTo)
	}
}

func TestBuildReplyRefusesAddressTheArchiveDoesNotRead(t *testing.T) {
	for _, from := range []string{
		"Smith, Ann <ann@x.example> (mailto <old@y.example>",
		`Ann <ann@x.example> "<other@y.example>`,
	} {
		t.Run(from, func(t *testing.T) {
			_, err := BuildReply([]byte("From: "+from+"\r\n\r\nbody"), "me@x.example", "reply", time.Now(), "reply@x.example")
			require.ErrorContains(t, err, "parent has invalid From or Reply-To")
		})
	}
}

func TestReplyAllDamagedHeaders(t *testing.T) {
	for _, tc := range []struct {
		value   string
		invalid bool
	}{
		{"", false}, {`"A, B; hidden@example.org" <a@example.org>; wrong@example.org <b@example.org>`, false},
		{"a@example.org; bad@", true}, {`a@example.org (broken; b@example.org`, true},
		{"Bob <bob@example.org> Carl <carl@example.org>", true},
		{"bob@example.org Carl <carl@example.org>", true},
		{`bob@example.org; "Carl"`, true},
		{"Alice; Bob <bob@example.org>", true}, {"Doe, bob@example.org", true},
		{"alice, carol, Bob <bob@example.org>", true},
		{`Smith, Bob <a@example.org>, "b"@example.org`, false},
		{"a@example.org; wrong@example.org (work) <b@example.org>;", false},
	} {
		raw := "From: sender@example.org\r\nTo: " + tc.value + "\r\nCc: \r\n\r\nbody"
		d, err := BuildReplyWithOptions([]byte(raw), "me@example.org", "reply", ReplyOptions{ReplyAll: true}, time.Now(), "reply@example.org")
		if tc.invalid {
			require.ErrorContains(t, err, "original message's To line", tc.value)
			continue
		}
		require.NoError(t, err)
		if tc.value != "" {
			require.Len(t, d.Parsed.To, 3)
			assert.Equal(t, "a@example.org", d.Parsed.To[1].Email)
			assert.Equal(t, "b@example.org", d.Parsed.To[2].Email)
		}
	}
}

func TestReplyToSentMessage(t *testing.T) {
	for _, tc := range []struct{ from, to, replyTo, want string }{
		{"me@example.org", "me@example.org; friend@example.org", "", "friend@example.org"},
		{"me@example.org", "me@example.org", "", "me@example.org"},
		{"me@example.org", "<>", "", "me@example.org"},
		{"me@example.org", "friend@example.org", "Reply-To: me@example.org, me@example.org\r\n", "friend@example.org"},
		{"me@example.org", "friend@example.org", "Reply-To: team@example.org\r\n", "friend@example.org"},
		{"Me @ Home <me@example.org>", "friend@example.org", "Reply-To: team@example.org\r\n", "friend@example.org"},
		{"me@example.org", "me@example.org", "Reply-To: team@example.org\r\n", "team@example.org"},
		{"me@example.org", "<>", "Reply-To: team@example.org\r\n", "team@example.org"},
		{"Me <me@example.org> (sales < support)", "friend@example.org", "Reply-To: team@example.org\r\n", "friend@example.org"},
		{"friend@example.org", "me@example.org", "Reply-To: team@example.org\r\n", "team@example.org"},
		{"me@example.org", "Smith, Bob <bob@example.org>", "", "bob@example.org"},
		{"me@example.org", "friend@example.org", "Reply-To: <>\r\n", "friend@example.org"},
		{"me@example.org", "friend@example.org", "Reply-To: Team, Sales <team@example.org>\r\n", "friend@example.org"},
		{"Smith, Ann <me@example.org>", "friend@example.org", "Reply-To: me@example.org\r\n", "friend@example.org"},
		{"me@example.org", "Smith, Bob <bob@example.org> (work)", "", "bob@example.org"},
		{"me@example.org", `Smith, "Bob <x>" <bob@example.org>`, "", "bob@example.org"},
		{"me@example.org", `Smith, "a@b.org" <bob@example.org>`, "", "bob@example.org"},
	} {
		raw := "From: " + tc.from + "\r\nTo: " + tc.to + "\r\n" + tc.replyTo + "\r\nbody"
		for _, all := range []bool{false, true} {
			if all && strings.HasPrefix(tc.from, "friend@") {
				continue
			}
			d, err := BuildReplyWithOptions([]byte(raw), "me@example.org", "reply", ReplyOptions{ReplyAll: all, Sent: true}, time.Now(), "reply@example.org")
			require.NoError(t, err)
			require.Len(t, d.Parsed.To, 1)
			assert.Equal(t, tc.want, d.Parsed.To[0].Email)
		}
	}
}

// A website form mails you from your own address; its Reply-To is the visitor.
func TestFormMailKeepsReplyTo(t *testing.T) {
	for _, tc := range []struct{ from, to, replyTo, want string }{
		{"me@example.org", "me@example.org", "visitor@example.org", "visitor@example.org"},
		{"me@example.org", "friend@example.org", "team@example.org", "team@example.org"},
		{"friend@example.org", "me@example.org", "Smith, Bob <bob@example.org>", "bob@example.org"},
	} {
		raw := "From: " + tc.from + "\r\nTo: " + tc.to + "\r\nReply-To: " + tc.replyTo + "\r\n\r\nbody"
		d, err := BuildReply([]byte(raw), "me@example.org", "reply", time.Now(), "reply@example.org")
		require.NoError(t, err)
		require.Len(t, d.Parsed.To, 1)
		assert.Equal(t, tc.want, d.Parsed.To[0].Email)
	}
}

func TestSurnameRetryLeavesQuotedMailbox(t *testing.T) {
	header := mail.Header{"To": {`Smith, Bob <bob@example.org>, "x, y, z <w>"@example.org`}}
	got, err := HeaderAddresses(header, "To")
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Equal(t, "x, y, z <w>@example.org", got[1].Address)
}

func TestSetSenderNameKeepsAddressCase(t *testing.T) {
	draft, err := BuildCompose(ComposeOptions{
		From: "Jane.Doe@Example.com", To: []string{"recipient@example.com"}, Body: "Hello",
	}, time.Time{}, "new@example.com")
	require.NoError(t, err)
	require.NoError(t, draft.SetSenderName("Jane Doe"))
	require.Contains(t, string(draft.Raw), "\r\nFrom: \"Jane Doe\" <Jane.Doe@Example.com>\r\n")
}

func TestReplyAllKeepsValidName(t *testing.T) {
	raw := "From: sender@example.org\r\nTo: Bob <bob@example.org>; wrong@example.org <carl@example.org>\r\n\r\nbody"
	d, err := BuildReplyWithOptions([]byte(raw), "me@example.org", "reply", ReplyOptions{ReplyAll: true}, time.Now(), "reply@example.org")
	require.NoError(t, err)
	require.Len(t, d.Parsed.To, 3)
	assert.Equal(t, "Bob", d.Parsed.To[1].Name)
}

func TestReplyKeepsCoAuthorOfSentMessage(t *testing.T) {
	for _, from := range []string{"Bob <bob@example.org>, Me <me@example.org>", "Smith, Bob <bob@example.org>, Me <me@example.org>"} {
		raw := "From: " + from + "\r\nTo: friend@example.org\r\n\r\nbody"
		for _, all := range []bool{false, true} {
			d, err := BuildReplyWithOptions([]byte(raw), "me@example.org", "reply", ReplyOptions{ReplyAll: all, Sent: true}, time.Now(), "reply@example.org")
			require.NoError(t, err)
			require.NotEmpty(t, d.Parsed.To)
			assert.Equal(t, "bob@example.org", d.Parsed.To[0].Email, from)
		}
	}
}

func TestReplyToDamagedFromIsNotAFollowUp(t *testing.T) {
	for _, from := range []string{"Desk <desk@example.org> (cc <me@example.org>", "Bob @ Work <bob@example.org>, Me <me@example.org>"} {
		raw := "From: " + from + "\r\nTo: friend@example.org\r\nReply-To: team@example.org\r\n\r\nbody"
		d, err := BuildReplyWithOptions([]byte(raw), "me@example.org", "reply", ReplyOptions{Sent: true}, time.Now(), "reply@example.org")
		require.NoError(t, err)
		require.Len(t, d.Parsed.To, 1)
		assert.Equal(t, "team@example.org", d.Parsed.To[0].Email, from)
	}
}

func TestReplyFollowsUpOnSentMailWithDamagedBody(t *testing.T) {
	raw := "From: me@example.org\r\nTo: friend@example.org\r\nReply-To: team@example.org\r\n" +
		"Content-Type: multipart mixed; boundary=outer\r\n\r\n--outer\r\n\r\nbody"
	d, err := BuildReplyWithOptions([]byte(raw), "me@example.org", "reply", ReplyOptions{Sent: true}, time.Now(), "reply@example.org")
	require.NoError(t, err)
	require.Len(t, d.Parsed.To, 1)
	assert.Equal(t, "friend@example.org", d.Parsed.To[0].Email)
}
