// Package namematch verifies already-normalized names with bounded rune edits.
package namematch

import (
	"unicode"

	"go.kenn.io/kit/search/fuzzy"
)

// AtMostOne accepts equality or one insertion, deletion, substitution, or
// adjacent transposition. Normalization and minimum token length belong to
// the caller's matching policy.
func AtMostOne(left, right string) bool {
	return left == right || fuzzy.OneEdit(left, right, nil)
}

// AtMostOneWithoutNumberEdit additionally rejects edits that touch a Unicode
// number. Unchanged numbers remain valid, including in mixed name tokens.
func AtMostOneWithoutNumberEdit(left, right string) bool {
	return left == right || fuzzy.OneEdit(left, right, func(r rune) bool {
		return !unicode.IsNumber(r)
	})
}
