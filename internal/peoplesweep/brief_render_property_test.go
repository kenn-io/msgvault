//go:build (linux && !android && (amd64 || arm64)) || (darwin && !ios && arm64) || (windows && (amd64 || arm64))

package peoplesweep

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"hegel.dev/go/hegel"
)

func TestBriefCitationMappingSurvivesArbitraryPointerLoss(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		count := hegel.Draw(ht, hegel.Integers(1, 8))
		output := BriefOutput{}
		pointers := make(map[string]int)
		for i := range count {
			id := fmt.Sprintf("evidence:%d", i)
			output.Highlights = append(output.Highlights, BriefHighlight{EvidenceIDs: []string{id}})
			if hegel.Draw(ht, hegel.Booleans()) {
				pointers[id] = len(pointers)
			}
		}
		citations := BriefCitationOrdinalsByID(output, pointers)
		for i, highlight := range output.Highlights {
			ordinals := citations[BriefSentenceKey{Kind: BriefSentenceHighlight, Index: i}]
			if ordinal, ok := pointers[highlight.EvidenceIDs[0]]; ok {
				assert.Equal(ht, []int{ordinal}, ordinals)
			} else {
				assert.Empty(ht, ordinals)
			}
		}
	})
}
