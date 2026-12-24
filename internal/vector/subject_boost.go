package vector

import (
	"sort"
	"strings"

	"go.kenn.io/msgvault/internal/sqldialect"
)

// BoostSubjects rewards a whole word or phrase once per message, then
// restores the fused query's score and message ID ordering.
func BoostSubjects(hits []FusedHit, subjects map[int64]string, terms []string, boost float64) {
	var needles []string
	for _, term := range terms {
		if word := sqldialect.CanonicalFTSText(term); word != "" {
			needles = append(needles, " "+word+" ")
		}
	}
	for i, h := range hits {
		subject := " " + sqldialect.CanonicalFTSText(subjects[h.MessageID]) + " "
		for _, needle := range needles {
			if strings.Contains(subject, needle) {
				hits[i].RRFScore *= boost
				hits[i].SubjectBoosted = true
				break
			}
		}
	}
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].RRFScore != hits[j].RRFScore {
			return hits[i].RRFScore > hits[j].RRFScore
		}
		return hits[i].MessageID < hits[j].MessageID
	})
}
