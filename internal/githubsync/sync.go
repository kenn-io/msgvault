package githubsync

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/go-github/v88/github"
	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/store"
)

type Summary struct {
	SourceID       int64
	Added, Skipped int
}
type Syncer struct {
	store  *store.Store
	client *Client
}

func NewSyncer(st *store.Store, client *Client) *Syncer { return &Syncer{store: st, client: client} }

type failure int

const (
	ordinary failure = iota
	limited
	stop
)

func classify(err error) failure {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, jobctx.ErrYieldedToWaiter) {
		return stop
	}
	var rate *github.RateLimitError
	var abuse *github.AbuseRateLimitError
	if errors.Is(err, errGraphQLRateLimit) || errors.As(err, &rate) || errors.As(err, &abuse) {
		return limited
	}
	var apiErr *github.ErrorResponse
	if errors.As(err, &apiErr) && apiErr.Response != nil && apiErr.Response.StatusCode == http.StatusUnauthorized {
		return stop
	}
	return ordinary
}

func (s *Syncer) Sync(ctx context.Context) (summary Summary, retErr error) {
	user, err := s.client.Account(ctx)
	if err != nil {
		return summary, err
	}
	login := strings.ToLower(user.GetLogin())
	if login == "" || user.GetID() == 0 {
		return summary, errors.New("GitHub account has no login or numeric ID")
	}
	source, err := s.store.GetOrCreateSourceContext(ctx, SourceType, strconv.FormatInt(user.GetID(), 10))
	if err != nil {
		return summary, err
	}
	summary.SourceID = source.ID
	if err := s.store.UpdateSourceDisplayNameContext(ctx, source.ID, user.GetLogin()); err != nil {
		return summary, err
	}
	run, err := s.store.StartSyncContext(ctx, source.ID, SourceType)
	if err != nil {
		return summary, err
	}
	st := s.store.ScopedToSync(source.ID, run)
	defer func() {
		// Record the outcome even when the caller has cancelled.
		cleanup := context.WithoutCancel(ctx)
		statsErr := st.RecomputeConversationStatsContext(cleanup, source.ID)
		retErr = errors.Join(retErr, statsErr)
		if errors.Is(retErr, jobctx.ErrYieldedToWaiter) {
			retErr = errors.Join(statsErr, st.PauseSyncWithCheckpoint(cleanup, run, &store.Checkpoint{MessagesAdded: int64(summary.Added)}))
			return
		}
		if ctx.Err() != nil {
			retErr = errors.Join(retErr, st.InterruptSyncWithCheckpoint(cleanup, run, ctx.Err(), &store.Checkpoint{MessagesAdded: int64(summary.Added)}))
			return
		}
		if retErr != nil {
			retErr = errors.Join(retErr, st.FailSyncContext(cleanup, run, retErr.Error()))
			return
		}
		retErr = st.CompleteSyncContext(cleanup, run, "")
	}()
	threads, err := followedThreads(ctx, st, source.ID)
	if err != nil {
		return summary, err
	}
	known := map[string]bool{}
	for _, thread := range threads {
		known[thread.key()] = true
	}
	var collected error
	var restLimited, graphLimited bool
	add := func(found []threadState) error {
		for _, thread := range found {
			if thread.Repo == "" || thread.Number <= 0 {
				continue
			}
			if known[thread.key()] {
				continue
			}
			if _, err := st.EnsureConversationWithTypeContext(ctx, source.ID, thread.key(), "github_thread", ""); err != nil {
				return err
			}
			known[thread.key()] = true
			threads = append(threads, thread)
		}
		return nil
	}
	found, discoveryErr := s.client.discoverEvents(ctx, login)
	if err := add(found); err != nil {
		return summary, err
	}
	if discoveryErr != nil {
		if classify(discoveryErr) == stop {
			return summary, discoveryErr
		}
		restLimited = classify(discoveryErr) == limited
		collected = errors.Join(collected, discoveryErr)
	}
	found, discoveryErr = s.client.discoverDiscussions(ctx)
	if err := add(found); err != nil {
		return summary, err
	}
	if discoveryErr != nil {
		if classify(discoveryErr) == stop {
			return summary, errors.Join(collected, discoveryErr)
		}
		graphLimited = classify(discoveryErr) == limited
		collected = errors.Join(collected, discoveryErr)
	}
	participants := map[string]int64{}
	for _, thread := range threads {
		if err := ctx.Err(); err != nil {
			return summary, errors.Join(collected, err)
		}
		if jobctx.PreemptionRequested(ctx) {
			return summary, jobctx.ErrYieldedToWaiter
		}
		if thread.FutureVersion {
			summary.Skipped++
			slog.Warn("skipping GitHub thread with newer metadata", "thread", thread.key())
			continue
		}
		if (thread.Discussion && graphLimited) || (!thread.Discussion && restLimited) {
			continue
		}
		var title, etag string
		var messages []threadMessage
		var unchanged bool
		if thread.Discussion {
			title, messages, err = s.client.discussion(ctx, &thread)
		} else {
			title, etag, messages, unchanged, err = s.client.thread(ctx, thread)
		}
		if err != nil {
			switch classify(err) {
			case stop:
				return summary, errors.Join(collected, err)
			case limited:
				if thread.Discussion {
					graphLimited = true
				} else {
					restLimited = true
				}
				collected = errors.Join(collected, err)
				continue
			default:
				collected = errors.Join(collected, fmt.Errorf("fetch %s: %w", thread.key(), err))
				summary.Skipped++
				slog.Warn("skipping GitHub thread", "thread", thread.key(), "error", err)
				_ = st.RecordSyncRunItemContext(ctx, store.SyncRunItem{SyncRunID: run, SourceMessageID: thread.key(), Phase: "fetch", Status: store.SyncRunItemStatusSkipped, ErrorKind: "fetch_error", ErrorMessage: err.Error()})
			}
		} else if !unchanged {
			n, archiveErr := archiveMessages(ctx, st, source.ID, user.GetID(), participants, thread, title, messages)
			if archiveErr != nil {
				return summary, fmt.Errorf("archive %s: %w", thread.key(), archiveErr)
			}
			summary.Added += n
			if !thread.Discussion {
				thread.ETag = etag
			}
		}
		now := time.Now().UTC()
		thread.CheckedAt = &now
		if err := saveThread(ctx, st, source.ID, thread); err != nil {
			return summary, err
		}
	}
	return summary, collected
}
