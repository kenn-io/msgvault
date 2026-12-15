package store

import "context"

// PreviewBeeperMergedCopiesPageForTest exercises the scan with small pages.
func (s *Store) PreviewBeeperMergedCopiesPageForTest(ctx context.Context, pageSize int) (BeeperMergedCopies, error) {
	var report BeeperMergedCopies
	err := s.withReadSnapshotContext(ctx, func(tx *loggedTx) error {
		var err error
		report, err = s.beeperMergedCopies(ctx, tx, pageSize)
		return err
	})
	return report, err
}
