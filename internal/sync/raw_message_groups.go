package sync

import (
	"context"
	"iter"

	"go.kenn.io/msgvault/internal/gmail"
	"go.kenn.io/msgvault/internal/store"
)

// maxHeldMessages bounds the complete messages that a sync holds in memory. A
// list page can name 500 messages, and one message can have 25 MB or more.
const maxHeldMessages = 25

// rawMessageGroups fetches messages in small groups, so that the caller can
// store one group before the next one is fetched.
type rawMessageGroups struct {
	syncer        *Syncer
	messageIDs    []string
	validationIDs map[string]inconclusiveLabelRefresh
	afterGroup    func() error

	err     error    // stopped the iteration
	missing []string // the IDs that were not fetched because of err
}

// all yields the result of each message with its index in messageIDs. Check err
// after the iteration.
func (g *rawMessageGroups) all(ctx context.Context) iter.Seq2[int, gmail.RawMessageBatchResult] {
	return func(yield func(int, gmail.RawMessageBatchResult) bool) {
		for start := 0; start < len(g.messageIDs); start += maxHeldMessages {
			end := min(start+maxHeldMessages, len(g.messageIDs))
			results, err := g.syncer.getMessagesRawBatchWithIdentityValidation(ctx, g.messageIDs[start:end], g.validationIDs)
			if err != nil {
				g.err, g.missing = err, g.messageIDs[start:]
				return
			}
			for i := range end - start {
				result := gmail.RawMessageBatchResult{ID: g.messageIDs[start+i], Err: errRawBatchMissing}
				if i < len(results) {
					result = results[i]
				}
				if !yield(start+i, result) {
					return
				}
			}
			if g.afterGroup != nil {
				if g.err = g.afterGroup(); g.err != nil {
					return
				}
			}
		}
	}
}

func (s *Syncer) recordMissingGroups(syncID int64, groups *rawMessageGroups, checkpoint *store.Checkpoint) {
	for _, id := range groups.missing {
		s.recordSyncItem(syncID, id, syncItemPhaseFetch, store.SyncRunItemStatusError, syncItemKindBatchFetchError, groups.err)
	}
	checkpoint.ErrorsCount += int64(len(groups.missing))
}
