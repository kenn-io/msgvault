package freshness

import (
	"fmt"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/imap"
	"go.kenn.io/msgvault/internal/textutil"
	"go.kenn.io/msgvault/pkg/client/generated"
)

// WriteWarnings reports gaps in the archive and in the scan as terminal text.
// age words how long ago an account last synced.
func WriteWarnings(sb *strings.Builder, result generated.LoopListResponse, now time.Time, age func(time.Duration) string) {
	skipped := result.SkippedUnparseable
	switch {
	case skipped == 1:
		sb.WriteString("1 stored message could not be read, so a reply in it may have settled a loop.\n")
	case skipped > 1:
		fmt.Fprintf(sb, "%d stored messages could not be read, so a reply in one may have settled a loop.\n", skipped)
	}
	if result.CoverageIncomplete {
		fmt.Fprint(sb, "More history remains. Run the list again to continue checking.\n")
	}
	if result.BehindSourcesUnknown {
		sb.WriteString("Couldn't read when accounts last synced, so newer messages may be missing.\n")
	}
	if len(result.BehindSources) == 0 {
		return
	}
	n := len(result.BehindSources)
	accounts := "accounts"
	if n == 1 {
		accounts = "account"
	}
	fmt.Fprintf(sb, "Newer messages may be missing from %d %s:\n", n, accounts)
	rows := textutil.NewTableWriter(sb)
	clean := func(s string) string { return strings.ReplaceAll(textutil.SanitizeTerminal(s), "\t", " ") }
	for _, src := range result.BehindSources {
		address := src.Identifier
		if src.SourceType == "imap" {
			if parsed, err := imap.ParseIdentifier(address); err == nil && parsed.Username != "" {
				address = parsed.Username
			}
		}
		name, detail := clean(address), clean(src.SourceType)
		if src.DisplayName != nil {
			if display := clean(*src.DisplayName); display != "" && display != name {
				detail += ", " + name
				name = display
			}
		}
		synced := "never synced"
		if src.LastSyncedAt != nil {
			synced = "last synced " + age(now.Sub(*src.LastSyncedAt)) + " ago"
		}
		_, _ = fmt.Fprintf(rows, "  %s (%s)\t%s\t%s\n", name, detail, synced, clean(src.Hint))
	}
	_ = rows.Flush() // strings.Builder cannot fail.
}
