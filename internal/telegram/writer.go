package telegram

import (
	"context"
	"strings"

	"go.kenn.io/msgvault/internal/beeper"
	"go.kenn.io/msgvault/internal/store"
)

func newParticipantResolver(ctx context.Context, st *store.Store, sourceID int64) (func(id, name string) (int64, error), map[string]int64) {
	participants := map[string]int64{}
	named := map[string]bool{}
	return func(id, name string) (int64, error) {
		if id == "" {
			return 0, nil
		}
		if pid, ok := participants[id]; ok && (name == "" || named[id]) {
			return pid, nil
		}
		pid, err := st.EnsureParticipantByIdentifierContext(ctx, SourceType, id, name)
		if err != nil {
			return 0, err
		}
		if _, seen := participants[id]; !seen && strings.HasPrefix(id, "user") {
			if err := beeper.LinkTelegramUser(ctx, st, sourceID, pid, strings.TrimPrefix(id, "user")); err != nil {
				return 0, err
			}
		}
		participants[id] = pid
		named[id] = name != ""
		return pid, nil
	}, participants
}

type Writer struct {
	st        *store.Store
	sourceID  int64
	ownerPID  int64
	ownerName string
	resolve   func(id, name string) (int64, error)
	Summary   ImportSummary
}

func NewWriter(ctx context.Context, st *store.Store, sourceID int64, ownerKey, ownerName string) (*Writer, error) {
	resolve, _ := newParticipantResolver(ctx, st, sourceID)
	ownerPID, err := resolve(ownerKey, ownerName)
	if err != nil {
		return nil, err
	}
	return &Writer{st: st, sourceID: sourceID, ownerPID: ownerPID, ownerName: ownerName, resolve: resolve}, nil
}

func (w *Writer) WriteChat(ctx context.Context, chat *Chat) error {
	return importChat(ctx, w.st, w.resolve, w.sourceID, w.ownerPID, w.ownerName, chat, ImportOptions{}, &w.Summary)
}

func (w *Writer) Finish(ctx context.Context) error {
	if err := w.st.ResolveDeferredMessageRepliesContext(ctx, w.sourceID, MessageType, 500); err != nil {
		return err
	}
	return w.st.RecomputeConversationStatsContext(ctx, w.sourceID)
}
