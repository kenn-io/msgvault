package hex

import (
	"context"
	"errors"
	"slices"
)

// Problem names why one Hex meeting was not archived in full. Issues carry
// the meeting's folder name and a Problem only, never transcript, notes or
// attendee content.
type Problem string

const (
	// ProblemMetadataUnreadable: the manifest is missing, unreadable or
	// invalid, so nothing from the meeting was archived.
	ProblemMetadataUnreadable Problem = "metadata_unreadable"
	// ProblemTranscriptUnreadable: the transcript file could not be read, so
	// nothing from the meeting was archived.
	ProblemTranscriptUnreadable Problem = "transcript_unreadable"
	// ProblemTranscriptPartial: some transcript lines could not be read; the
	// rest was archived.
	ProblemTranscriptPartial Problem = "transcript_partial"
	// ProblemKeptArchivedCopy: Hex's copy is less complete than the one
	// already archived, which msgvault kept instead.
	ProblemKeptArchivedCopy Problem = "kept_archived_copy"
	// ProblemNotesFileUnreadable: the Separate notes file could not be read;
	// the meeting was archived without its current text.
	ProblemNotesFileUnreadable Problem = "notes_file_unreadable"
	// ProblemNotSaved: the meeting was read but saving it failed or was
	// stopped, so this run archived nothing from it.
	ProblemNotSaved Problem = "not_saved"
)

// Issue is one meeting a sync could not archive in full.
type Issue struct {
	Meeting string
	Problem Problem
}

// Describe says what a Problem left unarchived, in a user's words.
func (p Problem) Describe() string {
	switch p {
	case ProblemMetadataUnreadable:
		return "meeting details unreadable; skipped this run"
	case ProblemTranscriptUnreadable:
		return "transcript unreadable; skipped this run"
	case ProblemTranscriptPartial:
		return "some transcript lines unreadable; the rest archived"
	case ProblemKeptArchivedCopy:
		return "Hex's copy is incomplete; the earlier archived copy is kept"
	case ProblemNotesFileUnreadable:
		return "notes file unreadable; archived without its current text"
	case ProblemNotSaved:
		return "could not be saved; skipped this run"
	}
	return string(p)
}

// Skipped reports whether this run archived nothing from the meeting.
func (p Problem) Skipped() bool {
	return p == ProblemMetadataUnreadable || p == ProblemTranscriptUnreadable || p == ProblemNotSaved
}

// notSaved records that a meeting's evidence never reached the archive this
// run, replacing issues that described what the archive would hold.
func (s *ImportSummary) notSaved(meeting string) {
	s.Issues = slices.DeleteFunc(s.Issues, func(issue Issue) bool { return issue.Meeting == meeting })
	s.Issues = append(s.Issues, Issue{meeting, ProblemNotSaved})
}

// cancelled reports whether err only says the run was stopped, which is not
// a meeting error. Every cause of a wrapped or joined error must be a stop,
// so a real failure that arrives alongside one still counts.
func cancelled(ctx context.Context, err error) bool {
	return ctx.Err() != nil && err != nil && onlyStops(err)
}

func onlyStops(err error) bool {
	//nolint:errorlint // Walks wrapped and joined errors explicitly.
	switch e := err.(type) {
	case interface{ Unwrap() []error }:
		causes := e.Unwrap()
		for _, cause := range causes {
			if cause != nil && !onlyStops(cause) {
				return false
			}
		}
		return len(causes) > 0
	case interface{ Unwrap() error }:
		if cause := e.Unwrap(); cause != nil {
			return onlyStops(cause)
		}
	}
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// keepSelectedIssues drops issues about meetings that --limit or --after left
// out of this run, whose archive state the run says nothing about. Meetings
// the scan could not read are always kept: they are what Hex may delete.
func (s *ImportSummary) keepSelectedIssues(selected map[string]bool) {
	s.Issues = slices.DeleteFunc(s.Issues, func(issue Issue) bool {
		return !issue.Problem.Skipped() && !selected[issue.Meeting]
	})
}

// keptArchivedCopy records that the earlier archived copy of a meeting was
// kept, replacing any partial-transcript issue, which no longer says what
// the archive holds.
func (s *ImportSummary) keptArchivedCopy(meeting string) {
	s.Warnings++
	s.Issues = slices.DeleteFunc(s.Issues, func(issue Issue) bool {
		return issue.Meeting == meeting && issue.Problem == ProblemTranscriptPartial
	})
	s.Issues = append(s.Issues, Issue{meeting, ProblemKeptArchivedCopy})
}
