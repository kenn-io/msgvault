package sqldialect

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"go.kenn.io/kit/search/textmatch"
	"golang.org/x/text/cases"
	"golang.org/x/text/language"
	"golang.org/x/text/unicode/norm"
	"golang.org/x/text/unicode/rangetable"
)

// pgCollate keeps the database's locale from changing what lower() returns.
const pgCollate = ` COLLATE "und-x-icu"`

// FoldPostgreSQL follows textmatch.Fold with built-in functions. A parameter
// appears once in the result; a column picks the cheapest form that folds it.
func FoldPostgreSQL(expr string) string {
	rules := pgFoldRules()
	decomposed := "lower(normalize(" + expr + ", NFD)" + pgCollate + ")"
	stripped := rules.stripMarks(decomposed)
	full := stripped
	if rules.from != "" {
		full = "translate(" + full + ", '" + rules.from + "', '" + rules.to + "')"
	}
	for _, e := range rules.expansions {
		full = "replace(" + full + ", '" + e[0] + "', '" + e[1] + "')"
	}
	full = "normalize(" + full + ", NFC)"
	if expr == "?" || strings.HasPrefix(expr, "$") {
		return full
	}
	return "CASE WHEN octet_length(" + expr + ") = char_length(" + expr + ") OR " +
		expr + " !~ '" + rules.needsFold + "' THEN LOWER(" + expr + pgCollate + ")" +
		" WHEN " + expr + " !~ '" + rules.needsMapping + "' THEN normalize(" + stripped + ", NFC)" +
		" ELSE " + full + " END"
}

type pgRules struct {
	needsFold    string      // values LOWER alone doesn't fold
	needsMapping string      // values removing marks doesn't fold
	letters      string      // Latin and Greek letters, which lose their marks
	marks        string      // every nonspacing mark
	otherMarks   string      // every nonspacing mark but the diaeresis
	from, to     string      // letters that fold to one letter
	expansions   [][2]string // letters that fold to several
}

// stripMarks removes the marks textmatch.Fold removes from a lowercased,
// decomposed value: all of them after Latin and Greek letters, and the
// diaeresis of ё.
func (r pgRules) stripMarks(expr string) string {
	expr = "regexp_replace(" + expr + ", '(" + r.letters + ")" + r.marks + "+', '\\1', 'g')"
	return "regexp_replace(" + expr + ", 'е(" + r.otherMarks + "*)\\u0308+', 'е\\1', 'g')"
}

// pgFoldRules derives the SQL's letter lists by asking textmatch.Fold about
// every character.
var pgFoldRules = sync.OnceValue(func() pgRules {
	// A mark that composes with nothing, so Fold drops it only after a letter
	// that loses its marks.
	const probe = "\u034f"
	lower := cases.Lower(language.Und)
	// PostgreSQL 16 normalizes with Unicode 15, and a server may not lowercase a
	// letter newer than that, so those are listed in both cases.
	serverKnows := rangetable.Assigned("15.0.0")
	var needsFold, letters, marks, otherMarks []rune
	mapped := map[rune]string{}
	for r := rune(1); r <= unicode.MaxRune; r++ {
		if !utf8.ValidRune(r) {
			continue
		}
		s := string(r)
		folded, lowered := textmatch.Fold(s), lower.String(s)
		if unicode.Is(unicode.Mn, r) {
			marks = append(marks, r)
			if r != '\u0308' {
				otherMarks = append(otherMarks, r)
			}
		}
		// Besides characters Fold changes, alone or ending a word, LOWER can't
		// fold one that joins the character before it.
		newer := folded != s && !unicode.Is(serverKnows, r)
		if folded != lowered || newer || textmatch.Fold("a"+s) != lower.String("a"+s) ||
			unicode.Is(unicode.M, r) || !norm.NFC.PropertiesString(s).BoundaryBefore() {
			needsFold = append(needsFold, r)
		}
		if norm.NFD.String(s) != s {
			continue
		}
		forms := []string{lowered}
		if newer {
			forms = append(forms, s)
		}
		for _, form := range forms {
			letter, _ := utf8.DecodeRuneInString(form)
			if folded != form {
				mapped[letter] = folded
			}
			if textmatch.Fold(s+probe) == folded {
				letters = append(letters, letter)
			}
		}
	}

	var needsMapping []rune
	isMapped := func(r rune) bool {
		_, ok := mapped[r]
		return ok
	}
	for _, r := range needsFold {
		decomposed := norm.NFD.String(string(r))
		// The leading letter lowercases a capital sigma as the end of a word.
		if strings.ContainsFunc(decomposed, isMapped) ||
			strings.ContainsFunc(lower.String("a" + decomposed)[1:], isMapped) {
			needsMapping = append(needsMapping, r)
		}
	}

	rules := pgRules{
		needsFold: pgClass(needsFold), needsMapping: pgClass(needsMapping),
		letters: pgClass(letters), marks: pgClass(marks), otherMarks: pgClass(otherMarks),
	}
	var from, to strings.Builder
	for _, letter := range slices.Sorted(maps.Keys(mapped)) {
		folded := mapped[letter]
		if utf8.RuneCountInString(folded) == 1 {
			from.WriteRune(letter)
			to.WriteString(folded)
		} else {
			rules.expansions = append(rules.expansions, [2]string{string(letter), folded})
		}
	}
	rules.from, rules.to = from.String(), to.String()
	return rules
})

// pgClass writes a bracket expression matching any of runes.
func pgClass(runes []rune) string {
	slices.Sort(runes)
	runes = slices.Compact(runes)
	var class strings.Builder
	class.WriteByte('[')
	for i := 0; i < len(runes); {
		end := i
		for end+1 < len(runes) && runes[end+1] == runes[end]+1 {
			end++
		}
		fmt.Fprintf(&class, `\U%08X`, runes[i])
		if end > i {
			fmt.Fprintf(&class, `-\U%08X`, runes[end])
		}
		i = end + 1
	}
	class.WriteByte(']')
	return class.String()
}
