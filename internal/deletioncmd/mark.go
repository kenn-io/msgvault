package deletioncmd

import (
	"context"
	"fmt"
	"io"

	"go.kenn.io/msgvault/internal/store"
)

// Mark changes all requested IDs together before reporting the result.
func Mark(ctx context.Context, st *store.Store, out io.Writer, ids []int64, undo bool) error {
	if err := st.SetMessagesDeletedFromSourceByID(ctx, ids, !undo); err != nil {
		return err
	}
	message := "Marked %d message(s) deleted at the source.\n"
	if undo {
		message = "Cleared the deleted mark on %d message(s).\n"
	}
	if _, err := fmt.Fprintf(out, message, len(ids)); err != nil {
		return fmt.Errorf("write output: %w", err)
	}
	return nil
}
