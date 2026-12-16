package cmd

import (
	"fmt"
	"io"
	"strconv"
	"strings"

	"go.kenn.io/msgvault/internal/query"
)

// writeConversationSearchTable renders hits for the terminal behind out.
func writeConversationSearchTable(out io.Writer, hits []query.ConversationHit) error {
	return writeConversationSearchTableWidth(out, hits, searchTableTerminalWidth(out))
}

// writeConversationSearchTableWidth renders one row per conversation as
//
//	ID  DATE  WITH  SUBJECT  MATCHES  [STATE]  SNIPPET
//
// where STATE appears only when a displayed message carries a system label
// (see searchTableStates), and ends with a blank line and the conversation count. WITH lists the
// senders and To/Cc recipients of the matching messages, so it is not headed
// FROM. Columns 2 and 3 are the flexible ones in writeSearchTable and clip to
// at least 4 and 7 cells, so their headers must not be wider than that.
// MATCHES and STATE are fixed and SNIPPET shrinks. Width 0 means the writer is not a
// terminal and every cell stays complete.
func writeConversationSearchTableWidth(out io.Writer, hits []query.ConversationHit, width int) error {
	if len(hits) == 0 {
		if _, err := fmt.Fprintln(out, "No conversations found."); err != nil {
			return fmt.Errorf("write search result count: %w", err)
		}
		return nil
	}
	headers := []string{"ID", "DATE", "WITH", "SUBJECT", "MATCHES"}
	// The displayed message's labels keep a draft from reading as a sent reply.
	states := searchTableStates(len(hits), func(i int) []string { return hits[i].Labels })
	if states != nil {
		headers = append(headers, "STATE")
	}
	headers = append(headers, "SNIPPET")
	rows := make([][]searchTableCell, 0, len(hits))
	for i, hit := range hits {
		date := "undated"
		if !hit.NewestMatchAt.IsZero() {
			date = hit.NewestMatchAt.Format("2006-01-02")
		}
		snippet := searchSnippetText(hit.MatchSnippet)
		if snippet == "" {
			snippet = searchSnippetText(hit.Snippet)
		}
		row := []searchTableCell{
			{text: strconv.FormatInt(hit.ID, 10)},
			{text: date},
			{text: normalizeSearchTableText(strings.Join(hit.Participants, ", "))},
			{text: conversationSubjectText(hit)},
			{text: strconv.FormatInt(hit.MatchedCount, 10)},
		}
		if states != nil {
			row = append(row, searchTableCell{text: states[i]})
		}
		rows = append(rows, append(row, searchTableCell{text: snippet}))
	}
	if err := writeSearchTable(out, headers, rows, width); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(out, "\n%s\n", formatShowingCount(len(hits), "conversation", "conversations")); err != nil {
		return fmt.Errorf("write search result count: %w", err)
	}
	return nil
}

// conversationSubjectText is the SUBJECT cell: Subject, else ConversationTitle,
// else Snippet, normalized with normalizeSearchTableText.
func conversationSubjectText(hit query.ConversationHit) string {
	for _, text := range []string{hit.Subject, hit.ConversationTitle, hit.Snippet} {
		if text = normalizeSearchTableText(text); text != "" {
			return text
		}
	}
	return ""
}
