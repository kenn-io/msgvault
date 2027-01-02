package callsync

import (
	"context"
	"errors"
	"fmt"

	"go.kenn.io/msgvault/internal/store"
)

// Importer archives one provider's call history.
type Importer interface {
	Import(ctx context.Context, opts Options) (*Summary, error)
}

// Source defers credential checks until after registration and retirement
// checks. A retired source need no longer have working credentials.
type Source struct {
	Type, Label string
	Options     Options
	Open        func(*store.Store) (Importer, error)
}

// Sync returns no summary or error when a scheduled or all-sources run
// skips a retired source. An explicit selection must report the retirement.
func (s Source) Sync(ctx context.Context, st *store.Store, explicit bool, started func() error) (*Summary, error) {
	id := s.Options.Identifier
	name := s.Type
	if name == "bland" {
		name += " call"
	}
	registered, err := st.GetSourceByTypeAndIdentifier(ctx, s.Type, id)
	if errors.Is(err, store.ErrSourceNotFound) {
		return nil, fmt.Errorf("%s source %q is not registered; run msgvault add-%s %s first", name, id, s.Type, id)
	}
	if err != nil {
		return nil, err
	}
	if registered.MergedIntoSourceID != 0 {
		if explicit {
			return nil, fmt.Errorf("%s source %q is retired: %w", name, id, store.ErrSourceRetired)
		}
		return nil, nil //nolint:nilnil // A skipped source has no sync summary.
	}
	if s.Options.AttachmentsDir == "" {
		return nil, errors.New("configuration is unavailable")
	}
	importer, err := s.Open(st)
	if err != nil {
		return nil, err
	}
	if started != nil {
		if err := started(); err != nil {
			return nil, err
		}
	}
	return importer.Import(ctx, s.Options)
}
