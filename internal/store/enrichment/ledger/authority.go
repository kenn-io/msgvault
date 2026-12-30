package ledger

import (
	"context"

	"go.kenn.io/msgvault/internal/store/dbcore"
)

// LockAuthority serializes every operation that can
// create, consume, or remove enrichment authority. Callers take this global
// gate before any person, work, attempt, or suppression-key lock so an
// authority removal commits before a later dispatch can consume stale state.
func LockAuthority(
	ctx context.Context, tx dbcore.BoundTx,
) error {
	return tx.LockProfileIdentityKey(ctx, "person-enrichment-authority-mutation", "global")
}
