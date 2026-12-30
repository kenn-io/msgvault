package cmd

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/calendarwindow"
	"go.kenn.io/msgvault/internal/clioutput"
	"go.kenn.io/msgvault/internal/store"
)

func newMeetingLinksCommand(deps meetingCommandDeps) *cobra.Command {
	command := &cobra.Command{Use: "links <note-id|ref>", Short: "Show linked calendar events and notes", Long: "Show linked calendar events and notes. Takes a note ID, msg:<id>, or evt:<id>[@occurrence key].", Args: cobra.ExactArgs(1)}
	clioutput.BindResult(command, func(cmd *cobra.Command, args []string) (store.MeetingRecord, error) {
		ref, err := meetingLinksRef(args[0])
		if err != nil {
			return store.MeetingRecord{}, usageErr(cmd, err)
		}
		client, cleanup, err := openMeetingCommandClient(cmd.Context(), deps)
		if err != nil {
			return store.MeetingRecord{}, err
		}
		defer cleanup()
		record, err := client.MeetingRecord(cmd.Context(), ref)
		if err != nil {
			return store.MeetingRecord{}, err
		}
		return record, nil
	}, writeMeetingJSONWithoutNewline, func(w io.Writer, record store.MeetingRecord) error {
		if err := writeMeetingRecord(w, record); err != nil {
			return err
		}
		return writeCalendarExpansionWarnings(command.ErrOrStderr(), record.Unexpandable)
	})
	command.Flags().Lookup(flagJSON).Usage = "print the meeting record as JSON"
	return command
}

// writeMeetingJSONWithoutNewline keeps the output these commands have always had.
func writeMeetingJSONWithoutNewline[T any](w io.Writer, value T) error {
	return json.MarshalWrite(w, value)
}

// A bare number names a note; msg: and evt: refs pass through for the daemon to validate.
func meetingLinksRef(arg string) (string, error) {
	if strings.Contains(arg, ":") {
		return arg, nil
	}
	id, err := strconv.ParseInt(arg, 10, 64)
	if err != nil || id <= 0 || id > maxJSONSafeInteger {
		return "", errors.New("note-id must be a positive message ID or a msg:/evt: reference")
	}
	return fmt.Sprintf("msg:%d", id), nil
}

// meetingTimeText shows an unavailable time as unknown.
func meetingTimeText(at *time.Time) string {
	if at == nil {
		return "unknown"
	}
	return at.Format(time.RFC3339)
}

func writeMeetingRecord(out io.Writer, record store.MeetingRecord) error {
	if len(record.Links) == 0 {
		if _, err := fmt.Fprintln(out, "No linked calendar events"); err != nil {
			return fmt.Errorf("write meeting links: %w", err)
		}
	} else {
		writer := newTableWriter(out)
		_, _ = fmt.Fprintln(writer, "EVENT\tSTART\tEND\tSTATUS\tTITLE")
		for _, link := range record.Links {
			status := calendarOccurrenceStatus(calendarwindow.CalendarOccurrence{Status: link.Status, DeletedFromSource: link.DeletedFromSource})
			_, _ = fmt.Fprintf(writer, "%s\t%s\t%s\t%s\t%s\n", link.Ref, meetingTimeText(link.Start), meetingTimeText(link.End), status, normalizeSearchTableText(link.Subject))
		}
		if err := writer.Flush(); err != nil {
			return fmt.Errorf("write meeting links: %w", err)
		}
	}
	notes := make([]string, len(record.MessageIDs))
	for i, id := range record.MessageIDs {
		notes[i] = strconv.FormatInt(id, 10)
	}
	text := strings.Join(notes, ", ")
	if text == "" {
		text = "none"
	}
	if _, err := fmt.Fprintf(out, "Notes: %s\n", text); err != nil {
		return fmt.Errorf("write meeting links: %w", err)
	}
	return nil
}
