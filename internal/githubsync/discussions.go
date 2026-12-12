package githubsync

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/google/go-github/v88/github"
	"go.kenn.io/msgvault/internal/jobctx"
)

type gqlPage struct {
	HasNextPage bool    `json:"hasNextPage"`
	EndCursor   *string `json:"endCursor"`
}
type gqlAuthor struct {
	Login string `json:"login"`
}
type gqlPost struct {
	ID        string     `json:"id"`
	Body      string     `json:"body"`
	CreatedAt time.Time  `json:"createdAt"`
	Author    *gqlAuthor `json:"author"`
}
type gqlReplies struct {
	Nodes    []gqlPost `json:"nodes"`
	PageInfo gqlPage   `json:"pageInfo"`
}
type gqlComment struct {
	gqlPost

	Replies gqlReplies `json:"replies"`
}
type gqlDiscussion struct {
	gqlPost

	Number     int `json:"number"`
	Repository struct {
		NameWithOwner string `json:"nameWithOwner"`
	} `json:"repository"`
	Closed   bool       `json:"closed"`
	ClosedAt *time.Time `json:"closedAt"`
	Title    string     `json:"title"`
	Replies  gqlReplies `json:"replies"`
	Comments struct {
		Nodes    []gqlComment `json:"nodes"`
		PageInfo gqlPage      `json:"pageInfo"`
	} `json:"comments"`
}
type gqlActivity struct {
	ID        string    `json:"id"`
	UpdatedAt time.Time `json:"updatedAt"`
}
type gqlEnvelope struct {
	Data struct {
		Viewer struct {
			Activity struct {
				Nodes []struct {
					gqlActivity

					Discussion gqlActivity `json:"discussion"`
				} `json:"nodes"`
				PageInfo gqlPage `json:"pageInfo"`
			} `json:"activity"`
		} `json:"viewer"`
		Node  *gqlDiscussion `json:"node"`
		Nodes []*gqlActivity `json:"nodes"`
	} `json:"data"`
	Errors []struct {
		Message string `json:"message"`
		Type    string `json:"type"`
	} `json:"errors"`
}

var errGraphQLRateLimit = errors.New("GitHub GraphQL rate limit exhausted")
var errDiscussionGone = errors.New("GitHub discussion unavailable")

func (c *Client) query(ctx context.Context, q string, vars map[string]any) (gqlEnvelope, error) {
	var response gqlEnvelope
	if jobctx.PreemptionRequested(ctx) {
		return response, jobctx.ErrYieldedToWaiter
	}
	req, err := c.api.NewRequest(ctx, http.MethodPost, "graphql", map[string]any{"query": q, "variables": vars})
	if err != nil {
		return response, fmt.Errorf("create GitHub GraphQL request: %w", err)
	}
	if _, err := c.api.Do(req, &response); err != nil {
		return response, fmt.Errorf("execute GitHub GraphQL request: %w", err)
	}
	if len(response.Errors) > 0 {
		switch response.Errors[0].Type {
		case "RATE_LIMITED":
			return response, fmt.Errorf("%w: %s", errGraphQLRateLimit, response.Errors[0].Message)
		case "NOT_FOUND":
			// GitHub reports a deleted or inaccessible node as an error beside a null node.
			return response, fmt.Errorf("%w: %s", errDiscussionGone, response.Errors[0].Message)
		}
		return response, fmt.Errorf("GitHub GraphQL: %s", response.Errors[0].Message)
	}
	return response, nil
}

// discoverDiscussions lists the discussions the account opened, then those it
// commented in, with each discussion's updatedAt so unchanged ones are not refetched.
func (c *Client) discoverDiscussions(ctx context.Context) ([]threadState, error) {
	var result []threadState
	for _, connection := range []string{"repositoryDiscussions(first:100,after:$after) { nodes { id updatedAt }", "repositoryDiscussionComments(first:100,after:$after) { nodes { discussion { id updatedAt } }"} {
		query := fmt.Sprintf(`query($after:String) { viewer { activity: %s pageInfo { hasNextPage endCursor } } } }`, connection)
		var after *string
		for {
			response, err := c.query(ctx, query, map[string]any{"after": after})
			if err != nil {
				return result, err
			}
			activity := response.Data.Viewer.Activity
			for _, item := range activity.Nodes {
				found := cmp.Or(item.gqlActivity, item.Discussion)
				result = append(result, threadState{NodeID: found.ID, Discussion: true, discovered: found.UpdatedAt})
			}
			if !activity.PageInfo.HasNextPage {
				break
			}
			if activity.PageInfo.EndCursor == nil {
				return result, errors.New("GitHub discussion page lacks cursor")
			}
			after = activity.PageInfo.EndCursor
		}
	}
	return result, nil
}

const updatesQuery = `query($ids:[ID!]!) { nodes(ids:$ids) { ... on Discussion { id updatedAt } } }`

// discussionUpdates reads updatedAt for discussions by ID, 100 per request.
// GitHub answers a deleted or inaccessible ID with a null at its position;
// those come back marked gone.
func (c *Client) discussionUpdates(ctx context.Context, ids []string) ([]threadState, error) {
	var result []threadState
	for batch := range slices.Chunk(ids, 100) {
		response, err := c.query(ctx, updatesQuery, map[string]any{"ids": batch})
		if err != nil && !errors.Is(err, errDiscussionGone) {
			return result, err
		}
		if len(response.Data.Nodes) != len(batch) {
			return result, fmt.Errorf("GitHub returned %d discussions for %d IDs", len(response.Data.Nodes), len(batch))
		}
		for i, node := range response.Data.Nodes {
			if node == nil || node.ID != batch[i] {
				result = append(result, threadState{NodeID: batch[i], Discussion: true, gone: true})
				continue
			}
			result = append(result, threadState{NodeID: node.ID, Discussion: true, discovered: node.UpdatedAt})
		}
	}
	return result, nil
}

func (p gqlPost) message(kind string) threadMessage {
	var user *github.User
	if p.Author != nil {
		user = &github.User{Login: &p.Author.Login}
	}
	return threadMessage{key: kind + ":" + p.ID, kind: "github_comment", body: p.Body, sender: user, sent: p.CreatedAt, raw: p}
}

const discussionQuery = `query($id:ID!,$after:String) {
 node(id:$id) { ... on Discussion { id number repository { nameWithOwner } title body createdAt closed closedAt author { login } comments(first:100,after:$after) { nodes { id body createdAt author { login } replies(first:100) { nodes { id body createdAt author { login } } pageInfo { hasNextPage endCursor } } } pageInfo { hasNextPage endCursor } } } } }`
const replyQuery = `query($id:ID!,$after:String) { node(id:$id) { ... on DiscussionComment { replies(first:100,after:$after) { nodes { id body createdAt author { login } } pageInfo { hasNextPage endCursor } } } } }`

func (c *Client) discussion(ctx context.Context, state *threadState) (string, []threadMessage, error) {
	var title string
	var messages []threadMessage
	var after *string
	for {
		result, err := c.query(ctx, discussionQuery, map[string]any{"id": state.NodeID, "after": after})
		if err != nil {
			return "", nil, err
		}
		if result.Data.Node == nil || result.Data.Node.ID == "" {
			return "", nil, errDiscussionGone
		}
		discussion := result.Data.Node
		if after == nil {
			title = fmt.Sprintf("%s#%d %s", discussion.Repository.NameWithOwner, discussion.Number, discussion.Title)
			first := discussion.message("discussion")
			first.kind = "github_thread"
			messages = append(messages, first)
			state.ClosedAt = time.Time{}
			if discussion.Closed && discussion.ClosedAt != nil {
				state.ClosedAt = *discussion.ClosedAt
				messages = append(messages, threadMessage{key: fmt.Sprintf("discussion_closed:%s:%d", discussion.ID, discussion.ClosedAt.Unix()), kind: "github_event", body: "closed this discussion", sent: *discussion.ClosedAt, raw: discussion})
			}
		}
		for _, comment := range discussion.Comments.Nodes {
			post := comment.message("discussion_comment")
			post.raw = comment
			messages = append(messages, post)
			replies := comment.Replies
			for {
				for _, reply := range replies.Nodes {
					messages = append(messages, reply.message("discussion_comment"))
				}
				if !replies.PageInfo.HasNextPage {
					break
				}
				if replies.PageInfo.EndCursor == nil {
					return "", nil, errors.New("GitHub replies page lacks cursor")
				}
				next, err := c.query(ctx, replyQuery, map[string]any{"id": comment.ID, "after": replies.PageInfo.EndCursor})
				if err != nil {
					return "", nil, err
				}
				if next.Data.Node == nil {
					return "", nil, errors.New("GitHub discussion comment unavailable")
				}
				replies = next.Data.Node.Replies
			}
		}
		if !discussion.Comments.PageInfo.HasNextPage {
			break
		}
		if discussion.Comments.PageInfo.EndCursor == nil {
			return "", nil, errors.New("GitHub discussion comments page lacks cursor")
		}
		after = discussion.Comments.PageInfo.EndCursor
	}
	return title, messages, nil
}
