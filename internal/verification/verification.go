// Package verification classifies verification content at read time.
package verification

import (
	"html"
	"maps"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"go.kenn.io/msgvault/internal/mime"
)

const Masked = "[verification content masked]"
const MaxFieldBytes = 1024 * 1024

const localizedCodeCues = `bestätigungscode|sicherheitscode|code de vérification|code de sécurité|código de verificación|código de seguridad|codice di verifica|код подтверждения|код безопасности|验证码|驗證碼|認証コード|인증 코드`

// Alternatives share leading literals; regexp scans every first literal at each byte.
const englishCodeCues = `\b(?:(c(?:ode|onfirmation pin)|p(?:asscode|in is)|o(?:tp|ne[- ]time (?:password|pin))|2fa|temporary password|verification (?:password|number|pin)|(?:security|login|sign[ -]in|authentication) (?:password|pin)|your pin)\b|pin:)`
const englishQualifiedCodeCues = `\b(?:(?:verification|security|login|sign[ -]in|confirmation|authentication|one[- ]time) (?:code|pin|password|number)|steam guard code|temporary password|passcode|otp|2fa)\b`

type Content struct {
	Subject, Snippet, Title, Text, HTML string
	Filenames                           []string
	// Files and HTMLFiles hold the text of attached files.
	Files, HTMLFiles []string
}

var (
	codeCue                 = regexp.MustCompile(`(?i)` + localizedCodeCues + `|` + englishCodeCues)
	englishCodeCue          = regexp.MustCompile(`(?i)` + englishCodeCues)
	linkCue                 = regexp.MustCompile(`(?i)\b(sign[ -]in|log in|login link|magic link|reset (your )?password|password reset|verif(y|ication)( your email| link)|confirm (your )?(email|account|subscription)|activate your account)\b`)
	qualifiedCodeCue        = regexp.MustCompile(`(?i)` + localizedCodeCues + `|` + englishQualifiedCodeCues)
	englishQualifiedCodeCue = regexp.MustCompile(`(?i)` + englishQualifiedCodeCues)
	credentialCodeCue       = regexp.MustCompile(`(?i)\b(?:(?:verification|security|login|sign[ -]in|authentication|one[- ]time) (?:code|pin|password)|steam guard code|temporary password|otp|passcode|2fa)\b`)
	ordinaryCodePrefix      = regexp.MustCompile(`(?i)\b(?:promo|coupon|discount|voucher|referral|gift|zip|postal|area|tracking|order|invoice|product|project)\s+$`)

	compactCode = strings.NewReplacer("-", "", " ", "", "\u00a0", "", "\u202f", "", "\u2009", "", "\n", "")
	codeToken   = regexp.MustCompile(`[0-9]+(?:[ \x{00a0}\x{202f}\x{2009}][0-9]+)+|[0-9](?:\n+[0-9]){3,}|[A-Za-z]*[0-9][A-Za-z0-9]*(?:-[A-Za-z0-9]+)*|[A-Z0-9]+(?:-[A-Z0-9]+)*`)
	codeGap     = regexp.MustCompile(`(?i)^[\s\x{00a0}]*(?:(?:is|est|ist|es|è|lautet|war|was|:|：|は|是|为|-|your|the|verification|security|to verify|this|below|[#*_\x60"'“”‘’\[\](){}<>])[\s\x{00a0}]*)*$`)
	introGap    = regexp.MustCompile(`(?i)^[\s\x{00a0}]*(?:\([^()\n]{0,30}\)[\s\x{00a0}]*)?(?:\pL[\pL0-9_'’-]*[\s\x{00a0}]*(?:\([^()\n]{0,30}\)[\s\x{00a0}]*)?){0,8}(?:is[\s\x{00a0}]*:?|:|=)[\s\x{00a0}]*$`)
	reverseGap  = regexp.MustCompile(`(?i)^\s+(?:is|as) (?:your |the )?(?:[a-z]+(?:-[a-z]+)* ){0,3}$`)
	signInAfter = regexp.MustCompile(`(?i)^\s+(?:to (?:sign[ -]in|log in|verify your (?:account|identity|email|login))|(?:on the [a-z]+ app )?to confirm it's you)\b`)
	useBefore   = regexp.MustCompile(`(?i)\b(?:use|enter|type)\s+$`)
	link        = regexp.MustCompile(`(?i)https?://[^\s<>"']+`)
	textAngle   = regexp.MustCompile(`<([^a-zA-Z/!?])`)
)

// FieldChecker holds compact verification findings extracted from a complete
// message so callers can mask individual fields without retaining message
// bodies.
type FieldChecker struct {
	failClosed            bool
	codes                 map[string]bool
	trailingCue           bool
	trailingCredentialCue bool
	linkContext           bool
}

// Is fails closed for oversized fields. Cue distance is at most 60 runes.
// A bounded window includes each complete cue, independently of cue count.
func Is(c Content) bool {
	matched, _ := scanContent(c, true)
	return matched
}

// Analyze extracts verification codes and cues from complete message content c.
func Analyze(c Content) FieldChecker {
	_, checker := scanContent(c, false)
	return checker
}

// Merge combines two checkers so a field is withheld if either checker withholds it.
func (f FieldChecker) Merge(other FieldChecker) FieldChecker {
	out := FieldChecker{
		failClosed:            f.failClosed || other.failClosed,
		trailingCue:           f.trailingCue || other.trailingCue,
		trailingCredentialCue: f.trailingCredentialCue || other.trailingCredentialCue,
		linkContext:           f.linkContext || other.linkContext,
	}
	if len(f.codes) > 0 || len(other.codes) > 0 {
		out.codes = make(map[string]bool, len(f.codes)+len(other.codes))
		maps.Copy(out.codes, f.codes)
		maps.Copy(out.codes, other.codes)
	}
	return out
}

// Withholds reports whether target contains verification content on its own or
// carries a verification code or credential link identified in the analyzed
// message context.
func (f FieldChecker) Withholds(target string) bool {
	if target == "" {
		return false
	}
	if f.failClosed || Is(Content{Subject: target}) {
		return true
	}
	if len(f.codes) == 0 && !f.trailingCue && !f.trailingCredentialCue && !f.linkContext {
		return false
	}
	normalized := normalizeField(target)
	if len(f.codes) > 0 || f.trailingCue || f.trailingCredentialCue {
		for offset := 0; offset < len(normalized); {
			loc := codeToken.FindStringIndex(normalized[offset:])
			if loc == nil {
				break
			}
			start, end := offset+loc[0], offset+loc[1]
			offset = end
			if start > 0 && asciiAlnum(normalized[start-1]) || end < len(normalized) && asciiAlnum(normalized[end]) {
				continue
			}
			raw := normalized[start:end]
			value, digits, ok := candidateCodeToken(raw)
			if !ok {
				continue
			}
			if f.codes[strings.ToLower(value)] {
				return true
			}
			if len(value) != 4 || value < "1900" || value > "2099" {
				grouped := isGroupedUpperCode(raw)
				if f.trailingCue && (digits == len(value) || grouped || len(value) >= 6 && digits >= 3) {
					return true
				}
				if f.trailingCredentialCue && (digits > 0 || grouped) {
					return true
				}
			}
		}
	}
	if f.linkContext {
		unescaped := html.UnescapeString(normalized)
		for _, loc := range link.FindAllStringIndex(unescaped, -1) {
			if credentialLink(strings.TrimRight(unescaped[loc[0]:loc[1]], ").,;:!?]}”’"), true) {
				return true
			}
		}
	}
	return false
}

func normalizeField(field string) string {
	return strings.Map(func(r rune) rune {
		switch r {
		case '\u200b', '\u200c', '\u200d', '\u2060', '\ufeff', '\u00ad':
			return -1
		}
		if r >= '０' && r <= '９' {
			return '0' + r - '０'
		}
		return r
	}, strings.ReplaceAll(field, "\r\n", "\n"))
}

func candidateCodeToken(raw string) (string, int, bool) {
	value := compactCode.Replace(raw)
	digits := 0
	for _, r := range value {
		if r >= '0' && r <= '9' {
			digits++
		}
	}
	if len(value) < 4 || len(value) > 10 || digits == 0 && (len(value) < 6 || value == "INVALID" || value == "DISABLED") || (digits != len(value) && len(value) < 5) {
		return "", 0, false
	}
	return value, digits, true
}

// isGroupedUpperCode reports whether raw consists of 2+ equal-length hyphenated
// groups of 2-4 uppercase ASCII letters or digits, such as "DWM-PTX" or "K7M2-9QXA".
func isGroupedUpperCode(raw string) bool {
	if !strings.ContainsRune(raw, '-') {
		return false
	}
	parts := strings.Split(raw, "-")
	if len(parts) < 2 {
		return false
	}
	groupLen := len(parts[0])
	if groupLen < 2 || groupLen > 4 {
		return false
	}
	total := 0
	for _, part := range parts {
		if len(part) != groupLen {
			return false
		}
		for i := range len(part) {
			b := part[i]
			if (b < 'A' || b > 'Z') && (b < '0' || b > '9') {
				return false
			}
		}
		total += len(part)
	}
	return total >= 6 && total <= 10
}

func scanContent(c Content, stopOnFirst bool) (bool, FieldChecker) {
	fields := []string{c.Subject, c.Snippet, c.Text, c.HTML, c.Title}
	fields = append(fields, c.Filenames...)
	fields = append(fields, c.Files...)
	fields = append(fields, c.HTMLFiles...)
	for _, field := range fields {
		if len(field) >= MaxFieldBytes {
			return true, FieldChecker{failClosed: true}
		}
	}
	// Keep block separators so a code cannot merge with a neighboring number.
	// Single-digit cells remain recognizable through codeToken's whitespace run.
	for i := range fields {
		if i == 3 || i >= len(fields)-len(c.HTMLFiles) {
			fields[i] = mime.StripHTML(textAngle.ReplaceAllString(fields[i], "&lt;$1")) // browsers render these as text
		}
	}
	for i, field := range fields {
		fields[i] = normalizeField(field)
	}
	cueFields := make([]bool, len(fields))
	credentialCueFields := make([]bool, len(fields))
	codeFields := make([]bool, len(fields))
	useFields := make([]bool, len(fields))
	localizedFields := make([]bool, len(fields))
	cueCount := 0
	credentialCueCount := 0
	linkContext := false
	for i, field := range fields {
		// Match regexp's Unicode simple folding, including the long s.
		// These literal checks only rule out scans; regexps still decide matches.
		lower := strings.Map(func(r rune) rune {
			if r == 'ſ' {
				return 's'
			}
			return unicode.ToLower(r)
		}, field)
		localizedFields[i] = containsAny(lower, strings.Split(localizedCodeCues, "|")...)
		codeFields[i] = containsAny(lower, "code", "password", "number", "pin", "otp", "2fa") || localizedFields[i]
		useFields[i] = containsAny(lower, "use", "enter", "type")
		qualified := englishQualifiedCodeCue
		if localizedFields[i] {
			qualified = qualifiedCodeCue
		}
		qualifiedPossible := localizedFields[i] || containsAny(lower, "verification", "security", "login", "sign", "confirmation", "authentication", "one", "steam guard", "temporary", "passcode", "otp", "2fa")
		cueFields[i] = qualifiedPossible && trailingCue(field, qualified.FindAllStringIndex(field, -1))
		if cueFields[i] {
			cueCount++
		}
		credentialCueFields[i] = qualifiedPossible && trailingCue(field, credentialCodeCue.FindAllStringIndex(field, -1))
		if credentialCueFields[i] {
			credentialCueCount++
		}
		linkContext = linkContext || containsAny(lower, "sign", "log", "magic", "reset", "password", "verif", "confirm", "activate") && linkCue.MatchString(field)
	}
	checker := FieldChecker{trailingCue: cueCount > 0, trailingCredentialCue: credentialCueCount > 0, linkContext: linkContext}
	matched := false
	for i, field := range fields {
		separateCue := cueCount > 1 || cueCount == 1 && !cueFields[i]
		separateCredentialCue := credentialCueCount > 1 || credentialCueCount == 1 && !credentialCueFields[i]
		if !separateCue && !codeFields[i] && !useFields[i] {
			continue
		}
		cue := englishCodeCue
		if localizedFields[i] {
			cue = codeCue
		}
		var cueMatches, credentialMatches [][]int
		if codeFields[i] {
			cueMatches = cue.FindAllStringIndex(field, -1)
		}
		credentialsScanned := false
		for offset := 0; offset < len(field); {
			if !separateCue && !useFields[i] && (len(cueMatches) == 0 || offset > cueMatches[len(cueMatches)-1][1]+120*utf8.UTFMax) {
				break
			}
			loc := codeToken.FindStringIndex(field[offset:])
			if loc == nil {
				break
			}
			start, end := offset+loc[0], offset+loc[1]
			offset = end
			if start > 0 && asciiAlnum(field[start-1]) || end < len(field) && asciiAlnum(field[end]) {
				continue
			}
			// A 120-rune window spans at most 120 * UTFMax bytes per side.
			// Skip distant candidates before walking their rune boundaries.
			if !separateCue && !useFields[i] {
				first := sort.Search(len(cueMatches), func(i int) bool { return cueMatches[i][0] >= start-120*utf8.UTFMax })
				if first == len(cueMatches) || cueMatches[first][0] > end+120*utf8.UTFMax {
					continue
				}
			}
			raw := field[start:end]
			value, digits, ok := candidateCodeToken(raw)
			if !ok {
				continue
			}
			if digits != len(value) && !credentialsScanned {
				credentialMatches = credentialCodeCue.FindAllStringIndex(field, -1)
				credentialsScanned = true
			}
			left, right := start, end
			for n := 0; n < 120 && left > 0; n++ {
				_, n := utf8.DecodeLastRuneInString(field[:left])
				left -= n
			}
			for n := 0; n < 120 && right < len(field); n++ {
				_, n := utf8.DecodeRuneInString(field[right:])
				right += n
			}
			tokenMatched := false
			grouped := digits != len(value) && isGroupedUpperCode(raw)
			if len(value) == 4 && value >= "1900" && value <= "2099" {
				tokenMatched = codeFields[i] && nearCue(field, left, start, true, cueMatches)
			} else if useFields[i] && useBefore.MatchString(field[left:start]) && signInAfter.MatchString(field[end:right]) {
				tokenMatched = true
			} else if digits != len(value) && (nearCue(field, left, start, true, credentialMatches) || nearCue(field, end, right, false, credentialMatches) || (digits > 0 || grouped) && separateCredentialCue) {
				tokenMatched = true
			} else if (digits == len(value) || grouped || len(value) >= 6 && digits >= 3) && (separateCue || codeFields[i] && (nearCue(field, left, start, true, cueMatches) || nearCue(field, end, right, false, cueMatches))) {
				tokenMatched = true
			}
			if tokenMatched {
				matched = true
				if stopOnFirst {
					return true, checker
				}
				if checker.codes == nil {
					checker.codes = map[string]bool{}
				}
				checker.codes[strings.ToLower(value)] = true
			}
		}
	}
	if !stopOnFirst {
		return matched, checker
	}
	// Raw HTML retains href targets; unescaping exposes query separators.
	fields = append(fields, c.HTML)
	fields = append(fields, c.HTMLFiles...)
	for _, field := range fields {
		field = html.UnescapeString(field)
		for _, loc := range link.FindAllStringIndex(field, -1) {
			if credentialLink(strings.TrimRight(field[loc[0]:loc[1]], ").,;:!?]}”’"), linkContext) {
				return true, checker
			}
		}
	}
	return false, checker
}

func containsAny(s string, words ...string) bool {
	for _, word := range words {
		if strings.Contains(s, word) {
			return true
		}
	}
	return false
}

func nearCue(field string, left, right int, before bool, matches [][]int) bool {
	first := sort.Search(len(matches), func(i int) bool { return matches[i][0] >= left })
	for _, loc := range matches[first:] {
		if loc[0] >= right {
			break
		}
		if loc[1] > right {
			continue
		}
		if strings.EqualFold(field[loc[0]:loc[1]], "code") && ordinaryCodePrefix.MatchString(field[left:loc[0]]) {
			continue
		}
		gap, breaks := field[left:loc[0]], 0
		if before {
			gap = strings.Replace(field[loc[1]:right], ".\n", "\n", 1) // the cue line may end a sentence
			if gap == ". " {
				tail, _, _ := strings.Cut(field[right+codeToken.FindStringIndex(field[right:])[1]:], "\n")
				if strings.TrimRight(tail, ".,;:!?)]}>\"'”’") == "" {
					gap = " "
				}
			}
			breaks = 60
		}
		if utf8.RuneCountInString(gap) <= 60 && strings.Count(gap, "\n") <= breaks && !strings.ContainsAny(gap, ".!?") && (codeGap.MatchString(gap) || before && introGap.MatchString(gap) || !before && reverseGap.MatchString(gap)) {
			return true
		}
	}
	return false
}

// Only qualified cues can describe a code in a separate field.
func trailingCue(field string, matches [][]int) bool {
	for _, loc := range matches {
		if codeGap.MatchString(field[loc[1]:]) {
			return true
		}
	}
	return false
}

func asciiAlnum(b byte) bool {
	return b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
}

func tokenValue(value string) bool {
	letters, digits := 0, 0
	for _, r := range value {
		switch {
		case r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z':
			letters++
		case r >= '0' && r <= '9':
			digits++
		case r == '-' || r == '_' || r == '.':
		default:
			return false
		}
	}
	return len(value) >= 16 && letters > 0 && digits > 0 ||
		len(value) >= 32 && letters == len(value)
}

func credentialLink(raw string, cue bool) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	excluded := false
	for _, word := range []string{"unsubscribe", "preferences"} {
		excluded = excluded || strings.Contains(strings.ToLower(u.Path), word)
	}
	hasToken, credentialKey := false, false
	values := u.Query()
	if fragment, err := url.ParseQuery(u.Fragment); err == nil {
		for key, vals := range fragment {
			values[key] = append(values[key], vals...)
		}
	}
	for key, vals := range values {
		key = strings.ToLower(key)
		for _, value := range vals {
			switch {
			case strings.Contains(key, "token"), key == "otp", key == "code", key == "oobcode", key == "magic", key == "reset", key == "verify":
				credentialKey = true
				hasToken = hasToken || tokenValue(strings.NewReplacer("/", "", "+", "", "=", "").Replace(value))
			}
			// Fragment values can include an escaped prefix before the token.
			for _, part := range strings.FieldsFunc(value, func(r rune) bool { return r == '&' || r == '=' || r == '/' || r == '+' }) {
				if tokenValue(part) {
					hasToken = true
				}
			}
		}
	}
	for part := range strings.SplitSeq(u.Path, "/") {
		hasToken = hasToken || tokenValue(part)
	}
	hasToken = hasToken || tokenValue(u.Fragment)
	return hasToken && (cue || credentialKey) && !excluded
}
