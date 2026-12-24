package store

import (
	"context"
	"errors"
)

// BeeperGhostLinkOptions requires a reviewed snapshot for a new batch.
// Undo addresses a single existing batch, including for an undo preview.
type BeeperGhostLinkOptions struct {
	DryRun      bool   `json:"dry_run,omitzero"`
	Undo        bool   `json:"undo,omitzero"`
	BatchID     int64  `json:"batch_id,omitzero"`
	ReviewToken string `json:"review_token,omitzero"`
}

var (
	ErrBeeperLinkOptions   = errors.New("use dry_run to preview, review_token to apply, or undo with a positive batch_id")
	ErrBeeperBatchNotFound = errors.New("beeper link batch not found")
)

func (o BeeperGhostLinkOptions) Validate() error {
	if o.Undo {
		if o.BatchID <= 0 || o.ReviewToken != "" {
			return ErrBeeperLinkOptions
		}
	} else if o.BatchID != 0 || o.DryRun == (o.ReviewToken != "") {
		return ErrBeeperLinkOptions
	}
	return nil
}

type BeeperGhostLinkResult struct {
	IdentityRevision int64                `json:"identity_revision,omitzero"`
	CacheState       string               `json:"cache_state,omitzero" enum:"ready,stale"`
	BatchID          int64                `json:"batch_id"`
	ReviewToken      string               `json:"review_token,omitzero"`
	Clusters         []BeeperGhostCluster `json:"clusters"`
	Skipped          []BeeperGhostSkip    `json:"skipped"`
	Links            int                  `json:"links"`
	Memberships      int                  `json:"memberships"`
	Kept             int                  `json:"kept"`
}

type BeeperGhostCluster struct {
	Network      string                   `json:"network"`
	Conflict     string                   `json:"conflict,omitzero"`
	Participants []BeeperGhostParticipant `json:"participants"`
}

type BeeperGhostParticipant struct {
	ParticipantID int64   `json:"participant_id"`
	Name          string  `json:"name,omitzero"`
	SourceIDs     []int64 `json:"source_ids"`
	PersonID      int64   `json:"person_id"`
	MessagesSent  int64   `json:"messages_sent"`
	ComponentID   int64   `json:"component_id"`
}

type BeeperGhostSkip struct {
	Network string `json:"network,omitzero"`
	Reason  string `json:"reason"`
	Count   int    `json:"count"`
}

// LinkBeeperGhostParticipantsContext never publishes a shared provider
// observation. Only this reviewed batch may use the cross-account evidence.
func (s *Store) LinkBeeperGhostParticipantsContext(ctx context.Context, options BeeperGhostLinkOptions) (*BeeperGhostLinkResult, error) {
	if err := options.Validate(); err != nil {
		return nil, err
	}
	run := s.withConversationPolicyIdentityTx
	if options.DryRun {
		run = s.withReadSnapshotContext
	}
	result := &BeeperGhostLinkResult{BatchID: options.BatchID, Clusters: []BeeperGhostCluster{}, Skipped: []BeeperGhostSkip{}}
	err := run(ctx, func(tx *loggedTx) error {
		if options.Undo {
			return s.undoBeeperGhostLinksTx(ctx, tx, result, options.DryRun)
		}
		plan, err := s.planBeeperGhostLinksTx(ctx, tx, result)
		if err != nil || options.DryRun {
			return err
		}
		if options.ReviewToken != result.ReviewToken {
			return ErrIdentityMatchReviewStale
		}
		if len(plan) == 0 {
			return nil
		}
		if err := s.applyBeeperGhostLinksTx(ctx, tx, result, plan); err != nil {
			return err
		}
		result.IdentityRevision, err = s.currentIdentityRevisionTxContext(ctx, tx)
		return err
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}
