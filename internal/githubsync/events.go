package githubsync

import (
	"context"
	"fmt"

	"github.com/google/go-github/v93/github"
	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/store/sqltrace"
)

func eventThread(event *github.Event) (threadState, bool, error) {
	switch event.GetType() {
	case "IssuesEvent", "IssueCommentEvent", "PullRequestEvent", "PullRequestReviewEvent", "PullRequestReviewCommentEvent":
	default:
		return threadState{}, false, nil
	}
	payload, err := event.ParsePayload()
	if err != nil {
		return threadState{}, false, fmt.Errorf("parse %s: %w", event.GetType(), err)
	}
	var number int
	switch value := payload.(type) {
	case *github.IssuesEvent:
		if value.GetAction() != "opened" {
			return threadState{}, false, nil
		}
		number = value.GetIssue().GetNumber()
	case *github.IssueCommentEvent:
		number = value.GetIssue().GetNumber()
	case *github.PullRequestEvent:
		if value.GetAction() != "opened" {
			return threadState{}, false, nil
		}
		number = value.GetNumber()
		if number == 0 {
			number = value.GetPullRequest().GetNumber()
		}
	case *github.PullRequestReviewEvent:
		number = value.GetPullRequest().GetNumber()
	case *github.PullRequestReviewCommentEvent:
		number = value.GetPullRequest().GetNumber()
	}
	repoID := event.GetRepo().GetID()
	if number <= 0 || repoID <= 0 {
		return threadState{}, false, fmt.Errorf("invalid thread in %s", event.GetType())
	}
	return threadState{RepoID: repoID, Number: number, discovered: event.GetCreatedAt().Time}, true, nil
}

// discoverEvents reads the bounded activity feed on every run.
func (c *Client) discoverEvents(ctx context.Context, login string) ([]threadState, error) {
	var result []threadState
	for page := 1; page <= 3; page++ {
		if jobctx.PreemptionRequested(ctx) {
			return result, jobctx.ErrYieldedToWaiter
		}
		events, response, err := c.api.Activity.ListEventsPerformedByUser(ctx, login, false, &github.ListOptions{PerPage: 100, Page: page})
		if err != nil {
			return result, fmt.Errorf("list GitHub events: %w", err)
		}
		for _, event := range events {
			thread, ok, err := eventThread(event)
			if err != nil {
				sqltrace.FromContext(ctx).Logger.Warn("skipping invalid GitHub event", "error", err)
				continue
			}
			if ok {
				result = append(result, thread)
			}
		}
		if response.NextPage == 0 {
			break
		}
	}
	return result, nil
}
