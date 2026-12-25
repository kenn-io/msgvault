package sqldialect

import (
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
	"golang.org/x/text/width"
)

// FoldPostgreSQL follows textmatch.Fold with built-in functions. A parameter
// appears once in the result; a column picks the cheapest form that folds it.
func FoldPostgreSQL(expr string) string {
	rules := pgFoldRules()
	param := expr == "?" || strings.HasPrefix(expr, "$")
	decomposed := "lower(" + pgCapitalsLowered("normalize("+expr+", NFD)", param) + ")"
	stripped := rules.stripMarks(decomposed)
	// mapped translates the letters in from, and expands the longer ones.
	mapped := func(from, to string) string {
		out := "translate(" + stripped + ", '" + from + "', '" + to + "')"
		for _, e := range rules.expansions {
			out = "replace(" + out + ", '" + e[0] + "', '" + e[1] + "')"
		}
		return "normalize(" + out + ", NFC)"
	}
	full := mapped(rules.from+rules.wideFrom+rules.rareFrom, rules.to+rules.wideTo+rules.rareTo)
	if param {
		return full
	}
	// translate() scans its whole list for every character, so the full-width
	// letters and the rare ones, which are most of the list, are in it only for
	// values that hold one.
	return "CASE WHEN octet_length(" + expr + ") = char_length(" + expr + ") OR " +
		expr + " !~ '" + rules.needsFold + "' THEN LOWER(" + pgCapitalsLowered(expr, false) + ")" +
		" WHEN " + expr + " !~ '" + rules.needsMapping + "' THEN normalize(" + stripped + ", NFC)" +
		" WHEN " + expr + " !~ '" + rules.needsWideOrRare + "' THEN " + mapped(rules.from, rules.to) +
		" WHEN " + expr + " !~ '" + rules.needsRare + "' THEN " + mapped(rules.from+rules.wideFrom, rules.to+rules.wideTo) +
		" ELSE " + full + " END"
}

// pgCapitals lists the letters lowercased ahead of lower(): I, which Turkish and
// Azeri databases turn into a dotless ı, then every non-ASCII capital, which C
// and POSIX databases leave alone.
var pgCapitals = sync.OnceValue(func() (c struct{ class, from, to string }) {
	from, to := []rune("I"), []rune("i")
	for r := rune(utf8.RuneSelf); r <= unicode.MaxRune; r++ {
		if lowered := unicode.ToLower(r); lowered != r {
			from, to = append(from, r), append(to, lowered)
		}
	}
	c.class, c.from, c.to = pgClass(slices.Clone(from)), string(from), string(to)
	return c
})

// pgCapitalsLowered lowercases in expr what lower() may get wrong. The test of
// lower() is constant, so PostgreSQL settles it while planning and most
// databases translate I alone. The others pay for the whole list once for a
// parameter. A column is first narrowed to the capitals each value holds, since
// translate() scans its whole list for every character.
func pgCapitalsLowered(expr string, param bool) string {
	const lowers = "lower('Ø') = 'ø'"
	c := pgCapitals()
	if param {
		return "translate(" + expr + ", CASE WHEN " + lowers + " THEN 'I' ELSE '" + c.from +
			"' END, CASE WHEN " + lowers + " THEN 'i' ELSE '" + c.to + "' END)"
	}
	held := "regexp_replace(" + expr + ", '[^" + c.class[1:] + "+', '', 'g')"
	return "CASE WHEN " + lowers + " THEN translate(" + expr + ", 'I', 'i') ELSE translate(" + expr +
		", " + held + ", translate(" + held + ", '" + c.from + "', '" + c.to + "')) END"
}

type pgRules struct {
	needsFold        string      // values LOWER alone doesn't fold
	needsMapping     string      // values removing marks doesn't fold
	needsWideOrRare  string      // values that need wideFrom or rareFrom
	needsRare        string      // values that need rareFrom
	letters          string      // Latin and Greek letters, which lose their marks
	marks            string      // every nonspacing mark
	from, to         string      // common letters that fold to one letter
	wideFrom, wideTo string      // full-width letters and digits
	rareFrom, rareTo string      // newer and other scripts' letters
	expansions       [][2]string // letters that fold to several
}

// stripMarks removes the marks textmatch.Fold removes from a lowercased,
// decomposed value: all of them after Latin and Greek letters, and the
// diaeresis of ё.
func (r pgRules) stripMarks(expr string) string {
	expr = "regexp_replace(" + expr + ", '(" + r.letters + ")" + r.marks + "+', '\\1', 'g')"
	// Reversed, a lookahead finds every diaeresis of an е, however many marks
	// sit between them.
	// \x3F is the lookahead's question mark, which would otherwise read as a
	// placeholder.
	return "reverse(regexp_replace(reverse(" + expr + "), E'\\\\u0308(\\x3F=" + r.marks + "*е)', '', 'g'))"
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
	var needsFold, letters, marks []rune
	mapped := map[rune]string{}
	for r := rune(1); r <= unicode.MaxRune; r++ {
		// Characters with no name (unassigned or private) and Han ideographs have
		// no case, accents or other forms.
		if !unicode.In(r, unicode.L, unicode.M, unicode.N, unicode.P, unicode.S, unicode.Z) ||
			unicode.Is(unicode.Unified_Ideograph, r) {
			continue
		}
		s := string(r)
		folded, lowered := textmatch.Fold(s), lower.String(s)
		if unicode.Is(unicode.Mn, r) {
			marks = append(marks, r)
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
			if folded != form {
				letter, _ := utf8.DecodeRuneInString(form)
				mapped[letter] = folded
			}
		}
		if textmatch.Fold(s+probe) == folded {
			// Capitals don't survive lower(), and listing them keeps the ranges
			// long.
			letter, _ := utf8.DecodeRuneInString(lowered)
			letters = append(letters, r, letter)
		}
	}

	var rules pgRules
	var from, to, wideFrom, wideTo, rareFrom, rareTo strings.Builder
	wide, rare := map[rune]bool{}, map[rune]bool{}
	for _, letter := range slices.Sorted(maps.Keys(mapped)) {
		folded := mapped[letter]
		switch {
		case utf8.RuneCountInString(folded) > 1:
			rules.expansions = append(rules.expansions, [2]string{string(letter), folded})
		case unicode.Is(serverKnows, letter) && width.LookupRune(letter).Kind() == width.EastAsianFullwidth:
			wide[letter] = true
			wideFrom.WriteRune(letter)
			wideTo.WriteString(folded)
		case unicode.In(letter, unicode.Latin, unicode.Greek, unicode.Common, unicode.Inherited) &&
			unicode.Is(serverKnows, letter):
			from.WriteRune(letter)
			to.WriteString(folded)
		default:
			rare[letter] = true
			rareFrom.WriteRune(letter)
			rareTo.WriteString(folded)
		}
	}

	var needsMapping, needsWideOrRare, needsRare []rune
	isMapped := func(r rune) bool {
		_, ok := mapped[r]
		return ok
	}
	isWide := func(r rune) bool { return wide[r] }
	isRare := func(r rune) bool { return rare[r] }
	for _, r := range needsFold {
		decomposed := norm.NFD.String(string(r))
		// The leading letter lowercases a capital sigma as the end of a word.
		lowered := lower.String("a" + decomposed)[1:]
		if strings.ContainsFunc(decomposed, isMapped) || strings.ContainsFunc(lowered, isMapped) {
			needsMapping = append(needsMapping, r)
		}
		needsRareList := strings.ContainsFunc(decomposed, isRare) || strings.ContainsFunc(lowered, isRare)
		if needsRareList {
			needsRare = append(needsRare, r)
		}
		if needsRareList || strings.ContainsFunc(decomposed, isWide) || strings.ContainsFunc(lowered, isWide) {
			needsWideOrRare = append(needsWideOrRare, r)
		}
	}

	rules.needsFold, rules.needsMapping = pgClass(needsFold), pgClass(needsMapping)
	rules.needsWideOrRare, rules.needsRare = pgClass(needsWideOrRare), pgClass(needsRare)
	rules.letters, rules.marks = pgClass(letters), pgClass(marks)
	rules.from, rules.to = from.String(), to.String()
	rules.wideFrom, rules.wideTo = wideFrom.String(), wideTo.String()
	rules.rareFrom, rules.rareTo = rareFrom.String(), rareTo.String()
	return rules
})

// pgClass writes a bracket expression matching any of runes, none of which is
// ASCII punctuation.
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
		class.WriteRune(runes[i])
		if end > i {
			if end > i+1 {
				class.WriteByte('-')
			}
			class.WriteRune(runes[end])
		}
		i = end + 1
	}
	class.WriteByte(']')
	return class.String()
}
