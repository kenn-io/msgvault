package cmd

import (
	"context"

	"go.kenn.io/msgvault/internal/store"
)

func (a *storeAPIAdapter) LinkBeeperGhostParticipantsContext(ctx context.Context, options store.BeeperGhostLinkOptions) (*store.BeeperGhostLinkResult, error) {
	return a.store.LinkBeeperGhostParticipantsContext(ctx, options)
}
