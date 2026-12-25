package query

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"unicode/utf8"

	"go.kenn.io/msgvault/internal/query/querydialect"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/textutil"
)

// hasMetadataFTS reads the readiness marker on every search, so the engine
// stops using the indexes as soon as a setup without FTS5 disables their
// maintenance. Only the probe that this process can open the index tables is
// cached; a failed probe (including cancellation) is retried.
func (e *SQLiteEngine) hasMetadataFTS(ctx context.Context) bool {
	if _, ok := e.dialect.(querydialect.SQLite); !ok {
		return false
	}
	var version string
	if err := e.QueryRowContext(ctx, `SELECT value FROM archive_metadata WHERE key='metadata_fts_version'`).Scan(&version); err != nil || version != "3" {
		return false
	}
	e.metadataFTSMu.Lock()
	probed := e.metadataFTSProbed
	e.metadataFTSMu.Unlock()
	if probed {
		return true
	}
	for _, table := range []string{"messages_metadata_fts", "participants_metadata_fts", "recipients_metadata_fts"} {
		var id int64
		err := e.QueryRowContext(ctx, "SELECT rowid FROM "+table+" WHERE "+table+` MATCH '"msgvault-index-probe"' LIMIT 1`).Scan(&id)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false
		}
	}
	e.metadataFTSMu.Lock()
	e.metadataFTSProbed = true
	e.metadataFTSMu.Unlock()
	return true
}

func metadataTermCandidate(term string) (string, bool) {
	if !utf8.ValidString(term) || strings.ContainsRune(term, 0) {
		return "", false
	}
	folded := strings.ToLower(term)
	if utf8.RuneCountInString(folded) < 3 {
		return "", false
	}
	return `"` + strings.ReplaceAll(folded, `"`, `""`) + `"`, true
}

// A global candidate list can defeat a selective date/address/conversation
// index for common terms. Keep those established scoped scans. Source-only
// scopes still qualify: a collection may contain nearly the entire archive.
func metadataSearchScoped(q *search.Query, f MessageFilter) bool {
	return q.AfterDate != nil || q.BeforeDate != nil || len(q.FromAddrs)+len(q.ToAddrs)+len(q.CcAddrs)+len(q.BccAddrs) > 0 || len(q.ConversationIDs) > 0 ||
		f.After != nil || f.Before != nil || f.TimeRange.Period != "" || f.ConversationID != nil || f.Sender != "" || f.SenderName != "" || f.Recipient != "" || f.RecipientName != "" || f.Domain != ""
}

// savedNameCandidateSQL lists the participants whose saved person name matches.
// The metadata indexes hold no saved names.
func savedNameCandidateSQL(ctx context.Context, d querydialect.Dialect) string {
	return `SELECT saved_name.participant_id FROM ` + store.SavedSenderNamesSQL(ctx) + ` saved_name
  WHERE ` + metadataContainsExpression(d, "saved_name.display_name")
}

func metadataCandidateSQL(ctx context.Context) string {
	savedNames := savedNameCandidateSQL(ctx, querydialect.SQLite{})
	return `m.id IN (
 SELECT rowid FROM messages_metadata_fts WHERE messages_metadata_fts MATCH ?
 UNION
 SELECT mr_candidate.message_id FROM message_recipients mr_candidate
 WHERE mr_candidate.participant_id IN (
  SELECT rowid FROM participants_metadata_fts WHERE participants_metadata_fts MATCH ?
  UNION ` + savedNames + `
 )
 UNION
 SELECT direct_candidate.id FROM messages direct_candidate
 WHERE direct_candidate.sender_id IN (
  SELECT rowid FROM participants_metadata_fts WHERE participants_metadata_fts MATCH ?
  UNION ` + savedNames + `
 )
 UNION
 SELECT alias_candidate.message_id FROM message_recipients alias_candidate
 WHERE alias_candidate.id IN (
  SELECT rowid FROM recipients_metadata_fts WHERE recipients_metadata_fts MATCH ?
 )
)`
}

// senderIndex lets from: name fragments read From rows and participants
// through the metadata trigram indexes instead of comparing every row.
func (e *SQLiteEngine) senderIndex(ctx context.Context) search.SenderIndex {
	return func(fragment string) (string, string, any, bool) {
		candidate, ok := metadataTermCandidate(textutil.FoldAccents(fragment))
		if !ok || !e.hasMetadataFTS(ctx) {
			return "", "", nil, false
		}
		return `SELECT rowid FROM recipients_metadata_fts WHERE recipients_metadata_fts MATCH ?`,
			`SELECT rowid FROM participants_metadata_fts WHERE participants_metadata_fts MATCH ?`, candidate, true
	}
}
