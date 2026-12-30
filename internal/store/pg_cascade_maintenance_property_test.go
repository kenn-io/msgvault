//go:build (linux && !android && (amd64 || arm64)) || (darwin && !ios && arm64) || (windows && (amd64 || arm64))

package store

import (
	"fmt"
	"math"
	"testing"

	"hegel.dev/go/hegel"
)

func TestRecordingBatchDrainsBeforeMaintenanceProperty(t *testing.T) {
	skipUnlessPostgresInternal(t)
	st := newPGStoreInternal(t)
	pauseRecordingInserts(t, st)
	sources := 0
	hegel.Test(t, func(ht *hegel.T) {
		count := hegel.Draw(ht, hegel.Integers(1, 8))
		salt := hegel.Draw(ht, hegel.Integers[uint64](0, math.MaxUint64))
		refs := make([]RecordingReferenceInput, count)
		for i := range refs {
			refs[i] = RecordingReferenceInput{
				RouteKey:  fmt.Sprintf("route-%x-%d", salt, i),
				RefSHA256: fmt.Sprintf("hash-%x", salt), OccurrenceJSON: `{}`,
			}
		}
		sources++
		sourceID, messageID, _ := addCascadeMessage(ht, st, fmt.Sprintf("cascade-%d@example.test", sources))
		recordingBatchDrainsBeforeMaintenance(ht, st, sourceID, messageID, refs)
	})
}
