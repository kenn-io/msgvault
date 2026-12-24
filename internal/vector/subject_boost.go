package vector

import (
	"sort"
	"strings"

	"go.kenn.io/kit/search/lexical"

	"go.kenn.io/msgvault/internal/sqldialect"
	"go.kenn.io/msgvault/internal/textutil"
)

// BoostSubjects rewards a whole word or phrase once per message, then
// restores the fused query's score and message ID ordering.
func BoostSubjects(hits []FusedHit, subjects map[int64]string, terms []string, boost float64) {
	analyzer := lexical.CharacterPhrase()
	canonical := func(text string) string {
		indexed, err := analyzer.IndexText(textutil.FoldAccents(text))
		if err != nil {
			return ""
		}
		return sqldialect.CanonicalFTSText(indexed)
	}
	var needles []string
	for _, term := range terms {
		if word := canonical(term); word != "" {
			needles = append(needles, " "+word+" ")
		}
	}
	for i, h := range hits {
		subject := " " + canonical(subjects[h.MessageID]) + " "
		for _, needle := range needles {
			if strings.Contains(subject, needle) {
				hits[i].RRFScore *= boost
				hits[i].SubjectBoosted = true
				break
			}
		}
	}
	SortFusedHits(hits)
}

// SortFusedHits orders higher scores first and breaks ties by message ID.
func SortFusedHits(hits []FusedHit) {
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].RRFScore != hits[j].RRFScore {
			return hits[i].RRFScore > hits[j].RRFScore
		}
		return hits[i].MessageID < hits[j].MessageID
	})
}
