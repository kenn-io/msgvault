package githubsync

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/go-github/v88/github"
)

func (c *Client) thread(ctx context.Context, state *threadState) (string, string, []threadMessage, bool, error) {
	pullETag := state.PullETag
	base := fmt.Sprintf("repositories/%d", state.RepoID)
	issuePath := fmt.Sprintf("%s/issues/%d", base, state.Number)
	raw, etag, unchanged, err := c.getRaw(ctx, issuePath, state.ETag)
	if err != nil {
		return "", "", nil, false, err
	}
	if unchanged {
		if !state.PullRequest {
			return "", state.ETag, nil, true, nil
		}
		// Inline review comments may not change the issue validator; check the PR separately.
		_, newPullETag, pullUnchanged, err := c.getRaw(ctx, fmt.Sprintf("%s/pulls/%d", base, state.Number), state.PullETag)
		if err != nil {
			return "", "", nil, false, err
		}
		if pullUnchanged {
			return "", state.ETag, nil, true, nil
		}
		pullETag = newPullETag
		raw, etag, _, err = c.getRaw(ctx, issuePath, "")
		if err != nil {
			return "", "", nil, false, err
		}
	}

	issue, pullETag, err := c.parseThread(ctx, raw, base, state.Number, pullETag)
	if err != nil {
		return "", "", nil, false, err
	}
	messages := []threadMessage{{key: fmt.Sprintf("issue:%d", issue.GetID()), kind: "github_thread", body: issue.GetBody(), sender: issue.User, sent: issue.GetCreatedAt().Time, raw: raw}}
	err = c.eachPage(ctx, fmt.Sprintf("%s/issues/%d/timeline", base, state.Number), func(rows []json.RawMessage) error {
		for _, row := range rows {
			var entry github.Timeline
			if err := json.Unmarshal(row, &entry); err != nil {
				return err
			}
			m := threadMessage{sender: entry.User, body: entry.GetBody(), sent: entry.GetCreatedAt().Time, raw: row}
			switch entry.GetEvent() {
			case "commented":
				m.key = fmt.Sprintf("comment:%d", entry.GetID())
				m.kind = "github_comment"
			case "reviewed":
				if strings.EqualFold(entry.GetState(), "commented") && entry.GetBody() == "" {
					continue
				}
				m.key = fmt.Sprintf("review:%d", entry.GetID())
				m.kind = "github_review"
				if state := entry.GetState(); state != "" {
					m.body = strings.ToLower(strings.ReplaceAll(state, "_", " ")) + "\n\n" + m.body
				}
				m.sent = entry.GetSubmittedAt().Time
			case "closed", "reopened", "merged":
				m.key = fmt.Sprintf("event:%d", entry.GetID())
				m.kind = "github_event"
				m.sender = entry.Actor
				m.body = entry.GetEvent() + " this thread"
				if login := entry.Actor.GetLogin(); login != "" {
					m.body = login + " " + m.body
				}
			default:
				continue
			}
			messages = append(messages, m)
		}
		return nil
	})
	if err != nil {
		return "", "", nil, false, err
	}
	if issue.IsPullRequest() {
		err = c.eachPage(ctx, fmt.Sprintf("%s/pulls/%d/comments", base, state.Number), func(rows []json.RawMessage) error {
			for _, row := range rows {
				var comment github.PullRequestComment
				if err := json.Unmarshal(row, &comment); err != nil {
					return err
				}
				messages = append(messages, threadMessage{key: fmt.Sprintf("review_comment:%d", comment.GetID()), kind: "github_comment", body: comment.GetBody(), sender: comment.User, sent: comment.GetCreatedAt().Time, raw: row})
			}
			return nil
		})
		if err != nil {
			return "", "", nil, false, err
		}
	}
	state.PullRequest = issue.IsPullRequest()
	state.PullETag = pullETag
	repo := strings.TrimPrefix(issue.GetRepositoryURL(), "https://api.github.com/repos/")
	if repo == "" {
		repo = fmt.Sprintf("%d", state.RepoID)
	}
	return fmt.Sprintf("%s#%d %s", repo, state.Number, issue.GetTitle()), etag, messages, false, nil
}

func (c *Client) parseThread(ctx context.Context, raw []byte, base string, number int, pullETag string) (github.Issue, string, error) {
	var issue github.Issue
	if err := json.Unmarshal(raw, &issue); err != nil {
		return issue, "", err
	}
	if issue.IsPullRequest() {
		_, tag, _, err := c.getRaw(ctx, fmt.Sprintf("%s/pulls/%d", base, number), "")
		return issue, tag, err
	}
	return issue, pullETag, nil
}
