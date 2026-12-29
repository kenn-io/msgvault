package hex

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/hex/evidence"
	"go.kenn.io/msgvault/internal/meetingarchive"
	"go.kenn.io/msgvault/internal/meetingcontent"
	"go.kenn.io/msgvault/internal/meetingimport"
	"go.kenn.io/msgvault/internal/scheduler/syncattempt"
	"go.kenn.io/msgvault/internal/store"
)

// trackNotesFile records path in the meeting's manifest as Hex's Separate
// notes file does, with notes_export_removed when removed is set.
func trackNotesFile(t *testing.T, dir, path string, removed bool) {
	t.Helper()
	manifestPath := filepath.Join(dir, "manifest.json")
	data, err := os.ReadFile(manifestPath)
	require.NoError(t, err)
	quoted, err := json.Marshal(path)
	require.NoError(t, err)
	fields := `"notes_export_path":` + string(quoted) + `,"notes_export_sha256":"abc",`
	if removed {
		fields += `"notes_export_removed":true,`
	}
	updated := strings.Replace(string(data), `"export_path":`, fields+`"export_path":`, 1)
	require.NotEqual(t, string(data), updated)
	require.NoError(t, os.WriteFile(manifestPath, []byte(updated), 0600))
}

func TestSeparateNotesFileIsArchived(t *testing.T) {
	for _, remote := range []bool{false, true} {
		t.Run(map[bool]string{false: "local", true: "remote"}[remote], func(t *testing.T) {
			check := assert.New(t)
			must := require.New(t)

			st, imp, opts := importFixture(t)
			exports := t.TempDir()
			notesPath := filepath.Join(exports, "2026-10-15 1418 Design sync.notes.md")
			must.NoError(os.WriteFile(notesPath, []byte("# Design sync\n\nHex summary.\n\nMy own follow-up: call the vendor.\n"), 0600))
			dir := fixtureMeeting(t, opts.MeetingsDir, "with-notes", "complete")
			fixtureTranscript(t, dir)
			trackNotesFile(t, dir, notesPath, false)

			source := meetingimport.Source{Identifier: opts.Identifier, AccountEmail: opts.AccountEmail}
			_, err := imp.ImportRemote(t.Context(), RemoteRequest{Action: "register", Source: source})
			must.NoError(err)
			sync := func() *ImportSummary {
				var sum *ImportSummary
				if remote {
					sum, err = ScanRemote(t.Context(), opts, imp.ImportRemote)
				} else {
					sum, err = imp.Import(t.Context(), opts)
				}
				must.NoError(err)
				return sum
			}
			packet := func(id int64) string {
				ids := []int64{id}
				p, err := st.GetMeetingContextContext(t.Context(), store.MeetingQueryScope{MessageIDs: &ids}, meetingcontent.PacketOptions{Format: meetingcontent.FormatJSON, MaxBytes: 100000})
				must.NoError(err)
				return p.Content
			}

			sum := sync()
			check.Zero(sum.Warnings)
			id := messageID(t, st, sum.SourceID, "with-notes")
			message, err := st.GetMessage(id)
			must.NoError(err)
			check.Contains(message.Body, "Notes file:\n# Design sync\n\nHex summary.\n\nMy own follow-up: call the vendor.")
			check.Contains(packet(id), "call the vendor")
			raw, err := st.GetMessageRaw(id)
			must.NoError(err)
			check.NotContains(string(raw), exports, "the notes file's path stays on the recorder")
			_, total, err := st.SearchMessagesContext(t.Context(), "vendor", 0, 10)
			must.NoError(err)
			check.Equal(int64(1), total, "the notes file's text is searchable")

			// The person edits the notes file in their meetings folder.
			must.NoError(os.WriteFile(notesPath, []byte("# Design sync\n\nRewritten by hand: ship Friday.\n"), 0600))
			sync()
			message, err = st.GetMessage(id)
			must.NoError(err)
			check.Contains(message.Body, "Rewritten by hand: ship Friday.")
			check.NotContains(message.Body, "call the vendor")
			check.Contains(packet(id), "ship Friday")

			// A notes file deleted outside Hex keeps the archived copy.
			must.NoError(os.Remove(notesPath))
			sum = sync()
			check.Zero(sum.Warnings)
			message, err = st.GetMessage(id)
			must.NoError(err)
			check.Contains(message.Body, "Rewritten by hand: ship Friday.")
		})
	}
}

func TestReaderNotesFileBoundaries(t *testing.T) {
	check := assert.New(t)
	must := require.New(t)

	root := t.TempDir()
	exports := t.TempDir()
	write := func(name, text string) string {
		path := filepath.Join(exports, name)
		must.NoError(os.WriteFile(path, []byte(text), 0600))
		return path
	}
	kept := write("Kept.notes.md", "Kept notes")
	removed := write("Removed.notes.md", "Removed notes")
	transcript := write("Other.transcript.md", "Transcript copy")
	oversized := write("Big.notes.md", strings.Repeat("x", evidence.MaxNotesFileBytes+1))
	notUTF8 := write("Binary.notes.md", "\xff\xfe")

	trackNotesFile(t, fixtureMeeting(t, root, "a-kept", "complete"), kept, false)
	trackNotesFile(t, fixtureMeeting(t, root, "b-removed", "complete"), removed, true)
	trackNotesFile(t, fixtureMeeting(t, root, "c-missing", "complete"), filepath.Join(exports, "Gone.notes.md"), false)
	trackNotesFile(t, fixtureMeeting(t, root, "d-not-notes", "complete"), transcript, false)
	trackNotesFile(t, fixtureMeeting(t, root, "e-relative", "complete"), "Kept.notes.md", false)
	trackNotesFile(t, fixtureMeeting(t, root, "f-oversized", "complete"), oversized, false)
	trackNotesFile(t, fixtureMeeting(t, root, "g-not-utf8", "complete"), notUTF8, false)
	fixtureMeeting(t, root, "h-untracked", "complete")
	warnings := int64(4)
	link := filepath.Join(exports, "Link.notes.md")
	if os.Symlink(transcript, link) == nil {
		trackNotesFile(t, fixtureMeeting(t, root, "i-symlink", "complete"), link, false)
		warnings++
	}

	reader, err := Open(t.Context(), root, true)
	must.NoError(err)
	defer func() { _ = reader.Close() }()
	scan, err := reader.ListMeetings(t.Context())
	must.NoError(err)
	check.Equal(warnings, scan.Warnings, "unreadable notes files warn; a removed or deleted one does not")
	for _, issue := range scan.Issues {
		check.Equal(ProblemNotesFileUnreadable, issue.Problem, issue.Meeting)
	}
	check.Len(scan.Issues, int(warnings))
	notes := map[string]string{}
	for _, m := range scan.Meetings {
		notes[m.Manifest.ID] = m.NotesFile
	}
	check.Equal("Kept notes", notes["a-kept"])
	for _, id := range []string{"b-removed", "c-missing", "d-not-notes", "e-relative", "f-oversized", "g-not-utf8", "h-untracked", "i-symlink"} {
		check.Empty(notes[id], id)
	}
	check.Len(scan.Meetings, int(warnings)+4, "a bad notes file never drops its meeting")
}

func TestNotesFileEvidenceValidation(t *testing.T) {
	m := evidence.Meeting{Manifest: evidence.Manifest{SchemaVersion: 1, ID: "x", Title: "t", Status: "complete", CreatedAtMS: 1790000000000}, TranscriptState: "missing"}
	m.NotesFile = "fine"
	require.NoError(t, m.Validate())
	m.NotesFile = "\xff"
	require.Error(t, m.Validate())
	m.NotesFile = strings.Repeat("x", evidence.MaxNotesFileBytes+1)
	require.Error(t, m.Validate())
}

func TestIssuesCoverOnlyMeetingsThisRunSelected(t *testing.T) {
	for _, remote := range []bool{false, true} {
		t.Run(map[bool]string{false: "local", true: "remote"}[remote], func(t *testing.T) {
			must := require.New(t)
			_, imp, opts := importFixture(t)
			fixtureTranscript(t, fixtureMeeting(t, opts.MeetingsDir, "a-selected", "complete"))
			partial := fixtureMeeting(t, opts.MeetingsDir, "b-beyond-limit", "complete")
			must.NoError(os.WriteFile(filepath.Join(partial, "transcript.ndjson"), []byte("{\"source\":\"system\",\"start_ms\":0,\"end_ms\":1000,\"text\":\"Readable\"}\ninvalid\n"), 0600))
			unreadable := fixtureMeeting(t, opts.MeetingsDir, "c-unreadable", "complete")
			must.NoError(os.Mkdir(filepath.Join(unreadable, "transcript.ndjson"), 0700))
			opts.Limit = 1
			_, err := imp.ImportRemote(t.Context(), RemoteRequest{Action: "register", Source: meetingimport.Source{Identifier: opts.Identifier, AccountEmail: opts.AccountEmail}})
			must.NoError(err)
			var sum *ImportSummary
			if remote {
				sum, err = ScanRemote(t.Context(), opts, imp.ImportRemote)
			} else {
				sum, err = imp.Import(t.Context(), opts)
			}
			must.NoError(err)
			assert.Equal(t, []Issue{{"c-unreadable", ProblemTranscriptUnreadable}}, sum.Issues,
				"a meeting --limit left out is not reported as archived; one Hex may delete still is")
		})
	}
}

func TestCancelledHexSyncsAreNotFailures(t *testing.T) {
	must := require.New(t)
	st, imp, opts := importFixture(t)
	for _, id := range []string{"a", "b"} {
		fixtureTranscript(t, fixtureMeeting(t, opts.MeetingsDir, id, "complete"))
	}
	for range 3 {
		ctx, cancel := context.WithCancel(t.Context())
		opts.Progress = func(string) { cancel() }
		_, err := imp.Import(ctx, opts)
		must.ErrorIs(err, context.Canceled)
	}
	runs, err := syncattempt.ListSourceFailureRuns(t.Context(), st.LoggedReader(), 1)
	must.NoError(err)
	assert.Empty(t, runs, "stopping a scan between meetings is an interruption, not a failure")
}

func TestUnsavedMeetingsAreReportedAsSkipped(t *testing.T) {
	check := assert.New(t)
	must := require.New(t)
	_, imp, opts := importFixture(t)
	partial := fixtureMeeting(t, opts.MeetingsDir, "a-partial", "complete")
	must.NoError(os.WriteFile(filepath.Join(partial, "transcript.ndjson"), []byte("{\"source\":\"system\",\"start_ms\":0,\"end_ms\":1000,\"text\":\"Readable\"}\ninvalid\n"), 0600))
	fixtureTranscript(t, fixtureMeeting(t, opts.MeetingsDir, "b-saved", "complete"))
	_, err := imp.ImportRemote(t.Context(), RemoteRequest{Action: "register", Source: meetingimport.Source{Identifier: opts.Identifier, AccountEmail: opts.AccountEmail}})
	must.NoError(err)

	rejected := func(ctx context.Context, r RemoteRequest) (RemoteResult, error) {
		if r.Meeting != nil && r.Meeting.Manifest.ID == "a-partial" {
			return RemoteResult{}, ErrRemoteRecordValidation
		}
		return imp.ImportRemote(ctx, r)
	}
	sum, err := ScanRemote(t.Context(), opts, rejected)
	must.ErrorIs(err, ErrRemoteRecordValidation)
	check.Equal([]Issue{{"a-partial", ProblemNotSaved}}, sum.Issues, "a meeting the daemon refused is not partly archived")
	check.Equal(int64(1), sum.Errors)

	ctx, cancel := context.WithCancel(t.Context())
	stopped := func(context.Context, RemoteRequest) (RemoteResult, error) {
		cancel()
		return RemoteResult{}, context.Canceled
	}
	opts.Full = true
	sum, err = ScanRemote(ctx, opts, stopped)
	must.ErrorIs(err, context.Canceled)
	check.Zero(sum.Errors, "stopping a sync is not a meeting error")
	check.Contains(sum.Issues, Issue{"a-partial", ProblemNotSaved})
}

func TestCancelledOnlyWhenTheRunWasStopped(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	assert.False(t, cancelled(ctx, context.Canceled), "a canceled error from a live run is a real failure")
	cancel()
	assert.True(t, cancelled(ctx, fmt.Errorf("upsert: %w", context.Canceled)))
	assert.False(t, cancelled(ctx, errors.New("disk full")))
	assert.True(t, cancelled(ctx, errors.Join(context.Canceled, fmt.Errorf("copy: %w", context.Canceled))))
	assert.False(t, cancelled(ctx, errors.Join(errors.New("system track too large"), context.Canceled)),
		"a real failure alongside a stop is still a meeting error")
	assert.False(t, cancelled(ctx, fmt.Errorf("track: %w", errors.Join(context.Canceled, errors.New("disk full")))))
}

func TestCancelBetweenMeetingsPreservesEarlierFailure(t *testing.T) {
	t.Run("remote scan", func(t *testing.T) {
		must := require.New(t)
		_, imp, opts := importFixture(t)
		first := fixtureMeeting(t, opts.MeetingsDir, "a-first", "complete")
		fixtureTranscript(t, first)
		second := fixtureMeeting(t, opts.MeetingsDir, "b-second", "complete")
		fixtureTranscript(t, second)
		_, err := imp.ImportRemote(t.Context(), RemoteRequest{Action: "register", Source: meetingimport.Source{Identifier: opts.Identifier, AccountEmail: opts.AccountEmail}})
		must.NoError(err)

		ctx, cancel := context.WithCancel(t.Context())
		calls := 0
		send := func(context.Context, RemoteRequest) (RemoteResult, error) {
			calls++
			cancel()
			return RemoteResult{}, ErrRemoteRecordValidation
		}
		sum, err := ScanRemote(ctx, opts, send)
		must.ErrorIs(err, ErrRemoteRecordValidation, "earlier record failure is preserved on cancel")
		must.ErrorIs(err, context.Canceled)
		assert.Equal(t, 1, calls)
		assert.Equal(t, int64(1), sum.Errors)
	})

	t.Run("local import", func(t *testing.T) {
		must := require.New(t)
		st, imp, opts := importFixture(t)
		first := fixtureMeeting(t, opts.MeetingsDir, "a-first", "complete")
		fixtureTranscript(t, first)
		writeTrack(t, first, "system")
		second := fixtureMeeting(t, opts.MeetingsDir, "b-second", "complete")
		fixtureTranscript(t, second)
		third := fixtureMeeting(t, opts.MeetingsDir, "c-third", "complete")
		fixtureTranscript(t, third)

		source, err := st.GetOrCreateSource(SourceType, opts.Identifier)
		must.NoError(err)
		must.NoError(st.AddAccountIdentityContext(t.Context(), source.ID, opts.AccountEmail, "account-email"))

		// a-first fails on its oversized track; b-second succeeds and cancels
		// the context before c-third begins.
		ctx, cancel := context.WithCancel(t.Context())
		opts.Recordings = true
		opts.RecordingMaxBytes = 1
		opts.Progress = func(string) { cancel() }
		sum, err := imp.Import(ctx, opts)
		must.ErrorIs(err, meetingarchive.ErrRecordingTooLarge, "earlier failure survives cancel between meetings")
		must.ErrorIs(err, context.Canceled)
		assert.Equal(t, int64(1), sum.Errors)
		runs, err := syncattempt.ListSourceFailureRuns(t.Context(), st.LoggedReader(), 1)
		must.NoError(err)
		must.Len(runs, 1, "a run with an earlier failure before cancel still counts as a failed sync")
		assert.Equal(t, "hex sync failed", runs[0].LastError)
	})
}
