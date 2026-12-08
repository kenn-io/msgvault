package githubsync

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/go-github/v88/github"
)

func (c *Client) thread(ctx context.Context, state threadState) (string, string, []threadMessage, bool, error) {
	parts := strings.Split(state.Repo, "/")
	if len(parts) != 2 {
		return "", "", nil, false, fmt.Errorf("invalid repository %q", state.Repo)
	}
	owner, repo := parts[0], parts[1]
	issuePath := fmt.Sprintf("repos/%s/%s/issues/%d", owner, repo, state.Number)
	raw, etag, unchanged, err := c.getRaw(ctx, issuePath, state.ETag)
	if err != nil {
		return "", "", nil, false, err
	}
	if unchanged {
		return "", state.ETag, nil, true, nil
	}

	var issue github.Issue
	if err := json.Unmarshal(raw, &issue); err != nil {
		return "", "", nil, false, err
	}
	messages := []threadMessage{{key: fmt.Sprintf("issue:%d", issue.GetID()), kind: "github_thread", body: issue.GetBody(), sender: issue.User, sent: issue.GetCreatedAt().Time, raw: raw}}
	err = c.eachPage(ctx, fmt.Sprintf("repos/%s/%s/issues/%d/timeline", owner, repo, state.Number), func(rows []json.RawMessage) error {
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
		err = c.eachPage(ctx, fmt.Sprintf("repos/%s/%s/pulls/%d/comments", owner, repo, state.Number), func(rows []json.RawMessage) error {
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
	return issue.GetTitle(), etag, messages, false, nil
}
