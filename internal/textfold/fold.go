// Package textfold folds metadata text for case-, accent-, and apostrophe-insensitive matching.
package textfold

import (
	"strings"

	"go.kenn.io/kit/search/textmatch"
)

const apostropheRunes = "\u2019\u2018\u02bc\uff07"

var apostropheReplacer = strings.NewReplacer(
	"\u2019", "'", // right single quotation mark (’)
	"\u2018", "'", // left single quotation mark (‘)
	"\u02bc", "'", // modifier letter apostrophe (ʼ)
	"\uff07", "'", // fullwidth apostrophe (＇)
)

// Fold normalizes s with textmatch.Fold and maps curly, modifier, and
// fullwidth apostrophes to ASCII '\” so metadata searches match either shape.
func Fold(s string) string {
	folded := textmatch.Fold(s)
	if !strings.ContainsAny(folded, apostropheRunes) {
		return folded
	}
	return apostropheReplacer.Replace(folded)
}
