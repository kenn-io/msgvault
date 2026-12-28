package beeper

// The re-anchor tests live in package beeper_test, which the package size limit
// counts on its own. These names give them the helpers they share with the
// tests in this package.

import "context"

const SourceTypeBeeper = sourceTypeBeeper

var (
	E2eChat             = e2eChat
	FormatWatermark     = formatWatermark
	NewTestImporter     = newTestImporter
	ReassignFirstAnchor = reassignFirstAnchor
)

func (imp *Importer) LoadResumeState(ctx context.Context, sourceID int64, full bool) (*SyncState, error) {
	return imp.loadResumeState(ctx, sourceID, full)
}
