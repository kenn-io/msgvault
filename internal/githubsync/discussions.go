package githubsync

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/go-github/v88/github"
	"go.kenn.io/msgvault/internal/jobctx"
)

type gqlPage struct {
	HasNextPage bool    `json:"hasNextPage"`
	EndCursor   *string `json:"endCursor"`
}
type gqlAuthor struct {
	Login      string `json:"login"`
	DatabaseID int64  `json:"databaseId"`
}
type gqlDiscussionRef struct {
	Number     int `json:"number"`
	Repository struct {
		NameWithOwner string `json:"nameWithOwner"`
	} `json:"repository"`
}
type gqlPost struct {
	ID         string     `json:"id"`
	DatabaseID int64      `json:"databaseId"`
	Body       string     `json:"body"`
	CreatedAt  time.Time  `json:"createdAt"`
	Author     *gqlAuthor `json:"author"`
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
	Closed    bool       `json:"closed"`
	ClosedAt  *time.Time `json:"closedAt"`
	UpdatedAt time.Time  `json:"updatedAt"`
	Title     string     `json:"title"`
	Comments  struct {
		Nodes    []gqlComment `json:"nodes"`
		PageInfo gqlPage      `json:"pageInfo"`
	} `json:"comments"`
}
type gqlEnvelope struct {
	Data struct {
		Viewer struct {
			RepositoryDiscussions struct {
				Nodes    []gqlDiscussionRef `json:"nodes"`
				PageInfo gqlPage            `json:"pageInfo"`
			} `json:"repositoryDiscussions"`
			RepositoryDiscussionComments struct {
				Nodes []struct {
					Discussion gqlDiscussionRef `json:"discussion"`
				} `json:"nodes"`
				PageInfo gqlPage `json:"pageInfo"`
			} `json:"repositoryDiscussionComments"`
		} `json:"viewer"`
		Repository *struct {
			Discussion *gqlDiscussion `json:"discussion"`
		} `json:"repository"`
		Node *struct {
			Replies gqlReplies `json:"replies"`
		} `json:"node"`
	} `json:"data"`
	Errors []struct {
		Message string `json:"message"`
		Type    string `json:"type"`
	} `json:"errors"`
}

var errGraphQLRateLimit = errors.New("GitHub GraphQL rate limit exhausted")

func (c *Client) query(ctx context.Context, q string, vars map[string]any) (gqlEnvelope, error) {
	var response gqlEnvelope
	if jobctx.PreemptionRequested(ctx) {
		return response, jobctx.ErrYieldedToWaiter
	}
	if err := c.GraphQL(ctx, map[string]any{"query": q, "variables": vars}, &response); err != nil {
		return response, err
	}
	if len(response.Errors) > 0 {
		if response.Errors[0].Type == "RATE_LIMITED" {
			return response, fmt.Errorf("%w: %s", errGraphQLRateLimit, response.Errors[0].Message)
		}
		return response, fmt.Errorf("GitHub GraphQL: %s", response.Errors[0].Message)
	}
	return response, nil
}

func (c *Client) discoverDiscussions(ctx context.Context) ([]threadState, error) {
	var result []threadState
	for _, field := range []string{"repositoryDiscussions", "repositoryDiscussionComments"} {
		node := "number repository { nameWithOwner }"
		if field == "repositoryDiscussionComments" {
			node = "discussion { number repository { nameWithOwner } }"
		}
		query := fmt.Sprintf(`query($after:String) { viewer { %s(first:100,after:$after) { nodes { %s } pageInfo { hasNextPage endCursor } } } }`, field, node)
		var after *string
		for {
			response, err := c.query(ctx, query, map[string]any{"after": after})
			if err != nil {
				return result, err
			}
			var page gqlPage
			if field == "repositoryDiscussions" {
				page = response.Data.Viewer.RepositoryDiscussions.PageInfo
				for _, item := range response.Data.Viewer.RepositoryDiscussions.Nodes {
					result = append(result, threadState{Repo: strings.ToLower(item.Repository.NameWithOwner), Number: item.Number, Discussion: true})
				}
			} else {
				page = response.Data.Viewer.RepositoryDiscussionComments.PageInfo
				for _, item := range response.Data.Viewer.RepositoryDiscussionComments.Nodes {
					result = append(result, threadState{Repo: strings.ToLower(item.Discussion.Repository.NameWithOwner), Number: item.Discussion.Number, Discussion: true})
				}
			}
			if !page.HasNextPage {
				break
			}
			if page.EndCursor == nil {
				return result, errors.New("GitHub discussion page lacks cursor")
			}
			after = page.EndCursor
		}
	}
	return result, nil
}

func (p gqlPost) message(kind string) threadMessage {
	var user *github.User
	if p.Author != nil {
		user = &github.User{Login: &p.Author.Login, ID: &p.Author.DatabaseID}
	}
	return threadMessage{key: kind + ":" + p.ID, kind: "github_comment", body: p.Body, sender: user, sent: p.CreatedAt, raw: p}
}

const discussionQuery = `query($owner:String!,$repo:String!,$number:Int!,$after:String) {
 repository(owner:$owner,name:$repo) { discussion(number:$number) { id databaseId title body createdAt updatedAt closed closedAt author { login ... on User { databaseId } ... on Bot { databaseId } } comments(first:100,after:$after) { nodes { id databaseId body createdAt author { login ... on User { databaseId } ... on Bot { databaseId } } replies(first:100) { nodes { id databaseId body createdAt author { login ... on User { databaseId } ... on Bot { databaseId } } } pageInfo { hasNextPage endCursor } } } pageInfo { hasNextPage endCursor } } } } }`
const replyQuery = `query($id:ID!,$after:String) { node(id:$id) { ... on DiscussionComment { replies(first:100,after:$after) { nodes { id databaseId body createdAt author { login ... on User { databaseId } ... on Bot { databaseId } } } pageInfo { hasNextPage endCursor } } } } }`

func (c *Client) discussion(ctx context.Context, state *threadState) (string, []threadMessage, error) {
	parts := strings.Split(state.Repo, "/")
	if len(parts) != 2 {
		return "", nil, fmt.Errorf("invalid repository %q", state.Repo)
	}
	var title string
	var messages []threadMessage
	var after *string
	for {
		result, err := c.query(ctx, discussionQuery, map[string]any{"owner": parts[0], "repo": parts[1], "number": state.Number, "after": after})
		if err != nil {
			return "", nil, err
		}
		if result.Data.Repository == nil || result.Data.Repository.Discussion == nil {
			return "", nil, errors.New("GitHub discussion unavailable")
		}
		discussion := result.Data.Repository.Discussion
		if after == nil {
			title = discussion.Title
			first := discussion.gqlPost.message("discussion")
			first.raw = discussion
			first.kind = "github_thread"
			messages = append(messages, first)
			if discussion.Closed && discussion.ClosedAt != nil {
				messages = append(messages, threadMessage{key: fmt.Sprintf("discussion_closed:%s:%d", discussion.ID, discussion.ClosedAt.Unix()), kind: "github_event", body: "closed this discussion", sent: *discussion.ClosedAt, raw: discussion})
				state.ClosedAt = discussion.ClosedAt
			} else if !discussion.Closed && state.ClosedAt != nil {
				messages = append(messages, threadMessage{key: fmt.Sprintf("discussion_reopened:%s:%d", discussion.ID, state.ClosedAt.Unix()), kind: "github_event", body: "reopened this discussion", sent: discussion.UpdatedAt, raw: discussion})
				state.ClosedAt = nil
			}
		}
		for _, comment := range discussion.Comments.Nodes {
			post := comment.gqlPost.message("discussion_comment")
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
