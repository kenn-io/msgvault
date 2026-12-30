package store

import (
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"slices"

	"go.kenn.io/msgvault/internal/store/dbcore"
)

// keyByRequestedID keys found rows by the IDs the caller asked for, and by
// nothing else because callers count the entries. PostgreSQL returns the
// cleaned ID, which a caller holding the original cannot look up.
func keyByRequestedID[V any](s *Store, found map[string]V, requested []string) {
	if !s.IsPostgreSQL() {
		return
	}
	var cleaned []string
	for _, id := range requested {
		if stored := dbcore.PostgresText(id); stored != id {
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
		result[dbcore.PostgresText(id)] = struct{}{}
	}
	return result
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
		*text = dbcore.PostgresText(*text)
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
	digest := sha256.Sum256([]byte(dbcore.PostgresText(key)))
	return "sha256:" + hex.EncodeToString(digest[:])
}
