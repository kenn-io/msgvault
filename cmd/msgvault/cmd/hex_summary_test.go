package cmd

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/msgvault/internal/hex"
)

func TestHexSummaryNamesMeetingsNotArchivedInFull(t *testing.T) {
	check := assert.New(t)
	var out bytes.Buffer
	writeHexIssues(&out, &hex.ImportSummary{Warnings: 4, Issues: []hex.Issue{
		{Meeting: "2026-10-15-a", Problem: hex.ProblemTranscriptUnreadable},
		{Meeting: "2026-10-15-b", Problem: hex.ProblemTranscriptPartial},
		{Meeting: "2026-10-15-c", Problem: hex.ProblemKeptArchivedCopy},
		{Meeting: "bad\x1bname", Problem: hex.ProblemNotesFileUnreadable},
	}})
	check.Equal(`  Meetings not archived in full: 4
    "2026-10-15-a": transcript unreadable; skipped this run
    "2026-10-15-b": some transcript lines unreadable; the rest archived
    "2026-10-15-c": Hex's copy is incomplete; the earlier archived copy is kept
    "bad\x1bname": notes file unreadable; archived without its current text
  1 skipped this run; the archive has at most an older copy of each. Keep their Hex folders, or raise Hex's Keep meetings, until a sync captures them.
`, out.String())

	out.Reset()
	writeHexIssues(&out, &hex.ImportSummary{})
	check.Empty(out.String(), "a clean sync prints nothing extra")

	out.Reset()
	many := &hex.ImportSummary{}
	for i := range 25 {
		many.Issues = append(many.Issues, hex.Issue{Meeting: fmt.Sprintf("m%02d", i), Problem: hex.ProblemTranscriptPartial})
	}
	writeHexIssues(&out, many)
	check.Contains(out.String(), `"m19"`)
	check.NotContains(out.String(), `"m20"`)
	check.Contains(out.String(), "    ... and 5 more\n")
	check.NotContains(out.String(), "skipped this run;")
}

func TestScheduledHexSyncLogsMeetingsNotArchivedInFull(t *testing.T) {
	check := assert.New(t)
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	logHexIssues(log, "recorder", &hex.ImportSummary{})
	logHexIssues(log, "recorder", nil)
	check.Empty(buf.String(), "a clean scheduled sync logs nothing")
	logHexIssues(log, "recorder", &hex.ImportSummary{Issues: []hex.Issue{{Meeting: "m1", Problem: hex.ProblemMetadataUnreadable}}})
	check.Contains(buf.String(), "level=WARN")
	check.Contains(buf.String(), "source=recorder")
	check.Contains(buf.String(), `\"m1\": meeting details unreadable; skipped this run`)
	check.Contains(buf.String(), "Keep their Hex folders")
}

func TestFailedHexSyncStillNamesMeetingsNotArchivedInFull(t *testing.T) {
	check := assert.New(t)
	var out bytes.Buffer
	summary := &hex.ImportSummary{Issues: []hex.Issue{{Meeting: "m1", Problem: hex.ProblemTranscriptUnreadable}}}
	writeFailedHexSync(&out, summary, nil)
	check.Empty(out.String(), "a successful sync leaves this to its summary")
	writeFailedHexSync(&out, summary, errors.New("hex meeting m2: disk full"))
	check.Contains(out.String(), `"m1": transcript unreadable; skipped this run`)
	check.Contains(out.String(), "Keep their Hex folders")
	check.NotContains(out.String(), "sync complete")
	out.Reset()
	writeFailedHexSync(&out, nil, errors.New("boom"))
	check.Empty(out.String())
}
