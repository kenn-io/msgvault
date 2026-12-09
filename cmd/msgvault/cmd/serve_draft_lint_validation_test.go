package cmd

import (
	"net/mail"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestDraftQuotedMailboxValidation(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	f := newDraftReplyFixture(t)
	a := f.grantedAdapter()
	args := []string{"draft-compose", "--source-id", strconv.FormatInt(f.source.ID, 10), "--from", testutil.IMAPTestUsername, "--to", `"alex smith"@example.com`, "--cc", `"pat smith"@example.com`, "--bcc", `"sam smith"@example.com`, "--subject", "Hello", "--body", "Thanks", "--strict", "--validate-only"}
	events, err := lintRun(t, a, nil, append(args, "--json")...)
	require.NoError(err)
	got := lintObject(t, events)
	assert.Equal(true, got["valid"])
	recipients, ok := got["recipients"].(map[string]any)
	require.True(ok)
	for _, field := range []string{"to", "cc", "bcc"} {
		values, ok := recipients[field].([]any)
		require.True(ok)
		require.Len(values, 1)
		address, ok := values[0].(string)
		require.True(ok)
		_, err := mail.ParseAddress(address)
		require.NoError(err)
	}
	events, err = lintRun(t, a, nil, args...)
	require.NoError(err)
	require.NotEmpty(events)
	for _, recipient := range []struct{ field, address string }{
		{"to", `"alex smith"@example.com`},
		{"cc", `"pat smith"@example.com`},
		{"bcc", `"sam smith"@example.com`},
	} {
		assert.Contains(events[0].Data, recipient.field+": "+recipient.address+"\n")
	}
}

func TestGmailDraftValidateOnlyRejectsDroppedRecipients(t *testing.T) {
	// RFC 2047 NUL-decoding in the MIME parser drops this address even though
	// net/mail accepts it during draft construction, so Parsed has no
	// recipients and saving fails with invalid_reply_metadata.
	const droppedAddress = "=?utf-8?q?=00?=@example.test"

	t.Run("reply", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)

		f := newGmailDraftTestFixture(t)
		parentRaw := []byte("From: " + droppedAddress + "\r\n" +
			"To: " + f.source.Identifier + "\r\n" +
			"Subject: Question\r\n" +
			"Message-ID: <gmail-parent@example.test>\r\n\r\n" +
			"Parent body\r\n")
		require.NoError(f.store.UpsertMessageRaw(f.parentID, parentRaw))

		events, err := lintRun(t, f.adapter, nil,
			"draft-reply", strconv.FormatInt(f.parentID, 10),
			"--body", "Thanks", "--validate-only", "--json",
		)
		require.EqualError(err, "invalid_reply_metadata")
		assert.Empty(events)
		assert.Zero(f.client.listCalls)
		assert.Zero(f.client.createCalls)
		assertDraftRows(t, f.store)
	})

	t.Run("compose", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)

		f := newGmailDraftTestFixture(t)
		events, err := lintRun(t, f.adapter, nil,
			"draft-compose", "--source-id", strconv.FormatInt(f.source.ID, 10),
			"--to", droppedAddress, "--subject", "Hello",
			"--body", "Thanks", "--validate-only", "--json",
		)
		require.EqualError(err, "invalid_reply_metadata")
		assert.Empty(events)
		assert.Zero(f.client.listCalls)
		assert.Zero(f.client.createCalls)
		assertDraftRows(t, f.store)
	})

	t.Run("forward", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)

		f := newGmailDraftTestFixture(t)
		events, err := lintRun(t, f.adapter, nil,
			"draft-forward", strconv.FormatInt(f.parentID, 10),
			"--source-id", strconv.FormatInt(f.source.ID, 10),
			"--to", droppedAddress, "--body", "FYI", "--validate-only", "--json",
		)
		require.EqualError(err, "invalid_reply_metadata")
		assert.Empty(events)
		assert.Zero(f.client.listCalls)
		assert.Zero(f.client.createCalls)
		assertDraftRows(t, f.store)
	})
}
