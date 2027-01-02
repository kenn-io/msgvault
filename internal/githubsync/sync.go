package githubsync

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/go-github/v93/github"
	"go.kenn.io/msgvault/internal/identityops"
	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/messageimport"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/sqltrace"
	"go.kenn.io/msgvault/internal/syncerr"
)

type Summary struct {
	SourceID               int64
	Added, Skipped, Failed int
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
	user, _, err := s.client.api.Users.Get(ctx, "")
	if err != nil {
		return summary, fmt.Errorf("get GitHub account: %w", err)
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
	defer func() { syncerr.Recovered(recover(), &retErr) }()
	threads, err := followedThreads(ctx, st, source.ID)
	if err != nil {
		return summary, err
	}
	known := map[string]int{}
	for i, thread := range threads {
		known[thread.key()] = i
	}
	var collected error
	var restLimited, graphLimited bool
	// stopped ends the run on cancellation or a rejected token; preemption ends it cleanly.
	stopped := func(err error) error {
		if errors.Is(err, jobctx.ErrYieldedToWaiter) {
			return collected
		}
		return errors.Join(collected, err)
	}
	for _, discovery := range []struct {
		find    func(context.Context) ([]threadState, error)
		limited *bool
	}{
		{func(ctx context.Context) ([]threadState, error) { return s.client.discoverEvents(ctx, login) }, &restLimited},
		{s.client.discoverDiscussions, &graphLimited},
		// A followed discussion drops out of discovery when the account's only
		// comment in it is deleted; read its updatedAt directly instead.
		{func(ctx context.Context) ([]threadState, error) {
			return s.client.discussionUpdates(ctx, undiscovered(threads))
		}, &graphLimited},
	} {
		if *discovery.limited {
			continue
		}
		found, err := discovery.find(ctx)
		if addErr := addThreads(ctx, st, source.ID, found, &threads, known); addErr != nil {
			return summary, addErr
		}
		if err != nil {
			if classify(err) == stop {
				return summary, stopped(err)
			}
			*discovery.limited = classify(err) == limited
			collected = errors.Join(collected, err)
		}
	}
	slices.SortStableFunc(threads, func(a, b threadState) int { return a.CheckedAt.Compare(b.CheckedAt) })
	identityops.ConfirmDefaultIdentity(ctx, io.Discard, st, source.ID, login, login, "github", sqltrace.FromContext(ctx).Logger)
	writer := messageimport.NewWriter(st, source, messageimport.WithSenderIdentifierType("github"))
	for _, thread := range threads {
		if err := ctx.Err(); err != nil {
			return summary, errors.Join(collected, err)
		}
		if jobctx.PreemptionRequested(ctx) {
			return summary, collected
		}
		if thread.Malformed {
			summary.Skipped++
			sqltrace.FromContext(ctx).Logger.Warn("skipping GitHub thread with malformed metadata", "thread", thread.key())
			continue
		}
		if (thread.Discussion && graphLimited) || (!thread.Discussion && restLimited) {
			continue
		}
		if thread.gone {
			if err := skipGone(ctx, st, run, source.ID, thread, &summary, errDiscussionGone); err != nil {
				return summary, err
			}
			continue
		}
		switch {
		case thread.fresh():
			thread.Unfollowed = false
		case thread.Unfollowed:
			continue
		case thread.CheckedAt.IsZero():
			// Never archived yet.
		case thread.Discussion:
			// Unchanged since the last fetch. Discovery reports every change, so a
			// closed discussion costs nothing to keep following.
			continue
		case !thread.ClosedAt.IsZero() && time.Since(thread.ClosedAt) > closedFollowWindow:
			if err := unfollow(ctx, st, source.ID, thread); err != nil {
				return summary, err
			}
			continue
		}
		fetch := s.client.thread
		if thread.Discussion {
			fetch = s.client.discussion
		}
		title, messages, err := fetch(ctx, &thread)
		if err != nil {
			switch classify(err) {
			case ordinary:
				// Record the failure below.
			case stop:
				return summary, stopped(err)
			case limited:
				if thread.Discussion {
					graphLimited = true
				} else {
					restLimited = true
				}
				collected = errors.Join(collected, err)
				continue
			}
			if gone(err) {
				if err := skipGone(ctx, st, run, source.ID, thread, &summary, err); err != nil {
					return summary, err
				}
				continue
			}
			sqltrace.FromContext(ctx).Logger.Warn("unable to fetch GitHub thread", "thread", thread.key(), "error", err)
			summary.Failed++
			collected = errors.Join(collected, fmt.Errorf("fetch %s: %w", thread.key(), err))
			_ = st.RecordSyncRunItemContext(ctx, store.SyncRunItem{SyncRunID: run, SourceMessageID: thread.key(), Phase: "fetch", Status: store.SyncRunItemStatusError, ErrorKind: "fetch_error", ErrorMessage: err.Error()})
			continue
		}
		n, err := archiveMessages(ctx, st, source.ID, writer, thread, title, messages)
		summary.Added += n
		if err != nil {
			if classify(err) == stop {
				return summary, stopped(err)
			}
			summary.Failed++
			collected = errors.Join(collected, fmt.Errorf("archive %s: %w", thread.key(), err))
			_ = st.RecordSyncRunItemContext(ctx, store.SyncRunItem{SyncRunID: run, SourceMessageID: thread.key(), Phase: "ingest", Status: store.SyncRunItemStatusError, ErrorKind: "archive_error", ErrorMessage: err.Error()})
			continue
		}
		thread.CheckedAt = time.Now().UTC()
		thread.ActivityAt = later(thread.ActivityAt, thread.discovered)
		if err := saveThread(ctx, st, source.ID, thread); err != nil {
			return summary, err
		}
	}
	return summary, collected
}

// skipGone records a deleted or inaccessible thread as skipped. It stays
// archived but is no longer polled.
func skipGone(ctx context.Context, st *store.Store, run, sourceID int64, thread threadState, summary *Summary, cause error) error {
	sqltrace.FromContext(ctx).Logger.Warn("GitHub thread is gone; no longer following it", "thread", thread.key(), "error", cause)
	summary.Skipped++
	_ = st.RecordSyncRunItemContext(ctx, store.SyncRunItem{SyncRunID: run, SourceMessageID: thread.key(), Phase: "fetch", Status: store.SyncRunItemStatusSkipped, ErrorKind: "fetch_error", ErrorMessage: cause.Error()})
	return unfollow(ctx, st, sourceID, thread)
}

// undiscovered lists followed discussions this run's discovery did not report.
func undiscovered(threads []threadState) []string {
	var ids []string
	for _, thread := range threads {
		if thread.Discussion && thread.discovered.IsZero() && !thread.Unfollowed && !thread.Malformed && !thread.CheckedAt.IsZero() {
			ids = append(ids, thread.NodeID)
		}
	}
	return ids
}

// unfollow stops polling a thread until discovery reports newer activity.
func unfollow(ctx context.Context, st *store.Store, sourceID int64, thread threadState) error {
	thread.Unfollowed = true
	thread.ActivityAt = later(thread.ActivityAt, thread.discovered)
	return saveThread(ctx, st, sourceID, thread)
}

func addThreads(ctx context.Context, st *store.Store, sourceID int64, found []threadState, threads *[]threadState, known map[string]int) error {
	for _, thread := range found {
		if thread.Discussion && thread.NodeID == "" {
			continue
		}
		if i, ok := known[thread.key()]; ok {
			(*threads)[i].discovered = later((*threads)[i].discovered, thread.discovered)
			(*threads)[i].gone = (*threads)[i].gone || thread.gone
			continue
		}
		// Ensure the conversation now so a thread whose first fetch fails stays followed.
		if _, err := st.EnsureConversationWithTypeContext(ctx, sourceID, thread.key(), "github_thread", ""); err != nil {
			return err
		}
		known[thread.key()] = len(*threads)
		*threads = append(*threads, thread)
	}
	return nil
}
