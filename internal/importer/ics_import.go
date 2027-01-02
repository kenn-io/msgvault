package importer

import (
	"context"
	"fmt"
	"log/slog"
	"os"

	"go.kenn.io/msgvault/internal/rederive"
	"go.kenn.io/msgvault/internal/store"
)

// ImportICS archives a local calendar export under a stable caller-chosen source.
func ImportICS(ctx context.Context, logger *slog.Logger, st *store.Store, path, identifier string) (*store.ICalendarImportSummary, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read ICS file: %w", err)
	}
	prepared, err := store.PrepareICalendar(raw)
	if err != nil {
		return nil, err
	}
	source, err := st.GetOrCreateSourceContext(ctx, "ics", identifier)
	if err != nil {
		return nil, fmt.Errorf("create ICS source: %w", err)
	}
	rederive.Heal(ctx, logger, st, source)
	summary, err := st.PersistICalendarContext(ctx, source.ID, prepared)
	if err != nil {
		return nil, err
	}
	st.AttachSavedContacts(ctx)
	return &summary, nil
}
