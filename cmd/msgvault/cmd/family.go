package cmd

import (
	"errors"
	"fmt"
	"io"
	"strconv"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/clioutput"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/textutil"
)

func newFamilyCmd() *cobra.Command {
	parent := &cobra.Command{Use: "family", Short: "Read an email's related copies"}
	parent.AddCommand(newFamilyShowCmd())
	return parent
}

func newFamilyShowCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use: "show <id>", Short: "Show an email's copies, replies and forwards",
		Long: `Show the other archived copies of an email, its replies and its forwards in
other accounts and conversations. Each row names the account, whether it sent
or received the copy, and how the messages are related.

Relations come from Message-ID, In-Reply-To, References and attached-original
headers, plus the Gmail or Google Groups threads of the email and its exact
copies. A copy that hasn't been indexed yet may have relations this output
cannot show; sync, or run repair-derived, to index it. A copy whose original
message isn't stored, or is stored in a format that can't be read, says so, and
storing the message again clears it. A copy whose headers couldn't be read stays
marked, and indexing again won't change that. A copy with no stored Message-ID
says so; replies that name it cannot find it.

A note on stderr counts messages shown that still need indexing. If only other
archived emails need indexing, the note explains that they may be related.
Rows are in ascending message ID order, and the row marked "this message" is
the email you gave. The lookup stops at 500 emails or 5,000 identifiers and
says which on stderr.

Examples:
  msgvault family show 123
  msgvault family show 123 --json`,
		Args: cobra.ExactArgs(1),
	}
	clioutput.BindResult(cmd, func(cmd *cobra.Command, args []string) (*store.EmailFamily, error) {
		id, err := strconv.ParseInt(args[0], 10, 64)
		if err != nil || id < 1 {
			return nil, usageErr(cmd, errors.New("message ID must be a positive archive ID"))
		}
		client, _, err := OpenHTTPStore(cmd.Context())
		if err != nil {
			return nil, fmt.Errorf("open store: %w", err)
		}
		defer func() { _ = client.Close() }()
		family, err := client.EmailFamilyContext(cmd.Context(), id)
		if err != nil {
			return nil, fmt.Errorf("get related copies: %w", err)
		}
		return family, nil
	}, clioutput.WriteIndentedJSON, func(w io.Writer, family *store.EmailFamily) error {
		return writeRelatedCopies(w, cmd.ErrOrStderr(), family)
	})
	cmd.Flags().Lookup(flagJSON).Usage = "Output the full response as JSON"
	return cmd
}

func init() { rootCmd.AddCommand(newFamilyCmd()) }

// relatedUnreadableLabel names why a copy's identifiers are incomplete.
func relatedUnreadableLabel(outcome string) string {
	switch outcome {
	case "missing_raw":
		return "original message not stored"
	case "unsupported_raw":
		return "stored format not readable"
	case "missing_message_id":
		return "no stored Message-ID"
	}
	return "headers not fully read"
}

var relatedEvidenceLabels = map[string]string{
	store.EmailFamilyEvidenceAnchor:            "this message",
	store.EmailFamilyEvidenceCopy:              "same message",
	store.EmailFamilyEvidenceReply:             "reply",
	store.EmailFamilyEvidenceRepliedTo:         "replied to",
	store.EmailFamilyEvidenceForward:           "forwarded",
	store.EmailFamilyEvidenceForwardedOriginal: "forwarded original",
	store.EmailFamilyEvidenceReferences:        "shared references",
	store.EmailFamilyEvidenceIndirect:          "through another copy",
	store.EmailFamilyEvidenceThread:            "same conversation",
}

func relatedDirection(member store.EmailFamilyMember) string {
	switch {
	case member.Draft:
		return "draft"
	case member.AccountPath == "sent":
		return "sent"
	case member.AccountPath == "inbound":
		return "received"
	}
	return "-"
}

func writeRelatedCopies(out, errOut io.Writer, family *store.EmailFamily) error {
	if _, err := fmt.Fprintf(out, "Message %d: %d related copies\n", family.AnchorMessageID, len(family.Members)-1); err != nil {
		return fmt.Errorf("write related copies: %w", err)
	}
	pending, unreadable := 0, 0
	for _, member := range family.Members {
		account := member.AccountAddress
		if account == "" {
			account = member.SourceIdentifier
		}
		date := "undated"
		if member.SentAt != nil {
			date = member.SentAt.Format("2006-01-02 15:04:05Z07:00")
		}
		label := relatedEvidenceLabels[member.Evidence]
		if label == "" {
			label = member.Evidence
		}
		switch member.LinkageOutcome {
		case "complete":
		case "pending":
			pending++
			label += " (not indexed yet)"
		default:
			unreadable++
			label += " (" + relatedUnreadableLabel(member.LinkageOutcome) + ")"
		}
		if _, err := fmt.Fprintf(out, "%d\tAccount: %s\t%s\t%s\t%s\t%s\n", member.MessageID,
			textutil.SanitizeTerminal(account), relatedDirection(member), date, label, textutil.SanitizeTerminal(member.Subject)); err != nil {
			return fmt.Errorf("write related copies: %w", err)
		}
	}
	if pending > 0 {
		if _, err := fmt.Fprintf(errOut, "Awaiting indexing: %d of %d messages shown. Related emails may be missing. Sync or run repair-derived, then retry.\n", pending, len(family.Members)); err != nil {
			return fmt.Errorf("write related copies: %w", err)
		}
	}
	if unreadable > 0 {
		if _, err := fmt.Fprintf(errOut, "%d copies may have related emails this output cannot show\n", unreadable); err != nil {
			return fmt.Errorf("write related copies: %w", err)
		}
	}
	if family.PendingLinkage && pending == 0 {
		note := "Other archived emails are awaiting indexing and may be related."
		if unreadable == 0 {
			note = "All messages shown are indexed. " + note
		}
		if _, err := fmt.Fprintln(errOut, note); err != nil {
			return fmt.Errorf("write related copies: %w", err)
		}
	}
	if family.Truncated {
		limit := "Stopped at the 500-email limit; more related emails exist"
		if family.TruncatedReason == store.EmailFamilyLimitIdentifiers {
			limit = "Stopped at the 5,000-identifier limit; related emails may be missing"
		}
		if _, err := fmt.Fprintln(errOut, limit); err != nil {
			return fmt.Errorf("write related copies: %w", err)
		}
	}
	return nil
}
