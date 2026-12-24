// Package readonly checks analytical SQL before it reaches the DuckDB session.
package readonly

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"unicode"

	"go.kenn.io/msgvault/internal/duckdbutil"
)

// ErrQueryNotReadOnly is returned by EnsureReadOnly when a raw SQL query is not
// a single read-only statement. The raw /api/v1/query endpoint is a
// trusted-user analytics interface, but it must not mutate the archive or the
// DuckDB session, so writes and multi-statement input are rejected before
// execution.
var ErrQueryNotReadOnly = errors.New("query not read-only")

// readOnlyCommands are the statement-leading keywords that only read data.
// DuckDB's `TABLE x` and `FROM x` shorthands and the describe/show/summarize
// family are all read-only. EXPLAIN and WITH are handled specially because the
// statement they wrap determines whether the whole statement mutates.
var readOnlyCommands = map[string]bool{
	"SELECT":    true,
	"WITH":      true,
	"FROM":      true,
	"VALUES":    true,
	"TABLE":     true,
	"DESCRIBE":  true,
	"DESC":      true,
	"SHOW":      true,
	"SUMMARIZE": true,
	"PIVOT":     true,
	"UNPIVOT":   true,
	"EXPLAIN":   true,
}

// commandKeywords is the set of statement-leading keywords we recognize while
// classifying a statement. It must include every mutating keyword so that, for
// example, DELETE in "DELETE FROM t" is matched before the FROM that follows
// it; otherwise a write could be misread as a read-only FROM query. Unknown
// leading keywords cause EnsureReadOnly to reject (fail closed).
var commandKeywords = mergeKeywordSets(readOnlyCommands, map[string]bool{
	"INSERT":     true,
	"UPDATE":     true,
	"DELETE":     true,
	"MERGE":      true,
	"UPSERT":     true,
	"CREATE":     true,
	"DROP":       true,
	"ALTER":      true,
	"TRUNCATE":   true,
	"ATTACH":     true,
	"DETACH":     true,
	"COPY":       true,
	"INSTALL":    true,
	"LOAD":       true,
	"FORCE":      true,
	"SET":        true,
	"RESET":      true,
	"PRAGMA":     true,
	"CALL":       true,
	"VACUUM":     true,
	"ANALYZE":    true,
	"CHECKPOINT": true,
	"EXPORT":     true,
	"IMPORT":     true,
	"USE":        true,
	"BEGIN":      true,
	"START":      true,
	"COMMIT":     true,
	"ROLLBACK":   true,
	"ABORT":      true,
	"PREPARE":    true,
	"EXECUTE":    true,
	"DEALLOCATE": true,
	"COMMENT":    true,
})

func mergeKeywordSets(sets ...map[string]bool) map[string]bool {
	merged := map[string]bool{}
	for _, set := range sets {
		for k := range set {
			merged[k] = true
		}
	}
	return merged
}

// EnsureReadOnly validates that sql contains exactly one statement and that the
// statement is read-only. It is comment- and string-literal-aware: comments are
// stripped, semicolons and keywords inside string literals or quoted
// identifiers are ignored, and the effective command of a WITH/EXPLAIN wrapper
// is classified by the statement it actually runs (so "WITH t AS (...) DELETE"
// is rejected). It fails closed: anything it cannot confidently classify as
// read-only is rejected.
//
// This is a fast check with clear messages. It cannot follow every detail of
// DuckDB's grammar, so CheckNative has the final say before a query runs.
func EnsureReadOnly(sqlText string) error {
	_, err := Statement(sqlText)
	return err
}

// Statement applies EnsureReadOnly and returns the statement without
// its comments, so DuckDB cannot read a comment differently than the check did.
func Statement(sqlText string) (string, error) {
	statements := splitStatements(sqlText)
	switch len(statements) {
	case 0:
		return "", fmt.Errorf("%w: no executable SQL statement found", ErrQueryNotReadOnly)
	case 1:
		// Single statement — the only accepted shape.
	default:
		return "", fmt.Errorf("%w: only a single statement is allowed, got %d", ErrQueryNotReadOnly, len(statements))
	}

	command, ok := effectiveCommand(statements[0])
	if !ok {
		return "", fmt.Errorf("%w: unable to classify statement; only read-only queries are allowed", ErrQueryNotReadOnly)
	}
	if !readOnlyCommands[command] {
		return "", rejectCommand(command)
	}
	return statements[0], nil
}

func rejectCommand(command string) error {
	return fmt.Errorf(
		"%w: %s statements are not allowed; use SELECT, WITH, FROM, VALUES, TABLE, DESCRIBE, SHOW, SUMMARIZE, PIVOT, or EXPLAIN",
		ErrQueryNotReadOnly, command)
}

// CheckNative requires DuckDB itself to read statement as exactly one
// read-only statement. Statement must come from Statement.
func CheckNative(conn *sql.Conn, statement string) error {
	kind, err := duckdbutil.ClassifyStatement(conn, statement)
	if errors.Is(err, duckdbutil.ErrNotSingleStatement) {
		return fmt.Errorf("%w: only a single statement is allowed", ErrQueryNotReadOnly)
	}
	if err != nil {
		return err
	}
	switch kind {
	case duckdbutil.StatementSelect:
		return nil
	case duckdbutil.StatementExplain:
		// Statement refuses every form of EXPLAIN that runs its statement.
		return nil
	case duckdbutil.StatementPivot:
		// DuckDB does not say what surrounds the PIVOT, so accept no writing
		// command anywhere at the top level.
		for _, token := range tokenizeWords(statement) {
			if token.depth == 0 && commandKeywords[token.word] && !readOnlyCommands[token.word] {
				return rejectCommand(token.word)
			}
		}
		return nil
	default:
		return fmt.Errorf("%w: DuckDB reads this as a statement that can change data", ErrQueryNotReadOnly)
	}
}

// splitStatements returns the non-empty, trimmed statements in sql, splitting on
// top-level semicolons. Comments are replaced with a space; string literals,
// quoted identifiers, and dollar-quoted strings are preserved so that
// semicolons inside them do not split a statement.
func splitStatements(sql string) []string {
	var (
		statements []string
		cur        strings.Builder
	)
	runes := []rune(sql)
	n := len(runes)
	flush := func() {
		if s := strings.TrimSpace(cur.String()); s != "" {
			statements = append(statements, s)
		}
		cur.Reset()
	}
	for i := 0; i < n; {
		c := runes[i]
		switch {
		case c == '-' && i+1 < n && runes[i+1] == '-':
			i += 2
			for i < n && runes[i] != '\n' && runes[i] != '\r' {
				i++
			}
			cur.WriteRune(' ')
		case c == '/' && i+1 < n && runes[i+1] == '*':
			i = skipBlockComment(runes, i)
			cur.WriteRune(' ')
		case c == '\'' || c == '"':
			i = copyQuoted(&cur, runes, i, c)
		case c == '$' && !continuesWord(runes, i):
			if end, ok := copyDollarQuoted(&cur, runes, i); ok {
				i = end
			} else {
				cur.WriteRune(c)
				i++
			}
		case c == ';':
			flush()
			i++
		default:
			cur.WriteRune(c)
			i++
		}
	}
	flush()
	return statements
}

// skipBlockComment returns the index just past the block comment that starts at
// i. DuckDB's block comments nest.
func skipBlockComment(runes []rune, i int) int {
	depth := 0
	for i+1 < len(runes) {
		switch {
		case runes[i] == '/' && runes[i+1] == '*':
			depth++
			i += 2
		case runes[i] == '*' && runes[i+1] == '/':
			depth--
			i += 2
			if depth == 0 {
				return i
			}
		default:
			i++
		}
	}
	return len(runes)
}

// isEscapeString reports whether the quote at i opens an E'...' string, where a
// backslash escapes the next character.
func isEscapeString(runes []rune, i int) bool {
	return i > 0 && runes[i] == '\'' && (runes[i-1] == 'e' || runes[i-1] == 'E') && !continuesWord(runes, i-1)
}

// continuesWord reports whether the character at i is inside an identifier,
// where neither E nor $ starts a string.
func continuesWord(runes []rune, i int) bool {
	return i > 0 && (runes[i-1] == '_' || runes[i-1] == '$' || unicode.IsLetter(runes[i-1]) || unicode.IsDigit(runes[i-1]))
}

// copyQuoted copies a quoted region (delimited by quote, doubled to escape)
// starting at the opening quote index i and returns the index just past the
// closing quote (or end of input for an unterminated literal).
func copyQuoted(dst *strings.Builder, runes []rune, i int, quote rune) int {
	end := skipQuoted(runes, i, quote)
	dst.WriteString(string(runes[i:end]))
	return end
}

// copyDollarQuoted handles PostgreSQL/DuckDB dollar-quoted strings ($tag$...$tag$
// or $$...$$). It returns the index past the closing tag and true when a valid
// opening tag begins at i, otherwise false (the caller treats $ literally).
func copyDollarQuoted(dst *strings.Builder, runes []rune, i int) (int, bool) {
	end, ok := skipDollarQuoted(runes, i)
	if ok {
		dst.WriteString(string(runes[i:end]))
	}
	return end, ok
}

// dollarTag reports whether runes[i:] begins with a dollar-quote tag ($ + optional
// identifier + $) and returns the tag text and its rune length.
func dollarTag(runes []rune, i int) (string, int, bool) {
	n := len(runes)
	if i >= n || runes[i] != '$' {
		return "", 0, false
	}
	j := i + 1
	// A tag follows the rules for identifiers and cannot start with a digit.
	if j < n && unicode.IsDigit(runes[j]) {
		return "", 0, false
	}
	for j < n && (runes[j] == '_' || unicode.IsLetter(runes[j]) || unicode.IsDigit(runes[j])) {
		j++
	}
	if j >= n || runes[j] != '$' {
		return "", 0, false
	}
	return string(runes[i : j+1]), (j + 1) - i, true
}

type wordToken struct {
	word  string
	depth int
}

// effectiveCommand returns the uppercased command keyword that determines
// whether a statement mutates state, unwrapping WITH (CTE) and EXPLAIN
// prefixes to the statement they run. ok is false when no command keyword can
// be identified.
func effectiveCommand(statement string) (string, bool) {
	tokens := tokenizeWords(statement)
	idx, command, ok := firstCommandKeyword(tokens, 0, false)
	if !ok {
		return "", false
	}
	// WITH and EXPLAIN wrap another statement. The real command is the next
	// command keyword at the top paren level (depth 0), so CTE bodies and
	// subqueries are skipped.
	for command == "WITH" || command == "EXPLAIN" {
		start, explain := idx+1, command == "EXPLAIN"
		idx, command, ok = firstCommandKeyword(tokens, start, true)
		if !ok {
			return "", false
		}
		if explain {
			// EXPLAIN ANALYZE runs the statement, in any of its spellings.
			for _, token := range tokens[start:idx] {
				if token.word == "ANALYZE" || token.word == "ANALYSE" {
					return "ANALYZE", true
				}
			}
		}
	}
	return command, true
}

// firstCommandKeyword returns the index, word, and ok for the first token at or
// after start whose word is a recognized command keyword. When requireTopLevel
// is true only tokens at paren depth 0 qualify.
func firstCommandKeyword(tokens []wordToken, start int, requireTopLevel bool) (int, string, bool) {
	for i := start; i < len(tokens); i++ {
		if requireTopLevel && tokens[i].depth != 0 {
			continue
		}
		if commandKeywords[tokens[i].word] {
			return i, tokens[i].word, true
		}
	}
	return 0, "", false
}

// tokenizeWords extracts uppercased identifier/keyword tokens with their paren
// depth, skipping the contents of string literals, quoted identifiers, and
// dollar-quoted strings so keywords inside them are never treated as commands.
func tokenizeWords(statement string) []wordToken {
	var tokens []wordToken
	runes := []rune(statement)
	n := len(runes)
	depth := 0
	for i := 0; i < n; {
		c := runes[i]
		switch {
		case c == '\'' || c == '"':
			i = skipQuoted(runes, i, c)
		case c == '$' && !continuesWord(runes, i):
			if end, ok := skipDollarQuoted(runes, i); ok {
				i = end
			} else {
				i++
			}
		case c == '(':
			depth++
			i++
		case c == ')':
			if depth > 0 {
				depth--
			}
			i++
		case c == '_' || unicode.IsLetter(c):
			start := i
			for i < n && (runes[i] == '_' || unicode.IsLetter(runes[i]) || unicode.IsDigit(runes[i])) {
				i++
			}
			tokens = append(tokens, wordToken{
				word:  strings.ToUpper(string(runes[start:i])),
				depth: depth,
			})
		default:
			i++
		}
	}
	return tokens
}

func skipQuoted(runes []rune, i int, quote rune) int {
	n := len(runes)
	escapes := isEscapeString(runes, i)
	i++
	for i < n {
		if escapes && runes[i] == '\\' {
			i = min(i+2, n)
			continue
		}
		if runes[i] == quote {
			if i+1 < n && runes[i+1] == quote {
				i += 2
				continue
			}
			return i + 1
		}
		i++
	}
	return i
}

func skipDollarQuoted(runes []rune, i int) (int, bool) {
	tag, tagLen, ok := dollarTag(runes, i)
	if !ok {
		return i, false
	}
	n := len(runes)
	j := i + tagLen
	for j < n {
		if runes[j] == '$' {
			if candidate, candLen, valid := dollarTag(runes, j); valid && candidate == tag {
				return j + candLen, true
			}
		}
		j++
	}
	return n, true
}
