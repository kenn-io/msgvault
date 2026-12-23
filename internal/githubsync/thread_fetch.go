package githubsync

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strings"
	"time"

	"github.com/google/go-github/v88/github"
)

// thread fetches an issue or pull request when its validator changed. The
// caller saves the updated validators only after the messages are archived.
func (c *Client) thread(ctx context.Context, state *threadState) (string, []threadMessage, error) {
	base := fmt.Sprintf("repositories/%d", state.RepoID)
	issuePath := fmt.Sprintf("%s/issues/%d", base, state.Number)
	raw, etag, unchanged, err := c.getRaw(ctx, issuePath, state.ETag)
	if err != nil {
		return "", nil, err
	}
	var pullETag string
	if unchanged {
		if !state.PullRequest {
			return "", nil, nil
		}
		// Inline review comments may not change the issue validator; check the PR separately.
		_, tag, pullUnchanged, err := c.getRaw(ctx, fmt.Sprintf("%s/pulls/%d", base, state.Number), state.PullETag)
		if pullETag = tag; err != nil || pullUnchanged {
			return "", nil, err
		}
		if raw, etag, _, err = c.getRaw(ctx, issuePath, ""); err != nil {
			return "", nil, err
		}
	}
	var issue github.Issue
	if err := json.Unmarshal(raw, &issue); err != nil {
		return "", nil, err
	}
	if issue.IsPullRequest() && !unchanged {
		if _, pullETag, _, err = c.getRaw(ctx, fmt.Sprintf("%s/pulls/%d", base, state.Number), ""); err != nil {
			return "", nil, err
		}
	}
	messages := []threadMessage{{key: fmt.Sprintf("issue:%d", issue.GetID()), kind: "github_thread", body: issue.GetBody(), sender: issue.User, sent: issue.GetCreatedAt().Time, raw: raw}}
	err = c.eachPage(ctx, fmt.Sprintf("%s/issues/%d/timeline", base, state.Number), func(rows []jsontext.Value) error {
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
				// A review with only inline comments has no summary worth archiving,
				// but an archived summary must be replaced once it is cleared.
				m.updateOnly = strings.EqualFold(entry.GetState(), "commented") && entry.GetBody() == ""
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
		return "", nil, err
	}
	if issue.IsPullRequest() {
		err = c.eachPage(ctx, fmt.Sprintf("%s/pulls/%d/comments", base, state.Number), func(rows []jsontext.Value) error {
			for _, row := range rows {
				var comment github.PullRequestComment
				if err := json.Unmarshal(row, &comment); err != nil {
					return err
				}
				// Lead with the reviewed file so readers and search can tell inline comments apart.
				location := comment.GetPath()
				// Outdated comments drop line but keep original_line.
				if line := cmp.Or(comment.GetLine(), comment.GetOriginalLine()); location != "" && line != 0 {
					location = fmt.Sprintf("%s:%d", location, line)
				}
				text := comment.GetBody()
				if location != "" {
					text = location + "\n\n" + text
				}
				messages = append(messages, threadMessage{key: fmt.Sprintf("review_comment:%d", comment.GetID()), kind: "github_comment", body: text, sender: comment.User, sent: comment.GetCreatedAt().Time, raw: row})
			}
			return nil
		})
		if err != nil {
			return "", nil, err
		}
	}
	state.ETag, state.PullETag, state.PullRequest = etag, pullETag, issue.IsPullRequest()
	state.ClosedAt = time.Time{}
	if issue.GetState() == "closed" {
		state.ClosedAt = issue.GetClosedAt().Time
	}
	repo := strings.TrimPrefix(issue.GetRepositoryURL(), "https://api.github.com/repos/")
	return fmt.Sprintf("%s#%d %s", repo, state.Number, issue.GetTitle()), messages, nil
}
