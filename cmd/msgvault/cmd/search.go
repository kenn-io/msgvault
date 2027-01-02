package cmd

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/clioutput"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/textutil"
)

const searchModeFTS = "fts"

var (
	searchSourceID      int64
	searchGroupBy       string
	searchLimit         int
	searchOffset        int
	searchJSON          bool
	searchShowSnippet   bool
	searchSort          string
	searchAccount       string
	searchCollection    string
	searchMode          string
	searchIncludeCold   bool
	searchExplain       bool
	searchRerank        bool
	searchDeletionScope string
	searchMessageTypes  []string
)

var searchCmd = &cobra.Command{
	Use:   "search <query>",
	Short: "Search messages using Gmail-like query syntax",
	Long: `Search your archive using Gmail-like query syntax. Email, chat, and
meeting records are all searchable; use message_type: to narrow to one of them.

Uses the configured remote server when [remote].url is set; otherwise uses
the local daemon for FTS search. Use --local to use the local daemon even
when a remote is configured.

Choose a search mode with --mode fts|vector|hybrid:
  fts (default): exact words and phrases, without an embedding provider.
  vector: search by meaning with a natural-language description.
  hybrid: combine keyword and meaning search when wording is uncertain.
Vector and hybrid require a usable embedding generation and free text.

Search covers full conversations by default. include:cold is equivalent to
--include-cold and adds retained history from cold, stub and skip rooms.
Combine intent queries with after:, newer_than:, from:, or filename: filters.
Use --explain to see per-signal scores. Date filters restrict candidates before
ranking.

Keyword results are newest first; --sort relevance puts the best match first.
Vector and hybrid results are best match first; --sort date reorders only the
retrieved page, newest first.

Add --snippet for bounded match context in tables. SQLite FTS uses index
excerpts when available; other paths use stored previews. JSON includes the
stored snippet, available match_snippet, and attachment names/counts.
Use --group-by conversation in FTS mode for one row per conversation.
Each row shows the newest visible date, the best match and its excerpt,
the conversation’s message count, and its senders and To/Cc recipients.
Limit and offset count conversations ordered by newest match.
Use show-thread <message-id> to read a conversation chronologically.

Supported operators:
  from:        Sender name, address, or domain; from:me matches messages you sent
  to:          Recipient email address; to:me matches your confirmed identities
  cc:          CC recipient; cc:me matches your confirmed identities
  bcc:         BCC recipient; bcc:me matches your confirmed identities
  subject:     Subject text search
  label:       Gmail label (or l: shorthand)
  list:        List-Id literal substring (or list-id: alias)
  filename:    Attachment filename literal substring
  has:         has:attachment - messages with attachments
  before:      Messages before date (YYYY-MM-DD)
  after:       Messages after date (YYYY-MM-DD)
  older_than:  Relative date (7d, 2w, 1m, 1y)
  newer_than:  Relative date
  larger:      Size filter (5M, 100K)
  smaller:     Size filter
  message_type: Message type filter (sms, mms, whatsapp, teams, email, meeting_transcript)
  received:    Exact confirmed address that received the mail
  account:     Exact confirmed address that received or sent the mail, or owns the calendar event

Tables show mail and chat dates in your display time zone, but plain dates in
before: and after: mean midnight UTC. To search a local date, use RFC3339 times
with your UTC offset, for example after:2026-06-30T00:00:00-04:00
before:2026-07-01T00:00:00-04:00.

Unlike --account, which selects a whole archive source, account: matches only
messages attributed to that address.

from:me finds Gmail and IMAP mail only from addresses you confirmed. If sent
mail is missing, add the address with msgvault identity add.

List-Id values are matched as case-insensitive literal substrings. Quote values
that contain spaces. Repeating list: or list-id: requires every value to match.
Bare words and "quoted phrases" perform full-text search in the default mode.
Prefix a word, "quoted phrase", or filter operator with - to exclude matches,
for example -label:SPAM, -from:alerts@example.com, -draft, or -"weekly digest".
When a query starts with -, pass -- before it so the CLI does not parse it as a
flag (for example msgvault search -- -label:SPAM -draft); shell quotes preserve
spaces for multi-term queries but do not stop flag parsing on a leading -.
Hyphenated words like co-op stay literal, and quoting "-word" searches for the
leading hyphen literally.
Use | between alternatives, for example invoice from:alice | receipt from:bob.
filename: values use case-insensitive literal substring matching, including
%, _, and backslashes. Repeat filename: to require every value to match.

Examples:
  msgvault search from:alice@example.com has:attachment
  msgvault search project --group-by conversation
  msgvault search subject:meeting after:2024-01-01
  msgvault search 'list:"<announce.example.org>"'
  msgvault search project report newer_than:30d
  msgvault search '"exact phrase"' label:INBOX
  msgvault search -- -label:SPAM -draft
  msgvault search --json -- -from:alerts@example.com
  msgvault search 'planning the next release after:2026-01-01 from:sender@example.com' --mode hybrid --explain
  msgvault search 'a discussion about release planning newer_than:30d' --mode vector --sort date --snippet
  msgvault search 'filename:"project plan.pdf"' --json`,
	Args: cobra.ArbitraryArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		if cmd.Flags().Changed("source-id") && searchSourceID <= 0 {
			return usageErr(cmd, errors.New("source ID must be positive"))
		}
		// Join all args to form the query (allows unquoted multi-term searches)
		queryStr := strings.Join(args, " ")
		if searchIncludeCold {
			queryStr = strings.TrimSpace(queryStr + " include:cold")
		}

		if queryStr == "" && searchAccount == "" && searchSourceID == 0 && searchCollection == "" && len(searchMessageTypes) == 0 {
			return usageErr(cmd, errors.New("provide a search query, --account, --collection, --source-id, or --message-type"))
		}

		if searchSort != "" && searchSort != "date" && searchSort != "relevance" {
			return usageErr(cmd, fmt.Errorf("invalid --sort: %q (want date or relevance)", searchSort))
		}
		// Validate mode before any scope work so we fail fast on a typo.
		if searchMode != searchModeFTS && searchMode != "vector" && searchMode != "hybrid" {
			return usageErr(cmd, fmt.Errorf("invalid --mode: %q (want fts|vector|hybrid)", searchMode))
		}
		if cmd.Flags().Changed("group-by") && searchGroupBy != "conversation" {
			return usageErr(cmd, fmt.Errorf("invalid --group-by: %q (want conversation)", searchGroupBy))
		}
		if searchGroupBy != "" && searchMode != searchModeFTS {
			return usageErr(cmd, errors.New("--group-by conversation requires --mode=fts"))
		}
		if searchMode != searchModeFTS && search.Parse(queryStr).IncludeCold {
			return usageErr(cmd, errors.New("include:cold requires --mode=fts"))
		}
		if searchDeletionScope != "active" && searchDeletionScope != "deleted" && searchDeletionScope != "any" {
			return usageErr(cmd, fmt.Errorf(
				"invalid --deletion-scope: %q (want active|deleted|any)", searchDeletionScope))
		}
		if searchMode != searchModeFTS && searchDeletionScope != "active" {
			return usageErr(cmd, fmt.Errorf(
				"--deletion-scope=%s is only supported with --mode=fts; vector and hybrid indexes cover active messages only",
				searchDeletionScope,
			))
		}

		// A malformed --message-type (e.g. SMS or meeting-transcript) fails
		// fast instead of silently returning no results. Any well-formed type
		// is accepted: message imports choose their own types, such as
		// feed_item, which no fixed list can know.
		for _, mt := range searchMessageTypes {
			if !store.IsWellFormedMessageType(mt) {
				return usageErr(cmd, fmt.Errorf(
					"invalid --message-type: %q (want lowercase letters, digits and underscores, e.g. %s)",
					mt, strings.Join(query.KnownMessageTypes, ", "),
				))
			}
		}

		if searchLimit <= 0 {
			return usageErr(cmd, fmt.Errorf("--limit must be a positive integer, got %d", searchLimit))
		}
		if searchOffset < 0 {
			return usageErr(cmd, fmt.Errorf("--offset must be non-negative, got %d", searchOffset))
		}

		// Reject known operators with invalid values (e.g. before:2025-13-45)
		// rather than silently dropping the filter and running a wider query.
		// Checked before the empty-query test so the user sees the offending
		// value instead of a misleading "empty search query".
		if err := search.ParseWithOR(queryStr, searchMode == searchModeFTS).Err(); err != nil {
			return usageErr(cmd, err)
		}
		if searchMode == searchModeFTS {
			if searchRerank {
				return usageErr(cmd, errors.New("--rerank requires --mode=vector or --mode=hybrid"))
			}
			parsed := search.ParseOR(queryStr)
			for _, warning := range search.LiteralORWarnings(queryStr) {
				if _, err := fmt.Fprintln(cmd.ErrOrStderr(), "Warning:", warning); err != nil {
					return fmt.Errorf("write search warning: %w", err)
				}
			}
			parsed.MessageTypes = append(parsed.MessageTypes, searchMessageTypes...)
			if parsed.IsEmpty() && searchAccount == "" && searchSourceID == 0 && searchCollection == "" {
				return errors.New("empty search query")
			}
			return runHTTPSearch(cmd, queryStr)
		}
		if searchMode != searchModeFTS && searchOffset > 0 {
			return usageErr(cmd, fmt.Errorf("--offset is not supported with --mode=%s (pagination is single-page)", searchMode))
		}
		// Vector and hybrid modes need free-text terms to embed; both
		// an empty raw query and a filter-only query (e.g. `from:alice`)
		// would fail at the embed call. Check both up front and surface
		// a CLI error rather than a late engine-level one. FTS still
		// allows scoped queryless searches.
		if searchMode != searchModeFTS {
			if queryStr == "" {
				return usageErr(cmd, fmt.Errorf("--mode=%s requires query text to embed; pass a query or use --mode=fts", searchMode))
			}
			if len(search.Parse(queryStr).TextTerms) == 0 {
				return usageErr(cmd, fmt.Errorf("--mode=%s requires free-text terms to embed; %q parsed to filters only — add a search phrase or use --mode=fts", searchMode, queryStr))
			}
		}

		return runHybridSearch(cmd, queryStr, searchMode, searchExplain)
	},
}

func runHTTPSearch(cmd *cobra.Command, queryStr string) (result error) {
	state := invocationFromCommand(cmd)
	if state == nil || state.logger == nil {
		return errors.New("invocation state is unavailable")
	}
	logger := state.logger
	s, info, err := OpenHTTPStore(cmd.Context())
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer func() { _ = s.Close() }()
	if searchOffset == 0 && strings.TrimSpace(queryStr) != "" {
		defer reportSuccessfulCLIAction(cmd, s, "search_run", "search_type", "text", &result)
	}

	prefix := "Searching..."
	if info.Kind == HTTPStoreConfiguredRemote || info.Kind == HTTPStoreAgentDelegated {
		prefix = fmt.Sprintf("Searching %s...", info.URL)
	}
	stopStatus := startSearchStatus(cmd.Context(), prefix, info)

	hasAccount := searchAccount != "" || searchSourceID != 0 || searchCollection != ""
	logger.Info("search start",
		"query_len", len(queryStr),
		"has_account", hasAccount,
		"limit", searchLimit,
		"offset", searchOffset,
	)
	logger.Debug("search start detail",
		"query", queryStr,
		"account", searchAccount,
		"collection", searchCollection,
	)
	started := time.Now()

	resp, err := s.GetCLISearch(cmd.Context(), daemonclient.CLISearchRequest{
		Query:          queryStr,
		GroupBy:        searchGroupBy,
		IncludeSnippet: searchJSON || searchShowSnippet,
		Account:        searchAccount,
		SourceID:       searchSourceID,
		Collection:     searchCollection,
		MessageTypes:   searchMessageTypes,
		DeletionScope:  searchRequestDeletionScope(cmd, state.cfg),
		Sort:           searchSort,
		Limit:          searchLimit,
		Offset:         searchOffset,
	})
	stopStatus()
	if err != nil {
		logger.Warn("search failed",
			"query_len", len(queryStr),
			"duration_ms", time.Since(started).Milliseconds(),
			"error", err.Error(),
		)
		return query.HintRepairEncoding(fmt.Errorf("search: %w", err))
	}
	resultCount, unit := len(resp.Results), "messages"
	if searchGroupBy != "" {
		resultCount, unit = len(resp.Conversations), "conversations"
	}
	if searchOffset == 0 && strings.TrimSpace(queryStr) != "" && resultCount == 0 && resp.IndexState == "" {
		defer reportSuccessfulCLIAction(cmd, s, "search_empty", "search_type", "text", &result)
	}

	if resp.IndexBuilt {
		// Pre-0.18 daemons built the index synchronously inside the request.
		fmt.Fprintf(os.Stderr, "Built search index (%d messages indexed).\n", resp.IndexedMessages)
	}
	switch resp.IndexState {
	case "checking":
		if isAgentMode(state) {
			fmt.Fprintln(os.Stderr, "Note: the search index is being checked; results may be incomplete.")
		}
	case "unverified":
		if isAgentMode(state) {
			fmt.Fprintln(os.Stderr, "Note: the search index could not be verified for this request; results may be incomplete. Ask the archive owner to search once or run rebuild-fts.")
		} else {
			fmt.Fprintln(os.Stderr, "Note: couldn't check the text-search index, so results may miss messages. Search again or run msgvault rebuild-fts.")
		}
	case "awaiting_owner":
		fmt.Fprintln(os.Stderr, "Note: the search index is incomplete; run rebuild-fts with owner access. Results may be incomplete until it finishes.")
	case "building":
		fmt.Fprintln(os.Stderr,
			"Note: the search index is rebuilding or awaiting a rebuild in the background; results may be incomplete until it finishes.")
	}
	if searchCollection != "" {
		label := resp.ScopeLabel
		if label == "" {
			label = searchCollection
		}
		n := resp.ScopeSourceCount
		suffix := "s"
		if n == 1 {
			suffix = ""
		}
		fmt.Fprintf(os.Stderr,
			"Searching collection %q (%d account%s)\n",
			label, n, suffix,
		)
	}
	logger.Info("search done",
		"query_len", len(queryStr),
		"has_account", hasAccount,
		"results", resultCount,
		"duration_ms", time.Since(started).Milliseconds(),
	)

	if resultCount == 0 && resp.HybridAvailable {
		_, _ = fmt.Fprintln(cmd.ErrOrStderr(), hybridSearchHint(searchGroupBy))
	}
	if resp.HasMore {
		defer func() {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Hint: more %s match; use --offset %d for the next page\n", unit, searchOffset+resultCount)
		}()
	}
	// JSON mode must stay machine-parseable even with zero results:
	// emit an empty array, never prose.
	if searchGroupBy != "" {
		if searchJSON {
			return outputConversationSearchJSON(resp.Conversations)
		}
		for i, hit := range resp.Conversations {
			resp.Conversations[i].NewestAt = textutil.InDisplayZone(hit.NewestAt, hit.MessageType, dayLocation(state))
		}
		return writeConversationSearchTable(os.Stdout, resp.Conversations)
	}
	if searchJSON {
		result = outputSearchResultsJSON(resp.Results)
	} else if resultCount == 0 {
		_, result = fmt.Println("No messages found.")
	} else {
		for i, msg := range resp.Results {
			resp.Results[i].SentAt = textutil.InDisplayZone(msg.SentAt, msg.MessageType, dayLocation(state))
		}
		result = outputSearchResultsTable(resp.Results)
	}
	return result
}

func hybridSearchHint(groupBy string) string {
	if groupBy != "" {
		return "No full-text matches. Drop --group-by conversation and try --mode hybrid."
	}
	return "No full-text matches. Try --mode hybrid for an intent search with your active embeddings."
}

func outputSearchResultsTable(results []query.MessageSummary) error {
	return writeSearchResultsTable(os.Stdout, results)
}

func writeSearchResultsTable(out io.Writer, results []query.MessageSummary) error {
	return writeSearchResultsTableWidth(out, results, searchTableTerminalWidth(out))
}

func writeSearchResultsTableWidth(out io.Writer, results []query.MessageSummary, width int) error {
	headers := []string{"ID", "DATE", "FROM", "SUBJECT", "SIZE"}
	states := searchTableStates(len(results), func(i int) ([]string, bool) { return results[i].Labels, results[i].IsDraft })
	if states != nil {
		headers = append(headers, "STATE")
	}
	if searchShowSnippet {
		headers = append(headers, "SNIPPET")
	}
	rows := make([][]searchTableCell, 0, len(results))
	for i, msg := range results {
		row := []searchTableCell{
			{text: strconv.FormatInt(msg.ID, 10)},
			{text: formatSummaryDate(msg.SentAt)},
			{text: normalizeSearchTableText(summaryFromDisplay(msg))},
			{text: summaryTableText(msg.Subject, msg.Snippet)},
			{text: formatSummarySize(msg.SizeEstimate)},
		}
		if states != nil {
			row = append(row, searchTableCell{text: states[i]})
		}
		if searchShowSnippet {
			snippet := msg.MatchSnippet
			if snippet == "" {
				snippet = msg.Snippet
			}
			row = append(row, searchTableCell{text: searchSnippetText(snippet)})
		}
		rows = append(rows, row)
	}
	if err := writeSearchTable(out, headers, rows, width); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(out, "\n%s\n", formatShowingResults(len(results))); err != nil {
		return fmt.Errorf("write search result count: %w", err)
	}
	return nil
}

func summaryTableText(candidates ...string) string {
	for _, candidate := range candidates {
		if text := normalizeSearchTableText(candidate); text != "" {
			return text
		}
	}
	return ""
}

func formatSummaryDate(sentAt time.Time) string {
	return textutil.FormatMessageDate(sentAt, time.DateOnly)
}

func formatSummarySize(size int64) string {
	if size <= 0 {
		return "-"
	}
	return clioutput.FormatSize(size)
}

func summaryFromDisplay(msg query.MessageSummary) string {
	for _, value := range []string{msg.FromEmail, msg.FromName, msg.FromPhone} {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

func outputSearchResultsJSON(results []query.MessageSummary) error {
	output := make([]map[string]any, len(results))
	for i, msg := range results {
		output[i] = searchResultJSONRow(msg)
	}
	return printJSON(output)
}

// searchRequestDeletionScope returns the deletion scope a full-text search
// sends: --deletion-scope when passed, otherwise [search]
// default_deletion_scope. Empty keeps the daemon's active-only default.
// Vector and hybrid searches never call this, so a configured default
// cannot widen them past the active-only vector index.
func searchRequestDeletionScope(cmd *cobra.Command, cfg *config.Config) string {
	if cmd.Flags().Changed("deletion-scope") {
		return searchDeletionScope
	}
	if cfg == nil || cfg.Search.DefaultDeletionScope == string(search.DeletionScopeActive) {
		return ""
	}
	return cfg.Search.DefaultDeletionScope
}

func outputConversationSearchJSON(hits []query.ConversationHit) error {
	output := make([]map[string]any, len(hits))
	for i, hit := range hits {
		row := searchResultJSONRow(hit.MessageSummary)
		if hit.ConversationTitle != "" {
			row["conversation_title"] = hit.ConversationTitle
		}
		row["message_count"] = hit.MessageCount
		row["newest_at"] = hit.NewestAt.Format(time.RFC3339Nano)
		row["participants"] = hit.Participants
		output[i] = row
	}
	return printJSON(output)
}

func searchResultJSONRow(msg query.MessageSummary) map[string]any {
	row := map[string]any{
		"is_draft":               msg.IsDraft,
		"id":                     msg.ID,
		"source_message_id":      msg.SourceMessageID,
		"conversation_id":        msg.ConversationID,
		"source_conversation_id": msg.SourceConversationID,
		"subject":                msg.Subject,
		"snippet":                msg.Snippet,
		"hidden_text_present":    msg.HiddenTextPresent,
		"from_email":             msg.FromEmail,
		"from_name":              msg.FromName,
		"sent_at":                msg.SentAt.Format(time.RFC3339Nano),
		"size_estimate":          msg.SizeEstimate,
		"has_attachments":        msg.HasAttachments,
		"attachment_count":       msg.AttachmentCount,
		"labels":                 msg.Labels,
	}
	if msg.MessageType != "" {
		row["message_type"] = msg.MessageType
	}
	if msg.FromPhone != "" {
		row["from_phone"] = msg.FromPhone
	}
	if msg.AttachmentNames != nil {
		row["attachment_names"] = msg.AttachmentNames
	}
	if msg.MatchSnippet != "" {
		row["match_snippet"] = msg.MatchSnippet
	}
	if msg.WebURL != "" {
		row["web_url"] = msg.WebURL
	}
	if msg.DeletedAt != nil {
		row["deleted_from_source_at"] = msg.DeletedAt.UTC().Format(time.RFC3339)
	}
	return row
}

func init() {
	rootCmd.AddCommand(searchCmd)
	searchCmd.Flags().IntVarP(&searchLimit, "limit", "n", 50, "Maximum number of results")
	searchCmd.Flags().IntVar(&searchOffset, "offset", 0, "Skip first N results")
	searchCmd.Flags().BoolVar(&searchJSON, flagJSON, false, "Output as JSON")
	searchCmd.Flags().StringVar(&searchGroupBy, "group-by", "", "Group matches by conversation (--mode fts only)")
	searchCmd.Flags().StringVar(&searchSort, "sort", "", "Sort by date or relevance (default: date for keywords, relevance for vector and hybrid)")
	searchCmd.Flags().BoolVar(&searchShowSnippet, "snippet", false, "Include bounded match context (stored previews for semantic search)")
	searchCmd.Flags().StringVar(&searchAccount, "account", "", "Limit results to a specific account (email address)")
	searchCmd.Flags().StringVar(&searchCollection, "collection", "",
		"Limit results to all member accounts of one collection")
	searchCmd.Flags().Int64Var(&searchSourceID, "source-id", 0, "Limit results to one source ID (see msgvault account list)")
	searchCmd.MarkFlagsMutuallyExclusive("account", "collection", "source-id")
	searchCmd.Flags().StringVar(&searchMode, "mode", searchModeFTS, "Search mode: fts|vector|hybrid")
	searchCmd.Flags().BoolVar(&searchIncludeCold, "include-cold", false, "Include retained history from cold, stub and skip rooms (--mode fts only)")
	searchCmd.Flags().BoolVar(&searchExplain, "explain", false, "Include per-signal scores in output (hybrid/vector modes)")
	searchCmd.Flags().BoolVar(&searchRerank, "rerank", false,
		"Rescore top hits with the configured [vector.rerank] provider (vector/hybrid modes); --rerank=false skips a configured default")
	searchCmd.Flags().StringVar(&searchDeletionScope, "deletion-scope", "active",
		"Source deletion scope: active|deleted|any (FTS mode only; [search] default_deletion_scope sets the FTS default)")
	searchCmd.Flags().StringSliceVar(&searchMessageTypes, "message-type", nil,
		"Limit results to message type(s), e.g. email, sms, calendar_event, meeting_transcript, or an imported type")
}
