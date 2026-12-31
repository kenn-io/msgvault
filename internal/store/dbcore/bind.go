// Package dbcore provides logged SQL execution and transaction access for archive repositories.
package dbcore

import (
	"database/sql"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"go.kenn.io/msgvault/internal/textutil"
)

// InClause matches column against values, which must not be empty.
func InClause[T any](column string, values []T) (string, []any) {
	placeholders := make([]string, len(values))
	args := make([]any, len(values))
	for i, value := range values {
		placeholders[i] = "?"
		args[i] = value
	}
	return column + " IN (" + strings.Join(placeholders, ", ") + ")", args
}

// Bind numbers placeholders before checking which parameters carry JSONB.
func Bind(query string, args []any, rebind func(string) string, postgres bool) (string, []any) {
	query = rebind(query)
	if postgres && len(args) > 0 {
		args = cleanPostgresArgs(query, args)
	}
	return query, args
}

// PostgreSQL refuses a whole statement when a text value holds NUL or invalid
// UTF-8, and when a JSONB value holds an escaped NUL. SQLite stores all of
// them. Archived text comes from other people, so one odd character must not
// stop a message, and with it a whole source, from being saved. Every value
// bound for PostgreSQL goes through here. Lookups are cleaned the same way as
// writes, so a key still finds the row it was stored under. Raw payloads are
// []byte and keep their exact bytes.

// cleanPostgresArgs returns args with U+FFFD in place of the characters that
// PostgreSQL cannot store. query is the statement after its placeholders were
// numbered. The caller's slice is never changed.
func cleanPostgresArgs(query string, args []any) []any {
	cleaned := args
	set := func(i int, value any) {
		if &cleaned[0] == &args[0] {
			cleaned = slices.Clone(args)
		}
		cleaned[i] = value
	}
	for i, arg := range args {
		switch value := arg.(type) {
		case string:
			if text := cleanPostgresArg(query, i, value); text != value {
				set(i, text)
			}
		case *string:
			if value != nil {
				if text := cleanPostgresArg(query, i, *value); text != *value {
					set(i, text)
				}
			}
		case sql.NullString:
			if text := cleanPostgresArg(query, i, value.String); value.Valid && text != value.String {
				set(i, text)
			}
		case []string:
			if slices.ContainsFunc(value, func(s string) bool { return PostgresText(s) != s }) {
				texts := slices.Clone(value)
				for j := range texts {
					texts[j] = PostgresText(texts[j])
				}
				set(i, texts)
			}
		}
	}
	return cleaned
}

func cleanPostgresArg(query string, index int, value string) string {
	value = PostgresText(value)
	if strings.Contains(value, `\u0000`) && strings.Contains(query, "$"+strconv.Itoa(index+1)+"::JSONB") {
		return replaceEscapedNUL(value)
	}
	return value
}

// PostgresText returns the stored form of an archive string.
func PostgresText(value string) string {
	if !utf8.ValidString(value) {
		value = textutil.SanitizeUTF8(value)
	}
	return textutil.ReplaceNUL(value)
}

// replaceEscapedNUL replaces the JSON escape for NUL. A backslash that is
// itself escaped starts no escape, so `\\u0000` is ordinary text and stays.
func replaceEscapedNUL(encoded string) string {
	var out strings.Builder
	for {
		at := strings.IndexByte(encoded, '\\')
		if at < 0 || at+1 >= len(encoded) {
			out.WriteString(encoded)
			return out.String()
		}
		out.WriteString(encoded[:at])
		if strings.HasPrefix(encoded[at:], `\u0000`) {
			out.WriteString(`\ufffd`)
			encoded = encoded[at+len(`\u0000`):]
			continue
		}
		out.WriteString(encoded[at : at+2])
		encoded = encoded[at+2:]
	}
}
