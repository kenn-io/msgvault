package messageimport

import (
	"context"
	"errors"

	"go.kenn.io/msgvault/internal/apiimport"
	"go.kenn.io/msgvault/internal/store"
)

// Writer archives messages into one existing source during a sync run that
// its caller owns. A connector writes each item it fetches through it, with
// the same validation, sender identity, search indexing and idempotency as
// the import API.
type Writer struct {
	store                *store.Store
	sourceID             int64
	sourceType           string
	sourceIdentifier     string
	senderIdentifierType string
	allowMissingSentAt   bool
}

// WriterOption configures a connector's message writer.
type WriterOption func(*Writer)

// WithSenderIdentifierType uses sender IDs as identifiers of the given type.
func WithSenderIdentifierType(identifierType string) WriterOption {
	return func(w *Writer) { w.senderIdentifierType = identifierType }
}

// WithOptionalSentAt lets a connector archive messages with an unknown send time.
func WithOptionalSentAt() WriterOption {
	return func(w *Writer) { w.allowMissingSentAt = true }
}

// NewWriter writes into source through st, which the caller scopes to its
// sync run with store.ScopedToSync.
func NewWriter(st *store.Store, source *store.Source, options ...WriterOption) *Writer {
	w := &Writer{
		store:            st,
		sourceID:         source.ID,
		sourceType:       source.SourceType,
		sourceIdentifier: source.Identifier,
	}
	for _, option := range options {
		option(w)
	}
	return w
}

// Write validates and stores one message, keyed by message.external_id
// within the source. Evidence identical to the stored copy writes nothing.
func (w *Writer) Write(ctx context.Context, message ImportedMessage) (apiimport.Write, error) {
	if w == nil || w.store == nil {
		return apiimport.Write{}, errors.New("message writer is unavailable")
	}
	normalized, err := normalizeMessageWithOptions(message, w.allowMissingSentAt)
	if err != nil {
		return apiimport.Write{}, err
	}
	snapshot, err := buildMessageSnapshot(w.sourceType, w.sourceIdentifier, normalized)
	if err != nil {
		return apiimport.Write{}, err
	}
	snapshot.SenderIdentifierType = w.senderIdentifierType
	return persist(ctx, w.store, w.sourceID, snapshot)
}
