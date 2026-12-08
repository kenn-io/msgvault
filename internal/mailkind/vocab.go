package mailkind

import (
	"slices"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// vocabulary is the complete set of words allowed in outbound text.
var vocabulary = []string{
	"appointment", "bill", "billing", "booked", "booking", "cancelled", "confirmation",
	"delivered", "delivery", "due", "event", "flight", "hotel", "invoice", "lodging",
	"newsletter", "offer", "order", "paid", "payment", "purchase", "receipt", "refund",
	"renewal", "reservation", "sale", "shipment", "shipped", "shipping", "ships",
	"statement", "subscription", "survey", "ticket", "today", "tracking", "unsubscribe", "welcome",
}

// tokenize returns bounded vocabulary words and placeholders, plus whether a
// vocabulary word survived the bound. Nonletters separate words and are omitted.
func tokenize(value string, limit int) (string, bool) {
	value = strings.ToLower(norm.NFKC.String(strings.ToValidUTF8(value, "")))
	var out []string
	length := 0
	other, matched := false, false
	for _, word := range strings.FieldsFunc(value, func(r rune) bool { return !unicode.IsLetter(r) }) {
		allowed := slices.Contains(vocabulary, word)
		if !allowed {
			if other {
				continue
			}
			word = "[other]"
		}
		size := len(word)
		if len(out) > 0 {
			size++
		}
		if length+size > limit {
			break
		}
		out = append(out, word)
		length += size
		other = !allowed
		matched = matched || allowed
	}
	return strings.Join(out, " "), matched
}
