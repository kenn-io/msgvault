package chatsync

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/inline"
)

type inlineProbeClient struct {
	account      inline.Account
	page         inline.Page
	messageCalls int
	discovered   []inline.Conversation
}

func (c *inlineProbeClient) Me(context.Context) (inline.Account, error) { return c.account, nil }
func (c *inlineProbeClient) Conversation(_ context.Context, id int64) (inline.Conversation, error) {
	return inline.Conversation{ID: id}, nil
}
func (c *inlineProbeClient) Messages(context.Context, int64, int64) (inline.Page, error) {
	c.messageCalls++
	return c.page, nil
}
func (*inlineProbeClient) Files(context.Context, int64, []int64) ([]inline.Media, error) {
	return nil, errors.New("probe must not fetch media")
}
func (*inlineProbeClient) Close() error { return nil }
func (c *inlineProbeClient) Discover(context.Context) ([]inline.Conversation, error) {
	return c.discovered, nil
}

func TestInlineProbeChecksPrincipalAndAvoidsPrivateText(t *testing.T) {
	assertions := assert.New(t)
	requires := require.New(t)

	account := inline.Account{UserID: 42, Origin: inline.ProductionOrigin}
	client := &inlineProbeClient{account: account, page: inline.Page{Messages: []inline.Message{{ID: 7, ChatID: 123, Text: "synthetic private message body"}}}}
	var out bytes.Buffer
	requires.NoError(runInlineProbe(t.Context(), &out, client, inline.ImportOptions{Account: account, ChatIDs: []int64{123}}))
	assertions.Contains(out.String(), "schema accepted, 1 first-page messages")
	assertions.NotContains(out.String(), "synthetic private")
	assertions.Equal(1, client.messageCalls)
	client.account.UserID = 43
	client.messageCalls = 0
	requires.ErrorContains(runInlineProbe(t.Context(), &out, client, inline.ImportOptions{Account: account, ChatIDs: []int64{123}}), "differs from configuration")
	assertions.Zero(client.messageCalls, "a different signed-in account must not reach message reads")
}

func TestInlineChatSelectionValidatesCanonicalIDs(t *testing.T) {
	for _, value := range []string{"", "0", "-1", "+1", "01", "1.0", " 1", "9223372036854775808"} {
		t.Run(value, func(t *testing.T) { _, err := ParseInlineChatIDs([]string{value}); require.Error(t, err) })
	}
	ids, err := ParseInlineChatIDs([]string{"123", "456", "123"})
	require.NoError(t, err)
	assert.Equal(t, []int64{123, 456}, ids)
	_, err = ParseInlineChatIDs(nil)
	require.NoError(t, err, "an omitted filter means all chats")
}

func TestInlineOptionsResolveSelectedChatsAndPrincipal(t *testing.T) {
	assertions := assert.New(t)
	requires := require.New(t)

	cfg := config.NewDefaultConfig()
	account := config.InlineAccount{Identifier: "api.inline.chat:user:42", ChatIDs: []string{"123"}}
	opts, err := inlineImportOptions(cfg, account)
	requires.NoError(err)
	assertions.Equal(int64(42), opts.Account.UserID)
	assertions.Equal([]int64{123}, opts.ChatIDs)
	account.Identifier = "api.inline.chat:user:042"
	_, err = inlineImportOptions(cfg, account)
	requires.Error(err)
}
