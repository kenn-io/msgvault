package sqldialect

import "strings"

// pgFoldFrom and pgFoldTo map lowercase decomposed letters that textmatch.Fold
// changes and that carry no mark to remove.
var pgFoldFrom, pgFoldTo = func() (string, string) {
	from, to := []rune("øđłſµςϕϰϐϑϖϱϵ"), []rune("odlsμσφκβθπρε")
	// Full-width digits and lowercase letters.
	for _, span := range [][2]rune{{'０', '９'}, {'ａ', 'ｚ'}} {
		for r := span[0]; r <= span[1]; r++ {
			from, to = append(from, r), append(to, r-0xfee0)
		}
	}
	return string(from), string(to)
}()

// pgNeedsFold matches a value that holds anything textmatch.Fold does more to
// than lowercase. It lists what doesn't: ASCII, common punctuation, Cyrillic
// but ё, CJK, and emoji.
const pgNeedsFold = `[^\u0001-\u007F\u00A0-\u00B4\u00B6-\u00BF\u0410-\u044F` +
	`\u200B-\u2027\u2030-\u205E\u20AC\u2122\u3000-\u3096\u30A0-\u30FF\u4E00-\u9FFF` +
	`\uAC00-\uD7A3\uFE0F\uFEFF\U0001F000-\U0001FAFF]`

// pgNeedsLetterList matches a value that holds a letter removing marks doesn't
// fold. translate() scans its list for every character, so other values skip it.
const pgNeedsLetterList = `[ØøĐđŁłǾǿΣςϕϰµſẛϐϑϖϱϵ０-９Ａ-Ｚａ-ｚﬀ-ﬆ]`

// FoldPostgreSQL follows textmatch.Fold with built-in functions. A parameter
// appears once in the result; a column picks the cheapest form that folds it.
func FoldPostgreSQL(expr string) string {
	decomposed := "lower(normalize(" + expr + ", NFD))"
	full := pgStripMarks("translate("+decomposed+", '"+pgFoldFrom+"', '"+pgFoldTo+"')",
		[2]string{"ﬀ", "ff"}, [2]string{"ﬁ", "fi"}, [2]string{"ﬂ", "fl"}, [2]string{"ﬃ", "ffi"},
		[2]string{"ﬄ", "ffl"}, [2]string{"ﬅ", "st"}, [2]string{"ﬆ", "st"})
	if expr == "?" || strings.HasPrefix(expr, "$") {
		return full
	}
	return "CASE WHEN octet_length(" + expr + ") = char_length(" + expr + ") OR " +
		expr + " !~ '" + pgNeedsFold + "' THEN LOWER(" + expr + ")" +
		" WHEN " + expr + " !~ '" + pgNeedsLetterList + "' THEN " + pgStripMarks(decomposed) +
		" ELSE " + full + " END"
}

// pgStripMarks finishes folding a lowercased, decomposed value.
func pgStripMarks(folded string, expansions ...[2]string) string {
	// Accents after Latin and Greek letters, then the diaeresis of ё.
	folded = "regexp_replace(" + folded + ", '([a-zß-ʯα-ω])[\u0300-\u036f]+', '\\1', 'g')"
	folded = "replace(" + folded + ", 'е\u0308', 'е')"
	folded = "replace(" + folded + ", 'ß', 'ss')"
	for _, expansion := range expansions {
		folded = "replace(" + folded + ", '" + expansion[0] + "', '" + expansion[1] + "')"
	}
	return "normalize(" + folded + ", NFC)"
}
