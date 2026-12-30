package cmd

import (
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/textutil"
)

// runHybridSearch executes vector or hybrid search through the configured
// remote server or local daemon. It preserves the historical CLI renderer while
// keeping vector backend ownership inside the daemon.
func runHybridSearch(cmd *cobra.Command, queryStr, mode string, explain bool) (result error) {
	state := invocationFromCommand(cmd)
	if state == nil || state.logger == nil {
		return errors.New("invocation state is unavailable")
	}
	logger := state.logger
	if isRemoteModeFor(state) && state.cfg.Remote.CredentialProvider != nil && state.cfg.Remote.Delegation != nil {
		// The helper's bearer covers credentialprovider.ReadOperations, and a
		// source-scoped archive serves keyword search only.
		return fmt.Errorf("--mode=%s is not available through a remote with credential_provider; use --mode=fts", mode)
	}
	s, _, err := OpenHTTPStore(cmd.Context())
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer func() { _ = s.Close() }()
	kind := "hybrid"
	if mode == "vector" {
		kind = "semantic"
	}
	if strings.TrimSpace(queryStr) != "" {
		defer reportSuccessfulCLIAction(cmd, s, "search_run", "search_type", kind, &result)
	}

	logger.Info("vector search start",
		"mode", mode,
		"query_len", len(queryStr),
		"limit", searchLimit,
		"explain", explain,
	)
	started := time.Now()

	var rerank *bool
	if cmd.Flags().Changed("rerank") {
		rerank = &searchRerank
	}
	var filter query.MessageFilter
	if searchSourceID != 0 {
		filter.SourceID = &searchSourceID
	}
	resp, err := s.GetCLIHybridSearch(cmd.Context(), daemonclient.CLIHybridSearchRequest{
		Query:        queryStr,
		Account:      searchAccount,
		Filter:       filter,
		Collection:   searchCollection,
		MessageTypes: searchMessageTypes,
		Mode:         mode,
		Limit:        searchLimit,
		Rerank:       rerank,
	})
	if err != nil {
		logger.Warn("vector search failed",
			"mode", mode,
			"duration_ms", time.Since(started).Milliseconds(),
			"error", err.Error(),
		)
		return err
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

	logger.Info("vector search done",
		"mode", mode,
		"results", len(resp.Results),
		"duration_ms", time.Since(started).Milliseconds(),
	)
	if resp.Rerank != nil && resp.Rerank.Fallback != "" {
		fmt.Fprintf(os.Stderr, "Reranking failed (%s); showing %s order\n", resp.Rerank.Fallback, mode)
	}

	if searchSort == "date" {
		sortSemanticResultsByDate(resp.Results)
	}

	if strings.TrimSpace(queryStr) != "" && len(resp.Results) == 0 {
		defer reportSuccessfulCLIAction(cmd, s, "search_empty", "search_type", kind, &result)
	}
	if searchJSON {
		return outputHybridResultsJSON(resp, explain)
	}
	defer func() {
		for _, hint := range semanticMoreResultsHints(resp) {
			_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "Hint: "+hint["message"])
		}
	}()
	for i, r := range resp.Results {
		resp.Results[i].SentAt = textutil.InDisplayZone(r.SentAt, r.Message.MessageType, dayLocation(state))
	}
	return outputHybridResultsTable(resp, explain)
}

func outputHybridResultsTable(resp *daemonclient.CLIHybridSearch, explain bool) error {
	if len(resp.Results) == 0 {
		fmt.Println("No messages found.")
		fmt.Printf("\nGeneration #%d (%s, fingerprint=%q)\n",
			resp.Generation.ID, resp.Generation.State, resp.Generation.Fingerprint)
		outputHybridTimings(resp, explain)
		return nil
	}

	reranked := resp.Rerank != nil && resp.Rerank.Applied
	if err := writeHybridResultsTable(os.Stdout, resp.Results, explain); err != nil {
		return err
	}
	fmt.Printf("\n%s (generation #%d %s, fingerprint=%q)\n",
		formatShowingResults(len(resp.Results)), resp.Generation.ID, resp.Generation.State, resp.Generation.Fingerprint)
	if reranked {
		fmt.Printf("Reranked the top %d with %s\n", resp.Rerank.Candidates, resp.Rerank.Model)
	}
	outputHybridTimings(resp, explain)
	return nil
}

func writeHybridResultsTable(out io.Writer, results []daemonclient.CLIHybridSearchResult, explain bool) error {
	return writeHybridResultsTableWidth(out, results, explain, searchTableTerminalWidth(out))
}

func writeHybridResultsTableWidth(out io.Writer, results []daemonclient.CLIHybridSearchResult, explain bool, width int) error {
	reranked := slices.ContainsFunc(results, func(r daemonclient.CLIHybridSearchResult) bool { return r.RerankScore != nil })
	headers := []string{"ID", "DATE", "FROM", "SUBJECT"}
	if explain {
		if reranked {
			headers = append(headers, "RERANK")
		}
		headers = append(headers, "RRF", "BM25", "VEC")
	}
	states := searchTableStates(len(results), func(i int) ([]string, bool) { return results[i].Message.Labels, results[i].Message.IsDraft })
	if states != nil {
		headers = append(headers, "STATE")
	}
	if searchShowSnippet {
		headers = append(headers, "SNIPPET")
	}
	rows := make([][]searchTableCell, 0, len(results))
	for i, r := range results {
		from := r.FromEmail
		if strings.TrimSpace(from) == "" {
			from = summaryFromDisplay(r.Message)
		}
		subject := searchTableCell{text: summaryTableText(r.Subject, r.Message.Snippet)}
		if r.SubjectBoosted {
			subject.marker = " *"
		}
		row := []searchTableCell{
			{text: strconv.FormatInt(r.ID, 10)},
			{text: formatSummaryDate(r.SentAt)},
			{text: normalizeSearchTableText(from)},
			subject,
		}
		if explain {
			if reranked {
				row = append(row, searchTableCell{text: formatOptionalScorePtr(r.RerankScore)})
			}
			row = append(row,
				searchTableCell{text: formatOptionalScorePtr(r.RRFScore)},
				searchTableCell{text: formatOptionalScorePtr(r.BM25Score)},
				searchTableCell{text: formatOptionalScorePtr(r.VectorScore)},
			)
		}
		if states != nil {
			row = append(row, searchTableCell{text: states[i]})
		}
		if searchShowSnippet {
			row = append(row, searchTableCell{text: searchSnippetText(r.Message.Snippet)})
		}
		rows = append(rows, row)
	}
	return writeSearchTable(out, headers, rows, width)
}

func outputHybridTimings(resp *daemonclient.CLIHybridSearch, explain bool) {
	if !explain {
		return
	}
	if resp.Accelerator != "" {
		fmt.Printf("Accelerator: %s\n", resp.Accelerator)
	}
	fmt.Printf("Timings: total=%dms query_embedding=%dms retrieval=%dms hydration=%dms",
		resp.TookMS, resp.Timings.QueryEmbeddingMS, resp.Timings.RetrievalMS, resp.Timings.HydrationMS)
	if resp.Rerank != nil {
		fmt.Printf(" rerank=%dms", resp.Timings.RerankMS)
	}
	fmt.Println()
}

func outputHybridResultsJSON(resp *daemonclient.CLIHybridSearch, explain bool) error {
	rows := make([]map[string]any, len(resp.Results))
	for i, r := range resp.Results {
		row := map[string]any{
			"is_draft":            r.Message.IsDraft,
			"id":                  r.ID,
			"subject":             r.Subject,
			"from_email":          r.FromEmail,
			"sent_at":             r.SentAt.Format(time.RFC3339Nano),
			"boosted":             r.SubjectBoosted,
			"conversation_id":     r.Message.ConversationID,
			"snippet":             r.Message.Snippet,
			"hidden_text_present": r.Message.HiddenTextPresent,
		}
		if r.Message.MessageType != "" {
			row["message_type"] = r.Message.MessageType
		}
		if r.AttachmentCount != nil {
			row["attachment_count"] = *r.AttachmentCount
		}
		if r.Message.AttachmentNames != nil {
			row["attachment_names"] = r.Message.AttachmentNames
		}
		if r.Message.WebURL != "" {
			row["web_url"] = r.Message.WebURL
		}
		if r.RRFScore != nil && !math.IsNaN(*r.RRFScore) {
			row["rrf_score"] = *r.RRFScore
		}
		if r.RerankScore != nil {
			row["rerank_score"] = *r.RerankScore
		}
		if explain && r.BM25Score != nil && !math.IsNaN(*r.BM25Score) {
			row["bm25_score"] = *r.BM25Score
		}
		if explain && r.VectorScore != nil && !math.IsNaN(*r.VectorScore) {
			row["vector_score"] = *r.VectorScore
		}
		rows[i] = row
	}
	output := map[string]any{
		"generation": map[string]any{
			"id":          resp.Generation.ID,
			"model":       resp.Generation.Model,
			"dimension":   resp.Generation.Dimension,
			"fingerprint": resp.Generation.Fingerprint,
			"state":       resp.Generation.State,
		},
		"pool_saturated": resp.PoolSaturated,
		"returned_count": resp.ReturnedCount,
		"took_ms":        resp.TookMS,
		"timings":        resp.Timings,
		"results":        rows,
	}
	if resp.Accelerator != "" {
		output["accelerator"] = resp.Accelerator
	}
	if resp.Rerank != nil {
		output["rerank"] = resp.Rerank
	}
	if hints := semanticMoreResultsHints(resp); len(hints) > 0 {
		output["hints"] = hints
	}
	return printJSON(output)
}

func formatOptionalScorePtr(v *float64) string {
	if v == nil || math.IsNaN(*v) {
		return "-"
	}
	return fmt.Sprintf("%.4f", *v)
}

func sortSemanticResultsByDate(results []daemonclient.CLIHybridSearchResult) {
	slices.SortStableFunc(results, func(a, b daemonclient.CLIHybridSearchResult) int {
		if order := b.SentAt.Compare(a.SentAt); order != 0 {
			return order
		}
		if a.ID < b.ID {
			return -1
		}
		if a.ID > b.ID {
			return 1
		}
		return 0
	})
}

func semanticMoreResultsHints(resp *daemonclient.CLIHybridSearch) []map[string]string {
	if resp.HasMore {
		return []map[string]string{{"code": "more_available", "message": "more messages match; raise --limit"}}
	}
	if resp.RankingLimitReached > 0 {
		message := fmt.Sprintf("semantic result limit reached; raise vector.search.max_page_size_hybrid above %d", resp.RankingLimitReached)
		if resp.CandidateLimitReached > 0 {
			message += fmt.Sprintf(" and vector.search.k_per_signal above %d", resp.CandidateLimitReached)
		}
		message += " on the server and restart it, then raise --limit"
		return []map[string]string{{
			"code":    "ranking_limit_reached",
			"message": message,
		}}
	}
	if resp.CandidateLimitReached > 0 {
		return []map[string]string{{"code": "candidate_limit_reached", "message": fmt.Sprintf("more messages match; raise vector.search.k_per_signal above %d on the server and restart it, then raise --limit", resp.CandidateLimitReached)}}
	}
	return nil
}
