package githubsync

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/go-github/v88/github"
	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/messageimport"
	"go.kenn.io/msgvault/internal/store"
)

type Summary struct {
	SourceID       int64
	Added, Skipped int
	Failed         int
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

func gone(err error) bool {
	var response *github.ErrorResponse
	return errors.Is(err, errDiscussionGone) || (errors.As(err, &response) && response.Response != nil &&
		(response.Response.StatusCode == http.StatusNotFound || response.Response.StatusCode == http.StatusGone))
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
	checkpoint := &store.Checkpoint{}
	defer func() {
		// Record the outcome even when the caller has cancelled.
		cleanup := context.WithoutCancel(ctx)
		checkpoint.MessagesAdded = int64(summary.Added)
		if ctx.Err() != nil {
			retErr = errors.Join(retErr, ctx.Err(), st.InterruptSyncWithCheckpoint(cleanup, run, ctx.Err(), checkpoint))
			return
		}
		if retErr != nil {
			retErr = errors.Join(retErr, st.FailSyncWithCheckpointContext(cleanup, run, retErr.Error(), checkpoint))
			return
		}
		if err := st.UpdateSyncCheckpointContext(cleanup, run, checkpoint); err != nil {
			retErr = errors.Join(err, st.FailSyncWithCheckpointContext(cleanup, run, err.Error(), checkpoint))
			return
		}
		retErr = st.CompleteSyncAndPreserveSourceCursorContext(cleanup, run, source.ID, "")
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

	found, discoveryErr := s.client.discoverEvents(ctx, login)
	if err := addThreads(ctx, st, source.ID, found, &threads, known); err != nil {
		return summary, err
	}
	if discoveryErr != nil {
		if classify(discoveryErr) == stop {
			if errors.Is(discoveryErr, jobctx.ErrYieldedToWaiter) {
				return summary, nil
			}
			return summary, discoveryErr
		}
		restLimited = classify(discoveryErr) == limited
		collected = errors.Join(collected, discoveryErr)
	}
	found, discoveryErr = s.client.discoverDiscussions(ctx)
	if err := addThreads(ctx, st, source.ID, found, &threads, known); err != nil {
		return summary, err
	}
	if discoveryErr != nil {
		if classify(discoveryErr) == stop {
			if errors.Is(discoveryErr, jobctx.ErrYieldedToWaiter) {
				return summary, collected
			}
			return summary, errors.Join(collected, discoveryErr)
		}
		graphLimited = classify(discoveryErr) == limited
		collected = errors.Join(collected, discoveryErr)
	}
	slices.SortStableFunc(threads, func(a, b threadState) int {
		switch {
		case a.CheckedAt == nil && b.CheckedAt == nil:
			return 0
		case a.CheckedAt == nil:
			return -1
		case b.CheckedAt == nil:
			return 1
		default:
			return a.CheckedAt.Compare(*b.CheckedAt)
		}
	})
	if err := st.AddAccountIdentityContext(ctx, source.ID, login, "github"); err != nil {
		return summary, err
	}
	writer := messageimport.NewWriter(st, source, messageimport.WithSenderIdentifierType("github"))
	for _, thread := range threads {
		if err := ctx.Err(); err != nil {
			return summary, errors.Join(collected, err)
		}
		if jobctx.PreemptionRequested(ctx) {
			return summary, collected
		}
		if thread.FutureVersion || thread.Malformed {
			summary.Skipped++
			slog.Warn("skipping GitHub thread with malformed or newer metadata", "thread", thread.key())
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
			title, etag, messages, unchanged, err = s.client.thread(ctx, &thread)
		}
		if err != nil {
			switch classify(err) {
			case stop:
				if errors.Is(err, jobctx.ErrYieldedToWaiter) {
					return summary, collected
				}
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
				if gone(err) {
					summary.Skipped++
				} else {
					summary.Failed++
					collected = errors.Join(collected, fmt.Errorf("fetch %s: %w", thread.key(), err))
				}
				slog.Warn("unable to fetch GitHub thread", "thread", thread.key(), "error", err)
				status := store.SyncRunItemStatusError
				if gone(err) {
					status = store.SyncRunItemStatusSkipped
				}
				_ = st.RecordSyncRunItemContext(ctx, store.SyncRunItem{SyncRunID: run, SourceMessageID: thread.key(), Phase: "fetch", Status: status, ErrorKind: "fetch_error", ErrorMessage: err.Error()})
				if !gone(err) {
					continue
				}
			}
		} else if !unchanged {
			n, archiveErr := archiveMessages(ctx, writer, thread, title, messages)
			summary.Added += n
			if archiveErr != nil {
				if classify(archiveErr) == stop {
					if errors.Is(archiveErr, jobctx.ErrYieldedToWaiter) {
						return summary, collected
					}
					return summary, errors.Join(collected, archiveErr)
				}
				summary.Failed++
				collected = errors.Join(collected, fmt.Errorf("archive %s: %w", thread.key(), archiveErr))
				_ = st.RecordSyncRunItemContext(ctx, store.SyncRunItem{SyncRunID: run, SourceMessageID: thread.key(), Phase: "ingest", Status: store.SyncRunItemStatusError, ErrorKind: "archive_error", ErrorMessage: archiveErr.Error()})
				continue
			}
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

func addThreads(ctx context.Context, st *store.Store, sourceID int64, found []threadState, threads *[]threadState, known map[string]bool) error {
	for _, thread := range found {
		if (thread.Discussion && thread.NodeID == "") || known[thread.key()] {
			continue
		}
		id, err := st.EnsureConversationWithTypeContext(ctx, sourceID, thread.key(), "github_thread", "")
		if err != nil {
			return err
		}
		thread.ID = id
		known[thread.key()] = true
		*threads = append(*threads, thread)
	}
	return nil
}
