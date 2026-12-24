package store

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"maps"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"go.kenn.io/msgvault/internal/textutil"
)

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
			if slices.ContainsFunc(value, func(s string) bool { return cleanPostgresText(s) != s }) {
				texts := slices.Clone(value)
				for j := range texts {
					texts[j] = cleanPostgresText(texts[j])
				}
				set(i, texts)
			}
		}
	}
	return cleaned
}

func cleanPostgresArg(query string, index int, value string) string {
	value = cleanPostgresText(value)
	if strings.Contains(value, `\u0000`) && strings.Contains(query, "$"+strconv.Itoa(index+1)+"::JSONB") {
		return replaceEscapedNUL(value)
	}
	return value
}

func cleanPostgresText(value string) string {
	if !utf8.ValidString(value) {
		value = textutil.SanitizeUTF8(value)
	}
	return textutil.ReplaceNUL(value)
}

// keyByRequestedID keys found rows by the IDs the caller asked for, and by
// nothing else because callers count the entries. PostgreSQL returns the
// cleaned ID, which a caller holding the original cannot look up.
func keyByRequestedID[V any](s *Store, found map[string]V, requested []string) {
	if !s.IsPostgreSQL() {
		return
	}
	var cleaned []string
	for _, id := range requested {
		if stored := cleanPostgresText(id); stored != id {
			if value, ok := found[stored]; ok {
				found[id] = value
				cleaned = append(cleaned, stored)
			}
		}
	}
	for _, stored := range cleaned {
		if !slices.Contains(requested, stored) {
			delete(found, stored)
		}
	}
}

// withStoredIDs adds the form in which PostgreSQL holds each provider ID, for a
// comparison with stored IDs.
func (s *Store) withStoredIDs(ids map[string]struct{}) map[string]struct{} {
	if !s.IsPostgreSQL() {
		return ids
	}
	result := maps.Clone(ids)
	for id := range ids {
		result[cleanPostgresText(id)] = struct{}{}
	}
	return result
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

// cleanPostgresMessage cleans a message before it is compared with the stored
// row. The comparison would otherwise see a change on every sync. It also
// covers the batch writer, which sends its values outside loggedTx.
func (s *Store) cleanPostgresMessage(data *MessagePersistData) {
	if data == nil || data.Message == nil || !s.IsPostgreSQL() {
		return
	}
	m := data.Message
	texts := []*string{
		&m.SourceMessageID, &m.RFC822MessageID.String, &m.ListID.String, &m.MessageType,
		&m.Subject.String, &m.Snippet.String, &data.BodyText.String, &data.BodyHTML.String,
	}
	if data.FTS != nil {
		texts = append(texts, &data.FTS.Subject, &data.FTS.Body, &data.FTS.FromAddr, &data.FTS.ToAddrs, &data.FTS.CcAddrs)
	}
	if data.Reactions != nil {
		for i := range *data.Reactions {
			texts = append(texts, &(*data.Reactions)[i].Type, &(*data.Reactions)[i].Value)
		}
	}
	for _, set := range data.Recipients {
		for i := range set.DisplayNames {
			texts = append(texts, &set.DisplayNames[i])
		}
		for i := range set.EmailAddresses {
			texts = append(texts, &set.EmailAddresses[i])
		}
	}
	for _, text := range texts {
		*text = cleanPostgresText(*text)
	}
}

// maxThreadKeyBytes is just inside PostgreSQL's limit of 2,704 bytes for one
// index entry, which also holds the source ID. A shorter key could always be
// saved, so its conversation may exist under that key.
const maxThreadKeyBytes = 2600

// indexableThreadKey replaces a conversation key that is too long for a
// PostgreSQL index with its digest. A mail thread key comes from headers that a
// sender can make any length. Every mail of the thread still gets the same key.
func (s *Store) indexableThreadKey(key string) string {
	if !s.IsPostgreSQL() || len(key) <= maxThreadKeyBytes {
		return key
	}
	digest := sha256.Sum256([]byte(cleanPostgresText(key)))
	return "sha256:" + hex.EncodeToString(digest[:])
}
