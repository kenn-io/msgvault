package githubsync

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/google/go-github/v88/github"
	"go.kenn.io/msgvault/internal/jobctx"
)

type threadRef struct {
	Repo   string
	Number int
}

func eventThread(event *github.Event) (threadRef, bool, error) {
	switch event.GetType() {
	case "IssuesEvent", "IssueCommentEvent", "PullRequestEvent", "PullRequestReviewEvent", "PullRequestReviewCommentEvent":
	default:
		return threadRef{}, false, nil
	}
	payload, err := event.ParsePayload()
	if err != nil {
		return threadRef{}, false, fmt.Errorf("parse %s: %w", event.GetType(), err)
	}
	var number int
	switch value := payload.(type) {
	case *github.IssuesEvent:
		if value.GetAction() != "opened" {
			return threadRef{}, false, nil
		}
		number = value.GetIssue().GetNumber()
	case *github.IssueCommentEvent:
		number = value.GetIssue().GetNumber()
	case *github.PullRequestEvent:
		if value.GetAction() != "opened" {
			return threadRef{}, false, nil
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
	repo := strings.ToLower(event.GetRepo().GetName())
	if number <= 0 || len(strings.Split(repo, "/")) != 2 {
		return threadRef{}, false, fmt.Errorf("invalid thread in %s", event.GetType())
	}
	return threadRef{Repo: repo, Number: number}, true, nil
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
			return result, err
		}
		for _, event := range events {
			ref, ok, err := eventThread(event)
			if err != nil {
				slog.Warn("skipping invalid GitHub event", "error", err)
				continue
			}
			if ok {
				result = append(result, threadState{Repo: ref.Repo, Number: ref.Number})
			}
		}
		if response.NextPage == 0 {
			break
		}
	}
	return result, nil
}
