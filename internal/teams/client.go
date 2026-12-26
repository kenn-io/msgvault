package teams

import (
	"context"
	"errors"
	"fmt"

	"go.kenn.io/msgvault/internal/msgraph"
)

// Client adds the Teams endpoints to the shared Graph transport.
type Client struct {
	*msgraph.Client
}

// NewClient creates a Client. baseURL is injected so tests can point at
// httptest servers. qps controls the token-bucket rate limit (default 5).
func NewClient(baseURL string, token msgraph.TokenFunc, qps float64) *Client {
	return &Client{msgraph.NewClient(baseURL, token, qps)}
}

// SelfChatID is the Teams chat a user holds with themselves. Graph never
// returns it from /me/chats, and a metadata read of /chats/48:notes fails with
// "Call made for a thread which is not a ChatThread". Its messages endpoint
// answers normally, including the incremental lastModifiedDateTime filter, so
// once the chat is in the list it syncs through the same path as every other
// chat.
const SelfChatID = "48:notes"

func (c *Client) ListChats(ctx context.Context) ([]Chat, error) {
	var out []Chat
	_, err := msgraph.PageThrough[Chat](ctx, c.Client, "/me/chats?$top=50", func(p []Chat) { out = append(out, p...) })
	return out, err
}

func (c *Client) ListJoinedTeams(ctx context.Context) ([]JoinedTeam, error) {
	var out []JoinedTeam
	_, err := msgraph.PageThrough[JoinedTeam](ctx, c.Client, "/me/joinedTeams", func(p []JoinedTeam) { out = append(out, p...) })
	return out, err
}

func (c *Client) ListChannels(ctx context.Context, teamID string) ([]Channel, error) {
	var out []Channel
	_, err := msgraph.PageThrough[Channel](ctx, c.Client, "/teams/"+teamID+"/channels", func(p []Channel) { out = append(out, p...) })
	return out, err
}

// ListChatMessages: sinceISO empty = full backfill; non-empty = incremental.
func (c *Client) ListChatMessages(ctx context.Context, chatID, sinceISO string, limit int) ([]ChatMessage, bool, error) {
	url := "/me/chats/" + chatID + "/messages?$top=50"
	if sinceISO != "" {
		// Graph rejects "ge" on lastModifiedDateTime for /chats/{id}/messages
		// with BadRequest ("operationKind 'GreaterThanOrEqual' is not allowed
		// in $filter"); only gt/lt are accepted. The cursor is the newest
		// lastModifiedDateTime already ingested, so gt is also the correct
		// boundary.
		url += "&$filter=lastModifiedDateTime%20gt%20" + sinceISO + "&$orderby=lastModifiedDateTime%20desc"
	}
	var out []ChatMessage
	_, truncated, err := msgraph.PageThroughLimit[ChatMessage](ctx, c.Client, url, limit, func(p []ChatMessage) { out = append(out, p...) })
	return out, truncated, err
}

// ChannelMessagesDelta drives the delta endpoint (or a stored deltaLink) to
// completion, returning all messages and the new deltaLink.
func (c *Client) ChannelMessagesDelta(ctx context.Context, teamID, channelID, deltaLink string, limit int) ([]ChatMessage, string, bool, error) {
	start := deltaLink
	if start == "" {
		start = "/teams/" + teamID + "/channels/" + channelID + "/messages/delta"
	}
	var out []ChatMessage
	newDelta, truncated, err := msgraph.PageThroughLimit[ChatMessage](ctx, c.Client, start, limit, func(p []ChatMessage) { out = append(out, p...) })
	return out, newDelta, truncated, err
}

func channelMessagesURL(teamID, channelID string) string {
	return "/teams/" + teamID + "/channels/" + channelID + "/messages?$top=50"
}

// Graph orders threads by the latest modification to the post or any reply.
func (c *Client) walkChannelThreads(ctx context.Context, teamID, channelID string, visit func(ChatMessage) bool) error {
	stop := errors.New("stop paging channel threads")
	stopped := false
	get := func(ctx context.Context, url string) ([]byte, error) {
		if stopped {
			return nil, stop
		}
		return c.GetRaw(ctx, url)
	}
	_, err := msgraph.PageThroughFunc(ctx, channelMessagesURL(teamID, channelID), get, func(page []ChatMessage) {
		for _, root := range page {
			if !visit(root) {
				stopped = true
				break
			}
		}
	})
	if errors.Is(err, stop) {
		return nil
	}
	return err
}

func (c *Client) ListChannelMessages(ctx context.Context, teamID, channelID string, limit int) ([]ChatMessage, bool, error) {
	var out []ChatMessage
	_, truncated, err := msgraph.PageThroughLimit[ChatMessage](ctx, c.Client, channelMessagesURL(teamID, channelID), limit, func(p []ChatMessage) { out = append(out, p...) })
	return out, truncated, err
}

func (c *Client) ListReplies(ctx context.Context, teamID, channelID, messageID string, limit int) ([]ChatMessage, bool, error) {
	var out []ChatMessage
	_, truncated, err := msgraph.PageThroughLimit[ChatMessage](ctx, c.Client, "/teams/"+teamID+"/channels/"+channelID+"/messages/"+messageID+"/replies", limit, func(p []ChatMessage) { out = append(out, p...) })
	return out, truncated, err
}

// GetUser fetches a user by object ID from the Graph /users endpoint,
// selecting the fields needed for participant email resolution.
func (c *Client) GetUser(ctx context.Context, id string) (*GraphUser, error) {
	var u GraphUser
	if err := c.GetJSON(ctx, "/users/"+id+"?$select=id,mail,userPrincipalName,displayName", &u); err != nil {
		return nil, err
	}
	return &u, nil
}

// CurrentUserID returns the object ID of the signed-in user.
func (c *Client) CurrentUserID(ctx context.Context) (string, error) {
	var u GraphUser
	if err := c.GetJSON(ctx, "/me?$select=id", &u); err != nil {
		return "", fmt.Errorf("read signed-in user: %w", err)
	}
	if u.ID == "" {
		return "", errors.New("read signed-in user: response has no ID")
	}
	return u.ID, nil
}

// ListChatMembers returns all members of the given chat.
func (c *Client) ListChatMembers(ctx context.Context, chatID string) ([]ChatMember, error) {
	var out []ChatMember
	_, err := msgraph.PageThrough[ChatMember](ctx, c.Client, "/chats/"+chatID+"/members", func(p []ChatMember) { out = append(out, p...) })
	return out, err
}

// ListTeamMembers returns all members of the given team. Standard channels
// inherit the team roster, which is the membership media policy evaluates them
// against.
func (c *Client) ListTeamMembers(ctx context.Context, teamID string) ([]ChatMember, error) {
	var out []ChatMember
	_, err := msgraph.PageThrough[ChatMember](ctx, c.Client, "/teams/"+teamID+"/members", func(p []ChatMember) { out = append(out, p...) })
	return out, err
}

// ListChannelMembers returns all members of the given channel. Private and
// shared channels are governed by this roster rather than the team's.
func (c *Client) ListChannelMembers(ctx context.Context, teamID, channelID string) ([]ChatMember, error) {
	var out []ChatMember
	_, err := msgraph.PageThrough[ChatMember](ctx, c.Client, "/teams/"+teamID+"/channels/"+channelID+"/members",
		func(p []ChatMember) { out = append(out, p...) })
	return out, err
}
