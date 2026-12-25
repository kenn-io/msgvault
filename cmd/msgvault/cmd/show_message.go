package cmd

import (
	"bufio"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/textutil"
	"go.kenn.io/msgvault/internal/tui/render"
)

var (
	showMessageJSON        bool
	showMessageBodyOnly    bool
	showMessageStripQuoted bool
)

var showMessageCmd = &cobra.Command{
	Use:     "show-message <id>",
	Aliases: []string{"show"},
	Short:   "Show full message details",
	Long: `Show the complete details of a message by its internal ID or source ID.

Uses configured remote server or the local daemon by default.
Use --local to use the local daemon even when a remote is configured.

This command displays the full message including headers, body, labels,
and attachment information. Use --json for programmatic output, including
a web_url that opens the message in the selected daemon browser UI.

Use --body-only to print just body text. Add --strip-quoted to remove quoted
lines, complete single-line dated reply headers above them, and "-- " signatures.
Inline replies, uncertain wrapped headers, and complete URLs are preserved.
Only ">" quoting and English "On ... wrote:" headers are recognized; Outlook
"Original Message" blocks and other languages stay as written.
--strip-quoted also cleans body_text in JSON; the archived body and body_html
are unchanged. --body-only and --json cannot be combined.
Text output shows [attachment] at inline iMessage attachment markers; JSON keeps the markers.

Examples:
  msgvault show-message 12345
	msgvault show-message 18f0abc123def --json`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		id, err := resolveMessageIDArg(args[0])
		if err != nil {
			return validationErr(cmd, err)
		}
		return showHTTPMessage(cmd, id)
	},
}

// resolveMessageIDArg validates a positional message-reference argument for
// commands that accept either an internal numeric ID or a source message
// ID. Empty or whitespace-only input, and malformed numeric input such as
// "42.5" or "1e3", are rejected up front with a clear error so the user is not
// misled by a downstream "message not found". Any other non-empty value is
// forwarded unchanged (it may be a source ID like "18f0abc123def").
func resolveMessageIDArg(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("invalid message ID: %q (expected a number or source ID)", raw)
	}
	if _, intErr := strconv.ParseInt(trimmed, 10, 64); intErr != nil {
		if _, floatErr := strconv.ParseFloat(trimmed, 64); floatErr == nil {
			return "", fmt.Errorf("invalid message ID: %q (expected a whole number)", trimmed)
		}
	}
	return trimmed, nil
}

func showHTTPMessage(cmd *cobra.Command, idStr string) (result error) {
	s, _, err := OpenHTTPStore(cmd.Context())
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer func() { _ = s.Close() }()
	defer reportSuccessfulCLIAction(cmd, s, "message_opened", "", "", &result)

	msg, err := s.GetCLIMessage(cmd.Context(), idStr)
	if errors.Is(err, store.ErrMessageNotFound) {
		return notFoundMessageErr(idStr)
	}
	if err != nil {
		return fmt.Errorf("get message: %w", err)
	}
	if msg == nil {
		return notFoundMessageErr(idStr)
	}

	if showMessageJSON {
		return outputMessageJSON(cmd.OutOrStdout(), msg)
	}
	if msg.HiddenTextPresent {
		_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "Warning: this message's HTML may hide text.")
	}
	return outputMessageText(cmd.OutOrStdout(), msg)
}

func outputMessageText(w io.Writer, msg *query.MessageDetail) error {
	output := bufio.NewWriter(w)
	body, hasBody := messageTextBody(msg, showMessageStripQuoted)
	if showMessageBodyOnly {
		_, _ = fmt.Fprintln(output, textutil.SanitizeTerminalMultiline(body))
		if err := output.Flush(); err != nil {
			return fmt.Errorf("write message: %w", err)
		}
		return nil
	}
	// Header section
	_, _ = fmt.Fprintln(output, "═══════════════════════════════════════════════════════════════════════════════")
	_, _ = fmt.Fprintf(output, "Message ID: %d (Source ID: %s)\n", msg.ID, textutil.SanitizeTerminal(msg.SourceMessageID))
	if msg.ReplyToMessageID != nil {
		_, _ = fmt.Fprintf(output, "In reply to: %d (show-message %d)\n", *msg.ReplyToMessageID, *msg.ReplyToMessageID)
	}
	if msg.RelatedMessageID != nil {
		_, _ = fmt.Fprintf(output, "Related message: %d (show-message %d)\n", *msg.RelatedMessageID, *msg.RelatedMessageID)
	}
	for _, id := range msg.LinkedMessageIDs {
		_, _ = fmt.Fprintf(output, "Linked message: %d (show-message %d)\n", id, id)
	}
	_, _ = fmt.Fprintln(output, "───────────────────────────────────────────────────────────────────────────────")

	// From
	if len(msg.From) > 0 {
		_, _ = fmt.Fprintf(output, "From:    %s\n", render.FormatAddresses(msg.From))
	}

	// To
	if len(msg.To) > 0 {
		_, _ = fmt.Fprintf(output, "To:      %s\n", render.FormatAddresses(msg.To))
	}

	// CC
	if len(msg.Cc) > 0 {
		_, _ = fmt.Fprintf(output, "Cc:      %s\n", render.FormatAddresses(msg.Cc))
	}

	// BCC
	if len(msg.Bcc) > 0 {
		_, _ = fmt.Fprintf(output, "Bcc:     %s\n", render.FormatAddresses(msg.Bcc))
	}

	// Subject
	_, _ = fmt.Fprintf(output, "Subject: %s\n", textutil.SanitizeTerminal(msg.Subject))

	// Date
	_, _ = fmt.Fprintf(output, "Date:    %s\n", textutil.FormatMessageDate(msg.SentAt, time.RFC1123))

	writeCalendarLines(output, msg.Calendar)

	// Size
	_, _ = fmt.Fprintf(output, "Size:    %s\n", formatSize(msg.SizeEstimate))

	// Labels
	if len(msg.Labels) > 0 {
		_, _ = fmt.Fprintf(output, "Labels:  %s\n", textutil.SanitizeTerminal(strings.Join(msg.Labels, ", ")))
	}
	if marks := messageStateMarks(msg); len(marks) > 0 {
		_, _ = fmt.Fprintf(output, "Status:  %s\n", strings.Join(marks, ", "))
	}
	if msg.DeletedAt != nil {
		_, _ = fmt.Fprintf(output, "Deleted from source: %s\n", msg.DeletedAt.UTC().Format(time.RFC3339))
	}

	// Reactions
	if len(msg.Reactions) > 0 {
		_, _ = fmt.Fprintf(output, "\nReactions:\n  %s\n", formatReactions(msg.Reactions))
	}

	// Attachments
	if len(msg.Attachments) > 0 {
		_, _ = fmt.Fprintln(output, "\nAttachments:")
		for _, att := range msg.Attachments {
			filename := textutil.SanitizeTerminal(att.Filename)
			if att.URL != "" {
				_, _ = fmt.Fprintf(output, "  • %s (%s, link) %s\n", filename, textutil.SanitizeTerminal(att.MimeType), textutil.SanitizeTerminal(att.URL))
			} else {
				_, _ = fmt.Fprintf(output, "  • %s (%s, %s)\n", filename, textutil.SanitizeTerminal(att.MimeType), formatSize(att.Size))
			}
			for _, ref := range att.Docbank {
				_, _ = fmt.Fprintf(output, "    Docbank node %d (%s)\n", ref.NodeID, textutil.SanitizeTerminal(ref.Endpoint+ref.Folder))
			}
		}
	}

	if len(msg.RawVersions) > 0 {
		_, _ = fmt.Fprintln(output, "\nEarlier versions:")
		for _, version := range msg.RawVersions {
			_, _ = fmt.Fprintf(output, "  • replaced %s (%s)\n",
				version.ReplacedAt.UTC().Format(time.RFC3339), textutil.SanitizeTerminal(version.RawFormat))
		}
	}

	// Body
	_, _ = fmt.Fprintln(output, "\n═══════════════════════════════════════════════════════════════════════════════")
	if hasBody {
		_, _ = fmt.Fprintln(output, textutil.SanitizeTerminalMultiline(body))
	} else if msg.Snippet != "" {
		_, _ = fmt.Fprintf(output, "[No body text available. Snippet: %s]\n", textutil.SanitizeTerminal(body))
	} else {
		_, _ = fmt.Fprintln(output, "[No body content available]")
	}
	_, _ = fmt.Fprintln(output, "═══════════════════════════════════════════════════════════════════════════════")

	if err := output.Flush(); err != nil {
		return fmt.Errorf("write message: %w", err)
	}
	return nil
}

// writeCalendarLines prints a calendar event's state, skipping fields the
// stored event does not carry.
func writeCalendarLines(w io.Writer, calendar *store.CalendarProjection) {
	if calendar == nil {
		return
	}
	line := func(label string, value *string) {
		if value != nil && *value != "" {
			_, _ = fmt.Fprintf(w, "%-9s%s\n", label, textutil.SanitizeTerminal(*value))
		}
	}
	line("Status:", calendar.Status)
	start, end := calendar.Start, calendar.End
	if calendar.AllDay != nil && *calendar.AllDay {
		if start != nil && end != nil {
			if last, ok := store.AllDayLastDate(*start, *end); ok {
				end = &last
			}
		}
		if start != nil {
			start = new(*start + " (all day)")
		}
		if end != nil {
			end = new(*end + " (all day)")
		}
	}
	line("Start:", start)
	line("End:", end)
	line("Zone:", calendar.TimeZone)
}

// messageStateMarks lists the states that show and show-thread both name.
func messageStateMarks(msg *query.MessageDetail) []string {
	var marks []string
	if msg.IsDraft {
		marks = append(marks, "DRAFT")
	}
	if msg.IsEdited {
		marks = append(marks, "edited")
	}
	return marks
}

func formatReactions(reactions []store.MessageReaction) string {
	values := make([]string, len(reactions))
	for i, reaction := range reactions {
		values[i] = textutil.SanitizeTerminal(reaction.Value)
	}
	return strings.Join(values, " ")
}

func messageJSONValue(msg *query.MessageDetail) map[string]any {
	// Build address arrays
	fromAddrs := make([]map[string]string, len(msg.From))
	for i, addr := range msg.From {
		fromAddrs[i] = map[string]string{keyEmail: addr.Email, "name": addr.Name}
	}
	toAddrs := make([]map[string]string, len(msg.To))
	for i, addr := range msg.To {
		toAddrs[i] = map[string]string{keyEmail: addr.Email, "name": addr.Name}
	}
	ccAddrs := make([]map[string]string, len(msg.Cc))
	for i, addr := range msg.Cc {
		ccAddrs[i] = map[string]string{keyEmail: addr.Email, "name": addr.Name}
	}
	bccAddrs := make([]map[string]string, len(msg.Bcc))
	for i, addr := range msg.Bcc {
		bccAddrs[i] = map[string]string{keyEmail: addr.Email, "name": addr.Name}
	}

	// Build attachment array
	attachments := make([]map[string]any, len(msg.Attachments))
	for i, att := range msg.Attachments {
		attachments[i] = map[string]any{
			"id":           att.ID,
			"filename":     att.Filename,
			"mime_type":    att.MimeType,
			"size":         att.Size,
			"content_hash": att.ContentHash,
		}
		if len(att.Docbank) > 0 {
			attachments[i]["docbank"] = att.Docbank
		}
		if att.URL != "" {
			attachments[i]["url"] = att.URL
		}
	}

	output := map[string]any{
		"is_draft":               msg.IsDraft,
		"is_edited":              msg.IsEdited,
		"reactions":              msg.Reactions,
		"id":                     msg.ID,
		"source_message_id":      msg.SourceMessageID,
		"rfc822_message_id":      msg.RFC822MessageID,
		"conversation_id":        msg.ConversationID,
		"source_conversation_id": msg.SourceConversationID,
		"subject":                msg.Subject,
		"snippet":                msg.Snippet,
		"sent_at":                msg.SentAt.Format(time.RFC3339Nano),
		"size_estimate":          msg.SizeEstimate,
		"has_attachments":        msg.HasAttachments,
		"from":                   fromAddrs,
		"to":                     toAddrs,
		"cc":                     ccAddrs,
		"bcc":                    bccAddrs,
		"labels":                 msg.Labels,
		"attachments":            attachments,
		"body_text":              msg.BodyText,
		"body_html":              msg.BodyHTML,
		"hidden_text_present":    msg.HiddenTextPresent,
	}

	if msg.Calendar != nil {
		output["calendar"] = msg.Calendar
	}
	if msg.MessageType != "" {
		output["message_type"] = msg.MessageType
	}
	if msg.SenderAuth != nil {
		output["sender_auth"] = msg.SenderAuth
	}
	if len(msg.ImportedRecords) != 0 {
		output["imported_records"] = msg.ImportedRecords
	}
	if msg.SenderClass != "" {
		output["sender_class"] = msg.SenderClass
		output["sender_class_basis"] = msg.SenderClassBasis
	}
	if msg.SenderRelationship != "" {
		output["sender_relationship"] = msg.SenderRelationship
	}
	if msg.ReplyToMessageID != nil {
		output["reply_to_message_id"] = *msg.ReplyToMessageID
	}
	if msg.RelatedMessageID != nil {
		output["related_message_id"] = *msg.RelatedMessageID
	}
	if len(msg.LinkedMessageIDs) > 0 {
		output["linked_message_ids"] = msg.LinkedMessageIDs
	}
	if msg.WebURL != "" {
		output["web_url"] = msg.WebURL
	}
	if msg.ReceivedAt != nil {
		output["received_at"] = msg.ReceivedAt.Format(time.RFC3339)
	}
	if msg.DeletedAt != nil {
		output["deleted_from_source_at"] = msg.DeletedAt.UTC().Format(time.RFC3339)
	}

	return output
}

func outputMessageJSON(w io.Writer, msg *query.MessageDetail) error {
	if showMessageStripQuoted {
		msg = readableMessageDetail(msg)
	}
	enc := jsontext.NewEncoder(w, jsontext.WithIndent("  "))
	value := messageJSONValue(msg)
	if len(msg.RawVersions) > 0 {
		value["raw_versions"] = msg.RawVersions
	}
	return json.MarshalEncode(enc, value, json.Deterministic(true))
}

func init() {
	rootCmd.AddCommand(showMessageCmd)
	showMessageCmd.Flags().BoolVar(&showMessageJSON, flagJSON, false, "Output as JSON")
	showMessageCmd.Flags().BoolVar(&showMessageBodyOnly, "body-only", false, "Print only the text body")
	showMessageCmd.Flags().BoolVar(&showMessageStripQuoted, "strip-quoted", false, "Remove quoted history and conventional signatures")
	showMessageCmd.MarkFlagsMutuallyExclusive("body-only", flagJSON)
}
